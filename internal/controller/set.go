// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type group struct {
	scope
	parent                 *obj
	set                    *v1.WorkerSet
	site                   map[string][]byte
	version, areas, image  string
	defaults               render.Defaults
	HelperImage            string // fixed for the lifetime of the revision
	podHash, legacyVersion string
	legacyHelper           string
	imageSource            string
	usingDefault           bool
	siteConfig, siteSecret string
	configErr              error
	quotaBlocked           bool
	admitted               map[int32]budget
}

func condition(list *[]m.Condition, gen int64, typ string, ok bool, reason, msg string) {
	st := m.ConditionFalse
	if ok {
		st = m.ConditionTrue
	}
	if reason == "Unreachable" {
		st = m.ConditionUnknown
	}
	if len(msg) > 1200 {
		msg = msg[:1200]
	}
	meta.SetStatusCondition(list, m.Condition{Type: typ, Status: st, Reason: reason, Message: msg, ObservedGeneration: gen})
}
func (c *Controller) Run(ctx context.Context, interval time.Duration) error {
	if c.Namespace == "" || c.OperatorUser == "" || c.HelperImage == "" {
		return fmt.Errorf("namespace, operator user and helper image required")
	}
	for {
		if err := c.observeSync(ctx); err != nil {
			log.Printf("sync: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}
func (c *Controller) Sync(ctx context.Context) error {
	sc := scope{c, ctx}
	list, err := sc.list(sets, "")
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range list {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			if err := sc.syncSet(&list[i]); err != nil {
				c.metrics.setErrors.Add(1)
				log.Printf("set %s: %v", list[i].GetName(), err)
			}
		}()
	}
	wg.Wait()
	return nil
}

// A tag is resolved once for a given selection. Changing the installation
// default alone must not unexpectedly roll out a different system image.
func (g *group) resolve(wanted string) (string, error) {
	a := g.parent.GetAnnotations()
	selected := a[prefix+"image-source"]
	g.usingDefault = wanted == ""
	if wanted == "" {
		wanted = g.defaults.Image
		if a[prefix+"using-default"] == "true" {
			wanted = selected
		}
	}
	g.imageSource = wanted
	if selected == wanted && a[prefix+"image-pin"] != "" {
		_, err := name.NewDigest(a[prefix+"image-pin"])
		if err != nil {
			return "", err
		}
		return a[prefix+"image-pin"], nil
	}
	ref, err := name.ParseReference(wanted)
	if err != nil {
		return "", err
	}
	pin := wanted
	if _, ok := ref.(name.Digest); !ok {
		ctx, cancel := context.WithTimeout(g.ctx, 12*time.Second)
		defer cancel()
		d, err := remote.Head(ref, remote.WithContext(ctx))
		if err != nil {
			return "", fmt.Errorf("resolve worker image: %w", err)
		}
		pin = ref.Context().Digest(d.Digest.String()).String()
	}
	return pin, nil
}

// The last fully verified group revision is the helper pin. Publishing
// candidate snapshots must leave the previous helper available for undo.
// The one status CAS advancing CurrentRevision also commits this choice.
func (g *group) selectHelper() (string, error) {
	want := g.set.Spec.HelperImage
	if want != "" && want == g.Controller.HelperImage {
		return want, nil
	}
	pin := g.HelperImage
	if current := g.set.Status.CurrentRevision; current != "" {
		data, err := g.revisionData(current)
		if err != nil {
			return "", err
		}
		// Pre-generation helpers do not implement current storage guards.
		if data["renderer"] != nil {
			pin, _ = data["helper"].(string)
			if imageDigest(pin) == "" {
				return "", fmt.Errorf("invalid helper in confirmed revision %s", current)
			}
		}
	}
	if want != "" && want != pin {
		return "", fmt.Errorf("spec.helperImage must select the installed helper or keep the current pin")
	}
	return pin, nil
}

func (g *group) config() error {
	s := g.set.Spec
	// Installation changes must not roll every existing WorkerSet.
	g.defaults, g.HelperImage = g.Defaults, g.Controller.HelperImage
	g.siteConfig, g.siteSecret = g.SiteConfig, g.SiteSecret
	g.legacyHelper = g.HelperImage
	if name := g.parent.GetAnnotations()[prefix+"defaults-revision"]; name != "" {
		base, _, err := g.readInputs(name)
		if err != nil {
			return fmt.Errorf("load pinned defaults: %w", err)
		}
		g.applyDefaults(base)
	} else if current := g.set.Status.CurrentRevision; current != "" {
		// The old install helper may not implement data-generation
		// isolation. Use it only to identify the existing execution.
		data, err := g.revisionData(current)
		if err != nil {
			return err
		}
		if data["renderer"] == nil {
			g.legacyHelper, _ = data["helper"].(string)
		}
	}
	helper, err := g.selectHelper()
	if err != nil {
		return err
	}
	g.HelperImage = helper
	cfg, sec := g.siteConfig, g.siteSecret
	if s.ConfigMapRef != nil {
		cfg = s.ConfigMapRef.Name
	}
	if s.SecretRef != nil {
		sec = s.SecretRef.Name
	}
	g.site = map[string][]byte{}
	if cfg != "" {
		v, err := g.get(cms, cfg)
		if err != nil {
			return err
		}
		if v == nil {
			return fmt.Errorf("ConfigMap %s not found", cfg)
		}
		m, _, err := unstructured.NestedStringMap(v.Object, "data")
		if err != nil {
			return err
		}
		for k, x := range m {
			g.site[k] = []byte(x)
		}
	}
	if sec != "" {
		m, err := g.get(secrets, sec)
		if err != nil {
			return err
		}
		if m == nil {
			return fmt.Errorf("Secret %s not found", sec)
		}
		if m.GetLabels()[prefix+"site"] != "true" {
			return fmt.Errorf("site Secret must have %ssite=true", prefix)
		}
		key, err := decode[v.Secret](m)
		if err != nil {
			return err
		}
		for k, x := range key.Data {
			if _, dup := g.site[k]; dup {
				// Explicit per-set files override installation defaults.
				// Reject ambiguous inputs at the same precedence.
				if (s.ConfigMapRef == nil) == (s.SecretRef == nil) {
					return fmt.Errorf("duplicate site input %s", k)
				}
				if s.ConfigMapRef != nil {
					continue
				}
			}
			g.site[k] = x
		}
	}
	for k := range g.site {
		if _, ok := siteFiles[k]; !ok {
			return fmt.Errorf("unknown site file %q", k)
		}
	}
	if len(g.site["manifest.yaml"]) == 0 {
		return fmt.Errorf("missing manifest.yaml: configure a site Secret or ConfigMap")
	}
	g.defaults.Conductor = g.site["conductor.yaml"]
	if err := g.validateInput(); err != nil {
		return err
	}
	src := s.Image
	for _, x := range s.Template.Spec.Containers {
		if x.Name == "worker" && x.Image != "" {
			src = x.Image
		}
	}
	pin, err := g.resolve(src)
	if err != nil {
		return err
	}
	if err := g.verifyImage(pin); err != nil {
		return err
	}
	g.image = pin
	return g.fingerprint()
}

const renewPodUID = prefix + "renew-pod-uid"

func available(w *v1.Worker) bool {
	return w.Generation == w.Status.ObservedGeneration &&
		meta.IsStatusConditionTrue(w.Status.Conditions, "Ready") &&
		meta.IsStatusConditionTrue(w.Status.Conditions, "Available")
}

func (c scope) syncSet(parent *obj) error {
	set, err := decode[v1.WorkerSet](parent)
	if err != nil {
		return err
	}
	deleting := set.DeletionTimestamp != nil
	if !deleting && !slices.Contains(set.Finalizers, final) {
		return c.protect(sets, parent, true)
	}
	g := group{scope: c, parent: parent, set: set}
	n := set.Spec.Count()
	if deleting {
		if !slices.Contains(set.Finalizers, final) {
			return nil
		}
		if n != 0 || set.Status.Replicas != 0 || set.Status.ActiveWorker != "" || set.Status.ActiveOperationID != "" {
			return fmt.Errorf("nonempty WorkerSet deletion requires manual recovery")
		}
		if err := c.runtimeGone(set); err != nil {
			return err
		}
		return c.protect(sets, parent, false)
	}
	if n > 0 {
		// A missing site input or unresolvable new image must not suspend
		// recovery checks, maintenance or retirement of existing Workers.
		g.configErr = g.config()
	}
	selector := setID + "=" + string(set.UID)
	items, err := c.list(workers, selector)
	if err != nil {
		return err
	}
	byID := map[int32]*obj{}
	population := map[int32]*v1.Worker{}
	status := set.Status
	status.Replicas = int32(len(items))
	status.ReadyReplicas, status.UpdatedReplicas = 0, 0
	status.ObservedGeneration = set.Generation
	status.Selector = selector
	ords := make([]int32, 0, len(items))
	for j := range items {
		x := &items[j]
		if err = checkOwner(x, parent); err != nil {
			return err
		}
		w, err := decode[v1.Worker](x)
		if err != nil {
			return err
		}
		k := w.Spec.Ordinal
		if w.Name != set.Name+"-"+strconv.Itoa(int(k)) || k < 0 {
			return fmt.Errorf("bad ordinal %d", k)
		}
		byID[k], population[k] = x, w
		ords = append(ords, k)
		if available(w) {
			status.ReadyReplicas++
		}
	}
	slices.SortFunc(ords, func(a, b int32) int { return int(b - a) })
	// Preserve the historical revision for inspection after scale-to-zero,
	// without treating retired Workers as the return target of a fresh set.
	// Persist before adding the first ordinal, including on legacy groups.
	if status.CurrentRevision != "" && len(population) == 0 && !status.FromZero {
		status.FromZero = true
		status.PreviousRevision = ""
		if n > 0 {
			condition(&status.Conditions, set.Generation, "Ready", false, "ScalingOut", "starting fresh after scale to zero")
			return c.status(sets, g.parent, status)
		}
	}
	validInput := g.configErr == nil
	newPlan := g.version != status.UpdateRevision || status.Replicas != n || status.ObservedGeneration != set.Status.ObservedGeneration
	if validInput && newPlan && (n > 0 || len(population) > 0) {
		admitted, err := g.checkCandidates(n, population)
		g.configErr = err
		if err == nil {
			g.configErr = g.checkQuota(n, population, admitted)
			g.quotaBlocked = g.configErr != nil
		}
	}
	if n > 0 && g.configErr == nil {
		g.configErr = g.commitPin()
		if g.configErr == nil {
			status.UpdateRevision, status.AreasRevision = g.version, g.areas
			for k, w := range population {
				if k < n && available(w) && w.Status.Update == nil && w.Spec.DesiredState == "Running" && w.Spec.RevisionName == g.version && w.Status.CurrentRevision == g.version {
					status.UpdatedReplicas++
				}
			}
		}
	}
	roll := g.selectOrdinal(ords, population, n)
	status.ActiveWorker, status.ActiveOperationID = "", ""
	if roll >= 0 {
		status.ActiveWorker = population[roll].Name
		status.ActiveOperationID = set.Status.ActiveOperationID
		if op := population[roll].Status.Update; op != nil {
			status.ActiveOperationID = op.OperationID
		} else if status.ActiveWorker != set.Status.ActiveWorker || status.ActiveOperationID == "" || population[roll].Status.LastOperationID == status.ActiveOperationID {
			status.ActiveOperationID = management.Random()[:24]
		}
		// Reserve before mutating the Worker, including hot changes.
		if (status.ActiveWorker != set.Status.ActiveWorker || status.ActiveOperationID != set.Status.ActiveOperationID) && (population[roll].Status.PermitIssued || population[roll].Status.CurrentRevision != "") {
			roll = -1
		}
	}
	// Bootstrap can provision in parallel. Once the group has been serving,
	// validate every existing member before adding one more. Two controllers
	// observing the same population can only create the same ordinal.
	limit := 32
	if status.CurrentRevision != "" || status.ReadyReplicas != 0 {
		limit = 1
	}
	created := 0
	var first error
	for k := int32(0); status.ActiveWorker == "" && g.configErr == nil && k < n && created < limit; k++ {
		if byID[k] != nil {
			continue
		}
		if limit == 1 {
			if first = g.beforeExpansion(ords, byID); first != nil {
				break
			}
		}
		w := newObject("Worker", set.Name+"-"+strconv.Itoa(int(k)), workers)
		bind(w, g.parent)
		w.SetFinalizers([]string{final})
		w.Object["spec"] = map[string]any{"ordinal": int64(k), "revisionName": g.version, "desiredState": "Running"}
		if _, err = c.create(workers, w); err != nil && first == nil {
			first = err
		}
		created++
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	var mu sync.Mutex
	for _, k := range ords {
		x := byID[k]
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			err := g.dispatch(x, k, n, roll)
			if err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	ok := status.ReadyReplicas == n && status.Replicas == n && status.UpdatedReplicas == n && status.ActiveWorker == "" && first == nil && g.configErr == nil
	reason, msg := "Reconciling", fmt.Sprintf("%d of %d ready", status.ReadyReplicas, n)
	if k := g.selectOrdinal(ords, population, n); k >= 0 && population[k].Status.Update != nil {
		op := population[k].Status.Update
		reason = op.Phase
		msg = fmt.Sprintf("%s %s operation %s: %s", population[k].Name, op.RequiredAction, op.OperationID, op.Phase)
	}
	if ok {
		reason = "Available"
		if n > 0 {
			if status.FromZero {
				status.FromZero = false
				status.PreviousRevision = ""
				status.CurrentRevision = status.UpdateRevision
			} else if status.CurrentRevision != status.UpdateRevision {
				status.PreviousRevision = status.CurrentRevision
				status.CurrentRevision = status.UpdateRevision
			}
		} else {
			reason = "ScaledToZero"
		}
	}
	if g.configErr != nil {
		reason = "InvalidSpec"
		if validInput {
			reason = "Blocked"
		}
		msg = g.configErr.Error()
	}
	if first != nil {
		reason = "Blocked"
		msg = first.Error()
	}
	condition(&status.Conditions, set.Generation, "Ready", ok, reason, msg)
	return c.status(sets, g.parent, status)
}

func (g *group) beforeExpansion(ords []int32, items map[int32]*obj) error {
	for _, k := range ords {
		x := items[k]
		w, err := decode[v1.Worker](x)
		if err != nil {
			return err
		}
		if w.Spec.DesiredState != "Running" || w.DeletionTimestamp != nil || w.Status.Update != nil ||
			w.Annotations[maintenance] == "true" || w.Status.CurrentRevision == "" || w.Status.CurrentRevision != w.Spec.RevisionName {
			return fmt.Errorf("waiting for %s before scaling out", w.Name)
		}
		f, err := g.frozen(w.Spec.RevisionName)
		if err != nil {
			return err
		}
		peer := instance{group: f, x: x, w: w}
		if err := peer.servingPeer(); err != nil {
			return fmt.Errorf("waiting for %s before scaling out: %w", w.Name, err)
		}
	}
	parent, err := g.get(sets, g.set.Name)
	if err != nil {
		return err
	}
	if parent == nil || parent.GetUID() != g.set.UID || parent.GetGeneration() != g.set.Generation || parent.GetDeletionTimestamp() != nil {
		return fmt.Errorf("WorkerSet changed before scaling out")
	}
	return nil
}

// A failed dry-run must not suspend health and storage checks or apply the
// rejected configuration. The group copy is private to this Worker.
func (g group) observeWorker(x *obj, w *v1.Worker, hold bool, candidateErr error) error {
	if candidateErr != nil {
		g.configErr = candidateErr
	}
	run := instance{group: &g, x: x, w: w, holdReplacement: hold}
	err := run.reconcile()
	if err != nil {
		_ = run.wait("Blocked", err.Error())
	}
	if !run.deleted {
		w.Status.ObservedGeneration = w.Generation
		err = errors.Join(err, g.status(workers, x, w.Status))
	}
	return errors.Join(candidateErr, run.rolloutErr, err)
}

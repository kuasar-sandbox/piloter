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
	parent                *obj
	set                   *v1.WorkerSet
	site                  map[string][]byte
	version, areas, image string
	defaults              render.Defaults
	configErr             error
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
	if wanted == "" {
		wanted = g.Defaults.Image
		if a[prefix+"using-default"] == "true" {
			wanted = selected
		}
	}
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
	def := g.set.Spec.Image == ""
	for _, x := range g.set.Spec.Template.Spec.Containers {
		if x.Name == "worker" && x.Image != "" {
			def = false
		}
	}
	updated, err := g.patch(sets, g.parent, map[string]any{"annotations": map[string]string{prefix + "image-pin": pin, prefix + "image-source": wanted, prefix + "using-default": strconv.FormatBool(def)}})
	if err != nil {
		return "", err
	}
	g.parent = updated
	return pin, nil
}
func (g *group) config() error {
	s := g.set.Spec
	cfg, sec := g.SiteConfig, g.SiteSecret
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
	g.defaults = g.Defaults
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
	plan, err := render.Build(g.set, 0, g.defaults)
	if err != nil {
		return err
	}
	g.areas = management.Revision(plan.Areas)
	t := s.Template.DeepCopy()
	t.Spec.Affinity = nil
	t.Spec.Tolerations = nil
	t.Spec.NodeSelector = nil
	t.Spec.TopologySpreadConstraints = nil
	siteVersion := digest(g.site)
	// Keep secret bytes out of ControllerRevision and resource status.
	data := map[string]any{"image": pin, "helper": g.HelperImage, "template": t, "resources": plan.Pod.Spec.Containers[0].Resources, "reserve": g.defaults.Reserve, "siteRevision": siteVersion, "conductorRevision": digest(plan.Conductor), "localEgress": len(s.Egress.Areas) > 0}
	g.version = digest(data)
	r := encode(map[string]any{"apiVersion": "apps/v1", "kind": "ControllerRevision", "metadata": map[string]any{"name": "pilot-" + string(g.set.UID) + "-" + g.version}, "revision": g.set.Generation, "data": data})
	_, err = g.owned(revisions, r, g.parent)
	return err
}

// The in-flight ordinal is durable in the Worker: the spec records the target
// before draining and currentRevision is updated only after reconciliation.
// A superseding revision (including rollback) must finish that same ordinal.
// A missing backend also holds the slot, even if the local process is ready.
type rollout struct {
	active, unavailable, next int32
	unavailableCount          int
	paused, activeStarted     bool
}

const renewPodUID = prefix + "renew-pod-uid"

func newRollout() rollout {
	return rollout{active: -1, unavailable: -1, next: -1}
}

func available(w *v1.Worker) bool {
	return w.Generation == w.Status.ObservedGeneration &&
		meta.IsStatusConditionTrue(w.Status.Conditions, "Ready") &&
		meta.IsStatusConditionTrue(w.Status.Conditions, "Available")
}

func (r *rollout) consider(w *v1.Worker, version string, replicas int32) {
	if w.Spec.Ordinal >= replicas {
		// Finish a scale-down before starting another voluntary disruption.
		r.paused = true
		return
	}
	k := w.Spec.Ordinal
	if w.Annotations[maintenance] == "true" || w.Spec.DesiredState != "Running" || w.DeletionTimestamp != nil {
		if w.Status.CurrentRevision != "" {
			r.paused = true
		}
		return
	}
	if w.Status.CurrentRevision != "" {
		if k > r.active && (w.Spec.RevisionName != w.Status.CurrentRevision || w.Annotations[renewPodUID] != "") {
			r.active = k
			// Assigning the target bumps generation before issuing drain.
			// The old Ready=True is still evidence of a serving process.
			r.activeStarted = meta.IsStatusConditionFalse(w.Status.Conditions, "Ready")
		}
		if !available(w) {
			r.unavailable = max(r.unavailable, k)
			r.unavailableCount++
		}
	}
	if w.Spec.RevisionName != version || meta.IsStatusConditionTrue(w.Status.Conditions, "CredentialsExpiring") {
		r.next = max(r.next, k)
	}
}

func (r *rollout) ordinal() int32 {
	switch {
	case r.active >= 0:
		// A peer may lose its endpoint after target assignment. Recheck the
		// budget before disrupting another serving Pod, but do not suspend
		// recovery of a Pod already drained or stopped.
		if !r.activeStarted && (r.paused || r.unavailableCount > 1 || r.unavailable >= 0 && r.unavailable != r.active) {
			return -1
		}
		return r.active
	case r.paused:
		return -1
	case r.unavailable >= 0:
		return r.unavailable
	default:
		return r.next
	}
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
		n = 0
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
	if deleting && len(items) == 0 {
		return c.protect(sets, parent, false)
	}
	// Only one previously running ordinal may roll at once, highest first.
	byID := map[int32]*obj{}
	progress := newRollout()
	status := set.Status
	status.Replicas = 0
	status.ReadyReplicas = 0
	status.UpdatedReplicas = 0
	status.ObservedGeneration = set.Generation
	status.Selector = selector
	if n > 0 && g.configErr == nil {
		status.UpdateRevision = g.version
		status.AreasRevision = g.areas
	}
	for i := range items {
		x := &items[i]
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
		byID[k] = x
		status.Replicas++
		if available(w) {
			status.ReadyReplicas++
		}
		if g.configErr == nil {
			progress.consider(w, g.version, n)
			if k < n && w.Annotations[maintenance] != "true" && w.Spec.RevisionName == g.version && w.Status.CurrentRevision == g.version {
				status.UpdatedReplicas++
			}
		}
	}
	roll := progress.ordinal()
	ords := make([]int32, 0, len(items))
	for i := range byID {
		ords = append(ords, i)
	}
	slices.SortFunc(ords, func(a, b int32) int { return int(b - a) })
	// Limit creation per pass, without coupling scheduling of adjacent ordinals.
	created := 0
	var first error
	for k := int32(0); g.configErr == nil && k < n && created < 32; k++ {
		if byID[k] != nil {
			continue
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
	ok := status.ReadyReplicas == n && status.Replicas == n && status.UpdatedReplicas == n && first == nil && !deleting && g.configErr == nil
	reason, msg := "Reconciling", fmt.Sprintf("%d of %d ready", status.ReadyReplicas, n)
	if ok {
		reason = "Available"
		status.CurrentRevision = status.UpdateRevision
	}
	if g.configErr != nil {
		reason = "InvalidSpec"
		msg = g.configErr.Error()
	}
	if first != nil {
		reason = "Blocked"
		msg = first.Error()
	}
	condition(&status.Conditions, set.Generation, "Ready", ok, reason, msg)
	return c.status(sets, g.parent, status)
}
func (g *group) dispatch(x *obj, k, n, roll int32) error {
	w, err := decode[v1.Worker](x)
	if err != nil {
		return err
	}
	desired := w.Spec
	switch {
	case k >= n || x.GetDeletionTimestamp() != nil:
		desired.DesiredState = "Retired"
	case w.Annotations[maintenance] == "true":
		desired.DesiredState = "Maintenance"
	default:
		desired.DesiredState = "Running"
		// A fully stopped Worker can come back on the latest revision
		// without displacing a serving Pod. Cancelling maintenance before
		// shutdown must use the same rollout slot as any other live update.
		resuming := w.Spec.DesiredState != "Running" && w.Status.StoppedPodUID != "" &&
			w.Status.StoppedPodUID == w.Status.AuthorizedPodUID
		if g.configErr == nil && (k == roll || resuming) {
			desired.RevisionName = g.version
		}
	}
	if desired != w.Spec {
		if desired.RevisionName != w.Spec.RevisionName && w.Status.CurrentRevision != "" {
			if err := g.preflight(x, w); err != nil {
				return g.observeWorker(x, w, false, fmt.Errorf("preflight %s: %w", w.Name, err))
			}
		}
		cp := x.DeepCopy()
		cp.Object["spec"] = encode(map[string]any{"spec": desired}).Object["spec"]
		_, err = g.api(workers).Update(g.ctx, cp, m.UpdateOptions{})
		return err
	}
	// Renew credentials using the same serialized, preflighted rollout as a
	// revision change. Persist the exact old Pod UID before the first drain.
	if ref := w.Status.PodRef; ref != nil && ref.UID != "" && desired.DesiredState == "Running" {
		renew := w.Annotations[renewPodUID]
		if renew != "" && renew != string(ref.UID) {
			_, err = g.patch(workers, x, map[string]any{"annotations": map[string]any{renewPodUID: nil}})
			return err
		}
		if k == roll && renew == "" && g.configErr == nil && available(w) &&
			meta.IsStatusConditionTrue(w.Status.Conditions, "CredentialsExpiring") {
			if err := g.preflight(x, w); err != nil {
				return g.observeWorker(x, w, false, fmt.Errorf("renew %s: %w", w.Name, err))
			}
			_, err = g.patch(workers, x, map[string]any{"annotations": map[string]string{renewPodUID: string(ref.UID)}})
			return err
		}
	}
	return g.observeWorker(x, w, k != roll && w.Status.CurrentRevision != "", nil)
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

// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"encoding/json"
	"fmt"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	kjson "sigs.k8s.io/json"
)

// The CRD preserves embedded Kubernetes templates. Reject unknown fields
// before typed decoding can silently drop user intent. Only check spec: a
// newer server may legitimately add metadata or status fields.
func decodeSet(raw *obj) (*v1.WorkerSet, error) {
	b, err := json.Marshal(raw.Object["spec"])
	if err != nil {
		return nil, err
	}
	set := &v1.WorkerSet{ObjectMeta: m.ObjectMeta{Name: raw.GetName(), Namespace: raw.GetNamespace()}}
	problems, err := kjson.UnmarshalStrict(b, &set.Spec)
	if err != nil {
		return nil, fmt.Errorf("spec: %w", err)
	}
	if len(problems) != 0 {
		return nil, fmt.Errorf("spec: %w", problems[0])
	}
	return set, nil
}

// Recheck stored objects too. The webhook does not read site Secrets and may
// have been installed after the WorkerSet was originally accepted.
func (g *group) validateInput() error {
	if _, err := decodeSet(g.parent); err != nil {
		return err
	}
	if g.set.Spec.VolumeClaimTemplate == nil {
		return fmt.Errorf("spec.volumeClaimTemplate is required")
	}
	if err := render.ValidateSite(g.site); err != nil {
		return err
	}
	return render.Validate(g.set, g.defaults)
}

// A new ordinal has no Worker UID, account or data generation yet. Check
// the complete template using synthetic identities, without reserving any
// resources. Existing Workers always use their own real identities.
func (g *group) preflightNew(k int32) error {
	x := newObject("Worker", fmt.Sprintf("%s-%d", g.set.Name, k), workers)
	x.SetNamespace(g.Namespace)
	x.SetUID(types.UID(fmt.Sprintf("%s-%d", g.set.UID, k)))
	bind(x, g.parent)
	w := &v1.Worker{ObjectMeta: m.ObjectMeta{Name: x.GetName(), Namespace: g.Namespace, UID: x.GetUID()},
		Spec: v1.WorkerSpec{Ordinal: k, RevisionName: g.version}}
	i := instance{group: g, x: x, w: w}
	return i.checkCandidate(true, true, false)
}

func withdrawing(w *v1.Worker, target string) bool {
	u := w.Status.Update
	return u != nil && w.Status.PreviousData != nil && !u.Committed && !u.TargetGranted && target == u.SourceRevision
}

func (g *group) preflight(x *obj, w *v1.Worker) error {
	if withdrawing(w, g.version) {
		// Do not budget a third data volume to withdraw an unissued attempt.
		// Validate the recorded source without disturbing the candidate.
		prior := *w
		i := instance{group: g, x: x, w: &prior}
		i.restoreData(w.Status.PreviousData)
		prior.Status.PreviousData = nil
		if err := i.verifyReleased(); err != nil {
			return err
		}
		return i.checkCandidate(false, false, true)
	}
	action, actions, err := g.planChange(x, w)
	if err != nil {
		return err
	}
	// Storage planning may temporarily select the proposed claim. Never
	// expose that provisional identity to the live Worker or write status.
	copy := *w
	i := instance{group: g, x: x, w: &copy}
	renewal := w.Status.Update != nil && w.Status.Update.Renewal || w.Annotations[renewPodUID] != ""
	if actions["pod"] == "Keep" && !renewal {
		// A live update never creates runtime credentials or a replacement
		// Pod. Verify the retained execution instead of spending Pod quota.
		raw, err := g.get(pods, w.Name)
		if err != nil {
			return err
		}
		if raw == nil || raw.GetDeletionTimestamp() != nil || checkOwner(raw, x) != nil ||
			w.Status.PodRef == nil || raw.GetUID() != w.Status.PodRef.UID {
			return fmt.Errorf("waiting for retained Pod %s", w.Name)
		}
		i.podState, err = decode[v.Pod](raw)
		if err != nil {
			return err
		}
		if err = i.validatePodData(); err != nil {
			return err
		}
		p, err := render.Build(i.set, w.Spec.Ordinal, i.defaults)
		if err != nil {
			return err
		}
		if err = render.ValidateRuntime(i.podState, p.Pod); err != nil {
			return err
		}
		return i.checkEndpoints(p, actions)
	}
	return i.checkCandidate(false, action == "Retire", action != "None" || renewal)
}

func (i *instance) checkCandidate(fresh, replace, checkPlacement bool) error {
	p, err := render.Build(i.set, i.w.Spec.Ordinal, i.defaults)
	if err != nil {
		return err
	}
	if err = i.preflightStorage(replace); err != nil {
		return err
	}
	// Include generated TLS, token, key and instance override in size and
	// admission checks. A synthetic key has the exact persisted key length.
	runtime, err := i.runtimeSecretObject(p, bytes.Repeat([]byte("a"), 64))
	if err != nil {
		return err
	}
	// Use a distinct name to avoid colliding with an existing attempt.
	runtime.SetName(i.id() + "-check")
	bind(runtime, i.x)
	dry := m.CreateOptions{DryRun: []string{m.DryRunAll}, FieldValidation: m.FieldValidationStrict}
	accepted, err := i.api(secrets).Create(i.ctx, runtime, dry)
	if err != nil {
		// Avoid copying an admission response containing Secret data into status.
		return fmt.Errorf("runtime Secret dry-run rejected for %s", i.w.Name)
	}
	if accepted.Object["immutable"] != true || digest(accepted.Object["data"]) != digest(runtime.Object["data"]) {
		return fmt.Errorf("runtime Secret changed by admission for %s", i.w.Name)
	}
	candidate, err := i.podObject(p, runtime.GetName())
	if err != nil {
		return err
	}
	candidate.SetName(i.id() + "-check")
	if fresh {
		// A dry-run ServiceAccount is not persisted. Exercise Pod admission
		// against the namespace's default account with automount disabled.
		if err = unstructured.SetNestedField(candidate.Object, "default", "spec", "serviceAccountName"); err != nil {
			return err
		}
	}
	result, err := i.api(pods).Create(i.ctx, candidate, dry)
	if err != nil {
		return fmt.Errorf("replacement Pod dry-run: %w", err)
	}
	pod, err := decode[v.Pod](result)
	if err != nil {
		return err
	}
	if len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Name != "worker" || pod.Spec.Containers[0].Image != i.image ||
		!equality.Semantic.DeepEqual(pod.Spec.Containers[0].Resources, p.Pod.Spec.Containers[0].Resources) {
		return fmt.Errorf("replacement Pod admission changed the worker image or resource budget")
	}
	if err = render.ValidateRuntime(pod, p.Pod); err != nil {
		return err
	}
	if err = i.validateDataMount(pod); err != nil {
		return err
	}
	if i.admitted != nil {
		i.admitted[i.w.Spec.Ordinal] = podCost(pod.Spec)
	}
	if err = i.checkEndpoints(p, nil); err != nil {
		return err
	}
	if (checkPlacement && i.w.Status.NodeUID != "") || render.ManagedRuntime(pod) {
		return i.checkPlacement(pod, replace)
	}
	return nil
}

func (i *instance) checkEndpoints(p *render.Plan, actions map[string]string) error {
	for j, svc := range p.Services {
		role := []string{"api", "proxy"}[j]
		svc.Spec.Selector[workerID] = string(i.w.UID)
		svc.Spec.Selector[setID] = string(i.set.UID)
		if i.podState != nil {
			svc.Spec.Selector[render.PodUIDLabel] = string(i.podState.UID)
		}
		if err := i.checkEndpoint(services, encode(svc), actions[role+"Service"] == "Keep"); err != nil {
			return err
		}
		if route := routeNamed(p, svc.Name); route != nil {
			if err := i.checkEndpoint(routes, route.DeepCopy(), actions[role+"HTTPRoute"] == "Keep"); err != nil {
				return err
			}
		}
	}
	return i.checkIngress(p)
}

// The installed Gateway API CRD is authoritative for route rules and filters.
// Dry-run updates reuse the live Service addresses and existing ownership.
func (i *instance) checkEndpoint(r resource, desired *obj, keep bool) error {
	bind(desired, i.x)
	old, err := i.get(r, desired.GetName())
	if err != nil {
		return err
	}
	if old != nil {
		if err = checkOwner(old, i.x); err != nil {
			return err
		}
		if old.GetDeletionTimestamp() != nil {
			return fmt.Errorf("%s %s is being deleted", old.GetKind(), old.GetName())
		}
	}
	if keep && old != nil {
		return nil
	}
	if old == nil || r == services && headless(old) != headless(desired) {
		// Switching Service address families between headless and virtual
		// requires recreation after shutdown, not an in-place update.
		if old != nil {
			desired.SetName(i.id() + "-check")
		}
		_, err = i.api(r).Create(i.ctx, desired, m.CreateOptions{DryRun: []string{m.DryRunAll}, FieldValidation: m.FieldValidationStrict})
	} else {
		i.prepareUpdate(r, desired, old)
		_, err = i.api(r).Update(i.ctx, old, m.UpdateOptions{DryRun: []string{m.DryRunAll}, FieldValidation: m.FieldValidationStrict})
	}
	if err != nil {
		return fmt.Errorf("%s %s dry-run: %w", desired.GetKind(), desired.GetName(), err)
	}
	return nil
}

func headless(s *obj) bool {
	ip, _, _ := unstructured.NestedString(s.Object, "spec", "clusterIP")
	return ip == v.ClusterIPNone
}

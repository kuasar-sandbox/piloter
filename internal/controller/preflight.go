// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"fmt"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

// Validate the fully assembled replacement before changing the desired
// revision. A different name avoids colliding with the serving Pod. The
// existing claim, service account, namespace and admission policies are real.
func (g *group) preflight(x *obj, w *v1.Worker) error {
	i := instance{group: g, x: x, w: w}
	p, err := render.Build(g.set, w.Spec.Ordinal, g.defaults)
	if err != nil {
		return err
	}
	candidate, err := i.podObject(p, i.runtimeSecretName())
	if err != nil {
		return err
	}
	candidate.SetName(i.id() + "-check")
	result, err := g.api(pods).Create(g.ctx, candidate, m.CreateOptions{DryRun: []string{m.DryRunAll}, FieldValidation: m.FieldValidationStrict})
	if err != nil {
		return fmt.Errorf("replacement Pod dry-run: %w", err)
	}
	pod, err := decode[v.Pod](result)
	if err != nil {
		return err
	}
	if len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Name != "worker" || pod.Spec.Containers[0].Image != g.image ||
		!equality.Semantic.DeepEqual(pod.Spec.Containers[0].Resources, p.Pod.Spec.Containers[0].Resources) {
		return fmt.Errorf("replacement Pod admission changed the worker image or resource budget")
	}
	for _, svc := range p.Services {
		svc.Spec.Selector[workerID] = string(w.UID)
		svc.Spec.Selector[setID] = string(g.set.UID)
		if err := i.checkEndpoint(services, encode(svc)); err != nil {
			return err
		}
	}
	for _, route := range p.Routes {
		if err := i.checkEndpoint(routes, route); err != nil {
			return err
		}
	}
	return nil
}

// The installed Gateway API CRD is authoritative for route rules and filters.
// Dry-run updates reuse the live Service addresses and existing ownership.
func (i *instance) checkEndpoint(r resource, desired *obj) error {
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

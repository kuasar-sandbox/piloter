// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	v "k8s.io/api/core/v1"
	q "k8s.io/apimachinery/pkg/api/resource"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ResourceQuota admission sees a single dry-run at a time. Sum the
// *additional* persistent objects first. Already retained generations are
// charged in status.used and cannot be credited as space for a replacement.
type budget v.ResourceList

func (b budget) add(k v.ResourceName, extra q.Quantity) {
	n := b[k]
	n.Add(extra)
	b[k] = n
}

func (b budget) count(k v.ResourceName, n int64) {
	extra := *q.NewQuantity(n, q.DecimalSI)
	b.add(k, extra)
	b.add("count/"+k, extra)
}

func (b budget) generation(claim *v.PersistentVolumeClaim, retire bool) {
	b.count(v.ResourcePersistentVolumeClaims, 1)
	b.count(v.ResourceSecrets, 1)    // retained encryption key
	b.count(v.ResourceConfigMaps, 2) // volume binding and first grant
	if retire {
		b.count(v.ResourceConfigMaps, 1) // source retirement receipt
	}
	size := claim.Spec.Resources.Requests[v.ResourceStorage]
	b.add(v.ResourceRequestsStorage, size)
	if class := claim.Spec.StorageClassName; class != nil && *class != "" {
		prefix := v.ResourceName(*class + ".storageclass.storage.k8s.io/")
		b.add(prefix+v.ResourcePersistentVolumeClaims, *q.NewQuantity(1, q.DecimalSI))
		b.add(prefix+v.ResourceRequestsStorage, size)
	}
}

func (b budget) check(quota *v.ResourceQuota) error {
	for k, extra := range b {
		hard, limited := quota.Spec.Hard[k]
		if !limited {
			continue
		}
		observed, ok := quota.Status.Hard[k]
		used, known := quota.Status.Used[k]
		if !ok || observed.Cmp(hard) != 0 || !known {
			return fmt.Errorf("waiting for ResourceQuota %s to report current usage for %s", quota.Name, k)
		}
		peak := used.DeepCopy()
		peak.Add(extra)
		if peak.Cmp(hard) > 0 {
			return fmt.Errorf("ResourceQuota %s: %s used %s, plan requires %s additional, hard %s", quota.Name, k, used.String(), extra.String(), hard.String())
		}
	}
	return nil
}

// Recheck before each disruption. This is a feasibility test, not a
// reservation: continue to enforce real admission and protected grant replay.
func (g *group) checkQuota(n int32, population map[int32]*v1.Worker, admitted map[int32]budget) error {
	items, err := g.list(core("resourcequotas"), "")
	if err != nil || len(items) == 0 {
		return err
	}
	b := budget{}
	if int32(len(population)) > n {
		for k, w := range population {
			if k >= n && w.Status.PermitIssued {
				b.count(v.ResourceConfigMaps, 1)
			}
		}
	} else if err := g.planBudget(b, n, population); err != nil {
		return err
	} else if compute, err := computeQuota(items); err != nil {
		return err
	} else if compute {
		if err := g.budgetPods(b, n, population, admitted); err != nil {
			return err
		}
	}
	return b.checkAll(items)
}

// Binding may have consumed the last slot after preflight. Re-read usage
// immediately before the first grant while cancellation is still possible.
func (i *instance) checkReceiptHeadroom() error {
	items, err := i.list(core("resourcequotas"), "")
	if err != nil || len(items) == 0 {
		return err
	}
	b := budget{}
	b.count(v.ResourceConfigMaps, 1)
	if i.w.Status.PreviousData != nil {
		b.count(v.ResourceConfigMaps, 1)
	}
	return b.checkAll(items)
}

func (b budget) checkAll(items []obj) error {
	for j := range items {
		quota, err := decode[v.ResourceQuota](&items[j])
		if err != nil {
			return err
		}
		// Scoped admission remains with the Pod and PVC dry-runs.
		if len(quota.Spec.Scopes) > 0 || quota.Spec.ScopeSelector != nil {
			continue
		}
		if err := b.check(quota); err != nil {
			return err
		}
	}
	return nil
}

func (g *group) planBudget(b budget, n int32, population map[int32]*v1.Worker) error {
	// Charge only missing snapshots, so a partially persisted revision
	// can resume even at the exact limit.
	name := g.revisionName(g.version)
	if raw, err := g.get(revisions, name); err != nil {
		return err
	} else if raw == nil {
		b.count("controllerrevisions.apps", 1)
		for _, suffix := range []string{"-site", "-inputs"} {
			if snapshot, err := g.get(secrets, name+suffix); err != nil {
				return err
			} else if snapshot == nil {
				b.count(v.ResourceSecrets, 1)
			}
		}
	}

	// All ordinals in one revision share the same claim template. Ask
	// admission to resolve the effective class and size, including defaults.
	claims := map[string]*v.PersistentVolumeClaim{}
	charge := func(rev *group, k int32, retire bool) error {
		if claims[rev.version] == nil {
			i := instance{group: rev, w: &v1.Worker{Spec: v1.WorkerSpec{Ordinal: k}}}
			claim, err := i.claimObject(i.slot() + "-" + digest([]string{"budget", rev.version}))
			if err != nil {
				return err
			}
			claim.SetNamespace(g.Namespace)
			raw, err := g.api(pvc).Create(g.ctx, claim, m.CreateOptions{DryRun: []string{m.DryRunAll}, FieldValidation: m.FieldValidationStrict})
			if err != nil {
				return fmt.Errorf("budget PVC dry-run: %w", err)
			}
			claims[rev.version], err = decode[v.PersistentVolumeClaim](raw)
			if err != nil {
				return err
			}
		}
		b.generation(claims[rev.version], retire)
		return nil
	}

	// Protect a full return to the last stable group, including members
	// already switched. A return itself must not budget another round trip.
	stable := g.set.Status.CurrentRevision
	var back *group
	if !g.set.Status.FromZero && stable != "" && stable != g.version && g.version != g.set.Status.PreviousRevision {
		var err error
		back, err = g.forRevision(stable)
		if err != nil {
			return err
		}
		if !g.replaceData(back, imageDigest(g.image) != imageDigest(back.image)) {
			back = nil
		}
	}
	for k := int32(0); k < n; k++ {
		w := population[k]
		if w == nil {
			b.count("workers."+v1.Group, 1)
			b.count("serviceaccounts", 1)
			b.count("roles.rbac.authorization.k8s.io", 1)
			b.count("rolebindings.rbac.authorization.k8s.io", 1)
			b.count(v.ResourcePods, 1)
			b.count(v.ResourceServices, 2)
			for _, ep := range []v1.Endpoint{g.set.Spec.API, g.set.Spec.Proxy} {
				if ep.HTTPRouteTemplate != nil {
					b.count("httproutes.gateway.networking.k8s.io", 1)
				}
			}
			b.count(v.ResourceSecrets, 1)    // runtime credentials
			b.count(v.ResourceConfigMaps, 1) // Area projection
			if err := charge(g, k, false); err != nil {
				return err
			}
			continue
		}
		if withdrawing(w, g.version) {
			continue
		}
		if w.Spec.RevisionName != g.version {
			kind, actions, err := g.planChange(nil, w)
			if err != nil {
				return err
			}
			for _, role := range []string{"apiHTTPRoute", "proxyHTTPRoute"} {
				if actions[role] == "Create" {
					b.count("httproutes.gateway.networking.k8s.io", 1)
				}
			}
			if kind == "Retire" {
				if err = charge(g, k, w.Status.PermitIssued); err != nil {
					return err
				}
			}
		}
		if back != nil && w.Status.PermitIssued {
			if err := charge(back, k, true); err != nil {
				return err
			}
		}
	}
	return nil
}

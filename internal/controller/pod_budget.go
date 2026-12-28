// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	v "k8s.io/api/core/v1"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Use admitted values, including LimitRange defaults, injected containers
// and RuntimeClass overhead. Each quota alias is checked independently.
func podCost(spec v.PodSpec) budget {
	b := budget{}
	for key, val := range podRequests(spec) {
		b[key] = val.DeepCopy()
		b["requests."+key] = val.DeepCopy()
	}
	for key, val := range podResources(spec, true) {
		b["limits."+key] = val.DeepCopy()
	}
	return b
}

func computeQuota(items []obj) (bool, error) {
	for j := range items {
		quota, err := decode[v.ResourceQuota](&items[j])
		if err != nil {
			return false, err
		}
		if len(quota.Spec.Scopes) != 0 || quota.Spec.ScopeSelector != nil {
			continue
		}
		for k := range quota.Spec.Hard {
			if k == v.ResourceCPU || k == v.ResourceMemory || k == v.ResourceEphemeralStorage ||
				strings.HasPrefix(string(k), "limits.") || strings.HasPrefix(string(k), "hugepages-") ||
				strings.HasPrefix(string(k), "requests.") && k != v.ResourceRequestsStorage {
				return true, nil
			}
		}
	}
	return false, nil
}

// Dry-run the pending part of the rollout. A retained execution contributes
// no new Pod to admitted. Group copies keep this collector out of live sync.
func (g group) checkCandidates(n int32, population map[int32]*v1.Worker) (map[int32]budget, error) {
	g.admitted = make(map[int32]budget)
	for k := int32(0); k < n; k++ {
		w := population[k]
		var err error
		if w == nil {
			err = g.preflightNew(k)
		} else if w.Spec.RevisionName != g.version {
			err = g.preflight(encode(w), w)
		}
		if err != nil {
			return nil, fmt.Errorf("preflight %s-%d: %w", g.set.Name, k, err)
		}
	}
	return g.admitted, nil
}

// Budget new ordinals in full, then walk replacements in rollout order.
// Before each removal the controller dry-runs the replacement alongside
// the still-live source. Afterwards only the net change carries forward.
func (b budget) podStep(delta, next, old budget) {
	for k, extra := range next {
		delta.add(k, extra)
		if peak := delta[k]; peak.Cmp(b[k]) > 0 {
			b[k] = peak.DeepCopy()
		}
	}
	for k, released := range old {
		remaining := delta[k]
		remaining.Sub(released)
		delta[k] = remaining
	}
}

func (g *group) budgetPods(b budget, n int32, population map[int32]*v1.Worker, admitted map[int32]budget) error {
	if admitted == nil {
		var err error
		admitted, err = g.checkCandidates(n, population)
		if err != nil {
			return err
		}
	}
	delta := budget{}
	for k, next := range admitted {
		if population[k] == nil {
			b.podStep(delta, next, nil)
		}
	}
	for k := n - 1; k >= 0; k-- {
		w, next := population[k], admitted[k]
		if w == nil || next == nil {
			continue
		}
		raw, err := g.get(pods, w.Name)
		if err != nil {
			return err
		}
		var old budget
		if raw != nil {
			p, err := decode[v.Pod](raw)
			if err != nil {
				return err
			}
			if !m.IsControlledBy(raw, encode(w)) || w.Status.PodRef == nil || p.UID != w.Status.PodRef.UID {
				return fmt.Errorf("preflight %s: source Pod changed", w.Name)
			}
			if p.DeletionTimestamp == nil && p.Status.Phase != v.PodSucceeded && p.Status.Phase != v.PodFailed {
				old = podCost(p.Spec)
			}
		}
		b.podStep(delta, next, old)
	}
	return nil
}

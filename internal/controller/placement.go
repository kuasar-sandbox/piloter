// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
)

// Reject provably impossible replacements before requesting maintenance.
// Allocatable is an upper bound, not a reservation. Other Pods, scheduler
// plugins, topology spread and provisioning are still runtime conditions.
func (i *instance) checkPlacement(pod *v.Pod, newVolume bool) error {
	s := &i.w.Status
	var volume *v.PersistentVolume
	if !newVolume && s.DataVolumeUID != "" {
		raw, err := i.get(pvc, s.DataClaimName)
		if err != nil {
			return err
		}
		if raw == nil || raw.GetDeletionTimestamp() != nil {
			return fmt.Errorf("active data claim missing for %s", i.w.Name)
		}
		claim, err := decode[v.PersistentVolumeClaim](raw)
		if err != nil {
			return err
		}
		volume, err = i.boundVolume(claim)
		if err != nil {
			return err
		}
	}
	local := volume != nil && (volume.Spec.Local != nil || volume.Spec.HostPath != nil)
	want := podRequests(pod.Spec)
	fits := func(raw *obj) bool {
		if !nodeReady(raw) || local && raw.GetUID() != s.NodeUID {
			return false
		}
		n, err := decode[v.Node](raw)
		return err == nil && fitsNode(n, pod.Spec, volume, want)
	}
	if s.NodeName != "" {
		node, err := i.get(nodes, s.NodeName)
		if err != nil {
			return err
		}
		if fits(node) {
			return nil
		}
	}
	if !local {
		// Only scan other nodes when a move is necessary and possible.
		others, err := i.list(nodes, labels.SelectorFromSet(pod.Spec.NodeSelector).String())
		if err != nil {
			return err
		}
		for j := range others {
			if fits(&others[j]) {
				return nil
			}
		}
	}
	return fmt.Errorf("no schedulable Node satisfies replacement resource requests, placement and volume topology for %s", i.w.Name)
}

func fitsNode(n *v.Node, pod v.PodSpec, volume *v.PersistentVolume, want v.ResourceList) bool {
	if n.Spec.Unschedulable || !labels.SelectorFromSet(pod.NodeSelector).Matches(labels.Set(n.Labels)) {
		return false
	}
	if a := pod.Affinity; a != nil && a.NodeAffinity != nil && !matchesNode(n, a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution) {
		return false
	}
	if volume != nil && volume.Spec.NodeAffinity != nil && !matchesNode(n, volume.Spec.NodeAffinity.Required) {
		return false
	}
	for _, t := range n.Spec.Taints {
		if t.Effect != v.TaintEffectNoSchedule && t.Effect != v.TaintEffectNoExecute {
			continue
		}
		ok := false
		for _, tol := range pod.Tolerations {
			if tol.ToleratesTaint(&t) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	for key, requested := range want {
		if requested.Cmp(n.Status.Allocatable[key]) > 0 {
			return false
		}
	}
	return true
}

func matchesNode(n *v.Node, sel *v.NodeSelector) bool {
	if sel == nil {
		return true
	}
	ops := map[v.NodeSelectorOperator]selection.Operator{
		v.NodeSelectorOpIn: selection.In, v.NodeSelectorOpNotIn: selection.NotIn,
		v.NodeSelectorOpExists: selection.Exists, v.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
		v.NodeSelectorOpGt: selection.GreaterThan, v.NodeSelectorOpLt: selection.LessThan,
	}
	for _, term := range sel.NodeSelectorTerms {
		match := len(term.MatchExpressions)+len(term.MatchFields) > 0
		for _, r := range term.MatchExpressions {
			req, err := labels.NewRequirement(r.Key, ops[r.Operator], r.Values)
			if err != nil || !req.Matches(labels.Set(n.Labels)) {
				match = false
				break
			}
		}
		for _, r := range term.MatchFields {
			if r.Key != "metadata.name" || len(r.Values) != 1 ||
				r.Operator != v.NodeSelectorOpIn && r.Operator != v.NodeSelectorOpNotIn ||
				(r.Operator == v.NodeSelectorOpIn) != (n.Name == r.Values[0]) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// Account for overlapping restartable init containers, the peak of
// sequential init stages, and overhead injected by RuntimeClass admission.
func podRequests(p v.PodSpec) v.ResourceList { return podResources(p, false) }

func podResources(p v.PodSpec, limits bool) v.ResourceList {
	values := func(r v.ResourceRequirements) v.ResourceList {
		if limits {
			return r.Limits
		}
		return r.Requests
	}
	add := func(dst, src v.ResourceList) {
		for k, q := range src {
			sum := dst[k]
			sum.Add(q)
			dst[k] = sum
		}
	}
	maximum := func(dst, src v.ResourceList) {
		for k, q := range src {
			if q.Cmp(dst[k]) > 0 {
				dst[k] = q.DeepCopy()
			}
		}
	}
	steady, peak := v.ResourceList{}, v.ResourceList{}
	for _, c := range p.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == v.ContainerRestartPolicyAlways {
			add(steady, values(c.Resources))
		} else {
			stage := steady.DeepCopy()
			add(stage, values(c.Resources))
			maximum(peak, stage)
		}
	}
	for _, c := range p.Containers {
		add(steady, values(c.Resources))
	}
	maximum(steady, peak)
	if p.Resources != nil {
		for k, q := range values(*p.Resources) {
			steady[k] = q.DeepCopy()
		}
	}
	for key, overhead := range p.Overhead {
		sum := steady[key]
		if !limits || !sum.IsZero() {
			sum.Add(overhead)
			steady[key] = sum
		}
	}
	return steady
}

// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	v "k8s.io/api/core/v1"
	q "k8s.io/apimachinery/pkg/api/resource"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPlacementConstraints(t *testing.T) {
	res := func(cpu string) v.ResourceList { return v.ResourceList{v.ResourceCPU: q.MustParse(cpu)} }
	node := &v.Node{ObjectMeta: m.ObjectMeta{Name: "worker-a", Labels: map[string]string{"kvm": "yes", "zone": "west"}}, Status: v.NodeStatus{Allocatable: res("8")}}
	pod := v.PodSpec{
		NodeSelector: map[string]string{"kvm": "yes"},
		Containers:   []v.Container{{Resources: v.ResourceRequirements{Requests: res("4")}}},
		InitContainers: []v.Container{
			{Resources: v.ResourceRequirements{Requests: res("1")}, RestartPolicy: ptr(v.ContainerRestartPolicyAlways)},
			{Resources: v.ResourceRequirements{Requests: res("6")}},
		},
		Overhead: res("1"),
	}
	want := podRequests(pod)
	if want.Cpu().MilliValue() != 8000 {
		t.Fatal(want)
	}
	pv := &v.PersistentVolume{Spec: v.PersistentVolumeSpec{NodeAffinity: &v.VolumeNodeAffinity{Required: &v.NodeSelector{NodeSelectorTerms: []v.NodeSelectorTerm{
		{MatchExpressions: []v.NodeSelectorRequirement{{Key: "zone", Operator: v.NodeSelectorOpIn, Values: []string{"west"}}}},
	}}}}}
	if !fitsNode(node, pod, pv, want) {
		t.Fatal("valid placement rejected")
	}
	node.Labels["zone"] = "east"
	if fitsNode(node, pod, pv, want) {
		t.Fatal("ignored retained volume topology")
	}
	if !fitsNode(node, pod, nil, want) {
		t.Fatal("new volume inherited old topology")
	}
	node.Spec.Taints = []v.Taint{{Key: "restricted", Effect: v.TaintEffectNoSchedule}}
	if fitsNode(node, pod, nil, want) {
		t.Fatal("ignored NoSchedule taint")
	}
	pod.Tolerations = []v.Toleration{{Key: "restricted", Operator: v.TolerationOpExists}}
	if !fitsNode(node, pod, nil, want) {
		t.Fatal("ignored toleration")
	}
	node.Status.Allocatable = res("7")
	if fitsNode(node, pod, nil, want) {
		t.Fatal("ignored init peak or overhead")
	}
}

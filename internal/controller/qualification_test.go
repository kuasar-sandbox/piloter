// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	q "k8s.io/apimachinery/pkg/api/resource"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestQualificationBoundToExecution(t *testing.T) {
	node := &v.Node{ObjectMeta: m.ObjectMeta{Labels: map[string]string{render.WorkerNodeLabel: "true"}},
		Status: v.NodeStatus{Allocatable: v.ResourceList{render.WorkerDevice: q.MustParse("2")}}}
	w := &v1.Worker{ObjectMeta: m.ObjectMeta{UID: "worker", Generation: 3}, Spec: v1.WorkerSpec{DesiredState: "Running"},
		Status: v1.WorkerStatus{PermitIssued: true, PodRef: &v.ObjectReference{UID: "first"}, AuthorizedPodUID: "first", ActiveDataGeneration: "volume", ContainerID: "test"}}
	p := &v.Pod{ObjectMeta: m.ObjectMeta{UID: "first", Annotations: map[string]string{prefix + "runtime-profile": "worker-v1"}}}
	i := &instance{w: w}
	if qualified(p, &w.Status) || !qualified(&v.Pod{}, &w.Status) {
		t.Fatal("incorrect opt-in")
	}
	attempt := func(want bool) {
		t.Helper()
		got, err := i.qualify(p, encode(node))
		if err != nil || got != want {
			t.Fatalf("qualify got %v %v, want %v", got, err, want)
		}
	}
	condition(&w.Status.Conditions, w.Generation, "EgressReady", true, "Applied", "area1")
	attempt(false)
	attempt(false)
	if !meta.IsStatusConditionTrue(w.Status.Conditions, "EgressReady") || !meta.IsStatusConditionFalse(w.Status.Conditions, "Available") {
		t.Fatal("qualification must hold publication without invalidating confirmed egress")
	}
	if c := meta.FindStatusCondition(w.Status.Conditions, "Ready"); c == nil || c.Reason != "QualificationRequired" {
		t.Fatal(c)
	}
	receipt := func(uid string) error {
		old := encode(w)
		next := old.DeepCopy()
		next.SetAnnotations(map[string]string{qualificationKey: uid})
		return validateQualification(old, next)
	}
	if receipt("other") == nil || receipt("first") != nil {
		t.Fatal("wrong execution accepted or current worker rejected")
	}
	w.Status.BootstrapRequired = true
	if receipt("first") == nil {
		t.Fatal("qualification cannot replace bootstrap")
	}
	w.Status.BootstrapRequired = false
	w.Generation++
	if receipt("first") == nil {
		t.Fatal("accepted stale readiness")
	}
	w.Generation--
	w.Annotations = map[string]string{qualificationKey: "first"}
	attempt(false) // durable write before endpoints
	if w.Status.QualifiedPodUID != "first" || !meta.IsStatusConditionTrue(w.Status.Conditions, "EgressReady") {
		t.Fatal("missing qualification record")
	}
	node.Status.Allocatable = nil
	attempt(true) // plugin outage must not detach existing traffic
	p.UID = "second"
	w.Status.AuthorizedPodUID = p.UID
	w.Status.PodRef.UID = p.UID
	attempt(false)
	if c := meta.FindStatusCondition(w.Status.Conditions, "Ready"); c == nil || c.Reason != "RuntimeUnavailable" {
		t.Fatal(c)
	}
	node.Status.Allocatable = v.ResourceList{render.WorkerDevice: q.MustParse("1")}
	delete(node.Labels, render.WorkerNodeLabel)
	if nodeEligible(encode(node)) {
		t.Fatal("missing eligibility accepted")
	}
	node.Labels[render.WorkerNodeLabel] = "true"
	attempt(false)
	w.Annotations = nil
	if qualified(p, &w.Status) || receipt("first") == nil {
		t.Fatal("accepted receipt from previous Pod")
	}
}

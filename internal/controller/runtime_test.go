// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/render"
	av "k8s.io/api/admission/v1"
	v "k8s.io/api/core/v1"
	q "k8s.io/apimachinery/pkg/api/resource"
)

func TestManagedProfileRevision(t *testing.T) {
	old := frozenGroup(t)
	set, err := decode[v1.WorkerSet](old.parent)
	if err != nil {
		t.Fatal(err)
	}
	set.Spec.Resources.Limits[render.WorkerDevice] = q.MustParse("1")
	set.Spec.Template.Spec.Containers = []v.Container{{Name: "worker", SecurityContext: &v.SecurityContext{Privileged: ptr(false)}}}
	g := &group{scope: old.scope, parent: encode(set), set: set}
	if err = g.config(); err != nil {
		t.Fatal(err)
	}
	if g.version == old.version || g.podHash == old.podHash {
		t.Fatal("profile did not change the revision")
	}
	w := &v1.Worker{Status: v1.WorkerStatus{CurrentRevision: old.version, DataImageDigest: imageDigest(old.image)}}
	kind, a, err := g.planChange(nil, w)
	if err != nil || kind != "Drain" || a["pod"] != "Replace" || a["storage"] != "Keep" {
		t.Fatal(kind, a, err)
	}
	if err = g.commitPin(); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{old.version, g.version} {
		f, err := g.frozen(version)
		if err != nil {
			t.Fatal(err)
		}
		p, err := render.Build(f.set, 0, f.defaults)
		if err != nil || render.ManagedRuntime(p.Pod) != (version == g.version) {
			t.Fatal(version, err)
		}
	}
}

func TestManagedRuntimeAdmissionAndReadback(t *testing.T) {
	i, _ := lifecycleFixture(t)
	i.OperatorUser = "operator"
	i.HelperImage = "example.invalid/helper"
	i.image = "example.invalid/worker"
	i.w.Status.DataClaimName = "test-claim"
	i.set.Spec.Image = i.image
	i.set.Spec.Resources.Limits = v.ResourceList{
		v.ResourceCPU: q.MustParse("4"), v.ResourceMemory: q.MustParse("8Gi"), render.WorkerDevice: q.MustParse("1"),
	}
	i.set.Spec.Template.Spec.Containers = []v.Container{{Name: "worker", SecurityContext: &v.SecurityContext{Privileged: ptr(false)}}}
	plan, err := render.Build(i.set, 0, i.defaults)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := i.podObject(plan, "runtime")
	if err != nil {
		t.Fatal(err)
	}
	p, err := decode[v.Pod](raw)
	if err != nil {
		t.Fatal(err)
	}
	admit := func(pod *v.Pod) error {
		r := &av.AdmissionRequest{Operation: av.Create, Namespace: i.Namespace}
		r.Resource.Resource = "pods"
		r.UserInfo.Username = "operator"
		r.Object.Raw, err = json.Marshal(pod)
		if err != nil {
			t.Fatal(err)
		}
		return i.admit(r)
	}
	if err = admit(p); err != nil {
		t.Fatal(err)
	}
	if err = render.ValidateRuntime(p, plan.Pod); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*v.Pod){
		"selector":     func(a *v.Pod) { delete(a.Spec.NodeSelector, render.WorkerNodeLabel) },
		"privileged":   func(a *v.Pod) { a.Spec.Containers[0].SecurityContext.Privileged = ptr(true) },
		"seccomp":      func(a *v.Pod) { a.Spec.Containers[0].SecurityContext.SeccompProfile = nil },
		"capabilities": func(a *v.Pod) { a.Spec.Containers[0].SecurityContext.Capabilities.Drop = nil },
		"helper":       func(a *v.Pod) { a.Spec.InitContainers[0].SecurityContext.Privileged = ptr(true) },
		"helper device": func(a *v.Pod) {
			a.Spec.InitContainers[0].Resources.Limits = v.ResourceList{render.WorkerDevice: q.MustParse("1")}
		},
		"device": func(a *v.Pod) { delete(a.Spec.Containers[0].Resources.Limits, render.WorkerDevice) },
		"sidecar": func(a *v.Pod) {
			a.Spec.Containers = append(a.Spec.Containers, v.Container{Name: "extra", Image: "extra"})
		},
		"init": func(a *v.Pod) {
			a.Spec.InitContainers = append(a.Spec.InitContainers, v.Container{Name: "extra", Image: "extra"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			mutated := p.DeepCopy()
			edit(mutated)
			if admit(mutated) == nil {
				t.Fatal("mutation passed Pod admission")
			}
			if render.ValidateRuntime(mutated, plan.Pod) == nil {
				t.Fatal("mutation passed readback")
			}
		})
	}
	downgrade := p.DeepCopy()
	downgrade.Annotations = nil
	downgrade.Spec.Containers[0].SecurityContext = &v.SecurityContext{Privileged: ptr(true)}
	if render.ValidateRuntime(downgrade, plan.Pod) == nil {
		t.Fatal("profile removed after dry-run")
	}
}

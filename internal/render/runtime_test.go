// SPDX-License-Identifier: Apache-2.0

package render

import (
	"reflect"
	"slices"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func managedSet() *v1.WorkerSet {
	set := sample()
	no := false
	set.Spec.Resources.Limits = v.ResourceList{WorkerDevice: resource.MustParse("1")}
	set.Spec.Template.Spec.Containers = []v.Container{{Name: "worker", SecurityContext: &v.SecurityContext{Privileged: &no}}}
	set.Spec.Template.Spec.NodeSelector = map[string]string{"site": "west"}
	return set
}

func TestManagedRuntime(t *testing.T) {
	set := managedSet()
	p := plan(t, set, defaults()).Pod
	if !ManagedRuntime(p) || p.Spec.NodeSelector[WorkerNodeLabel] != "true" || p.Spec.NodeSelector["site"] != "west" || p.Spec.RuntimeClassName != nil {
		t.Fatalf("missing managed node constraints: %#v", p.Spec.NodeSelector)
	}
	main := p.Spec.Containers[0]
	q := main.Resources.Requests[WorkerDevice]
	if q.CmpInt64(1) != 0 {
		t.Fatal("device request missing")
	}
	ctx := main.SecurityContext
	if *ctx.Privileged || *ctx.RunAsUser != 0 || *ctx.RunAsNonRoot || ctx.SeccompProfile.Type != v.SeccompProfileTypeLocalhost ||
		*ctx.SeccompProfile.LocalhostProfile != "kuasar/worker-v1.json" || !slices.Equal(ctx.Capabilities.Drop, []v.Capability{"ALL"}) ||
		len(ctx.Capabilities.Add) != 17 || !slices.Contains(ctx.Capabilities.Add, "SYS_ADMIN") || !slices.Contains(ctx.Capabilities.Add, "NET_ADMIN") ||
		!slices.Contains(ctx.Capabilities.Add, "SYS_PTRACE") {
		t.Fatalf("wrong managed profile: %#v", ctx)
	}
	set.Spec.Template.Spec.Containers[0].SecurityContext = ctx.DeepCopy()
	set.Spec.Template.Spec.NodeSelector[WorkerNodeLabel] = "true"
	if explicit := plan(t, set, defaults()).Pod; !reflect.DeepEqual(p, explicit) {
		t.Fatal("explicit defaults changed the managed Pod")
	}
	// Requesting the resource without the opt-in must not change a frozen
	// privileged Worker created before the managed profile existed.
	set = managedSet()
	set.Spec.Template.Spec.Containers = nil
	legacy := plan(t, set, defaults()).Pod
	if ManagedRuntime(legacy) || !*legacy.Spec.Containers[0].SecurityContext.Privileged ||
		legacy.Spec.Containers[0].SecurityContext.SeccompProfile != nil || len(legacy.Spec.NodeSelector) != 1 || len(legacy.Annotations) != 0 {
		t.Fatal("changed a privileged Worker with a custom resource")
	}
}

func TestManagedRuntimeConflicts(t *testing.T) {
	for name, edit := range map[string]func(*v1.WorkerSet){
		"missing device": func(s *v1.WorkerSet) { s.Spec.Resources.Limits = nil },
		"two units":      func(s *v1.WorkerSet) { s.Spec.Resources.Limits[WorkerDevice] = resource.MustParse("2") },
		"zero request": func(s *v1.WorkerSet) {
			s.Spec.Resources.Requests = v.ResourceList{WorkerDevice: resource.MustParse("0")}
		},
		"extra device": func(s *v1.WorkerSet) { s.Spec.Resources.Limits["example.org/other"] = resource.MustParse("1") },
		"claim":        func(s *v1.WorkerSet) { s.Spec.Resources.Claims = []v.ResourceClaim{{Name: "other"}} },
		"runtime":      func(s *v1.WorkerSet) { r := "custom"; s.Spec.Template.Spec.RuntimeClassName = &r },
		"selector":     func(s *v1.WorkerSet) { s.Spec.Template.Spec.NodeSelector[WorkerNodeLabel] = "false" },
		"sidecar": func(s *v1.WorkerSet) {
			p := &s.Spec.Template.Spec
			p.Containers = append(p.Containers, v.Container{Name: "extra", Image: "extra"})
		},
		"init": func(s *v1.WorkerSet) {
			s.Spec.Template.Spec.InitContainers = []v.Container{{Name: "extra", Image: "extra"}}
		},
		"capabilities": func(s *v1.WorkerSet) {
			s.Spec.Template.Spec.Containers[0].SecurityContext.Capabilities = &v.Capabilities{Add: []v.Capability{"ALL"}}
		},
		"seccomp": func(s *v1.WorkerSet) {
			s.Spec.Template.Spec.Containers[0].SecurityContext.SeccompProfile = &v.SeccompProfile{Type: v.SeccompProfileTypeRuntimeDefault}
		},
		"CDI": func(s *v1.WorkerSet) {
			s.Spec.Template.Annotations = map[string]string{"cdi.k8s.io/test": "example.org/vendor=other"}
		},
		"mount": func(s *v1.WorkerSet) {
			p := &s.Spec.Template.Spec
			p.Volumes = []v.Volume{{Name: "extra"}}
			p.Containers[0].VolumeMounts = []v.VolumeMount{{Name: "extra", MountPath: "/dev/net/tun"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			set := managedSet()
			edit(set)
			if _, err := Build(set, 0, defaults()); err == nil {
				t.Fatal("conflicting managed Worker accepted")
			}
		})
	}
}

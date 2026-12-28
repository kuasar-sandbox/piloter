// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	v "k8s.io/api/core/v1"
	q "k8s.io/apimachinery/pkg/api/resource"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func frozenGroup(t *testing.T) *group {
	t.Helper()
	parent := newObject("WorkerSet", "lab", sets)
	parent.SetUID("group")
	parent.SetGeneration(1)
	parent.SetNamespace("lab")
	spec := v1.WorkerSetSpec{
		Resources: v.ResourceRequirements{Limits: v.ResourceList{v.ResourceCPU: q.MustParse("8"), v.ResourceMemory: q.MustParse("24Gi")}},
		VolumeClaimTemplate: &v.PersistentVolumeClaim{Spec: v.PersistentVolumeClaimSpec{
			AccessModes: []v.PersistentVolumeAccessMode{v.ReadWriteOnce},
			Resources:   v.VolumeResourceRequirements{Requests: v.ResourceList{v.ResourceStorage: q.MustParse("50Gi")}},
		}},
		Egress: v1.Egress{Areas: []v1.Area{{VNI: 1}}},
	}
	parent.Object["spec"] = encode(spec).Object
	set, err := decode[v1.WorkerSet](parent)
	if err != nil {
		t.Fatal(err)
	}
	site := newObject("ConfigMap", "site", cms)
	site.SetNamespace("lab")
	site.Object["data"] = map[string]any{"manifest.yaml": "private: value\n"}
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[resource]string{sets: "WorkerSetList"}, parent, site)
	c := &Controller{Client: client, Namespace: "lab", SiteConfig: "site", HelperImage: "example.invalid/helper@sha256:" + strings.Repeat("c", 64)}
	c.Defaults.Image = "example.invalid/worker@sha256:" + strings.Repeat("a", 64)
	c.CompatibleImages = []string{"example.invalid/worker@sha256:" + strings.Repeat("b", 64)}
	g := &group{scope: scope{c, t.Context()}, parent: parent, set: set}
	if err = g.config(); err != nil {
		t.Fatal(err)
	}
	for _, a := range client.Actions() {
		if a.GetVerb() != "get" {
			t.Fatalf("candidate evaluation mutated %s before preflight", a.GetResource())
		}
	}
	if err = g.commitPin(); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestRevisionChanges(t *testing.T) {
	old := frozenGroup(t)
	for _, tc := range []struct {
		label                     string
		edit                      func(s *v1.WorkerSetSpec)
		action, component, change string
	}{
		{"replicas", func(s *v1.WorkerSetSpec) { s.Replicas = ptr(int32(2)) }, "None", "pod", "Keep"},
		{"policy", func(s *v1.WorkerSetSpec) { s.UpdateStrategy.DrainPolicy = "Manual" }, "None", "pod", "Keep"},
		{"default", func(s *v1.WorkerSetSpec) { s.Template.Spec.TerminationGracePeriodSeconds = ptr(int64(420)) }, "None", "pod", "Keep"},
		{"api-default", func(s *v1.WorkerSetSpec) {
			s.API.ServiceTemplate = &v.Service{Spec: v.ServiceSpec{SessionAffinity: v.ServiceAffinityNone}}
		}, "None", "apiService", "Keep"},
		{"claim-empty-labels", func(s *v1.WorkerSetSpec) { s.VolumeClaimTemplate.Labels = map[string]string{} }, "None", "storage", "Keep"},
		{"claim-default", func(s *v1.WorkerSetSpec) { s.VolumeClaimTemplate.Spec.VolumeMode = ptr(v.PersistentVolumeFilesystem) }, "None", "storage", "Keep"},
		{"pod-default", func(s *v1.WorkerSetSpec) { s.Template.Spec.DNSPolicy = v.DNSClusterFirst }, "None", "pod", "Keep"},
		{"placement", func(s *v1.WorkerSetSpec) { s.Template.Spec.NodeSelector = map[string]string{"kvm": "true"} }, "Drain", "pod", "Replace"},
		{"egress", func(s *v1.WorkerSetSpec) { s.Egress.Areas[0].ACL = []map[string]any{{"action": "deny"}} }, "None", "egress", "Reload"},
		{"disable", func(s *v1.WorkerSetSpec) { s.Egress = v1.Egress{} }, "Drain", "pod", "Replace"},
		{"metadata", func(s *v1.WorkerSetSpec) {
			s.API.ServiceTemplate = &v.Service{ObjectMeta: m.ObjectMeta{Annotations: map[string]string{"team": "blue"}}}
		}, "None", "apiService", "Update"},
		{"addressing", func(s *v1.WorkerSetSpec) {
			s.Proxy.ServiceTemplate = &v.Service{Spec: v.ServiceSpec{Type: v.ServiceTypeClusterIP}}
		}, "Drain", "proxyService", "Replace"},
		{"route", func(s *v1.WorkerSetSpec) {
			s.API.DomainSuffix = "example.com"
			s.API.HTTPRouteTemplate = &v1.RouteTemplate{Spec: map[string]any{"parentRefs": []any{map[string]any{"name": "edge"}}}}
		}, "Drain", "apiHTTPRoute", "Create"},
		{"mirror", func(s *v1.WorkerSetSpec) { s.Image = "mirror.invalid/worker@sha256:" + strings.Repeat("a", 64) }, "Drain", "storage", "Keep"},
		{"image", func(s *v1.WorkerSetSpec) { s.Image = old.CompatibleImages[0] }, "Retire", "storage", "Replace"},
		{"claim", func(s *v1.WorkerSetSpec) { s.VolumeClaimTemplate.Spec.StorageClassName = ptr("other") }, "Retire", "storage", "Replace"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			set, err := decode[v1.WorkerSet](old.parent)
			if err != nil {
				t.Fatal(err)
			}
			tc.edit(&set.Spec)
			g := &group{scope: old.scope, parent: encode(set), set: set}
			if err := g.config(); err != nil {
				t.Fatal(err)
			}
			unchanged := tc.action == "None" && tc.change == "Keep"
			if (g.version == old.version) != unchanged {
				t.Fatal("wrong effective revision")
			}
			w := &v1.Worker{Status: v1.WorkerStatus{CurrentRevision: old.version, DataImageDigest: imageDigest(old.image)}}
			action, actions, err := g.planChange(nil, w)
			if err != nil || action != tc.action || actions[tc.component] != tc.change {
				t.Fatalf("action %q, components %v, err %v", action, actions, err)
			}
			if unchanged && g.podHash != old.podHash {
				t.Fatal("spurious replacement")
			}
		})
	}
}

func TestFrozenRevisionRecovery(t *testing.T) {
	g := frozenGroup(t)
	data, err := g.revisionData(g.version)
	if err != nil {
		t.Fatal(err)
	}
	if data["template"] != nil || data["siteSecret"] == nil || data["inputSecret"] == nil {
		t.Fatal("revision index must only reference private inputs")
	}
	g.Controller.HelperImage = "example.invalid/helper@sha256:" + strings.Repeat("d", 64)
	check := &group{scope: g.scope, parent: g.parent, set: g.set}
	if err := check.config(); err != nil || check.version != g.version {
		t.Fatalf("installation default rolled existing group: %v", err)
	}
	live, err := g.get(cms, "site")
	if err != nil {
		t.Fatal(err)
	}
	live.Object["data"] = map[string]any{"manifest.yaml": "private: B\n"}
	if _, err = g.api(cms).Update(g.ctx, live, m.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = check.config(); err != nil || check.version == g.version {
		t.Fatalf("site did not produce a new revision: %v", err)
	}
	if err = check.commitPin(); err != nil {
		t.Fatal(err)
	}
	b := check.version
	live.Object["data"] = map[string]any{"manifest.yaml": "invalid"}
	if _, err = g.api(cms).Update(g.ctx, live, m.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check.configErr = check.config()
	if check.configErr == nil {
		t.Fatal("accepted invalid candidate C")
	}
	for rev, expected := range map[string]string{g.version: "private: value\n", b: "private: B\n"} {
		f, err := check.forRevision(rev)
		if err != nil || f.configErr != nil || string(f.site["manifest.yaml"]) != expected || f.HelperImage != g.HelperImage {
			t.Fatalf("recovery of %q consulted invalid candidate C: %v", rev, err)
		}
	}
	s, err := g.get(secrets, g.revisionName(b)+"-site")
	if err != nil {
		t.Fatal(err)
	}
	if err = g.remove(secrets, s); err != nil {
		t.Fatal(err)
	}
	if _, err = g.forRevision(b); err == nil {
		t.Fatal("substituted live site for missing immutable snapshot")
	}
}

func TestMutableTemplateInputs(t *testing.T) {
	g := frozenGroup(t)
	g.set.Spec.Template.Spec.Volumes = []v.Volume{{Name: "config", VolumeSource: v.VolumeSource{
		ConfigMap: &v.ConfigMapVolumeSource{LocalObjectReference: v.LocalObjectReference{Name: "site"}}}}}
	if err := g.fingerprint(); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("accepted mutable custom mount: %v", err)
	}
	g.set.Spec.Template.Spec.Volumes = nil
	g.set.Spec.Template.Spec.Containers = []v.Container{{Name: "monitor", Image: "example.invalid/monitor:latest"}}
	if err := g.fingerprint(); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("accepted mutable sidecar: %v", err)
	}
}

func TestFrozenEquivalentService(t *testing.T) {
	g := frozenGroup(t)
	before := g.version
	g.set.Spec.API.ServiceTemplate = &v.Service{Spec: v.ServiceSpec{SessionAffinity: v.ServiceAffinityNone}}
	if err := g.fingerprint(); err != nil || g.version != before {
		t.Fatalf("unexpected revision: %v", err)
	}
	if err := g.commitPin(); err != nil {
		t.Fatal(err)
	}
	if g.set.Spec.API.ServiceTemplate != nil {
		t.Fatal("equivalent input replaced the frozen Service template")
	}
}

func TestOrdinalExpansionIdentity(t *testing.T) {
	g := frozenGroup(t)
	g.set.Spec.API.DomainSuffix = "example.org"
	spec := map[string]any{"parentRefs": []any{map[string]any{"name": "public"}}}
	g.set.Spec.API.HTTPRouteTemplate = &v1.RouteTemplate{Spec: spec}
	if err := g.fingerprint(); err != nil {
		t.Fatal(err)
	}
	previous, podHash := g.version, g.podHash
	spec["hostnames"] = []any{"api.lab-0.example.org"}
	if err := g.fingerprint(); err != nil {
		t.Fatal(err)
	}
	if previous == g.version || podHash != g.podHash {
		t.Fatal("wrong identity for a fixed single-ordinal route matching a generated host")
	}
}

func TestHelperAdoptionPinsOnlyTheSelectedBuild(t *testing.T) {
	g := frozenGroup(t)
	old := g.version
	oldHelper := g.HelperImage
	g.parent.Object["status"] = map[string]any{"currentRevision": old}
	adopt := "example.invalid/helper@sha256:" + strings.Repeat("d", 64)
	g.Controller.HelperImage = adopt
	change := func(want string) (*group, error) {
		set, err := decode[v1.WorkerSet](g.parent)
		if err != nil {
			t.Fatal(err)
		}
		set.Spec.HelperImage = want
		next := &group{scope: g.scope, parent: g.parent, set: set}
		return next, next.config()
	}
	if _, err := change(generationA); err == nil {
		t.Fatal("accepted arbitrary helper")
	}
	next, err := change(adopt)
	if err != nil || next.version == old || next.HelperImage != adopt {
		t.Fatal("explicit helper adoption did not change revision", err)
	}
	w := &v1.Worker{Status: v1.WorkerStatus{CurrentRevision: old, DataImageDigest: imageDigest(g.image)}}
	action, plan, err := next.planChange(nil, w)
	if err != nil || action != "Drain" || plan["storage"] != "Keep" || plan["pod"] != "Replace" {
		t.Fatal(action, plan, err)
	}
	if err := next.commitPin(); err != nil {
		t.Fatal(err)
	}
	g.parent = next.parent
	for _, want := range []string{oldHelper, ""} {
		still, err := change(want)
		if err != nil || still.version != old || still.HelperImage != oldHelper {
			t.Fatal("candidate snapshots overwrote the rollback helper", err)
		}
	}
	g.parent.Object["status"] = map[string]any{"currentRevision": next.version}
	g.Controller.HelperImage = "example.invalid/helper@sha256:" + strings.Repeat("e", 64)
	for _, want := range []string{adopt, ""} {
		still, err := change(want)
		if err != nil || still.version != next.version || still.HelperImage != adopt {
			t.Fatal("lost adopted helper when request cleared or installation changed", err)
		}
	}
	if _, err := change(oldHelper); err == nil {
		t.Fatal("accepted unapproved downgrade to the initial helper")
	}
	before, err := next.forRevision(old)
	if err != nil || before.HelperImage != oldHelper {
		t.Fatal("reinterpreted a frozen revision", err)
	}
}

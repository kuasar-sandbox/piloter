// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	"github.com/kuasar-sandbox/piloter/internal/render"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func routeFor(name, host string) *obj {
	x := newObject("HTTPRoute", name, routes)
	x.SetNamespace("lab")
	x.Object["spec"] = map[string]any{
		"parentRefs": []any{map[string]any{"name": "edge", "namespace": "public", "sectionName": "tls"}},
		"hostnames":  []any{host},
	}
	return x
}

func TestCandidateConflictPreservesLivePair(t *testing.T) {
	i, _ := lifecycleFixture(t)
	a, b := routeFor(i.w.Name+"-api", "api.old.domain"), routeFor(i.w.Name+"-proxy", "*.old.domain")
	bind(a, i.x)
	bind(b, i.x)
	y := routeFor("other", "api.new.domain")
	y.SetNamespace("other")
	c := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[resource]string{routes: "HTTPRouteList"}, a, b, y)
	i.Client = c
	plan := &render.Plan{Routes: []*obj{routeFor(a.GetName(), "api.new.domain")}}
	for _, check := range []func(*render.Plan) error{i.checkIngress, i.ingress} {
		err := check(plan)
		if err == nil || !strings.Contains(err.Error(), "other/other") {
			t.Fatalf("conflict missed: %v", err)
		}
	}
	for _, a := range c.Actions() {
		if a.GetVerb() != "list" {
			t.Fatalf("live route mutated for rejected candidate: %s", a.GetVerb())
		}
	}
}

func TestGatewayListenerAndObservedGeneration(t *testing.T) {
	i, _ := lifecycleFixture(t)
	route := routeFor("lab-0-api", "api.lab.example")
	parent := objects(route.Object, "spec", "parentRefs")[0]
	gateway := gvr(routes.Group, routes.Version, "gateways")
	n := newObject("Namespace", "lab", core("namespaces"))
	n.SetLabels(map[string]string{"kubernetes.io/metadata.name": "lab"})
	gw := newObject("Gateway", "edge", gateway)
	gw.SetNamespace("public")
	gw.SetGeneration(2)
	gw.Object["spec"] = map[string]any{"listeners": []any{map[string]any{
		"name": "tls", "protocol": "HTTPS", "hostname": "*.example",
		"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{
			"matchLabels": map[string]any{"kubernetes.io/metadata.name": "lab"},
		}}},
	}}}
	for _, tc := range []struct {
		gen     int64
		section string
		ok      bool
	}{{2, "tls", true}, {1, "tls", false}, {2, "absent", false}} {
		gw.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Programmed", "status": "True", "observedGeneration": tc.gen}}}
		i.Client = fake.NewSimpleDynamicClient(runtime.NewScheme(), n)
		if _, err := i.Client.Resource(gateway).Namespace("public").Create(i.ctx, gw, m.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		parent["sectionName"] = tc.section
		if err := i.checkGateway(route, parent); (err == nil) != tc.ok {
			t.Fatalf("invalid Gateway check %+v: %v", tc, err)
		}
	}
}

func TestRouteRemovalBarrier(t *testing.T) {
	i, _ := lifecycleFixture(t)
	api := routeFor(i.w.Name+"-api", "api.old.domain")
	proxy := routeFor(i.w.Name+"-proxy", "*.old.domain")
	api.SetUID("keep-api")
	proxy.SetUID("remove-proxy")
	for _, r := range []*obj{api, proxy} {
		bind(r, i.x)
		if _, err := i.create(routes, r); err != nil {
			t.Fatal(err)
		}
	}
	s := &i.w.Status
	s.API.RouteName = api.GetName()
	// Older controllers could already have dropped the proxy from status.
	// An unrelated peer must not count this Worker as safe to disrupt.
	if err := i.routeRemovalBarrier(nil); err == nil || len(s.RemovingRoutes) != 0 {
		t.Fatal("read-only check did not flag stale owned route", err)
	}
	s.Proxy.RouteName = proxy.GetName()
	plan := &render.Plan{Routes: []*obj{api}}
	if err := i.routeRemovalBarrier(plan); err == nil || s.RemovingRoutes[proxy.GetName()] != proxy.GetUID() {
		t.Fatal("did not stage the exact obsolete UID")
	}
	if old, _ := i.get(routes, proxy.GetName()); old == nil {
		t.Fatal("deleted before UID was recorded")
	}
	if err := i.routeRemovalBarrier(plan); err == nil {
		t.Fatal("DELETE response treated as confirmed absence")
	}
	if old, _ := i.get(routes, proxy.GetName()); old != nil {
		t.Fatal("expected obsolete proxy to be deleted")
	}
	if old, _ := i.get(routes, api.GetName()); old == nil || old.GetUID() != api.GetUID() {
		t.Fatal("kept API route was deleted")
	}
	for _, owned := range []bool{true, false} {
		replacement := proxy.DeepCopy()
		replacement.SetUID("unexpected")
		if !owned {
			replacement.SetOwnerReferences(nil)
		}
		if _, err := i.create(routes, replacement); err != nil {
			t.Fatal(err)
		}
		if err := i.routeRemovalBarrier(plan); err == nil || s.RemovingRoutes[proxy.GetName()] != proxy.GetUID() {
			t.Fatal("accepted changed route identity")
		}
		if old, _ := i.get(routes, proxy.GetName()); old == nil || old.GetUID() != replacement.GetUID() {
			t.Fatal("deleted replacement route")
		}
		if err := i.remove(routes, replacement); err != nil {
			t.Fatal(err)
		}
	}
	if err := i.routeRemovalBarrier(plan); err != nil || len(s.RemovingRoutes) != 0 {
		t.Fatal("cleanup did not converge", err)
	}
}

func TestRouteRemovalRollback(t *testing.T) {
	i, _ := lifecycleFixture(t)
	route := routeFor(i.w.Name+"-proxy", "*.old.domain")
	route.SetUID("original")
	bind(route, i.x)
	if _, err := i.create(routes, route); err != nil {
		t.Fatal(err)
	}
	for _, terminating := range []bool{false, true} {
		if err := i.routeRemovalBarrier(&render.Plan{}); err == nil {
			t.Fatal("missing route removal intent")
		}
		if terminating {
			now := m.Now()
			route.SetDeletionTimestamp(&now)
			if _, err := i.api(routes).Update(i.ctx, route, m.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		err := i.routeRemovalBarrier(&render.Plan{Routes: []*obj{route}})
		if (err != nil) != terminating || (len(i.w.Status.RemovingRoutes) != 0) != terminating {
			t.Fatal("rollback must wait for an in-progress deletion only", err)
		}
	}
}

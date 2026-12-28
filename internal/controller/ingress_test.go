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

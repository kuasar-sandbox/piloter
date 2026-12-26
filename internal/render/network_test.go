// SPDX-License-Identifier: Apache-2.0

package render

import (
	"bytes"
	"encoding/json"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func routeSet() *v1.WorkerSet {
	set := sample()
	set.Spec.API.DomainSuffix = "workers.example.com"
	for _, e := range []*v1.Endpoint{&set.Spec.API, &set.Spec.Proxy} {
		e.HTTPRouteTemplate = &v1.RouteTemplate{Spec: map[string]any{"parentRefs": []any{map[string]any{"name": "pilot", "namespace": "pilot-system"}}}}
	}
	return set
}

func TestGateway(t *testing.T) {
	s := routeSet()
	s.Spec.API.ServiceTemplate = &v.Service{Spec: v.ServiceSpec{Type: v.ServiceTypeClusterIP, Ports: []v.ServicePort{
		{Name: "metrics", Port: 9000},
		{Name: "api", Port: 8080, TargetPort: intstr.FromInt32(3000)},
	}}}
	s.Spec.API.HTTPRouteTemplate.Spec["rules"] = []any{
		map[string]any{"filters": []any{map[string]any{"type": "RequestRedirect", "requestRedirect": map[string]any{"scheme": "https"}}}},
		map[string]any{"matches": []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/"}}}},
		map[string]any{"backendRefs": []any{map[string]any{"name": "lab-0-api", "port": 8080, "weight": 3}}},
	}
	p := plan(t, s, defaults())
	if len(p.Routes) != 2 || p.API.Hostname != "api.lab-0.workers.example.com" || p.Proxy.Hostname != "*.lab-0.workers.example.com" || p.Proxy.ServiceName != "lab-0-proxy" || p.API.Address != "http://lab-0-api.research.svc:8080" {
		t.Fatalf("bad public endpoints: %+v %+v", p.API, p.Proxy)
	}
	if p.Services[0].Spec.ClusterIP != "" || p.Services[1].Spec.ClusterIP != "None" || !bytes.Contains(p.Conductor, []byte("domain: lab-0.workers.example.com")) {
		t.Fatalf("unexpected gateway service or domain")
	}
	rules := p.Routes[0].Object["spec"].(map[string]any)["rules"].([]any)
	if _, ok := rules[0].(map[string]any)["backendRefs"]; ok {
		t.Fatal("redirect acquired a backend")
	}
	for _, rule := range rules[1:] {
		refs := rule.(map[string]any)["backendRefs"].([]any)
		ref := refs[0].(map[string]any)
		if len(refs) != 1 || ref["name"] != "lab-0-api" || ref["port"] != int64(8080) {
			t.Fatalf("bad backend: %v", refs)
		}
	}
	empty, data := "", "data"
	s.Spec.API.DomainPrefix = &empty
	s.Spec.Proxy.DomainPrefix = &data
	p = plan(t, s, defaults())
	if p.API.Hostname != "lab-0.workers.example.com" || p.Proxy.Hostname != "*.data.lab-0.workers.example.com" || !bytes.Contains(p.Conductor, []byte("domain: data.lab-0.workers.example.com")) {
		t.Fatal("prefix not applied")
	}
}

func TestInvalidGateway(t *testing.T) {
	named := routeSet()
	named.Spec.Template.Spec.Containers = []v.Container{{Name: "worker", Ports: []v.ContainerPort{{Name: "admin", ContainerPort: 9444}}}}
	named.Spec.API.ServiceTemplate = &v.Service{Spec: v.ServiceSpec{Ports: []v.ServicePort{{Name: "extra", Port: 8443, TargetPort: intstr.FromString("admin")}}}}
	if err := Validate(named, defaults()); err == nil {
		t.Fatal("management port must remain private")
	}
	for _, bad := range []string{
		`{"domainSuffix":"bad_name.example.com"}`,
		`{"serviceTemplate":{"spec":{"publishNotReadyAddresses":true}}}`,
		`{"serviceTemplate":{"spec":{"selector":{"app":"other"}}}}`,
		`{"serviceTemplate":{"spec":{"type":"ExternalName"}}}`,
		`{"serviceTemplate":{"spec":{"clusterIP":"None","ports":[{"name":"api","port":8080}]}}}`,
		`{"serviceTemplate":{"spec":{"ports":[{"name":"api","targetPort":3001}]}}}`,
		`{"serviceTemplate":{"spec":{"ports":[{"name":"metrics","port":8443,"targetPort":9444}]}}}`,
		`{"httpRouteTemplate":{"spec":{"parentRefs":[]}}}`,
		`{"httpRouteTemplate":{"spec":{"hostnames":[]}}}`,
		`{"httpRouteTemplate":{"spec":{"rules":[{"backendRefs":[{"name":"lab-1-api","port":3000}]}]}}}`,
		`{"httpRouteTemplate":{"spec":{"rules":[{"backendRefs":[{"name":"lab-0-api","port":9444}]}]}}}`,
		`{"httpRouteTemplate":{"spec":{"rules":[{"filters":[{"type":"RequestMirror"}]}]}}}`,
	} {
		s := routeSet()
		if err := json.Unmarshal([]byte(bad), &s.Spec.API); err != nil {
			t.Fatal(err)
		}
		if err := Validate(s, defaults()); err == nil {
			t.Errorf("accepted invalid endpoint: %s", bad)
		}
	}
	s := routeSet()
	s.Spec.API.HTTPRouteTemplate.Spec["hostnames"] = []any{"fixed.workers.example.com"}
	plan(t, s, defaults())
	n := int32(2)
	s.Spec.Replicas = &n
	if err := Validate(s, defaults()); err == nil {
		t.Error("fixed hostname must prevent reuse across replicas")
	}
}

func TestNativeArea(t *testing.T) {
	set := sample()
	raw := `{"areas":[
        {"vni":1,"pools":[{"name":"public","maxConnections":4096}],
         "acl":[{"destination":["203.0.113.0/24"],"protocol":["tcp"],"ports":["443","8000-8080"],"action":"allow"},{"action":"deny"}],
         "dnat":[{"pool":"public","target":"10.0.0.1","targetPort":9090,"protocol":"udp","ports":53}]},
        {"vni":2,"routes":[]},
        {"vni":3,"pools":[{"name":"a"},{"name":"b"}],"routes":[{"pool":"a","destination":"203.0.113.1-203.0.113.5"}]}
    ]}`
	if err := json.Unmarshal([]byte(raw), &set.Spec.Egress); err != nil {
		t.Fatal(err)
	}
	p := plan(t, set, defaults())
	if len(p.Egress.VNIs) != 3 || p.Egress.TransitGatewayIP != TransitGatewayIP || bytes.Contains(p.Areas, []byte("interface")) {
		t.Fatalf("bad egress: %s", p.Areas)
	}
	var out struct{ Areas []map[string]any }
	if err := json.Unmarshal(p.Areas, &out); err != nil {
		t.Fatal(err)
	}
	if _, exists := out.Areas[0]["routes"]; exists || len(out.Areas[1]["routes"].([]any)) != 0 {
		t.Fatalf("implicit and explicit routes confused: %s", p.Areas)
	}
	for _, k := range []string{`"max_connections":4096`, `"target_port":9090`, `"action":"deny"`} {
		if !bytes.Contains(p.Areas, []byte(k)) {
			t.Errorf("missing %s in %s", k, p.Areas)
		}
	}
}

func TestInvalidArea(t *testing.T) {
	for _, bad := range []string{
		`[{"vni":0}]`, `[{"vni":16777216}]`, `[{"vni":7},{"vni":7}]`,
		`[{"vni":1,"pools":[{"name":"p"},{"name":"p"}]}]`,
		`[{"vni":1,"pools":[{"name":"p"},{"name":"q"}]}]`,
		`[{"vni":1,"routes":[{"pool":"other","destination":"10.0.0.0/8"}]}]`,
		`[{"vni":1,"acl":[{"action":"allow","destination":"not-an-ip"}]}]`,
		`[{"vni":1,"acl":[{"action":"allow","protocol":"icmp","ports":443}]}]`,
		`[{"vni":1,"acl":[{"action":"deny","ports":"80-75"}]}]`,
		`[{"vni":1,"acl":[{"action":"deny","wrong":"10.0.0.1"}]}]`,
		`[{"vni":1,"dnat":[{"pool":"other","target":"10.0.0.1"}]}]`,
	} {
		set := sample()
		if err := json.Unmarshal([]byte(bad), &set.Spec.Egress.Areas); err != nil {
			t.Fatal(err)
		}
		if err := Validate(set, defaults()); err == nil {
			t.Errorf("accepted invalid area: %s", bad)
		}
	}
}

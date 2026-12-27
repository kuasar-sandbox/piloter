// SPDX-License-Identifier: Apache-2.0

package render

import (
	"encoding/json"
	"fmt"
	"strings"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	kjson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation"
)

type endpoint struct {
	v1.Endpoint
	role     string
	listener int32
	status   *v1.EndpointStatus
}

// endpoints uses the service port, never a targetPort or an array index, as
// the HTTPRoute backend. The data domain is also used in Conductor's replies.
func (p *Plan) endpoints(set *v1.WorkerSet, name string) (string, error) {
	api, proxy := set.Spec.API, set.Spec.Proxy
	if api.DomainSuffix == "" {
		api.DomainSuffix = proxy.DomainSuffix
	}
	if proxy.DomainSuffix == "" {
		proxy.DomainSuffix = api.DomainSuffix
	}
	domain := ""
	hostRoles := map[string]string{}
	for _, e := range []endpoint{{api, "api", 3000, &p.API}, {proxy, "proxy", 3001, &p.Proxy}} {
		sv, port, err := e.service(name+"-"+e.role, set.Namespace)
		if err != nil {
			return "", fmt.Errorf("spec.%s.serviceTemplate: %w", e.role, err)
		}
		for _, port := range sv.Spec.Ports {
			if err := validateTarget(port, p.Pod.Spec, set.Spec.Count(), sv.Spec.Type); err != nil {
				return "", fmt.Errorf("spec.%s.serviceTemplate: port %q: %w", e.role, port.Name, err)
			}
		}
		p.Services = append(p.Services, sv)
		e.status.ServiceName = sv.Name
		e.status.Address = fmt.Sprintf("http://%s.%s.svc:%d", sv.Name, sv.Namespace, port)
		host, err := e.hostname(name)
		if err != nil {
			return "", fmt.Errorf("spec.%s: %w", e.role, err)
		}
		if e.role == "proxy" {
			domain = strings.TrimPrefix(host, "*.")
		}
		if e.HTTPRouteTemplate == nil {
			continue
		}
		route, hosts, err := e.route(sv, port, host, set.Spec.Count())
		if err != nil {
			return "", fmt.Errorf("spec.%s.httpRouteTemplate: %w", e.role, err)
		}
		for _, h := range hosts {
			if prev := hostRoles[h]; prev != "" {
				return "", fmt.Errorf("hostname %q repeated for %s and %s", h, prev, e.role)
			}
			hostRoles[h] = e.role
		}
		e.status.Hostname = hosts[0]
		e.status.RouteName = route.GetName()
		if e.role == "proxy" {
			// An explicit wildcard may supply the data domain in lieu of suffix.
			for _, h := range hosts {
				if !strings.HasPrefix(h, "*.") {
					continue
				}
				if domain != "" && "*."+domain != h {
					return "", fmt.Errorf("proxy hostname %q conflicts with data domain %q", h, domain)
				}
				domain = h[2:]
				e.status.Hostname = h
			}
			if domain == "" || e.status.Hostname != "*."+domain {
				return "", fmt.Errorf("proxy route needs a wildcard hostname for the data domain")
			}
		}
		p.Routes = append(p.Routes, route)
	}
	return domain, nil
}

// A Service may address the same container port by name, number or implicit
// targetPort. None of the public endpoints may publish the operator channel.
func validateTarget(port corev1.ServicePort, pod corev1.PodSpec, replicas int32, typ corev1.ServiceType) error {
	if !protocolOK(port.Protocol) {
		return fmt.Errorf("invalid protocol %q", port.Protocol)
	}
	if port.NodePort != 0 && (replicas > 1 || typ == corev1.ServiceTypeClusterIP || port.NodePort < 1 || port.NodePort > 65535) {
		return fmt.Errorf("invalid or shared nodePort")
	}
	target := port.TargetPort.IntVal
	if port.TargetPort.Type == intstr.String {
		for index, containers := range [][]corev1.Container{pod.Containers, pod.InitContainers} {
			for _, c := range containers {
				if index == 1 && (c.RestartPolicy == nil || *c.RestartPolicy != corev1.ContainerRestartPolicyAlways) {
					continue
				}
				for _, p := range c.Ports {
					proto := p.Protocol
					if proto == "" {
						proto = corev1.ProtocolTCP
					}
					if p.Name == port.TargetPort.StrVal && port.Protocol == proto {
						if target != 0 && target != p.ContainerPort {
							return fmt.Errorf("ambiguous named targetPort %q", p.Name)
						}
						target = p.ContainerPort
					}
				}
			}
		}
		if target == 0 || port.TargetPort.StrVal == "" {
			return fmt.Errorf("unknown named targetPort %q", port.TargetPort.StrVal)
		}
	} else if target == 0 {
		target = port.Port
	}
	if target < 1 || target > 65535 || target == 9444 {
		return fmt.Errorf("invalid or private targetPort %d", target)
	}
	return nil
}

func (e endpoint) hostname(name string) (string, error) {
	prefix := ""
	if e.role == "api" {
		prefix = "api"
	}
	if e.DomainPrefix != nil {
		prefix = *e.DomainPrefix
	}
	if e.DomainSuffix == "" {
		if e.DomainPrefix != nil && prefix != "" {
			return "", fmt.Errorf("domainPrefix requires domainSuffix")
		}
		return "", nil
	}
	if !validDomain(e.DomainSuffix) || (prefix != "" && !validDomain(prefix)) {
		return "", fmt.Errorf("invalid domain prefix or suffix")
	}
	host := name + "." + e.DomainSuffix
	if prefix != "" {
		host = prefix + "." + host
	}
	if !validDomain(host) {
		return "", fmt.Errorf("invalid generated hostname %q", host)
	}
	if e.role == "proxy" {
		host = "*." + host
	}
	return host, nil
}

func validDomain(h string) bool {
	if len(validation.IsDNS1123Subdomain(h)) != 0 {
		return false
	}
	for _, part := range strings.Split(h, ".") {
		if len(part) > 63 {
			return false
		}
	}
	return true
}

func (e endpoint) service(name, ns string) (*corev1.Service, int32, error) {
	svc := &corev1.Service{}
	if e.ServiceTemplate != nil {
		svc = e.ServiceTemplate.DeepCopy()
	}
	if err := checkMeta(svc.ObjectMeta, "serviceTemplate"); err != nil {
		return nil, 0, err
	}
	s := &svc.Spec
	if len(s.Selector) > 0 || s.PublishNotReadyAddresses {
		return nil, 0, fmt.Errorf("selector and endpoint readiness are managed by Pilot")
	}
	if s.Type == corev1.ServiceTypeExternalName || s.ExternalName != "" {
		return nil, 0, fmt.Errorf("externalName cannot select a Worker")
	}
	switch s.Type {
	case "", corev1.ServiceTypeClusterIP, corev1.ServiceTypeNodePort, corev1.ServiceTypeLoadBalancer:
	default:
		return nil, 0, fmt.Errorf("invalid Service type %q", s.Type)
	}
	if len(s.ClusterIPs) > 0 || (s.ClusterIP != "" && s.ClusterIP != corev1.ClusterIPNone) {
		return nil, 0, fmt.Errorf("fixed virtual IPs cannot be reused across Workers; use type ClusterIP without a fixed address")
	}
	if s.ClusterIP == corev1.ClusterIPNone && s.Type != "" && s.Type != corev1.ServiceTypeClusterIP {
		return nil, 0, fmt.Errorf("headless Service requires type ClusterIP")
	}
	svc.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}
	svc.ObjectMeta = metadata(svc.ObjectMeta, name, ns)
	svc.Status = corev1.ServiceStatus{}
	s.Selector = map[string]string{PodUIDLabel: "pending"}
	var main int32
	seen := map[string]bool{}
	remap := false
	for i := range s.Ports {
		port := &s.Ports[i]
		if len(validation.IsDNS1123Label(port.Name)) > 0 || seen[port.Name] {
			return nil, 0, fmt.Errorf("invalid or duplicate port name %q", port.Name)
		}
		seen[port.Name] = true
		if port.Protocol == "" {
			port.Protocol = corev1.ProtocolTCP
		}
		if port.Name == e.role {
			if port.Port == 0 {
				port.Port = e.listener
			}
			if port.TargetPort == (intstr.IntOrString{}) {
				port.TargetPort = intstr.FromInt32(e.listener)
			}
			if port.Protocol != corev1.ProtocolTCP || port.TargetPort != intstr.FromInt32(e.listener) {
				return nil, 0, fmt.Errorf("%s port must target TCP %d", e.role, e.listener)
			}
			main = port.Port
		}
		if port.Port < 1 || port.Port > 65535 {
			return nil, 0, fmt.Errorf("invalid port %d", port.Port)
		}
		if port.TargetPort != (intstr.IntOrString{}) && port.TargetPort != intstr.FromInt32(port.Port) {
			remap = true
		}
	}
	if main == 0 {
		main = e.listener
		s.Ports = append(s.Ports, corev1.ServicePort{Name: e.role, Port: e.listener, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(e.listener)})
	}
	// Include the generated listener when checking for duplicate ports.
	addresses := map[string]bool{}
	for _, p := range s.Ports {
		addr := fmt.Sprintf("%d/%s", p.Port, p.Protocol)
		if addresses[addr] {
			return nil, 0, fmt.Errorf("duplicate port %s", addr)
		}
		addresses[addr] = true
	}
	if s.ClusterIP == corev1.ClusterIPNone && remap {
		return nil, 0, fmt.Errorf("headless Service cannot translate ports")
	}
	if s.Type == "" {
		s.Type = corev1.ServiceTypeClusterIP
		if !remap {
			s.ClusterIP = corev1.ClusterIPNone
		}
	}
	return svc, main, nil
}

func (e endpoint) route(svc *corev1.Service, port int32, host string, replicas int32) (*unstructured.Unstructured, []string, error) {
	t := e.HTTPRouteTemplate
	if err := checkMeta(t.ObjectMeta, "httpRouteTemplate"); err != nil {
		return nil, nil, err
	}
	// Preserve integral port numbers when moving arbitrary filters into an
	// Unstructured. This also takes a private copy of the user's rule arrays.
	raw, err := json.Marshal(t.Spec)
	if err != nil {
		return nil, nil, err
	}
	var spec map[string]any
	if err = kjson.Unmarshal(raw, &spec); err != nil {
		return nil, nil, err
	}
	parents, ok := spec["parentRefs"].([]any)
	if !ok || len(parents) == 0 {
		return nil, nil, fmt.Errorf("spec.parentRefs must reference a Gateway")
	}
	for _, v := range parents {
		ref, _ := v.(map[string]any)
		if n, _ := ref["name"].(string); n == "" || !matches(ref, "kind", "Gateway") || !matches(ref, "group", "gateway.networking.k8s.io") {
			return nil, nil, fmt.Errorf("only named Gateway parents are supported")
		}
	}
	var hosts []string
	if rawHosts, supplied := spec["hostnames"]; supplied {
		if replicas > 1 {
			return nil, nil, fmt.Errorf("fixed hostnames cannot be shared by multiple Workers")
		}
		hs, _ := rawHosts.([]any)
		if len(hs) == 0 {
			return nil, nil, fmt.Errorf("explicit hostnames must not be empty")
		}
		for _, v := range hs {
			h, _ := v.(string)
			if len(h) > 253 || !validDomain(strings.TrimPrefix(h, "*.")) || (e.role == "api" && strings.HasPrefix(h, "*.")) {
				return nil, nil, fmt.Errorf("invalid %s hostname %q", e.role, h)
			}
			hosts = append(hosts, h)
		}
	} else {
		if host == "" || len(host) > 253 {
			return nil, nil, fmt.Errorf("missing or invalid generated hostname: specify domainSuffix")
		}
		spec["hostnames"] = []any{host}
		hosts = []string{host}
	}
	if _, ok := spec["rules"]; !ok {
		spec["rules"] = []any{map[string]any{}}
	}
	rules, _ := spec["rules"].([]any)
	forward := false
	for i, entry := range rules {
		r, ok := entry.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("rules[%d] must be an object", i)
		}
		redirect := false
		if filters, ok := r["filters"].([]any); ok {
			for _, filter := range filters {
				f, _ := filter.(map[string]any)
				switch f["type"] {
				case "RequestRedirect":
					redirect = true
				case "RequestMirror", "ExtensionRef":
					return nil, nil, fmt.Errorf("rules[%d]: external routing filters must be managed separately", i)
				}
			}
		}
		refs, supplied := r["backendRefs"]
		if redirect {
			if supplied {
				return nil, nil, fmt.Errorf("rules[%d]: redirects cannot specify backends", i)
			}
			continue
		}
		if !supplied {
			r["backendRefs"] = []any{map[string]any{"name": svc.Name, "port": int64(port)}}
			forward = true
			continue
		}
		list, ok := refs.([]any)
		if !ok {
			return nil, nil, fmt.Errorf("rules[%d].backendRefs must be an array", i)
		}
		if len(list) > 0 && replicas > 1 {
			return nil, nil, fmt.Errorf("rules[%d]: omit fixed backendRefs for multiple Workers", i)
		}
		for _, item := range list {
			ref, _ := item.(map[string]any)
			if ref["name"] != svc.Name || ref["port"] != int64(port) || !matches(ref, "namespace", svc.Namespace) || !matches(ref, "group", "") || !matches(ref, "kind", "Service") {
				return nil, nil, fmt.Errorf("rules[%d] must target Service %s:%d in the same namespace", i, svc.Name, port)
			}
			if weight, ok := ref["weight"]; !ok || weight != int64(0) {
				forward = true
			}
		}
	}
	if !forward {
		return nil, nil, fmt.Errorf("at least one rule must forward to the Worker")
	}
	route := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute", "spec": spec}}
	route.SetName(svc.Name)
	route.SetNamespace(svc.Namespace)
	route.SetAnnotations(t.Annotations)
	route.SetLabels(t.Labels)
	return route, hosts, nil
}

func matches(m map[string]any, key, want string) bool {
	x, ok := m[key]
	return !ok || x == want
}

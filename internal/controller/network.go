// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/api/meta"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	u "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

func (i *instance) network(p *render.Plan) error {
	x := newObject("ConfigMap", i.id()+"-areas", cms)
	x.Object["data"] = map[string]any{"areas.json": string(p.Areas)}
	old, err := i.owned(cms, x, i.x)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(x.Object["data"], old.Object["data"]) {
		old.Object["data"] = x.Object["data"]
		_, err = i.api(cms).Update(i.ctx, old, m.UpdateOptions{})
	}
	return err
}
func (i *instance) detach(uid types.UID) error {
	if i.p != nil && i.p.GetLabels()[management.Label] == string(uid) {
		x, err := i.patch(pods, i.p, map[string]any{"labels": map[string]any{management.Label: nil}})
		if err != nil {
			return err
		}
		i.p = x
	}
	var pending error
	for _, role := range []string{"api", "proxy"} {
		name := i.w.Name + "-" + role
		svc, err := i.get(services, name)
		if err != nil {
			return err
		}
		if svc == nil {
			continue
		}
		if err = checkOwner(svc, i.x); err != nil {
			return err
		}
		old, _, _ := u.NestedString(svc.Object, "spec", "selector", management.Label)
		if old == string(uid) {
			u.SetNestedStringMap(svc.Object, map[string]string{management.Label: "pending", workerID: string(i.w.UID)}, "spec", "selector")
			if _, err = i.api(services).Update(i.ctx, svc, m.UpdateOptions{}); err != nil {
				return err
			}
		}
		copies, err := i.list(slicesAPI, "kubernetes.io/service-name="+name)
		if err != nil {
			return err
		}
		for j := range copies {
			for _, ep := range objects(copies[j].Object, "endpoints") {
				target, _, _ := u.NestedString(ep, "targetRef", "uid")
				ready, found, _ := u.NestedBool(ep, "conditions", "ready")
				if target == string(uid) && (ready || !found) {
					pending = fmt.Errorf("%s still has endpoints", name)
				}
			}
		}
	}
	return pending
}

// A deleted route can still reference the stable Service name until its
// finalizers complete. Persist the original UID before DELETE and check both
// names even if an older operator already cleared the route status. A nil
// plan is a read-only check for a peer or a recovering execution.
func (i *instance) routeRemovalBarrier(p *render.Plan) error {
	s := &i.w.Status
	if p == nil && len(s.RemovingRoutes) != 0 {
		return fmt.Errorf("waiting for HTTPRoute removal")
	}
	var waiting error
	for _, role := range []string{"proxy", "api"} {
		name := i.w.Name + "-" + role
		id := s.RemovingRoutes[name]
		previous := name == s.API.RouteName || name == s.Proxy.RouteName
		wanted := previous
		if p != nil {
			wanted = routeNamed(p, name) != nil
		}
		if wanted && id == "" {
			continue
		}
		old, err := i.get(routes, name)
		if err != nil {
			return err
		}
		if old == nil { // Includes clusters without the optional Gateway API.
			delete(s.RemovingRoutes, name)
			continue
		}
		if !m.IsControlledBy(old, i.x) {
			if previous || id != "" {
				return fmt.Errorf("HTTPRoute %s changed owner during removal", name)
			}
			continue
		}
		if p == nil {
			return fmt.Errorf("unexpected owned HTTPRoute %s", name)
		}
		if id != "" && old.GetUID() != id {
			return fmt.Errorf("HTTPRoute %s changed UID during removal", name)
		}
		if wanted && old.GetDeletionTimestamp() == nil {
			// A rollback cancelled the removal before DELETE was accepted.
			delete(s.RemovingRoutes, name)
			continue
		}
		if id == "" {
			if s.RemovingRoutes == nil {
				s.RemovingRoutes = make(map[string]types.UID)
			}
			s.RemovingRoutes[name] = old.GetUID()
		} else if old.GetDeletionTimestamp() == nil {
			if err := i.remove(routes, old); err != nil {
				return err
			}
		}
		waiting = fmt.Errorf("waiting for HTTPRoute %s (%s) removal, finalizers %v", name, old.GetUID(), old.GetFinalizers())
	}
	return waiting
}

func (i *instance) endpoints(p *render.Plan, uid string) error {
	s := &i.w.Status
	cleanup := i.routeRemovalBarrier(p)
	if cleanup != nil {
		condition(&s.Conditions, i.w.Generation, "GatewayReady", false, "RemovingRoutes", cleanup.Error())
		if uid != "pending" {
			if len(s.RemovingRoutes) != 0 {
				if err := i.detach(i.p.GetUID()); err != nil {
					return err
				}
			}
			return cleanup
		}
	}
	if uid != "pending" && i.p.GetLabels()[management.Label] != uid {
		if _, err := i.patch(pods, i.p, map[string]any{"labels": map[string]string{management.Label: uid}}); err != nil {
			return err
		}
	}
	for _, svc := range p.Services {
		svc.Spec.Selector = map[string]string{management.Label: uid, workerID: string(i.w.UID), setID: string(i.set.UID)}
		x := encode(svc)
		x.SetKind("Service")
		x.SetAPIVersion("v1")
		old, err := i.owned(services, x, i.x)
		if err != nil {
			return err
		}
		existing, err := decode[v.Service](old)
		if err != nil {
			return err
		}
		if (existing.Spec.ClusterIP == "None") != (svc.Spec.ClusterIP == "None") {
			// A Service cannot change between headless and virtual IP in place.
			// Recreate only after maintenance or an ordered Pod replacement.
			if uid == "pending" && i.p == nil {
				if err := i.remove(services, old); err != nil {
					return err
				}
				return fmt.Errorf("replacing stopped Worker Service %s", svc.Name)
			}
			return fmt.Errorf("%s requires Worker maintenance to replace the Service", svc.Name)
		}
		if err = i.updateSpec(services, x, old); err != nil {
			return err
		}
	}
	// A replacement may start behind pending selectors. Do not lose the
	// previous names or publish the new route pair while cleanup is pending.
	if cleanup != nil {
		return nil
	}
	s.API = p.API
	s.Proxy = p.Proxy
	if len(p.Routes) == 0 {
		meta.RemoveStatusCondition(&s.Conditions, "GatewayReady")
		return nil
	}
	if err := i.ingress(p); err != nil {
		if p.API.RouteName != "" && p.Proxy.RouteName != "" {
			exact, lookup := i.get(routes, p.API.RouteName)
			if lookup == nil && (exact == nil || !m.IsControlledBy(exact, i.x) || !resolved(exact)) {
				wildcard, lookup := i.get(routes, p.Proxy.RouteName)
				if lookup == nil && wildcard != nil && m.IsControlledBy(wildcard, i.x) {
					if removeErr := i.remove(routes, wildcard); removeErr != nil {
						return removeErr
					}
				}
			}
		}
		condition(&s.Conditions, i.w.Generation, "GatewayReady", false, "WaitingForRoutes", err.Error())
		return nil
	}
	for _, route := range p.Routes {
		if err := i.checkBackend(route.GetName()); err != nil {
			condition(&s.Conditions, i.w.Generation, "GatewayReady", false, "WaitingForBackend", err.Error())
			return nil
		}
	}
	condition(&s.Conditions, i.w.Generation, "GatewayReady", true, "Resolved", "target parents accepted routes to worker-specific backends")
	return nil
}
func (i *instance) updateSpec(r resource, x, old *obj) error {
	// API defaulting adds values such as clusterIPs and route filter defaults.
	// Keep the accepted shape and reconcile if either desired or live data changed.
	labels, a := old.GetLabels(), old.GetAnnotations()
	accepted := digest(old.Object["spec"])
	h := i.prepareUpdate(r, x, old)
	if a[prefix+"desired"] == h && a[prefix+"accepted"] == accepted &&
		maps.Equal(a, old.GetAnnotations()) && maps.Equal(labels, old.GetLabels()) {
		return nil
	}
	updated, err := i.api(r).Update(i.ctx, old, m.UpdateOptions{FieldValidation: m.FieldValidationStrict})
	if err != nil {
		return err
	}
	_, err = i.patch(r, updated, map[string]any{"annotations": map[string]string{prefix + "desired": h, prefix + "accepted": digest(updated.Object["spec"])}})
	return err
}

// Keep a list of the keys previously supplied by Pilot, so removing a key in
// either template also removes it from the object without erasing independent
// metadata from the Gateway controller, cloud provider, etc.
func (i *instance) prepareUpdate(r resource, x, old *obj) string {
	const managed = prefix + "managed-metadata"
	type keys struct{ Labels, Annotations []string }
	var previous keys
	_ = json.Unmarshal([]byte(old.GetAnnotations()[managed]), &previous)
	merge := func(live, desired map[string]string, remove []string) map[string]string {
		if live == nil {
			live = map[string]string{}
		}
		for _, k := range remove {
			delete(live, k)
		}
		maps.Copy(live, desired)
		return live
	}
	h := digest([]any{x.Object["spec"], x.GetLabels(), x.GetAnnotations()})
	metadata, _ := json.Marshal(keys{slices.Sorted(maps.Keys(x.GetLabels())), slices.Sorted(maps.Keys(x.GetAnnotations()))})
	a := merge(old.GetAnnotations(), x.GetAnnotations(), previous.Annotations)
	a[managed] = string(metadata)
	old.SetAnnotations(a)
	old.SetLabels(merge(old.GetLabels(), x.GetLabels(), previous.Labels))
	if r == services {
		live := old.Object["spec"].(map[string]any)
		incoming := x.Object["spec"].(map[string]any)
		for _, k := range []string{"clusterIP", "clusterIPs", "ipFamilies", "ipFamilyPolicy"} {
			if _, ok := incoming[k]; !ok && live[k] != nil {
				incoming[k] = live[k]
			}
		}
	}
	old.Object["spec"] = x.Object["spec"]
	return h
}
func objects(data map[string]any, path ...string) []map[string]any {
	xs, _, _ := u.NestedSlice(data, path...)
	var out []map[string]any
	for _, v := range xs {
		if x, ok := v.(map[string]any); ok {
			out = append(out, x)
		}
	}
	return out
}
func gateway(parent map[string]any, ns string) string {
	if s, _ := parent["namespace"].(string); s != "" {
		ns = s
	}
	return ns + "/" + fmt.Sprint(parent["name"])
}
func overlap(a, b map[string]any, ans, bns string) bool {
	if gateway(a, ans) != gateway(b, bns) {
		return false
	}
	for _, key := range []string{"sectionName", "port"} {
		if a[key] != nil && b[key] != nil && a[key] != b[key] {
			return false
		}
	}
	return true
}
func hostCollision(a, b string) bool {
	if a == b || a == "" || b == "" {
		return true
	}
	return strings.HasPrefix(a, "*.") && strings.HasSuffix(b, a[1:]) || strings.HasPrefix(b, "*.") && strings.HasSuffix(a, b[1:])
}
func conflict(x, y *obj) bool {
	a, _, _ := u.NestedStringSlice(x.Object, "spec", "hostnames")
	b, _, _ := u.NestedStringSlice(y.Object, "spec", "hostnames")
	if len(b) == 0 {
		b = []string{""}
	}
	for _, p := range objects(x.Object, "spec", "parentRefs") {
		for _, q := range objects(y.Object, "spec", "parentRefs") {
			if !overlap(p, q, x.GetNamespace(), y.GetNamespace()) {
				continue
			}
			for _, h := range a {
				for _, k := range b {
					if hostCollision(h, k) {
						return true
					}
				}
			}
		}
	}
	return false
}
func resolved(x *obj) bool {
	if x.GetDeletionTimestamp() != nil {
		return false
	}
	expected := objects(x.Object, "spec", "parentRefs")
	if len(expected) == 0 {
		return false
	}
	for _, parent := range expected {
		found := false
		for _, p := range objects(x.Object, "status", "parents") {
			q, ok := p["parentRef"].(map[string]any)
			if !ok || gateway(parent, x.GetNamespace()) != gateway(q, x.GetNamespace()) || parent["sectionName"] != q["sectionName"] || parent["port"] != q["port"] {
				continue
			}
			flags := map[any]bool{}
			for _, c := range objects(p, "conditions") {
				if c["status"] == "True" && c["observedGeneration"] == x.GetGeneration() {
					flags[c["type"]] = true
				}
			}
			if flags["Accepted"] && flags["ResolvedRefs"] {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
func (i *instance) ingress(p *render.Plan) error {
	all, err := i.Client.Resource(routes).List(i.ctx, m.ListOptions{})
	if err != nil {
		return err
	}
	for _, x := range p.Routes {
		for j := range all.Items {
			y := &all.Items[j]
			if !m.IsControlledBy(y, i.x) && conflict(x, y) {
				// A candidate-only conflict must never withdraw the old
				// working pair. A conflict with live traffic still requires
				// both halves to be withdrawn, wildcard first.
				liveConflict := false
				for k := range all.Items {
					live := &all.Items[k]
					if m.IsControlledBy(live, i.x) && conflict(live, y) {
						liveConflict = true
						break
					}
				}
				if !liveConflict {
					return fmt.Errorf("candidate host already claimed by %s/%s", y.GetNamespace(), y.GetName())
				}
				for _, role := range []string{"proxy", "api"} {
					old, err := i.get(routes, i.w.Name+"-"+role)
					if err != nil {
						return err
					}
					if old != nil && m.IsControlledBy(old, i.x) {
						if err = i.remove(routes, old); err != nil {
							return err
						}
					}
				}
				return fmt.Errorf("host already claimed by %s/%s", y.GetNamespace(), y.GetName())
			}
		}
	}
	for _, x := range p.Routes {
		old, err := i.owned(routes, x, i.x)
		if err != nil {
			return err
		}
		if err = i.updateSpec(routes, x, old); err != nil {
			return err
		}
		live, err := i.get(routes, x.GetName())
		if err != nil {
			return err
		}
		if live == nil || live.GetUID() != old.GetUID() || !resolved(live) {
			return fmt.Errorf("waiting for %s", x.GetName())
		}
	}
	return nil
}

// Ready is the local health signal. A replacement only releases the rollout
// slot once both Services have a ready EndpointSlice for this exact Pod.
func (i *instance) checkAvailability() {
	s := &i.w.Status
	if len(s.RemovingRoutes) != 0 {
		condition(&s.Conditions, i.w.Generation, "Available", false, "RemovingRoutes", "waiting for HTTPRoute removal")
		return
	}
	if s.API.RouteName != "" || s.Proxy.RouteName != "" {
		gateway := meta.FindStatusCondition(s.Conditions, "GatewayReady")
		if gateway == nil || gateway.Status != m.ConditionTrue || gateway.ObservedGeneration != i.w.Generation {
			condition(&s.Conditions, i.w.Generation, "Available", false, "WaitingForRoutes", "waiting for Gateway acceptance and verified backends")
			return
		}
	}
	for _, role := range []string{"api", "proxy"} {
		if err := i.checkBackend(i.w.Name + "-" + role); err != nil {
			condition(&i.w.Status.Conditions, i.w.Generation, "Available", false, "WaitingForBackend", err.Error())
			return
		}
	}
	condition(&i.w.Status.Conditions, i.w.Generation, "Available", true, "Serving", "API and Proxy have ready endpoints for the current Pod")
}

// Bind Service availability and route acceptance to the same live Pod whose
// local control endpoint authenticated. DNS and TLS are verified separately.
func (i *instance) checkBackend(service string) error {
	if i.podState == nil || i.podState.Status.PodIP == "" || i.podState.UID == "" {
		return fmt.Errorf("waiting for authorized Pod")
	}
	endpoints, err := i.list(slicesAPI, "kubernetes.io/service-name="+service)
	if err != nil {
		return err
	}
	found := false
	role := strings.TrimPrefix(service, i.w.Name+"-")
	port := map[string]int64{"api": 3000, "proxy": 3001}[role]
	for n := range endpoints {
		if endpoints[n].GetDeletionTimestamp() != nil {
			continue
		}
		portOK := false
		for _, p := range objects(endpoints[n].Object, "ports") {
			if p["name"] == role && p["port"] == port && (p["protocol"] == nil || p["protocol"] == "TCP") {
				portOK = true
			}
		}
		for _, ep := range objects(endpoints[n].Object, "endpoints") {
			live, ok, _ := u.NestedBool(ep, "conditions", "ready")
			terminating, _, _ := u.NestedBool(ep, "conditions", "terminating")
			if ok && !live || terminating {
				continue
			}
			// Consumers may treat absent readiness as usable. Do not
			// silently ignore an ambiguous backend next to a healthy one.
			serving, known, _ := u.NestedBool(ep, "conditions", "serving")
			if !ok || known && !serving {
				return fmt.Errorf("%s backend has unconfirmed readiness", service)
			}
			kind, _, _ := u.NestedString(ep, "targetRef", "kind")
			name, _, _ := u.NestedString(ep, "targetRef", "name")
			ns, _, _ := u.NestedString(ep, "targetRef", "namespace")
			id, _, _ := u.NestedString(ep, "targetRef", "uid")
			ips, _, _ := u.NestedStringSlice(ep, "addresses")
			if !portOK || kind != "Pod" || name != i.w.Name || ns != "" && ns != i.Namespace ||
				id != string(i.podState.UID) || len(ips) == 0 {
				return fmt.Errorf("%s has an unexpected backend", service)
			}
			for _, ip := range ips {
				valid := ip == i.podState.Status.PodIP
				for _, other := range i.podState.Status.PodIPs {
					valid = valid || ip == other.IP
				}
				if !valid {
					return fmt.Errorf("%s has an unexpected backend address", service)
				}
			}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("waiting for %s endpoint", service)
	}
	return nil
}

// The admission policy protects managed metadata. An external finalizer has
// no guaranteed release path under that policy, even if DELETE is accepted.
// Check removals while the original execution can still serve.
func (i *instance) checkRouteDeletes(p *render.Plan) error {
	for _, name := range []string{i.w.Status.Proxy.RouteName, i.w.Status.API.RouteName} {
		if name == "" || routeNamed(p, name) != nil {
			continue
		}
		old, err := i.get(routes, name)
		if err != nil {
			return err
		}
		if old == nil {
			continue
		}
		if err := checkOwner(old, i.x); err != nil {
			return err
		}
		if old.GetDeletionTimestamp() != nil || len(old.GetFinalizers()) != 0 {
			return fmt.Errorf("cannot verify removal of HTTPRoute %s, finalizers %v", name, old.GetFinalizers())
		}
		uid := old.GetUID()
		if err := i.api(routes).Delete(i.ctx, name, m.DeleteOptions{
			Preconditions: &m.Preconditions{UID: &uid}, DryRun: []string{m.DryRunAll},
		}); err != nil {
			return fmt.Errorf("HTTPRoute %s deletion dry-run: %w", name, err)
		}
	}
	return nil
}

// Validate before the first Service write or drain. Existing accepted parents
// provide stronger evidence than a Gateway lookup. For a new parent, dry-run
// of HTTPRoute alone cannot distinguish a working Gateway from a typo.
func (i *instance) checkIngress(p *render.Plan) error {
	if err := i.checkRouteDeletes(p); err != nil {
		return err
	}
	if len(p.Routes) == 0 {
		return nil
	}
	all, err := i.Client.Resource(routes).List(i.ctx, m.ListOptions{})
	if err != nil {
		return err
	}
	for _, route := range p.Routes {
		var active *obj
		for n := range all.Items {
			other := &all.Items[n]
			if m.IsControlledBy(other, i.x) {
				if other.GetName() == route.GetName() {
					active = other
				}
				continue
			}
			if conflict(route, other) {
				return fmt.Errorf("candidate host already claimed by %s/%s", other.GetNamespace(), other.GetName())
			}
		}
		for _, parent := range objects(route.Object, "spec", "parentRefs") {
			if acceptedParent(active, route, parent) {
				continue
			}
			if err = i.checkGateway(route, parent); err != nil {
				return err
			}
		}
	}
	return nil
}

func acceptedParent(old, next *obj, parent map[string]any) bool {
	if old == nil || old.GetDeletionTimestamp() != nil || !resolved(old) {
		return false
	}
	hosts, _, _ := u.NestedStringSlice(old.Object, "spec", "hostnames")
	want, _, _ := u.NestedStringSlice(next.Object, "spec", "hostnames")
	if !slices.Equal(hosts, want) {
		return false
	}
	for _, p := range objects(old.Object, "spec", "parentRefs") {
		if gateway(p, old.GetNamespace()) == gateway(parent, next.GetNamespace()) && p["sectionName"] == parent["sectionName"] && p["port"] == parent["port"] {
			return true
		}
	}
	return false
}

func (i *instance) checkGateway(route *obj, parent map[string]any) error {
	id := gateway(parent, route.GetNamespace())
	ns, name, _ := strings.Cut(id, "/")
	gateways := gvr("gateway.networking.k8s.io", "v1", "gateways")
	gw, err := i.Client.Resource(gateways).Namespace(ns).Get(i.ctx, name, m.GetOptions{})
	if err != nil {
		return fmt.Errorf("verify Gateway %s: %w", id, err)
	}
	programmed := false
	for _, c := range objects(gw.Object, "status", "conditions") {
		if c["type"] == "Programmed" && c["status"] == "True" && c["observedGeneration"] == gw.GetGeneration() {
			programmed = true
		}
	}
	if !programmed || gw.GetDeletionTimestamp() != nil {
		return fmt.Errorf("Gateway %s not programmed", id)
	}
	hosts, _, _ := u.NestedStringSlice(route.Object, "spec", "hostnames")
	for _, h := range hosts {
		matched := false
		for _, listener := range objects(gw.Object, "spec", "listeners") {
			if parent["sectionName"] != nil && parent["sectionName"] != listener["name"] ||
				parent["port"] != nil && parent["port"] != listener["port"] ||
				listener["protocol"] != "HTTP" && listener["protocol"] != "HTTPS" {
				continue
			}
			from, _, _ := u.NestedString(listener, "allowedRoutes", "namespaces", "from")
			if from == "Selector" {
				raw, _, _ := u.NestedMap(listener, "allowedRoutes", "namespaces", "selector")
				encoded, err := json.Marshal(raw)
				if err != nil || raw == nil {
					continue
				}
				var selector m.LabelSelector
				if err = json.Unmarshal(encoded, &selector); err != nil {
					continue
				}
				sel, err := m.LabelSelectorAsSelector(&selector)
				if err != nil {
					continue
				}
				namespace, err := i.Client.Resource(core("namespaces")).Get(i.ctx, route.GetNamespace(), m.GetOptions{})
				if err != nil {
					return fmt.Errorf("verify Gateway namespace selector: %w", err)
				}
				if !sel.Matches(labels.Set(namespace.GetLabels())) {
					continue
				}
			} else if from != "All" && ns != route.GetNamespace() {
				continue
			}
			kinds := objects(listener, "allowedRoutes", "kinds")
			if len(kinds) != 0 && !slices.ContainsFunc(kinds, func(k map[string]any) bool {
				return k["kind"] == "HTTPRoute" && (k["group"] == nil || k["group"] == routes.Group)
			}) {
				continue
			}
			host, _ := listener["hostname"].(string)
			if host == "" || host == h || strings.HasPrefix(host, "*.") && strings.HasSuffix(h, host[1:]) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("no verified listener on Gateway %s for %s", id, h)
		}
	}
	return nil
}

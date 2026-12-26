// SPDX-License-Identifier: Apache-2.0

package render

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
)

// Each worker has its own private transit pair. node-infra supplies the actual
// shared uplink after matching the Pod IP and checking the CNI device.
const TransitGatewayIP = "198.18.0.1"

func areas(e v1.Egress) ([]byte, v1.EgressStatus, error) {
	var status v1.EgressStatus
	out := make([]map[string]any, 0, len(e.Areas))
	seen := map[int32]bool{}
	for i, a := range e.Areas {
		if a.VNI < 1 || a.VNI > 0xffffff || seen[a.VNI] {
			return nil, status, fmt.Errorf("spec.egress.areas[%d].vni must be unique and in 1..16777215", i)
		}
		seen[a.VNI] = true
		entry, err := area(a)
		if err != nil {
			return nil, status, fmt.Errorf("spec.egress.areas[%d]: %w", i, err)
		}
		out = append(out, entry)
		status.TransitGatewayIP = TransitGatewayIP
		status.VNIs = append(status.VNIs, a.VNI)
	}
	raw, err := json.Marshal(map[string]any{"areas": out})
	return raw, status, err
}

func area(a v1.Area) (map[string]any, error) {
	pools := map[string]bool{}
	var native []map[string]any
	for _, p := range a.Pools {
		if !identifier.MatchString(p.Name) || pools[p.Name] || p.MaxConnections < 0 || p.MaxConnections > math.MaxUint32 {
			return nil, fmt.Errorf("invalid or duplicate Pool %q", p.Name)
		}
		pools[p.Name] = true
		native = append(native, map[string]any{"name": p.Name, "max_connections": p.MaxConnections})
	}
	entry := map[string]any{"vni": a.VNI}
	if len(native) > 0 {
		entry["pools"] = native
	}
	if a.Routes == nil {
		if len(pools) > 1 {
			return nil, fmt.Errorf("multiple Pools require explicit routes")
		}
	} else {
		if *a.Routes == nil {
			return nil, fmt.Errorf("routes cannot be null")
		}
		for i, m := range *a.Routes {
			pool, _ := m["pool"].(string)
			if !pools[pool] || len(m) != 2 || m["destination"] == nil || matchList(m["destination"], "destination") != nil {
				return nil, fmt.Errorf("routes[%d] requires a destination and a known Pool", i)
			}
		}
		entry["routes"] = *a.Routes
	}
	for i, m := range a.ACL {
		if err := matchRule(m, false); err != nil {
			return nil, fmt.Errorf("acl[%d]: %w", i, err)
		}
	}
	if len(a.ACL) > 0 {
		entry["acl"] = a.ACL
	}
	var dnat []map[string]any
	for i, m := range a.DNAT {
		if err := matchRule(m, true); err != nil {
			return nil, fmt.Errorf("dnat[%d]: %w", i, err)
		}
		pool, _ := m["pool"].(string)
		target, _ := m["target"].(string)
		ip, err := netip.ParseAddr(target)
		if !pools[pool] || err != nil || !ip.Is4() {
			return nil, fmt.Errorf("dnat[%d]: expected known Pool and IPv4 target", i)
		}
		r := maps.Clone(m)
		if v, ok := r["targetPort"]; ok {
			n, err := strconv.ParseUint(fmt.Sprint(v), 10, 16)
			if err != nil || n == 0 {
				return nil, fmt.Errorf("dnat[%d]: invalid targetPort", i)
			}
			delete(r, "targetPort")
			r["target_port"] = n
		}
		dnat = append(dnat, r)
	}
	if len(dnat) > 0 {
		entry["dnat"] = dnat
	}
	return entry, nil
}

func matchRule(m map[string]any, dnat bool) error {
	if !dnat && m["action"] != "allow" && m["action"] != "deny" {
		return fmt.Errorf("action must be allow or deny")
	}
	for k, v := range m {
		switch k {
		case "protocol", "destination", "ports":
			if err := matchList(v, k); err != nil {
				return err
			}
		case "action":
			if dnat {
				return fmt.Errorf("action only applies to ACL")
			}
		case "targetPort", "target", "pool":
			if !dnat {
				return fmt.Errorf("%s only applies to DNAT", k)
			}
		default:
			return fmt.Errorf("unknown field %s", k)
		}
	}
	if dnat || m["ports"] != nil {
		for _, proto := range values(m["protocol"]) {
			if proto != "tcp" && proto != "udp" {
				return fmt.Errorf("ports and DNAT require TCP or UDP")
			}
		}
	}
	return nil
}

// A match accepts a scalar or an array, just like the native Connector.
func values(v any) []any {
	switch a := v.(type) {
	case nil:
		return nil
	case []any:
		return a
	case []string:
		result := make([]any, len(a))
		for i, t := range a {
			result[i] = t
		}
		return result
	default:
		return []any{v}
	}
}
func matchList(v any, kind string) error {
	entries := values(v)
	if len(entries) == 0 {
		return fmt.Errorf("empty %s match", kind)
	}
	for _, e := range entries {
		value := fmt.Sprint(e)
		switch kind {
		case "protocol":
			if !slices.Contains([]string{"any", "tcp", "udp", "icmp"}, value) {
				return fmt.Errorf("invalid protocol %q", value)
			}
		case "destination":
			if !ipv4Range(value) {
				return fmt.Errorf("invalid IPv4 destination %q", value)
			}
		case "ports":
			first, last, found := strings.Cut(value, "-")
			if !found {
				last = first
			}
			start, err := strconv.ParseUint(first, 10, 16)
			end, endErr := strconv.ParseUint(last, 10, 16)
			if err != nil || endErr != nil || start == 0 || end < start {
				return fmt.Errorf("invalid port range %q", value)
			}
		}
	}
	return nil
}

func ipv4Range(s string) bool {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Addr().Is4()
	}
	a, b, ok := strings.Cut(s, "-")
	first, err := netip.ParseAddr(a)
	if err != nil || !first.Is4() {
		return false
	}
	if !ok {
		return true
	}
	last, err := netip.ParseAddr(b)
	return err == nil && last.Is4() && !last.Less(first)
}

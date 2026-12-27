// SPDX-License-Identifier: Apache-2.0

package render

import (
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

func mergeList(a, b corev1.ResourceList, key string) (corev1.ResourceList, error) {
	out := a.DeepCopy()
	if out == nil {
		out = corev1.ResourceList{}
	}
	for k, v := range b {
		if old, ok := out[k]; ok && !old.Equal(v) {
			return nil, fmt.Errorf("spec.resources.%s.%s conflicts with spec.template.spec.containers[worker].resources.%s.%s", key, k, key, k)
		}
		out[k] = v.DeepCopy()
	}
	return out, nil
}

func mergeResources(a, b, d corev1.ResourceRequirements) (corev1.ResourceRequirements, error) {
	var out corev1.ResourceRequirements
	var err error
	if out.Requests, err = mergeList(a.Requests, b.Requests, "requests"); err != nil {
		return out, err
	}
	if out.Limits, err = mergeList(a.Limits, b.Limits, "limits"); err != nil {
		return out, err
	}
	if len(a.Claims) > 0 && len(b.Claims) > 0 {
		return out, fmt.Errorf("spec.resources.claims and worker.resources.claims cannot both be configured")
	}
	out.Claims = append(out.Claims, a.Claims...)
	out.Claims = append(out.Claims, b.Claims...)
	// Fill an installation default only when the entire dimension is absent.
	// In particular, a request-only CPU must not inherit an installation limit.
	for _, list := range []corev1.ResourceList{d.Requests, d.Limits} {
		for k := range list {
			if _, exists := out.Requests[k]; exists {
				continue
			}
			if _, exists := out.Limits[k]; exists {
				continue
			}
			if v, exists := d.Requests[k]; exists {
				out.Requests[k] = v.DeepCopy()
			}
			if v, exists := d.Limits[k]; exists {
				out.Limits[k] = v.DeepCopy()
			}
		}
	}
	for k, limit := range out.Limits {
		req, ok := out.Requests[k]
		if !ok {
			out.Requests[k] = limit.DeepCopy()
		} else if req.Cmp(limit) > 0 {
			return out, fmt.Errorf("spec.resources: %s request exceeds limit", k)
		}
	}
	for _, k := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		q := out.Requests[k]
		if q.Sign() <= 0 {
			return out, fmt.Errorf("spec.resources: positive %s budget required", k)
		}
	}
	if _, ok := out.Limits[corev1.ResourceMemory]; !ok {
		out.Limits[corev1.ResourceMemory] = out.Requests.Memory().DeepCopy()
	}
	return out, nil
}

var identifier = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]*$")
var size = regexp.MustCompile("(?i)^([0-9]*[.]?[0-9]+)[[:space:]]*(b|[kmgt](?:ib|b)?)?$")

// Conductor treats MB and MiB identically. Kubernetes quantities do not.
func nativeBytes(s string) (int64, error) {
	m := size.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("invalid Conductor size %q", s)
	}
	n, ok := new(big.Rat).SetString(m[1])
	if !ok {
		return 0, fmt.Errorf("invalid Conductor size %q", s)
	}
	if m[2] != "" {
		unit := strings.IndexByte("bkmgt", strings.ToLower(m[2])[0])
		n.Mul(n, big.NewRat(1<<(10*unit), 1))
	}
	if !n.IsInt() || !n.Num().IsInt64() {
		return 0, fmt.Errorf("size %q must represent a whole number of bytes in the worker budget", s)
	}
	return n.Num().Int64(), nil
}

func sizeText(bytes int64) string {
	for _, u := range []struct {
		n      int64
		suffix string
	}{{1 << 30, "GiB"}, {1 << 20, "MiB"}, {1 << 10, "KiB"}} {
		if bytes%u.n == 0 {
			return fmt.Sprintf("%d%s", bytes/u.n, u.suffix)
		}
	}
	return fmt.Sprintf("%dB", bytes)
}

// The native CPU parser rounds UP to milli-cores. Avoid rounding a generated
// integer quantity (e.g. 2007m) into the next milli-core after JSON decoding.
func nativeCPU(milli int64) float64 {
	f := float64(milli) / 1000
	if math.Ceil(f*1000) > float64(milli) {
		return math.Nextafter(f, 0)
	}
	return f
}

type siteConfig struct {
	API struct {
		Listen string `json:"listen"`
		Domain string `json:"domain"`
	} `json:"api"`
	Sandbox struct {
		Boot struct {
			Overlay string `json:"overlay_diff_template"`
		} `json:"boot"`
	} `json:"sandbox"`
	Listen struct {
		Enabled *bool `json:"enabled"`
		Pools   []struct {
			Name        string `json:"name"`
			Allocatable struct {
				CPU    *float64 `json:"cpu"`
				Memory *string  `json:"memory"`
			} `json:"allocatable"`
			Capacity struct {
				CPU *float64 `json:"cpu"`
			} `json:"capacity"`
		} `json:"pools"`
		Resources struct {
			PhysicalMemory string `json:"physical_memory"`
			PhysicalCPU    string `json:"physical_cpu"`
			HostReserved   struct {
				Memory string  `json:"memory"`
				CPU    float64 `json:"cpu"`
			} `json:"host_reserved"`
		} `json:"resources"`
		Watermarks struct {
			Margin *float64 `json:"operational_margin_factor"`
		} `json:"watermarks"`
	} `json:"resource_listen"`
}

// conductor generates 90-instance.yaml. Site-supplied pools stay in the
// lower-priority 50-platform.yaml, because the native loader replaces lists.
func conductor(r corev1.ResourceRequirements, d Defaults, domain, fallback string) ([]byte, corev1.ResourceList, error) {
	var site siteConfig
	if d.Conductor != nil {
		if err := validateFile("conductor.yaml", d.Conductor); err != nil {
			return nil, nil, err
		}
	}
	if err := yaml.Unmarshal(d.Conductor, &site); err != nil {
		return nil, nil, fmt.Errorf("site conductor.yaml: invalid field type")
	}
	if site.API.Domain != "" && domain != "" && site.API.Domain != domain {
		return nil, nil, fmt.Errorf("site api.domain conflicts with proxy data domain %q", domain)
	}
	if site.API.Domain != "" {
		domain = site.API.Domain
	}
	if domain == "" {
		domain = fallback
	}
	listen := site.API.Listen
	if listen == "" {
		listen = "0.0.0.0:3000"
	}
	if !podListener(listen, "3000") {
		return nil, nil, fmt.Errorf("api.listen must expose port 3000 on the Pod network")
	}
	rl, netBudget, err := site.poolConfig(r, d.Reserve)
	if err != nil {
		return nil, nil, err
	}
	c := map[string]any{
		"api":             map[string]any{"listen": listen, "domain": domain},
		"resource_listen": rl,
		"paths":           map[string]string{"base_root": baseRoot, "run_root": runRoot, "db_path": dbPath, "config_socket": configSocket},
		"manifest_config": manifestConfig,
		"cluster":         map[string]any{"node_link": map[string]string{"endpoint": ""}},
	}
	if site.Sandbox.Boot.Overlay == "" {
		c["sandbox"] = map[string]any{"boot": map[string]string{"overlay_diff_template": "mkfs://ext4?size=4G"}}
	}
	data, err := yaml.Marshal(c)
	return data, netBudget, err
}

func (s siteConfig) poolConfig(r corev1.ResourceRequirements, reserve corev1.ResourceList) (map[string]any, corev1.ResourceList, error) {
	if s.Listen.Enabled != nil && !*s.Listen.Enabled {
		return nil, nil, fmt.Errorf("resource_listen cannot be disabled on a Worker")
	}
	requests := r.Requests
	for _, k := range []corev1.ResourceName{"cpu", "memory"} {
		q, margin := requests[k], reserve[k]
		if margin.Sign() < 0 || q.Cmp(margin) <= 0 {
			return nil, nil, fmt.Errorf("insufficient %s budget after system reserve", k)
		}
		if lim, ok := r.Limits[k]; ok && q.Cmp(lim) > 0 {
			return nil, nil, fmt.Errorf("%s request exceeds admitted limit", k)
		}
	}
	if r.Limits.Memory().Sign() <= 0 {
		return nil, nil, fmt.Errorf("worker memory limit required")
	}
	memory := requests.Memory().Value() - reserve.Memory().Value()
	cpu := requests.Cpu().MilliValue() - reserve.Cpu().MilliValue()
	if memory <= 0 || cpu <= 0 {
		return nil, nil, fmt.Errorf("insufficient capacity after rounding the system reserve")
	}
	rl := map[string]any{"enabled": true}
	pools := s.Listen.Pools
	legacy := s.Listen.Resources
	hasLegacy := legacy.PhysicalMemory != "" || legacy.PhysicalCPU != "" || legacy.HostReserved.Memory != "" || legacy.HostReserved.CPU != 0 || s.Listen.Watermarks.Margin != nil
	if pools != nil && len(pools) == 0 {
		return nil, nil, fmt.Errorf("resource_listen.pools cannot be empty")
	}
	if len(pools) > 1 && hasLegacy {
		return nil, nil, fmt.Errorf("multiple pools cannot use legacy physical budget fields")
	}
	switch {
	case pools == nil && !hasLegacy:
		rl["pools"] = []any{map[string]any{"name": "default", "allocatable": map[string]any{"cpu": nativeCPU(cpu), "memory": sizeText(memory)}}}
	case len(pools) == 0 || len(pools) == 1 && pools[0].Allocatable.Memory == nil:
		// Only the legacy single-pool path derives net memory from physical_memory.
		// Bind auto to the container, never to the underlying host MemTotal.
		mb := requests.Memory().Value()
		if physical := legacy.PhysicalMemory; physical != "" && physical != "auto" {
			bytes, err := nativeBytes(physical)
			if err != nil || bytes > mb {
				return nil, nil, fmt.Errorf("invalid physical_memory for container budget")
			}
			mb = bytes
		}
		rl["resources"] = map[string]any{"physical_memory": sizeText(mb)}
		host := legacy.HostReserved.Memory
		if host == "" {
			host = "16GiB"
		}
		used, err := nativeBytes(host)
		if err != nil || used >= mb {
			return nil, nil, fmt.Errorf("host_reserved.memory must fit within physical_memory")
		}
		factor := 0.1
		if f := s.Listen.Watermarks.Margin; f != nil && *f != 0 {
			factor = *f
		}
		if factor < 0 || factor >= 1 {
			return nil, nil, fmt.Errorf("invalid operational_margin_factor")
		}
		net := mb - used - int64(math.Floor(float64(mb-used)*factor))
		if net <= 0 || net > memory {
			return nil, nil, fmt.Errorf("legacy pool exceeds net Worker memory budget")
		}
		memory = net
	default:
		sum := int64(0)
		for _, pool := range pools {
			if pool.Allocatable.Memory == nil {
				return nil, nil, fmt.Errorf("pool %q missing allocatable.memory", pool.Name)
			}
			n, err := nativeBytes(*pool.Allocatable.Memory)
			if err != nil || n <= 0 || n > memory-sum {
				return nil, nil, fmt.Errorf("pool %q has invalid memory or exceeds net Worker budget", pool.Name)
			}
			sum += n
		}
		memory = sum
	}
	totals := corev1.ResourceList{corev1.ResourceMemory: *resource.NewQuantity(memory, resource.BinarySI)}
	if pools == nil && !hasLegacy {
		totals[corev1.ResourceCPU] = *resource.NewMilliQuantity(cpu, resource.DecimalSI)
	}
	names := map[string]bool{}
	known, total := true, int64(0)
	for _, pool := range pools {
		if !identifier.MatchString(pool.Name) || names[pool.Name] {
			return nil, nil, fmt.Errorf("invalid or duplicate pool %q", pool.Name)
		}
		names[pool.Name] = true
		cores := pool.Allocatable.CPU
		if cores == nil {
			cores = pool.Capacity.CPU
		}
		if cores == nil {
			known = false
			continue
		}
		milli := math.Ceil(*cores * 1000)
		if !(milli > 0 && milli <= float64(cpu-total)) {
			return nil, nil, fmt.Errorf("pool %q exceeds net Worker CPU budget", pool.Name)
		}
		total += int64(milli)
	}
	if known && total > 0 {
		totals[corev1.ResourceCPU] = *resource.NewMilliQuantity(total, resource.DecimalSI)
	}
	return rl, totals, nil
}

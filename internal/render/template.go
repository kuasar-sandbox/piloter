// SPDX-License-Identifier: Apache-2.0

package render

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Retained resources outlive their Worker and are keyed by WorkerSet UID.
var slotName = regexp.MustCompile(`^(data|key|bound)-([a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12})-[0-9]+(-[0-9a-f]{24})?(-history|-retired)?$`)

func StorageOwner(name string) string {
	if parts := slotName.FindStringSubmatch(name); parts != nil {
		return parts[2]
	}
	return ""
}

func validateClaim(s v.PersistentVolumeClaimSpec) error {
	if s.DataSource != nil || s.DataSourceRef != nil || s.VolumeName != "" {
		return fmt.Errorf("new data claims cannot use pre-bound volumes, snapshots or clones")
	}
	if len(s.AccessModes) == 0 {
		return fmt.Errorf("accessModes must allow writes")
	}
	for _, mode := range s.AccessModes {
		switch mode {
		case v.ReadWriteOnce, v.ReadWriteMany:
		case v.ReadOnlyMany:
			if len(s.AccessModes) == 1 {
				return fmt.Errorf("worker data requires write access")
			}
		case v.ReadWriteOncePod:
			if len(s.AccessModes) > 1 {
				return fmt.Errorf("ReadWriteOncePod cannot be combined with other modes")
			}
		default:
			return fmt.Errorf("invalid access mode %q", mode)
		}
	}
	size := s.Resources.Requests.Storage()
	if size.Sign() <= 0 {
		return fmt.Errorf("positive resources.requests.storage required")
	}
	if limit, ok := s.Resources.Limits[v.ResourceStorage]; ok && limit.Cmp(*size) < 0 {
		return fmt.Errorf("storage request exceeds limit")
	}
	if s.StorageClassName != nil && *s.StorageClassName != "" && len(validation.IsDNS1123Subdomain(*s.StorageClassName)) > 0 {
		return fmt.Errorf("invalid storageClassName")
	}
	return nil
}

func protocolOK(p v.Protocol) bool {
	return p == "" || p == v.ProtocolTCP || p == v.ProtocolUDP || p == v.ProtocolSCTP
}

func validateContainer(c v.Container, volumes map[string]bool) error {
	if c.Name != "worker" {
		if c.Image == "" || strings.ContainsAny(c.Image, " \t\r\n") {
			return fmt.Errorf("missing or invalid image")
		}
		if ctx := c.SecurityContext; ctx != nil && ctx.Privileged != nil && *ctx.Privileged {
			return fmt.Errorf("only worker may be privileged")
		}
	}
	names := map[string]bool{}
	for _, p := range c.Ports {
		if p.HostPort != 0 || p.HostIP != "" {
			return fmt.Errorf("host ports would conflict with colocated Workers")
		}
		if p.ContainerPort < 1 || p.ContainerPort > 65535 || !protocolOK(p.Protocol) {
			return fmt.Errorf("invalid container port %d or protocol", p.ContainerPort)
		}
		if p.Name != "" && (len(validation.IsValidPortName(p.Name)) > 0 || names[p.Name]) {
			return fmt.Errorf("invalid or duplicate port name %q", p.Name)
		}
		names[p.Name] = true
	}
	paths := map[string]bool{}
	for _, m := range c.VolumeMounts {
		p := path.Clean(m.MountPath)
		if !volumes[m.Name] || !path.IsAbs(p) || paths[p] {
			return fmt.Errorf("unknown volume or invalid or duplicate mount path for %q", m.Name)
		}
		paths[p] = true
		if m.MountPropagation != nil && *m.MountPropagation == v.MountPropagationBidirectional || c.Name == "worker" && managedPath(p) {
			return fmt.Errorf("unsafe volume mount %q", m.Name)
		}
		if m.SubPath != "" && m.SubPathExpr != "" {
			return fmt.Errorf("volume %q cannot specify both subPath and subPathExpr", m.Name)
		}
		sub := m.SubPath + m.SubPathExpr
		if path.IsAbs(sub) || slices.Contains(strings.Split(sub, "/"), "..") {
			return fmt.Errorf("invalid subpath for volume %q", m.Name)
		}
	}
	for _, d := range c.VolumeDevices {
		p := path.Clean(d.DevicePath)
		if !volumes[d.Name] || !path.IsAbs(p) || paths[p] || c.Name == "worker" && managedPath(p) {
			return fmt.Errorf("invalid device %q", d.Name)
		}
		paths[p] = true
	}
	return nil
}

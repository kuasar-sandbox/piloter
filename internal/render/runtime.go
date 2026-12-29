// SPDX-License-Identifier: Apache-2.0

package render

import (
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	v "k8s.io/api/core/v1"
)

const (
	WorkerDevice    = "kuasar-sandbox.io/worker"
	WorkerNodeLabel = "kuasar-sandbox.io.node-restriction.kubernetes.io/worker-v1"
	runtimeKey      = v1.Group + "/runtime-profile"
	workerProfile   = "worker-v1"
)

// A profile is part of the frozen Pod. Never inherit a runtime's changing
// default capabilities or change a published profile in place.
func workerV1() *v.SecurityContext {
	no, root, file := false, int64(0), "kuasar/worker-v1.json"
	return &v.SecurityContext{
		Privileged: &no, RunAsUser: &root, RunAsNonRoot: &no,
		SeccompProfile: &v.SeccompProfile{Type: v.SeccompProfileTypeLocalhost, LocalhostProfile: &file},
		Capabilities: &v.Capabilities{
			Drop: []v.Capability{"ALL"},
			Add: []v.Capability{
				"CHOWN", "DAC_OVERRIDE", "FSETID", "FOWNER", "MKNOD", "NET_RAW",
				"SETGID", "SETUID", "SETFCAP", "SETPCAP", "NET_BIND_SERVICE", "SYS_CHROOT",
				"KILL", "AUDIT_WRITE", "SYS_ADMIN", "NET_ADMIN", "SYS_PTRACE",
			},
		},
	}
}

// ManagedRuntime identifies the explicitly selected profile. Earlier privileged
// revisions can already request arbitrary extended resources, including this one.
func ManagedRuntime(p *v.Pod) bool {
	return p != nil && p.Annotations[runtimeKey] != ""
}

func applyManagedRuntime(p *v.Pod) error {
	s := &p.Spec
	if len(s.InitContainers) != 0 {
		return fmt.Errorf("managed Worker cannot have custom init containers")
	}
	if s.NodeSelector == nil {
		s.NodeSelector = map[string]string{}
	}
	if value, ok := s.NodeSelector[WorkerNodeLabel]; ok && value != "true" {
		return fmt.Errorf("managed Worker requires node selector %s=true", WorkerNodeLabel)
	}
	s.NodeSelector[WorkerNodeLabel] = "true"
	if p.Annotations == nil {
		p.Annotations = map[string]string{}
	}
	p.Annotations[runtimeKey] = workerProfile
	ctx, defaults := s.Containers[0].SecurityContext, workerV1()
	if ctx.Capabilities == nil {
		ctx.Capabilities = defaults.Capabilities
	}
	if ctx.SeccompProfile == nil {
		ctx.SeccompProfile = defaults.SeccompProfile
	}
	// Explicit false and the API default both mean a writable image.
	if ctx.ReadOnlyRootFilesystem != nil && !*ctx.ReadOnlyRootFilesystem {
		ctx.ReadOnlyRootFilesystem = nil
	}
	return checkManagedPod(p)
}

// ValidateRuntime rechecks the admitted Pod in the webhook (desired == nil),
// after dry-run and before authorizing an actual execution. The desired Pod is
// the immutable plan, before the controller appends pilot-install.
func ValidateRuntime(actual, desired *v.Pod) error {
	if actual == nil || len(actual.Spec.Containers) == 0 {
		return fmt.Errorf("missing Worker container")
	}
	if desired != nil && ManagedRuntime(actual) != ManagedRuntime(desired) {
		return fmt.Errorf("admitted Worker runtime profile differs from revision")
	}
	if !ManagedRuntime(actual) {
		if ctx := actual.Spec.Containers[0].SecurityContext; ctx == nil || ctx.Privileged == nil || !*ctx.Privileged {
			return fmt.Errorf("missing Worker runtime profile")
		}
		return nil
	}
	if err := checkManagedPod(actual); err != nil {
		return err
	}
	init := actual.Spec.InitContainers
	if len(init) != 1 || init[0].Name != "pilot-install" {
		return fmt.Errorf("managed Worker requires only the generated installer")
	}
	helper := init[0]
	c := helper.SecurityContext
	if c == nil || c.Privileged != nil && *c.Privileged ||
		c.AllowPrivilegeEscalation == nil || *c.AllowPrivilegeEscalation ||
		c.ReadOnlyRootFilesystem == nil || !*c.ReadOnlyRootFilesystem ||
		c.Capabilities == nil || len(c.Capabilities.Add) != 0 || !slices.Equal(c.Capabilities.Drop, []v.Capability{"ALL"}) ||
		len(helper.Command) != 0 || !slices.Equal(helper.Args, []string{"install", "/out/pilot-ctl"}) ||
		len(helper.VolumeDevices) != 0 || hasDevice(helper.Resources, "") {
		return fmt.Errorf("admitted installer differs from managed Worker profile")
	}
	return nil
}

func hasDevice(r v.ResourceRequirements, allowed v.ResourceName) bool {
	for _, list := range []v.ResourceList{r.Requests, r.Limits} {
		for key := range list {
			if key != allowed && strings.Contains(string(key), "/") {
				return true
			}
		}
	}
	return len(r.Claims) != 0
}

func checkManagedPod(p *v.Pod) error {
	s := &p.Spec
	if p.Annotations[runtimeKey] != workerProfile || s.NodeSelector[WorkerNodeLabel] != "true" ||
		s.RuntimeClassName != nil || len(s.Containers) != 1 || s.Containers[0].Name != "worker" ||
		len(s.EphemeralContainers) != 0 || len(s.ResourceClaims) != 0 || s.Resources != nil ||
		s.HostNetwork || s.HostIPC || s.HostPID || s.ShareProcessNamespace != nil && *s.ShareProcessNamespace ||
		s.HostUsers != nil && !*s.HostUsers || s.SecurityContext != nil && !reflect.DeepEqual(*s.SecurityContext, v.PodSecurityContext{}) {
		return fmt.Errorf("managed Worker requires the default runtime, qualified node selector, private namespaces and one worker container")
	}
	for k := range p.Annotations {
		if strings.HasPrefix(k, "cdi.k8s.io/") {
			return fmt.Errorf("managed Worker does not accept CDI annotations")
		}
	}
	main := s.Containers[0]
	if !reflect.DeepEqual(main.SecurityContext, workerV1()) {
		return fmt.Errorf("managed Worker requires the fixed %s security context", workerProfile)
	}
	for _, list := range []v.ResourceList{main.Resources.Requests, main.Resources.Limits} {
		if n, ok := list[WorkerDevice]; !ok || n.CmpInt64(1) != 0 {
			return fmt.Errorf("managed Worker requires a request and limit of one %s", WorkerDevice)
		}
	}
	if hasDevice(main.Resources, WorkerDevice) || len(main.VolumeDevices) != 0 {
		return fmt.Errorf("managed Worker does not accept additional devices")
	}
	for _, m := range main.VolumeMounts {
		if d := path.Clean(m.MountPath); d == "/dev" || strings.HasPrefix(d, "/dev/") {
			return fmt.Errorf("managed Worker reserves /dev")
		}
	}
	return nil
}

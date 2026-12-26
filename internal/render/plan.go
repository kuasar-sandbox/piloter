// SPDX-License-Identifier: Apache-2.0

// Package render expands a WorkerSet and immutable site defaults into one
// Worker's resources. Rendering is deterministic and never contacts the API.
package render

import (
	"fmt"
	"maps"
	"path"
	"strconv"
	"strings"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

const PodUIDLabel = v1.Group + "/pod-uid"

// Defaults are supplied by the installation. Conductor is the non-secret site
// configuration layered between the system image and the instance override.
type Defaults struct {
	Image     string
	Resources corev1.ResourceRequirements
	Reserve   corev1.ResourceList
	Conductor []byte
}

// Plan contains no credentials, assigned identities or owner references.
// The reconciler binds those after confirming ownership and persists the
// instance override separately from the site configuration.
type Plan struct {
	Pod         *corev1.Pod
	Services    []*corev1.Service
	Routes      []*unstructured.Unstructured
	Conductor   []byte
	Areas       []byte
	API, Proxy  v1.EndpointStatus
	Egress      v1.EgressStatus
	Allocatable corev1.ResourceList
}

// Validate evaluates the largest current ordinal. Every generated name is
// distinct by construction; a fixed hostname cannot be shared across replicas.
func Validate(set *v1.WorkerSet, defaults Defaults) error {
	_, err := Build(set, max(0, set.Spec.Count()-1), defaults)
	return err
}

func Build(set *v1.WorkerSet, ordinal int32, defaults Defaults) (*Plan, error) {
	if ordinal < 0 || set.Spec.Count() < 0 {
		return nil, fmt.Errorf("ordinal and replicas must be non-negative")
	}
	name := set.Name + "-" + strconv.FormatInt(int64(ordinal), 10)
	if reasons := validation.IsDNS1035Label(name + "-proxy"); len(reasons) > 0 {
		return nil, fmt.Errorf("generated Service name %q: %s", name+"-proxy", strings.Join(reasons, ", "))
	}
	for path, ref := range map[string]*corev1.LocalObjectReference{"configMapRef": set.Spec.ConfigMapRef, "secretRef": set.Spec.SecretRef} {
		if ref != nil && len(validation.IsDNS1123Subdomain(ref.Name)) > 0 {
			return nil, fmt.Errorf("spec.%s.name: expected a local resource name", path)
		}
	}
	if pvc := set.Spec.VolumeClaimTemplate; pvc != nil {
		if err := checkMeta(pvc.ObjectMeta, "spec.volumeClaimTemplate"); err != nil {
			return nil, err
		}
		if pvc.Spec.VolumeName != "" {
			return nil, fmt.Errorf("spec.volumeClaimTemplate.spec.volumeName: prebinding a shared volume is unsafe")
		}
		if pvc.Spec.VolumeMode != nil && *pvc.Spec.VolumeMode != corev1.PersistentVolumeFilesystem {
			return nil, fmt.Errorf("spec.volumeClaimTemplate: worker data requires a filesystem")
		}
	}
	pod, err := workerPod(set, name, defaults)
	if err != nil {
		return nil, err
	}
	plan := &Plan{Pod: pod}
	domain, err := plan.endpoints(set, name)
	if err != nil {
		return nil, err
	}
	plan.Conductor, plan.Allocatable, err = conductor(pod.Spec.Containers[0].Resources, defaults, domain, name+"."+set.Namespace+".svc")
	if err != nil {
		return nil, err
	}
	plan.Areas, plan.Egress, err = areas(set.Spec.Egress)
	if err != nil {
		return nil, err
	}
	return plan, nil
}

func checkMeta(m metav1.ObjectMeta, path string) error {
	if m.Name != "" || m.Namespace != "" || m.GenerateName != "" || len(m.OwnerReferences) != 0 || len(m.Finalizers) != 0 || m.UID != "" || m.ResourceVersion != "" || m.DeletionTimestamp != nil {
		return fmt.Errorf("%s.metadata: names, ownership and lifecycle fields are managed by Pilot", path)
	}
	for _, fields := range []map[string]string{m.Labels, m.Annotations} {
		for k := range fields {
			if strings.HasPrefix(k, v1.Group+"/") {
				return fmt.Errorf("%s.metadata: %q is reserved", path, k)
			}
		}
	}
	return nil
}

func metadata(m metav1.ObjectMeta, name, ns string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: maps.Clone(m.Labels), Annotations: maps.Clone(m.Annotations)}
}

// A custom mount must not hide a managed path or insert files under it.
func managedPath(mount string) bool {
	p := path.Clean(mount)
	for _, dir := range []string{
		"/run", "/tmp", "/opt/pilot", "/var/lib/node-infra",
		"/var/run/secrets/kubernetes.io/serviceaccount",
		"/opt/node-infra", "/usr/libexec/node-infra",
		"/etc/node-infra", "/etc/node-conductor/conf.d", "/etc/node-proxy/conf.d",
		"/etc/connector-vswitch/conf.d", "/etc/node-telemetry/conf.d",
	} {
		if p == "/" || p == dir || strings.HasPrefix(p, dir+"/") || strings.HasPrefix(dir, p+"/") {
			return true
		}
	}
	return false
}

func workerPod(set *v1.WorkerSet, name string, d Defaults) (*corev1.Pod, error) {
	t := set.Spec.Template.DeepCopy()
	if err := checkMeta(t.ObjectMeta, "spec.template"); err != nil {
		return nil, err
	}
	s := &t.Spec
	if s.HostPID || s.HostNetwork || s.HostIPC || (s.ShareProcessNamespace != nil && *s.ShareProcessNamespace) || s.NodeName != "" {
		return nil, fmt.Errorf("spec.template.spec: worker requires private PID, IPC and network namespaces and scheduler placement")
	}
	if len(s.EphemeralContainers) > 0 || s.ServiceAccountName != "" || s.DeprecatedServiceAccount != "" || (s.AutomountServiceAccountToken != nil && *s.AutomountServiceAccountToken) {
		return nil, fmt.Errorf("spec.template.spec: service account, token and ephemeral containers are managed by Pilot")
	}
	if s.RestartPolicy != "" && s.RestartPolicy != corev1.RestartPolicyNever {
		return nil, fmt.Errorf("spec.template.spec.restartPolicy must be Never")
	}
	s.RestartPolicy = corev1.RestartPolicyNever
	if s.TerminationGracePeriodSeconds == nil {
		grace := int64(420)
		s.TerminationGracePeriodSeconds = &grace
	}
	for _, v := range s.Volumes {
		if v.HostPath != nil || strings.HasPrefix(v.Name, "pilot-") {
			return nil, fmt.Errorf("spec.template: hostPath and pilot-* volumes are reserved (%q)", v.Name)
		}
		if v.Projected != nil {
			for _, src := range v.Projected.Sources {
				if src.ServiceAccountToken != nil {
					return nil, fmt.Errorf("spec.template: custom token projection is not permitted")
				}
			}
		}
	}
	worker := corev1.Container{Name: "worker"}
	var extra []corev1.Container
	seen := map[string]bool{}
	for _, group := range [][]corev1.Container{s.InitContainers, s.Containers} {
		for _, c := range group {
			if c.Name == "" || seen[c.Name] || strings.HasPrefix(c.Name, "pilot-") {
				return nil, fmt.Errorf("spec.template: missing, duplicate or reserved container name %q", c.Name)
			}
			seen[c.Name] = true
			for _, p := range c.Ports {
				if p.HostPort != 0 {
					return nil, fmt.Errorf("spec.template: hostPort on %q would conflict with colocated Workers", c.Name)
				}
			}
			for _, m := range c.VolumeMounts {
				if m.MountPropagation != nil && *m.MountPropagation == corev1.MountPropagationBidirectional || strings.HasPrefix(m.Name, "pilot-") || (c.Name == "worker" && managedPath(m.MountPath)) {
					return nil, fmt.Errorf("spec.template: unsafe volume mount %q", m.Name)
				}
			}
			if c.Name != "worker" && c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
				return nil, fmt.Errorf("spec.template: only worker may be privileged")
			}
		}
	}
	for _, c := range s.InitContainers {
		if c.Name == "worker" {
			return nil, fmt.Errorf("spec.template: worker cannot be an init container")
		}
	}
	for _, c := range s.Containers {
		if c.Name == "worker" {
			worker = c
		} else {
			extra = append(extra, c)
		}
	}
	if len(worker.Command) > 0 || len(worker.Args) > 0 || worker.Lifecycle != nil || worker.LivenessProbe != nil || worker.StartupProbe != nil || worker.ReadinessProbe != nil || len(worker.EnvFrom) > 0 {
		return nil, fmt.Errorf("spec.template.spec.containers[worker]: startup, lifecycle, probes and envFrom are managed by Pilot")
	}
	for _, e := range worker.Env {
		if strings.HasPrefix(e.Name, "PILOT_") || strings.HasPrefix(e.Name, "NODE_INFRA_") || e.Name == "POD_IP" || strings.HasPrefix(e.Name, "KUBERNETES_SERVICE_") {
			return nil, fmt.Errorf("spec.template: worker environment %q is reserved", e.Name)
		}
	}
	if worker.Image != "" && set.Spec.Image != "" && worker.Image != set.Spec.Image {
		return nil, fmt.Errorf("spec.image conflicts with spec.template.spec.containers[worker].image")
	}
	if worker.Image == "" {
		worker.Image = set.Spec.Image
	}
	if worker.Image == "" {
		worker.Image = d.Image
	}
	if worker.Image == "" {
		return nil, fmt.Errorf("spec.image: no worker image or installation default")
	}
	r, err := mergeResources(set.Spec.Resources, worker.Resources, d.Resources)
	if err != nil {
		return nil, err
	}
	worker.Resources = r
	if worker.SecurityContext == nil {
		worker.SecurityContext = &corev1.SecurityContext{}
	}
	if worker.SecurityContext.Privileged != nil && !*worker.SecurityContext.Privileged {
		return nil, fmt.Errorf("worker must run privileged")
	}
	ctx := worker.SecurityContext
	if ctx.RunAsUser != nil && *ctx.RunAsUser != 0 || ctx.RunAsNonRoot != nil && *ctx.RunAsNonRoot {
		return nil, fmt.Errorf("worker requires uid 0")
	}
	yes, no := true, false
	root := int64(0)
	ctx.RunAsUser, ctx.RunAsNonRoot = &root, &no
	worker.SecurityContext.Privileged = &yes
	s.AutomountServiceAccountToken = &no
	worker.ReadinessProbe = &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"/usr/libexec/node-infra/node-infra-runtime", "health"}}},
		PeriodSeconds: 5, TimeoutSeconds: 4, FailureThreshold: 2,
	}
	s.Containers = append([]corev1.Container{worker}, extra...)
	return &corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: metadata(t.ObjectMeta, name, set.Namespace), Spec: *s}, nil
}

// SPDX-License-Identifier: Apache-2.0

package render

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

func budget(cpu, memory string) v.ResourceList {
	return v.ResourceList{v.ResourceCPU: resource.MustParse(cpu), v.ResourceMemory: resource.MustParse(memory)}
}

func defaults() Defaults {
	return Defaults{
		Image:     "registry.example.com/node:v1",
		Reserve:   budget("1", "4Gi"),
		Resources: v.ResourceRequirements{Limits: budget("8", "24Gi")},
	}
}

func sample() *v1.WorkerSet {
	return &v1.WorkerSet{ObjectMeta: m.ObjectMeta{Name: "lab", Namespace: "research"}}
}

func plan(t *testing.T, set *v1.WorkerSet, d Defaults) *Plan {
	t.Helper()
	original, _ := json.Marshal([]any{set, d})
	p, err := Build(set, 0, d)
	if err != nil {
		t.Fatal(err)
	}
	rendered, _ := json.Marshal([]any{set, d})
	if !bytes.Equal(original, rendered) {
		t.Fatal("render mutated the input")
	}
	return p
}

func TestDefaultWorker(t *testing.T) {
	p := plan(t, sample(), defaults())
	s := p.Pod.Spec
	if p.Pod.Name != "lab-0" || s.RestartPolicy != v.RestartPolicyNever || *s.TerminationGracePeriodSeconds != 420 || *s.AutomountServiceAccountToken || len(s.Containers) != 1 {
		t.Fatalf("unexpected Pod: %#v", p.Pod)
	}
	w := s.Containers[0]
	if w.Image != defaults().Image || w.Name != "worker" || !*w.SecurityContext.Privileged ||
		w.ReadinessProbe.Exec.Command[1] != "health" || w.LivenessProbe != nil || w.StartupProbe != nil {
		t.Fatalf("unexpected system container: %#v", w)
	}
	if !w.Resources.Requests.Cpu().Equal(resource.MustParse("8")) || !p.Allocatable.Cpu().Equal(resource.MustParse("7")) || !p.Allocatable.Memory().Equal(resource.MustParse("20Gi")) {
		t.Fatalf("wrong budget: %v => %v", w.Resources, p.Allocatable)
	}
	var site siteConfig
	if err := yaml.Unmarshal(p.Conductor, &site); err != nil {
		t.Fatal(err)
	}
	pools := site.Listen.Pools
	if len(pools) != 1 || pools[0].Name != "default" || *pools[0].Allocatable.CPU != 7 || *pools[0].Allocatable.Memory != "20GiB" || site.API.Listen != "0.0.0.0:3000" || site.API.Domain != "lab-0.research.svc" {
		t.Fatalf("unexpected instance config\n%s", p.Conductor)
	}
	if string(p.Areas) != "{\"areas\":[]}" || len(p.Routes) != 0 || len(p.Services) != 2 {
		t.Fatalf("unexpected networking: %#v", p)
	}
	for i, svc := range p.Services {
		role := []string{"api", "proxy"}[i]
		if svc.Name != "lab-0-"+role || svc.Spec.ClusterIP != "None" || svc.Spec.Selector[PodUIDLabel] != "pending" || svc.Spec.Ports[0].Port != 3000+int32(i) {
			t.Fatalf("unexpected Service: %#v", svc)
		}
	}
}

func TestMergeTemplate(t *testing.T) {
	set := sample()
	set.Spec.Image = "other"
	set.Spec.Resources.Requests = budget("8000m", "12Gi")
	set.Spec.Template.Spec = v.PodSpec{
		NodeSelector: map[string]string{"kvm": "yes"},
		Containers: []v.Container{
			{Name: "metrics", Image: "metrics:v1"},
			{Name: "worker", Image: "other", Resources: v.ResourceRequirements{
				Requests: v.ResourceList{v.ResourceCPU: resource.MustParse("8")},
				Limits:   v.ResourceList{v.ResourceEphemeralStorage: resource.MustParse("20Gi")},
			}},
		},
	}
	p := plan(t, set, defaults())
	spec := p.Pod.Spec
	r := spec.Containers[0].Resources
	if len(spec.Containers) != 2 || spec.Containers[0].Image != "other" || spec.Containers[1].Name != "metrics" || spec.NodeSelector["kvm"] != "yes" {
		t.Fatal("merged Pod lost template fields")
	}
	if _, limited := r.Limits[v.ResourceCPU]; limited || r.Limits.Memory().Value() != 12<<30 || r.Requests.StorageEphemeral().Value() != 20<<30 {
		t.Fatalf("unexpected resources: %v", r)
	}
	set.Spec.Resources.Limits = budget("12", "24Gi")
	p = plan(t, set, defaults())
	if p.Allocatable.Cpu().MilliValue() != 7000 || p.Allocatable.Memory().Value() != 8<<30 {
		t.Fatal("burst headroom must not count towards net capacity")
	}
	set.Spec.Resources.Requests[v.ResourceCPU] = resource.MustParse("4")
	if err := Validate(set, defaults()); err == nil || !strings.Contains(err.Error(), "containers[worker].resources.requests.cpu") {
		t.Fatalf("expected conflict paths: %v", err)
	}
}

func TestConductorBudget(t *testing.T) {
	d := defaults()
	d.Conductor = []byte("resource_listen:\n  pools:\n    - name: green\n      allocatable: {cpu: 3, memory: 6GB}\n    - name: blue\n      allocatable: {cpu: 4, memory: 13GiB}\n")
	p := plan(t, sample(), d)
	if p.Allocatable.Cpu().MilliValue() != 7000 || p.Allocatable.Memory().Value() != 19<<30 || bytes.Contains(p.Conductor, []byte("pools:")) {
		t.Fatalf("explicit pools replaced or discounted twice: %s", p.Conductor)
	}
	d.Conductor = []byte("resource_listen:\n  resources: {physical_memory: auto, host_reserved: {memory: 6GiB}}")
	p = plan(t, sample(), d)
	if !bytes.Contains(p.Conductor, []byte("physical_memory: 24GiB")) || p.Allocatable.Memory().Value() != 18<<30-int64(math.Floor(float64(18<<30)*0.1)) {
		t.Fatalf("legacy host budget escaped container: %s", p.Conductor)
	}
	for _, site := range []string{
		"api: {listen: '127.0.0.1:3000'}",
		"resource_listen: {enabled: false}",
		"resource_listen: {pools: []}",
		"resource_listen: {pools: [{name: a, allocatable: {memory: 21GiB}}]}",
		"resource_listen: {pools: [{name: a, allocatable: {cpu: 7.001, memory: 10GiB}}]}",
		"resource_listen: {pools: [{name: a, allocatable: {memory: 10GiB}}, {name: a, allocatable: {memory: 10GiB}}]}",
		"resource_listen: {resources: {physical_memory: 48GiB}}",
	} {
		d.Conductor = []byte(site)
		if err := Validate(sample(), d); err == nil {
			t.Errorf("accepted invalid site: %q", site)
		}
	}
	for milli := int64(1); milli <= 64000; milli++ {
		if math.Ceil(nativeCPU(milli)*1000) != float64(milli) {
			t.Fatalf("rounded cpu: %dm", milli)
		}
	}
}

func TestInvalidTemplate(t *testing.T) {
	for _, override := range []string{
		"resources: {limits: {cpu: 1}}",
		"resources: {limits: {memory: 4Gi}}",
		"resources: {requests: {cpu: 12}, limits: {cpu: 8}}",
		"template: {metadata: {labels: {pilot.kuasar-sandbox.io/pod-uid: stolen}}}",
		"template: {spec: {hostNetwork: true}}",
		"template: {spec: {restartPolicy: Always}}",
		"template: {spec: {serviceAccountName: other}}",
		"template: {spec: {volumes: [{name: host, hostPath: {path: /}}]}}",
		"template: {spec: {containers: [{name: worker, command: [other]}]}}",
		"template: {spec: {containers: [{name: worker, env: [{name: PILOT_POD_UID}]}]}}",
		"template: {spec: {containers: [{name: worker, ports: [{hostPort: 3000}]}]}}",
		"template: {spec: {containers: [{name: worker}, {name: worker}]}}",
		"template: {spec: {containers: [{name: worker, securityContext: {privileged: false}}]}}",
		"template: {spec: {containers: [{name: worker, securityContext: {runAsNonRoot: true}}]}}",
		"template: {spec: {containers: [{name: worker, volumeMounts: [{name: extra, mountPath: /opt/other/../pilot/auth}]}]}}",
		"volumeClaimTemplate: {spec: {volumeMode: Block}}",
		"volumeClaimTemplate: {spec: {volumeName: shared}}",
		"image: other\ntemplate: {spec: {containers: [{name: worker, image: wrong}]}}",
	} {
		set := sample()
		if err := yaml.Unmarshal([]byte(override), &set.Spec); err != nil {
			t.Fatal(err)
		}
		if err := Validate(set, defaults()); err == nil {
			t.Errorf("accepted unsafe template: %s", override)
		}
	}
}

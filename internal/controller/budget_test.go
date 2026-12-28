// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	v "k8s.io/api/core/v1"
	q "k8s.io/apimachinery/pkg/api/resource"
)

func TestBudgetCountsRetainedObjects(t *testing.T) {
	b := budget{}
	add := func(class, size string, retire bool) {
		c := new(v.PersistentVolumeClaim)
		c.Spec.StorageClassName = &class
		c.Spec.Resources.Requests = v.ResourceList{v.ResourceStorage: q.MustParse(size)}
		b.generation(c, retire)
	}
	add("fast", "50Gi", true)
	add("fast", "50Gi", true)
	add("standard", "100Gi", false)
	for key, expected := range map[v.ResourceName]string{
		"persistentvolumeclaims": "3", "count/persistentvolumeclaims": "3",
		"configmaps": "8", "count/configmaps": "8",
		"secrets": "3", "count/secrets": "3",
		"requests.storage": "200Gi",
		"fast.storageclass.storage.k8s.io/persistentvolumeclaims":     "2",
		"fast.storageclass.storage.k8s.io/requests.storage":           "100Gi",
		"standard.storageclass.storage.k8s.io/persistentvolumeclaims": "1",
		"standard.storageclass.storage.k8s.io/requests.storage":       "100Gi",
	} {
		if got := b[key]; got.Cmp(q.MustParse(expected)) != 0 {
			t.Errorf("%s = %s, expected %s", key, got.String(), expected)
		}
	}
}

func TestBudgetRejectsUnknownOrStaleUsage(t *testing.T) {
	b := budget{}
	b.count(v.ResourceConfigMaps, 2)
	quota := new(v.ResourceQuota)
	const key = "count/configmaps"
	quota.Spec.Hard = v.ResourceList{key: q.MustParse("10")}
	quota.Status.Hard = quota.Spec.Hard.DeepCopy()
	check := func(want string) {
		t.Helper()
		err := b.check(quota)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
	check("waiting")
	quota.Status.Used = v.ResourceList{key: q.MustParse("8")}
	check("")
	quota.Spec.Hard[key] = q.MustParse("9")
	check("waiting")
	quota.Status.Hard[key] = q.MustParse("9")
	check("requires 2 additional")
	quota.Spec.Hard = v.ResourceList{"pods": q.MustParse("1")}
	check("")
}

func TestShrinkToZeroRequiresReceiptBudget(t *testing.T) {
	g := &group{quotaBlocked: true}
	population := map[int32]*v1.Worker{0: {}}
	if g.selectOrdinal([]int32{0}, population, 0) != -1 {
		t.Fatal("allocated retirement before checking receipt capacity")
	}
	population[0].Status.Update = &v1.WorkerUpdate{Shrink: true}
	if g.selectOrdinal([]int32{0}, population, 0) != 0 {
		t.Fatal("lost the active operation needed to handle cancellation")
	}
}

func TestAdmittedPodBudget(t *testing.T) {
	resources := func(cpu, memory string) v.ResourceRequirements {
		return v.ResourceRequirements{
			Requests: v.ResourceList{v.ResourceCPU: q.MustParse(cpu), v.ResourceMemory: q.MustParse(memory)},
			Limits:   v.ResourceList{v.ResourceCPU: q.MustParse(cpu), v.ResourceMemory: q.MustParse("3Gi")},
		}
	}
	p := v.PodSpec{
		Containers: []v.Container{{Resources: resources("1", "1Gi")}},
		InitContainers: []v.Container{
			{Resources: resources("500m", "1Gi"), RestartPolicy: ptr(v.ContainerRestartPolicyAlways)},
			{Resources: resources("2", "2Gi")},
		},
		Overhead: v.ResourceList{v.ResourceCPU: q.MustParse("500m"), v.ResourceMemory: q.MustParse("1Gi")},
	}
	next := podCost(p)
	for k, want := range map[v.ResourceName]string{
		"cpu": "3", "requests.cpu": "3", "limits.cpu": "3",
		"memory": "4Gi", "requests.memory": "4Gi", "limits.memory": "7Gi",
	} {
		if got := next[k]; got.Cmp(q.MustParse(want)) != 0 {
			t.Fatalf("%s = %s, expected %s", k, got.String(), want)
		}
	}
	old := podCost(v.PodSpec{Containers: p.Containers})
	b, delta := budget{}, budget{}
	for range 3 {
		b.podStep(delta, next, old)
	}
	// Three 1->3 replacements. Requests grow by six. The last dry-run
	// still sees the final old Pod and needs seven units of headroom.
	if got := b["requests.cpu"]; got.Cmp(q.MustParse("7")) != 0 {
		t.Fatal(got)
	}
	if got := delta["limits.cpu"]; got.Cmp(q.MustParse("6")) != 0 {
		t.Fatal(got)
	}
	quota := &v.ResourceQuota{}
	quota.Spec.Hard = v.ResourceList{"requests.cpu": q.MustParse("6")}
	quota.Status.Hard = quota.Spec.Hard.DeepCopy()
	quota.Status.Used = v.ResourceList{"requests.cpu": q.MustParse("3")}
	if err := b.check(quota); err == nil {
		t.Fatal("independent dry-runs spent the same three free CPUs")
	}
}

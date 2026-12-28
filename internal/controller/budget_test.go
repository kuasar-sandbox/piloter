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

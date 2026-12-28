// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestEgressRollbackAfterLostReceipt(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ready, first bool
	}{
		{"serving", true, false},
		{"unready", false, false},
		{"before-first-ready", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, client := lifecycleFixture(t)
			plan := &render.Plan{Areas: []byte(`{"areas":[{"vni":8}]}`), Egress: v1.EgressStatus{VNIs: []int32{8}}}
			a := management.Revision(plan.Areas)
			i.areas = a
			i.p.SetAnnotations(map[string]string{prefix + "initial-areas": a, prefix + "runtime-secret": "missing"})
			if !tc.first {
				i.w.Status.Egress = plan.Egress
				i.w.Status.Egress.AppliedAreasRevision = a
				condition(&i.w.Status.Conditions, i.w.Generation, "EgressReady", true, "Applied", a)
			}
			if pending, err := i.syncEgress(plan, tc.ready); pending || err != nil {
				t.Fatal("unexpected initial reload", err)
			}
			projected := func() string {
				t.Helper()
				cm, err := i.get(cms, i.id()+"-areas")
				if err != nil || cm == nil {
					t.Fatal("missing projection", err)
				}
				data, _, _ := unstructured.NestedString(cm.Object, "data", "areas.json")
				return management.Revision([]byte(data))
			}
			b := &render.Plan{Areas: []byte(`{"areas":[{"vni":9}]}`), Egress: v1.EgressStatus{VNIs: []int32{9}}}
			i.areas = management.Revision(b.Areas)
			if pending, err := i.syncEgress(b, tc.ready); err != nil || !pending || projected() != a {
				t.Fatal("published B before invalidating A", err)
			}
			if i.w.Status.Egress.AppliedAreasRevision != "" || !meta.IsStatusConditionFalse(i.w.Status.Conditions, "EgressReady") {
				t.Fatal("stale receipt survived policy change")
			}
			if err := i.status(workers, i.x, i.w.Status); err != nil {
				t.Fatal(err)
			}
			// The gateway can consume B without the controller receiving an
			// acknowledgement. Lose that round's in-memory state completely.
			if pending, err := i.syncEgress(b, tc.ready); err != nil || !pending || projected() != i.areas {
				t.Fatal("B was not published after invalidation", err)
			}
			if i.p.GetAnnotations()[prefix+"requested-areas"] != i.areas {
				t.Fatal("kubelet refresh for B not requested")
			}
			saved, err := i.get(workers, i.w.Name)
			if err != nil {
				t.Fatal(err)
			}
			i.w, err = decode[v1.Worker](saved)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.ready {
				condition(&i.w.Status.Conditions, i.w.Generation, "EgressReady", false, "Unreachable", "temporarily unobservable")
			}
			client.ClearActions()
			i.areas = a
			if pending, err := i.syncEgress(plan, tc.ready); err != nil || !pending || projected() != a {
				t.Fatal("rollback trusted the stale receipt", err)
			}
			if i.p.GetAnnotations()[prefix+"requested-areas"] != a {
				t.Fatal("kubelet refresh for A not requested on rollback")
			}
			// Without the management credential, the reload must be attempted
			// and must keep A unconfirmed until a later successful response.
			for _, action := range client.Actions() {
				if action.Matches("get", "secrets") && meta.IsStatusConditionFalse(i.w.Status.Conditions, "EgressReady") {
					return
				}
			}
			t.Fatal("no fresh reload attempted for A")
		})
	}
}

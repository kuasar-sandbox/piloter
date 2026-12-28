// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	quantity "k8s.io/apimachinery/pkg/api/resource"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	u "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kt "k8s.io/client-go/testing"
)

func retainedVolume(t *testing.T, i *instance) (*obj, *obj) {
	t.Helper()
	s := &i.w.Status
	s.DataClaimUID, s.DataClaimName = "claim-id", "data-"+i.slot()
	s.DataVolumeUID, s.DataKeyUID = "volume-id", "key-id"
	claim := newObject("PersistentVolumeClaim", s.DataClaimName, pvc)
	claim.SetUID(s.DataClaimUID)
	claim.SetLabels(i.labels())
	claim.Object["spec"] = map[string]any{"volumeName": "volume"}
	claim.Object["status"] = map[string]any{"phase": "Bound"}
	vol := newObject("PersistentVolume", "volume", pv)
	vol.SetUID(s.DataVolumeUID)
	vol.Object["spec"] = map[string]any{"claimRef": map[string]any{"uid": string(s.DataClaimUID)}, "csi": map[string]any{"driver": "example.csi", "volumeHandle": "handle"}}
	vol.Object["status"] = map[string]any{"phase": "Bound"}
	key := secret("key-"+i.slot(), map[string][]byte{"key": []byte(strings.Repeat("k", 64))})
	key.SetLabels(i.labels())
	key.SetUID(s.DataKeyUID)
	mark := newObject("ConfigMap", "bound-"+i.slot(), cms)
	mark.SetLabels(i.labels())
	mark.SetUID("record")
	mark.Object["immutable"] = true
	mark.Object["data"] = map[string]any{"volume": string(s.DataVolumeUID), "claim": string(s.DataClaimUID), "key": string(s.DataKeyUID), "driver": "example.csi", "handle": "handle"}
	for r, x := range map[resource]*obj{pvc: claim, cms: mark, secrets: key} {
		if _, err := i.create(r, x); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := i.api(pv).Create(i.ctx, vol, m.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return claim, mark
}

func TestOriginalVolumeEvidence(t *testing.T) {
	i, _ := lifecycleFixture(t)
	claim, mark := retainedVolume(t, i)
	if err := i.recordVolume(claim, nil); err != nil {
		t.Fatal(err)
	}
	if err := i.remove(cms, mark); err != nil {
		t.Fatal(err)
	}
	if _, _, err := i.storage(); err == nil {
		t.Fatal("lost record accepted")
	}
	if err := i.recordVolume(claim, nil); err == nil {
		t.Fatal("lost record recreated")
	}
	if record, err := i.get(cms, mark.GetName()); err != nil || record != nil {
		t.Fatal("replacement evidence created", err)
	}
	mark.SetUID("recreated")
	if _, err := i.create(cms, mark); err != nil {
		t.Fatal(err)
	}
	if _, _, err := i.storage(); err == nil {
		t.Fatal("a recreated copy of the record was accepted")
	}
	if err := i.remove(cms, mark); err != nil {
		t.Fatal(err)
	}
	mark.SetUID("record")
	_ = u.SetNestedField(mark.Object, "other-uid", "data", "volume")
	if _, err := i.create(cms, mark); err != nil {
		t.Fatal(err)
	}
	if _, _, err := i.storage(); err == nil || i.w.Status.DataVolumeUID != "volume-id" {
		t.Fatal("record overwrote original UID")
	}
	if err := i.remove(pods, i.p); err != nil {
		t.Fatal(err)
	}
	if err := i.checkReleased(claim); err != nil {
		t.Fatal(err)
	}
	_ = u.SetNestedField(claim.Object, "", "spec", "volumeName")
	if err := i.checkReleased(claim); err == nil {
		t.Fatal("missing binding bypassed attachment check")
	}
}

func TestRolloutOrder(t *testing.T) {
	worker := func(ord int32, current, target string, ok bool) *v1.Worker {
		w := &v1.Worker{}
		w.Spec.Ordinal, w.Spec.DesiredState, w.Spec.RevisionName = ord, "Running", target
		w.Status.CurrentRevision = current
		condition(&w.Status.Conditions, 0, "Ready", true, "Available", "")
		condition(&w.Status.Conditions, 0, "Available", ok, "Serving", "")
		return w
	}
	lo, hi := worker(0, "A", "A", true), worker(1, "A", "A", true)
	all := map[int32]*v1.Worker{0: lo, 1: hi}
	ords := []int32{1, 0}
	g := &group{version: "B"}
	check := func(n, want int32) {
		t.Helper()
		if got := g.selectOrdinal(ords, all, n); got != want {
			t.Fatalf("selected %d, want %d", got, want)
		}
	}
	check(2, 1)
	// Withhold another scale-out member. While the last member is
	// unverified it must be able to take a correction before a pending
	// maintenance request consumes the operation slot.
	lo.Annotations = map[string]string{maintenance: "true"}
	hi.Status.CurrentRevision = ""
	check(3, 1)
	hi.Status.CurrentRevision = "A"
	check(3, 0)
	lo.Annotations = nil
	check(1, 1)
	check(0, 1)
	hi.Spec.RevisionName, hi.Status.CurrentRevision = "B", "B"
	check(2, 0)
	// Selection reserves the slot. Actual peer health is checked immediately
	// before drain, including when a Pod has lost its Proxy after assignment.
	lo.Status.Update = &v1.WorkerUpdate{OperationID: "op", SourceRevision: "A", TargetRevision: "B", Phase: "Draining"}
	g.version = "C"
	check(2, 0)
	g.version = "A"
	check(2, 0)
	hi.Annotations = map[string]string{maintenance: "true"}
	check(2, 0)
	lo.Status.Update = nil
	check(2, 1)
	hi.Annotations = nil
	hi.Spec.RevisionName, hi.Status.CurrentRevision = "A", "A"
	check(2, -1)
	for _, w := range all {
		condition(&w.Status.Conditions, 0, "CredentialsExpiring", true, "RenewalDue", "")
	}
	check(2, 1)
	lo.Status.Update = &v1.WorkerUpdate{OperationID: "renewal", Renewal: true}
	check(2, 0)
	g.configErr = fmt.Errorf("unavailable input")
	check(2, 0)
	lo.Status.Update = nil
	check(1, -1)
	check(0, 1)
}

func TestActionIsScopedToOperationAndPhase(t *testing.T) {
	op := &v1.WorkerUpdate{OperationID: "current"}
	for phase, cmd := range map[string]string{"WaitingForDrain": "drain", "WaitingForRetirement": "drain", "Drained": "seal", "Sealed": "retire", "WaitingForBootstrap": "bootstrap"} {
		op.Phase = phase
		if !validAction(op, cmd+":current") || validAction(op, cmd+":old") {
			t.Fatal(phase)
		}
		for _, other := range []string{"drain", "seal", "retire", "bootstrap"} {
			if other != cmd && validAction(op, other+":current") {
				t.Fatal(phase, other)
			}
		}
	}
	op.Phase = "Stopping"
	if validAction(op, "retire:current") {
		t.Fatal("replayed a consumed approval")
	}
}

func TestRenewalBoundToExactPod(t *testing.T) {
	i, _ := lifecycleFixture(t)
	i.image = "registry.example.com/node:v1"
	i.defaults.Image = i.image
	i.defaults.Resources.Limits = v.ResourceList{v.ResourceCPU: quantity.MustParse("8"), v.ResourceMemory: quantity.MustParse("24Gi")}
	i.defaults.Reserve = v.ResourceList{v.ResourceCPU: quantity.MustParse("1"), v.ResourceMemory: quantity.MustParse("4Gi")}
	i.w.Status.CurrentRevision = i.version
	i.w.Status.DataClaimName = "data-set-0"
	i.w.Status.ActiveDataGeneration = legacyGeneration
	i.w.Status.PermitIssued = true
	for _, typ := range []string{"Ready", "Available", "CredentialsExpiring"} {
		condition(&i.w.Status.Conditions, i.w.Generation, typ, true, "Serving", "")
	}
	save := func() *obj {
		t.Helper()
		x, err := i.get(workers, i.w.Name)
		if err != nil {
			t.Fatal(err)
		}
		x.Object["status"] = encode(map[string]any{"status": i.w.Status}).Object["status"]
		x, err = i.api(workers).Update(i.ctx, x, m.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	if err := i.dispatch(save(), 0, 1, 0); err != nil {
		t.Fatal(err)
	}
	x, err := i.get(workers, i.w.Name)
	if err != nil || x.GetAnnotations()[renewPodUID] != "pod" {
		t.Fatal("not bound to original Pod", x, err)
	}
	i.w.Status.PodRef.UID = "replacement"
	if err := i.dispatch(save(), 0, 1, 0); err != nil {
		t.Fatal(err)
	}
	x, err = i.get(workers, i.w.Name)
	if err != nil || x.GetAnnotations()[renewPodUID] != "" {
		t.Fatal("renewal leaked into replacement", x, err)
	}
}

func TestCrashedWorkerRequestsSidecarShutdown(t *testing.T) {
	i, client := lifecycleFixture(t)
	node := newObject("Node", "node", nodes)
	node.SetUID("node-id")
	node.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	if _, err := i.api(nodes).Create(i.ctx, node, m.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	p, err := decode[v.Pod](i.p)
	if err != nil {
		t.Fatal(err)
	}
	p.Spec.RestartPolicy = v.RestartPolicyNever
	p.Spec.Containers = append(p.Spec.Containers, v.Container{Name: "sidecar"})
	p.Annotations = map[string]string{issued: "pod", management.Permit: "pod"}
	p.Status.ContainerStatuses = []v.ContainerStatus{
		{Name: "worker", ContainerID: "container", State: v.ContainerState{Terminated: &v.ContainerStateTerminated{ContainerID: "container", Reason: "Error", FinishedAt: m.Now()}}},
		{Name: "sidecar", ContainerID: "aux", State: v.ContainerState{Running: &v.ContainerStateRunning{}}},
	}
	if !verifiedMainExit(p, "container") || verifiedExit(p, "container") {
		t.Fatal("trusted main exit must not release a running sidecar")
	}
	if verifiedMainExit(p, "other") {
		t.Fatal("wrong main UID accepted")
	}
	if _, err := i.api(pods).Update(i.ctx, encode(p), m.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	deleting := false
	client.PrependReactor("delete", "pods", func(a kt.Action) (bool, runtime.Object, error) { deleting = true; return true, nil, nil })
	if err := i.reconcile(); err != nil {
		t.Fatal(err)
	}
	current, err := i.get(pods, i.w.Name)
	if err != nil || !deleting || !slices.Contains(current.GetFinalizers(), final) || i.w.Status.StoppedPodUID != "" || current.GetAnnotations()[approved] != "pod" || current.GetAnnotations()[management.Permit] != "" {
		t.Fatalf("sidecar not stopped safely: %v %#v", err, current)
	}
}

func TestBackendAvailability(t *testing.T) {
	i, _ := lifecycleFixture(t)
	i.podState = &v.Pod{ObjectMeta: m.ObjectMeta{UID: "pod"}, Status: v.PodStatus{PodIP: "10.0.0.1", PodIPs: []v.PodIP{{IP: "10.0.0.1"}, {IP: "2001:db8::99"}}}}
	backends := map[string]*obj{}
	for role, target := range map[string]int64{"api": 3000, "proxy": 3001} {
		name := i.w.Name + "-" + role
		x := newObject("EndpointSlice", name, slicesAPI)
		x.SetLabels(map[string]string{"kubernetes.io/service-name": name})
		x.Object["ports"] = []any{map[string]any{"name": "metric", "port": int64(9090)}, map[string]any{"name": role, "port": target, "protocol": "TCP"}}
		x.Object["endpoints"] = []any{map[string]any{"addresses": []any{"2001:db8::99"}, "targetRef": map[string]any{"kind": "Pod", "namespace": "lab", "name": "lab-0", "uid": "pod"}, "conditions": map[string]any{"ready": true}}}
		if _, err := i.create(slicesAPI, x); err != nil {
			t.Fatal(err)
		}
		backends[role] = x
	}
	i.checkAvailability()
	if !meta.IsStatusConditionTrue(i.w.Status.Conditions, "Available") {
		t.Fatal(i.w.Status.Conditions)
	}
	for _, field := range []string{"uid", "ready", "unknown", "serving", "terminating", "address", "port", "protocol"} {
		x := backends["proxy"].DeepCopy()
		ep := x.Object["endpoints"].([]any)[0].(map[string]any)
		port := x.Object["ports"].([]any)[1].(map[string]any)
		switch field {
		case "uid":
			ep["targetRef"].(map[string]any)["uid"] = "old"
		case "ready":
			ep["conditions"].(map[string]any)["ready"] = false
		case "unknown":
			delete(ep["conditions"].(map[string]any), "ready")
		case "serving":
			ep["conditions"].(map[string]any)["serving"] = false
		case "terminating":
			ep["conditions"].(map[string]any)["terminating"] = true
		case "address":
			ep["addresses"] = []any{"10.0.0.2"}
		case "port":
			port["port"] = int64(3000)
		case "protocol":
			port["protocol"] = "UDP"
		}
		if _, err := i.api(slicesAPI).Update(i.ctx, x, m.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		i.checkAvailability()
		if !meta.IsStatusConditionFalse(i.w.Status.Conditions, "Available") {
			t.Fatal("invalid backend accepted", field)
		}
	}
}

func TestTemplateMetadataRemoval(t *testing.T) {
	i, _ := lifecycleFixture(t)
	for _, r := range []resource{routes, services} {
		old := newObject("Example", "lab-0-api", r)
		old.Object["spec"] = map[string]any{}
		old.SetAnnotations(map[string]string{"third-party": "kept"})
		old.SetLabels(map[string]string{"third-party": "kept"})
		x := old.DeepCopy()
		x.SetAnnotations(map[string]string{"example.org/policy": "on"})
		x.SetLabels(map[string]string{"example.org/role": "service"})
		i.prepareUpdate(r, x, old)
		x.SetAnnotations(nil)
		x.SetLabels(nil)
		i.prepareUpdate(r, x, old)
		if old.GetLabels()["example.org/role"] != "" || old.GetAnnotations()["example.org/policy"] != "" ||
			old.GetAnnotations()["third-party"] != "kept" || old.GetLabels()["third-party"] != "kept" {
			t.Fatal("metadata ownership lost", old)
		}
	}
}

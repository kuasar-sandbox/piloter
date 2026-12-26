// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"strings"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"
)

func lifecycleFixture(t *testing.T) (*instance, *fake.FakeDynamicClient) {
	t.Helper()
	parent := newObject("WorkerSet", "lab", sets)
	parent.SetNamespace("lab")
	parent.SetUID("set")
	parent.SetFinalizers([]string{final})
	parent.Object["spec"] = map[string]any{"replicas": int64(1)}
	set, err := decode[v1.WorkerSet](parent)
	if err != nil {
		t.Fatal(err)
	}
	x := newObject("Worker", "lab-0", workers)
	x.SetUID("worker")
	x.SetNamespace("lab")
	x.SetFinalizers([]string{final})
	bind(x, parent)
	x.Object["spec"] = map[string]any{"revisionName": "rev", "desiredState": "Running", "ordinal": int64(0)}
	w, err := decode[v1.Worker](x)
	if err != nil {
		t.Fatal(err)
	}
	w.Status.PodRef = &v.ObjectReference{Name: w.Name, UID: "pod"}
	w.Status.NodeName, w.Status.NodeUID, w.Status.ContainerID = "node", "node-id", "container"
	w.Status.AuthorizedPodUID = "pod"
	x.Object["status"] = encode(map[string]any{"status": w.Status}).Object["status"]
	p := newObject("Pod", w.Name, pods)
	p.SetNamespace(w.Namespace)
	p.SetUID("pod")
	p.SetResourceVersion("23")
	p.SetLabels(map[string]string{revLabel: "rev"})
	p.SetFinalizers([]string{final})
	bind(p, x)
	p.Object["spec"] = map[string]any{"nodeName": "node", "containers": []any{map[string]any{"name": "worker"}}}
	c := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[resource]string{
		workers: "WorkerList", pods: "PodList", secrets: "SecretList", slicesAPI: "EndpointSliceList",
		gvr("storage.k8s.io", "v1", "volumeattachments"): "VolumeAttachmentList",
	}, parent, x, p)
	ctrl := &Controller{Namespace: w.Namespace, Client: c, SiteConfig: "missing"}
	g := &group{scope: scope{ctrl, t.Context()}, parent: parent, set: set, version: "rev", site: map[string][]byte{"manifest.yaml": []byte("{}")}}
	return &instance{group: g, w: w, x: x, p: p}, c
}

func TestCancelBeforePermit(t *testing.T) {
	for _, conflict := range []bool{true, false} {
		i, c := lifecycleFixture(t)
		i.w.Spec.DesiredState = "Maintenance"
		c.PrependReactor("patch", "pods", func(action kt.Action) (bool, runtime.Object, error) {
			var p struct {
				Metadata m.ObjectMeta `json:"metadata"`
			}
			if err := json.Unmarshal(action.(kt.PatchAction).GetPatch(), &p); err != nil {
				t.Fatal(err)
			}
			a := p.Metadata
			if a.ResourceVersion != "23" || a.UID != "pod" || a.Annotations[approved] != "pod" || a.Annotations[cancelled] != "pod" {
				t.Fatalf("unsafe grant cancellation: %+v", a)
			}
			if conflict {
				return true, nil, apierrors.NewConflict(pods.GroupResource(), i.w.Name, nil)
			}
			return false, nil, nil
		})
		err := i.reconcile()
		if conflict {
			if !apierrors.IsConflict(err) || i.w.Status.AuthorizedPodUID != "pod" {
				t.Fatal(err, i.w.Status)
			}
			continue
		}
		if err != nil || i.w.Status.AuthorizedPodUID != "" {
			t.Fatal(err, i.w.Status)
		}
		p, err := i.get(pods, i.w.Name)
		if err != nil || p == nil || p.GetAnnotations()[approved] != "pod" {
			t.Fatal("deleted before persisting cancellation", err)
		}
		// A crash before status persistence or a change of intent cannot grant
		// the cancelled Pod a permit.
		i.w.Status.AuthorizedPodUID = "pod"
		i.w.Spec.DesiredState = "Running"
		if err := i.reconcile(); err != nil || i.w.Status.AuthorizedPodUID != "" {
			t.Fatal(err)
		}
		if err := i.reconcile(); err != nil {
			t.Fatal(err)
		}
		if p, err = i.get(pods, i.w.Name); err != nil || p != nil {
			t.Fatal("cancelled Pod remains", err)
		}
	}
}

func TestPermitRevocationStillRequiresExit(t *testing.T) {
	i, _ := lifecycleFixture(t)
	i.w.Spec.DesiredState = "Retired"
	i.p.SetAnnotations(map[string]string{approved: "pod", issued: "pod"})
	if _, err := i.api(pods).Update(i.ctx, i.p, m.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := i.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := meta.FindStatusCondition(i.w.Status.Conditions, "Ready"); got == nil || got.Reason != "RecoveryBlocked" || i.w.Status.AuthorizedPodUID != "pod" || i.w.Status.StoppedPodUID != "" {
		t.Fatal("revoked permit bypassed Node and exit checks", got)
	}
}

func TestRuntimeSecretRetriesAndCleanup(t *testing.T) {
	i, _ := lifecycleFixture(t)
	plan := &render.Plan{Conductor: []byte("{}")}
	key := []byte(strings.Repeat("a", 64))
	name, err := i.runtimeSecret(plan, key)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := i.get(secrets, name)
	again, err := i.runtimeSecret(plan, key)
	after, _ := i.get(secrets, name)
	if err != nil || name != again || before.Object["data"].(map[string]any)["token"] != after.Object["data"].(map[string]any)["token"] {
		t.Fatal("changed credentials on retry", err)
	}
	if err = i.cleanupRuntimeSecrets(""); err == nil {
		t.Fatal("removed credentials with live Pod")
	}
	if err = i.remove(pods, i.p); err != nil {
		t.Fatal(err)
	}
	i.w.Status.PodRef.UID = "next"
	if name == i.runtimeSecretName() {
		t.Fatal("reused credentials after previous Pod")
	}
	dbKey := secret("key-"+i.slot(), map[string][]byte{"key": key})
	dbKey.SetLabels(i.labels())
	if _, err = i.create(secrets, dbKey); err != nil {
		t.Fatal(err)
	}
	if err = i.cleanupRuntimeSecrets(i.runtimeSecretName()); err != nil {
		t.Fatal(err)
	}
	if s, err := i.get(secrets, name); s != nil || err != nil {
		t.Fatal("stale credentials retained", err)
	}
	if s, err := i.get(secrets, dbKey.GetName()); s == nil || err != nil {
		t.Fatal("lost persistent key", err)
	}
}

func TestMissingSiteStillProcessesExistingWorkers(t *testing.T) {
	i, _ := lifecycleFixture(t)
	i.x.SetAnnotations(map[string]string{maintenance: "true"})
	if _, err := i.api(workers).Update(i.ctx, i.x, m.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := i.syncSet(i.parent); err != nil {
		t.Fatal(err)
	}
	x, err := i.get(workers, i.w.Name)
	if err != nil {
		t.Fatal(err)
	}
	w, err := decode[v1.Worker](x)
	if err != nil || w.Spec.DesiredState != "Maintenance" || w.Spec.RevisionName != "rev" {
		t.Fatal(w, err)
	}
	if err = i.remove(pods, i.p); err != nil {
		t.Fatal(err)
	}
	parent, err := i.get(sets, i.set.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err = i.syncSet(parent); err != nil {
		t.Fatal(err)
	}
	x, err = i.get(workers, i.w.Name)
	if err != nil {
		t.Fatal(err)
	}
	w, err = decode[v1.Worker](x)
	if err != nil {
		t.Fatal(err)
	}
	if got := meta.FindStatusCondition(w.Status.Conditions, "Ready"); got == nil || got.Reason != "RecoveryBlocked" {
		t.Fatal("missed lost Pod", got)
	}
}

func TestVerifiedExitRequiresAllContainers(t *testing.T) {
	status := func(name string) v.ContainerStatus {
		return v.ContainerStatus{Name: name, ContainerID: name, State: v.ContainerState{Terminated: &v.ContainerStateTerminated{ContainerID: name, FinishedAt: m.Now()}}}
	}
	p := &v.Pod{Spec: v.PodSpec{
		Containers:     []v.Container{{Name: "worker"}, {Name: "extra"}},
		InitContainers: []v.Container{{Name: "init"}},
	}, Status: v.PodStatus{
		ContainerStatuses:     []v.ContainerStatus{status("extra"), status("worker")},
		InitContainerStatuses: []v.ContainerStatus{status("init")},
	}}
	if !verifiedExit(p, "worker") {
		t.Fatal("valid exit rejected")
	}
	for _, mutate := range []func(*v.Pod){
		func(p *v.Pod) { p.Status.InitContainerStatuses = nil },
		func(p *v.Pod) { p.Status.ContainerStatuses[0] = status("worker") },
		func(p *v.Pod) { p.Status.ContainerStatuses[1].State.Terminated.Reason = "ContainerStatusUnknown" },
		func(p *v.Pod) { p.Status.ContainerStatuses[1].ContainerID = "different" },
		func(p *v.Pod) { p.Status.ContainerStatuses[1].RestartCount = 1 },
		func(p *v.Pod) { p.Status.Reason = "NodeLost" },
	} {
		bad := p.DeepCopy()
		mutate(bad)
		if verifiedExit(bad, "worker") {
			t.Fatal("accepted uncertain exit", bad.Status)
		}
	}
}

func TestRetryEgressWhileUnready(t *testing.T) {
	i, _ := lifecycleFixture(t)
	i.areas = "current"
	s := &i.w.Status
	if retryEgress(s, i.areas) {
		t.Fatal("reloaded before initial startup")
	}
	s.Egress.AppliedAreasRevision = "old"
	if !retryEgress(s, i.areas) {
		t.Fatal("failed to notice new configuration")
	}
	i.p.SetAnnotations(map[string]string{prefix + "runtime-secret": "missing"})
	if i.applyEgress(&render.Plan{}) || !meta.IsStatusConditionFalse(s.Conditions, "EgressReady") {
		t.Fatal("unconfirmed reload marked ready")
	}
	s.Egress.AppliedAreasRevision = i.areas
	if !retryEgress(s, i.areas) {
		t.Fatal("failed reload must be retried")
	}
}

func TestRetirementWaitsForDetachedVolumeAndRetainsClaim(t *testing.T) {
	i, c := lifecycleFixture(t)
	i.w.Spec.DesiredState = "Retired"
	s := &i.w.Status
	s.StoppedPodUID = s.AuthorizedPodUID
	s.DataVolumeUID = "volume-id"
	s.DataClaimUID, s.DataClaimName = "claim-id", "data-set-0"
	if err := i.remove(pods, i.p); err != nil {
		t.Fatal(err)
	}
	claim := newObject("PersistentVolumeClaim", s.DataClaimName, pvc)
	claim.SetUID(s.DataClaimUID)
	claim.SetLabels(i.labels())
	claim.Object["spec"] = map[string]any{"volumeName": "volume"}
	if _, err := i.create(pvc, claim); err != nil {
		t.Fatal(err)
	}
	at := gvr("storage.k8s.io", "v1", "volumeattachments")
	attachment := newObject("VolumeAttachment", "attached", at)
	attachment.Object["spec"] = map[string]any{"source": map[string]any{"persistentVolumeName": "volume"}}
	if _, err := c.Resource(at).Create(i.ctx, attachment, m.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := i.reconcile(); err != nil {
		t.Fatal(err)
	}
	if i.deleted || meta.FindStatusCondition(s.Conditions, "Ready").Reason != "RecoveryBlocked" {
		t.Fatal("retired with an attached volume")
	}
	if err := c.Resource(at).Delete(i.ctx, attachment.GetName(), m.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := i.reconcile(); err != nil || !i.deleted {
		t.Fatal("did not retire after release", err)
	}
	if kept, err := i.get(pvc, s.DataClaimName); err != nil || kept == nil || kept.GetUID() != s.DataClaimUID {
		t.Fatal("retirement lost the retained claim", err)
	}
}

func TestWithdrawPreviousSuccess(t *testing.T) {
	for _, reason := range []string{"RemovingEndpoints", "Stopping", "Stopped", "Maintenance", "Starting", "Blocked"} {
		i, _ := lifecycleFixture(t)
		for _, typ := range []string{"GatewayReady", "EgressReady"} {
			condition(&i.w.Status.Conditions, i.w.Generation, typ, true, "Confirmed", "old pod")
		}
		_ = i.wait(reason, "pending")
		for _, typ := range []string{"GatewayReady", "EgressReady"} {
			got := meta.FindStatusCondition(i.w.Status.Conditions, typ)
			if got == nil || got.Status != m.ConditionUnknown {
				t.Fatalf("%s: stale condition %+v", reason, got)
			}
		}
	}
}

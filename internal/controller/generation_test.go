// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	v "k8s.io/api/core/v1"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var (
	generationA = "example.invalid/worker@sha256:" + strings.Repeat("a", 64)
	generationB = "example.invalid/worker@sha256:" + strings.Repeat("b", 64)
)

func releasedGeneration(t *testing.T) *instance {
	t.Helper()
	i, _ := lifecycleFixture(t)
	_, mark := retainedVolume(t, i)
	if err := i.remove(pods, i.p); err != nil {
		t.Fatal(err)
	}
	i.p = nil
	s := &i.w.Status
	s.ActiveDataGeneration, s.DataImageDigest = legacyGeneration, imageDigest(generationA)
	s.DataBindingUID, s.SealedPodUID, s.StoppedPodUID = mark.GetUID(), s.AuthorizedPodUID, s.AuthorizedPodUID
	s.CurrentRevision = "last-ready"
	s.PermitIssued, s.DataWriterUIDs = true, []types.UID{s.AuthorizedPodUID}
	s.Update = &v1.WorkerUpdate{OperationID: "replace", SourceRevision: "a", SourceDataGeneration: legacyGeneration, TargetRevision: "b", RequiredAction: "Retire", Confirmed: true}
	i.image, i.version = generationB, "b"
	if err := i.receipt(i.dataSnapshot(""), false); err != nil {
		t.Fatal(err)
	}
	return i
}

func TestGenerationPrepareAndCancel(t *testing.T) {
	i := releasedGeneration(t)
	s := &i.w.Status
	if _, err := i.prepareGeneration(false, ""); err == nil {
		t.Fatal("changed images without retirement")
	}
	s.SealedPodUID = ""
	if _, err := i.prepareGeneration(true, "replace"); err == nil {
		t.Fatal("changed data without seal evidence")
	}
	s.SealedPodUID = s.AuthorizedPodUID
	claim := s.DataClaimName
	if changed, err := i.prepareGeneration(true, "replace"); !changed || err != nil {
		t.Fatal("failed to persist candidate", err)
	}
	if s.PreviousData == nil || s.PreviousData.Revision != "a" || s.PreviousData.ClaimName != claim ||
		s.DataClaimName != "" || s.PermitIssued || s.PodRef != nil || i.writers() != "" || i.initializing() != s.ActiveDataGeneration {
		t.Fatalf("lost original identity or inherited a writer: %+v", s)
	}
	next := i.slot()
	if changed, err := i.prepareGeneration(true, "replace"); changed || err != nil || i.slot() != next {
		t.Fatal("retry lost candidate", err)
	}
	i.image, i.version = generationA, "a"
	s.AuthorizedPodUID = "grant-being-written"
	if _, err := i.prepareGeneration(false, ""); err == nil || i.slot() != next {
		t.Fatal("accepted ambiguous cancellation")
	}
	s.AuthorizedPodUID = ""
	if changed, err := i.prepareGeneration(false, ""); !changed || err != nil {
		t.Fatal("could not recover verified pre-permit cancellation", err)
	}
	if s.PreviousData != nil || s.DataClaimName != claim || s.ActiveDataGeneration != legacyGeneration || !s.PermitIssued || i.writers() != "pod" || i.initializing() != "" {
		t.Fatalf("incomplete source restoration: %+v", s)
	}
}

func TestGenerationCommitBeforeReadiness(t *testing.T) {
	i := releasedGeneration(t)
	if _, err := i.prepareGeneration(true, "replace"); err != nil {
		t.Fatal(err)
	}
	s := &i.w.Status
	i.HelperImage = generationA
	slot := i.slot()
	s.DataClaimName, s.DataClaimUID, s.DataKeyUID = "data-"+slot, "new-claim", "new-key"
	s.DataVolumeUID, s.DataBindingUID, s.AuthorizedPodUID = "new-volume", "new-binding", "new-pod"
	i.podState = &v.Pod{
		ObjectMeta: m.ObjectMeta{UID: s.AuthorizedPodUID, Labels: map[string]string{revLabel: "b"},
			Annotations: map[string]string{issued: "new-pod", management.Generation: s.ActiveDataGeneration}},
		Spec: v.PodSpec{Containers: []v.Container{{Name: "worker", Image: generationB, VolumeMounts: []v.VolumeMount{{Name: "pilot-data", MountPath: "/var/lib/node-infra"}}}},
			InitContainers: []v.Container{{Name: "pilot-install", Image: i.HelperImage}},
			Volumes:        []v.Volume{{Name: "pilot-data", VolumeSource: v.VolumeSource{PersistentVolumeClaim: &v.PersistentVolumeClaimVolumeSource{ClaimName: s.DataClaimName}}}}},
	}
	i.podState.Spec.InitContainers[0].Image = generationB
	if _, err := i.commitGeneration(); err == nil {
		t.Fatal("admission changed startup helper")
	}
	i.podState.Spec.InitContainers[0].Image = i.HelperImage
	before := *s
	// Either immutable write may fail after the protected grant. Replay
	// each independently, including a lost response after writing history.
	i.podState.Status.ContainerStatuses = []v.ContainerStatus{{Name: "worker", Ready: true}}
	for _, name := range []string{"bound-" + slot + "-history", "bound-set-0-retired"} {
		conflict, err := i.create(cms, newObject("ConfigMap", name, cms))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := i.commitGeneration(); err == nil || !s.PermitIssued || !s.ReceiptPending || s.PreviousData == nil || s.Update.Committed {
			t.Fatalf("lost grant or committed prematurely: %+v, %v", s, err)
		}
		if err := i.checkUnissued(); err == nil {
			t.Fatal("cancellation accepted with pending receipts")
		}
		if s.InitializingData {
			t.Fatal("receipt failure lost evidence of successful native initialization")
		}
		i.podState.Status.ContainerStatuses = nil
		if err := i.remove(cms, conflict); err != nil {
			t.Fatal(err)
		}
	}
	for pass := range 2 {
		if changed, err := i.commitGeneration(); err != nil || !changed || !s.PermitIssued || s.ReceiptPending || s.PreviousData != nil || i.writers() != "new-pod" {
			t.Fatalf("commit pass %d: %v, %+v", pass, err, s)
		}
		if pass == 0 {
			if s.InitializingData {
				t.Fatal("receipt retry allowed empty storage after native readiness")
			}
			// Simulate lost Worker status after both independent receipts.
			*s = before
			s.Update.Committed = false
		}
	}
	if changed, err := i.commitGeneration(); err != nil || changed || !s.Update.Committed {
		t.Fatal("grant replay should be a no-op", err)
	}
	if !s.InitializingData {
		t.Fatal("a grant alone does not establish native initialization")
	}
	i.podState.Status.ContainerStatuses = []v.ContainerStatus{{Name: "worker", Ready: true}, {Name: "sidecar"}}
	if changed, err := i.commitGeneration(); err != nil || !changed || s.InitializingData {
		t.Fatal("lost native initialization behind an unhealthy sidecar", err)
	}
	i.podState.Status.ContainerStatuses = nil
	if changed, err := i.commitGeneration(); err != nil || changed || s.InitializingData {
		t.Fatal("readiness loss reopened initialization", err)
	}
	if changed, err := i.prepareGeneration(true, "replace"); err != nil || changed || i.slot() != slot {
		t.Fatal("same operation must not allocate twice", err)
	}
	for _, name := range []string{"bound-set-0-retired", "bound-" + slot + "-history"} {
		r, err := i.get(cms, name)
		if err != nil || r == nil || r.Object["immutable"] != true || len(r.GetOwnerReferences()) != 0 {
			t.Fatal("missing independent generation receipt", name, err)
		}
	}
	i.image, i.version = generationA, "a"
	if _, err := i.prepareGeneration(false, ""); err == nil || i.slot() != slot {
		t.Fatal("rolled back a granted unready generation")
	}
}

func TestRetiredGenerationCannotRestart(t *testing.T) {
	i := releasedGeneration(t)
	i.image, i.version = generationA, "a"
	for range 2 {
		if err := i.retireGeneration("shrink"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := i.prepareGeneration(false, ""); err == nil {
		t.Fatal("reused retired generation")
	}
	if err := i.retireGeneration("another-action"); err == nil {
		t.Fatal("mismatched retirement receipt accepted")
	}
}

func TestRecycledVolumeIdentity(t *testing.T) {
	for _, source := range []map[string]string{
		{"driver": "csi", "handle": "disk"},
		{"node": "node", "path": "/data"},
		{"source": "other"},
	} {
		other := map[string]string{"volume": "new"}
		for k, v := range source {
			other[k] = v
		}
		source["volume"] = "original"
		if !samePhysicalVolume(source, other) {
			t.Fatal("PV recreated over same storage", source)
		}
	}
}

func TestGenerationIdentityIncludesWorker(t *testing.T) {
	var prior string
	for _, uid := range []types.UID{"first", "second"} {
		i, _ := lifecycleFixture(t)
		i.w.UID = uid
		i.w.Status = v1.WorkerStatus{}
		i.image = generationA
		if changed, err := i.prepareGeneration(false, ""); !changed || err != nil || i.slot() == prior || len(i.w.Status.ActiveDataGeneration) != 24 {
			t.Fatalf("unsafe initial generation: %q, %v", i.slot(), err)
		}
		prior = i.slot()
	}
}

func TestMissingPermitHistoryBlocksReuse(t *testing.T) {
	i := releasedGeneration(t)
	ids := i.w.Status.DataWriterUIDs
	i.w.Status.DataWriterUIDs = nil
	if _, _, err := i.storage(); err == nil {
		t.Fatal("treated a granted volume with missing writer history as empty")
	}
	i.w.Status.DataWriterUIDs = ids
	history, err := i.get(cms, "bound-"+i.slot()+"-history")
	if err != nil || history == nil {
		t.Fatal("missing fixture receipt", err)
	}
	if err := i.remove(cms, history); err != nil {
		t.Fatal(err)
	}
	if _, _, err := i.storage(); err == nil {
		t.Fatal("accepted missing grant receipt")
	}
	if _, err := i.prepareGeneration(true, "replace"); err == nil {
		t.Fatal("replaced without original grant evidence")
	}
}

func TestLegacyAdoptionRequiresOriginalImages(t *testing.T) {
	i, _ := lifecycleFixture(t)
	s := &i.w.Status
	_, mark := retainedVolume(t, i)
	s.DataBindingUID, s.CurrentRevision = mark.GetUID(), "rev"
	revision := newObject("ControllerRevision", "pilot-set-rev", revisions)
	bind(revision, i.parent)
	revision.Object["data"] = map[string]any{"image": generationA, "helper": generationB}
	if _, err := i.create(revisions, revision); err != nil {
		t.Fatal(err)
	}
	node := newObject("Node", s.NodeName, nodes)
	node.SetUID(s.NodeUID)
	if _, err := i.api(nodes).Create(i.ctx, node, m.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	i.podState = &v.Pod{
		ObjectMeta: m.ObjectMeta{UID: s.AuthorizedPodUID, Labels: map[string]string{revLabel: "rev"}, Annotations: map[string]string{issued: "pod"}},
		Spec: v.PodSpec{
			Containers:     []v.Container{{Name: "worker", Image: generationA, VolumeMounts: []v.VolumeMount{{Name: "pilot-data", MountPath: "/var/lib/node-infra"}}}},
			InitContainers: []v.Container{{Name: "pilot-install", Image: generationA}},
			Volumes:        []v.Volume{{Name: "pilot-data", VolumeSource: v.VolumeSource{PersistentVolumeClaim: &v.PersistentVolumeClaimVolumeSource{ClaimName: s.DataClaimName}}}}},
	}
	if _, err := i.commitGeneration(); err == nil || s.ActiveDataGeneration != "" {
		t.Fatal("accepted unknown legacy helper")
	}
	i.podState.Spec.InitContainers[0].Image = generationB
	if changed, err := i.commitGeneration(); !changed || err != nil || s.ActiveDataGeneration != legacyGeneration || i.slot() != "set-0" {
		t.Fatal("could not register original volume", err)
	}
	if err := i.verifyHistory(); err != nil {
		t.Fatal(err)
	}
}

// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	v "k8s.io/api/core/v1"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// Legacy bindings have no suffix and must never be rewritten or guessed
// from the ordinal of a newly created Worker.
const legacyGeneration = "legacy"

func imageDigest(image string) string {
	pin, err := name.NewDigest(image)
	if err != nil {
		return ""
	}
	return pin.DigestStr()
}

func (i *instance) differentImage() bool {
	d := i.w.Status.DataImageDigest
	return d != "" && d != imageDigest(i.image)
}

func (i *instance) matchesGeneration(binding map[string]string) bool {
	s := &i.w.Status
	if s.ActiveDataGeneration == "" || s.ActiveDataGeneration == legacyGeneration {
		return binding["generation"] == "" && binding["imageDigest"] == ""
	}
	return s.ActiveDataGeneration == binding["generation"] && s.DataImageDigest != "" && s.DataImageDigest == binding["imageDigest"]
}

func (i *instance) claimObject(slot string) (*obj, error) {
	t := i.set.Spec.VolumeClaimTemplate.DeepCopy()
	if t == nil {
		return nil, fmt.Errorf("spec.volumeClaimTemplate required: no default installed")
	}
	t.TypeMeta = m.TypeMeta{Kind: "PersistentVolumeClaim", APIVersion: "v1"}
	t.Name = "data-" + slot
	if t.Labels == nil {
		t.Labels = map[string]string{}
	}
	maps.Copy(t.Labels, i.labels())
	return encode(t), nil
}

func validateDataSource(claim *obj) error {
	c, err := decode[v.PersistentVolumeClaim](claim)
	if err != nil {
		return err
	}
	if c.Spec.DataSource != nil || c.Spec.DataSourceRef != nil {
		return fmt.Errorf("worker data claim cannot be cloned or restored from a snapshot")
	}
	return nil
}

// This instance is a private preflight copy. The dry-run Pod must reference
// a prospective new claim, not the active claim it could never mount.
func (i *instance) preflightStorage(replace bool) error {
	s := &i.w.Status
	if s.DataClaimName != "" && !replace {
		return nil
	}
	if s.DataClaimName == "" && s.ActiveDataGeneration == "" {
		if err := i.checkLegacySlot(); err != nil {
			return err
		}
	}
	if u := s.Update; u != nil && u.TargetRevision == i.version && u.Actions["storage"] == "Replace" {
		s.ActiveDataGeneration = digest([]string{string(i.w.UID), s.ActiveDataGeneration, i.version, u.OperationID})
	} else {
		s.ActiveDataGeneration = digest([]string{"check", string(i.w.UID), i.version})
	}
	s.DataClaimName = "data-" + i.slot()
	s.DataWriterUIDs = nil
	s.InitializingData = true
	claim, err := i.claimObject(i.slot())
	if err != nil {
		return err
	}
	claim.SetNamespace(i.Namespace)
	result, err := i.api(pvc).Create(i.ctx, claim, m.CreateOptions{DryRun: []string{m.DryRunAll}, FieldValidation: m.FieldValidationStrict})
	if err != nil {
		return fmt.Errorf("replacement PVC dry-run: %w", err)
	}
	if n, _, _ := unstructured.NestedString(result.Object, "spec", "volumeName"); n != "" {
		return fmt.Errorf("replacement PVC admission selected an existing volume")
	}
	if class, _, _ := unstructured.NestedString(result.Object, "spec", "storageClassName"); class != "" {
		raw, err := i.Client.Resource(gvr("storage.k8s.io", "v1", "storageclasses")).Get(i.ctx, class, m.GetOptions{})
		if err != nil {
			return fmt.Errorf("verify StorageClass %s: %w", class, err)
		}
		if raw.GetDeletionTimestamp() != nil {
			return fmt.Errorf("StorageClass %s terminating", class)
		}
	}
	return validateDataSource(result)
}

func (i *instance) checkLegacySlot() error {
	slot := string(i.set.UID) + "-" + i.index()
	done, err := i.get(cms, "bound-"+slot+"-retired")
	if err != nil || done != nil {
		return err
	}
	for _, r := range []struct {
		resource resource
		prefix   string
	}{{pvc, "data-"}, {secrets, "key-"}, {cms, "bound-"}} {
		x, err := i.get(r.resource, r.prefix+slot)
		if err != nil {
			return err
		}
		if x != nil {
			return fmt.Errorf("legacy storage %s has no verified Worker identity; manual review required", x.GetName())
		}
	}
	return nil
}

func (i *instance) writers() string {
	var ids []string
	for _, uid := range i.w.Status.DataWriterUIDs {
		ids = append(ids, string(uid))
	}
	return strings.Join(ids, ",")
}

// This authorization is specific to a new data generation. Missing fields
// in historical Worker or PreviousData records never authorize an empty
// directory after an earlier startup permit.
func (i *instance) initializing() string {
	if i.w.Status.InitializingData {
		return i.w.Status.ActiveDataGeneration
	}
	return ""
}

// Check actual Pod inputs before the UID-specific grant, including any
// changes made by admission between preflight and real Pod creation.
func (i *instance) validatePodData() error {
	s, p := &i.w.Status, i.podState
	if p == nil {
		return nil
	}
	if len(p.Spec.Containers) == 0 || s.DataImageDigest == "" || imageDigest(p.Spec.Containers[0].Image) != s.DataImageDigest {
		return fmt.Errorf("worker image differs from data generation")
	}
	legacy := s.ActiveDataGeneration == legacyGeneration && p.Annotations[management.Generation] == "" && p.Annotations[issued] != ""
	if !legacy && (s.ActiveDataGeneration == "" || p.Annotations[management.Generation] != s.ActiveDataGeneration ||
		p.Annotations[issued] == "" && (p.Annotations[management.Writers] != i.writers() || p.Annotations[management.Initializing] != i.initializing())) {
		return fmt.Errorf("Pod data generation or writer history mismatch")
	}
	return i.validateDataMount(p)
}

func (i *instance) validateDataMount(p *v.Pod) error {
	s := &i.w.Status
	legacy := s.ActiveDataGeneration == legacyGeneration && p.Annotations[management.Generation] == "" && p.Annotations[issued] != ""
	if !legacy && !slices.ContainsFunc(p.Spec.InitContainers, func(c v.Container) bool {
		return c.Name == "pilot-install" && c.Image == i.HelperImage
	}) {
		return fmt.Errorf("admitted startup helper differs from the pinned image")
	}
	if len(p.Spec.Containers) == 0 || !slices.ContainsFunc(p.Spec.Containers[0].VolumeMounts, func(m v.VolumeMount) bool {
		return m.Name == "pilot-data" && m.MountPath == "/var/lib/node-infra" && !m.ReadOnly && m.SubPath == "" && m.SubPathExpr == ""
	}) {
		return fmt.Errorf("worker must mount the original data directory")
	}
	for _, containers := range [][]v.Container{p.Spec.InitContainers, p.Spec.Containers[1:]} {
		for _, c := range containers {
			if slices.ContainsFunc(c.VolumeMounts, func(m v.VolumeMount) bool { return m.Name == "pilot-data" }) {
				return fmt.Errorf("container %s must not mount worker data", c.Name)
			}
		}
	}
	for _, vol := range p.Spec.Volumes {
		if vol.Name == "pilot-data" && vol.PersistentVolumeClaim != nil && !vol.PersistentVolumeClaim.ReadOnly && vol.PersistentVolumeClaim.ClaimName == s.DataClaimName {
			return nil
		}
	}
	return fmt.Errorf("Pod does not mount the active data claim")
}

func samePhysicalVolume(a, b map[string]string) bool {
	switch {
	case a["volume"] == b["volume"]:
		return true
	case a["driver"] != "":
		return a["driver"] == b["driver"] && a["handle"] == b["handle"]
	case a["path"] != "":
		return a["node"] == b["node"] && path.Clean(a["path"]) == path.Clean(b["path"])
	default:
		return a["source"] != "" && a["source"] == b["source"]
	}
}

func (i *instance) validatePhysicalVolume(data map[string]string) error {
	s := &i.w.Status
	if s.DataBindingUID != "" || s.ActiveDataGeneration == "" || s.ActiveDataGeneration == legacyGeneration {
		return nil
	}
	// Check all retained generations, including across scale-down and
	// re-expansion. New PV and PVC UIDs alone do not prove fresh storage.
	records, err := i.list(cms, setID+"="+string(i.set.UID))
	if err != nil {
		return err
	}
	found := s.PreviousData == nil
	for j := range records {
		record := &records[j]
		if !strings.HasPrefix(record.GetName(), "bound-") || record.GetName() == "bound-"+i.slot() {
			continue
		}
		old, _, _ := unstructured.NestedStringMap(record.Object, "data")
		if !found && record.GetUID() == s.PreviousData.BindingUID && old["volume"] == string(s.PreviousData.VolumeUID) {
			found = true
		}
		if samePhysicalVolume(data, old) {
			return fmt.Errorf("new generation aliases retained volume %s", record.GetName())
		}
	}
	if !found {
		return fmt.Errorf("previous volume binding unavailable")
	}
	return nil
}

func (i *instance) dataSnapshot(operationID string) *v1.DataIdentity {
	s := &i.w.Status
	revision := s.CurrentRevision
	if u := s.Update; u != nil && u.OperationID == operationID && u.SourceRevision != "" {
		revision = u.SourceRevision
	}
	return &v1.DataIdentity{
		Generation: s.ActiveDataGeneration, Initializing: s.InitializingData, ImageDigest: s.DataImageDigest, Revision: revision, OperationID: operationID,
		ClaimName: s.DataClaimName, ClaimUID: s.DataClaimUID, KeyUID: s.DataKeyUID, VolumeUID: s.DataVolumeUID, BindingUID: s.DataBindingUID,
		PodUID: s.AuthorizedPodUID, ContainerID: s.ContainerID, NodeName: s.NodeName, NodeUID: s.NodeUID, WriterUIDs: s.DataWriterUIDs,
	}
}

func (i *instance) restoreData(old *v1.DataIdentity) {
	s := &i.w.Status
	s.ActiveDataGeneration, s.DataImageDigest, s.DataWriterUIDs = old.Generation, old.ImageDigest, old.WriterUIDs
	s.InitializingData = old.Initializing
	s.DataClaimName, s.DataClaimUID, s.DataKeyUID, s.DataVolumeUID, s.DataBindingUID = old.ClaimName, old.ClaimUID, old.KeyUID, old.VolumeUID, old.BindingUID
	s.PodRef = nil
	if old.PodUID != "" {
		s.PodRef = &v.ObjectReference{Name: i.w.Name, Namespace: i.w.Namespace, UID: old.PodUID}
	}
	s.StoppedPodUID, s.AuthorizedPodUID, s.SealedPodUID = old.PodUID, old.PodUID, old.PodUID
	s.ContainerID, s.NodeName, s.NodeUID = old.ContainerID, old.NodeName, old.NodeUID
	s.PermitIssued = old.PodUID != ""
}

func (i *instance) requireActive() error {
	r, err := i.get(cms, "bound-"+i.slot()+"-retired")
	if err != nil {
		return err
	}
	if r != nil {
		return fmt.Errorf("data generation already retired")
	}
	return nil
}

func (i *instance) verifyHistory() error {
	s := &i.w.Status
	if !s.PermitIssued {
		return nil
	}
	if len(s.DataWriterUIDs) == 0 || slices.Contains(s.DataWriterUIDs, types.UID("")) {
		return fmt.Errorf("granted generation has no trustworthy writer history")
	}
	r, err := i.get(cms, "bound-"+i.slot()+"-history")
	if err != nil {
		return err
	}
	if r == nil || r.GetDeletionTimestamp() != nil || r.Object["immutable"] != true || len(r.GetOwnerReferences()) != 0 {
		return fmt.Errorf("original generation grant receipt unavailable")
	}
	data, _, _ := unstructured.NestedStringMap(r.Object, "data")
	if data["pod"] == "" || data["worker"] != string(i.w.UID) || data["generation"] != s.ActiveDataGeneration ||
		data["imageDigest"] != s.DataImageDigest || data["binding"] != string(s.DataBindingUID) || data["key"] != string(s.DataKeyUID) ||
		data["volume"] != string(s.DataVolumeUID) || data["claim"] != string(s.DataClaimUID) {
		return fmt.Errorf("generation grant receipt conflicts with active storage")
	}
	return nil
}

func (i *instance) verifyReleased() error {
	s := &i.w.Status
	if !s.PermitIssued || s.AuthorizedPodUID == "" || s.AuthorizedPodUID != s.StoppedPodUID || s.SealedPodUID != s.StoppedPodUID ||
		s.DataClaimUID == "" || s.DataBindingUID == "" || s.DataVolumeUID == "" || s.DataKeyUID == "" {
		return fmt.Errorf("missing sealed, stopped execution or original data identity")
	}
	claim, _, err := i.storage()
	if err != nil {
		return err
	}
	return i.checkReleased(claim)
}

// An unissued candidate may be pending first-consumer binding. Do not
// synthesize a new PVC or key while trying to prove cancellation.
func (i *instance) checkUnissued() error {
	s := &i.w.Status
	if s.PermitIssued || s.AuthorizedPodUID != "" || len(s.DataWriterUIDs) != 0 {
		return fmt.Errorf("cannot cancel generation with a possible writer")
	}
	mark, err := i.get(cms, "bound-"+i.slot()+"-history")
	if err != nil {
		return err
	}
	if mark != nil {
		return fmt.Errorf("generation already received a startup permit")
	}
	claim, err := i.get(pvc, "data-"+i.slot())
	if err != nil {
		return err
	}
	if s.DataClaimUID != "" && (claim == nil || claim.GetUID() != s.DataClaimUID) {
		return fmt.Errorf("candidate claim missing or changed")
	}
	if claim != nil {
		return i.checkReleased(claim)
	}
	return nil
}

// Run only with no live Pod. A true return is a status persistence barrier:
// never create resources for a generation not yet owned by the Worker.
func (i *instance) prepareGeneration(switchAllowed bool, operationID string) (bool, error) {
	s := &i.w.Status
	d := imageDigest(i.image)
	if d == "" || i.w.UID == "" {
		return false, fmt.Errorf("missing pinned image or Worker identity")
	}
	if old := s.PreviousData; old != nil {
		if switchAllowed {
			if operationID == "" || operationID != old.OperationID || i.differentImage() {
				return false, fmt.Errorf("conflicting candidate generation")
			}
			return false, i.requireActive()
		}
		if d != old.ImageDigest || i.version != old.Revision {
			return false, fmt.Errorf("uncommitted replacement may only return to the source revision")
		}
		if err := i.checkUnissued(); err != nil {
			return false, err
		}
		candidate := *s
		i.restoreData(old)
		if err := i.requireActive(); err != nil {
			*s = candidate
			return false, err
		}
		if err := i.verifyReleased(); err != nil {
			*s = candidate
			return false, err
		}
		s.PreviousData = nil
		return true, nil
	}
	if s.ActiveDataGeneration == "" {
		if s.DataClaimName != "" || s.DataClaimUID != "" || s.AuthorizedPodUID != "" || s.PermitIssued || s.CurrentRevision != "" {
			return false, fmt.Errorf("legacy generation requires verification against the original Pod")
		}
		if err := i.checkLegacySlot(); err != nil {
			return false, err
		}
	} else {
		if err := i.requireActive(); err != nil {
			return false, err
		}
		if !switchAllowed && !i.differentImage() {
			return false, nil
		}
		if s.PermitIssued {
			if !switchAllowed || operationID == "" {
				return false, fmt.Errorf("data replacement requires confirmed retirement")
			}
			if u := s.Update; u != nil && u.Committed && u.OperationID == operationID {
				if i.differentImage() {
					return false, fmt.Errorf("committed replacement changed image")
				}
				return false, nil
			}
			if err := i.verifyReleased(); err != nil {
				return false, err
			}
			s.PreviousData = i.dataSnapshot(operationID)
		} else if err := i.checkUnissued(); err != nil {
			return false, err
		}
	}
	next := digest([]string{string(i.w.UID), s.ActiveDataGeneration, i.version, operationID})
	i.restoreData(&v1.DataIdentity{Generation: next, Initializing: true, ImageDigest: d})
	return true, nil
}

// Two immutable receipts survive deletion of the Worker. Never edit the
// immutable physical binding to record a later lifecycle transition.
func (i *instance) receipt(id *v1.DataIdentity, retired bool) error {
	if id.Generation == "" || id.ImageDigest == "" || id.PodUID == "" || id.KeyUID == "" || id.BindingUID == "" ||
		id.ClaimUID == "" || id.VolumeUID == "" || !strings.HasPrefix(id.ClaimName, "data-") {
		return fmt.Errorf("incomplete data generation evidence")
	}
	name := "bound-" + strings.TrimPrefix(id.ClaimName, "data-")
	data := map[string]string{
		"generation": id.Generation, "imageDigest": id.ImageDigest, "worker": string(i.w.UID),
		"claim": string(id.ClaimUID), "key": string(id.KeyUID), "binding": string(id.BindingUID), "volume": string(id.VolumeUID),
		"pod": string(id.PodUID), "revision": id.Revision, "operation": id.OperationID,
	}
	if retired {
		if id.OperationID == "" {
			return fmt.Errorf("retirement operation ID required")
		}
		name += "-retired"
		data["stoppedPodUID"], data["nodeUID"], data["containerID"] = string(id.PodUID), string(id.NodeUID), id.ContainerID
	} else {
		name += "-history"
	}
	mark, err := i.get(cms, name)
	if err != nil {
		return err
	}
	if mark == nil {
		t := newObject("ConfigMap", name, cms)
		t.SetLabels(i.labels())
		t.Object["immutable"] = true
		if err = unstructured.SetNestedStringMap(t.Object, data, "data"); err != nil {
			return err
		}
		mark, err = i.create(cms, t)
		if err != nil {
			return err
		}
	}
	actual, _, _ := unstructured.NestedStringMap(mark.Object, "data")
	if mark.GetDeletionTimestamp() != nil || mark.Object["immutable"] != true || !maps.Equal(actual, data) || len(mark.GetOwnerReferences()) != 0 {
		return fmt.Errorf("conflicting generation receipt %s", name)
	}
	return nil
}

// A legacy volume may be registered only while the original protected Pod,
// image, ControllerRevision and immutable binding are all still observable.
func (i *instance) adoptLegacy() error {
	s, p := &i.w.Status, i.podState
	if s.CurrentRevision == "" || s.CurrentRevision != p.Labels[revLabel] || s.DataClaimName != "data-"+i.slot() ||
		s.DataBindingUID == "" || len(p.Spec.Containers) == 0 {
		return fmt.Errorf("cannot prove legacy revision and volume identity")
	}
	revision, err := i.get(revisions, "pilot-"+string(i.set.UID)+"-"+s.CurrentRevision)
	if err != nil {
		return err
	}
	if revision == nil || !m.IsControlledBy(revision, i.parent) {
		return fmt.Errorf("legacy revision unavailable")
	}
	pin, _, _ := unstructured.NestedString(revision.Object, "data", "image")
	if imageDigest(pin) == "" || imageDigest(pin) != imageDigest(p.Spec.Containers[0].Image) {
		return fmt.Errorf("legacy revision and Pod image disagree")
	}
	helper, _, _ := unstructured.NestedString(revision.Object, "data", "helper")
	if imageDigest(helper) == "" || !slices.ContainsFunc(p.Spec.InitContainers, func(c v.Container) bool {
		return c.Name == "pilot-install" && c.Image == helper
	}) {
		return fmt.Errorf("legacy revision and helper image disagree")
	}
	claim, _, err := i.storage()
	if err != nil {
		return err
	}
	node, err := i.get(nodes, s.NodeName)
	if err != nil {
		return err
	}
	if node == nil || node.GetUID() != s.NodeUID {
		return fmt.Errorf("legacy node identity unavailable")
	}
	s.DataImageDigest, s.ActiveDataGeneration = imageDigest(pin), legacyGeneration
	return i.recordVolume(claim, node)
}

// An unhealthy sidecar must not hide a successful native readiness probe.
func nativeReady(p *v.Pod) bool {
	return ready(p) || slices.ContainsFunc(p.Status.ContainerStatuses, func(c v.ContainerStatus) bool {
		return c.Name == "worker" && c.Ready
	})
}

// Called on observation of the protected, UID-specific issued annotation,
// including after revocation and before finalizer release. Replaying a
// successful API write after a lost response is safe for both receipts.
func (i *instance) commitGeneration() (bool, error) {
	s, p := &i.w.Status, i.podState
	if p == nil || p.UID == "" || p.UID != s.AuthorizedPodUID || p.Annotations[issued] != string(p.UID) {
		return false, fmt.Errorf("missing protected startup grant")
	}
	if s.PermitIssued && slices.Contains(s.DataWriterUIDs, p.UID) {
		// A healthy native process necessarily persisted its locked identity.
		// Older grant attempts can no longer own the on-disk identity.
		if (s.InitializingData || len(s.DataWriterUIDs) > 1) && nativeReady(p) {
			s.InitializingData = false
			s.DataWriterUIDs = []types.UID{p.UID}
			return true, nil
		}
		return false, nil
	}
	before := *s
	if s.ActiveDataGeneration == "" {
		if err := i.adoptLegacy(); err != nil {
			*s = before
			return false, err
		}
	}
	if err := i.validatePodData(); err != nil {
		*s = before
		return false, err
	}
	// Record successful native initialization even when a receipt has to
	// be retried after this Pod exits and its readiness is no longer visible.
	if nativeReady(p) {
		s.InitializingData = false
	}
	if !s.PermitIssued || s.ReceiptPending {
		// Once seen, a protected grant is a fact even if another workload
		// raced the last quota check. Never expose a cancellation path.
		s.PermitIssued, s.ReceiptPending = true, true
		id := i.dataSnapshot("")
		id.Revision = p.Labels[revLabel]
		if old := s.PreviousData; old != nil {
			id.OperationID = old.OperationID
		}
		if err := i.receipt(id, false); err != nil {
			return false, fmt.Errorf("startup granted, history pending: %w", err)
		}
		if old := s.PreviousData; old != nil {
			if err := i.receipt(old, true); err != nil {
				return false, fmt.Errorf("startup granted, retirement receipt pending: %w", err)
			}
			if u := s.Update; u != nil && u.OperationID == old.OperationID {
				u.Committed = true
				s.BootstrapRequired = true
			}
			s.PreviousData = nil
		}
	}
	s.ReceiptPending = false
	s.DataWriterUIDs = append(s.DataWriterUIDs, p.UID)
	return true, nil
}

func (i *instance) retireGeneration(operationID string) error {
	s := &i.w.Status
	if s.PreviousData != nil {
		return fmt.Errorf("resolve pending data replacement before retirement")
	}
	if !s.PermitIssued {
		return i.checkUnissued()
	}
	if err := i.verifyReleased(); err != nil {
		return err
	}
	return i.receipt(i.dataSnapshot(operationID), true)
}

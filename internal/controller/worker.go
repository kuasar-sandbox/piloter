// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	issued    = prefix + "permit-issued"
	cancelled = prefix + "permit-cancelled"
)

type instance struct {
	*group
	x, p            *obj
	w               *v1.Worker
	podState        *v.Pod
	deleted         bool
	holdReplacement bool
	rolloutErr      error
}

func (i *instance) wait(reason, msg string) error {
	// Endpoint and policy evidence belongs to a live Pod. Once we
	// withdraw it, never report the previous Pod's success as current.
	if u := i.w.Status.Update; u != nil && u.Phase == "Verifying" {
		u.Phase = "Applying"
	}
	if reason != "WaitingForBootstrap" && reason != "Draining" && reason != "DrainBlocked" && reason != "SealBlocked" {
		for _, t := range []string{"GatewayReady", "EgressReady"} {
			// Qualification holds publication of a live Pod after its local
			// policy was confirmed. Keep that receipt across long waits.
			if t == "EgressReady" && (reason == "QualificationRequired" || reason == "Qualified" || reason == "RuntimeUnavailable") {
				continue
			}
			if meta.IsStatusConditionTrue(i.w.Status.Conditions, t) {
				condition(&i.w.Status.Conditions, i.w.Generation, t, false, "Unreachable", "awaiting confirmation from the serving Pod")
			}
		}
	}
	condition(&i.w.Status.Conditions, i.w.Generation, "Ready", false, reason, msg)
	condition(&i.w.Status.Conditions, i.w.Generation, "Available", false, reason, msg)
	return nil
}
func (i *instance) blocked(message string) error {
	for _, t := range []string{"GatewayReady", "EgressReady"} {
		if meta.FindStatusCondition(i.w.Status.Conditions, t) != nil {
			condition(&i.w.Status.Conditions, i.w.Generation, t, false, "Unreachable", message)
		}
	}
	if i.w.Status.PodRef != nil {
		if err := i.detach(i.w.Status.PodRef.UID); err != nil {
			message += ": " + err.Error()
		}
	}
	return i.wait("RecoveryBlocked", message)
}
func nodeReady(node *obj) bool {
	n, err := decode[v.Node](node)
	if err != nil || n == nil || n.DeletionTimestamp != nil {
		return false
	}
	for _, cond := range n.Status.Conditions {
		if cond.Type == v.NodeReady {
			return cond.Status == v.ConditionTrue
		}
	}
	return false
}
func (p *instance) call(action string) (management.State, error) {
	secretName := p.p.GetAnnotations()[prefix+"runtime-secret"]
	raw, err := p.get(secrets, secretName)
	if err != nil {
		return management.State{}, err
	}
	if raw == nil || checkOwner(raw, p.x) != nil {
		return management.State{}, fmt.Errorf("missing private management credentials")
	}
	key, err := decode[v.Secret](raw)
	if err != nil {
		return management.State{}, err
	}
	state, err := management.Client(p.ctx, p.podState.Status.PodIP, p.p.GetUID(), key.Data, action)
	// The native management service starts only after the directory claim.
	// This can precede readiness, e.g. during an egress startup failure.
	if err == nil && p.w.Status.AuthorizedPodUID == p.p.GetUID() {
		p.w.Status.InitializingData = false
	}
	return state, err
}

// Check the live owner, not the replica count captured in a frozen template.
// The final grant and cancellation still race on the same Pod resourceVersion.
func (i *instance) checkStart() error {
	parent, err := i.get(sets, i.set.Name)
	if err != nil {
		return err
	}
	if parent == nil || parent.GetUID() != i.set.UID || parent.GetDeletionTimestamp() != nil || parent.GetGeneration() != i.set.Generation {
		return fmt.Errorf("WorkerSet changed before startup")
	}
	x, err := i.get(workers, i.w.Name)
	if err != nil {
		return err
	}
	if x == nil || x.GetUID() != i.w.UID || x.GetResourceVersion() != i.x.GetResourceVersion() || x.GetDeletionTimestamp() != nil || x.GetAnnotations()[maintenance] == "true" {
		return fmt.Errorf("Worker changed or maintenance requested before startup")
	}
	return nil
}

func (i *instance) withdrawn() bool {
	s := &i.w.Status
	if s.PermitIssued || s.CurrentRevision != "" || s.PreviousData != nil {
		return false
	}
	n, found, _ := unstructured.NestedInt64(i.parent.Object, "spec", "replicas")
	return found && int64(i.w.Spec.Ordinal) >= n || i.w.Annotations[maintenance] == "true"
}

func (i *instance) reconcile() error {
	var err error
	w := i.w
	s := &w.Status
	i.p, err = i.get(pods, w.Name)
	if err != nil {
		return err
	}
	running := w.Spec.DesiredState == "Running"
	u := s.Update
	if i.p == nil {
		if s.AuthorizedPodUID != "" && s.StoppedPodUID != s.AuthorizedPodUID {
			return i.blocked("missing authorized Pod without a verified exit")
		}
		if !running {
			// Keep the Worker identity and its storage evidence until even
			// a stopped or retiring instance has released its original claim.
			if s.DataVolumeUID != "" || s.StoppedPodUID != "" {
				claim, _, err := i.storage()
				if err != nil {
					return i.blocked(err.Error())
				}
				if claim == nil || claim.GetUID() != s.DataClaimUID || claim.GetDeletionTimestamp() != nil {
					return i.blocked("original data claim missing or changed")
				}
				if err = i.checkReleased(claim); err != nil {
					return i.blocked(err.Error())
				}
			}
			if err = i.cleanupRuntimeSecrets(""); err != nil {
				return err
			}
			if w.Spec.DesiredState == "Retired" {
				if s.PermitIssued && (u == nil || !u.Confirmed || !u.Shrink || u.SourceDataGeneration != s.ActiveDataGeneration || u.SourcePodUID != s.StoppedPodUID) {
					return i.blocked("missing retirement confirmation")
				}
				operation := ""
				if u != nil {
					operation = u.OperationID
				}
				if err := i.retireGeneration(operation); err != nil {
					return i.blocked(err.Error())
				}
				return i.retire()
			}
			if u == nil || !u.Shrink {
				s.Update = nil
			}
			return i.wait("Maintenance", "stopped; remove maintenance annotation to start")
		}
		if i.withdrawn() {
			return i.wait("Withdrawn", "first startup withdrawn")
		}
		if i.configErr != nil {
			return i.wait("InvalidSpec", i.configErr.Error())
		}
		if w.Spec.RevisionName != i.version {
			return i.wait("WaitingForUpdate", "waiting for rollout")
		}
		if u != nil && u.Phase != "Applying" && u.Phase != "Restoring" && u.Phase != "WaitingForBootstrap" && u.Phase != "Verifying" {
			if u.Phase == "Stopping" {
				return i.blocked("waiting for verified source shutdown")
			}
			// A crashed, verified execution recovers under its original revision.
			s.Update = nil
		}
		opID := ""
		switchData := false
		if u != nil && u.Phase != "Restoring" {
			opID = u.OperationID
			switchData = u.Confirmed && !u.Shrink && !u.Committed
			// A never-granted Pending Pod may already own a PVC. A changed
			// claim template must not silently keep the old allocation.
			if !s.PermitIssued && s.PreviousData == nil && u.Actions["storage"] == "Replace" && u.SourceDataGeneration == s.ActiveDataGeneration {
				switchData = true
			}
		}
		changed, err := i.prepareGeneration(switchData, opID)
		if err != nil {
			return i.blocked(err.Error())
		}
		if changed {
			return i.wait("PreparingData", "generation identity recorded")
		}
		plan, err := render.Build(i.set, w.Spec.Ordinal, i.defaults)
		if err != nil {
			return err
		}
		claim, key, err := i.storage()
		if err != nil {
			return i.blocked(err.Error())
		}
		if err = i.endpoints(plan, "pending"); err != nil {
			return err
		}
		if err = i.network(plan); err != nil {
			return err
		}
		if claim.GetDeletionTimestamp() != nil {
			return i.blocked("claim is terminating")
		}
		if err = i.checkReleased(claim); err != nil {
			return i.blocked(err.Error())
		}
		if err = i.cleanupRuntimeSecrets(i.runtimeSecretName()); err != nil {
			return err
		}
		if err = i.checkStart(); err != nil {
			return i.wait("WaitingForStart", err.Error())
		}
		i.p, err = i.pod(plan, key)
		if err != nil {
			return err
		}
		s.PodRef = &v.ObjectReference{Name: w.Name, UID: i.p.GetUID(), Namespace: w.Namespace}
		s.NodeUID = ""
		s.NodeName = ""
		s.ContainerID = ""
		s.AuthorizedPodUID = ""
		s.QualifiedPodUID = ""
		s.StoppedPodUID = ""
		s.SealedPodUID = ""
		meta.RemoveStatusCondition(&s.Conditions, "EgressReady")
		s.Egress = v1.EgressStatus{}
		return i.wait("Starting", "waiting for scheduling and volume binding")
	}
	if err = checkOwner(i.p, i.x); err != nil {
		return err
	}
	i.podState, err = decode[v.Pod](i.p)
	if err != nil {
		return err
	}
	pod := i.podState
	uid := pod.UID
	if s.PodRef == nil || s.PodRef.UID != uid {
		if s.AuthorizedPodUID != "" && s.StoppedPodUID != s.AuthorizedPodUID || pod.Annotations[management.Permit] != "" {
			return i.blocked("unexpected Pod identity")
		}
		s.PodRef = &v.ObjectReference{Name: pod.Name, UID: uid, Namespace: w.Namespace}
		s.AuthorizedPodUID = ""
		s.QualifiedPodUID = ""
		s.StoppedPodUID = ""
		s.SealedPodUID = ""
		s.NodeUID = ""
		s.ContainerID = ""
		s.NodeName = ""
		meta.RemoveStatusCondition(&s.Conditions, "EgressReady")
		s.Egress = v1.EgressStatus{}
	}
	var main *v.ContainerStatus
	for k := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[k].Name == "worker" {
			main = &pod.Status.ContainerStatuses[k]
		}
	}
	if uid == "" || s.AuthorizedPodUID != "" && s.AuthorizedPodUID != uid {
		return i.blocked("invalid authorization record")
	}
	authorized := s.AuthorizedPodUID == uid
	permit, granted := pod.Annotations[management.Permit], pod.Annotations[issued]
	approval, cancellation := pod.Annotations[approved], pod.Annotations[cancelled]
	for _, marker := range []string{permit, granted, approval, cancellation} {
		if marker != "" && marker != string(uid) {
			return i.blocked("invalid Pod authorization identity")
		}
	}
	if !authorized && (permit != "" || granted != "") || permit != "" && approval != "" ||
		cancellation != "" && (approval == "" || granted != "" || permit != "") {
		return i.blocked("unexpected startup permit")
	}
	if granted != "" && (s.ActiveDataGeneration != "" || s.CurrentRevision != "") {
		changed, err := i.commitGeneration()
		if u != nil && uid != u.SourcePodUID && pod.Labels[revLabel] == u.TargetRevision && !u.TargetGranted {
			u.TargetGranted = true
			changed = true
		}
		if err != nil {
			return i.blocked(err.Error())
		}
		if changed {
			return i.wait("Starting", "startup grant recorded")
		}
	}
	if authorized && s.StoppedPodUID == uid {
		return i.finish()
	}
	stopped := main != nil && main.State.Terminated != nil
	terminating := pod.DeletionTimestamp != nil || pod.Status.Phase == v.PodFailed || pod.Status.Phase == v.PodSucceeded || stopped
	outdated := pod.Labels[revLabel] != w.Spec.RevisionName
	if hash := pod.Labels[prefix+"pod-hash"]; hash != "" {
		outdated = hash != i.podHash
	} else if i.legacyVersion != "" && pod.Labels[revLabel] == i.legacyVersion && i.podHash != "" {
		outdated = false
	}
	if u != nil && u.Phase == "Restoring" && s.PreviousData != nil {
		outdated = true
	}
	replace := !running || (i.configErr == nil && outdated && !i.holdReplacement)
	// Authorization is durable one reconcile before the actual grant.
	// A conditional cancellation races the grant on the same Pod version.
	// A revoked grant (including one approved for deletion) must still go
	// through Node and container exit verification.
	if cancellation != "" || permit == "" && granted == "" && approval == "" && (replace || terminating || i.withdrawn()) {
		return i.cancelUnstarted(authorized)
	}
	if granted != "" && permit == "" && approval == "" {
		return i.blocked("startup permit unexpectedly revoked")
	}
	if !authorized && approval != "" {
		return i.finish()
	}
	if authorized && (s.ContainerID == "" || main != nil && main.ContainerID != "" && main.ContainerID != s.ContainerID) {
		return i.blocked("worker container identity missing or changed")
	}
	if !authorized && main != nil && main.ContainerID != "" {
		s.ContainerID = main.ContainerID
	}
	if pod.Spec.NodeName == "" {
		return i.wait("Pending", "waiting for scheduler")
	}
	node, err := i.get(nodes, pod.Spec.NodeName)
	if err != nil {
		return err
	}
	if !nodeReady(node) || authorized && (node.GetUID() != s.NodeUID || s.NodeName != pod.Spec.NodeName) {
		if authorized {
			return i.blocked("original Node is unavailable or changed")
		}
		return i.wait("Pending", "waiting for healthy node")
	}
	if terminating {
		if !stopped || !verifiedExit(pod, s.ContainerID) {
			// An ordinary sidecar can outlive a crashed worker indefinitely.
			// Ask kubelet to end the Pod but retain the finalizer until *all*
			// exits are verified against the original Node and container IDs.
			if authorized && pod.DeletionTimestamp == nil && verifiedMainExit(pod, s.ContainerID) {
				if err = i.detach(uid); err != nil {
					return i.wait("RemovingEndpoints", err.Error())
				}
				return i.requestDelete()
			}
			return i.blocked("waiting for trustworthy terminated container records")
		}
		if main.State.Terminated.Message == management.MissingIdentity && w.Annotations[maintenance] != "true" {
			return i.blocked("native data identity missing; request maintenance and verify original storage before retrying")
		}
		s.StoppedPodUID = uid
		return i.wait("Stopped", "termination recorded, waiting for volume release")
	}
	if pod.Annotations[approved] == string(uid) {
		return i.requestDelete()
	}
	// Verify the original binding before draining, and also on Workers
	// serving an older revision while their peers roll.
	claim, _, err := i.storage()
	if err != nil {
		return i.blocked(err.Error())
	}
	if err = i.recordVolume(claim, node); err != nil {
		if authorized {
			return i.blocked(err.Error())
		}
		return i.wait("Binding", err.Error())
	}
	if u != nil && (u.Phase == "Draining" || u.Phase == "Drained" || u.Phase == "Sealed" || u.Phase == "Stopping") {
		return i.drain()
	}
	if replace {
		return i.blocked("granted execution requires a new operation")
	}
	if i.configErr != nil && s.CurrentRevision == "" {
		return i.wait("InvalidSpec", i.configErr.Error())
	}
	// Check the old revision without applying a different revision's plan.
	// This also refreshes endpoint evidence after controller restarts.
	if i.configErr != nil || w.Spec.RevisionName != i.version || outdated {
		if !authorized || !ready(pod) {
			return i.wait("WaitingForUpdate", "waiting for current revision")
		}
		state, err := i.call("status")
		if err != nil {
			return i.blocked(err.Error())
		}
		if state.Phase != "running" {
			return i.wait("WaitingForUpdate", "current revision is not serving")
		}
		if err := i.restoreServingPod(); err != nil {
			return i.wait("WaitingForUpdate", err.Error())
		}
		condition(&s.Conditions, w.Generation, "Ready", true, "Available", "authenticated Conductor and Proxy ready")
		i.checkAvailability()
		return nil
	}
	plan, err := render.Build(i.set, w.Spec.Ordinal, i.defaults)
	if err != nil {
		return err
	}
	if len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Name != "worker" || !equality.Semantic.DeepEqual(pod.Spec.Containers[0].Resources, plan.Pod.Spec.Containers[0].Resources) {
		return i.blocked("admitted resources differ from the generated budget")
	}
	if err := render.ValidateRuntime(pod, plan.Pod); err != nil {
		return i.blocked(err.Error())
	}
	if render.ManagedRuntime(plan.Pod) && permit == "" && !nodeEligible(node) {
		return i.wait("RuntimeUnavailable", "worker device or node eligibility changed before startup")
	}
	s.NodeName = pod.Spec.NodeName
	s.NodeUID = node.GetUID()
	s.Resources = pod.Spec.Containers[0].Resources
	s.Allocatable = plan.Allocatable
	if !authorized {
		if main == nil || main.State.Running == nil || main.ContainerID == "" {
			return i.wait("Starting", "waiting for the main container identity")
		}
		// The durable authorization record must precede the UID-specific grant.
		s.AuthorizedPodUID = uid
		return i.wait("Authorizing", "volume and node binding verified")
	}
	if pod.Annotations[management.Permit] != string(uid) {
		if err := i.validatePodData(); err != nil {
			return i.blocked(err.Error())
		}
		if pod.Status.Phase == v.PodRunning && s.ContainerID == "" {
			return i.wait("Starting", "waiting for container ID")
		}
		if !s.PermitIssued {
			if err = i.checkReceiptHeadroom(); err != nil {
				return i.wait("WaitingForReceipts", err.Error())
			}
		}
		if err = i.checkStart(); err != nil {
			return i.wait("WaitingForStart", err.Error())
		}
		if _, err = i.patch(pods, i.p, map[string]any{"annotations": map[string]any{management.Permit: string(uid), issued: string(uid)}}); err != nil {
			return err
		}
		return i.wait("Starting", "startup authorized")
	}
	if u != nil && u.Phase == "Applying" && u.RequiredAction == "None" {
		if err := i.beforeDrain(); err != nil {
			i.rolloutErr = err
			return i.wait("UpdateBlocked", err.Error())
		}
	}
	if !ready(pod) {
		// Failed egress can itself hold readiness down. Retry a pending
		// configuration even while the Pod is absent from the Services.
		detachErr := i.detach(uid)
		pending, err := i.syncEgress(plan, false)
		if err != nil {
			return err
		}
		if pending {
			i.wait("ConfiguringEgress", "waiting for local Area confirmation")
			return detachErr
		}
		if detachErr != nil {
			return detachErr
		}
		return i.wait("Starting", "waiting for native health")
	}
	state, err := i.call("status")
	if err != nil {
		return i.blocked(err.Error())
	}
	previousReceipt := s.Egress.AppliedAreasRevision
	pending, err := i.syncEgress(plan, true)
	if err != nil {
		return err
	}
	if pending {
		// Invalidation is persisted before the new policy is published.
		// Keep the old, confirmed path attached during that write barrier.
		if previousReceipt != "" && previousReceipt != i.areas && s.Egress.AppliedAreasRevision == "" {
			return i.wait("ConfiguringEgress", "persisting revision change before reload")
		}
		if err := i.detach(uid); err != nil {
			return err
		}
		return i.wait("ConfiguringEgress", "waiting for local Area confirmation")
	}
	if state.Phase != "running" {
		if s.SealedPodUID != uid && (u == nil || u.Phase != "Restoring") && pod.Labels[management.Label] == string(uid) {
			return i.wait("Maintenance", "externally maintained execution")
		}
		if _, err = i.call("health"); err != nil {
			return i.wait("Restoring", err.Error())
		}
		state, err = i.call("resume")
		if err != nil {
			return i.wait("Restoring", err.Error())
		}
		if state.Phase != "running" {
			return i.wait("Restoring", "maintenance still active")
		}
	}
	if s.BootstrapRequired {
		if u != nil && u.Committed {
			u.BootstrapPodUID = uid
			u.Phase = "WaitingForBootstrap"
		}
		return i.wait("WaitingForBootstrap", "verify credentials, templates and native workload on the new generation")
	}
	if ok, err := i.qualify(pod, node); !ok {
		return err
	}
	if err = i.endpoints(plan, string(uid)); err != nil {
		return err
	}
	condition(&s.Conditions, w.Generation, "Ready", true, "Available", "authenticated Conductor and Proxy ready")
	if i.certificateDue() {
		condition(&s.Conditions, w.Generation, "CredentialsExpiring", true, "RenewalDue", "management credentials pending ordered renewal")
	} else {
		meta.RemoveStatusCondition(&s.Conditions, "CredentialsExpiring")
	}
	i.checkAvailability()
	if meta.IsStatusConditionTrue(s.Conditions, "Available") && (len(plan.Egress.VNIs) == 0 || meta.IsStatusConditionTrue(s.Conditions, "EgressReady")) {
		if u != nil && u.Phase != "Verifying" && u.Phase != "Restoring" && u.Phase != "WaitingForDrain" && u.Phase != "WaitingForRetirement" && u.Phase != "Prepared" {
			u.Phase = "Verifying"
		} else if u == nil || u.Phase == "Verifying" || u.Phase == "Restoring" {
			s.CurrentRevision = w.Spec.RevisionName
			s.PodHash = i.podHash
			s.SealedPodUID = ""
			s.Update = nil
		}
	} else if u != nil && u.Phase == "Verifying" {
		u.Phase = "Applying"
	}
	return nil
}

// syncEgress returns pending until the serving process confirms the projection.
// Invalidate an old receipt in a separate reconciliation before publishing B.
// Otherwise a crash after applying B but before updating status could let a
// rollback to A reuse A's old receipt while the gateway still runs B.
func (i *instance) syncEgress(plan *render.Plan, podReady bool) (pending bool, err error) {
	s := &i.w.Status
	enabled := len(plan.Egress.VNIs) != 0
	initial := i.p.GetAnnotations()[prefix+"initial-areas"]
	previous := s.Egress.AppliedAreasRevision
	if previous == "" && meta.FindStatusCondition(s.Conditions, "EgressReady") == nil {
		previous = initial
	}
	if enabled && previous != "" && previous != i.areas {
		s.Egress.AppliedAreasRevision = ""
		condition(&s.Conditions, i.w.Generation, "EgressReady", false, "Pending", "waiting for applied configuration")
		return true, nil
	}
	if err := i.network(plan); err != nil {
		return false, err
	}
	if !enabled {
		meta.RemoveStatusCondition(&s.Conditions, "EgressReady")
		s.Egress = v1.EgressStatus{}
		return false, nil
	}
	// A ConfigMap update alone can wait for the next periodic volume
	// sync. Notify kubelet after publication, including on rollback.
	// The annotation only requests a refresh. Only reload can confirm it.
	const requested = prefix + "requested-areas"
	last := i.p.GetAnnotations()[requested]
	if last == "" {
		last = initial
	}
	if last != i.areas {
		patched, err := i.patch(pods, i.p, map[string]any{"annotations": map[string]string{requested: i.areas}})
		if err != nil {
			return false, err
		}
		i.p = patched
	}
	if !podReady && !retryEgress(s, i.areas, initial) {
		return false, nil
	}
	if s.Egress.AppliedAreasRevision == i.areas && meta.IsStatusConditionTrue(s.Conditions, "EgressReady") {
		return false, nil
	}
	return !i.applyEgress(plan), nil
}

func retryEgress(s *v1.WorkerStatus, revision, initial string) bool {
	previous := s.Egress.AppliedAreasRevision
	if previous == "" {
		// A transient failure can change Pending to Unknown. Keep retrying
		// until a receipt exists, including a rollback to the initial policy.
		if meta.FindStatusCondition(s.Conditions, "EgressReady") != nil {
			return true
		}
		previous = initial
	}
	return (previous != "" && previous != revision) || meta.IsStatusConditionFalse(s.Conditions, "EgressReady")
}

func (i *instance) applyEgress(plan *render.Plan) bool {
	s := &i.w.Status
	result, err := i.call("reload/" + i.areas)
	if err != nil || result.Phase != "applied" {
		condition(&s.Conditions, i.w.Generation, "EgressReady", false, "Pending", "waiting for applied configuration")
		return false
	}
	s.Egress = plan.Egress
	s.Egress.AppliedAreasRevision = i.areas
	condition(&s.Conditions, i.w.Generation, "EgressReady", true, "Applied", i.areas)
	return true
}

func ready(pod *v.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == v.PodReady {
			return c.Status == v.ConditionTrue
		}
	}
	return false
}
func exitRecord(c v.ContainerStatus, container string) bool {
	t := c.State.Terminated
	return t != nil && !t.FinishedAt.IsZero() && c.ContainerID != "" && t.ContainerID == c.ContainerID &&
		t.Reason != "ContainerStatusUnknown" && (c.Name != "worker" || c.ContainerID == container && c.RestartCount == 0)
}

func verifiedMainExit(pod *v.Pod, container string) bool {
	if pod == nil || container == "" || pod.Status.Reason == "NodeLost" || pod.Spec.RestartPolicy != v.RestartPolicyNever ||
		len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Name != "worker" {
		return false
	}
	found := false
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == "worker" {
			if found || !exitRecord(c, container) {
				return false
			}
			found = true
		}
	}
	return found
}

func verifiedExit(pod *v.Pod, container string) bool {
	if pod == nil || container == "" || pod.Status.Reason == "NodeLost" {
		return false
	}
	// Match by name. A duplicate status must never stand in for a missing
	// sidecar. Include init containers (possibly restartable) and debug
	// containers before releasing the Pod and its data claim.
	check := func(names []string, statuses []v.ContainerStatus) bool {
		expected := map[string]bool{}
		for _, name := range names {
			expected[name] = true
		}
		if len(expected) != len(names) || len(names) != len(statuses) {
			return false
		}
		for _, c := range statuses {
			if !expected[c.Name] || !exitRecord(c, container) {
				return false
			}
			delete(expected, c.Name)
		}
		return len(expected) == 0
	}
	names := func(containers []v.Container) []string {
		var out []string
		for _, c := range containers {
			out = append(out, c.Name)
		}
		return out
	}
	var ephemeral []string
	for _, c := range pod.Spec.EphemeralContainers {
		ephemeral = append(ephemeral, c.Name)
	}
	return len(pod.Spec.Containers) > 0 && pod.Spec.Containers[0].Name == "worker" &&
		check(names(pod.Spec.Containers), pod.Status.ContainerStatuses) &&
		check(names(pod.Spec.InitContainers), pod.Status.InitContainerStatuses) &&
		check(ephemeral, pod.Status.EphemeralContainerStatuses)
}

func (i *instance) cancelUnstarted(authorized bool) error {
	uid := string(i.p.GetUID())
	if i.p.GetAnnotations()[cancelled] != uid {
		p, err := i.patch(pods, i.p, map[string]any{"annotations": map[string]any{cancelled: uid, approved: uid}})
		if err != nil {
			return err
		}
		if p.GetAnnotations()[cancelled] != uid || p.GetAnnotations()[approved] != uid || p.GetAnnotations()[issued] != "" || p.GetAnnotations()[management.Permit] != "" {
			return i.blocked("cancellation not confirmed")
		}
		i.p = p
	}
	if authorized {
		// Persist cancellation before deleting the evidence. After a crash
		// the UID-specific cancellation remains on the protected Pod.
		i.w.Status.AuthorizedPodUID = ""
		i.w.Status.QualifiedPodUID = ""
		return i.wait("Cancelling", "startup cancelled before permit was issued")
	}
	return i.finish()
}

func (i *instance) requestDelete() error {
	x := i.p
	if x.GetAnnotations()[approved] != string(x.GetUID()) {
		var err error
		x, err = i.patch(pods, x, map[string]any{"annotations": map[string]any{management.Permit: nil, approved: string(x.GetUID())}})
		if err != nil {
			return err
		}
	}
	if err := i.remove(pods, x); err != nil {
		return err
	}
	return i.wait("Stopping", "waiting for kubelet termination")
}
func (i *instance) finish() error {
	if i.p.GetDeletionTimestamp() == nil {
		return i.requestDelete()
	}
	if err := i.protect(pods, i.p, false); err != nil {
		return err
	}
	return i.wait("Releasing", "waiting for prior Pod deletion")
}
func (i *instance) retire() error {
	// Wait for ingress cleanup before releasing the Worker name. Only touch
	// objects tied to this Worker UID; retained data has no owner reference.
	for _, role := range []string{"api", "proxy"} {
		name := i.w.Name + "-" + role
		for _, r := range []resource{routes, services} {

			x, err := i.get(r, name)
			if err != nil {
				return err
			}
			if x == nil {
				continue
			}
			if err = checkOwner(x, i.x); err != nil {
				return err
			}
			if x.GetDeletionTimestamp() == nil {
				if err = i.remove(r, x); err != nil {
					return err
				}
			}
			return i.wait("Retiring", "waiting for owned ingress removal")
		}
	}
	i.deleted = true
	if i.x.GetDeletionTimestamp() == nil {
		return i.remove(workers, i.x)
	}
	return i.protect(workers, i.x, false)
}
func (i *instance) checkReleased(claim *obj) error {
	// A consumer may predate the PVC itself. Check even on the first
	// attempt instead of assuming a newly created claim is unused.
	list, err := i.list(pods, "")
	if err != nil {
		return err
	}
	for j := range list {
		p, err := decode[v.Pod](&list[j])
		if err != nil {
			return err
		}
		for _, vol := range p.Spec.Volumes {
			if a := vol.PersistentVolumeClaim; a != nil && a.ClaimName == claim.GetName() {
				return fmt.Errorf("previous volume consumer %s remains", p.Name)
			}
		}
	}
	c, err := decode[v.PersistentVolumeClaim](claim)
	if err != nil {
		return err
	}
	// An empty/replaced binding could make the attachment lookup miss the
	// original volume. Never retire or schedule a replacement on that basis.
	if i.w.Status.DataVolumeUID != "" {
		if _, err := i.boundVolume(c); err != nil {
			return err
		}
	}
	if c.Spec.VolumeName != "" {
		at, err := i.Client.Resource(gvr("storage.k8s.io", "v1", "volumeattachments")).List(i.ctx, m.ListOptions{})
		if err != nil {
			return err
		}
		for j := range at.Items {
			name, _, _ := unstructured.NestedString(at.Items[j].Object, "spec", "source", "persistentVolumeName")
			if name == c.Spec.VolumeName {
				return fmt.Errorf("waiting for storage detachment")
			}
		}
	}
	return nil
}

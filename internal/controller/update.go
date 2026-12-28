// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const actionKey = prefix + "action"

func validAction(u *v1.WorkerUpdate, a string) bool {
	if u == nil || u.OperationID == "" {
		return false
	}
	var cmd string
	switch u.Phase {
	case "WaitingForDrain", "WaitingForRetirement":
		cmd = "drain"
	case "Drained":
		cmd = "seal"
	case "Sealed":
		cmd = "retire"
	case "WaitingForBootstrap":
		cmd = "bootstrap"
	default:
		return false
	}
	return a == cmd+":"+u.OperationID
}

func (g *group) selectOrdinal(ords []int32, all map[int32]*v1.Worker, n int32) int32 {
	// A recorded operation always takes priority over later inputs.
	for _, k := range ords {
		w := all[k]
		if w.Status.Update != nil || w.Spec.DesiredState == "Retired" {
			return k
		}
	}
	for _, k := range ords {
		w := all[k]
		if k < n && w.Spec.DesiredState == "Maintenance" && w.Annotations[maintenance] != "true" {
			return k
		}
	}
	if len(ords) > 0 && ords[0] >= n {
		// Zero replicas needs no site inputs, but each used generation
		// still needs a durable retirement receipt.
		if g.quotaBlocked || n > 0 && g.configErr != nil {
			return -1
		}
		return ords[0]
	}
	for _, k := range ords {
		w := all[k]
		if w.Annotations[maintenance] == "true" && w.Spec.DesiredState != "Maintenance" {
			// Do not reserve a disruption that is itself waiting for an
			// unverified scale-out peer which may need a corrected revision.
			if int32(len(all)) < n && k != int32(len(all))-1 {
				if last := all[int32(len(all))-1]; last == nil || !available(last) || last.Status.CurrentRevision == "" {
					continue
				}
			}
			return k
		}
	}
	if g.configErr != nil {
		return -1
	}
	for _, k := range ords {
		w := all[k]
		// During serial growth the last new member can be stuck on a
		// broken template. Let it adopt a correction before growing further.
		if int32(len(all)) < n && (k != int32(len(all))-1 || w.Status.CurrentRevision != "") {
			continue
		}
		if w.Spec.DesiredState == "Running" && (w.Spec.RevisionName != g.version || meta.IsStatusConditionTrue(w.Status.Conditions, "CredentialsExpiring") || w.Annotations[renewPodUID] != "") {
			return k
		}
	}
	return -1
}

func (g *group) assign(x *obj, w *v1.Worker, revision, state string) error {
	spec := w.Spec
	spec.RevisionName, spec.DesiredState = revision, state
	cp := x.DeepCopy()
	cp.Object["spec"] = encode(map[string]any{"spec": spec}).Object["spec"]
	_, err := g.api(workers).Update(g.ctx, cp, m.UpdateOptions{})
	return err
}

// Reconstruct a Worker's exact inputs even when the current site is invalid.
func (g *group) frozen(revision string) (*group, error) {
	if g.configErr == nil && g.version == revision && revision != "" {
		return g, nil
	}
	return g.forRevision(revision)
}

func (g *group) observeFrozen(x *obj, w *v1.Worker) error {
	f, err := g.frozen(w.Spec.RevisionName)
	if err != nil {
		return g.observeWorker(x, w, true, err)
	}
	return f.observeWorker(x, w, true, nil)
}

// Scaling can withdraw a never-served attempt. The next pass still has
// to win the conditional cancellation against any concurrent Pod grant.
func canWithdrawAttempt(w *v1.Worker, replicas int32) bool {
	s := &w.Status
	return w.Spec.Ordinal >= replicas && s.Update != nil && !s.Update.Shrink && !s.Update.Confirmed &&
		!s.PermitIssued && s.CurrentRevision == "" && s.PreviousData == nil && !s.Update.TargetGranted
}

func (g *group) dispatch(x *obj, k, n, roll int32) error {
	w, err := decode[v1.Worker](x)
	if err != nil {
		return err
	}
	s := &w.Status
	if s.ReceiptPending {
		return g.observeFrozen(x, w)
	}
	if renew := w.Annotations[renewPodUID]; renew != "" && (s.PodRef == nil || renew != string(s.PodRef.UID)) {
		_, err = g.patch(workers, x, map[string]any{"annotations": map[string]any{renewPodUID: nil}})
		return err
	}
	// Resuming a retained, stopped peer restores capacity. In particular a
	// shrink may already own the slot and be waiting for this very peer.
	if k < n && s.Update == nil && w.Spec.DesiredState == "Maintenance" && w.Annotations[maintenance] != "true" {
		return g.assign(x, w, w.Spec.RevisionName, "Running")
	}
	if k != roll {
		if s.Update != nil || w.Annotations[maintenance] == "true" && s.StoppedPodUID != "" && w.Spec.DesiredState == "Running" {
			return nil
		}
		return g.observeFrozen(x, w)
	}
	if k < n && w.Annotations[maintenance] == "true" && s.StoppedPodUID != "" && s.StoppedPodUID == s.AuthorizedPodUID &&
		(s.Update == nil || s.Update.RequiredAction != "Retire") {
		// A verified crash (including a companion shutdown during a hot
		// update) must not restart while maintenance was requested.
		if w.Spec.DesiredState != "Maintenance" {
			return g.assign(x, w, w.Spec.RevisionName, "Maintenance")
		}
		return g.observeFrozen(x, w)
	}
	if canWithdrawAttempt(w, n) {
		s.Update = nil
		return g.status(workers, x, *s)
	}
	if s.Update != nil {
		return g.advance(x, w, n)
	}
	if s.CurrentRevision != "" && s.ActiveDataGeneration == "" {
		return g.observeFrozen(x, w)
	}
	shrink, maint := k >= n, k < n && w.Annotations[maintenance] == "true"
	if !s.PermitIssued && s.CurrentRevision == "" {
		pod, err := g.get(pods, w.Name)
		if err != nil {
			return err
		}
		if pod != nil && pod.GetAnnotations()[issued] != "" {
			return g.observeFrozen(x, w)
		}
		// Only a never-granted attempt may use the conditional cancellation path.
		if maint && w.Spec.DesiredState != "Maintenance" {
			return g.assign(x, w, w.Spec.RevisionName, "Maintenance")
		}
		if shrink && w.Spec.DesiredState != "Retired" {
			return g.assign(x, w, w.Spec.RevisionName, "Retired")
		}
		if shrink || maint {
			return g.observeFrozen(x, w)
		}
	}
	if w.Spec.DesiredState == "Retired" {
		return g.observeFrozen(x, w)
	}
	if !maint && !shrink && g.configErr != nil {
		return g.observeFrozen(x, w)
	}
	renewal := !shrink && !maint && w.Spec.RevisionName == g.version && meta.IsStatusConditionTrue(s.Conditions, "CredentialsExpiring")
	if renewal && s.PodRef != nil && w.Annotations[renewPodUID] == "" {
		if !available(w) {
			return g.observeFrozen(x, w)
		}
		_, err = g.patch(workers, x, map[string]any{"annotations": map[string]string{renewPodUID: string(s.PodRef.UID)}})
		return err
	}
	return g.begin(x, w, n, shrink, maint, renewal)
}

func (g *group) begin(x *obj, w *v1.Worker, n int32, shrink, maint, renewal bool) error {
	s := &w.Status
	target, action := g.version, "Drain"
	actions := map[string]string{"pod": "Replace", "storage": "Keep"}
	switch {
	case shrink:
		target, action = w.Spec.RevisionName, "Retire"
		actions = map[string]string{"pod": "Delete", "storage": "Retain", "apiService": "Delete", "proxyService": "Delete", "apiHTTPRoute": "Delete", "proxyHTTPRoute": "Delete"}
	case maint:
		target = w.Spec.RevisionName
		actions["pod"] = "Delete"
	default:
		if err := g.preflight(x, w); err != nil {
			return fmt.Errorf("preflight %s: %w", w.Name, err)
		}
		if !renewal {
			var err error
			action, actions, err = g.planChange(x, w)
			if err != nil {
				return err
			}
		}
	}
	operation := g.set.Status.ActiveOperationID
	if operation == "" || s.Update != nil {
		operation = management.Random()[:24]
	}
	u := &v1.WorkerUpdate{OperationID: operation, SourceRevision: w.Spec.RevisionName, TargetRevision: target,
		SourceDataGeneration: s.ActiveDataGeneration, TargetReplicas: n, RequiredAction: action, Actions: actions,
		Shrink: shrink, Maintenance: maint, Renewal: renewal, Phase: "Prepared"}
	if s.PodRef != nil {
		u.SourcePodUID = s.PodRef.UID
	}
	switch {
	case !s.PermitIssued && s.CurrentRevision == "":
		u.Phase = "Applying"
	case action == "Retire":
		u.Phase = "WaitingForRetirement"
		if u.SourcePodUID != "" && s.SealedPodUID == u.SourcePodUID && s.StoppedPodUID == u.SourcePodUID {
			u.Phase = "Sealed"
		}
	case action == "Drain" && (g.set.Spec.UpdateStrategy.DrainPolicy == "Manual" || w.Spec.RevisionName == g.legacyVersion && g.legacyHelper != g.HelperImage):
		u.Phase = "WaitingForDrain"
	}
	s.LastOperationID = u.OperationID
	s.Update = u
	return g.status(workers, x, *s)
}

// advance never renders from a third, superseding revision. Rollback is
// decided from the protected permit and data history, not currentRevision.
func (g *group) advance(x *obj, w *v1.Worker, n int32) error {
	s := &w.Status
	u := s.Update
	save := func() error { return g.status(workers, x, *s) }
	pod, err := g.get(pods, w.Name)
	if err != nil {
		return err
	}
	if pod != nil && checkOwner(pod, x) != nil {
		return fmt.Errorf("unexpected Pod owner")
	}
	if pod != nil && pod.GetAnnotations()[issued] != "" && (!s.PermitIssued || s.PreviousData != nil || pod.GetUID() != u.SourcePodUID && !u.TargetGranted && pod.GetLabels()[revLabel] == u.TargetRevision) {
		return g.observeFrozen(x, w)
	}
	// An abandoned B -> A reversal can leave an unverified B waiting for
	// bootstrap with both ends of the operation set to B. The last verified
	// revision A must still be reachable without first accepting B.
	retryReverse := u.Committed && u.SourceRevision == u.TargetRevision && g.version == s.CurrentRevision
	rollback := !u.Shrink && !u.Maintenance && !u.Renewal && g.version != "" && (g.version == u.SourceRevision || retryReverse) && u.TargetRevision != g.version
	undo := u.Shrink && !u.Confirmed && n != u.TargetReplicas || u.Maintenance && w.Annotations[maintenance] != "true"
	if undo && u.Shrink && (w.Spec.DesiredState == "Maintenance" || w.Annotations[maintenance] == "true" && u.Phase == "Restoring") {
		// Retirement does not change desiredState until confirmation. Drop
		// only the retirement intent, preserving the original offline state
		// and seal. A later explicit resume goes through normal dispatch.
		s.Update = nil
		return save()
	}
	if (u.Phase != "Restoring" || rollback && u.TargetGranted) && (rollback || undo) {
		if u.Committed || u.TargetGranted && rollback {
			if g.configErr != nil {
				return g.observeFrozen(x, w)
			}
			if err := g.preflight(x, w); err != nil {
				return err
			}
			return g.begin(x, w, n, false, false, false)
		}
		u.Phase = "Restoring"
		return save()
	}
	if u.Phase == "Restoring" {
		if s.BootstrapRequired && !u.Committed && s.PreviousData == nil && s.ActiveDataGeneration == u.SourceDataGeneration {
			// An abandoned reverse cutover must not skip, or strand, the
			// uninitialized source. Bind a fresh bootstrap to that generation.
			u.OperationID = management.Random()[:24]
			s.LastOperationID = u.OperationID
			u.TargetRevision = u.SourceRevision
			u.Confirmed, u.Committed, u.Shrink = false, true, false
			u.RequiredAction, u.Phase = "None", "Applying"
			u.Actions = map[string]string{"storage": "Keep", "pod": "Keep"}
			return save()
		}
		if w.Spec.RevisionName != u.SourceRevision || w.Spec.DesiredState != "Running" {
			return g.assign(x, w, u.SourceRevision, "Running")
		}
		f, err := g.frozen(u.SourceRevision)
		if err != nil {
			return err
		}
		return f.observeWorker(x, w, false, nil)
	}
	if u.Phase == "Applying" || u.Phase == "WaitingForBootstrap" || u.Phase == "Verifying" {
		f, err := g.frozen(u.TargetRevision)
		if err != nil {
			return err
		}
		if w.Spec.RevisionName != u.TargetRevision {
			return g.assign(x, w, u.TargetRevision, "Running")
		}
		if u.Phase == "WaitingForBootstrap" {
			live, err := decode[v.Pod](pod)
			if err != nil {
				return err
			}
			if live == nil || live.DeletionTimestamp != nil || live.UID != u.BootstrapPodUID || live.Status.Phase != v.PodRunning || !ready(live) || live.Annotations[management.Permit] != string(live.UID) {
				// A bootstrap acknowledgment belongs to one live target execution.
				u.OperationID = management.Random()[:24]
				s.LastOperationID = u.OperationID
				u.BootstrapPodUID = ""
				u.Phase = "Applying"
				return save()
			}
		}
		if u.Phase == "WaitingForBootstrap" && validAction(u, w.Annotations[actionKey]) {
			if pod == nil || pod.GetUID() != s.AuthorizedPodUID || pod.GetAnnotations()[issued] != string(pod.GetUID()) || pod.GetAnnotations()[management.Permit] != string(pod.GetUID()) || !s.BootstrapRequired {
				return fmt.Errorf("bootstrap execution changed")
			}
			s.BootstrapRequired = false
			u.Bootstrapped = true
			u.Phase = "Applying"
			return save()
		}
		return f.observeWorker(x, w, false, nil)
	}
	source, err := g.frozen(u.SourceRevision)
	if err != nil {
		return g.observeWorker(x, w, true, err)
	}
	if u.Maintenance && pod == nil && s.StoppedPodUID != "" && s.StoppedPodUID == s.AuthorizedPodUID {
		if w.Spec.DesiredState != "Maintenance" {
			return g.assign(x, w, u.SourceRevision, "Maintenance")
		}
		return source.observeWorker(x, w, true, nil)
	}
	if u.Phase == "Stopping" {
		if pod == nil && s.AuthorizedPodUID != "" && s.StoppedPodUID == s.AuthorizedPodUID && s.SealedPodUID == s.StoppedPodUID {
			if u.Shrink || u.Maintenance {
				state := "Maintenance"
				if u.Shrink {
					state = "Retired"
				}
				if w.Spec.DesiredState != state {
					return g.assign(x, w, u.SourceRevision, state)
				}
			} else {
				u.Phase = "Applying"
				return save()
			}
		}
		return source.observeWorker(x, w, false, nil)
	}
	if s.ActiveDataGeneration != u.SourceDataGeneration || pod != nil && pod.GetUID() != u.SourcePodUID {
		// New execution invalidates even an unconsumed human instruction.
		s.Update = nil
		return save()
	}
	if u.Phase == "Draining" || u.Phase == "Drained" {
		return source.observeWorker(x, w, false, nil)
	}
	if u.Phase != "Prepared" && !validAction(u, w.Annotations[actionKey]) {
		return source.observeWorker(x, w, true, nil)
	}
	target, err := g.frozen(u.TargetRevision)
	if err != nil {
		return err
	}
	check := instance{group: target, x: x, w: w}
	if err = check.beforeDrain(); err != nil {
		return errors.Join(err, source.observeWorker(x, w, true, nil))
	}
	switch {
	case u.Phase == "Sealed":
		if u.SourcePodUID == "" || s.SealedPodUID != u.SourcePodUID {
			return fmt.Errorf("missing seal evidence")
		}
		u.Confirmed = true
		u.Phase = "Stopping"
	case u.RequiredAction == "None":
		u.Phase = "Applying"
	default:
		u.Phase = "Draining"
	}
	u.Started = true
	return save()
}

func (i *instance) drain() error {
	w := i.w
	s := &w.Status
	u := s.Update
	uid := i.podState.UID
	if u == nil || u.SourcePodUID != uid || u.SourceDataGeneration != s.ActiveDataGeneration {
		return i.wait("RecoveryBlocked", "missing operation for this execution")
	}
	if u.Phase == "Sealed" {
		return i.wait("Sealed", "confirm the disposition of all retained local state")
	}
	if u.Phase == "Stopping" {
		if uid != s.SealedPodUID || u.RequiredAction == "Retire" && !u.Confirmed {
			return i.wait("SealBlocked", "missing confirmation")
		}
		state, err := i.call("status")
		if err != nil || !state.Sealed() {
			return i.wait("SealBlocked", "confirming original sealed process")
		}
		if err = i.detach(uid); err != nil {
			return i.wait("RemovingEndpoints", err.Error())
		}
		return i.requestDelete()
	}
	if u.Phase == "Drained" && !validAction(u, w.Annotations[actionKey]) {
		return i.wait("Drained", "finish business cleanup before sealing")
	}
	target, err := i.frozen(u.TargetRevision)
	if err != nil {
		return err
	}
	guard := *i
	guard.group = target
	if err = guard.beforeDrain(); err != nil {
		i.rolloutErr = err
		return i.wait("DrainBlocked", err.Error())
	}
	if u.Phase != "Drained" {
		state, err := i.call("drain")
		if err != nil {
			return i.wait("DrainBlocked", err.Error())
		}
		if !state.Drained {
			return i.wait("Draining", state.Summary())
		}
		if u.RequiredAction == "Retire" {
			u.Phase = "Drained"
			return i.wait("Drained", "finish business cleanup before sealing")
		}
	}
	state, err := i.call("seal")
	if err != nil {
		return i.wait("SealBlocked", err.Error())
	}
	if !state.Sealed() {
		return i.wait("SealBlocked", state.Summary())
	}
	s.SealedPodUID = uid
	u.Phase = "Stopping"
	if u.RequiredAction == "Retire" {
		u.Phase = "Sealed"
	}
	return i.wait("Sealed", "writes sealed on the original execution")
}

// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strconv"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	u "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A revision assignment reserves the ordinal. It does not authorize a
// disruption: admission policy, placement and the live backends can change
// between assigning the revision and the first drain.
func (i *instance) beforeDrain() error {
	op := i.w.Status.Update
	if op == nil || !op.Shrink && !op.Maintenance {
		if err := i.preflight(i.x, i.w); err != nil {
			return fmt.Errorf("preflight %s: %w", i.w.Name, err)
		}
	}
	items, err := i.list(workers, setID+"="+string(i.set.UID))
	if err != nil {
		return err
	}
	n := i.set.Spec.Count()
	if op != nil {
		n = op.TargetReplicas
	}
	if op != nil && op.Shrink {
		if op.TargetReplicas != n || i.w.Spec.Ordinal < n {
			return fmt.Errorf("scale target changed")
		}
		n = i.w.Spec.Ordinal + 1
	} else if op != nil && int32(len(items)) < n && i.set.Status.Replicas == int32(len(items)) &&
		(op.Maintenance || i.w.Status.CurrentRevision == "" && i.w.Spec.Ordinal == int32(len(items))-1) {
		// During serial growth maintenance and corrections must verify
		// the contiguous population that actually exists.
		n = int32(len(items))
	}
	if len(items) != int(n) {
		return fmt.Errorf("waiting for scaling to finish")
	}
	population := make(map[int32]*v1.Worker, len(items))
	matched := false
	for j := range items {
		x := &items[j]
		if err := checkOwner(x, i.parent); err != nil {
			return err
		}
		w, err := decode[v1.Worker](x)
		if err != nil {
			return err
		}
		if w.DeletionTimestamp != nil ||
			w.Spec.Ordinal < 0 || w.Spec.Ordinal >= n || w.Name != i.set.Name+"-"+strconv.Itoa(int(w.Spec.Ordinal)) {
			return fmt.Errorf("waiting for %s maintenance or retirement", w.Name)
		}
		if op != nil && op.Shrink && w.Spec.Ordinal >= op.TargetReplicas {
			removing := instance{group: i.group, x: x, w: w}
			if err := removing.checkRouteDeletes(&render.Plan{}); err != nil {
				return err
			}
		}
		population[w.Spec.Ordinal] = w
		if w.UID == i.w.UID {
			matched = true
			if w.ResourceVersion != i.w.ResourceVersion {
				return fmt.Errorf("%s changed during preflight", w.Name)
			}
			continue
		}
		// Lower ordinals that are also being removed must never have
		// to start just to let the higher ordinal retire.
		if op != nil && op.Shrink && w.Spec.Ordinal >= op.TargetReplicas && w.Status.Update == nil {
			peer := instance{group: i.group, x: x, w: w}
			if pod, err := i.get(pods, w.Name); err != nil {
				return err
			} else if pod == nil {
				if !w.Status.PermitIssued && w.Status.CurrentRevision == "" && w.Status.PreviousData == nil {
					if err := peer.checkUnissued(); err != nil {
						return fmt.Errorf("waiting for %s cancellation: %w", w.Name, err)
					}
					continue
				}
				if w.Spec.DesiredState == "Maintenance" {
					source, err := i.frozen(w.Spec.RevisionName)
					if err != nil {
						return err
					}
					peer.group = source
					if err := peer.verifyReleased(); err != nil {
						return fmt.Errorf("waiting for %s release: %w", w.Name, err)
					}
					continue
				}
			}
		}
		if w.Spec.DesiredState != "Running" {
			return fmt.Errorf("waiting for %s maintenance or retirement", w.Name)
		}
		if w.Status.CurrentRevision == "" || w.Status.Update != nil || w.Status.CurrentRevision != w.Spec.RevisionName {
			return fmt.Errorf("waiting for %s to converge", w.Name)
		}
		f, err := i.frozen(w.Spec.RevisionName)
		if err != nil {
			return fmt.Errorf("waiting for peer %s revision: %w", w.Name, err)
		}
		peer := instance{group: f, x: x, w: w}
		if err := peer.servingPeer(); err != nil {
			return fmt.Errorf("waiting for %s: %w", w.Name, err)
		}
	}
	if !matched {
		return fmt.Errorf("rollout target changed")
	}
	if op != nil && !op.Maintenance {
		if err := i.checkQuota(op.TargetReplicas, population, nil); err != nil {
			return err
		}
	}
	parent, err := i.get(sets, i.set.Name)
	if err != nil {
		return err
	}
	active, _, _ := u.NestedString(i.parent.Object, "status", "activeWorker")
	if parent != nil && op != nil {
		live, _, _ := u.NestedString(parent.Object, "status", "activeWorker")
		operation, _, _ := u.NestedString(parent.Object, "status", "activeOperationID")
		if operation != op.OperationID || active != i.w.Name || live != active {
			return fmt.Errorf("operation slot changed")
		}
	}
	if parent == nil || parent.GetUID() != i.set.UID || parent.GetDeletionTimestamp() != nil || parent.GetGeneration() != i.set.Generation {
		return fmt.Errorf("WorkerSet changed during preflight")
	}
	return nil
}

func (i *instance) servingPeer() error {
	w, s := i.w, &i.w.Status
	if !available(w) || s.PodRef == nil || s.PodRef.UID == "" || s.AuthorizedPodUID != s.PodRef.UID || s.StoppedPodUID == s.PodRef.UID {
		return fmt.Errorf("not available")
	}
	raw, err := i.get(pods, w.Name)
	if err != nil {
		return err
	}
	pod, err := decode[v.Pod](raw)
	if err != nil {
		return err
	}
	if pod == nil || checkOwner(raw, i.x) != nil || pod.UID != s.PodRef.UID || pod.DeletionTimestamp != nil ||
		pod.Annotations[management.Permit] != string(pod.UID) || pod.Labels[management.Label] != string(pod.UID) ||
		pod.Spec.NodeName != s.NodeName || !ready(pod) {
		return fmt.Errorf("serving Pod unavailable")
	}
	node, err := i.get(nodes, s.NodeName)
	if err != nil {
		return err
	}
	if !nodeReady(node) || node.GetUID() != s.NodeUID {
		return fmt.Errorf("original Node unavailable")
	}
	i.podState, i.p = pod, raw
	if !qualified(pod, s) || !s.PermitIssued || s.BootstrapRequired || pod.Annotations[issued] != string(pod.UID) || s.DataBindingUID == "" {
		return fmt.Errorf("unverified peer generation")
	}
	if err := i.validatePodData(); err != nil {
		return err
	}
	claim, _, err := i.storage()
	if err != nil {
		return err
	}
	if err := i.recordVolume(claim, node); err != nil {
		return err
	}
	if err := i.routeRemovalBarrier(nil); err != nil {
		return err
	}
	for _, name := range []string{s.API.RouteName, s.Proxy.RouteName} {
		if name == "" {
			continue
		}
		route, err := i.get(routes, name)
		if err != nil {
			return err
		}
		if route == nil || route.GetDeletionTimestamp() != nil || checkOwner(route, i.x) != nil || !resolved(route) {
			return fmt.Errorf("route %s has no current acceptance", name)
		}
	}
	state, err := i.call("status")
	if err != nil || state.Phase != "running" {
		return fmt.Errorf("native service unavailable")
	}
	for _, t := range []string{"GatewayReady", "EgressReady"} {
		if meta.FindStatusCondition(s.Conditions, t) != nil && !meta.IsStatusConditionTrue(s.Conditions, t) {
			return fmt.Errorf("waiting for %s", t)
		}
	}
	for _, role := range []string{"api", "proxy"} {
		name := w.Name + "-" + role
		svc, err := i.get(services, name)
		if err != nil {
			return err
		}
		if svc == nil || checkOwner(svc, i.x) != nil || svc.GetDeletionTimestamp() != nil {
			return fmt.Errorf("%s unavailable", name)
		}
		uid, _, _ := u.NestedString(svc.Object, "spec", "selector", management.Label)
		if uid != string(pod.UID) {
			return fmt.Errorf("%s detached", name)
		}
		if err = i.checkBackend(name); err != nil {
			return err
		}
	}
	return nil
}

// A transient outage may have withdrawn the current Pod while another
// ordinal was updating. Restore only its original selectors, never the new
// revision's Service or Route templates. Identity and storage were checked
// in reconcile, and the authenticated control endpoint is running.
func (i *instance) restoreServingPod() error {
	pod, s := i.podState, &i.w.Status
	if err := i.routeRemovalBarrier(nil); err != nil {
		return err
	}
	uid := string(pod.UID)
	if !qualified(pod, s) || s.BootstrapRequired || s.CurrentRevision == "" || pod.Labels[revLabel] != s.CurrentRevision || pod.Annotations[management.Permit] != uid {
		return fmt.Errorf("waiting for the authorized current revision")
	}
	if (pod.Annotations[prefix+"initial-areas"] != "" || len(s.Egress.VNIs) > 0) && !meta.IsStatusConditionTrue(s.Conditions, "EgressReady") {
		if rev := s.Egress.AppliedAreasRevision; rev != "" {
			state, err := i.call("reload/" + rev)
			if err != nil {
				return err
			}
			if state.Phase != "applied" {
				return fmt.Errorf("waiting for the current Area policy")
			}
			condition(&s.Conditions, i.w.Generation, "EgressReady", true, "Applied", rev)
		} else {
			if i.configErr != nil {
				return i.configErr
			}
			plan, err := render.Build(i.set, i.w.Spec.Ordinal, i.defaults)
			if err != nil {
				return err
			}
			if len(plan.Egress.VNIs) == 0 {
				return fmt.Errorf("cannot confirm the previous Area policy")
			}
			pending, err := i.syncEgress(plan, true)
			if err != nil {
				return err
			}
			if pending {
				return fmt.Errorf("waiting for the current Area policy")
			}
		}
	}
	// detach removes this label first. Reinstall it last so retries can
	// finish a partial selector restoration without touching healthy peers.
	if pod.Labels[management.Label] == uid {
		return nil
	}
	for _, role := range []string{"api", "proxy"} {
		name := i.w.Name + "-" + role
		svc, err := i.get(services, name)
		if err != nil {
			return err
		}
		if svc == nil || svc.GetDeletionTimestamp() != nil || checkOwner(svc, i.x) != nil {
			return fmt.Errorf("%s unavailable", name)
		}
		selector, _, err := u.NestedStringMap(svc.Object, "spec", "selector")
		if err != nil {
			return err
		}
		if selector[management.Label] == uid {
			continue
		}
		if selector[management.Label] != "pending" || selector[workerID] != string(i.w.UID) {
			return fmt.Errorf("unexpected %s selector", name)
		}
		selector[management.Label], selector[setID] = uid, string(i.set.UID)
		if err = u.SetNestedStringMap(svc.Object, selector, "spec", "selector"); err != nil {
			return err
		}
		if _, err = i.api(services).Update(i.ctx, svc, m.UpdateOptions{}); err != nil {
			return err
		}
	}
	_, err := i.patch(pods, i.p, map[string]any{"labels": map[string]string{management.Label: uid}})
	return err
}

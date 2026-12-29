// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	av "k8s.io/api/admission/v1"
	v "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kjson "sigs.k8s.io/json"
)

func (c *Controller) Validate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var in av.AdmissionReview
	if json.NewDecoder(io.LimitReader(r.Body, 5<<20)).Decode(&in) != nil || in.Request == nil {
		w.WriteHeader(400)
		return
	}
	req := in.Request
	out := &av.AdmissionResponse{UID: req.UID, Allowed: true}
	if err := (scope{c, r.Context()}).admit(req); err != nil {
		out.Allowed = false
		out.Result = &m.Status{Message: err.Error(), Reason: m.StatusReasonForbidden, Code: 403}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(av.AdmissionReview{TypeMeta: m.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Response: out})
}
func managed(x *obj) bool {
	if x == nil {
		return false
	}
	ref := m.GetControllerOf(x)
	if ref != nil && ref.APIVersion == v1.APIVersion {
		return true
	}
	return x.GetLabels()[workerID] != "" || x.GetLabels()[setID] != ""
}
func protected(x *obj) map[string]string {
	fields := map[string]string{}
	if x == nil {
		return fields
	}
	for k, v := range x.GetLabels() {
		if strings.HasPrefix(k, prefix) {
			fields["l"+k] = v
		}
	}
	for k, v := range x.GetAnnotations() {
		if strings.HasPrefix(k, prefix) && k != maintenance && !((k == actionKey || k == qualificationKey) && x.GetKind() == "Worker") {
			fields["a"+k] = v
		}
	}
	if slices.Contains(x.GetFinalizers(), final) {
		fields["finalizer"] = "yes"
	}
	return fields
}
func (c scope) admit(r *av.AdmissionRequest) error {
	if r.Namespace != c.Namespace || r.SubResource == "status" {
		return nil
	}
	operator := r.UserInfo.Username == c.OperatorUser
	read := func(raw []byte) (*obj, error) {
		if len(raw) == 0 {
			return nil, nil
		}
		o := &obj{}
		if err := kjson.UnmarshalCaseSensitivePreserveInts(raw, &o.Object); err != nil {
			return nil, err
		}
		return o, nil
	}
	raw, err := read(r.Object.Raw)
	if err != nil {
		return err
	}
	old, err := read(r.OldObject.Raw)
	if err != nil {
		return err
	}
	kind := r.Resource.Resource
	if kind == "configmaps" && !operator {
		if err := c.checkBinding(r.Operation, old, raw); err != nil {
			return err
		}
		// Other ConfigMaps are not protected here. Area configuration
		// belongs to a Worker and follows the normal ownership rules below.
		if !workerOwned(old) && !workerOwned(raw) {
			return nil
		}
	}
	if kind == "pods" && r.SubResource == "eviction" {
		p, err := c.get(pods, r.Name)
		if err != nil {
			return err
		}
		if managed(p) {
			return fmt.Errorf("Worker Pod: request maintenance before evicting %s", r.Name)
		}
		return nil
	}
	if kind == "workersets" {
		if r.Operation == av.Delete {
			var opts m.DeleteOptions
			if len(r.Options.Raw) > 0 {
				if err := json.Unmarshal(r.Options.Raw, &opts); err != nil {
					return fmt.Errorf("invalid WorkerSet delete options")
				}
			}
			if opts.PropagationPolicy != nil && *opts.PropagationPolicy == m.DeletePropagationOrphan ||
				opts.OrphanDependents != nil && *opts.OrphanDependents {
				return fmt.Errorf("orphan deletion would leave managed revision inputs behind")
			}
			return c.emptySet(old)
		}
		if r.SubResource == "scale" {
			parent, err := c.get(sets, r.Name)
			if err != nil || parent == nil {
				return fmt.Errorf("WorkerSet not found")
			}
			spec, ok := raw.Object["spec"].(map[string]any)
			if !ok {
				return fmt.Errorf("invalid Scale")
			}
			old = parent.DeepCopy()
			parent.Object["spec"].(map[string]any)["replicas"] = spec["replicas"]
			raw = parent
		} else if !operator && !reflect.DeepEqual(protected(old), protected(raw)) {
			return fmt.Errorf("reserved WorkerSet fields")
		}
		// The last finalizer may be held by another controller. The empty
		// set must stay empty for the entire interval, including /scale.
		if old != nil && old.GetDeletionTimestamp() != nil && !reflect.DeepEqual(old.Object["spec"], raw.Object["spec"]) {
			return fmt.Errorf("cannot change the spec of a deleting WorkerSet")
		}
		if operator {
			return nil
		}
		if old != nil {
			if err := c.checkScale(old, raw); err != nil {
				return err
			}
		}
		if r.SubResource == "scale" {
			// Even a legacy object with invalid templates must be stoppable.
			if n, ok, _ := unstructured.NestedInt64(raw.Object, "spec", "replicas"); ok && n == 0 {
				return nil
			}
		}
		set, err := decodeSet(raw)
		if err != nil {
			return err
		}
		if set.Spec.HelperImage != "" && set.Spec.HelperImage != c.HelperImage {
			// decodeSet checks just the template. The persisted group status
			// selects the only other admissible helper.
			set.UID = raw.GetUID()
			set.Status.CurrentRevision, _, _ = unstructured.NestedString(raw.Object, "status", "currentRevision")
			g := group{scope: c, parent: raw, set: set, HelperImage: c.HelperImage}
			if _, err := g.selectHelper(); err != nil {
				return err
			}
		}
		if set.Spec.Count() == 0 {
			return nil
		}
		if set.Spec.VolumeClaimTemplate == nil {
			return fmt.Errorf("spec.volumeClaimTemplate is required")
		}
		return render.Validate(set, c.Defaults)
	}
	if kind == "workers" {
		if operator {
			return nil
		}
		if r.Operation == av.Update && old != nil && raw != nil && reflect.DeepEqual(old.Object["spec"], raw.Object["spec"]) && reflect.DeepEqual(protected(old), protected(raw)) && reflect.DeepEqual(old.GetOwnerReferences(), raw.GetOwnerReferences()) {
			if raw.GetAnnotations()[qualificationKey] != old.GetAnnotations()[qualificationKey] {
				if err := validateQualification(old, raw); err != nil {
					return err
				}
			}
			if a := raw.GetAnnotations()[actionKey]; a != "" && old.GetAnnotations()[actionKey] != a {
				w, err := decode[v1.Worker](old)
				if err != nil {
					return err
				}
				if !validAction(w.Status.Update, a) {
					return fmt.Errorf("wrong operation ID or phase; inspect worker.status.update")
				}
			}
			if a := raw.GetAnnotations()[maintenance]; a == "" || a == "true" || a == "false" {
				return nil
			}
		}
		return fmt.Errorf("Worker is managed by its WorkerSet")
	}
	if kind == "pods" && r.Operation == av.Delete && managed(old) {
		// After Pilot initiated a graceful deletion, kubelet shortens
		// the grace period when shutdown is complete. The Pilot finalizer
		// still holds the object until we persist the exit evidence.
		node, _, _ := unstructured.NestedString(old.Object, "spec", "nodeName")
		kubelet := node != "" && r.UserInfo.Username == "system:node:"+node && old.GetDeletionTimestamp() != nil
		if (!operator && !kubelet) || old.GetAnnotations()[approved] != string(old.GetUID()) {
			return fmt.Errorf("Pod is protected until Pilot confirms retirement")
		}
		return nil
	}
	if kind == "pods" && r.Operation == av.Create {
		p, err := decode[v.Pod](raw)
		if err != nil {
			return err
		}
		for _, vol := range p.Spec.Volumes {
			if a := vol.PersistentVolumeClaim; a != nil {
				claim, err := c.get(pvc, a.ClaimName)
				if err != nil {
					return err
				}
				if managed(claim) && (!operator || !managed(raw) || claim.GetLabels()[setID] != p.Labels[setID]) {
					return fmt.Errorf("reserved worker data claim")
				}
			}
		}
		if managed(raw) {
			if !operator || p.Spec.HostNetwork || p.Spec.HostPID || p.Spec.HostIPC || p.Spec.RestartPolicy != v.RestartPolicyNever || p.Annotations[management.Permit] != "" || p.Annotations[issued] != "" || p.Annotations[cancelled] != "" || p.Annotations[approved] != "" || len(p.Spec.Containers) == 0 || p.Spec.Containers[0].Name != "worker" || !slices.Contains(p.Finalizers, final) {
				return fmt.Errorf("invalid Worker Pod")
			}
			main := p.Spec.Containers[0]
			if len(main.Command) > 0 || len(main.Args) > 0 {
				return fmt.Errorf("invalid system container")
			}
			if err := render.ValidateRuntime(p, nil); err != nil {
				return err
			}
			for _, vol := range p.Spec.Volumes {
				if vol.HostPath != nil {
					return fmt.Errorf("hostPath not allowed")
				}
			}
			for _, set := range [][]v.Container{p.Spec.Containers, p.Spec.InitContainers} {
				for _, ct := range set {
					for _, mount := range ct.VolumeMounts {
						if mount.MountPropagation != nil && *mount.MountPropagation == v.MountPropagationBidirectional {
							return fmt.Errorf("host mount propagation forbidden")
						}
					}
				}
			}
		}
	}
	// The volume binder and provisioner must be able to update the
	// binding, finalizers and annotations on the original claim.
	if kind == "persistentvolumeclaims" && r.Operation == av.Update && old != nil && raw != nil &&
		reflect.DeepEqual(protected(old), protected(raw)) && reflect.DeepEqual(old.GetOwnerReferences(), raw.GetOwnerReferences()) {
		return nil
	}
	if !operator && (managed(old) || managed(raw)) {
		if r.Operation == av.Delete && old != nil && kind != "pods" {
			ref := m.GetControllerOf(old)
			if ref == nil && (kind == "persistentvolumeclaims" || kind == "secrets") && render.StorageOwner(old.GetName()) == old.GetLabels()[setID] && old.GetLabels()[setID] != "" {
				// Once the owning group is gone, reclamation is a separate
				// operator-authorized storage action, never a rollout side effect.
				list, err := c.list(sets, "")
				if err != nil {
					return err
				}
				for j := range list {
					if string(list[j].GetUID()) == old.GetLabels()[setID] {
						return fmt.Errorf("retained storage belongs to an existing WorkerSet")
					}
				}
				return nil
			}
			if ref != nil && ref.Kind == "WorkerSet" {
				parent, err := c.get(sets, ref.Name)
				if err != nil {
					return err
				}
				if parent == nil || parent.GetUID() != ref.UID || parent.GetDeletionTimestamp() != nil {
					return nil
				}
			}
			if ref != nil && ref.Kind == "Worker" {
				w, err := c.get(workers, ref.Name)
				if err != nil {
					return err
				}
				if w == nil || w.GetUID() != ref.UID {
					return nil
				}
				inst, err := decode[v1.Worker](w)
				if err != nil {
					return err
				}
				if inst.Spec.DesiredState == "Retired" && w.GetDeletionTimestamp() != nil {
					return nil
				}
			}
		}
		return fmt.Errorf("%s is managed by Pilot", kind)
	}
	return nil
}

func workerOwned(x *obj) bool {
	if x == nil {
		return false
	}
	ref := m.GetControllerOf(x)
	return ref != nil && ref.APIVersion == v1.APIVersion && ref.Kind == "Worker"
}

// The binding survives Worker recreation, scale to zero and WorkerSet deletion.
// Use the name, not mutable labels, to prevent pre-creating a forged marker.
func (c scope) checkBinding(op av.Operation, old, raw *obj) error {
	x := old
	if x == nil {
		x = raw
	}
	if x == nil {
		return nil
	}
	id := render.StorageOwner(x.GetName())
	if !strings.HasPrefix(x.GetName(), "bound-") || id == "" {
		return nil
	}
	if op == av.Delete {
		live, err := c.list(sets, "")
		if err != nil {
			return err
		}
		for i := range live {
			if string(live[i].GetUID()) == id {
				return fmt.Errorf("retained binding belongs to WorkerSet %s", live[i].GetName())
			}
		}
		return nil
	}
	return fmt.Errorf("retained binding is managed by Pilot")
}

func (c scope) emptySet(raw *obj) error {
	set, err := decode[v1.WorkerSet](raw)
	if err != nil || set == nil || set.UID == "" {
		return fmt.Errorf("missing WorkerSet identity")
	}
	s := set.Status
	if set.Spec.Count() != 0 || s.Replicas != 0 || s.ActiveWorker != "" || s.ActiveOperationID != "" || (s.ObservedGeneration != set.Generation && slices.Contains(set.Finalizers, final)) {
		return fmt.Errorf("scale to zero and complete manual retirement first (actual %d, active %q)", s.Replicas, s.ActiveWorker)
	}
	return c.runtimeGone(set)
}

// Repeat the live checks when releasing the finalizer. Deletion itself can
// advance generation, so the initial observedGeneration check belongs only
// at admission. Retained data is deliberately outside this list.
func (c scope) runtimeGone(set *v1.WorkerSet) error {
	for _, r := range []resource{workers, pods, services, routes} {
		children, err := c.list(r, setID+"="+string(set.UID))
		if r == routes && apierrors.IsNotFound(err) {
			continue // Optional Gateway API is not installed.
		}
		if err != nil {
			return err
		}
		if len(children) > 0 {
			return fmt.Errorf("waiting for owned %s to be removed", r.Resource)
		}
	}
	return nil
}

func (c scope) checkScale(old, raw *obj) error {
	a, err := decode[v1.WorkerSet](old)
	if err != nil {
		return err
	}
	b, err := decode[v1.WorkerSet](raw)
	if err != nil {
		return err
	}
	if a.Spec.Count() == b.Spec.Count() {
		return nil
	}
	x, y := a.Spec, b.Spec
	x.Replicas, y.Replicas = nil, nil
	if !reflect.DeepEqual(x, y) {
		return fmt.Errorf("scale separately from configuration changes")
	}
	if a.Status.ActiveWorker != "" {
		child, err := c.get(workers, a.Status.ActiveWorker)
		if err != nil {
			return err
		}
		if child != nil {
			w, err := decode[v1.Worker](child)
			if err != nil {
				return err
			}
			if canWithdrawAttempt(w, b.Spec.Count()) {
				return nil
			}
			if op := w.Status.Update; op != nil && (!op.Shrink || op.Confirmed || b.Spec.Count() != a.Status.Replicas) {
				return fmt.Errorf("finish %s operation %s before scaling", w.Name, op.OperationID)
			}
		}
	}
	return nil
}

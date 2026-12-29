// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
)

const qualificationKey = prefix + "qualified-pod"

// Only a trusted Worker operator may attest a running execution. Never carry an
// acknowledgment across Pods, even when a replacement reuses the same volume.
func validateQualification(old, next *obj) error {
	value := next.GetAnnotations()[qualificationKey]
	if old.GetAnnotations()[qualificationKey] == value || value == "" {
		return nil
	}
	w, err := decode[v1.Worker](old)
	if err != nil {
		return err
	}
	s := &w.Status
	c := meta.FindStatusCondition(s.Conditions, "Ready")
	if c == nil || c.Reason != "QualificationRequired" || c.Status != "False" || c.ObservedGeneration != w.Generation ||
		s.PodRef == nil || s.PodRef.UID != s.AuthorizedPodUID || string(s.AuthorizedPodUID) != value ||
		s.StoppedPodUID != "" || !s.PermitIssued || s.BootstrapRequired || w.Spec.DesiredState != "Running" ||
		s.ActiveDataGeneration == "" || s.ContainerID == "" || w.DeletionTimestamp != nil {
		return fmt.Errorf("qualification requires the current authorized Pod awaiting a workload check")
	}
	return nil
}

// Eligibility constrains new work. Losing a device report must not disconnect
// an already serving Worker or prevent it from draining.
func nodeEligible(raw *obj) bool {
	n, err := decode[v.Node](raw)
	if err != nil || n == nil || n.Labels[render.WorkerNodeLabel] != "true" {
		return false
	}
	count := n.Status.Allocatable[render.WorkerDevice]
	return count.Sign() > 0
}

func qualified(pod *v.Pod, s *v1.WorkerStatus) bool {
	return !render.ManagedRuntime(pod) || pod.UID != "" && s.QualifiedPodUID == pod.UID
}

// Called after the permit, live identity, data, Area, and native health checks,
// before publishing the Pod. Persist the receipt before touching the selectors.
func (i *instance) qualify(pod *v.Pod, node *obj) (bool, error) {
	s := &i.w.Status
	if qualified(pod, s) {
		return true, nil
	}
	if !nodeEligible(node) {
		return false, i.wait("RuntimeUnavailable", "waiting for an eligible node and healthy worker devices")
	}
	if i.w.Annotations[qualificationKey] == string(pod.UID) && pod.UID != "" && pod.UID == s.AuthorizedPodUID && s.PermitIssued {
		s.QualifiedPodUID = pod.UID
		return false, i.wait("Qualified", "recording the successful workload check")
	}
	return false, i.wait("QualificationRequired", "run config/node/qualify.py against this authorized Pod before publication")
}

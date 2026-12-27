// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	v "k8s.io/api/core/v1"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type telemetry struct {
	cycles, errors, setErrors, last, durationMS, eventsFailed atomic.Int64
	requests, throttled                                       atomic.Int64
}

func (c *Controller) observeSync(ctx context.Context) error {
	start := time.Now()
	err := c.Sync(ctx)
	c.metrics.cycles.Add(1)
	c.metrics.durationMS.Store(time.Since(start).Milliseconds())
	if err != nil {
		c.metrics.errors.Add(1)
	} else {
		c.metrics.last.Store(time.Now().Unix())
	}
	return err
}

type observedClient struct {
	next    http.RoundTripper
	metrics *telemetry
}

func (o observedClient) RoundTrip(req *http.Request) (*http.Response, error) {
	o.metrics.requests.Add(1)
	response, err := o.next.RoundTrip(req)
	if response != nil && response.StatusCode == http.StatusTooManyRequests {
		o.metrics.throttled.Add(1)
	}
	return response, err
}

// WrapClient counts API requests without retaining URLs, headers or bodies.
func (c *Controller) WrapClient(next http.RoundTripper) http.RoundTripper {
	return observedClient{next: next, metrics: &c.metrics}
}

func (c *Controller) Metrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	t := &c.metrics
	fmt.Fprintf(w, "pilot_sync_total %d\npilot_sync_errors_total %d\npilot_set_errors_total %d\npilot_last_sync_timestamp_seconds %d\npilot_sync_duration_milliseconds %d\npilot_event_errors_total %d\n",
		t.cycles.Load(), t.errors.Load(), t.setErrors.Load(), t.last.Load(), t.durationMS.Load(), t.eventsFailed.Load())
	fmt.Fprintf(w, "pilot_kubernetes_requests_total %d\npilot_kubernetes_throttled_total %d\n", t.requests.Load(), t.throttled.Load())
	if !c.Leader.Load() {
		fmt.Fprintln(w, "pilot_leader 0")
		return
	}
	fmt.Fprintln(w, "pilot_leader 1")
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	sc := scope{c, ctx}
	items, err := sc.list(workers, "")
	if err != nil {
		fmt.Fprintln(w, "pilot_worker_list_error 1")
		return
	}
	fmt.Fprintf(w, "pilot_worker_list_error 0\npilot_workers %d\n", len(items))
	counts := map[string]int{}
	for j := range items {
		for typ, cond := range conditions(&items[j]) {
			counts[fmt.Sprintf("condition=%q,status=%q,reason=%q", typ, cond.Status, cond.Reason)]++
		}
	}
	for k, n := range counts {
		fmt.Fprintf(w, "pilot_worker_condition{%s} %d\n", k, n)
	}
}

func conditions(x *obj) map[string]m.Condition {
	out := map[string]m.Condition{}
	list, _, _ := unstructured.NestedSlice(x.Object, "status", "conditions")
	for _, value := range list {
		cond, _ := value.(map[string]any)
		typ, _, _ := unstructured.NestedString(cond, "type")
		state, _, _ := unstructured.NestedString(cond, "status")
		reason, _, _ := unstructured.NestedString(cond, "reason")
		out[typ] = m.Condition{Type: typ, Status: m.ConditionStatus(state), Reason: reason}
	}
	return out
}

// Emit events only after a successful status transition. Do not include
// arbitrary user configuration, management errors or credential material.
func (c scope) recordTransition(before, after *obj) {
	if !c.Events {
		return
	}
	old := conditions(before)
	for typ, cond := range conditions(after) {
		prev := old[typ]
		if prev.Status == cond.Status && prev.Reason == cond.Reason {
			continue
		}
		level := v.EventTypeNormal
		if cond.Status != m.ConditionTrue {
			level = v.EventTypeWarning
		}
		if typ == "CredentialsExpiring" || typ == "RecoveryBlocked" {
			if cond.Status == m.ConditionTrue {
				level = v.EventTypeWarning
			} else {
				level = v.EventTypeNormal
			}
		}
		now := m.Now()
		e := v.Event{TypeMeta: m.TypeMeta{APIVersion: "v1", Kind: "Event"}, ObjectMeta: m.ObjectMeta{GenerateName: before.GetName() + "-"},
			InvolvedObject: v.ObjectReference{Kind: before.GetKind(), APIVersion: before.GetAPIVersion(), Name: before.GetName(), UID: before.GetUID(), Namespace: c.Namespace},
			Source:         v.EventSource{Component: "pilot-operator"}, Type: level, Reason: cond.Reason, Message: fmt.Sprintf("%s=%s (%s). See status.conditions for details.", typ, cond.Status, cond.Reason), FirstTimestamp: now, LastTimestamp: now, Count: 1}
		if _, err := c.create(core("events"), encode(e)); err != nil {
			c.metrics.eventsFailed.Add(1)
			log.Printf("record event: %v", err)
		}
	}
}

// Runtime Secrets and subPath mounts are immutable. Renew via the existing
// one-at-a-time maintenance flow, including drain and seal.
func (i *instance) certificateDue() bool {
	if i.p == nil {
		return false
	}
	raw, err := i.get(secrets, i.p.GetAnnotations()[prefix+"runtime-secret"])
	if err != nil || raw == nil || checkOwner(raw, i.x) != nil {
		return false
	}
	key, err := decode[v.Secret](raw)
	if err != nil {
		return false
	}
	return expiresSoon(key.Data["tls.crt"], time.Now())
}

func expiresSoon(data []byte, now time.Time) bool {
	b, _ := pem.Decode(data)
	if b == nil {
		return false
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	return err == nil && !cert.NotAfter.After(now.Add(30*24*time.Hour))
}

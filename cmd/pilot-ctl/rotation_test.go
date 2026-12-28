// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"testing"
	"time"

	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func TestTrustOverlap(t *testing.T) {
	now := time.Now().UTC()
	cert, key, err := newPair(now.Add(-350 * 24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "pilot-admission-tls", "namespace": systemNamespace}, "data": map[string]any{"tls.crt": cert, "tls.key": key}}}
	h := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingWebhookConfiguration", "metadata": map[string]any{"name": "pilot-admission"}, "webhooks": []any{
		map[string]any{"name": "validate.pilot.kuasar-sandbox.io", "failurePolicy": "Fail", "matchConditions": []any{map[string]any{"name": "pilot-lifecycle"}}, "clientConfig": map[string]any{"caBundle": cert}}}}}
	cl := fake.NewSimpleDynamicClient(runtime.NewScheme(), s, h)
	tick := func(d time.Duration) (string, []byte) {
		t.Helper()
		if err := rotateAdmission(ctx, cl, now.Add(d)); err != nil {
			t.Fatal(err)
		}
		secret, err := cl.Resource(tlsSecret).Namespace(systemNamespace).Get(ctx, "pilot-admission-tls", m.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		policy, err := cl.Resource(webhooks).Get(ctx, "pilot-admission", m.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		data, _, _ := unstructured.NestedStringMap(secret.Object, "data")
		entries, _, _ := unstructured.NestedSlice(policy.Object, "webhooks")
		bundle, _, _ := unstructured.NestedString(entries[0].(map[string]any), "clientConfig", "caBundle")
		ca, _ := b64.DecodeString(bundle)
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(ca)
		c, _ := b64.DecodeString(data["tls.crt"])
		k, _ := b64.DecodeString(data["tls.key"])
		active, err := tls.X509KeyPair(c, k)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := active.Leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: admissionDNS, CurrentTime: now.Add(d)}); err != nil {
			t.Fatal(err)
		}
		return data["tls.crt"], ca
	}
	old, overlap := tick(0)
	if old != cert || bytes.Count(overlap, []byte("BEGIN CERTIFICATE")) != 2 {
		t.Fatal("expected both trust anchors before switching")
	}
	tick(time.Minute)
	if v, _ := tick(2 * time.Minute); v != old {
		t.Fatal("premature cutover")
	}
	current, trust := tick(4 * time.Minute)
	if current == old || !bytes.Equal(trust, overlap) {
		t.Fatal("failed handoff")
	}
	tick(25 * time.Hour)
	if next, ca := tick(26 * time.Hour); current != next || b64.EncodeToString(ca) != current {
		t.Fatal("old trust retained")
	}
}

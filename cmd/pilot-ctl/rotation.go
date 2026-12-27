// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const admissionDNS = "pilot-admission.pilot-system.svc"

var (
	tlsSecret = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	webhooks  = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingwebhookconfigurations"}
	b64       = base64.StdEncoding
)

func newPair(now time.Time) (string, string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), NotBefore: now.Add(-5 * time.Minute), NotAfter: now.AddDate(1, 0, 0),
		DNSNames: []string{admissionDNS}, BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return "", "", err
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", "", err
	}
	return b64.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		b64.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})), nil
}

// Persist both handoffs in the named Secret. A new leader resumes at the
// previous stage. Publish trust before serving a new certificate, then give
// kubelets time to project the Secret before retiring the old trust anchor.
func rotateAdmission(ctx context.Context, cl dynamic.Interface, now time.Time) error {
	secrets := cl.Resource(tlsSecret).Namespace(systemNamespace)
	hooks := cl.Resource(webhooks)
	s, err := secrets.Get(ctx, "pilot-admission-tls", m.GetOptions{})
	if err != nil {
		return err
	}
	policy, err := hooks.Get(ctx, "pilot-admission", m.GetOptions{})
	if err != nil {
		return err
	}
	entries, _, err := unstructured.NestedSlice(policy.Object, "webhooks")
	if err != nil || len(entries) != 1 {
		return fmt.Errorf("expected one installed Pilot webhook")
	}
	item, ok := entries[0].(map[string]any)
	if !ok || item["name"] != "validate.pilot.kuasar-sandbox.io" || item["failurePolicy"] != "Fail" {
		return fmt.Errorf("unexpected validating webhook")
	}
	// RC.1 did not use Leases. Its validator has no matchConditions.
	// install.sh updates the policy only after the old Deployment is gone.
	conditions, _, _ := unstructured.NestedSlice(item, "matchConditions")
	if len(conditions) == 0 {
		return fmt.Errorf("waiting for Pilot admission policy installation")
	}
	data, _, err := unstructured.NestedStringMap(s.Object, "data")
	if err != nil {
		return err
	}
	decode := func(k string) []byte { v, _ := b64.DecodeString(data[k]); return v }
	pair, err := tls.X509KeyPair(decode("tls.crt"), decode("tls.key"))
	if err != nil {
		return err
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	if err = cert.VerifyHostname(admissionDNS); err != nil {
		return err
	}
	persist := func() error {
		if err := unstructured.SetNestedStringMap(s.Object, data, "data"); err != nil {
			return err
		}
		_, err := secrets.Update(ctx, s, m.UpdateOptions{})
		return err
	}
	if data["next.crt"] == "" && data["previous.crt"] == "" && now.Add(30*24*time.Hour).After(cert.NotAfter) {
		data["next.crt"], data["next.key"], err = newPair(now)
		if err != nil {
			return err
		}
		delete(data, "trusted")
		if err = persist(); err != nil {
			return err
		}
	}
	// Keep the order stable across the switch to avoid API server churn.
	bundle := append(append(decode("previous.crt"), decode("tls.crt")...), decode("next.crt")...)
	desired := b64.EncodeToString(bundle)
	actual, _, _ := unstructured.NestedString(item, "clientConfig", "caBundle")
	if actual != desired {
		if data["trusted"] != "" {
			delete(data, "trusted")
			if err = persist(); err != nil {
				return err
			}
		}
		if err = unstructured.SetNestedField(item, desired, "clientConfig", "caBundle"); err != nil {
			return err
		}
		if err = unstructured.SetNestedSlice(policy.Object, entries, "webhooks"); err != nil {
			return err
		}
		_, err = hooks.Update(ctx, policy, m.UpdateOptions{})
		return err
	}
	stamp := func() string { return b64.EncodeToString([]byte(now.UTC().Format(time.RFC3339))) }
	if data["next.crt"] != "" {
		if data["trusted"] == "" {
			data["trusted"] = stamp()
			return persist()
		}
		t, err := time.Parse(time.RFC3339, string(decode("trusted")))
		if err != nil {
			return err
		}
		if now.Sub(t) < 2*time.Minute {
			return nil
		}
		if _, err = tls.X509KeyPair(decode("next.crt"), decode("next.key")); err != nil {
			return err
		}
		data["previous.crt"], data["switched"] = data["tls.crt"], stamp()
		data["tls.crt"], data["tls.key"] = data["next.crt"], data["next.key"]
		for _, k := range []string{"trusted", "next.crt", "next.key"} {
			delete(data, k)
		}
		return persist()
	}
	if data["previous.crt"] != "" {
		t, err := time.Parse(time.RFC3339, string(decode("switched")))
		if err != nil {
			return err
		}
		if now.Sub(t) >= 24*time.Hour {
			delete(data, "previous.crt")
			delete(data, "switched")
			return persist()
		}
	}
	return nil
}

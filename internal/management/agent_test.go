// SPDX-License-Identifier: Apache-2.0

package management

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestControlAuthentication(t *testing.T) {
	h := handler("pod-A", "secret")
	for _, c := range []struct {
		method, id, token, path string
		code                    int
	}{
		{"GET", "pod-A", "secret", "status", 403},
		{"POST", "pod-B", "secret", "status", 403},
		{"POST", "pod-A", "stale", "drain", 403},
		{"POST", "pod-A", "secret", "unrecognized", 404},
		{"POST", "pod-A", "secret", "reload/stale", 409},
	} {
		r := httptest.NewRequest(c.method, "/"+c.path, nil)
		r.Header.Set("Authorization", "Bearer "+c.token)
		r.Header.Set("X-Pod-UID", c.id)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Fatalf("%s: got %d want %d", c.path, w.Code, c.code)
		}
	}
}
func TestIndependentCredentials(t *testing.T) {
	a, err := Credentials()
	if err != nil {
		t.Fatal(err)
	}
	b, err := Credentials()
	if err != nil {
		t.Fatal(err)
	}
	if string(a["token"]) == string(b["token"]) {
		t.Fatal("token reused")
	}
	pair, err := tls.X509KeyPair(a["tls.crt"], a["tls.key"])
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for j, x := range []map[string][]byte{a, b} {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(x["tls.crt"]) {
			t.Fatal("invalid trust root")
		}
		_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "worker.pilot.internal"})
		if (err == nil) != (j == 0) {
			t.Fatal("wrong Worker trust boundary")
		}
	}
}
func TestShutdown(t *testing.T) {
	a, err := Credentials()
	if err != nil {
		t.Fatal(err)
	}
	d := t.TempDir()
	for k, v := range a {
		if err = os.WriteFile(filepath.Join(d, k), v, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, &http.Server{Addr: "127.0.0.1:0"}, d+"/tls.crt", d+"/tls.key") }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("management server blocked shutdown")
	}
}

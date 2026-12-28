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

func TestGenerationDirectory(t *testing.T) {
	t.Setenv("PILOT_SET_UID", "set")
	t.Setenv("PILOT_ORDINAL", "3")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "lost+found"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := verifyDirectory(dir, ""); err != nil {
		t.Fatal("empty volume rejected", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyDirectory(dir, ""); err == nil {
		t.Fatal("accepted unknown nonempty volume")
	}
	path := filepath.Join(dir, ".pilot-identity")
	if err := os.WriteFile(path, []byte(`{"PILOT_SET_UID":"set","PILOT_ORDINAL":"3","PILOT_POD_UID":"prior"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, writers := range []string{"", "prior-other", "other,wrong"} {
		if err := verifyDirectory(dir, writers); err == nil {
			t.Fatal("accepted old data for a new generation", writers)
		}
	}
	if err := verifyDirectory(dir, "prior,failed-attempt"); err != nil {
		t.Fatal("same generation retry rejected", err)
	}
	t.Setenv("PILOT_ORDINAL", "4")
	if err := verifyDirectory(dir, "prior"); err == nil {
		t.Fatal("accepted other ordinal")
	}
}

func TestRetryRequiresUninitializedGeneration(t *testing.T) {
	dir := t.TempDir()
	if err := verifyDirectory(dir, "previously-granted-pod"); err != errMissingIdentity {
		t.Fatal("empty directory with an earlier writer", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "lost+found"), 0700); err != nil {
		t.Fatal(err)
	}
	a := map[string]string{Generation: "generation", Writers: "first-attempt"}
	for _, init := range []string{"", "different-generation"} {
		a[Initializing] = init
		if err := verifyAttempt(dir, a); err != errMissingIdentity {
			t.Fatal("previously initialized directory accepted", err)
		}
	}
	a[Initializing] = "generation"
	if err := verifyAttempt(dir, a); err != nil {
		t.Fatal("retry after interrupted grant", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unknown"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyAttempt(dir, a); err == nil {
		t.Fatal("initialization accepted unknown data")
	}
	t.Setenv("PILOT_SET_UID", "set")
	t.Setenv("PILOT_ORDINAL", "0")
	if err := os.WriteFile(filepath.Join(dir, ".pilot-identity"), []byte(`{"PILOT_SET_UID":"set","PILOT_ORDINAL":"0","PILOT_POD_UID":"unknown"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyAttempt(dir, a); err == nil {
		t.Fatal("initialization bypassed identity check")
	}
	a[Writers] = "unknown"
	if err := verifyAttempt(dir, a); err != nil {
		t.Fatal("matching identity rejected", err)
	}
}

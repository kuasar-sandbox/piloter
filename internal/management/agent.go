// SPDX-License-Identifier: Apache-2.0

// Package management implements the private, per-Worker control channel.
package management

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const (
	Dir             = "/opt/pilot/auth/"
	Permit          = "pilot.kuasar-sandbox.io/authorized"
	Generation      = "pilot.kuasar-sandbox.io/data-generation"
	Writers         = "pilot.kuasar-sandbox.io/data-writers"
	Initializing    = "pilot.kuasar-sandbox.io/initializing-data"
	MissingIdentity = "pilot: missing identity on initialized data generation"
	Label           = "pilot.kuasar-sandbox.io/pod-uid"
	Areas           = "/opt/pilot/net/areas.json"
)

func Random() string { var key [32]byte; rand.Read(key[:]); return hex.EncodeToString(key[:]) }
func Credentials() (map[string][]byte, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(2, 0, 0), DNSNames: []string{"worker.pilot.internal"}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	if err != nil {
		return nil, err
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{"token": []byte(Random()), "tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), "tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})}, nil
}

// Authorize runs under the native data directory lock before systemd starts writers.
func Authorize(ctx context.Context) error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	cfg.Timeout = 10 * time.Second
	c, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ns, name, id, w := os.Getenv("PILOT_NAMESPACE"), os.Getenv("PILOT_POD_NAME"), os.Getenv("PILOT_POD_UID"), os.Getenv("PILOT_WORKER_UID")
	if name == "" || ns == "" || id == "" || w == "" {
		return errors.New("missing Kubernetes identity")
	}
	for {
		p, err := c.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			owner := metav1.GetControllerOf(p)
			if string(p.GetUID()) != id || p.GetDeletionTimestamp() != nil || owner == nil || owner.Kind != "Worker" || string(owner.UID) != w {
				return errors.New("stale Pod identity")
			}
			if p.GetAnnotations()[Permit] == id {
				if p.GetAnnotations()[Generation] == "" {
					// A pre-generation Pod has no writer annotation. Keep its
					// native identity checks only for the old, unsuffixed PVC.
					slot := "data-" + os.Getenv("PILOT_SET_UID") + "-" + os.Getenv("PILOT_ORDINAL")
					volumes, _, _ := unstructured.NestedSlice(p.Object, "spec", "volumes")
					for _, raw := range volumes {
						v, _ := raw.(map[string]any)
						claim, _, _ := unstructured.NestedString(v, "persistentVolumeClaim", "claimName")
						if v["name"] == "pilot-data" && claim == slot {
							return nil
						}
					}
					return errors.New("missing data generation")
				}
				err := verifyAttempt("/var/lib/node-infra", p.GetAnnotations())
				if errors.Is(err, errMissingIdentity) {
					// Give kubelet a precise failure to report. Rejection under
					// the directory lock does not depend on log visibility.
					if f, e := os.OpenFile("/dev/termination-log", os.O_WRONLY|os.O_TRUNC, 0); e == nil {
						_, _ = f.WriteString(MissingIdentity)
						_ = f.Close()
					}
				}
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

var errMissingIdentity = errors.New(MissingIdentity)

func verifyAttempt(dir string, annotations map[string]string) error {
	err := verifyDirectory(dir, annotations[Writers])
	// A grant can be interrupted before the native launcher publishes its
	// identity. Only the matching, explicitly initializing generation may
	// retry from an empty directory. Existing identities are still checked.
	if errors.Is(err, errMissingIdentity) && annotations[Generation] != "" && annotations[Initializing] == annotations[Generation] {
		return nil
	}
	return err
}

// The native launcher holds the directory lock for this entire check.
// A recycled volume may still carry a perfectly valid set UID and ordinal.
// Only Pod UIDs actually granted access in this generation can be writers.
func verifyDirectory(dir, writers string) error {
	identity := filepath.Join(dir, ".pilot-identity")
	info, err := os.Lstat(identity)
	if os.IsNotExist(err) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Name() != "lost+found" || !e.IsDir() {
				return errors.New("new data directory is not empty")
			}
		}
		if writers != "" {
			return errMissingIdentity
		}
		return nil
	}
	if err != nil {
		return err
	}
	if writers == "" || !info.Mode().IsRegular() || info.Size() > 16384 {
		return errors.New("unexpected data directory identity")
	}
	raw, err := os.ReadFile(identity)
	if err != nil {
		return err
	}
	var prior map[string]string
	if err = json.Unmarshal(raw, &prior); err != nil {
		return err
	}
	if prior["PILOT_SET_UID"] != os.Getenv("PILOT_SET_UID") || prior["PILOT_ORDINAL"] != os.Getenv("PILOT_ORDINAL") ||
		prior["PILOT_POD_UID"] == "" || !slices.Contains(strings.Split(writers, ","), prior["PILOT_POD_UID"]) {
		return errors.New("unexpected writer from another data generation")
	}
	return nil
}

type State struct {
	Phase     string `json:"phase"`
	Drained   bool   `json:"drained"`
	Sandboxes int    `json:"sandboxes"`
	Builds    int    `json:"builds"`
	Inflight  int    `json:"inflight"`
}

func (s State) Summary() string {
	return fmt.Sprintf("%s: sandboxes=%d builds=%d inflight=%d", s.Phase, s.Sandboxes, s.Builds, s.Inflight)
}
func (s State) Sealed() bool { return s.Phase == "sealed" && s.Drained }
func Client(ctx context.Context, ip string, id types.UID, key map[string][]byte, action string) (State, error) {
	roots := x509.NewCertPool()
	if net.ParseIP(ip) == nil || len(key["token"]) == 0 || !roots.AppendCertsFromPEM(key["tls.crt"]) {
		return State{}, errors.New("missing Worker endpoint or credentials")
	}
	t := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "worker.pilot.internal", MinVersion: tls.VersionTLS13}, DisableKeepAlives: true}
	client := http.Client{Timeout: 8 * time.Second, Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+net.JoinHostPort(ip, "9444")+"/"+action, nil)
	if err != nil {
		return State{}, err
	}
	req.Header.Set("Authorization", "Bearer "+string(key["token"]))
	req.Header.Set("X-Pod-UID", string(id))
	resp, err := client.Do(req)
	if err != nil {
		return State{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Pod-UID") != string(id) {
		return State{}, fmt.Errorf("management %s failed (%d)", action, resp.StatusCode)
	}
	var st State
	err = json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&st)
	return st, err
}
func handler(uid, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("X-Pod-UID") != uid || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.WriteHeader(403)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 7*time.Second)
		defer cancel()
		var result State
		switch action := strings.TrimPrefix(r.URL.Path, "/"); action {
		case "status", "drain", "seal", "resume":
			out, err := exec.CommandContext(ctx, "/opt/node-infra/bin/node-ctl", "maintenance", action).Output()
			if err != nil || json.Unmarshal(out, &result) != nil || result.Phase == "" {
				w.WriteHeader(503)
				return
			}
		case "health":
			if exec.CommandContext(ctx, "/usr/libexec/node-infra/node-infra-runtime", "health").Run() != nil {
				w.WriteHeader(503)
				return
			}
			result.Phase = "healthy"
		default:
			if !strings.HasPrefix(action, "reload/") {
				w.WriteHeader(404)
				return
			}
			data, err := os.ReadFile(Areas)
			if err != nil || !bytes.Equal([]byte(strings.TrimPrefix(action, "reload/")), []byte(Revision(data))) {
				w.WriteHeader(409)
				return
			}
			if exec.CommandContext(ctx, "/usr/libexec/node-infra/cri", "reload").Run() != nil {
				w.WriteHeader(503)
				return
			}
			latest, err := os.ReadFile(Areas)
			if err != nil || !bytes.Equal(data, latest) {
				w.WriteHeader(409)
				return
			}
			result.Phase = "applied"
		}
		w.Header().Set("X-Pod-UID", uid)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	})
}
func Serve(ctx context.Context) error {
	token, err := os.ReadFile(Dir + "token")
	if err != nil {
		return err
	}
	id, err := os.ReadFile("/opt/pilot/identity/pod")
	if err != nil {
		return err
	}
	if len(token) < 32 || len(id) == 0 {
		return errors.New("missing Worker identity")
	}
	s := http.Server{Addr: ":9444", Handler: handler(string(id), string(token)), ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 8192, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13}}
	return serve(ctx, &s, Dir+"tls.crt", Dir+"tls.key")
}

func serve(ctx context.Context, s *http.Server, cert, key string) error {
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	err := s.ListenAndServeTLS(cert, key)
	if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
		return nil
	}
	return err
}
func Revision(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:12]) }

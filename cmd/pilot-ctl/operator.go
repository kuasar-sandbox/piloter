// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/kuasar-sandbox/piloter/internal/controller"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	coord "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

const systemNamespace = "pilot-system"

type options struct {
	elect, rotate            bool
	metrics, addr, cert, key string
	interval                 time.Duration
}

func serveOperator(parent context.Context, c *controller.Controller, cfg *rest.Config, o options) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	out := make(chan error, 3)
	if o.rotate && (!o.elect || o.addr == "") {
		return fmt.Errorf("automatic rotation requires leader election and a webhook listener")
	}
	serve := func(addr string, mux *http.ServeMux, secure bool) error {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second}
		if secure {
			cert, err := tls.LoadX509KeyPair(o.cert, o.key)
			if err != nil {
				ln.Close()
				return err
			}
			var mu sync.Mutex
			// The kubelet swaps the Secret projection atomically. If a handshake
			// straddles the swap keep the last complete pair for this request.
			server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				mu.Lock()
				defer mu.Unlock()
				if pair, e := tls.LoadX509KeyPair(o.cert, o.key); e == nil {
					cert = pair
				} else {
					log.Printf("reload serving certificate: %v", e)
				}
				current := cert
				return &current, nil
			}}
		}
		go func() {
			<-ctx.Done()
			stop, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			_ = server.Shutdown(stop)
		}()
		go func() {
			if secure {
				out <- server.ServeTLS(ln, "", "")
			} else {
				out <- server.Serve(ln)
			}
		}()
		return nil
	}
	if o.addr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/validate", c.Validate)
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		if err := serve(o.addr, mux, true); err != nil {
			return err
		}
	}
	if o.metrics != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/metrics", c.Metrics)
		if err := serve(o.metrics, mux, false); err != nil {
			return err
		}
	}
	run := func(leader context.Context) {
		if o.rotate {
			// On first install wait for the matching, fail-closed webhook before
			// making any Worker writes. All replicas already serve validation.
			for {
				if err := rotateAdmission(leader, c.Client, time.Now()); err == nil {
					break
				} else {
					log.Printf("initial admission check: %v", err)
				}
				select {
				case <-leader.Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
			go func() {
				ticker := time.NewTicker(time.Minute)
				defer ticker.Stop()
				for {
					select {
					case <-leader.Done():
						return
					case now := <-ticker.C:
						if err := rotateAdmission(leader, c.Client, now); err != nil {
							log.Printf("rotate admission: %v", err)
						}
					}
				}
			}()
		}
		c.Leader.Store(true)
		defer c.Leader.Store(false)
		if err := c.Run(leader, o.interval); err != nil {
			out <- err
		}
	}
	if !o.elect {
		go run(ctx)
	} else {
		cl, err := coord.NewForConfig(cfg)
		if err != nil {
			return err
		}
		host, err := os.Hostname()
		if err != nil {
			return err
		}
		lock := &resourcelock.LeaseLock{LeaseMeta: m.ObjectMeta{Namespace: systemNamespace, Name: "pilot-operator"}, Client: cl, LockConfig: resourcelock.ResourceLockConfig{Identity: host + "-" + string(uuid.NewUUID())}}
		elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
			Lock: lock, LeaseDuration: 20 * time.Second, RenewDeadline: 12 * time.Second, RetryPeriod: 2 * time.Second,
			// Do not expire a lease early while termination requests may still be
			// in flight. An expired leader exits and is restarted by Kubernetes.
			ReleaseOnCancel: false, Callbacks: leaderelection.LeaderCallbacks{OnStartedLeading: run, OnStoppedLeading: func() {
				if ctx.Err() == nil {
					out <- fmt.Errorf("lost operator lease")
				}
			}},
		})
		if err != nil {
			return err
		}
		go elector.Run(ctx)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-out:
		return err
	}
}

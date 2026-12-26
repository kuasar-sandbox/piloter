// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kuasar-sandbox/piloter/internal/controller"
	"github.com/kuasar-sandbox/piloter/internal/management"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

var version = "dev"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}
func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: pilot-ctl operator | version")
	}
	switch args[0] {
	case "version", "--version":
		fmt.Println(version)
		return nil
	case "authorize":
		return management.Authorize(ctx)
	case "manage":
		return management.Serve(ctx)
	case "install":
		if len(args) != 2 {
			return fmt.Errorf("install destination required")
		}
		src, err := os.Open("/proc/self/exe")
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.OpenFile(args[1], os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
		if err != nil {
			return err
		}
		if _, err = io.Copy(dst, src); err != nil {
			dst.Close()
			return err
		}
		return dst.Close()
	case "operator":
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
	var c controller.Controller
	var conf, addr, cert, key, cpu, mem string
	var interval time.Duration
	fs := flag.NewFlagSet("operator", flag.ContinueOnError)
	fs.StringVar(&c.Namespace, "namespace", "", "managed namespace")
	fs.StringVar(&conf, "kubeconfig", "", "use in-cluster configuration by default")
	fs.StringVar(&c.OperatorUser, "operator-user", "system:serviceaccount:pilot-system:pilot-operator", "operator ServiceAccount username")
	fs.StringVar(&c.Defaults.Image, "worker-image", "", "default node-infra CRI image")
	fs.StringVar(&c.HelperImage, "helper-image", "", "pilot-ctl image used to install the startup and maintenance helper")
	fs.StringVar(&c.SiteConfig, "site-config", "", "default site ConfigMap")
	fs.StringVar(&c.SiteSecret, "site-secret", "", "default site Secret")
	fs.StringVar(&cpu, "reserve-cpu", "1", "system CPU budget per Worker")
	fs.StringVar(&mem, "reserve-memory", "4Gi", "system memory budget per Worker")
	fs.DurationVar(&interval, "interval", 5*time.Second, "resync interval")
	fs.StringVar(&addr, "webhook-address", "", "listen address for validation (requires TLS)")
	fs.StringVar(&cert, "tls-cert", "", "webhook certificate")
	fs.StringVar(&key, "tls-key", "", "webhook key")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if interval <= 0 {
		return fmt.Errorf("interval must be positive")
	}
	c.Defaults.Reserve = v.ResourceList{}
	for k, q := range map[v.ResourceName]string{v.ResourceCPU: cpu, v.ResourceMemory: mem} {
		n, err := resource.ParseQuantity(q)
		if err != nil || n.Sign() < 0 {
			return fmt.Errorf("invalid reserve %s", k)
		}
		c.Defaults.Reserve[k] = n
	}
	c.Defaults.Resources.Limits = v.ResourceList{v.ResourceCPU: resource.MustParse("8"), v.ResourceMemory: resource.MustParse("24Gi")}
	cfg, err := clientcmd.BuildConfigFromFlags("", conf)
	if err != nil {
		return err
	}
	cfg.QPS = 100
	cfg.Burst = 180
	cfg.Timeout = 20 * time.Second
	c.Client, err = dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	if addr == "" {
		return c.Run(ctx, interval)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/validate", c.Validate)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	server := http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second}
	out := make(chan error, 2)
	go func() { out <- server.ListenAndServeTLS(cert, key) }()
	go func() { out <- c.Run(ctx, interval) }()
	select {
	case <-ctx.Done():
		return server.Close()
	case err = <-out:
		return err
	}
}

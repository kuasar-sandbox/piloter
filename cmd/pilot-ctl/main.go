// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/google/go-containerregistry/pkg/name"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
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
		return fmt.Errorf("usage: pilot-ctl operator | worker | version")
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
	case "worker":
		return workerAction(ctx, args[1:])
	case "operator":
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
	var c controller.Controller
	var conf, compatible, cpu, mem string
	var o options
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
	fs.DurationVar(&o.interval, "interval", 5*time.Second, "resync interval")
	fs.StringVar(&o.addr, "webhook-address", "", "listen address for validation (requires TLS)")
	fs.StringVar(&o.cert, "tls-cert", "", "webhook certificate")
	fs.StringVar(&o.key, "tls-key", "", "webhook key")
	fs.StringVar(&compatible, "compatible-worker-images", "", "additional qualified node-infra digests separated by commas")
	fs.BoolVar(&o.elect, "leader-election", false, "coordinate using the pilot-system Lease")
	fs.BoolVar(&o.rotate, "rotate-admission", false, "rotate the installed pilot-admission-tls certificate")
	fs.StringVar(&o.metrics, "metrics-address", "", "listen address for Prometheus metrics")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if o.interval <= 0 {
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
	cfg.Wrap(c.WrapClient)
	cfg.QPS = 100
	cfg.Burst = 180
	cfg.Timeout = 20 * time.Second
	c.Client, err = dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	if compatible != "" {
		c.CompatibleImages = strings.Split(compatible, ",")
	}
	for _, pin := range append([]string{c.Defaults.Image, c.HelperImage}, c.CompatibleImages...) {
		if _, err := name.NewDigest(pin); err != nil {
			return fmt.Errorf("a pinned OCI manifest is required for %q: %w", pin, err)
		}
	}
	c.Events = true
	return serveOperator(ctx, &c, cfg, o)
}

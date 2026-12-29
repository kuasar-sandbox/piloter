// SPDX-License-Identifier: Apache-2.0

// worker-device-plugin publishes shared KVM and TUN access to the local kubelet.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/kuasar-sandbox/piloter/internal/deviceplugin"
)

func main() {
	slots := flag.Int("slots", 110, "shared KVM/TUN allocations (1..4096), normally set to the node's pod limit")
	check := flag.Bool("check", false, "probe host KVM and TUN once and exit without contacting kubelet")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if *check {
		if err := deviceplugin.Check(); err != nil {
			log.Fatal(err)
		}
		log.Print("KVM and TUN checks passed")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := deviceplugin.Run(ctx, *slots); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

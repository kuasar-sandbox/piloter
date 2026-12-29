// SPDX-License-Identifier: Apache-2.0

package deviceplugin

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	api "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

const endpoint = "kuasar-worker.sock"

// Run serves one registration per node, reconnecting after kubelet restarts.
func Run(ctx context.Context, slots int) error {
	return run(ctx, api.DevicePluginPath, slots, Check, 5*time.Second)
}

func run(ctx context.Context, dir string, slots int, probe func() error, interval time.Duration) error {
	if slots < 1 || slots > 4096 {
		return fmt.Errorf("slots must be between 1 and 4096")
	}
	// Keep a separate regular file locked throughout all reconnects. Kubelet
	// removes Unix sockets on startup. Two overlapping registrations for the
	// same resource can disconnect each other even on different sockets.
	lock, err := os.OpenFile(filepath.Join(dir, endpoint+".lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock Worker device plugin: %w", err)
	}
	for ctx.Err() == nil {
		p := &plugin{slots: slots, probe: probe, interval: interval, disconnected: make(chan struct{}, 1)}
		err := p.serve(ctx, dir)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("device plugin disconnected: %v; retrying", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	return ctx.Err()
}

func sameFile(path string, info os.FileInfo) bool {
	current, err := os.Lstat(path)
	return err == nil && os.SameFile(current, info)
}

func (p *plugin) serve(ctx context.Context, dir string) error {
	kubelet := filepath.Join(dir, filepath.Base(api.KubeletSocket))
	registry, err := os.Lstat(kubelet)
	if err != nil {
		return err
	}
	if registry.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s is not a Unix socket", kubelet)
	}

	path := filepath.Join(dir, endpoint)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to remove non-socket %s", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	defer listener.Close()
	own, err := os.Lstat(path)
	if err != nil {
		return err
	}
	defer func() {
		if sameFile(path, own) {
			os.Remove(path)
		}
	}()
	server := grpc.NewServer()
	api.RegisterDevicePluginServer(server, p)
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	defer server.Stop()
	if err := register(ctx, kubelet); err != nil {
		return err
	}
	log.Printf("registered %s", resourceName)

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-stopped:
			return err
		case <-p.disconnected:
			return fmt.Errorf("ListAndWatch ended")
		case <-ticker.C:
			if !sameFile(kubelet, registry) || !sameFile(path, own) {
				return fmt.Errorf("device plugin sockets changed")
			}
		}
	}
}

func register(ctx context.Context, kubelet string) error {
	conn, err := grpc.NewClient("unix://"+kubelet, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	timeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = api.NewRegistrationClient(conn).Register(timeout, &api.RegisterRequest{
		Version: api.Version, Endpoint: endpoint, ResourceName: resourceName,
	})
	return err
}

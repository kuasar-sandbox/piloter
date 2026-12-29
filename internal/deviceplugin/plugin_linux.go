// SPDX-License-Identifier: Apache-2.0

// Package deviceplugin advertises one shared KVM/TUN resource per Worker.
package deviceplugin

import (
	"context"
	"fmt"
	"log"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	api "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

const (
	resourceName = "kuasar-sandbox.io/worker"
	kvmPath      = "/dev/kvm"
	tunPath      = "/dev/net/tun"
)

// Check probes the actual device APIs without creating VMs or interfaces.
func Check() error {
	kvm, err := unix.Open(kvmPath, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", kvmPath, err)
	}
	defer unix.Close(kvm)
	const kvmGetAPIVersion = 0xae00 // KVM_GET_API_VERSION, linux/kvm.h
	version, err := unix.IoctlRetInt(kvm, kvmGetAPIVersion)
	if err != nil {
		return fmt.Errorf("KVM_GET_API_VERSION: %w", err)
	}
	if version != 12 {
		return fmt.Errorf("unsupported KVM API version %d", version)
	}

	tun, err := unix.Open(tunPath, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", tunPath, err)
	}
	defer unix.Close(tun)
	flags, err := unix.IoctlGetUint32(tun, unix.TUNGETFEATURES)
	if err != nil {
		return fmt.Errorf("TUNGETFEATURES: %w", err)
	}
	const required = unix.IFF_TUN | unix.IFF_TAP
	if flags&required != required {
		return fmt.Errorf("TUN/TAP support missing from feature mask %#x", flags)
	}
	return nil
}

type plugin struct {
	api.UnimplementedDevicePluginServer
	slots        int
	probe        func() error
	interval     time.Duration
	disconnected chan struct{}
}

func (*plugin) GetDevicePluginOptions(context.Context, *api.Empty) (*api.DevicePluginOptions, error) {
	return &api.DevicePluginOptions{}, nil
}

func deviceID(i int) string { return fmt.Sprintf("worker-%04d", i) }

func (p *plugin) ListAndWatch(_ *api.Empty, stream api.DevicePlugin_ListAndWatchServer) error {
	defer func() {
		select {
		case p.disconnected <- struct{}{}:
		default:
		}
	}()
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	var last string
	for {
		health := api.Healthy
		err := p.probe()
		if err != nil {
			health = api.Unhealthy
		}
		if health != last {
			if err != nil {
				log.Printf("shared devices unavailable: %v", err)
			} else {
				log.Printf("shared devices ready (%d slots)", p.slots)
			}
			list := &api.ListAndWatchResponse{}
			for i := 0; i < p.slots; i++ {
				list.Devices = append(list.Devices, &api.Device{ID: deviceID(i), Health: health})
			}
			if err := stream.Send(list); err != nil {
				return err
			}
			last = health
		}
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-ticker.C:
		}
	}
}

// Kubelet owns allocation state and may replay Allocate for an existing ID.
func (p *plugin) Allocate(_ context.Context, req *api.AllocateRequest) (*api.AllocateResponse, error) {
	if len(req.GetContainerRequests()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "empty device allocation")
	}
	seen := map[string]bool{}
	rsp := &api.AllocateResponse{}
	for _, c := range req.ContainerRequests {
		ids := c.GetDevicesIds()
		if len(ids) != 1 {
			return nil, status.Error(codes.InvalidArgument, "request one shared Worker device per container")
		}
		id := ids[0]
		var slot int
		if _, err := fmt.Sscanf(id, "worker-%04d", &slot); err != nil || slot < 0 || slot >= p.slots || deviceID(slot) != id || seen[id] {
			return nil, status.Error(codes.InvalidArgument, "invalid or duplicate Worker device ID")
		}
		seen[id] = true
		rsp.ContainerResponses = append(rsp.ContainerResponses, &api.ContainerAllocateResponse{
			Devices: []*api.DeviceSpec{
				{HostPath: kvmPath, ContainerPath: kvmPath, Permissions: "rw"},
				{HostPath: tunPath, ContainerPath: tunPath, Permissions: "rw"},
			},
		})
	}
	if err := p.probe(); err != nil {
		return nil, status.Errorf(codes.Unavailable, "shared devices unavailable: %v", err)
	}
	return rsp, nil
}

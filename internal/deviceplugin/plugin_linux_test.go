// SPDX-License-Identifier: Apache-2.0

package deviceplugin

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	api "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func request(ids ...string) *api.AllocateRequest {
	req := &api.AllocateRequest{}
	for _, id := range ids {
		req.ContainerRequests = append(req.ContainerRequests, &api.ContainerAllocateRequest{DevicesIds: []string{id}})
	}
	return req
}

func TestAllocate(t *testing.T) {
	p := &plugin{slots: 2, probe: func() error { return nil }}
	valid := request("worker-0000", "worker-0001")
	for i := 0; i < 2; i++ {
		res, err := p.Allocate(t.Context(), valid)
		if err != nil || len(res.ContainerResponses) != 2 {
			t.Fatalf("Allocate = %v, %v", res, err)
		}
		for _, c := range res.ContainerResponses {
			want := &api.ContainerAllocateResponse{Devices: []*api.DeviceSpec{
				{HostPath: "/dev/kvm", ContainerPath: "/dev/kvm", Permissions: "rw"},
				{HostPath: "/dev/net/tun", ContainerPath: "/dev/net/tun", Permissions: "rw"},
			}}
			if !reflect.DeepEqual(c, want) {
				t.Fatalf("unexpected container edits %v", c)
			}
		}
	}
	for _, req := range []*api.AllocateRequest{
		nil, request(), request(""), request("worker-1"), request("worker-0002"), request("worker-0000junk"),
		request("worker-0000", "worker-0000"), request("worker-0001", "worker-0002"),
		{ContainerRequests: []*api.ContainerAllocateRequest{nil}},
		{ContainerRequests: []*api.ContainerAllocateRequest{{DevicesIds: []string{"worker-0000", "worker-0001"}}}},
	} {
		if res, err := p.Allocate(t.Context(), req); res != nil || status.Code(err) != codes.InvalidArgument {
			t.Fatalf("Allocate(%v) = %v, %v", req, res, err)
		}
	}
	p.probe = func() error { return errors.New("TUN offline") }
	if res, err := p.Allocate(t.Context(), valid); res != nil || status.Code(err) != codes.Unavailable {
		t.Fatalf("failed probe: %v, %v", res, err)
	}
}

type registry struct {
	api.UnimplementedRegistrationServer
	requests chan *api.RegisterRequest
}

func (r *registry) Register(ctx context.Context, req *api.RegisterRequest) (*api.Empty, error) {
	select {
	case r.requests <- req:
		return &api.Empty{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *registry) start(t *testing.T, dir string) *grpc.Server {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(dir, "kubelet.sock"))
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	api.RegisterRegistrationServer(s, r)
	go s.Serve(listener)
	t.Cleanup(s.Stop)
	return s
}

func (r *registry) watch(t *testing.T, ctx context.Context, dir string) api.DevicePlugin_ListAndWatchClient {
	t.Helper()
	select {
	case req := <-r.requests:
		if req.ResourceName != "kuasar-sandbox.io/worker" || req.Endpoint != endpoint || req.Version != api.Version {
			t.Fatal(req)
		}
	case <-ctx.Done():
		t.Fatal("registration timeout")
	}
	conn, err := grpc.NewClient("unix://"+filepath.Join(dir, endpoint), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	client := api.NewDevicePluginClient(conn)
	options, err := client.GetDevicePluginOptions(ctx, &api.Empty{})
	if err != nil || options.PreStartRequired || options.GetPreferredAllocationAvailable {
		t.Fatalf("options = %v, %v", options, err)
	}
	stream, err := client.ListAndWatch(ctx, &api.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

func expect(t *testing.T, stream api.DevicePlugin_ListAndWatchClient, health string) {
	t.Helper()
	got, err := stream.Recv()
	if err != nil || len(got.Devices) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
	for i, id := range []string{"worker-0000", "worker-0001"} {
		if d := got.Devices[i]; d.ID != id || d.Health != health {
			t.Fatalf("device = %v, want %s %s", d, id, health)
		}
	}
}

func TestHealthAndRegistration(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r := &registry{requests: make(chan *api.RegisterRequest, 1)}
	server := r.start(t, dir)
	var down atomic.Bool
	probe := func() error {
		if down.Load() {
			return errors.New("KVM offline")
		}
		return nil
	}
	result := make(chan error, 1)
	go func() { result <- run(ctx, dir, 2, probe, 10*time.Millisecond) }()
	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	stream := r.watch(t, watchCtx, dir)
	expect(t, stream, api.Healthy)

	if err := run(ctx, dir, 2, probe, 10*time.Millisecond); err == nil || ctx.Err() != nil {
		t.Fatalf("second process did not fail immediately: %v", err)
	}
	down.Store(true)
	expect(t, stream, api.Unhealthy)
	down.Store(false)
	expect(t, stream, api.Healthy)
	// A lost ListAndWatch stream alone must trigger a new registration.
	stop()
	expect(t, r.watch(t, ctx, dir), api.Healthy)
	// On restart kubelet deletes the plugin socket and rebinds kubelet.sock.
	server.Stop()
	path := filepath.Join(dir, endpoint)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	r.start(t, dir)
	expect(t, r.watch(t, ctx, dir), api.Healthy)
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("plugin did not stop")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("socket left behind: %v", err)
	}
}

func TestInvalidCapacityAndEndpoint(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []int{0, -1, 4097} {
		if err := run(t.Context(), dir, n, nil, time.Second); err == nil {
			t.Fatalf("accepted %d", n)
		}
	}
	r := &registry{}
	r.start(t, dir)
	path := filepath.Join(dir, endpoint)
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := (&plugin{}).serve(t.Context(), dir); err == nil {
		t.Fatal("overwrote non-socket endpoint")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "keep" {
		t.Fatal("deleted non-socket endpoint")
	}
}

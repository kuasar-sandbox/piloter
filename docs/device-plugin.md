# Worker device plugin

Install this optional host service on trusted Linux KVM nodes before selecting
the managed Worker profile. The service runs independently of the Operator and
the Worker containers. Existing privileged deployments can continue without it.
No custom runtime handler, CDI configuration or Kubernetes credentials are
required.

## Install and check one node

Use the binary built for the node's architecture from the reviewed Piloter
source or matching node package. For a source build, run the following from
the repository root on Linux.

```sh
CGO_ENABLED=0 go build -trimpath -o bin/worker-device-plugin ./cmd/worker-device-plugin
sudo install -m 0755 bin/worker-device-plugin /usr/local/bin/worker-device-plugin
sudo /usr/local/bin/worker-device-plugin --check
sudo install -m 0644 config/node/worker-device-plugin.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now worker-device-plugin.service
sudo journalctl -u worker-device-plugin.service -n 20
```

Load KVM and TUN first. The check opens both devices for read/write and verifies
KVM API version 12 and TUN/TAP feature support. It exits without registering.
The service runs as host root with an empty capability bounding set, read/write
device access to KVM and TUN, and a writable kubelet device-plugin directory.
Only trusted node administrators should have access to this directory.

Confirm kubelet has registered the resource. A running systemd unit alone does
not prove that registration or device probes succeeded.

```sh
kubectl get node "$NODE" -o jsonpath='{.status.capacity.kuasar-sandbox\.io/worker}{" "}{.status.allocatable.kuasar-sandbox\.io/worker}{"\n"}'
```

Complete the managed node profile installation and real sandbox qualification
before admitting production workloads. Device probes do not exercise the
container's seccomp policy, Worker services, networking or VM restore.

## Allocation and capacity

Only the Worker container requests one `kuasar-sandbox.io/worker`. Kubelet
assigns a logical ID and the plugin returns read/write device mappings for
`/dev/kvm` and `/dev/net/tun`. The IDs share both devices. A new Pod can receive
a different ID without changing its Worker revision or data identity.

Restrict use of the resource at admission to approved workloads. The device
allocation RPC receives IDs and cannot authenticate a Pod's identity. Resource
quota limits consumption but does not authorize access.

Set the number of IDs high enough for recovery. The default is 110, intended
for one allocation per Pod on a node with a 110 Pod limit. For another limit,
set `WORKER_DEVICE_SLOTS` in `/etc/default/worker-device-plugin` to an integer
from 1 to 4096 and restart the service. The command-line equivalent is
`--slots=N`. IDs start at `worker-0000` and keep their numbering as capacity
grows. Before shrinking, prevent new allocations and verify through the
kubelet PodResources API that no ID being removed is still assigned.

Node allocatable reports healthy capacity, including assigned IDs. When all
IDs are in use, an incoming Pod waits. A small pool shared with competing
consumers can strand a local-volume Worker during recovery. If the namespace
limits `requests.kuasar-sandbox.io/worker`, leave quota for the replacement
Pod dry-run while the old Pod is still present.

## Outages and upgrades

The plugin checks both devices every five seconds and again on allocation.
A failed periodic check marks the entire pool unhealthy. Existing Workers
must be assessed individually. Device loss does not grant retirement or data
deletion authority. If devices were missing when systemd applied its device
allowlist, load the drivers and restart the service.

Run a single provider for this resource. The binary holds a local lock in
`/var/lib/kubelet/device-plugins` and re-registers after the kubelet restarts
or the watch ends. Do not remove its lock file, kubelet checkpoints or socket
files during operation.

Upgrade one node at a time. Pause new placements, stop the service, install
the replacement and start it. Check registration, health, assigned IDs and
a real sandbox command, pause, restore and deletion before resuming rollout.
For rollback repeat with the previous compatible binary and slot count.
An outage can interrupt new placements without disturbing existing containers.
Do not uninstall the service while any Worker may still require it on restart.

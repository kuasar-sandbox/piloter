# Validation scope

## Current branch

Use `make test` for unit tests and `hack/envtest.sh` for five isolated API server suites. These cover the lifecycle, concurrent update and rollback requests, native dry-run rejection, admission outage and Lease takeover. Set `PILOT_SCALE_WORKERS=100` for a 100-Pending-Worker test. The test measures Kubernetes object handling. It does not measure simultaneous guest capacity. The main repository pairs the unchanged native Worker archive with one Pilot source revision. Each new pair requires its own acceptance run.

The `retirement` suite exercises manual actions, rollback across the first-permit boundary and retained data. Run it independently with `PILOT_SUITE=retirement test/setup.sh ./bin/pilot-ctl`. Real filesystem locks, live storage release, CSI reclaim, native workloads and externally routed traffic require separate cluster validation.

## Historical RC.1 results

**The following observations apply to RC.1 only.** The current lifecycle retires removed ordinals and creates fresh storage on re-expansion. Use maintenance to resume on the original generation.

Target Linux amd64, K3s 1.34.3, containerd 2.1.5, cgroup v2, KVM, bridge CNI and independent local filesystem volumes with WaitForFirstConsumer. The optional Gateway uses Gateway API v1.7.0 and Traefik v3.8.3. Image digests are recorded in [the RC.1 image list](https://github.com/kuasar-sandbox/piloter/blob/v0.1.0-rc.1/config/images.env).

The Worker archive overlays the v0.4.0 node-infra release with the CRI support from [kuasar-sandbox#635](https://github.com/kuasar-sandbox/kuasar-sandbox/pull/635) and maintenance support from [orchestrator#689](https://github.com/kuasar-sandbox/orchestrator/pull/689). See [the original RC.1 assembly tool](https://github.com/kuasar-sandbox/piloter/blob/v0.1.0-rc.1/hack/build-worker.py) for exact source and base archive pins.

| Test | Environment | Scope |
| --- | --- | --- |
| `make test` | Go, local | Race detector, rendering, management authentication, lifecycle |
| `hack/envtest.sh` | Real kube-apiserver 1.34.1, etcd, operator and admission | Simulated kubelet, storage and Gateway statuses. Includes stale Pod identity, missing exit evidence, retained keys and claims, stale endpoints, partial rollout, maintenance, scale and deletion |
| `PILOT_SCALE_WORKERS=40` | Isolated API server | 40 Pending Pods, 80 Services, 414 bytes of WorkerSet status |
| `test/sandbox.py` | K3s and KVM | Create, command streaming, file I/O, pause, resume and kill |
| `test/native_builder.py` | K3s and local registry | Native image, sandbox and snapshot builds with retained artifacts |

This is a release candidate. The control-plane tests inject states that are unsafe to provoke in a shared cluster. They do not certify an arbitrary CSI driver, physical host fencing, external DNS provider or another CNI. See [the joint acceptance checklist](https://github.com/kuasar-sandbox/kuasar-sandbox/issues/622).

### Joint test record

The acceptance run used an isolated Kubernetes VM with nested KVM. The system container used systemd as PID 1. Both colocated Workers read back CPU quota 400000/100000 and memory.max 8589934592. Neither the operator nor its installation needed permission to launch Kubernetes Jobs.

| Exercise | Observation |
| --- | --- |
| Scale and maintenance | The 1→2→1→2 cycle kept the lower Pod UID and restored the higher ordinal with the original PVC and key UIDs. A live command finished while draining the lower ordinal. Its neighbor completed a full SDK lifecycle. |
| Routing | Headless Services and ordinary Services translating 8080 to 3000/3001 both served traffic. The client resolved names to the actual Gateway ClusterIP with TLS verification. Text and binary WebSocket frames traversed the proxy. Removing the API route returned HTTP 400 from the wildcard backend for an API request. |
| Shared uplink | Two Workers used VNI 7. Both guests timed out with routes disabled. Both reached the test registry with HTTP 200 after a live policy change, without Pod replacement. An invalid reload stopped local egress. Correcting the policy restored it. |
| Failure | After an isolated forced exit (137), kubelet recorded termination and the old cgroup, network namespace and veth were released. The Worker recovered on the retained volume. A missing exit record and Node loss were tested separately with simulated status. |
| Builder | An unavailable registry caused a stage A error. A reachable registry allowed image, sandbox and snapshot builds. Deleting the registrations and confirming 404 still allowed launch from complete IDs. A failing RUN instruction also reached an error state. |
| Compatibility | Docker 29.1.3 and rootful Podman 4.9.3 exercised quickstart and guest execution before and after stop/start on retained data. Only the Kubernetes path uses Pilot. |

These tests include an upgrade from development builds to the candidate. The last controller correction invalidates stale GatewayReady and EgressReady conditions when a Pod stops. For local bundles, each Worker needs its own available copy. The test used local volumes and a private registry, not an external production storage service. Small pools can transiently reject new work during native pressure relief. See [operational details](operations_zh.md).

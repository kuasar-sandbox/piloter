# Release candidate validation

Target Linux amd64, K3s 1.34.3, containerd 2.1.5, cgroup v2, KVM, bridge CNI and independent local filesystem volumes with WaitForFirstConsumer. The optional Gateway uses Gateway API v1.7.0 and Traefik v3.8.3. Image digests are recorded in [images.env](../config/images.env).

The Worker archive overlays the v0.4.0 node-infra release with the CRI support from [kuasar-sandbox#635](https://github.com/kuasar-sandbox/kuasar-sandbox/pull/635) and maintenance support from [orchestrator#689](https://github.com/kuasar-sandbox/orchestrator/pull/689). See [the assembly tool](../hack/build-worker.py) for exact source and base archive pins.

| Test | Environment | Scope |
| --- | --- | --- |
| `make test` | Go, local | Race detector, rendering, management authentication, lifecycle |
| `hack/envtest.sh` | Real kube-apiserver 1.34.1, etcd, operator and admission | Simulated kubelet, storage and Gateway statuses. Includes stale Pod identity, missing exit evidence, retained keys and claims, stale endpoints, partial rollout, maintenance, scale and deletion |
| `PILOT_SCALE_WORKERS=40` | Isolated API server | 40 Pending Pods, 80 Services, 414 bytes of WorkerSet status |
| `test/sandbox.py` | K3s and KVM | Create, command streaming, file I/O, pause, resume and kill |
| `test/native_builder.py` | K3s and local registry | Native image, sandbox and snapshot builds with retained artifacts |

This is a release candidate. The control-plane tests inject states that are unsafe to provoke in a shared cluster. They do not certify an arbitrary CSI driver, physical host fencing, external DNS provider or another CNI. See [the joint acceptance checklist](https://github.com/kuasar-sandbox/kuasar-sandbox/issues/622).

# Piloter

Deploy independent [Kuasar Sandbox](https://github.com/kuasar-sandbox/kuasar-sandbox) Workers on Kubernetes. Each Worker runs the native standalone control plane, Proxy and KVM data plane in one system container. A WorkerSet can place multiple Workers on one Kubernetes node. Sandboxes, builds and snapshots stay in the native APIs.

[中文部署和运维指南](docs/operations_zh.md) · [Design and acceptance criteria](https://github.com/kuasar-sandbox/kuasar-sandbox/issues/622) · [Releases](https://github.com/kuasar-sandbox/piloter/releases)

## Install a paired candidate

Use a disposable **trusted Linux amd64** cluster with KVM, cgroup v2, containerd, CNI, a filesystem StorageClass and permission to run privileged Pods. The sample allocates 4 CPUs and 8 GiB per Worker. The operator manages one dedicated namespace. Only trusted cluster operators should be able to write the resources there. The Worker image in a regular v0.4.0 release lacks the CRI startup and maintenance changes required here.

Use one candidate directory produced by the [main repository packaging tool](https://github.com/kuasar-sandbox/kuasar-sandbox/blob/main/release/kubernetes.py). It contains the deployment archive, both OCI files, `compatibility.json` and `SHA256SUMS`. The installation archive supplies the matching `config/images.env`. The older RC.1 assets remain specific to that release. Check the files before importing the two images on **every eligible node**. The commands below use K3s. Use `ctr -n k8s.io` in place of `k3s ctr` with standalone containerd.

```sh
sha256sum -c SHA256SUMS
tar xzf piloter-linux-amd64.tar.gz
cd piloter
sudo sh config/import.sh ..
. ./config/images.env
export PILOT_IMAGE WORKER_IMAGE
config/install.sh
kubectl -n research create configmap pilot-site --from-file=examples/site
kubectl -n research apply -f examples/worker-set.yaml
kubectl -n research wait --for=condition=Ready workerset/lab --timeout=5m
kubectl -n research get worker,pod,svc
```

For a complete two-Worker installation, follow the [quick start](docs/quickstart.md) instead of applying the example manually. On an existing installation, the same tool accepts `--existing lab-0` and a private seed directory.

The site example stores local bundles on each Worker's data volume. A new Worker has no user credentials or templates. [Register a credential pair and supply a template](docs/operations_zh.md#业务验证) before creating a sandbox. To exercise the API and Proxy from a workstation, run `kubectl -n research port-forward pod/lab-0 3000:3000 3001:3001`. In another terminal with `E2B_API_KEY` and the complete `TEMPLATE_ID` set, run the following.

```sh
python3 -m pip install 'e2b==2.25.1'
export E2B_API_URL=http://localhost:3000 E2B_SANDBOX_URL=http://localhost:3001
python3 test/sandbox.py
```

The test creates and deletes a disposable sandbox. Set `SANDBOX_USER=root` for minimal root-only templates. [Gateway API](examples/gateway-install/README.md) and [local egress](docs/operations_zh.md#出站与构建) are optional. Use the native Builder for image preparation. The operator has no Job permissions.

## Update and observe

Pilot validates embedded Kubernetes fields, the site storage and socket contract, and each ordinal's generated endpoints. Before dispatching a new Pod revision, it issues API server dry-runs for that ordinal. Allow quota headroom for the extra Pod evaluated in dry-run. An `InvalidSpec` or `Blocked` group condition identifies a rejected change. Image availability, actual volume attachment and node capacity require live checks. Specify a qualified manifest digest for private registries. The installer retains previous pins across upgrades. Explicitly approved additional images go in `COMPATIBLE_WORKER_IMAGES` as comma-separated, fully qualified digest references.

Rollouts include automatic renewal of the per-Pod credentials during their final 30 days. A new revision or rollback reuses the active ordinal until both Service backends are available. Back up the original site inputs and database key before changes. A ControllerRevision stores references and digests. To revert, restore the exact prior site files, helper and Worker digest. Changes to generated Conductor settings can trigger a rolling replacement.

### Upgrade from RC.1

1. Schedule a maintenance window, [rehearse recovery](docs/recovery.md) and retain the original site files, claims, keys, bindings and image references. Verify the new candidate and import both images on every eligible node.
2. In the new installation directory, source `config/images.env`, export `PILOT_IMAGE` and `WORKER_IMAGE`, then run `HELPER_IMAGE="$PILOT_IMAGE" config/install.sh` with the original `PILOT_NAMESPACE`. This explicitly selects the matching in-Pod helper. The installer otherwise retains the previous helper.
3. Set `spec.image` on each existing WorkerSet to the new `WORKER_IMAGE`. If the template specifies the worker container image, update that field in the same edit. Updating only the operator leaves the old Worker digest pinned, including after Pod replacement. The RC.1 image lacks the new CRI startup and egress recovery behavior.
4. Check that the WorkerSet has observed the new generation, all Workers are available and the current and update revisions match. Inspect the `worker` and `pilot-install` images in every Pod against the new digest pair. For local egress, also check `EgressReady` and the applied Area revision before testing traffic.

| Signal | What it verifies |
| --- | --- |
| Worker Ready | Local native service health and authenticated management |
| Worker Available | Current Pod UID and IP at both Service backends |
| GatewayReady and EgressReady | Route acceptance and applied policy when configured |
| WorkerSet Ready | All requested Workers have reached the target revision with ready backends |
| RecoveryBlocked | Check the previous execution, node and storage identities before recovery |

Two admission replicas share a Lease for reconciliation. The leader publishes both trust anchors before switching the serving key, then retains the old certificate for 24 hours. Inspect `kubectl -n pilot-system get lease pilot-operator`, Events in the managed namespace and the per-Pod Prometheus endpoint on port 9090. Scrape both endpoints of `pilot-metrics`. Check the leader's `pilot_last_sync_timestamp_seconds`, `pilot_set_errors_total` and `pilot_worker_condition`. Keep this port private. If both validators fail, Pilot operations, evictions and Pod creation with PVCs in the managed namespace fail closed.

## Operations

```sh
kubectl -n research scale workerset/lab --replicas=2
kubectl -n research annotate worker/lab-0 pilot.kuasar-sandbox.io/maintenance=true
kubectl -n research get worker/lab-0 -o yaml
# Once maintenance is complete, restore the same ordinal.
kubectl -n research annotate worker/lab-0 pilot.kuasar-sandbox.io/maintenance-
```

Allow active jobs and sandboxes to drain. A Pod's disappearance is insufficient evidence to release its volume. For `RecoveryBlocked` check the original execution, kubelet records and storage attachment before intervening. Use the [offline backup and recovery rehearsal](docs/recovery.md) before planned changes. Scaling down retains the claim, key and binding record. Deleting and recreating a WorkerSet allocates a new identity.

## Develop

With Go 1.25 or newer, run `make build` and `make test`. On Linux amd64, `hack/envtest.sh` fetches checksum-pinned Kubernetes test binaries and the HTTPRoute CRD. See [test coverage](test/README.md) and the [validation matrix](docs/validation.md). `make image` builds the operator and its in-Pod helper from one binary. The operator does not run a node daemon or relay sandbox traffic.

Contributions are licensed under [Apache-2.0](LICENSE). Discuss changes to public APIs, storage ownership or lifecycle semantics in an issue before opening an implementation PR. Include focused tests and state what was exercised on real infrastructure.

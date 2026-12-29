# Piloter

Deploy independent [Kuasar Sandbox](https://github.com/kuasar-sandbox/kuasar-sandbox) Workers on Kubernetes. Each Worker runs the native standalone control plane, Proxy and KVM data plane in one system container. A WorkerSet can place multiple Workers on one Kubernetes node. Sandboxes, builds and snapshots stay in the native APIs.

[中文部署和运维指南](docs/operations_zh.md) · [WorkerSet lifecycle proposal](https://github.com/kuasar-sandbox/piloter/issues/3) · [Releases](https://github.com/kuasar-sandbox/piloter/releases)

For an opt-in KVM Worker with explicit device allocation, a versioned host profile and a workload check before publication, see [Managed KVM Workers](docs/managed-workers.md). Build its host package separately with `make node-bundle`. Existing installations keep their current runtime defaults.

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

Each stable Worker implements one immutable ControllerRevision. The revision references immutable Secrets for the rendered inputs and site files. Pilot evaluates all affected ordinals before dispatch, then advances one Worker at a time. Inspect `status.activeWorker` on the WorkerSet and `status.update` on that Worker for the resource actions, source, target, operation ID and phase. A successful dry-run checks admission and quota. Leave room for an extra Pod, runtime Secret and replacement claim. Verify image availability, eligible node capacity, storage and business dependencies separately.

| Change | Action |
| --- | --- |
| Existing egress policy or supported endpoint metadata | New revision, keep the Pod, verify the actual reload or endpoint change |
| Resources, native configuration, scheduling, egress enablement or changes to endpoint specs | Drain and replace the Pod on its original data generation |
| Per-Pod management credentials due within 30 days | Drain and renew under the same revision |
| Worker image digest or volume claim template | Manual retirement, fresh claim, database key and binding, then manual bootstrap |
| Scale down | Retire each removed Worker manually, highest ordinal first |

Use digest references for private images. The installer pins the operator, helper and default Worker. It retains previously approved Worker digests and accepts additional verified references in `COMPATIBLE_WORKER_IMAGES`. Approval covers the native startup and maintenance protocol. Every change to the Worker digest still requires a fresh data generation. Pin sidecar, init container and image volume references by digest. Custom Pod template ConfigMaps and Secrets must exist, be immutable and keep their UIDs. Use new names for replacements. Additional persistent volumes and unversioned projections cannot be isolated across generations and are rejected. Site inputs can change because Pilot snapshots their effective files.

### Upgrade an existing installation

1. Freeze changes and finish or cancel outstanding operations using the original controller. Recover any needed legacy scaled-down Workers and [rehearse backups](docs/recovery.md) before migration. Keep the existing inputs, pins, keys, claims and binding records.
2. Verify the paired candidate and import its images on every eligible node. Run `config/install.sh` from the new archive with the original managed namespace. The helper must have the operator's digest, including when mirrored. Verify the new CRDs, deployment and validating webhook before accepting writes. Existing sets retain their frozen defaults. Installation alone does not select a new Worker image for them.
3. Check the source Pod, image, revision and generation on every Worker. A verified legacy binding keeps its original name. Missing execution evidence or conflicting legacy storage requires manual investigation. Once new generation records exist, keep a controller capable of reading them.
4. To adopt a newer startup helper, set `spec.helperImage` to the exact installed `--helper-image` reference. Existing sets retain their previous helper until selected. A changed helper creates a new revision and ordinarily drains each Worker on its existing data generation. Until the entire group converges, removing this field and reverting any other changes requests rollback to the last confirmed revision. After convergence, clearing this field keeps the newly confirmed helper. Verify the actual `pilot-install` image and wait for every Worker to converge before changing the Worker image. [Check data recovery requirements](docs/recovery.md#data-initialization).
5. Set `spec.image` to the approved new Worker digest. Update any explicit worker image in the template in the same edit. Use the [retirement procedure](#retirement-and-bootstrap) for each ordinal. Check the actual images, matching current and target revisions, backend health and configured routes and egress before resuming normal deployment.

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
kubectl -n research annotate worker/lab-0 pilot.kuasar-sandbox.io/maintenance=true
kubectl -n research get worker/lab-0 -o yaml
# Once maintenance is complete, restore the same ordinal.
kubectl -n research annotate worker/lab-0 pilot.kuasar-sandbox.io/maintenance-
```

**Drain** closes admission and waits for active jobs and sandboxes. It keeps local business state for recovery on the same generation. Ordinary drains start automatically. With `spec.updateStrategy.drainPolicy: Manual`, issue the drain command below in `WaitingForDrain`. For temporary downtime use maintenance and wait for the Worker's Ready condition reason to become `Maintenance` before offline access. See [backup and recovery](docs/recovery.md).

### Retirement and bootstrap

**Retirement** permanently removes a generation from service. A replica decrease or a new image requests retirement. A human must initiate and confirm it for each previously authorized Worker. Run `pilot-ctl` from the matching build with the same Kubernetes context. Inspect the operation first.

```sh
worker=$(kubectl -n research get workerset lab -o jsonpath='{.status.activeWorker}')
kubectl -n research get worker "$worker" -o yaml
op=$(kubectl -n research get worker "$worker" -o jsonpath='{.status.update.operationID}')
```

In `WaitingForRetirement` (or `WaitingForDrain` for manual ordinary drains), start the drain for this operation.

```sh
pilot-ctl worker drain "$worker" -n research --operation "$op"
```

For retirement, wait for `Drained`. Account for paused sandboxes, checkpoints, outstanding results and local artifacts. Finish exports and verify they are usable independently. In `Drained`, request sealing and review the resulting `Sealed` execution and generation before confirming by typing the operation ID. A Worker already sealed for maintenance can go directly to confirmation.

```sh
pilot-ctl worker retire "$worker" -n research --operation "$op"
```

Pilot withdraws traffic, verifies termination and detachment, and retains the PVC, key, binding and receipts. It never deletes a PV. For a replacement, the first startup permit commits the new generation, even before readiness. In `WaitingForBootstrap`, supply independently authorized credentials and templates, exercise the new Pod directly and confirm only after successful checks. The [quick start](docs/quickstart.md) supports this test without publishing the Worker.

```sh
pilot-ctl worker bootstrap "$worker" -n research --operation "$op"
```

For **rollback**, restore the source configuration and exact digest. Pilot can resume the source generation only after proving the replacement never received a permit and is no longer using storage. Once a permit was issued, repair that generation first. Returning to a different digest requires another retirement and a third, fresh generation. Resolve `RecoveryBlocked` using original node, container, binding and attachment evidence. Never bypass finalizers or manually remount a retired claim.

For **uninstall**, scale separately to zero and finish each retirement. Re-expansion creates new Workers and empty generations. Before deleting the empty WorkerSet, archive all required inputs and evidence and verify zero actual replicas, no active operation and removal of owned runtime resources. Orphan deletion and changes to a deleting set's spec are rejected. Delete the validating webhook and operator only after the sets are gone. Protect retained resources from namespace deletion.

Before upgrading the operator, freeze changes and complete any ongoing deletions under the installed version. The installer stops before changing CRDs if a WorkerSet is being deleted. Historical deletions may lack the revision inputs and retirement confirmations needed for safe adoption.

## Develop

With Go 1.25 or newer, run `make build` and `make test`. On Linux amd64, `hack/envtest.sh` fetches checksum-pinned Kubernetes test binaries and the HTTPRoute CRD. See [test coverage](test/README.md) and the [validation matrix](docs/validation.md). `make image` builds the operator and its in-Pod helper from one binary. The operator does not run a node daemon or relay sandbox traffic.

Contributions are licensed under [Apache-2.0](LICENSE). Discuss changes to public APIs, storage ownership or lifecycle semantics in an issue before opening an implementation PR. Include focused tests and state what was exercised on real infrastructure.

### Concurrent lifecycle requests

Initial provisioning can create new ordinals in parallel. After a group has converged, scale-out verifies all existing members and both backends before adding each new ordinal. Shrink withdraws pending first starts outside the desired range. Undoing unconfirmed retirement preserves maintenance. Explicitly resuming a retained peer can restore its original capacity while a shrink waits. Reversing an unverified upgrade again invalidates its old bootstrap and retirement instructions. Use the current operation ID and never accept an unwanted generation just to roll back.

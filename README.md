# Piloter

Deploy independent [Kuasar Sandbox](https://github.com/kuasar-sandbox/kuasar-sandbox) Workers on Kubernetes. Each Worker runs the native standalone control plane, Proxy and KVM data plane in one system container. A WorkerSet can place multiple Workers on one Kubernetes node. Sandboxes, builds and snapshots stay in the native APIs.

[中文部署和运维指南](docs/operations_zh.md) · [Design and acceptance criteria](https://github.com/kuasar-sandbox/kuasar-sandbox/issues/622) · [Releases](https://github.com/kuasar-sandbox/piloter/releases)

## Try the release candidate

Use a disposable **trusted Linux amd64** cluster with KVM, cgroup v2, containerd, CNI, a filesystem StorageClass and permission to run privileged Pods. The sample allocates 4 CPUs and 8 GiB per Worker. The operator manages one dedicated namespace. Only trusted cluster operators should be able to write the resources there. The Worker image in a regular v0.4.0 release lacks the CRI startup and maintenance changes required here.

Download the release archive, both OCI files and `SHA256SUMS` into one directory. Check the files before importing the two images on **every eligible node**. The commands below use K3s. Use `ctr -n k8s.io` in place of `k3s ctr` with standalone containerd.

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

The site example stores local bundles on each Worker's data volume. A new Worker has no user credentials or templates. [Register a credential pair and supply a template](docs/operations_zh.md#业务验证) before creating a sandbox. To exercise the API and Proxy from a workstation, run `kubectl -n research port-forward pod/lab-0 3000:3000 3001:3001`. In another terminal with `E2B_API_KEY` and the complete `TEMPLATE_ID` set, run the following.

```sh
python3 -m pip install 'e2b==2.25.1'
export E2B_API_URL=http://localhost:3000 E2B_SANDBOX_URL=http://localhost:3001
python3 test/sandbox.py
```

The test creates and deletes a disposable sandbox. Set `SANDBOX_USER=root` for minimal root-only templates. [Gateway API](examples/gateway-install/README.md) and [local egress](docs/operations_zh.md#出站与构建) are optional. Use the native Builder for image preparation. The operator has no Job permissions.

## Operations

```sh
kubectl -n research scale workerset/lab --replicas=2
kubectl -n research annotate worker/lab-0 pilot.kuasar-sandbox.io/maintenance=true
kubectl -n research get worker/lab-0 -o yaml
# Once maintenance is complete, restore the same ordinal.
kubectl -n research annotate worker/lab-0 pilot.kuasar-sandbox.io/maintenance-
```

Allow active jobs and sandboxes to drain. A Pod's disappearance is insufficient evidence to release its volume. For `RecoveryBlocked` check the original execution, kubelet records and storage attachment before intervening. Scaling down retains the claim, key and binding record. Deleting and recreating a WorkerSet allocates a new identity.

## Develop

With Go 1.25 or newer, run `make build` and `make test`. On Linux amd64, `hack/envtest.sh` fetches checksum-pinned Kubernetes test binaries and the HTTPRoute CRD. See [test coverage](test/README.md) and the [validation matrix](docs/validation.md). `make image` builds the operator and its in-Pod helper from one binary. The operator does not run a node daemon or relay sandbox traffic.

Contributions are licensed under [Apache-2.0](LICENSE). Discuss changes to public APIs, storage ownership or lifecycle semantics in an issue before opening an implementation PR. Include focused tests and state what was exercised on real infrastructure.

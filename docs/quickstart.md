# Run the first guest command on two Workers

[中文](quickstart_zh.md)

On a prepared test cluster, [quickstart.py](../hack/quickstart.py) installs Pilot, creates two independent Workers and imports the same authorized E2B image Bundle on each. It uses the SDK to run a command, read and write a file, pause, resume and delete a disposable sandbox on each Worker.

## Prepare the cluster and the Bundle

1. Follow the [installation guide](../README.md) through checksum verification and import of both images on every eligible node. Run the commands below from the extracted `piloter` directory. The script runs the installer. For an existing installation use `--existing`.
2. Use trusted Linux amd64 nodes with KVM, TUN, cgroup v2, privileged Pods and filesystem volumes. Each Worker requests 4 CPUs, 8 GiB of memory and 32 GiB of storage from the default StorageClass. Reserve additional capacity for Kubernetes and system processes. If only some nodes qualify, set `spec.template.spec.nodeSelector` in [worker-set.yaml](../examples/worker-set.yaml).
3. Check `kubectl config current-context`. The workstation needs kubectl with installation privileges, OpenSSL and Python 3.10 or later. Restrict exec, port forwarding and namespace writes to trusted administrators.
4. Obtain a single-file E2B image Bundle and matching credentials from a trusted publisher. Verify its provenance and checksum with the publisher. Place the following six files under a private directory such as `$HOME/pilot-seed`, with mode 0700 on the directory and 0600 on the files. Use a dedicated test identity and keep the files outside version control.

| File | Contents |
| --- | --- |
| `<root>.bundle` | Encrypted single-root image Bundle. The root is the 64-hex Manifest root identifier |
| `location` | Reference location using letters, digits, hyphens or underscores |
| `template-id` | Full `e2b-img-` ID followed by the unpadded URL-safe Base64 encoding of the reference below |
| `manifest-key` | Matching 64-character lowercase hexadecimal content key |
| `api-secret` | Paired 64-character lowercase hexadecimal APISecret |
| `api-key` | E2B API key issued with that APISecret |

Use the native reference `file://<root>.bundle@manifest:<root>@location:<location>`. Use the Manifest root reported by the publisher for the filename. The SHA-256 checksum of the entire file is checked separately during transfer. Publishers manage the credentials with native [e2b-key-ctl](https://github.com/kuasar-sandbox/orchestrator/blob/main/docs/node.md). Multi-file templates require staging all dependencies at their respective locations.

## Install and verify

```sh
python3 -m venv .venv
. .venv/bin/activate
python3 -m pip install 'e2b==2.25.1'
python3 hack/quickstart.py --seed-dir "$HOME/pilot-seed" --namespace research
kubectl -n research get workerset,worker,pod,svc
```

The script reads the release image references from `config/images.env`, creates `pilot-site` and starts two replicas of `lab`. For a root-only guest add `--user root`. To skip installation and select existing Workers, run the following.

```sh
python3 hack/quickstart.py --seed-dir "$HOME/pilot-seed" --existing lab-0 lab-1
```

For each `Available` Worker the script checks the Pod UID and sends the Bundle and credential pair through exec stdin. It verifies the transfer checksum, authenticates the encrypted root and extracts the runtime metadata with `manifest-ctl load`, publishes the local file atomically and registers missing credentials using `node-ctl manifest-key`. A conflicting file stops the import and preserves the original. The script forwards ports 3000 and 3001 to random loopback ports for the [SDK test](../test/sandbox.py) of the API and Proxy. Expect `Worker passed command streaming, file, pause, resume and delete checks` once per Worker. Verify external DNS, TLS and Gateway separately.

If a step fails, inspect conditions, storage and events with `kubectl -n research describe workerset lab` and `kubectl -n research describe worker lab-0`. Check the guest user, shell and sleep command. After correcting the problem, retry only the affected Worker with `--existing`. Port forwards stop on exit. The Workers, local Bundles and registered keys persist. Follow the [operations guide](../README.md#operations) for orderly retirement and cleanup.

## Initialize a replacement before publication

In `WaitingForBootstrap`, the new data generation already owns the Worker but its Services have no published backend. Use the exact operation ID from the [retirement procedure](../README.md#retirement-and-bootstrap). For example, after checking the target Worker and generation, run the following against a single replacement.

```sh
op=$(kubectl -n research get worker lab-0 -o jsonpath='{.status.update.operationID}')
python3 hack/quickstart.py --seed-dir "$HOME/pilot-seed" --existing lab-0 --bootstrap-operation "$op"
```

The script verifies the operation, generation and authorized Pod before import and after the direct SDK test. Use independent seed material. Never copy the old database or cached directories. After confirming the result and all required business dependencies, run `pilot-ctl worker bootstrap lab-0 -n research --operation "$op"` and check the real Service and Gateway paths.

## Private site with shared S3 artifacts

For a private deployment, use a native Store service backed by S3-compatible storage. Give the Store service access via a controlled identity or the SDK credential chain. Follow the [Store guide](https://github.com/kuasar-sandbox/accelerator/blob/main/docs/store.md) for consistent bucket, prefix and generation settings. Restrict access to its listener. Replace `store.artifacts.svc:17070` in [manifest.yaml](../examples/private-site/manifest.yaml) with the reachable native Store service address. Keep S3 credentials on the Store side.

These commands require an existing Pilot installation and capacity for two more Workers. The ConfigMap supplies only `conductor.yaml`. The labeled Secret supplies only `manifest.yaml`.

```sh
kubectl -n research create configmap private-site --from-file=examples/private-site/conductor.yaml
kubectl -n research create secret generic private-manifest --from-file=examples/private-site/manifest.yaml
kubectl -n research label secret private-manifest pilot.kuasar-sandbox.io/site=true
kubectl -n research create -f examples/private-site/worker-set.yaml
kubectl -n research wait --for=condition=Ready workerset/private --timeout=5m
```

With `checkpoint.remote.manifest` set to false, image builds can publish through the Manifest Store. To test shared access, register the authorized credential pair on both Workers and start a sandbox on each using a template ID already published to that Store. File references such as `file://` still require local data at the named location. Databases, running sandboxes and local volumes remain independent.

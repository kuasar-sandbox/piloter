# Offline backup and recovery checks for one Worker

[简体中文](recovery_zh.md)

Use [backup.py](../hack/backup.py) during a single maintenance window. It creates a data archive, authenticates a receipt, restores a rehearsal copy to a new directory, and checks restored files. Kubernetes access is read-only. The tool never rebinds storage, edits a finalizer, starts a Worker, rotates a key or replaces the original directory.

The WorkerSet, Worker, last stopped Pod, PVC, PV, key Secret, immutable binding ConfigMap and serving ControllerRevision must retain their recorded identities. A scale-down and recreation of the Worker, even with the same ordinal, is a different recovery case. A missing exit record, lost key, replacement volume or conflicting identity needs a separate recovery and fencing decision. Leave the Worker stopped and preserve the evidence.

## Data initialization

The matching Pilot helper checks the data directory under the native lock before writers start. A fresh generation may retry an interrupted first grant with an empty directory while `status.initializingData` is true. The controller closes this window when it observes the native readiness probe or a successful authenticated management call. The approval is scoped to one generation. A directory with an existing identity must always match the set, ordinal and permitted writer history.

For generations with previous grants, an absent initialization flag requires a valid identity. This includes older status records. Confirm [helper adoption](../README.md#upgrade-an-existing-installation) for existing sets. The new operator alone cannot change checks made by a pinned old helper.

The helper refuses a missing identity on an initialized empty volume. When kubelet reports the helper's failure in the default termination message, Pilot holds the failed Pod in `RecoveryBlocked`. Request maintenance, wait for the stopped Worker and detached volume, and investigate the original storage. Restore only a verified point from the same generation. Never synthesize an identity, clear writer history or force the initialization flag. If the termination message is unavailable, the helper still rejects the empty volume on each retry.

## Prepare

1. Reserve a maintenance window. Prevent other operators and automation from resuming, scaling, reconfiguring or deleting this WorkerSet while the backup is in progress.
2. Request maintenance. With manual drain policy, inspect the Worker's update and issue [the drain command](../README.md#retirement-and-bootstrap) in `WaitingForDrain` before running the wait command. Wait for authenticated drain, seal, termination of the authorized Pod and storage detachment.

   ```sh
   kubectl -n research annotate worker lab-0 pilot.kuasar-sandbox.io/maintenance=true --overwrite
   kubectl -n research wait worker/lab-0 --timeout=20m \
     --for='jsonpath={.status.conditions[?(@.type=="Ready")].reason}=Maintenance'
   ```

3. Use a trusted Linux recovery host with Python 3.10+, GNU tar supporting sparse files, ACLs and xattrs, and kubectl pointing at the intended cluster. Grant read access to the named Worker, WorkerSet, ControllerRevision, PVC, PV, binding and first-permit ConfigMaps, key Secret and frozen site Secret. Local volumes also require access to the original Node object. Listing Pods in the namespace and VolumeAttachments across the cluster is required.
4. Obtain the offline filesystem root corresponding to the original `/var/lib/node-infra` through the storage administrator. For local storage use the original node and path. For CSI use an approved offline export or consistent snapshot after detachment. Check the volume handle and snapshot lineage independently. Keep the source read-only. Never create a second consumer Pod or attach a live volume.
5. Keep backup and staging directories on encrypted, access-controlled storage, outside the data root. **The tar archive contains sensitive business data in plaintext.** Save the original database key and sensitive site inputs separately in the approved secret backup system. Protect kubectl credentials, disable shell tracing and restrict filesystem access. The tool does not export Secret contents.

## Create and rehearse

The following commands preserve the original directory. Use a new backup directory and a new, isolated scratch directory each time. Their parents must already exist. The scratch parent must have mode 0700. Use filesystem privileges adequate to preserve the original owners, ACLs, xattrs and sparse files.

```sh
umask 077
point=/secure/backups/lab-0-window-01
scratch=/secure/recovery/lab-0-drill-01
python3 hack/backup.py create -n research --worker lab-0 \
  --data /offline/lab-0 --backup "$point"
python3 hack/backup.py rehearse -n research --worker lab-0 \
  --scratch "$scratch" --backup "$point"
python3 hack/backup.py verify -n research --worker lab-0 \
  --data "$scratch" --backup "$point"
```

Complete the archive before confirming retirement. The tool follows `status.dataClaimName` and checks `activeDataGeneration`, the image digest, original binding and first permit receipt against the stopped execution. A pending switch blocks backup. A retained PVC alone cannot reproduce this evidence after the Worker or revision is deleted. Recovery is limited to the original image and generation. Never seed another version from the archive.

New revisions use the immutable `data.siteSecret` snapshot. For legacy revisions, pass the operator's `--site-config` and `--site-secret` defaults to all three commands if they differ from `pilot-site` and the empty string. Use `--site-config=''` if no default ConfigMap is installed. Explicit WorkerSet references take precedence. The tool checks the effective files against the serving revision.

- `create` checks maintenance, original Kubernetes UIDs, stopped Pod evidence, absence of claim users and attachments, and the volume's `.pilot-identity`. It takes the same nonblocking directory lock as node-infra, then writes `data.tar` and compares it with the original data. The final `receipt.json` records object identities, site references, image, key check value, inventory and archive digests, and an HMAC computed with the original key. An incomplete archive without a valid receipt must be discarded under the site's data retention policy.
- `rehearse` verifies the receipt and archive before extracting to new scratch space. It checks identity, file content, ownership, modes, links and extended attributes. It refuses an existing destination. Keep the copy isolated from workloads and remove it through the approved retention process after the drill.
- `verify` compares an offline directory to the authenticated point. To check an actual recovery, ask the storage administrator to restore the same point to the original, fenced storage and run `verify` with `--data /offline/lab-0`. The tool rechecks live evidence before completion. It rejects stale identities, nested mounts, special files and changed inputs. Preserve errors and investigate any failed comparison.

## Resume after verification

Unmount or close every offline export. Confirm the original volume is exclusively available to Kubernetes. Only after the recovery owner confirms a successful check, remove the maintenance annotation.

```sh
kubectl -n research annotate worker lab-0 pilot.kuasar-sandbox.io/maintenance-
kubectl -n research wait worker/lab-0 --for=condition=Available --timeout=20m
```

Confirm a new Pod UID on the original claim, then exercise the API, Proxy and a known sandbox workload. Where configured, also check Gateway and egress conditions. File comparison alone cannot establish application health. The next successful native start changes the Pod identity, so create another recovery point during the next maintenance window.

## Regression tests

Run `python3 -B test/test_backup.py -v` for the local archive round trip and rejection cases. Run `PILOT_SUITE=rolling test/setup.sh ./bin/pilot-ctl` with the [envtest prerequisites](../test/README.md) for real API objects, operator decisions and a simulated offline volume. Neither test exercises a CSI driver's restore operation.

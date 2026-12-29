# Managed KVM Workers

[Design and scope](https://github.com/kuasar-sandbox/piloter/issues/10)

This opt-in profile runs a Worker under the default Linux runtime with
`privileged: false`. It requires trusted infrastructure nodes, a supported
Worker image, dedicated administrators and a real workload check for **every
new Pod UID**, including recovery after a node reboot. Plan an automated
verifier or an on-call procedure before switching a serving group. The existing
privileged mode and its startup behavior remain the default.

## Node and cluster preparation

Use Linux amd64, cgroup v2, KVM, TUN/TAP, a compatible CNI and working local
storage. The reference environment uses Kubernetes 1.34, containerd 2.1 and
runc. Validate other kernels, runtimes and mandatory access control policies
separately. Install the matching Operator, CRDs and webhook first. Finish
rolling the Operator before enabling this profile.

1. Restrict access to the device resource **before** starting the host service.
   On clusters supporting ValidatingAdmissionPolicy v1, apply the supplied
   policy and binding with your actual Pilot namespace. Check existing users of
   the resource name first. This policy affects Pod creation across the cluster.
   For another admission system, enforce the same restrictions there.

   ```sh
   sed 's/MANAGED_NAMESPACE/research/g' config/node/admission.yaml | kubectl apply -f -
   kubectl get validatingadmissionpolicy worker-devices.pilot.kuasar-sandbox.io -o yaml
   ```

   Verify that ordinary Pods can still start and that an unrelated Pod requesting
   the resource is denied. Only grant Worker patch, Pod access and verification
   privileges to trusted operators. The controller trusts their acknowledgment.
   The plugin has no Kubernetes credentials or knowledge of Worker identities.

2. Build the separate host archive from reviewed source with `make node-bundle`.
   Verify its checksum from the trusted build and extract it on a prepared node.
   The service uses systemd and the standard kubelet directories. Review the
   [plugin capacity and upgrade procedure](device-plugin.md) before installation.

   ```sh
   sha256sum -c worker-node-linux-amd64.tar.gz.sha256
   mkdir worker-node
   tar xzf worker-node-linux-amd64.tar.gz -C worker-node
   cd worker-node
   sudo sh config/node/install.sh
   ```

   The installer checks the devices, pins the local profile under
   `/var/lib/kubelet/seccomp/kuasar/worker-v1.json`, and enables the plugin.
   It rejects a different existing profile and an already running service.
   The independent host archive needs no Worker credentials, Pilot installation
   or kubeconfig. The verification client below runs from the Pilot deployment
   bundle or source checkout on the administrative workstation.

3. Check device registration, Node Ready, local profile checksum, storage,
   matching images and the effective runtime. Use the Node authorizer and
   NodeRestriction admission plugin so that kubelets cannot self-label. Only a
   trusted administrator should grant scheduling eligibility. Keep production
   placements off the node until a disposable canary passes. Use a separate
   pool selector or taint while staging.

   ```sh
   kubectl label node "$NODE" kuasar-sandbox.io.node-restriction.kubernetes.io/worker-v1=true
   ```

The eligibility label is an administrative assertion. The Operator checks the
label and device availability. It cannot inspect node files. Withdraw eligibility
before changing the environment and repeat qualification for new kernel,
runtime, policy or image combinations. A positive allocatable value is an
upper bound. It cannot reserve capacity for a replacement. If quota limits
`requests.kuasar-sandbox.io/worker`, allow a temporary extra request for
the preflight dry-run alongside the existing Pod.

## Select the profile

Use the normal site and PVC setup. Apply the following fields to a WorkerSet,
keeping the intended image digests, storage, resources and placement constraints.
Pin a one-Worker canary to a staging node before changing an existing group.

```yaml
spec:
  resources:
    limits:
      cpu: "4"
      memory: 9Gi
      kuasar-sandbox.io/worker: "1"
  template:
    spec:
      containers:
      - name: worker
        securityContext:
          privileged: false
```

Piloter supplies the protected selector, matching device request, Localhost
reference and fixed capabilities. Do not supply sidecars, additional init
containers, a RuntimeClass, extra devices, CDI annotations or a custom Pod
security context. Only the Worker requests the shared KVM and TUN allocation.
The generated installer drops all capabilities. The allocated ID and host
plugin version stay outside the revision. Switching profiles creates a new
revision. A same-image switch normally drains and replaces the Pod, retaining
the data generation. Worker image changes still require manual retirement,
a fresh generation and explicit bootstrap confirmation.

The Worker runs as UID 0 and drops ALL before adding 17 capabilities including
SYS_ADMIN, NET_ADMIN and SYS_PTRACE. It still exceeds Kubernetes Pod Security
Baseline. The amd64 seccomp rules derive from the effective containerd 2.1.5
RuntimeDefault for this capability set, with an explicit userfaultfd allowance
for the memory backend. See [containerd's Apache-2.0 profile source](https://github.com/containerd/containerd/blob/v2.1.5/contrib/seccomp/seccomp_default.go).
Review that allowance and the full file against local policy. Do not change
cluster defaults or overwrite this versioned file in place.

## Verify and publish a new execution

Wait for the Worker Ready condition to report `QualificationRequired`. For a
new generation, finish the ordinary bootstrap procedure first. The probe runs
over a loopback port-forward directly to the authorized Pod. Worker Services
remain detached until the result has been accepted. The verifier needs
kubectl, Python, the E2B SDK, access to read the Worker and Pod, port-forward
access, and permission to patch that Worker.

With an already provisioned disposable verification template, supply
`TEMPLATE_ID` and `E2B_API_KEY` securely through the verifier environment.
Run from the deployment bundle.

```sh
python3 config/node/qualify.py --namespace research --worker lab-0 --user root
kubectl -n research wait worker/lab-0 --for=condition=Available --timeout=180s
```

On an isolated test installation only, add `--seed-dir /path/to/test-seed`
to import the same trusted Bundle and credentials used by Quick Start.
This writes to the Worker and requires exec permission. Normal qualification
uses the existing template. The Controller receives neither exec permission nor
template credentials. Choose the actual guest account for the test template.

The client runs a disposable command stream, file write/read, pause, resume,
read-back and deletion. It rechecks the owner, Pod, container, revision and
data generation before an optimistic Worker update. The webhook rejects stale
Pod receipts. The controller persists `status.qualifiedPodUID` before publishing
endpoints. Removing the acknowledgment annotation does not revoke an already
recorded success. A new Pod always requires fresh evidence. An in-place Area
update on the same qualified Pod retains that evidence.

For automation, watch the Ready reason, run the client for that specific
Worker, and wait for Available before accepting the next result. Treat a
timeout, identity change, resource-version conflict or failed check as a hold.
Reinspect before retrying. Never write a success annotation directly from a
readiness check. Reserve capacity for the test sandbox.

## Failure and rollback

An initial managed group grows one verified Worker at a time. During an update
the current ordinal holds the operation until qualification and endpoint checks
pass. If verification fails, inspect the effective profile, plugin health,
Worker logs, template and memory headroom. Fix the cause and repeat the check
or request the previous revision through the normal rollback procedure.
Retirement and bootstrap still require their own confirmations. A failed test
does not grant permission to delete a volume or reuse a different image's data.

Withdraw node eligibility to stop new placements. Existing qualified Pods
continue to serve during a plugin outage. Keep the old profile and plugin
available until every dependent revision, including rollback targets, can be
retired. Validate the previous node package on one node before wider rollback.
Do not downgrade the Operator to a build without managed profile support while
such revisions may still be needed.

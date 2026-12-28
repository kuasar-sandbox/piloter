# SPDX-License-Identifier: Apache-2.0
"""Exercise serialized replacement against a real API server and operator.

The scheduler, kubelet, CSI driver, EndpointSlice controller and Worker HTTP
responses are simulated. Run with PILOT_SUITE=rolling test/setup.sh.
"""

import base64
from contextlib import ExitStack
import json
from pathlib import Path
import ssl
import subprocess
import sys
import time

import integration as it


SLICES = "/apis/discovery.k8s.io/v1/namespaces/research/endpointslices"


def endpoint(pod, address, role):
    name = pod["metadata"]["name"]
    service = name + "-" + role
    it.create(SLICES, {
        "apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
        "metadata": {"name": service, "labels": {"kubernetes.io/service-name": service}},
        "addressType": "IPv6", "ports": [{"name": role, "port": 3000 if role == "api" else 3001}],
        "endpoints": [{"addresses": [address], "conditions": {"ready": True},
                       "targetRef": {"kind": "Pod", "name": name, "namespace": "research",
                                     "uid": it.uid(pod)}}],
    })
    return SLICES + "/" + service


def provision(group, ordinal):
    claim = "data-" + it.slot(f"{group['metadata']['name']}-{ordinal}")
    path = it.CORE + "/persistentvolumeclaims/" + claim
    name = "storage-" + claim[5:]
    it.create("/api/v1/persistentvolumes", {"metadata": {"name": name}, "spec": {
        "capacity": {"storage": "200Gi"}, "accessModes": ["ReadWriteOnce"],
        "csi": {"driver": "test.example.com", "volumeHandle": name},
        "storageClassName": "test", "claimRef": {"uid": it.uid(it.get(path)), "name": claim,
            "namespace": "research", "apiVersion": "v1", "kind": "PersistentVolumeClaim"},
    }})
    it.patch("/api/v1/persistentvolumes/" + name + "/status", {"status": {"phase": "Bound"}})
    it.patch(path, {"spec": {"volumeName": name}})
    it.patch(path + "/status", {"status": {"phase": "Bound"}})


def available(name):
    return any(c["type"] == "Available" and c["status"] == "True"
               for c in it.get(it.WORKERS + "/" + name)["status"]["conditions"])


def start(agents, pod, address, ready=True):
    name = pod["metadata"]["name"]
    it.BOUND = it.PODS + "/" + name
    it.MANAGEMENT_IP = "127.0.0." + str(address)
    it.BACKEND_IP = "2001:db8::" + str(address)
    calls, drained = agents.enter_context(it.management(pod))
    it.create(it.BOUND + "/binding", {
        "apiVersion": "v1", "kind": "Binding", "metadata": {"name": name},
        "target": {"kind": "Node", "name": "source"},
    })
    it.pod_status(pod, ready=False)
    it.wait("grant " + name, lambda: it.get(it.BOUND)["metadata"]["annotations"].get(
        it.PREFIX + "authorized") == it.uid(pod))
    if not ready:
        # An initial policy error can prevent the first Ready observation.
        it.patch(it.LAB, {"spec": {"egress": {"areas": [{"vni": 9}]}}})
        it.wait("reload before first Ready", lambda: any(p.startswith("/reload/") for p in calls))
        assert not available(name)
    it.pod_status(pod)
    it.wait("authenticated " + name, lambda: it.reason(name) == "Available")
    assert not available(name)
    return calls, drained


def update(cpu):
    it.patch(it.LAB, {"spec": {"resources": {"limits": {"cpu": str(cpu)}}}})


def backup(group, pod):
    # The full identity chain comes from the apiserver. Only the offline
    # volume and its native node-infra identity file are simulated.
    data = Path("offline-data")
    data.mkdir()
    (data / ".pilot-identity").write_text(json.dumps({
        "PILOT_SET_UID": it.uid(group), "PILOT_ORDINAL": "0", "PILOT_POD_UID": it.uid(pod)}))
    (data / "payload").write_text("point-in-time")
    cmd = [sys.executable, str(it.ROOT / "hack/backup.py"), "-n", "research", "--worker", "aux-0",
           "--site-config", "lab-site", "--backup", "offline-point"]
    for action, target in (("create", data), ("rehearse", "offline-rehearsal"),
                           ("verify", "offline-rehearsal")):
        subprocess.run(cmd + [action, "--scratch" if action == "rehearse" else "--data", target],
                       check=True, timeout=90)
    assert Path("offline-rehearsal/payload").read_text() == "point-in-time"


def sidecar_exit(agents, operator_tls):
    fixture = it.lab()
    fixture["metadata"]["name"] = "aux"
    fixture["spec"]["replicas"] = 1
    fixture["spec"]["template"]["spec"]["containers"] = [
        {"name": "monitor", "image": "example.invalid/monitor" + it.DIGEST}]
    it.create(it.CORE + "/secrets", {
        "metadata": {"name": "private-site", "labels": {it.PREFIX + "site": "true"}},
        "stringData": {"manifest.yaml": "example: secret"},
    })
    fixture["spec"]["secretRef"] = {"name": "private-site"}
    fixture["spec"]["api"] = {"serviceTemplate": {
        "metadata": {"annotations": {"example.org/policy": "selected"}}}}
    group = it.create(it.SETS, fixture)
    pod = it.wait("aux Pod", lambda: it.get(it.PODS + "/aux-0"))
    secret = pod["metadata"]["annotations"][it.PREFIX + "runtime-secret"]
    payload = it.get(it.CORE + "/secrets/" + secret)["data"]["manifest.yaml"]
    assert base64.b64decode(payload) == b"example: secret"
    provision(group, 0)
    start(agents, pod, 79)
    slices = [endpoint(pod, it.BACKEND_IP, role) for role in ("api", "proxy")]
    it.wait("serve aux", lambda: available("aux-0"))
    service = it.SERVICES + "/aux-0-api"
    assert it.get(service)["metadata"]["annotations"].get("example.org/policy") == "selected"
    it.patch(it.SETS + "/aux", {"spec": {"api": {"serviceTemplate": {
        "metadata": {"annotations": {"example.org/policy": None}}}}}})
    it.wait("withdraw template annotation",
            lambda: "example.org/policy" not in it.get(service)["metadata"]["annotations"])
    assert it.uid(it.get(it.BOUND)) == it.uid(pod)
    print("explicit Secret overrides site default, removing Service annotations preserves Pod")
    it.wait("hot change fully verified", lambda: not it.get(it.WORKERS + "/aux-0")["status"].get("update"))
    status = it.get(it.BOUND)["status"]["containerStatuses"][0]
    monitor = {"name": "monitor", "image": "example.invalid/monitor" + it.DIGEST, "ready": True,
               "imageID": "test://monitor", "containerID": "containerd://monitor", "restartCount": 0,
               "state": {"running": {"startedAt": "2024-01-01T00:00:00Z"}}}

    def terminate(container, code, phase):
        container["ready"] = False
        container["state"] = {"terminated": {
            "exitCode": code, "reason": "Error" if code else "Completed",
            "containerID": container["containerID"], "finishedAt": "2024-01-01T00:10:00Z",
        }}
        it.patch(it.BOUND + "/status", {"status": {
            "phase": phase, "containerStatuses": [status, monitor],
            "conditions": [{"type": "Ready", "status": "False"}],
        }})

    for path in slices:
        it.request("DELETE", path)
    terminate(status, 137, "Running")
    it.wait("kubelet asked to stop companion", lambda: it.get(it.BOUND)["metadata"].get("deletionTimestamp"))
    it.patch(it.WORKERS + "/aux-0", {"metadata": {"annotations": {it.PREFIX + "maintenance": "true"}}})
    it.wait("retain until all exits", lambda: it.reason("aux-0") == "RecoveryBlocked")
    assert it.PREFIX + "retire" in it.get(it.BOUND)["metadata"]["finalizers"]
    assert not it.get(it.WORKERS + "/aux-0")["status"].get("stoppedPodUID")
    terminate(monitor, 0, "Failed")
    it.request("DELETE", it.BOUND, {"gracePeriodSeconds": 0, "preconditions": {"uid": it.uid(pod)}},
               expect=(200, 202, 404), tls=operator_tls)
    it.wait("maintenance after companion exit", lambda: it.reason("aux-0") == "Maintenance")
    backup(group, pod)
    it.request("DELETE", it.SETS + "/aux", expect=(403,))
    print("worker exit requested companion shutdown and retirement waited for both records")


def main():
    it.start_api()
    process = it.operator(webhook=True)
    it.create("/api/v1/nodes", {"metadata": {"name": "source", "labels": {"example.com/kvm": "yes"}}})
    it.node_ready("True")
    fixture = it.lab()
    fixture["spec"]["egress"] = {"areas": [{"vni": 8}]}
    group = it.create(it.SETS, fixture)
    low, _ = it.pending(0)
    high, _ = it.pending(1)
    it.admission()
    with ExitStack() as agents:
        provision(group, 0)
        provision(group, 1)
        low_calls, _ = start(agents, low, 71)
        for role in ("api", "proxy"):
            endpoint(low, it.BACKEND_IP, role)
        high_calls, finish = start(agents, high, 72)
        high_slices = [endpoint(high, it.BACKEND_IP, role) for role in ("api", "proxy")]
        it.wait("two Workers available", lambda: it.get(it.LAB)["status"].get("readyReplicas") == 2)
        mark = it.CORE + "/configmaps/bound-" + it.slot("lab-1")
        it.request("DELETE", mark, expect=(403,))
        assert it.get(mark)["immutable"]
        assert it.uid(it.get(mark)) == it.get(it.WORKERS + "/lab-1")["status"]["dataBindingUID"]
        print("same-Node Workers available, initial Area recovery and binding marker protected")

        # Drop the peer's Proxy after dispatch, *before* the next sync.
        # Worker.status still reports Available. There must be no first drain.
        worker = it.WORKERS + "/lab-1"
        old_target = it.get(worker)["spec"]["revisionName"]
        update(7)
        deadline = time.monotonic() + 20
        while not it.get(worker)["status"].get("update"):
            assert time.monotonic() < deadline, "target was not assigned"
            time.sleep(0.01)
        it.request("DELETE", SLICES + "/lab-0-proxy")
        it.wait("Proxy loss observed", lambda: not available("lab-0"))
        assert available("lab-1") and "/drain" not in high_calls

        # Cancel the prepared operation before testing invalid placement.
        update(8)
        it.wait("undo blocked update", lambda: not it.get(worker)["status"].get("update"))
        def tolerations(value):
            it.patch(it.LAB, {"spec": {"template": {"spec": {"tolerations": value}}}})

        tolerations([{"key": "x", "operator": "Invalid"}])
        endpoint(low, "2001:db8::71", "proxy")
        it.wait("peer back", lambda: available("lab-0"))
        it.wait("late candidate rejection", lambda: any(
            c.get("reason") == "Blocked" and "tolerations" in c["message"]
            for c in it.get(it.LAB)["status"]["conditions"]))
        assert "/drain" not in high_calls and available("lab-1")
        # Loss of the original Node detaches both versions. Restoring the
        # same Node must also restore the older revision's Service selectors.
        it.node_ready("False")
        it.wait("detached peers", lambda: all(it.reason(n) == "RecoveryBlocked"
                                             for n in ("lab-0", "lab-1")))
        it.node_ready("True")
        it.wait("old revision available again", lambda: available("lab-0") and available("lab-1"))
        for name, pod in (("lab-0", low), ("lab-1", high)):
            assert it.get(it.PODS + "/" + name)["metadata"]["labels"][it.PREFIX + "pod-uid"] == it.uid(pod)
            for role in ("api", "proxy"):
                svc = it.get(it.SERVICES + "/" + name + "-" + role)
                assert svc["spec"]["selector"][it.PREFIX + "pod-uid"] == it.uid(pod)
        assert "/drain" not in high_calls and "/drain" not in low_calls
        print("live peer loss and late candidate rejection prevented drain, old backends restored")
        tolerations(None)
        update(7)
        it.wait("A to B high ordinal draining", lambda: it.reason("lab-1") == "Draining")
        assert "/drain" not in low_calls
        finish.set()
        it.wait("old backend withdrawal", lambda: it.reason("lab-1") == "RemovingEndpoints")
        for path in high_slices:
            it.request("DELETE", path)
        it.wait("high ordinal deletion", lambda: it.get(it.BOUND)["metadata"].get("deletionTimestamp"))
        assert "/seal" in high_calls
        it.pod_status(high, terminated=True)
        operator_tls = ssl.create_default_context(cafile="ca.pem")
        operator_tls.load_cert_chain("operator.pem", "operator.key")
        it.request("DELETE", it.BOUND, {"gracePeriodSeconds": 0, "preconditions": {
            "uid": it.uid(high)}}, tls=operator_tls)
        it.wait("higher ordinal B replacement",
                lambda: (pod := it.get(it.BOUND)) and it.uid(pod) != it.uid(high))
        new = it.get(it.BOUND)
        new_calls, _ = start(agents, new, 75)
        endpoint(new, it.BACKEND_IP, "api")
        it.wait("multiple checks with missing proxy", lambda: new_calls.count("/status") >= 4)
        assert it.get(it.LAB)["status"]["readyReplicas"] == 1
        assert "/drain" not in low_calls and not available("lab-1")
        endpoint(new, it.BACKEND_IP, "proxy")
        it.wait("lower ordinal draining", lambda: it.reason("lab-0") == "Draining")
        assert available("lab-1")
        print("local readiness and API alone held the rollout until Proxy became available")

        update(6)
        worker = it.WORKERS + "/lab-0"
        frozen = it.get(worker)["status"]["update"]
        assert frozen["targetRevision"] == it.get(it.WORKERS + "/lab-1")["spec"]["revisionName"]
        it.wait("C queued", lambda: it.get(it.LAB)["status"]["updateRevision"] != frozen["targetRevision"])
        assert it.get(worker)["status"]["update"]["operationID"] == frozen["operationID"]
        it.stop(process)
        previous = low_calls.count("/drain")
        it.operator(webhook=True)
        it.wait("restart mid-drain", lambda: low_calls.count("/drain") >= previous + 3)
        assert available("lab-1") and "/drain" not in new_calls
        assert it.get(it.LAB)["status"]["readyReplicas"] == 1
        update(8)
        it.wait("rollback restores original low ordinal", lambda: available("lab-0"))
        it.wait("high can now roll back", lambda: it.reason("lab-1") == "Draining")
        assert it.uid(it.get(it.PODS + "/lab-0")) == it.uid(low)
        assert "/seal" not in low_calls
        print("A to B to C, controller restart and rollback preserved one serving Worker")
        sidecar_exit(agents, operator_tls)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        print(Path("operator.log").read_text()[-1200:] if Path("operator.log").exists() else "",
              file=sys.stderr)
        for item in it.get(it.WORKERS)["items"]:
            print(item["metadata"]["name"], item.get("status", {}).get("conditions"), file=sys.stderr)
        raise
    finally:
        for child in reversed(it.procs[:]):
            it.stop(child)

# SPDX-License-Identifier: Apache-2.0
"""Exercise managed Worker admission and qualification against a real API server.

As in rolling.py the scheduler, device inventory, kubelet, volume provisioner,
management responses and EndpointSlice controller are simulated.
"""
from pathlib import Path
import sys

import integration as it
import rolling


DEVICE = "kuasar-sandbox.io/worker"
LABEL = "kuasar-sandbox.io.node-restriction.kubernetes.io/worker-v1"
RECEIPT = it.PREFIX + "qualified-pod"
FIRST = it.WORKERS + "/lab-0"


def inventory(count):
    it.patch(it.NODE + "/status", {"status": {
        "capacity": {DEVICE: "2"}, "allocatable": {DEVICE: str(count)}}})


def policy():
    manifest = (it.ROOT / "config/node/admission.yaml").read_text()
    Path("devices.yaml").write_text(manifest.replace("MANAGED_NAMESPACE", "research"))
    it.kube("create", "-f", "devices.yaml")
    path = it.PODS.replace("research", "outside") + "?dryRun=All"
    main = {"name": "worker", "image": "example.invalid/worker"}
    consumer = dict(main, resources={"limits": {DEVICE: "1"}})
    pod = {"metadata": {"name": "test"}, "spec": {"containers": [consumer]}}
    it.wait("cluster device policy", lambda: DEVICE in it.request(
        "POST", path, pod, (201, 403, 422)).get("message", ""))
    pod["spec"]["containers"] = [main]
    it.create(path, pod)
    pod["spec"]["initContainers"] = [dict(consumer, name="init")]
    assert DEVICE in it.request("POST", path, pod, (403, 422))["message"]


def selectors(uid):
    for role in ("api", "proxy"):
        svc = it.get(it.SERVICES + "/lab-0-" + role)
        assert svc["spec"]["selector"][it.PREFIX + "pod-uid"] == uid


def bind(pod):
    name = pod["metadata"]["name"]
    it.BOUND = it.PODS + "/" + name
    it.create(it.BOUND + "/binding", {
        "apiVersion": "v1", "kind": "Binding", "metadata": {"name": name},
        "target": {"kind": "Node", "name": "source"},
    })
    it.pod_status(pod, ready=False)


def main():
    it.start_api()
    policy()
    it.operator(webhook=True)
    it.create("/api/v1/nodes", {"metadata": {"name": "source", "labels": {"example.com/kvm": "yes"}}})
    it.node_ready("True")
    inventory(2)
    fixture = it.lab()
    fixture["spec"]["resources"]["limits"][DEVICE] = "1"
    fixture["spec"]["template"]["spec"]["containers"] = [
        {"name": "worker", "securityContext": {"privileged": False}}]
    group = it.create(it.SETS, fixture)
    it.wait("require eligible node", lambda: any(
        "no schedulable Node" in c["message"] for c in it.get(it.LAB).get("status", {}).get("conditions", [])))
    assert it.get(FIRST) is None
    it.patch(it.NODE, {"metadata": {"labels": {LABEL: "true"}}})
    pod, _ = it.pending(0)
    it.admission()
    preview = dict(fixture, metadata={"name": "preview"})
    it.create(it.SETS + "?dryRun=All", preview)
    assert it.get(it.SETS + "/preview") is None
    preview["spec"]["resources"]["limits"].pop(DEVICE)
    assert DEVICE in it.request("POST", it.SETS + "?dryRun=All", preview, (403,))["message"]
    it.request("PATCH", FIRST, {"metadata": {"annotations": {RECEIPT: it.uid(pod)}}}, (403,))
    spec = pod["spec"]
    assert spec["nodeSelector"][LABEL] == "true"
    worker = spec["containers"][0]
    assert worker["resources"]["requests"][DEVICE] == "1"
    assert worker["securityContext"]["privileged"] is False
    assert worker["securityContext"]["seccompProfile"]["localhostProfile"] == "kuasar/worker-v1.json"
    rolling.provision(group, 0)
    it.MANAGEMENT_IP = "127.0.0.85"
    with it.management(pod) as (calls, _):
        bind(pod)
        it.wait("startup grant", lambda: it.get(it.BOUND)["metadata"]["annotations"].get(
            it.PREFIX + "authorized") == it.uid(pod))
        it.pod_status(pod)
        it.wait("workload check required", lambda: it.reason("lab-0") == "QualificationRequired")
        it.request("PATCH", FIRST, {"metadata": {"annotations": {RECEIPT: "stale"}}}, (403,))
        it.wait("hold first execution", lambda: calls.count("/status") >= 3)
        assert not rolling.available("lab-0") and it.get(it.WORKERS + "/lab-1") is None
        selectors("pending")
        it.patch(FIRST, {"metadata": {"annotations": {RECEIPT: it.uid(pod)}}})
        it.wait("publish qualified Pod", lambda: it.reason("lab-0") == "Available")
        assert it.get(FIRST)["status"]["qualifiedPodUID"] == it.uid(pod)
        selectors(it.uid(pod))
        assert it.get(it.WORKERS + "/lab-1") is None
        for role in ("api", "proxy"):
            rolling.endpoint(pod, it.BACKEND_IP, role)
        it.wait("both endpoints", lambda: rolling.available("lab-0"))
        second, _ = it.pending(1)
        rolling.provision(group, 1)
        inventory(0)
        bind(second)
        it.wait("device lost before grant", lambda: it.reason("lab-1") == "RuntimeUnavailable")
        assert it.PREFIX + "authorized" not in it.get(it.BOUND)["metadata"]["annotations"]
        observed = calls.count("/status")
        it.wait("healthy execution rechecked", lambda: calls.count("/status") > observed)
        assert rolling.available("lab-0") and "/drain" not in calls
        selectors(it.uid(pod))
        print("managed profile, device policy, serialized qualification and plugin loss passed")


if __name__ == "__main__":
    try:
        main()
    except Exception:
        if Path("operator.log").exists():
            print(Path("operator.log").read_text()[-1500:], file=sys.stderr)
        raise
    finally:
        for child in reversed(it.procs[:]):
            it.stop(child)

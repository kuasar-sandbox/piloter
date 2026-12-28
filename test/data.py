# SPDX-License-Identifier: Apache-2.0
"""Exercise helper adoption and storage recovery against a real API server."""

from contextlib import ExitStack
from pathlib import Path
import ssl

import integration as it
import retirement as rt
import rolling as roll

NEW = "example.invalid/piloter@sha256:" + "3" * 64
OLD = "example.invalid/piloter" + it.DIGEST
WORKER = it.WORKERS + "/lab-0"
INITIALIZING = it.PREFIX + "initializing-data"


def helper(pod):
    return next(c["image"] for c in pod["spec"]["initContainers"] if c["name"] == "pilot-install")


def grant(pod):
    it.BOUND = it.PODS + "/lab-0"
    it.MANAGEMENT_IP = "127.0.0.183"
    it.BACKEND_IP = "2001:db8::183"
    it.create(it.BOUND + "/binding", {
        "apiVersion": "v1", "kind": "Binding", "metadata": {"name": "lab-0"},
        "target": {"kind": "Node", "name": "source"}})
    it.pod_status(pod, ready=False)
    it.wait("grant persisted", lambda: it.uid(pod) in rt.status(0).get("dataWriterUIDs", []))


def release(pod):
    it.wait("graceful exit", lambda: it.get(it.BOUND)["metadata"].get("deletionTimestamp"))
    tls = ssl.create_default_context(cafile="ca.pem")
    tls.load_cert_chain("operator.pem", "operator.key")
    it.request("DELETE", it.BOUND, {"gracePeriodSeconds": 0, "preconditions": {"uid": it.uid(pod)}},
               expect=(200, 202, 404), tls=tls)
    it.wait("exit persisted", lambda: (it.get(it.BOUND) or {}).get("metadata", {}).get("uid") != it.uid(pod))


def main():
    it.start_api()
    proc = it.operator(webhook=True)
    it.create("/api/v1/nodes", {"metadata": {"name": "source", "labels": {"example.com/kvm": "yes"}}})
    it.node_ready("True")
    fixture = it.lab()
    fixture["spec"]["replicas"] = 1
    group = it.create(it.SETS, fixture)
    first, _ = it.pending(0)
    it.admission()
    roll.provision(group, 0)
    grant(first)
    gen = rt.status(0)["activeDataGeneration"]
    assert rt.status(0)["initializingData"] and first["metadata"]["annotations"][INITIALIZING] == gen
    it.pod_status(first, terminated=True)
    release(first)
    retry, _ = it.pending(0)
    assert retry["metadata"]["annotations"][INITIALIZING] == gen
    assert retry["metadata"]["annotations"][it.PREFIX + "data-writers"] == it.uid(first)
    with ExitStack() as stack:
        calls, done = roll.start(stack, retry, 184)
        rt.endpoints(retry)
        rt.converged(1)
        source = rt.status(0)
        assert not source.get("initializingData")
        assert helper(retry) == OLD
        print("interrupted startup retried within one generation and native readiness closed initialization")
        it.stop(proc)
        it.spawn("operator", it.BINARY, "operator", "--namespace=research", "--kubeconfig=operator.cfg",
                 "--worker-image=" + rt.A, "--compatible-worker-images=" + rt.B,
                 "--helper-image=" + NEW, "--site-config=lab-site", "--interval=300ms",
                 f"--webhook-address=127.0.0.1:{it.HOOK}", "--tls-cert=localhost.pem", "--tls-key=localhost.key")
        before = calls.count("/status")
        it.wait("new operator", lambda: calls.count("/status") >= before + 2)
        assert "/drain" not in calls
        it.request("PATCH", it.LAB, {"spec": {"helperImage": rt.B}}, (403,))
        # A failed helper pull is still an ungranted attempt. The original
        # helper must remain selectable even with a simultaneous image change.
        for image, address in ((rt.A, 187), (rt.B, 188)):
            it.patch(it.LAB, {"spec": {"helperImage": NEW, "image": image}})
            if image == rt.A:
                rt.ordinary_stop(retry, done)
            else:
                rt.stop(0, retry, done)
            candidate = rt.next_pod(image)
            assert helper(candidate) == NEW and not candidate["metadata"]["annotations"].get(it.PREFIX + "authorized")
            assert it.get(it.LAB)["status"]["currentRevision"] == source["currentRevision"]
            it.patch(it.LAB, {"spec": {"helperImage": OLD if image == rt.A else None, "image": rt.A}})
            retry = it.wait("restore original helper", lambda: (pod if
                (pod := it.get(it.BOUND)) and helper(pod) == OLD else None))
            assert it.uid(candidate) != it.uid(retry)
            _, done = roll.start(stack, retry, address)
            rt.endpoints(retry)
            rt.converged(1)
            assert rt.status(0)["currentRevision"] == source["currentRevision"]
            assert all(rt.status(0)[key] == source[key] for key in rt.FIELDS)
        print("helper and combined image changes could both be withdrawn before grant")

        it.patch(it.LAB, {"spec": {"helperImage": NEW}})
        rt.ordinary_stop(retry, done)
        new, _ = it.pending(0)
        assert helper(new) == NEW and INITIALIZING not in new["metadata"]["annotations"]
        _, finish = roll.start(stack, new, 185)
        rt.endpoints(new)
        rt.converged(1)
        assert rt.status(0)["currentRevision"] != source["currentRevision"]
        assert all(rt.status(0)[key] == source[key] for key in rt.FIELDS)
        it.patch(it.LAB, {"spec": {"helperImage": None}})
        rt.converged(1)
        assert helper(it.get(it.BOUND)) == NEW
        assert it.uid(it.get(it.BOUND)) == it.uid(new)
        it.request("PATCH", it.LAB, {"spec": {"helperImage": OLD}}, (403,))
        print("only explicit helper adoption replaced the Pod, preserving all data identities")

        maintenance = {"metadata": {"annotations": {it.PREFIX + "maintenance": "true"}}}
        resume = {"metadata": {"annotations": {it.PREFIX + "maintenance": None}}}
        it.patch(WORKER, maintenance)
        rt.ordinary_stop(new, finish)
        it.wait("offline", lambda: it.reason("lab-0") == "Maintenance")
        it.patch(WORKER, resume)
        failed, _ = it.pending(0)
        assert INITIALIZING not in failed["metadata"]["annotations"]
        grant(failed)
        status = it.get(it.BOUND)["status"]["containerStatuses"][0]
        status["state"] = {"terminated": {
            "exitCode": 78, "containerID": status["containerID"], "reason": "Error",
            "message": "pilot: missing identity on initialized data generation",
            "finishedAt": "2024-01-01T00:10:00Z"}}
        it.patch(it.BOUND + "/status", {"status": {"phase": "Failed", "containerStatuses": [status]}})
        it.wait("missing native identity", lambda: it.reason("lab-0") == "RecoveryBlocked")
        assert not rt.status(0).get("stoppedPodUID") and not roll.available("lab-0")
        assert it.uid(it.get(it.BOUND)) == it.uid(failed)
        it.patch(WORKER, maintenance)
        release(failed)
        it.wait("offline for recovery", lambda: it.reason("lab-0") == "Maintenance")
        it.patch(WORKER, resume)
        recovered, _ = it.pending(0)
        assert INITIALIZING not in recovered["metadata"]["annotations"]
        assert it.uid(new) in recovered["metadata"]["annotations"][it.PREFIX + "data-writers"]
        roll.start(stack, recovered, 186)
        rt.endpoints(recovered)
        rt.converged(1)
        assert all(rt.status(0)[key] == source[key] for key in rt.FIELDS)
        print("missing identity held the failed Pod for maintenance and recovery on the original generation")


if __name__ == "__main__":
    try:
        main()
    except Exception:
        print(rt.status(0).get("conditions"), Path("operator.log").read_text()[-1100:])
        raise
    finally:
        for child in reversed(it.procs[:]):
            it.stop(child)

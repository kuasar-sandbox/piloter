#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Rehearse reversible and committed cutovers with the actual admission controller."""
from contextlib import ExitStack
from pathlib import Path
import ssl
import subprocess

import integration as it
import rolling as roll

A = "example.invalid/node-infra" + it.DIGEST
B = "example.invalid/node-infra@sha256:" + "2" * 64
FIELDS = ("dataClaimUID", "dataVolumeUID", "dataKeyUID", "dataBindingUID")


def status(k):
    return (it.get(it.WORKERS + f"/lab-{k}") or {}).get("status", {})


def phase(k, value):
    def check():
        op = status(k).get("update", {})
        if op.get("phase") == value:
            return op["operationID"]
    return it.wait(f"lab-{k} {value}", check, 40)


def act(k, cmd, op, expect=(200,)):
    return it.request("PATCH", it.WORKERS + f"/lab-{k}", {"metadata": {"annotations": {
        it.PREFIX + "action": cmd + ":" + op}}}, expect=expect)


def stop(k, pod, signal, endpoints=True):
    path = it.PODS + f"/lab-{k}"
    op = phase(k, "WaitingForRetirement")
    act(k, "retire", op, (403,))
    act(k, "drain", "expired", (403,))
    subprocess.run([it.BINARY, "worker", "drain", f"lab-{k}", "-n", "research",
                    "--operation", op, "--kubeconfig", "client.cfg"], check=True)
    signal.set()
    assert phase(k, "Drained") == op
    assert not it.get(path)["metadata"].get("deletionTimestamp")
    act(k, "seal", op)
    assert phase(k, "Sealed") == op
    assert status(k)["sealedPodUID"] == it.uid(pod)
    assert not it.get(path)["metadata"].get("deletionTimestamp")
    act(k, "retire", op)
    if endpoints:
        it.wait("withdraw old backend", lambda: it.reason(f"lab-{k}") == "RemovingEndpoints")
        for role in ("api", "proxy"):
            it.request("DELETE", roll.SLICES + f"/lab-{k}-" + role)
    exit_pod(k, pod)
    return op


def exit_pod(k, pod):
    path = it.PODS + f"/lab-{k}"
    it.wait("graceful delete", lambda: it.get(path)["metadata"].get("deletionTimestamp"))
    it.BOUND = path
    it.pod_status(pod, terminated=True)
    tls = ssl.create_default_context(cafile="ca.pem")
    tls.load_cert_chain("operator.pem", "operator.key")
    it.request("DELETE", path, {"gracePeriodSeconds": 0, "preconditions": {"uid": it.uid(pod)}},
               expect=(200, 202, 404), tls=tls)
    it.wait("exit persisted", lambda: (it.get(path) or {}).get("metadata", {}).get("uid") != it.uid(pod))


def ordinary_stop(pod, signal, live=True):
    it.wait("ordinary drain", lambda: it.reason("lab-0") == "Draining")
    assert status(0)["update"]["requiredAction"] == "Drain"
    signal.set()
    if live:
        it.wait("backend withdrawal", lambda: it.reason("lab-0") == "RemovingEndpoints")
        for role in ("api", "proxy"):
            it.request("DELETE", roll.SLICES + "/lab-0-" + role)
    exit_pod(0, pod)


def endpoints(pod):
    for role in ("api", "proxy"):
        roll.endpoint(pod, it.BACKEND_IP, role)


def converged(count):
    def check():
        s = it.get(it.LAB).get("status", {})
        return s.get("readyReplicas") == count and any(
            c["type"] == "Ready" and c["status"] == "True" and
            c["observedGeneration"] == it.get(it.LAB)["metadata"]["generation"]
            for c in s.get("conditions", []))
    it.wait("group converged", check, 45)


def candidate(group, stack, pod, address, healthy):
    roll.provision(group, 0)
    it.BOUND = it.PODS + "/lab-0"
    it.MANAGEMENT_IP = f"127.0.0.{address}"
    it.BACKEND_IP = f"2001:db8::{address}"
    calls, done = stack.enter_context(it.management(pod))
    it.create(it.BOUND + "/binding", {"apiVersion": "v1", "kind": "Binding", "metadata": {"name": "lab-0"},
                                    "target": {"kind": "Node", "name": "source"}})
    it.pod_status(pod, ready=False)
    it.wait("candidate committed before Ready", lambda: status(0).get("update", {}).get("committed"))
    if healthy:
        it.pod_status(pod)
        op = phase(0, "WaitingForBootstrap")
        for role in ("api", "proxy"):
            svc = it.get(it.SERVICES + "/lab-0-" + role)
            assert svc["spec"]["selector"][it.PREFIX + "pod-uid"] == "pending"
        act(0, "bootstrap", op)
        it.wait("healthy candidate", lambda: it.reason("lab-0") == "Available")
        endpoints(pod)
    return calls, done


def next_pod(image):
    def check():
        pod = it.get(it.PODS + "/lab-0")
        if pod and pod["spec"]["containers"][0]["image"] == image:
            return pod
    return it.wait("replacement " + image, check, 45)


def main():
    it.start_api()
    it.spawn("operator", it.BINARY, "operator", "--namespace=research", "--kubeconfig=operator.cfg",
             "--worker-image=" + A, "--compatible-worker-images=" + B,
             "--helper-image=example.invalid/piloter" + it.DIGEST, "--site-config=lab-site",
             "--interval=300ms", f"--webhook-address=127.0.0.1:{it.HOOK}",
             "--tls-cert=localhost.pem", "--tls-key=localhost.key")
    it.create("/api/v1/nodes", {"metadata": {"name": "source", "labels": {"example.com/kvm": "yes"}}})
    it.node_ready("True")
    fixture = it.lab()
    fixture["spec"]["replicas"] = 3
    group = it.create(it.SETS, fixture)
    pods = [it.pending(k)[0] for k in range(3)]
    it.admission()
    with ExitStack() as stack:
        history, signals = [], []
        for k, pod in enumerate(pods):
            roll.provision(group, k)
            calls, done = roll.start(stack, pod, 164 + k)
            history.append(calls)
            signals.append(done)
            endpoints(pod)
        converged(3)
        for policy in ("Foreground", "Background", "Orphan"):
            it.request("DELETE", it.LAB, {"propagationPolicy": policy}, (403,))
        it.request("PATCH", it.LAB, {"spec": {"replicas": 1, "image": B}}, (403,))
        assert "deletionTimestamp" not in it.get(it.LAB)["metadata"]
        it.kube("scale", "workerset/lab", "--replicas=1")
        stale = phase(2, "WaitingForRetirement")
        it.kube("scale", "workerset/lab", "--replicas=3")
        converged(3)
        it.patch(it.LAB, {"spec": {"replicas": 1}})
        assert phase(2, "WaitingForRetirement") != stale
        act(2, "drain", stale, (403,))
        assert all("/drain" not in h for h in history)
        first = stop(2, pods[2], signals[2])
        phase(1, "WaitingForRetirement")
        assert not status(2) and "/drain" not in history[1] and "/drain" not in history[0]
        act(1, "drain", first, (403,))
        stop(1, pods[1], signals[1])
        converged(1)
        assert "/drain" not in history[0]
        print("nonempty deletion rejected; 3 -> 1 serial, including undo and stale action rejection")

        source = status(0)
        it.patch(it.LAB, {"spec": {"image": B}})
        stop(0, pods[0], signals[0])
        pending = next_pod(B)
        assert status(0).get("previousData") and not status(0).get("permitIssued")
        it.patch(it.LAB, {"spec": {"image": A}})
        restored = next_pod(A)
        assert it.uid(restored) != it.uid(pending)
        _, done = roll.start(stack, restored, 171)
        endpoints(restored)
        converged(1)
        assert all(source[f] == status(0)[f] for f in FIELDS)
        print("pre-permit cancellation restored the original sealed generation")

        it.patch(it.LAB, {"spec": {"image": B}})
        stop(0, restored, done)
        b = next_pod(B)
        calls, done_b = candidate(group, stack, b, 172, False)
        unready = status(0)
        assert unready["currentRevision"] == source["currentRevision"]
        it.patch(it.LAB, {"spec": {"image": A}})
        phase(0, "WaitingForRetirement")
        assert "/drain" not in calls
        stop(0, b, done_b, endpoints=False)
        back = next_pod(A)
        _, fresh = candidate(group, stack, back, 173, True)
        converged(1)
        for field in FIELDS:
            assert len({source[field], unready[field], status(0)[field]}) == 3
        print("authorized but unready B required retirement; A/B/A used 3 independent identities")

        # Same-image replacement has a new execution but retains its generation.
        identity = status(0)
        it.patch(it.LAB, {"spec": {"updateStrategy": {"drainPolicy": "Manual"}}})
        roll.update(7)
        manual = phase(0, "WaitingForDrain")
        act(0, "drain", manual)
        ordinary_stop(back, fresh)
        changed = next_pod(A)
        it.MANAGEMENT_IP, it.BACKEND_IP = "127.0.0.174", "2001:db8::174"
        _, finish = stack.enter_context(it.management(changed))
        it.create(it.BOUND + "/binding", {"apiVersion": "v1", "kind": "Binding", "metadata": {"name": "lab-0"},
                                         "target": {"kind": "Node", "name": "source"}})
        it.pod_status(changed, ready=False)
        it.wait("same-generation grant", lambda: status(0).get("update", {}).get("targetGranted"))
        roll.update(8)
        reverse = phase(0, "WaitingForDrain")
        assert reverse != manual
        act(0, "drain", reverse)
        ordinary_stop(changed, finish, False)
        restored = next_pod(A)
        _, finish = roll.start(stack, restored, 175)
        endpoints(restored)
        converged(1)
        assert all(identity[f] == status(0)[f] for f in FIELDS)
        print("unready same-image rollback used a new manual drain and kept one generation")

        it.patch(it.WORKERS + "/lab-0", {"metadata": {"annotations": {it.PREFIX + "maintenance": "true"}}})
        act(0, "drain", phase(0, "WaitingForDrain"))
        ordinary_stop(restored, finish)
        it.wait("offline maintenance", lambda: it.reason("lab-0") == "Maintenance")
        it.wait("maintenance complete", lambda: not it.get(it.LAB)["status"].get("activeWorker"))
        it.kube("scale", "workerset/lab", "--replicas=0")
        op = phase(0, "Sealed")
        act(0, "retire", op)
        converged(0)
        assert it.get(it.LAB)["status"]["currentRevision"] == identity["currentRevision"]
        for option in ({"propagationPolicy": "Orphan"}, {"orphanDependents": True}):
            it.request("DELETE", it.LAB, option, (403,))
        # A second controller can hold finalization after Pilot is done.
        # Neither form of scale may then revive the deleting owner.
        hold = "example.com/hold"
        existing = it.get(it.LAB)["metadata"]["finalizers"]
        it.patch(it.LAB, {"metadata": {"finalizers": existing + [hold]}})
        it.request("DELETE", it.LAB)
        it.wait("Pilot finalization", lambda: it.get(it.LAB)["metadata"].get("finalizers") == [hold])
        for path in (it.LAB, it.LAB + "/scale"):
            it.request("PATCH", path, {"spec": {"replicas": 1}}, (403,))
        assert not it.get(it.WORKERS)["items"]
        it.patch(it.LAB, {"metadata": {"finalizers": []}})
        it.wait("delete empty set", lambda: it.get(it.LAB) is None)
        print("maintained Worker kept sealed evidence; empty group deleted after manual confirmation")
        print("orphan deletion refused for empty set; spec and /scale cannot revive a deleting group")


if __name__ == "__main__":
    try:
        main()
    except Exception:
        for item in it.get(it.WORKERS)["items"]:
            s = item.get("status", {})
            print(item["metadata"]["name"], s.get("update"), s.get("conditions", [])[-2:])
        print(it.get(it.LAB).get("status"), Path("operator.log").read_text()[-1100:])
        raise
    finally:
        for child in reversed(it.procs[:]):
            it.stop(child)

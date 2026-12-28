# SPDX-License-Identifier: Apache-2.0
"""A real operator with delayed scheduling, cancellation and repeated reversal."""
from contextlib import ExitStack
from pathlib import Path

import integration as it
import retirement as rt
import rolling as roll


def controller():
    return it.spawn("operator", it.BINARY, "operator", "--namespace=research", "--kubeconfig=operator.cfg",
                    "--worker-image=" + rt.A, "--compatible-worker-images=" + rt.B,
                    "--helper-image=example.invalid/piloter" + it.DIGEST, "--site-config=lab-site",
                    "--interval=300ms", f"--webhook-address=127.0.0.1:{it.HOOK}",
                    "--tls-cert=localhost.pem", "--tls-key=localhost.key")


def maintenance(active):
    it.patch(it.WORKERS + "/lab-0", {"metadata": {"annotations": {
        it.PREFIX + "maintenance": "true" if active else None}}})


def offline(pod, done):
    maintenance(True)
    rt.ordinary_stop(pod, done)
    it.wait("offline", lambda: it.reason("lab-0") == "Maintenance" and
            not it.get(it.LAB)["status"].get("activeWorker"))
    assert not it.get(it.PODS + "/lab-0")


def scale(count):
    it.kube("scale", "workerset/lab", "--replicas=" + str(count))


def main():
    it.start_api()
    proc = controller()
    it.create("/api/v1/nodes", {"metadata": {"name": "source", "labels": {"example.com/kvm": "yes"}}})
    it.node_ready("True")
    group = it.create(it.SETS, it.lab())
    low, _ = it.pending(0)
    high, _ = it.pending(1)
    it.admission()
    with ExitStack() as stack:
        roll.provision(group, 1)
        calls, done = roll.start(stack, high, 224)
        rt.endpoints(high)
        it.wait("higher ordinal available", lambda: roll.available("lab-1") and rt.status(1).get("currentRevision"))
        scale(0)
        op = rt.phase(1, "WaitingForRetirement")
        it.wait("withdraw pending attempt", lambda: not it.get(it.PODS + "/lab-0"))
        assert not rt.status(0).get("permitIssued") and not rt.status(0).get("authorizedPodUID")
        assert rt.status(1)["update"]["operationID"] == op and "/drain" not in calls
        rt.stop(1, high, done)
        rt.converged(0)
        print("withdrawn ungranted peer did not start or obstruct confirmed scale-to-zero")

        # Establish the set, then withhold the first new member's Proxy.
        scale(1)
        low, _ = it.pending(0)
        roll.provision(group, 0)
        _, done = roll.start(stack, low, 225)
        rt.endpoints(low)
        rt.converged(1)
        scale(3)
        high, _ = it.pending(1)
        # A bad new template must be correctable even while the next
        # ordinal is withheld. Exercise both directions before first grant.
        for cpu in (7, 8):
            old_uid = it.uid(high)
            roll.update(cpu)
            high = it.wait("correct pending member", lambda: (p if
                (p := it.get(it.PODS + "/lab-1")) and it.uid(p) != old_uid and
                p["spec"]["containers"][0]["resources"]["limits"]["cpu"] == str(cpu) else None))
            assert not it.get(it.WORKERS + "/lab-2")
        roll.provision(group, 1)
        calls, finish = roll.start(stack, high, 226)
        roll.endpoint(high, it.BACKEND_IP, "api")
        initial = calls.count("/status")
        it.wait("poll missing backend", lambda: calls.count("/status") >= initial + 3)
        assert not it.get(it.WORKERS + "/lab-2")
        roll.endpoint(high, it.BACKEND_IP, "proxy")
        it.pending(2)
        assert roll.available("lab-1")
        scale(2)
        rt.converged(2)
        print("scale out verified each new member including both endpoints")

        saved = rt.status(0)
        offline(low, done)
        scale(1)
        op = rt.phase(1, "WaitingForRetirement")
        rt.act(1, "drain", op)
        it.wait("blocked on maintenance", lambda: any(
            c["reason"] == "Blocked" and "lab-0" in c["message"]
            for c in it.get(it.LAB)["status"]["conditions"]))
        maintenance(False)
        low, _ = it.pending(0)
        _, done = roll.start(stack, low, 227)
        assert "/drain" not in calls
        rt.endpoints(low)
        it.wait("resume shrink", lambda: "/drain" in calls)
        assert all(saved[f] == rt.status(0)[f] for f in rt.FIELDS)
        finish.set()
        rt.phase(1, "Drained")
        rt.act(1, "seal", op)
        rt.phase(1, "Sealed")
        rt.act(1, "retire", op)
        it.wait("withdraw high", lambda: it.reason("lab-1") == "RemovingEndpoints")
        for role in ("api", "proxy"):
            it.request("DELETE", roll.SLICES + "/lab-1-" + role)
        rt.exit_pod(1, high)
        rt.converged(1)
        print("retained peer resumed without cancelling shrink or changing data")

        offline(low, done)
        scale(0)
        stale = rt.phase(0, "Sealed")
        scale(1)
        it.stop(proc)
        controller()
        it.wait("cancelled while offline", lambda: not rt.status(0).get("update") and
                not it.get(it.LAB)["status"].get("activeWorker"))
        assert it.get(it.WORKERS + "/lab-0")["spec"]["desiredState"] == "Maintenance"
        assert not it.get(it.PODS + "/lab-0")
        assert rt.status(0)["stoppedPodUID"] == it.uid(low)
        rt.act(0, "retire", stale, (403,))
        maintenance(False)
        low, _ = it.pending(0)
        _, done = roll.start(stack, low, 228)
        rt.endpoints(low)
        rt.converged(1)
        assert all(saved[f] == rt.status(0)[f] for f in rt.FIELDS)
        print("maintenance persisted across undo and controller restart")

        it.patch(it.LAB, {"spec": {"image": rt.B}})
        rt.stop(0, low, done)
        b = rt.next_pod(rt.B)
        calls, done = rt.candidate(group, stack, b, 229, False)
        it.pod_status(b)
        bootstrap = rt.phase(0, "WaitingForBootstrap")
        it.patch(it.LAB, {"spec": {"image": rt.A}})
        first = rt.phase(0, "WaitingForRetirement")
        it.patch(it.LAB, {"spec": {"image": rt.B}})
        second = rt.phase(0, "WaitingForBootstrap")
        assert second != bootstrap
        it.patch(it.LAB, {"spec": {"image": rt.A}})
        again = rt.phase(0, "WaitingForRetirement")
        assert again != first and "/drain" not in calls
        rt.act(0, "bootstrap", second, (403,))
        rt.act(0, "drain", first, (403,))
        for role in ("api", "proxy"):
            svc = it.get(it.SERVICES + "/lab-0-" + role)
            assert svc["spec"]["selector"][it.PREFIX + "pod-uid"] == "pending"
        middle = rt.status(0)
        rt.stop(0, b, done, False)
        back = rt.next_pod(rt.A)
        rt.candidate(group, stack, back, 230, True)
        rt.converged(1)
        assert all(len({saved[f], middle[f], rt.status(0)[f]}) == 3 for f in rt.FIELDS)
        print("second reversal retired the unverified B with a fresh ID and three distinct generations")


if __name__ == "__main__":
    try:
        main()
    except Exception:
        for item in it.get(it.WORKERS)["items"]:
            s = item.get("status", {})
            print(item["metadata"]["name"], s.get("update"), s.get("conditions", [])[-2:])
        print(Path("operator.log").read_text()[-1100:])
        raise
    finally:
        for child in reversed(it.procs[:]):
            it.stop(child)

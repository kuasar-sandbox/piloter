#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Keep both Services isolated until Gateway cleanup survives a restart."""
from contextlib import ExitStack
from pathlib import Path
import ssl

import integration as it
import retirement as rt
import rolling as roll

ROLES = ("api", "proxy")
HOLD = "example.com/hold-route-removal"


def path(role):
    return it.ROUTES + "/lab-0-" + role


def accept(role):
    r = it.wait(role + " route", lambda: it.get(path(role)))
    assert r["spec"]["rules"][0]["backendRefs"][0]["name"] == "lab-0-" + role
    it.patch(path(role) + "/status", {"status": {"parents": [{
        "parentRef": r["spec"]["parentRefs"][0], "controllerName": "example.com/simulated",
        "conditions": [{"type": k, "status": "True", "reason": k, "message": "simulated",
                        "lastTransitionTime": "2024-01-01T00:00:00Z",
                        "observedGeneration": r["metadata"]["generation"]}
                       for k in ("Accepted", "ResolvedRefs")],
    }]}})
    return it.uid(it.patch(path(role), {"metadata": {"finalizers": [HOLD]}}))


def main():
    if not it.GATEWAY_CRD:
        print("skipping HTTPRoute cleanup test without PILOT_GATEWAY_CRD")
        return
    it.start_api()
    fixture = it.lab()
    fixture["spec"]["replicas"] = 1
    it.external(fixture)
    it.request("DELETE", it.ROUTES.replace("research", "outside") + "/conflict")
    it.create("/api/v1/nodes", {"metadata": {"name": "source", "labels": {"example.com/kvm": "yes"}}})
    it.node_ready("True")
    operator = it.operator(webhook=True)
    group = it.create(it.SETS, fixture)
    old = it.wait("lab-0 Pod", lambda: it.get(it.PODS + "/lab-0"))
    with ExitStack() as stack:
        roll.provision(group, 0)
        old_calls, finish = roll.start(stack, old, 199)
        rt.endpoints(old)
        ids = {"lab-0-" + role: accept(role) for role in ROLES}
        rt.converged(1)
        it.admission()
        tls = ssl.create_default_context(cafile="ca.pem")
        tls.load_cert_chain("operator.pem", "operator.key")
        # A finalizer participates in deletion only. A Service-only update
        # must still commit on the live Pod and leave both routes intact.
        original = rt.status(0)["currentRevision"]
        it.patch(it.LAB, {"spec": {"api": {"serviceTemplate": {"metadata": {
            "annotations": {"example.org/policy": "selected"}}}}}})
        rt.converged(1)
        source = rt.status(0)["currentRevision"]
        assert source != original and it.uid(it.get(it.BOUND)) == it.uid(old)
        assert all(it.uid(it.get(path(r))) == ids["lab-0-" + r] for r in ROLES)
        it.patch(it.LAB, {"spec": {r: {"httpRouteTemplate": None} for r in ROLES}})
        it.wait("preflight blocks before drain", lambda: any(
            c["reason"] == "Blocked" and HOLD in c["message"]
            for c in it.get(it.LAB)["status"]["conditions"]))
        assert "/drain" not in old_calls and roll.available("lab-0")
        for role in ROLES:
            it.request("PATCH", path(role), {"metadata": {"finalizers": []}}, tls=tls)
        it.wait("ordinary drain", lambda: it.reason("lab-0") == "Draining")
        finish.set()
        it.wait("backend withdrawal", lambda: it.reason("lab-0") == "RemovingEndpoints")
        # Simulate finalizers appearing after the last pre-drain check.
        for role in ROLES:
            it.request("PATCH", path(role), {"metadata": {"finalizers": [HOLD]}}, tls=tls)
        for role in ROLES:
            it.request("DELETE", roll.SLICES + "/lab-0-" + role)
        rt.exit_pod(0, old)
        pod = it.wait("replacement", lambda: it.get(it.BOUND))
        assert it.uid(pod) != it.uid(old)
        it.MANAGEMENT_IP, it.BACKEND_IP = "127.0.0.200", "2001:db8::200"
        calls, _ = stack.enter_context(it.management(pod))
        it.create(it.BOUND + "/binding", {"apiVersion": "v1", "kind": "Binding",
                  "metadata": {"name": "lab-0"}, "target": {"kind": "Node", "name": "source"}})
        it.pod_status(pod)
        it.wait("both old routes terminating", lambda: all(
            it.get(path(r))["metadata"].get("deletionTimestamp") for r in ROLES))
        # Even with stale synthetic EndpointSlices claiming the new UID is
        # ready, the cleanup barrier must hold until both old names are gone.
        rt.endpoints(pod)
        it.stop(operator)
        it.operator(webhook=True)
        for role in ROLES:
            n = calls.count("/status")
            it.wait("further healthy checks", lambda: calls.count("/status") >= n + 3)
            current = rt.status(0)
            assert current["removingRoutes"] == ids
            assert current["currentRevision"] == source and current.get("update")
            assert any(c["type"] == "GatewayReady" and c["status"] == "False" and
                       HOLD in c["message"] for c in current["conditions"])
            assert not roll.available("lab-0")
            status = it.get(it.LAB)["status"]
            assert status["activeWorker"] == "lab-0" and status["currentRevision"] == source
            assert it.PREFIX + "pod-uid" not in it.get(it.BOUND)["metadata"]["labels"]
            for service in ROLES:
                svc = it.get(it.SERVICES + "/lab-0-" + service)
                assert svc["spec"]["selector"][it.PREFIX + "pod-uid"] == "pending"
            # Simulate the external cleanup with the fixture's authorized
            # identity. A regular user cannot force-remove these finalizers.
            release = {"metadata": {"uid": ids.pop("lab-0-" + role), "finalizers": []}}
            it.request("PATCH", path(role), release, expect=(403,))
            it.request("PATCH", path(role), release, tls=tls)
            it.wait("route gone", lambda: it.get(path(role)) is None)
        rt.converged(1)
        assert not rt.status(0).get("removingRoutes")
        assert rt.status(0)["currentRevision"] != source
        for role in ROLES:
            assert not rt.status(0)[role].get("routeName")
            assert it.get(it.SERVICES + "/lab-0-" + role)["spec"]["selector"][it.PREFIX + "pod-uid"] == it.uid(pod)
        print("HTTPRoute deletion held selectors, revision and rollout until both UIDs were gone across restart")


if __name__ == "__main__":
    try:
        main()
    except Exception:
        if Path("operator.log").exists():
            print(Path("operator.log").read_text()[-1100:])
        raise
    finally:
        for proc in reversed(it.procs[:]):
            it.stop(proc)

#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Two real pilot processes, one Lease and the production admission CEL rules."""
import http.client
from pathlib import Path

import integration as lab


def metrics(port):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=4)
    try:
        c.request("GET", "/metrics")
        response = c.getresponse()
        assert response.status == 200
        return response.read().decode()
    finally:
        c.close()


def healthy(port):
    c = http.client.HTTPSConnection("127.0.0.1", port, context=lab.TLS, timeout=4)
    try:
        c.request("GET", "/healthz")
        return c.getresponse().status == 200
    finally:
        c.close()


def main():
    lab.start_api()
    first, second, a, b = lab.ports()
    instances = []
    for hook, port in ((first, a), (second, b)):
        proc = lab.spawn("ha", lab.BINARY, "operator", "--leader-election",
                         "--namespace=research", "--kubeconfig=operator.cfg",
                         "--worker-image=example.invalid/worker" + lab.DIGEST,
                         "--helper-image=example.invalid/pilot" + lab.DIGEST,
                         "--site-config=lab-site", "--interval=500ms",
                         f"--metrics-address=127.0.0.1:{port}",
                         f"--webhook-address=127.0.0.1:{hook}", "--tls-cert=localhost.pem",
                         "--tls-key=localhost.key")
        instances.append((proc, hook, port))
    lab.wait("two admission endpoints", lambda: healthy(first) and healthy(second))
    leader = lambda p: "pilot_leader 1" in metrics(p)
    lab.wait("elect exactly one writer", lambda: leader(a) != leader(b))
    elected, standby = instances if leader(a) else reversed(instances)
    assert "pilot_sync_total 0\n" in metrics(standby[2])
    lease = "/apis/coordination.k8s.io/v1/namespaces/pilot-system/leases/pilot-operator"
    old = lab.get(lease)["spec"]["holderIdentity"]
    # Route the API server to the surviving validator. It must enforce the
    # same protection before, during and after the lease changes hands.
    lab.HOOK = standby[1]
    lab.create(lab.SETS, lab.lab())
    lab.pending(0)
    lab.pending(1)
    lab.admission()
    original = lab.uid(lab.get(lab.PODS + "/lab-0"))
    lab.stop(elected[0])
    lab.request("DELETE", lab.PODS + "/lab-0", {"gracePeriodSeconds": 0}, (403,))
    lab.wait("standby acquired lease", lambda: leader(standby[2]), seconds=45)
    assert old != lab.get(lease)["spec"]["holderIdentity"]
    assert lab.uid(lab.get(lab.PODS + "/lab-0")) == original
    lab.wait("new writer active", lambda: "pilot_sync_total 0\n" not in metrics(standby[2]))
    assert "pilot_workers 2\n" in metrics(standby[2])
    assert "pilot_kubernetes_requests_total 0\n" not in metrics(standby[2])
    assert lab.get(lab.CORE + "/events")["items"]
    print("one Lease writer, two validators, standby admission and takeover passed")
    lab.stop(standby[0])
    lab.create(lab.SERVICES, {"metadata": {"name": "ordinary"}, "spec": {
        "ports": [{"port": 80}]}})
    lab.create(lab.CORE + "/configmaps", {"metadata": {"name": "ordinary"}})
    lab.create(lab.PODS, {"metadata": {"name": "unrelated"},
                           "spec": {"containers": [{"name": "test", "image": "example.invalid/test"}]}})
    lab.request("DELETE", lab.PODS + "/lab-0", {"gracePeriodSeconds": 0}, (500,))
    lab.request("DELETE", lab.SERVICES + "/lab-0-api", {}, (500,))
    lab.request("POST", lab.PODS + "/lab-0/eviction", {"kind": "Eviction", "apiVersion": "policy/v1",
                "metadata": {"name": "lab-0", "namespace": "research"}}, (500,))
    lab.request("POST", lab.PODS, {
        "metadata": {"name": "second-writer"},
        "spec": {"containers": [{"name": "other", "image": "example.invalid/other"}],
                 "volumes": [{"name": "data", "persistentVolumeClaim": {
                     "claimName": lab.get(lab.WORKERS + "/lab-0")["status"]["dataClaimName"]}}]},
    }, (500,))
    print("during outage unrelated writes passed, managed deletion, eviction and PVC claim failed closed")


if __name__ == "__main__":
    try:
        main()
    except Exception:
        if Path("ha.log").exists():
            print(Path("ha.log").read_text()[-1800:])
        raise
    finally:
        for child in reversed(lab.procs[:]):
            lab.stop(child)

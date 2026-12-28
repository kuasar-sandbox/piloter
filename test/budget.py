# SPDX-License-Identifier: Apache-2.0
"""Exercise cumulative ResourceQuota checks and retained Pod admission."""
from contextlib import ExitStack
from pathlib import Path

import integration as it
import retirement as rt
import rolling as roll

QUOTAS = it.CORE + "/resourcequotas"


def quota(name, key, used, limit):
    # This fixture has a real admission plugin, but no quota controller.
    hard = {key: str(limit)}
    it.create(QUOTAS, {"metadata": {"name": name}, "spec": {"hard": hard}})
    it.patch(QUOTAS + "/" + name + "/status",
             {"status": {"hard": hard, "used": {key: str(used)}}})


def blocked(name):
    def check():
        group = it.get(it.LAB)
        return any(c["reason"] == "Blocked" and ("ResourceQuota " + name + ":") in c["message"]
                   and c["observedGeneration"] == group["metadata"]["generation"]
                   for c in group.get("status", {}).get("conditions", []))
    it.wait("group quota " + name, check, 35)


def main():
    it.start_api()
    it.spawn("operator", it.BINARY, "operator", "--namespace=research", "--kubeconfig=operator.cfg",
             "--worker-image=" + rt.A, "--compatible-worker-images=" + rt.B,
             "--helper-image=example.invalid/piloter" + it.DIGEST, "--site-config=lab-site",
             "--interval=300ms", f"--webhook-address=127.0.0.1:{it.HOOK}",
             "--tls-cert=localhost.pem", "--tls-key=localhost.key")
    it.create("/api/v1/nodes", {"metadata": {"name": "source", "labels": {"example.com/kvm": "yes"}}})
    it.node_ready("True")
    # The helper init container receives these defaults at admission.
    it.create(it.CORE + "/limitranges", {"metadata": {"name": "init-defaults"}, "spec": {"limits": [
        {"type": "Container", "defaultRequest": {"cpu": "100m"}, "default": {"cpu": "200m"}}]}})
    quota("initial", "requests.cpu", 0, 9)
    group = it.create(it.SETS, it.lab())
    blocked("initial")
    assert not it.get(it.WORKERS)["items"]
    it.request("DELETE", QUOTAS + "/initial")
    pods = [it.pending(k)[0] for k in range(2)]
    it.admission()
    with ExitStack() as stack:
        histories, signals = [], []
        for k, pod in enumerate(pods):
            roll.provision(group, k)
            calls, signal = roll.start(stack, pod, 141 + k)
            histories.append(calls)
            signals.append(signal)
            rt.endpoints(pod)
        rt.converged(2)
        original = rt.status(0)["currentRevision"]
        service = it.SERVICES + "/lab-0-api"
        uid = it.uid(it.get(service))
        quota("full", "pods", 2, 2)

        def enforced():
            res = it.request("POST", it.PODS + "?dryRun=All", {
                "metadata": {"name": "quota-probe"},
                "spec": {"containers": [{"name": "probe", "image": "example.invalid/other"}]}}, (201, 403))
            return "exceeded quota" in res.get("message", "")
        it.wait("quota enforced", enforced)
        it.patch(it.LAB, {"spec": {"api": {"serviceTemplate": {"metadata": {
            "annotations": {"example.org/policy": "selected"}}}}}})
        rt.converged(2)
        current = rt.status(0)["currentRevision"]
        assert original != current and enforced() and uid == it.uid(it.get(service))
        assert it.get(service)["metadata"]["annotations"]["example.org/policy"] == "selected"
        it.request("DELETE", QUOTAS + "/full")
        print("Service-only revision kept Pod and Service identities at full Pod quota")

        def untouched():
            for k, pod in enumerate(pods):
                assert it.uid(it.get(it.PODS + f"/lab-{k}")) == it.uid(pod)
                assert rt.status(k)["currentRevision"] == current
                assert "/drain" not in histories[k] and "/seal" not in histories[k]
                assert roll.available(f"lab-{k}")

        # Current 2 x 8, target 2 x 12. Each dry-run fits at 28.
        # The second dry-run after changing the first needs 32.
        quota("cpu", "limits.cpu", 16, 28)
        it.patch(it.LAB, {"spec": {"resources": {"limits": {"cpu": "12"}}}})
        blocked("cpu")
        untouched()
        it.patch(it.LAB, {"spec": {"resources": {"limits": {"cpu": "8"}}}})
        rt.converged(2)
        it.request("DELETE", QUOTAS + "/cpu")
        print("new and replacing Pods checked against aggregate admitted CPU")

        maps = len(it.get(it.CORE + "/configmaps")["items"])
        secrets = len(it.get(it.CORE + "/secrets")["items"])
        quota("one-spare", "persistentvolumeclaims", 2, 3)
        it.patch(it.LAB, {"spec": {"image": rt.B}})
        blocked("one-spare")
        for prior, name, key, used, limit in (
            ("one-spare", "forward-only", "persistentvolumeclaims", 2, 4),
            ("forward-only", "class", "test.storageclass.storage.k8s.io/requests.storage", "400Gi", "1Ti"),
            ("class", "history", "configmaps", maps, maps + 1),
            ("history", "keys", "secrets", secrets, secrets + 3),
        ):
            quota(name, key, used, limit)
            it.request("DELETE", QUOTAS + "/" + prior)
            blocked(name)
            assert not rt.status(1).get("update")
            untouched()
        assert len(it.get(it.CORE + "/secrets")["items"]) == secrets
        print("PVC, return capacity, storage class, grant history and keys checked before publication")

        quota("enough", "persistentvolumeclaims", 2, 6)
        it.request("DELETE", QUOTAS + "/keys")
        op = rt.phase(1, "WaitingForRetirement")
        quota("late", "configmaps", maps, maps + 1)
        rt.act(1, "drain", op)
        blocked("late")
        untouched()
        it.patch(it.LAB, {"spec": {"image": rt.A}})
        rt.converged(2)
        it.patch(it.LAB, {"spec": {"replicas": 0}})
        blocked("late")
        assert not rt.status(1).get("update")
        untouched()
        print("late quota change rechecked at drain, shrink accounted for both retirement receipts")

        # Keep one retained claim and give the remaining Worker exactly
        # three slots for A, B and a fresh A. The return must not need a fifth.
        it.patch(it.LAB, {"spec": {"replicas": 2}})
        rt.converged(2)
        it.patch(it.LAB, {"spec": {"replicas": 1}})
        rt.stop(1, pods[1], signals[1])
        rt.converged(1)
        it.request("DELETE", QUOTAS + "/late")
        it.request("DELETE", QUOTAS + "/enough")
        quota("exact", "persistentvolumeclaims", 2, 4)
        claims = [rt.status(0)["dataClaimUID"]]
        pod, done = pods[0], signals[0]
        for j, image in enumerate((rt.B, rt.A)):
            it.patch(it.LAB, {"spec": {"image": image}})
            rt.stop(0, pod, done)
            pod = rt.next_pod(image)
            _, done = rt.candidate(group, stack, pod, 143 + j, True)
            rt.converged(1)
            claims.append(rt.status(0)["dataClaimUID"])
            assert int(it.get(QUOTAS + "/exact")["status"]["used"]["persistentvolumeclaims"]) == 3 + j
        assert rt.status(0)["currentRevision"] == current and len(set(claims)) == 3
        print("full A to B to A returned under exact quota using three distinct data generations")
        # A retired population has no remaining A to return to. A staged
        # start at B should need two fresh claims and no speculative A.
        it.patch(it.LAB, {"spec": {"replicas": 0}})
        rt.stop(0, pod, done)
        rt.converged(0)
        assert it.get(it.LAB)["status"]["currentRevision"] == current
        it.request("DELETE", QUOTAS + "/exact")
        quota("rebuild", "persistentvolumeclaims", 4, 6)
        it.patch(it.LAB, {"spec": {"image": rt.B}})
        it.patch(it.LAB, {"spec": {"replicas": 2}})
        for k in (0, 1):
            pod, _ = it.pending(k, expected_image=rt.B)
            roll.provision(group, k)
            roll.start(stack, pod, 146 + k)
            rt.endpoints(pod)
        rt.converged(2)
        assert not it.get(it.LAB)["status"].get("fromZero")
        assert int(it.get(QUOTAS + "/rebuild")["status"]["used"]["persistentvolumeclaims"]) == 6
        print("re-expansion after full retirement charged only the two new claims")


if __name__ == "__main__":
    try:
        main()
    except Exception:
        if Path("operator.log").exists():
            print(Path("operator.log").read_text()[-1200:])
        raise
    finally:
        for child in reversed(it.procs[:]):
            it.stop(child)

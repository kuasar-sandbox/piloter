# SPDX-License-Identifier: Apache-2.0
"""Exercise WorkerSet admission and pre-drain dry-run against kube-apiserver."""

import base64
import sys
from pathlib import Path

import integration as api

# Independent loopback address so this suite can run alongside rolling tests.
api.MANAGEMENT_IP = "127.0.0.87"


def invalid_templates():
    api.create(api.SETS, api.lab())
    api.pending(0)
    api.pending(1)
    api.admission()
    for spec in (
        {"resources": {"limit": {"cpu": "4", "memory": "8Gi"}}},
        {"template": {"spec": {"nodeSelectorr": {"dedicated": "yes"}}}},
        {"template": {"spec": {"containers": [{"name": "worker", "resouces": {}}]}}},
        {"template": {"spec": {"containers": [{"name": "metrics"}]}}},
        {"template": {"spec": {"initContainers": [{"name": "setup"}]}}},
        {"template": {"spec": {"containers": [{"name": "worker", "volumeMounts": [
            {"name": "missing", "mountPath": "/mnt/extra"}]}]}}},
        {"volumeClaimTemplate": {"spec": {"accessModes": []}}},
        {"volumeClaimTemplate": {"spec": {"resources": {"requests": {"storage": "0"}}}}},
        {"api": {"serviceTemplate": {"spec": {"ports": [{"name": "other", "port": 3000}]}}}},
        {"proxy": {"domainSuffix": "workers.example.com", "httpRouteTemplate": {"spec": {
            "parentRefs": [{"name": "gateway"}], "hostnames": ["other.example.com"]}}}},
        {"api": {"domainSuffix": "workers.example.com", "httpRouteTemplate": {"spec": {
            "parentRefs": [{"name": "gateway"}],
            "rules": [{"backendRefs": [{"name": "lab-1-api", "port": 3000}]}]}}}},
    ):
        api.request("PATCH", api.LAB + "?fieldValidation=Strict", {"spec": spec}, (403, 422))
    print("webhook rejected unknown fields, malformed auxiliaries, storage, ports and ordinal backends")


def private_site():
    # Check actual manifests and the site inputs prepared for each Pending
    # Worker. No external Store, kubelet or S3 endpoint is needed here.
    site = api.ROOT / "examples" / "private-site"
    api.kube("create", "configmap", "private-site", "--from-file=" + str(site / "conductor.yaml"))
    api.kube("create", "secret", "generic", "private-manifest", "--from-file=" + str(site / "manifest.yaml"))
    api.kube("label", "secret", "private-manifest", api.PREFIX + "site=true")
    api.kube("create", "-f", str(site / "worker-set.yaml"))
    for name in ("private-0", "private-1"):
        pod = api.wait(name, lambda: api.get(api.PODS + "/" + name))
        secret = pod["metadata"]["annotations"][api.PREFIX + "runtime-secret"]
        files = api.get(api.CORE + "/secrets/" + secret)["data"]
        for file in ("conductor.yaml", "manifest.yaml"):
            assert base64.b64decode(files[file]) == (site / file).read_bytes()
    print("private site ConfigMap and labeled Secret combined for both Pending Workers")


def hold_serving_worker(pod, calls):
    group = api.SETS + "/bound"
    worker = api.WORKERS + "/bound-0"
    revision = api.get(worker)["spec"]["revisionName"]
    configmaps = api.CORE + "/configmaps"
    binding = "bound-" + api.uid(api.get(group)) + "-"
    generation = api.get(worker)["status"]["activeDataGeneration"]
    marker = configmaps + "/" + binding + "0-" + generation
    assert api.get(marker)["data"]["generation"] == generation
    api.request("DELETE", marker, expect=(403,))
    pins = api.get(group)["metadata"]["annotations"]
    image_pin = pins[api.PREFIX + "image-pin"]
    api.request("POST", configmaps, {"metadata": {"name": binding + "1"}}, (403,))

    def state(reason, message=""):
        x = api.get(group)
        return any(c["type"] == "Ready" and c["reason"] == reason and message in c["message"]
                   and c["observedGeneration"] == x["metadata"]["generation"]
                   for c in x["status"]["conditions"])

    def unchanged():
        assert api.uid(api.get(api.BOUND)) == api.uid(pod)
        assert api.get(worker)["spec"]["revisionName"] == revision
        assert api.get(worker)["status"]["currentRevision"] == revision
        assert api.get(group)["metadata"]["annotations"][api.PREFIX + "image-pin"] == image_pin
        assert api.get(marker)["data"]["generation"] == generation
        assert "/drain" not in calls
        api.selectors(api.uid(pod))

    site = configmaps + "/lab-site"
    api.patch(group, {"spec": {"volumeClaimTemplate": {"spec": {"storageClassName": "missing-test"}}}})
    api.wait("missing storage class", lambda: state("Blocked", "StorageClass"))
    unchanged()
    api.patch(group, {"spec": {"volumeClaimTemplate": {"spec": {"storageClassName": "test"}}}})
    api.wait("restore storage class", lambda: state("Available"))
    unknown = "example.invalid/node-infra@sha256:" + "2" * 64
    api.patch(group, {"spec": {"image": unknown}})
    api.wait("unapproved digest", lambda: state("InvalidSpec", "compatibility"))
    unchanged()
    api.patch(group, {"spec": {"image": None}})
    api.wait("restore approved digest", lambda: state("Available"))
    unchanged()
    for name, data, key in (
        ("conductor.yaml", "paths: {db_path: /tmp/unretained.db}", "db_path"),
        ("proxy.yaml", "config_socket: /run/other.sock", "config_socket"),
    ):
        api.patch(site, {"data": {name: data}})
        api.wait("reject site " + key, lambda: state("InvalidSpec", key))
        unchanged()
        api.patch(site, {"data": {name: None}})
        api.wait("recover site " + key, lambda: state("Available"))

    # A site that fits in its own ConfigMap can exceed the Secret limit
    # when the controller adds the per-Worker credentials and override.
    original = api.get(site)["data"]["manifest.yaml"]
    api.patch(site, {"data": {"manifest.yaml": "key: " + "x" * (1024 * 1024 - 100)}})
    api.wait("assembled runtime Secret dry-run", lambda: state("Blocked", "runtime Secret dry-run"))
    unchanged()
    api.patch(site, {"data": {"manifest.yaml": original}})
    api.wait("restore small site", lambda: state("Available"))

    api.patch(group, {"spec": {"template": {"spec": {"nodeSelector": {"example.com/kvm": "missing"}}}}})
    api.wait("impossible placement", lambda: state("Blocked", "no schedulable Node"))
    unchanged()
    api.patch(group, {"spec": {"template": {"spec": {"nodeSelector": {"example.com/kvm": "yes"}}}}})
    api.wait("recover placement", lambda: state("Available"))

    # These use legal fields with invalid combinations. The native API, not
    # Pilot's local decoder, must reject them before a revision is dispatched.
    invalid = {"template": {"spec": {"containers": [{"name": "extra", "image": "example.invalid/extra" + api.DIGEST,
               "livenessProbe": {"tcpSocket": {"port": 8081}, "httpGet": {"port": 8081}}}]}}}
    api.patch(group, {"spec": invalid})
    api.wait("native Pod dry-run", lambda: state("Blocked", "Pod dry-run"))
    unchanged()
    api.patch(group, {"spec": {"template": {"spec": {"containers": None}},
                             "resources": {"requests": {"cpu": "7"}},
                             "api": {"serviceTemplate": {"spec": {"sessionAffinity": "Broken"}}}}})
    api.wait("native Service dry-run", lambda: state("Blocked", "Service bound-0-api dry-run"))
    unchanged()
    if api.GATEWAY_CRD:
        api.patch(group, {"spec": {"api": {"serviceTemplate": {"spec": {"sessionAffinity": None}},
            "httpRouteTemplate": {"spec": {"rules": [{"matches": [
                {"path": {"type": "Invalid", "value": "/"}}]}]}}}}})
        api.wait("native HTTPRoute dry-run", lambda: state("Blocked", "HTTPRoute bound-0-api dry-run"))
        unchanged()
        # A valid port change combined with a bad *other* endpoint must
        # not partially modify either live Service or route.
        api.patch(group, {"spec": {
            "api": {"httpRouteTemplate": {"spec": {"rules": None}},
                    "serviceTemplate": {"spec": {"ports": [
                        {"name": "api", "port": 8181, "targetPort": 3000}]}}},
            "proxy": {"serviceTemplate": {"spec": {"sessionAffinity": "Broken"}}}}})
        api.wait("preflight both endpoints", lambda: state("Blocked", "Service bound-0-proxy dry-run"))
        assert api.get(api.SERVICES + "/bound-0-api")["spec"]["ports"][0]["port"] == 8080
        assert api.get(api.ROUTES + "/bound-0-api")["spec"]["rules"][0]["backendRefs"][0]["port"] == 8080
        unchanged()
        api.patch(group, {"spec": {
            "api": {"serviceTemplate": {"spec": {"ports": [
                        {"name": "api", "port": 8080, "targetPort": 3000}]}},
                    "httpRouteTemplate": {"spec": {"parentRefs": [{"name": "missing"}]}}},
            "proxy": {"serviceTemplate": {"spec": {"sessionAffinity": None}}}}})
        api.wait("unverified Gateway", lambda: state("Blocked", "Gateway research/missing"))
        assert api.get(api.ROUTES + "/bound-0-proxy")
        assert api.get(api.ROUTES + "/bound-0-api")["spec"]["parentRefs"][0]["name"] == "pilot"
        unchanged()

    api.patch(group, {"spec": {"resources": {"requests": None},
        "api": {"serviceTemplate": {"spec": {"sessionAffinity": None}},
                "httpRouteTemplate": {"spec": {"rules": None, "parentRefs": [
                    {"name": "pilot", "namespace": "pilot-system", "sectionName": "https"}]}}
                if api.GATEWAY_CRD else None}}})
    api.wait("recover revision", lambda: state("Available"))
    unchanged()
    api.patch(group, {"spec": {"template": {"spec": {"terminationGracePeriodSeconds": 420}}}})
    api.wait("explicit default is a no-op", lambda: state("Available"))
    unchanged()
    print("invalid candidates and equivalent inputs preserved pins, revision, selectors, binding and Pod UID")


def main():
    api.start_api()
    api.operator(webhook=True)
    invalid_templates()
    pod = api.bind()
    api.pod_status(pod)
    with api.management(pod) as (calls, _):
        slices = api.provide_slices(pod)
        if api.GATEWAY_CRD:
            api.gateway(slices)
        api.wait("serving Worker", lambda: api.get(api.WORKERS + "/bound-0")["status"].get("currentRevision"))
        hold_serving_worker(pod, calls)
    private_site()


if __name__ == "__main__":
    try:
        main()
    except Exception:
        for name in ("operator.log", "apiserver.log"):
            if Path(name).exists():
                print(Path(name).read_text()[-1400:], file=sys.stderr)
        raise
    finally:
        for proc in reversed(api.procs[:]):
            api.stop(proc)

# SPDX-License-Identifier: Apache-2.0
"""Exercise the built operator against a disposable API server.

Run via setup.sh. No kubelet, scheduler, CSI driver, or garbage collector runs
here. The fixture explicitly provides binding, status and orphan cleanup.
"""
import base64
import contextlib
import http.client
import http.server
import json
import os
from pathlib import Path
import socket
import ssl
import subprocess
import sys
import threading
import time

ROOT = Path(__file__).resolve().parents[1]
BINARY = sys.argv[1]
GROUP = "pilot.kuasar-sandbox.io"
PREFIX = GROUP + "/"
CORE = "/api/v1/namespaces/research"
PILOT = "/apis/" + GROUP + "/v1alpha1/namespaces/research"
SETS, WORKERS = PILOT + "/workersets", PILOT + "/workers"
PODS, SERVICES = CORE + "/pods", CORE + "/services"
LAB = SETS + "/lab"
DIGEST = "@sha256:" + "1" * 64
procs = []


def ports():
    with contextlib.ExitStack() as stack:
        sockets = [stack.enter_context(socket.socket()) for _ in range(4)]
        for item in sockets:
            item.bind(("127.0.0.1", 0))
        return [item.getsockname()[1] for item in sockets]


CLIENT, PEER, API, HOOK = ports()
URL = f"https://127.0.0.1:{API}"
TLS = ssl.create_default_context(cafile="ca.pem")
TLS.load_cert_chain("client.pem", "client.key")


def spawn(log, *args):
    with open(log + ".log", "ab") as out:
        proc = subprocess.Popen(args, stdout=out, stderr=subprocess.STDOUT)
    procs.append(proc)
    return proc


def stop(proc):
    proc.terminate()
    try:
        proc.wait(timeout=8)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait()
    procs.remove(proc)


def wait(label, condition, seconds=25):
    start = time.monotonic()
    while time.monotonic() - start < seconds:
        for proc in procs:
            if proc.poll() is not None:
                raise RuntimeError(f"{proc.args[0]} exited with {proc.returncode}")
        try:
            value = condition()
        except (ConnectionRefusedError, http.client.RemoteDisconnected):
            value = None
        if value:
            return value
        time.sleep(0.2)
    for item in get(SETS)["items"]:
        print(item["metadata"]["name"], item.get("status", {}).get("conditions", []), file=sys.stderr)
    raise TimeoutError(label)


def request(method, path, value=None, expect=(200, 201, 202), tls=TLS):
    conn = http.client.HTTPSConnection("127.0.0.1", API, context=tls, timeout=8)
    kind = "application/merge-patch+json" if method == "PATCH" else "application/json"
    body = None if value is None else json.dumps(value)
    try:
        conn.request(method, path, body, {"Content-Type": kind})
        reply = conn.getresponse()
        data = reply.read()
        if reply.status not in expect:
            raise AssertionError((method, path, reply.status, data[:350]))
        if reply.status == 404:
            return None
        if path == "/readyz":
            return reply.status == 200
        return json.loads(data)
    finally:
        conn.close()


def get(path):
    return request("GET", path, expect=(200, 404))


def create(path, obj):
    return request("POST", path, obj)


def patch(path, changes):
    return request("PATCH", path, changes)


def uid(obj):
    return obj["metadata"]["uid"]


def kube(*args):
    return subprocess.check_output(
        ["kubectl", "--kubeconfig=client.cfg", "--cache-dir=cache", *args],
        text=True, timeout=25,
    ).strip()


def start_api():
    urls = [f"http://127.0.0.1:{p}" for p in (CLIENT, PEER)]
    spawn("etcd", "etcd", "--data-dir=state",
          "--listen-client-urls=" + urls[0], "--advertise-client-urls=" + urls[0],
          "--listen-peer-urls=" + urls[1], "--initial-advertise-peer-urls=" + urls[1],
          "--initial-cluster=default=" + urls[1])
    spawn("apiserver", "kube-apiserver", "--etcd-servers=" + urls[0],
          "--bind-address=127.0.0.1", "--advertise-address=192.0.2.1",
          "--secure-port=" + str(API), "--service-cluster-ip-range=10.231.0.0/16",
          "--authorization-mode=RBAC", "--client-ca-file=ca.pem",
          "--tls-cert-file=localhost.pem", "--tls-private-key-file=localhost.key",
          "--service-account-key-file=sa.pub", "--service-account-signing-key-file=sa.key",
          "--service-account-issuer=https://kubernetes.default.svc", "--cert-dir=certs",
          "--allow-privileged=true")
    wait("apiserver ready", lambda: request("GET", "/readyz", expect=(200, 500, 503)))
    for user in ("operator", "client"):
        cfg = {
            "apiVersion": "v1", "kind": "Config",
            "clusters": [{"name": "test", "cluster": {
                "server": URL, "certificate-authority": "ca.pem"}}],
            "contexts": [{"name": "test", "context": {
                "cluster": "test", "user": user, "namespace": "research"}}],
            "users": [{"name": user, "user": {"client-certificate": user + ".pem",
                                               "client-key": user + ".key"}}],
            "current-context": "test",
        }
        Path(user + ".cfg").write_text(json.dumps(cfg))
    print("apiserver", get("/version")["gitVersion"])
    kube("create", "-f", str(ROOT / "config/crds.yaml"))
    kube("wait", "--for=condition=Established", "crd/workers." + GROUP,
         "crd/workersets." + GROUP, "--timeout=15s")
    for ns in ("research", "outside", "pilot-system"):
        create("/api/v1/namespaces", {"metadata": {"name": ns}})
        create("/api/v1/namespaces/" + ns + "/serviceaccounts", {"metadata": {"name": "default"}})
    for class_name in ("test", "other-test"):
        create("/apis/storage.k8s.io/v1/storageclasses", {
            "apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "metadata": {"name": class_name},
            "provisioner": "test.example.com", "volumeBindingMode": "WaitForFirstConsumer"})
    manifest = (ROOT / "config/operator.yaml").read_text().replace("MANAGED_NAMESPACE", "research")
    manifest = manifest.replace("PILOT_IMAGE", "example.invalid/piloter" + DIGEST)
    manifest = manifest.replace("HELPER_IMAGE", "example.invalid/piloter" + DIGEST)
    manifest = manifest.replace("QUALIFIED_IMAGES", "")
    manifest = manifest.replace("WORKER_IMAGE", "example.invalid/node-infra" + DIGEST)
    Path("install.yaml").write_text(manifest)
    kube("create", "-f", "install.yaml")
    operator_tls = ssl.create_default_context(cafile="ca.pem")
    operator_tls.load_cert_chain("operator.pem", "operator.key")
    request("GET", "/api/v1/namespaces/outside/secrets", expect=(403,), tls=operator_tls)
    create(CORE + "/configmaps", {"metadata": {"name": "lab-site"},
                                    "data": {"manifest.yaml": "test: true\n"}})


def operator(webhook=False):
    flags = [BINARY, "operator", "--namespace=research", "--kubeconfig=operator.cfg",
             "--worker-image=example.invalid/node-infra" + DIGEST,
             "--helper-image=example.invalid/piloter" + DIGEST,
             "--site-config=lab-site", "--interval=300ms"]
    if webhook:
        flags.extend([f"--webhook-address=127.0.0.1:{HOOK}", "--tls-cert=localhost.pem",
                      "--tls-key=localhost.key"])
    return spawn("operator", *flags)


def lab():
    return {
        "apiVersion": GROUP + "/v1alpha1", "kind": "WorkerSet",
        "metadata": {"name": "lab"},
        "spec": {
            "replicas": 2,
            "resources": {"limits": {"cpu": "8", "memory": "24Gi"}},
            "template": {"spec": {"nodeSelector": {"example.com/kvm": "yes"}}},
            "volumeClaimTemplate": {"spec": {"storageClassName": "test",
                "accessModes": ["ReadWriteOnce"], "resources": {"requests": {"storage": "200Gi"}}}},
        },
    }


def pending(ordinal, expected_image=None):
    name = f"lab-{ordinal}"
    pod = wait(name + " Pod", lambda: get(PODS + "/" + name))
    worker = wait(name + " Worker", lambda: get(WORKERS + "/" + name))
    assert uid(worker) == pod["metadata"]["ownerReferences"][0]["uid"]
    spec = pod["spec"]
    assert spec["nodeSelector"]["example.com/kvm"] == "yes"
    assert spec["restartPolicy"] == "Never"
    assert spec["terminationGracePeriodSeconds"] == 420
    main = spec["containers"][0]
    if expected_image is None:
        assert main["image"].endswith(DIGEST)
    else:
        assert main["image"] == expected_image
    assert main["resources"]["limits"] == main["resources"]["requests"]
    assert main["readinessProbe"]["exec"]["command"][-1] == "health"
    assert not pod["metadata"]["annotations"].get(PREFIX + "authorized")
    for role, port in (("api", 3000), ("proxy", 3001)):
        svc = get(SERVICES + "/" + name + "-" + role)
        assert svc["spec"]["clusterIP"] == "None"
        assert svc["spec"]["ports"][0]["port"] == port
        assert svc["spec"]["selector"][PREFIX + "pod-uid"] == "pending"
    return pod, worker


def collect_services(name, worker):
    # There is no kube-controller-manager here. Simulate GC only after the
    # Worker is gone and only for Services tied to its recorded UID.
    assert get(WORKERS + "/" + name) is None
    for role in ("api", "proxy"):
        path = SERVICES + "/" + name + "-" + role
        old = get(path)
        if old:
            assert old["metadata"]["ownerReferences"][0]["uid"] == uid(worker)
            request("DELETE", path, {"preconditions": {"uid": uid(old)}})


def slot(name):
    claim = wait("data claim for " + name, lambda:
                 get(WORKERS + "/" + name).get("status", {}).get("dataClaimName"))
    return claim.removeprefix("data-")


def scale_zero(name):
    path = SETS + "/" + name
    patch(path, {"spec": {"replicas": 0}})
    wait("scale to zero", lambda: any(c["reason"] == "ScaledToZero"
         for c in get(path).get("status", {}).get("conditions", [])), 120)


def scaling():
    other = create(SETS.replace("research", "outside"), lab())
    group = create(SETS, lab())
    neighbor = lab()
    neighbor["metadata"]["name"] = "other"
    neighbor["spec"]["replicas"] = 1
    adjacent = create(SETS, neighbor)
    peer = wait("another set's ordinal zero", lambda: get(PODS + "/other-0"))
    zero, _ = pending(0)
    one, old_worker = pending(1)
    assert uid(zero) != uid(one)
    scoped_access(zero)
    assert get(PODS.replace("research", "outside") + "/lab-0") is None
    assert get(SETS.replace("research", "outside") + "/lab")["metadata"]["uid"] == uid(other)
    claim = CORE + "/persistentvolumeclaims/data-" + slot("lab-1")
    key = CORE + "/secrets/key-" + slot("lab-1")
    identity = uid(get(claim)), uid(get(key))
    for prefix in ("/persistentvolumeclaims/data-", "/secrets/key-"):
        assert uid(get(CORE + prefix + slot("other-0"))) != uid(get(CORE + prefix + slot("lab-0")))
    print("two Pending Workers with distinct Pods, budgets, PVCs and Services")
    kube("scale", "workerset/lab", "--replicas=1")
    wait("retire lab-1", lambda: get(WORKERS + "/lab-1") is None)
    assert get(PODS + "/lab-1") is None
    assert uid(get(PODS + "/lab-0")) == uid(zero)
    collect_services("lab-1", old_worker)
    # A different owner already occupies the canonical name. Never adopt or replace it.
    collision = create(PODS, {"metadata": {"name": "lab-1"}, "spec": {"containers": [
        {"name": "unrelated", "image": "example.invalid/unrelated"},
    ]}})
    kube("scale", "workerset/lab", "--replicas=2")
    wait("reject foreign Pod", lambda: reason("lab-1") == "Blocked")
    assert uid(get(PODS + "/lab-1")) == uid(collision)
    request("DELETE", PODS + "/lab-1", {"preconditions": {"uid": uid(collision)}})
    replacement, new_worker = pending(1)
    assert uid(one) != uid(replacement) and uid(old_worker) != uid(new_worker)
    assert (uid(get(claim)), uid(get(key))) == identity
    assert uid(get(CORE + "/persistentvolumeclaims/data-" + slot("lab-1"))) != identity[0]
    assert uid(get(CORE + "/secrets/key-" + slot("lab-1"))) != identity[1]
    request("DELETE", PODS + "/lab-1", {"preconditions": {"uid": uid(one)}}, (409,))
    assert uid(get(PODS + "/lab-1")) == uid(replacement)
    assert uid(get(PODS + "/other-0")) == uid(peer)
    # Even a never-granted Pod can already own a WFFC claim.
    old_slot = slot("other-0")
    patch(SETS + "/other", {"spec": {"volumeClaimTemplate": {"spec": {"storageClassName": "other-test"}}}})
    wait("new claim with same image", lambda: (p := get(PODS + "/other-0")) and uid(p) != uid(peer))
    assert slot("other-0") != old_slot
    assert get(CORE + "/persistentvolumeclaims/data-" + slot("other-0"))["spec"]["storageClassName"] == "other-test"
    scale_zero("other")
    request("DELETE", SETS + "/other")
    wait("independent set retirement", lambda: get(SETS + "/other") is None)
    assert uid(get(PODS + "/lab-0")) == uid(zero)
    print("2 -> 1 -> 2 retained claim/key, isolated the adjacent set and rejected stale UID deletion")
    return zero, replacement


def reason(name):
    status = (get(WORKERS + "/" + name) or {}).get("status", {})
    return next((c["reason"] for c in status.get("conditions", [])
                 if c["type"] == "Ready"), None)


def admission():
    def healthy():
        conn = http.client.HTTPSConnection("127.0.0.1", HOOK, context=TLS, timeout=3)
        try:
            conn.request("GET", "/healthz")
            return conn.getresponse().status == 200
        finally:
            conn.close()
    wait("admission health", healthy)
    # Keep the shipped rules and namespace scope. The fixture has no DNS or
    # Service dataplane, so point the webhook directly at the test process.
    manifest = (ROOT / "config/admission.yaml").read_text().replace("MANAGED_NAMESPACE", "research")
    manifest = manifest.replace("CA_BUNDLE", base64.b64encode(Path("ca.pem").read_bytes()).decode())
    manifest = manifest.replace(
        "service: {namespace: pilot-system, name: pilot-admission, path: /validate, port: 443}",
        f"url: https://127.0.0.1:{HOOK}/validate")
    Path("admission.yaml").write_text(manifest)
    kube("create", "-f", "admission.yaml")
    member = WORKERS + "/lab-0"
    pod = PODS + "/lab-0"

    def enforced():
        res = request("PATCH", member + "?dryRun=All", {
            "metadata": {"annotations": {PREFIX + "maintenance": "invalid"}}}, (200, 403))
        return res.get("code") == 403 and "managed" in res["message"]

    wait("admission webhook in effect", enforced)
    request("DELETE", pod, {"gracePeriodSeconds": 0}, (403,))
    request("POST", pod + "/eviction", {"kind": "Eviction", "apiVersion": "policy/v1",
            "metadata": {"name": "lab-0", "namespace": "research"}}, (403,))
    request("PATCH", pod, {"metadata": {"annotations": {PREFIX + "authorized": "bad"}}}, (403,))
    request("PATCH", LAB, {"spec": {"template": {"spec": {"hostPID": True}}}}, (403,))
    request("PATCH", SERVICES + "/lab-0-api", {"spec": {"selector": {"extra": "test"}}}, (403,))
    request("POST", PODS, {
        "metadata": {"name": "second-writer"},
        "spec": {"containers": [{"name": "other", "image": "example.invalid/other"}],
                 "volumes": [{"name": "data", "persistentVolumeClaim": {
                     "claimName": "data-" + slot("lab-0")}}]},
    }, (403,))
    assert "deletionTimestamp" not in get(pod)["metadata"]
    print("webhook rejects invalid template, permit forgery, direct deletion and eviction")


def maintenance(zero, one):
    member = WORKERS + "/lab-0"
    same = uid(get(member))
    patch(member, {"metadata": {"annotations": {PREFIX + "maintenance": "true"}}})
    wait("stop a single worker", lambda: reason("lab-0") == "Maintenance")
    assert get(PODS + "/lab-0") is None and uid(get(member)) == same
    patch(member, {"metadata": {"annotations": {PREFIX + "maintenance": None}}})
    new, worker = pending(0)
    assert uid(new) != uid(zero) and uid(worker) == same
    assert uid(get(PODS + "/lab-1")) == uid(one)
    print("maintenance preserves Worker UID and leaves the other ordinal running")


# Kubernetes rejects loopback addresses on EndpointSlices. Use a simulated
# dual-stack Pod's second address for discovery, leaving TLS on loopback.
MANAGEMENT_IP = "127.0.0.1"
BACKEND_IP = "2001:db8::35"
BOUND = PODS + "/bound-0"
NODE = "/api/v1/nodes/source"


def node_ready(value):
    # No node controller in envtest to remove the bootstrap NotReady taint.
    if value == "True":
        patch(NODE, {"spec": {"taints": None}})
    patch(NODE + "/status", {"status": {"capacity": {"cpu": "64", "memory": "256Gi"}, "allocatable": {"cpu": "64", "memory": "256Gi"}, "conditions": [{"type": "Ready", "status": value}]}})


def bind():
    fixture = lab()
    fixture["metadata"]["name"] = "bound"
    fixture["spec"].update({"replicas": 1, "egress": {"areas": [{"vni": 8}]}})
    if GATEWAY_CRD:
        external(fixture)
    group = create(SETS, fixture)
    if GATEWAY_CRD:
        wait("candidate host conflict", lambda: any("outside/conflict" in c["message"]
             for c in get(SETS + "/bound").get("status", {}).get("conditions", [])))
        assert get(BOUND) is None and get(ROUTES + "/bound-0-proxy") is None
        request("DELETE", ROUTES.replace("research", "outside") + "/conflict")
    pod = wait("bound Worker Pod", lambda: get(BOUND))
    name = "data-" + slot("bound-0")
    pvc = CORE + "/persistentvolumeclaims/" + name
    claim = get(pvc)
    create("/api/v1/nodes", {"metadata": {"name": "source", "labels": {"example.com/kvm": "yes"}}})
    node_ready("True")
    create(BOUND + "/binding", {
        "kind": "Binding", "apiVersion": "v1", "metadata": {"name": "bound-0"},
        "target": {"kind": "Node", "name": "source"},
    })
    pod_status(pod, ready=False)
    wait("binding gate", lambda: reason("bound-0") == "Binding")
    assert not get(BOUND)["metadata"]["annotations"].get(PREFIX + "authorized")
    path = "/api/v1/persistentvolumes"
    create(path, {"metadata": {"name": "storage"}, "spec": {
        "capacity": {"storage": "200Gi"}, "accessModes": ["ReadWriteOnce"],
        "csi": {"driver": "test.example.com", "volumeHandle": "unique"},
        "storageClassName": "test", "claimRef": {"uid": uid(claim), "name": name,
            "namespace": "research", "apiVersion": "v1", "kind": "PersistentVolumeClaim"},
    }})
    patch(path + "/storage/status", {"status": {"phase": "Bound"}})
    patch(pvc, {"spec": {"volumeName": "storage"}})
    patch(pvc + "/status", {"status": {"phase": "Bound"}})
    wait("grant", lambda: get(BOUND)["metadata"]["annotations"].get(PREFIX + "authorized") == uid(pod))
    assert get(WORKERS + "/bound-0")["status"]["authorizedPodUID"] == uid(pod)
    print("permit issued only after simulated scheduler and PVC/PV binding")
    return pod


@contextlib.contextmanager
def management(pod):
    # Only the node's replies are synthetic. Exercise the operator's real TLS
    # client with the certificate, bearer and Pod UID it provisioned.
    secret = pod["metadata"]["annotations"][PREFIX + "runtime-secret"]
    data = get(CORE + "/secrets/" + secret)["data"]
    for key in ("tls.crt", "tls.key"):
        Path(key).write_bytes(base64.b64decode(data[key]))
    token = base64.b64decode(data["token"]).decode()
    drained = threading.Event()
    calls = []

    class Agent(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            if (self.headers.get("X-Pod-UID") != uid(pod)
                    or self.headers.get("Authorization") != "Bearer " + token):
                self.send_error(403)
                return
            calls.append(self.path)
            previous = next((a for a in reversed(calls[:-1]) if a in ("/resume", "/drain", "/seal")), None)
            current = {"/seal": "sealed", "/drain": "draining"}.get(previous, "running")
            phase = {"/status": current, "/drain": "draining", "/seal": "sealed",
                     "/resume": "running", "/health": "running"}.get(self.path)
            if self.path.startswith("/reload/"):
                phase = "applied"
            if not phase:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("X-Pod-UID", uid(pod))
            self.end_headers()
            self.wfile.write(json.dumps({"phase": phase, "drained": drained.is_set()}).encode())

    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain("tls.crt", "tls.key")
    with http.server.HTTPServer((MANAGEMENT_IP, 9444), Agent) as server:
        server.socket = ctx.wrap_socket(server.socket, server_side=True)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield calls, drained
        finally:
            server.shutdown()
            thread.join()


def pod_status(pod, terminated=False, ready=True, cid="containerd://simulated"):
    ready = ready and not terminated
    state = {"running": {"startedAt": "2024-01-01T00:00:00Z"}}
    if terminated:
        state = {"terminated": {"exitCode": 0, "reason": "Completed", "containerID": cid,
                                "finishedAt": "2024-01-01T00:10:00Z"}}
    patch(BOUND + "/status", {"status": {
        "phase": "Succeeded" if terminated else "Running", "podIP": MANAGEMENT_IP,
        "podIPs": [{"ip": MANAGEMENT_IP}, {"ip": BACKEND_IP}],
        "initContainerStatuses": [{
            "name": init["name"], "image": init["image"], "imageID": "test://helper",
            "containerID": "containerd://" + init["name"], "ready": True, "restartCount": 0,
            "state": {"terminated": {"containerID": "containerd://" + init["name"],
                        "exitCode": 0, "reason": "Completed", "finishedAt": "2024-01-01T00:00:00Z"}},
        } for init in pod["spec"]["initContainers"]],
        "conditions": [{"type": "Ready", "status": str(ready)}],
        "containerStatuses": [{
            "name": "worker", "containerID": cid, "ready": ready, "restartCount": 0,
            "image": pod["spec"]["containers"][0]["image"], "imageID": "test://worker",
            "state": state,
        }],
    }})


def selectors(expected):
    for role in ("api", "proxy"):
        svc = get(SERVICES + "/bound-0-" + role)
        assert svc["spec"]["selector"][PREFIX + "pod-uid"] == expected


def lifecycle():
    pod = bind()
    pod_status(pod)
    wait("management unavailable", lambda: reason("bound-0") == "RecoveryBlocked")
    selectors("pending")
    with management(pod) as (calls, drained):
        wait("TLS availability", lambda: reason("bound-0") == "Available")
        selectors(uid(pod))
        slices = provide_slices(pod)
        if GATEWAY_CRD:
            gateway(slices)
        first = get(WORKERS + "/bound-0")["status"]["egress"]["appliedAreasRevision"]
        assert "/status" in calls and "/reload/" + first in calls
        patch(SETS + "/bound", {"spec": {"egress": {"areas": [{"vni": 9}]}}})
        wait("reload", lambda: get(WORKERS + "/bound-0")["status"]["egress"].get("vnis") == [9])
        assert uid(get(BOUND)) == uid(pod)
        pod_status(pod, cid="containerd://mismatch")
        wait("wrong container ID", lambda: reason("bound-0") == "RecoveryBlocked")
        selectors("pending")
        pod_status(pod)
        wait("original container ID", lambda: reason("bound-0") == "Available")
        node_ready("Unknown")
        wait("fence unavailable Node", lambda: reason("bound-0") == "RecoveryBlocked")
        selectors("pending")
        node_ready("True")
        wait("recover original Node", lambda: reason("bound-0") == "Available")
        selectors(uid(pod))
        print("TLS management, Area reload and Node loss/recovery passed with simulated status")
        wait("hot revision confirmed before next fault", lambda:
             not get(WORKERS + "/bound-0")["status"].get("update") and
             any(c["type"] == "Available" and c["status"] == "True"
                 for c in get(WORKERS + "/bound-0")["status"]["conditions"]))
        endpoints, attachment = protect_old_execution(pod)
        patch(SETS + "/bound", {"spec": {"resources": {"requests": {"cpu": "7"}}}})
        wait("hold drain", lambda: reason("bound-0") == "Draining")
        assert "/drain" in calls and "/seal" not in calls
        assert "deletionTimestamp" not in get(BOUND)["metadata"]
        drained.set()
        wait("old endpoint gate", lambda: reason("bound-0") == "RemovingEndpoints")
        assert "deletionTimestamp" not in get(BOUND)["metadata"]
        for path in slices:
            request("DELETE", path)
        request("DELETE", endpoints)
        wait("sealed delete", lambda: get(BOUND)["metadata"].get("deletionTimestamp"))
        selectors("pending")
        assert "/seal" in calls and not get(BOUND)["metadata"]["annotations"].get(PREFIX + "authorized")
        wait("termination gate", lambda: reason("bound-0") == "RecoveryBlocked")
        pod_status(pod, terminated=True)
        # No kubelet runs in this fixture. Shorten the grace period after
        # it would have reported a trustworthy terminal state.
        operator_tls = ssl.create_default_context(cafile="ca.pem")
        operator_tls.load_cert_chain("operator.pem", "operator.key")
        request("DELETE", BOUND, {"gracePeriodSeconds": 0, "preconditions": {"uid": uid(pod)}},
                tls=operator_tls)
        replace_after_detachment(pod, attachment)
        original = get(BOUND)
        force_exit()
        wait("finalize after verified exit", lambda: (get(BOUND) or {}).get("metadata", {}).get("uid") != uid(original))
        print("drain, seal, permit revocation, terminal status and finalizer release passed")


ROUTES = "/apis/gateway.networking.k8s.io/v1/namespaces/research/httproutes"
GATEWAY_CRD = os.environ.get("PILOT_GATEWAY_CRD")


def external(fixture):
    kube("create", "-f", GATEWAY_CRD)
    kube("wait", "--for=condition=Established", "crd/httproutes.gateway.networking.k8s.io",
         "--timeout=15s")
    gw_path = "/apis/gateway.networking.k8s.io/v1/namespaces/pilot-system/gateways"
    crds = "/apis/apiextensions.k8s.io/v1/customresourcedefinitions"
    group = "gateway.networking.k8s.io"
    if not get(crds + "/gateways." + group):
        create(crds, {"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
               "metadata": {"name": "gateways." + group, "annotations": {
               "api-approved.kubernetes.io": "unapproved, test fixture only"}}, "spec": {
               "group": group, "scope": "Namespaced",
               "names": {"kind": "Gateway", "plural": "gateways", "singular": "gateway"},
               "versions": [{"name": "v1", "served": True, "storage": True,
                             "schema": {"openAPIV3Schema": {"type": "object",
                             "x-kubernetes-preserve-unknown-fields": True}}}]}})
        kube("wait", "--for=condition=Established", "crd/gateways." + group, "--timeout=15s")
    create(gw_path, {"apiVersion": group + "/v1", "kind": "Gateway", "metadata": {"name": "pilot"},
           "spec": {"listeners": [{"name": "https", "protocol": "HTTPS", "port": 443,
                     "allowedRoutes": {"namespaces": {"from": "All"}}}]},
           "status": {"conditions": [{"type": "Programmed", "status": "True", "observedGeneration": 1}]}})
    create(ROUTES.replace("research", "outside"), {
        "apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
        "metadata": {"name": "conflict"}, "spec": {
            "parentRefs": [{"name": "pilot", "namespace": "pilot-system", "sectionName": "https"}],
            "hostnames": ["api.bound-0.workers.example.com"],
            "rules": [{"backendRefs": [{"name": "other", "port": 8080}]}],
        },
    })
    for role, target in (("api", 3000), ("proxy", 3001)):
        fixture["spec"][role] = {
            "domainSuffix": "workers.example.com",
            "httpRouteTemplate": {"spec": {"parentRefs": [{
                "name": "pilot", "namespace": "pilot-system", "sectionName": "https",
            }]}},
            "serviceTemplate": {"spec": {"type": "ClusterIP", "ports": [
                {"name": role, "port": 8080, "targetPort": target},
            ]}},
        }


def accept(role, accepted):
    path = ROUTES + "/bound-0-" + role
    route = wait(role + " HTTPRoute", lambda: get(path))
    assert route["spec"]["hostnames"] == [
        ("api." if role == "api" else "*.") + "bound-0.workers.example.com"]
    backend = route["spec"]["rules"][0]["backendRefs"][0]
    assert backend["name"] == "bound-0-" + role and backend["port"] == 8080
    patch(path + "/status", {"status": {"parents": [{
        "parentRef": route["spec"]["parentRefs"][0], "controllerName": "example.com/simulated",
        "conditions": [{
            "type": k, "status": str(accepted), "reason": k, "message": "simulated",
            "lastTransitionTime": "2024-01-01T00:00:00Z",
            "observedGeneration": route["metadata"]["generation"],
        } for k in ("Accepted", "ResolvedRefs")],
    }]}})


def gateway(slices):
    def ready():
        return any(c["type"] == "GatewayReady" and c["status"] == "True"
                   for c in get(WORKERS + "/bound-0")["status"]["conditions"])

    proxy = ROUTES + "/bound-0-proxy"
    wait("API route after conflict resolution", lambda: get(ROUTES + "/bound-0-api"))
    assert get(proxy) is None and not ready()
    accept("api", True)
    accept("proxy", True)
    wait("GatewayReady", ready)
    # A late EndpointSlice from the prior execution must not confirm readiness.
    endpoint = get(slices[0])["endpoints"][0]
    stale = {**endpoint, "targetRef": {**endpoint["targetRef"], "uid": "stale"}}
    patch(slices[0], {"endpoints": [stale]})
    wait("wrong backend identity", lambda: not ready())
    patch(slices[0], {"endpoints": [endpoint]})
    wait("correct backend identity", ready)
    accept("api", False)
    wait("withdraw wildcard after API loss", lambda: get(proxy) is None and not ready())
    accept("api", True)
    accept("proxy", True)
    wait("Gateway recovered", ready)
    print("Gateway API admission, exact-before-wildcard, API loss and recovery passed")


def protect_old_execution(pod):
    endpoints = "/apis/discovery.k8s.io/v1/namespaces/research/endpointslices"
    create(endpoints, {
        "apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
        "metadata": {"name": "old-api", "labels": {"kubernetes.io/service-name": "bound-0-api"}},
        "addressType": "IPv4", "ports": [{"name": "api", "port": 3000}],
        "endpoints": [{"addresses": ["192.0.2.35"], "conditions": {"ready": True},
                       "targetRef": {"kind": "Pod", "name": "bound-0", "uid": uid(pod)}}],
    })
    attachments = "/apis/storage.k8s.io/v1/volumeattachments"
    create(attachments, {
        "apiVersion": "storage.k8s.io/v1", "kind": "VolumeAttachment",
        "metadata": {"name": "old-storage"},
        "spec": {"attacher": "test.example.com", "nodeName": "source",
                 "source": {"persistentVolumeName": "storage"}},
    })
    return endpoints + "/old-api", attachments + "/old-storage"


def replace_after_detachment(pod, attachment):
    wait("old Pod released", lambda: get(BOUND) is None)
    wait("hold while attached", lambda: reason("bound-0") == "RecoveryBlocked")
    assert get(BOUND) is None
    request("DELETE", attachment)
    replacement = wait("new budget on replacement", lambda: get(BOUND))
    assert uid(replacement) != uid(pod)
    assert replacement["spec"]["containers"][0]["resources"]["requests"]["cpu"] == "7"

    def claims(p):
        return [v["persistentVolumeClaim"]["claimName"] for v in p["spec"]["volumes"]
                if "persistentVolumeClaim" in v]

    assert claims(replacement) == claims(pod) and claims(pod)
    assert not replacement["metadata"]["annotations"].get(PREFIX + "authorized")
    print("stale endpoints and storage attachments block replacement until released")


def provide_slices(pod):
    path = "/apis/discovery.k8s.io/v1/namespaces/research/endpointslices"
    names = []
    for role, target in (("api", 3000), ("proxy", 3001)):
        name = "bound-0-" + role
        create(path, {
            "apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
            "metadata": {"name": name, "labels": {"kubernetes.io/service-name": name}},
            "addressType": "IPv6", "ports": [{"name": role, "port": target}],
            "endpoints": [{"addresses": [BACKEND_IP], "conditions": {"ready": True},
                           "targetRef": {"kind": "Pod", "name": "bound-0", "namespace": "research",
                                         "uid": uid(pod)}}],
        })
        names.append(path + "/" + name)
    return names


def scale_test(count):
    if count < 1:
        return
    fixture = lab()
    fixture["metadata"]["name"] = "scale"
    fixture["spec"]["replicas"] = count
    obj = create(SETS, fixture)
    selector = "?labelSelector=" + GROUP + "/set-uid=" + uid(obj)
    name = SETS + "/scale"

    def complete():
        status = get(name).get("status", {})
        return (status.get("replicas") == count and
                len(get(PODS + selector)["items"]) == count)

    wait("all scale test Pods", complete, 45 + 3 * count)
    data = get(name)["status"]
    assert "workers" not in data and len(json.dumps(data)) < 4096
    assert len(get(WORKERS + selector)["items"]) == count
    assert len(get(SERVICES + selector)["items"]) == 2 * count
    print(f"{count} Pending Pods, {2*count} Services, {len(json.dumps(data))} bytes of set status")
    scale_zero("scale")
    request("DELETE", name)
    wait("scale fixture cleanup", lambda: get(name) is None, 45 + 3 * count)


def scoped_access(pod):
    account = pod["spec"]["serviceAccountName"]
    for resource, name, verb, expect in (
        ("pods", "lab-0", "get", True), ("pods", "lab-1", "get", False),
        ("pods", "", "list", False), ("secrets", "", "list", False),
    ):
        def allowed():
            check = create("/apis/authorization.k8s.io/v1/subjectaccessreviews", {
                "apiVersion": "authorization.k8s.io/v1", "kind": "SubjectAccessReview",
                "spec": {
                    "user": "system:serviceaccount:research:" + account,
                    "resourceAttributes": {
                        "namespace": "research", "resource": resource, "name": name, "verb": verb,
                    },
                },
            })
            return check["status"]["allowed"]
        if expect:
            wait("worker access to its own Pod", allowed)
        else:
            assert not allowed()
    print("worker RBAC permits only reading its own Pod")


def force_exit():
    # Report a hard kill without a trustworthy exit record. The replacement
    # still holds its finalizer even after its parent is marked for deletion.
    pod = get(BOUND)
    create(BOUND + "/binding", {
        "kind": "Binding", "apiVersion": "v1", "metadata": {"name": "bound-0"},
        "target": {"kind": "Node", "name": "source"},
    })
    cid = "containerd://replacement"
    pod_status(pod, ready=False, cid=cid)
    wait("new grant", lambda: get(BOUND)["metadata"]["annotations"].get(PREFIX + "authorized") == uid(pod))
    status = get(BOUND)["status"]["containerStatuses"][0]
    exit_info = {"exitCode": 137, "reason": "ContainerStatusUnknown", "containerID": cid,
                 "finishedAt": "2024-01-01T00:10:00Z"}
    status["state"] = {"terminated": exit_info}
    patch(BOUND + "/status", {"status": {"phase": "Failed", "containerStatuses": [status]}})
    wait("untrusted hard-kill record", lambda: reason("bound-0") == "RecoveryBlocked")
    request("DELETE", BOUND, {"gracePeriodSeconds": 0}, (403,))
    request("DELETE", SETS + "/bound", expect=(403,))
    assert not get(SETS + "/bound")["metadata"].get("deletionTimestamp")
    assert uid(get(BOUND)) == uid(pod) and "deletionTimestamp" not in get(BOUND)["metadata"]
    exit_info["reason"] = "Error"
    patch(BOUND + "/status", {"status": {"containerStatuses": [status]}})
    print("hard-kill without a trusted exit record blocks forced replacement and retirement")




def main():
    start_api()
    process = operator()
    zero, one = scaling()
    stop(process)
    operator(webhook=True)
    wait("reconcile after restart", lambda: get(LAB)["status"]["replicas"] == 2)
    assert uid(get(PODS + "/lab-0")) == uid(zero)
    assert uid(get(PODS + "/lab-1")) == uid(one)
    admission()
    maintenance(zero, one)
    old_workers = get(WORKERS)["items"]
    old_uid = uid(get(LAB))
    old_slot = slot("lab-0")
    kube("scale", "workerset/lab", "--replicas=0")
    wait("scale to zero", lambda: get(LAB)["status"].get("replicas") == 0)
    assert not get(WORKERS)["items"] and not get(PODS)["items"]
    request("DELETE", LAB)
    wait("finalize the set", lambda: get(LAB) is None)
    for item in old_workers:
        collect_services(item["metadata"]["name"], item)
    fresh = lab()
    fresh["spec"]["replicas"] = 1
    newer = create(SETS, fresh)
    assert uid(newer) != old_uid
    pending(0)
    for prefix in ("/persistentvolumeclaims/data-", "/secrets/key-"):
        assert uid(get(CORE + prefix + old_slot)) != uid(get(CORE + prefix + slot("lab-0")))
    request("DELETE", LAB, expect=(403,))
    scale_zero("lab")
    request("DELETE", LAB)
    wait("same-name teardown", lambda: get(LAB) is None)
    print("restart, scale to zero, WorkerSet deletion and same-name recreation passed")
    lifecycle()
    scale_test(int(os.environ.get("PILOT_SCALE_WORKERS", "0")))


if __name__ == "__main__":
    try:
        main()
    except Exception:
        with contextlib.suppress(Exception):
            for item in get(WORKERS)["items"]:
                print(item["metadata"]["name"], item.get("status", {}).get("conditions"), file=sys.stderr)
        for path in (Path("operator.log"), Path("apiserver.log")):
            if path.exists():
                print(path.name, path.read_text()[-1400:], file=sys.stderr)
        raise
    finally:
        for child in reversed(procs[:]):
            stop(child)

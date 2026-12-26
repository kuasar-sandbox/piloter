#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Exercise the native Builder, retained artifacts and Worker data path.

Run on a disposable Worker with e2b==2.25.1, valid E2B_API_URL, E2B_API_KEY
and E2B_SANDBOX_URL. Set PILOT_TEST_IMAGE to a digest-qualified amd64 Linux
image containing bash, curl, ionice, uname and a root account. Set
PILOT_TEST_URL to a reachable HTTP resource. Set KUASAR_NETWORK_JSON when
using a local Area. This creates real templates and VMs. Build records and
VMs are deleted, published artifacts remain in the configured store.
"""
import json
import os
import time
import urllib.error
import urllib.request

from e2b import Sandbox

API = os.environ["E2B_API_URL"].rstrip("/")
KEY = os.environ["E2B_API_KEY"]
IMAGE = os.environ["PILOT_TEST_IMAGE"]
URL = os.environ["PILOT_TEST_URL"]
NETWORK = {}
if "KUASAR_NETWORK_JSON" in os.environ:
    NETWORK["X-Kuasar-Sandbox-Network"] = json.dumps(json.loads(os.environ["KUASAR_NETWORK_JSON"]))
TARGET = {
    "img": {"kind": "image"},
    "sbx": {"kind": "sandbox", "memory": False},
    "snp": {"kind": "sandbox", "memory": True},
}


def request(method, path, body=None, extra=None):
    headers = {"X-API-KEY": KEY, "Content-Type": "application/json", **(extra or {})}
    raw = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(API + path, raw, headers, method=method)
    with urllib.request.urlopen(req, timeout=30) as response:
        data = response.read()
        return json.loads(data) if data else None


def cleanup(tid, status_url):
    request("DELETE", f"/templates/{tid}")
    for _ in range(60):
        try:
            request("GET", status_url)
        except urllib.error.HTTPError as e:
            if e.code == 404:
                return
            raise
        time.sleep(1)
    raise TimeoutError(f"build history still present at {status_url}")


def build(kind, fail=False):
    headers = {"X-Kuasar-Sandbox-Builder": json.dumps({"target": TARGET[kind]}), **NETWORK}
    registration = {"name": "pilot-test", "profile": "e2b", "cpuCount": 1, "memoryMB": 1536}
    info = request("POST", "/v3/templates", registration, headers)
    tid, bid = info["templateID"], info["buildID"]
    status_url = f"/templates/{tid}/builds/{bid}/status"
    print(kind, "registered", bid, flush=True)
    trigger = {"fromImage": IMAGE}
    if kind != "img":
        # Template start and ready commands run as the E2B 'user' account.
        command = (
            "echo probe >/root/sentinel && "
            "(grep -q '^user:' /etc/passwd || echo user:x:1000:1000:user:/home/user:/bin/bash >>/etc/passwd) && "
            "(grep -q '^user:' /etc/group || echo user:x:1000: >>/etc/group) && "
            "mkdir -p /home/user && echo mounted >/etc/probe"
        )
        trigger["steps"] = [{"type": "USER", "args": ["root"]},
                            {"type": "RUN", "args": ["exit 78" if fail else command]}]
    if kind == "snp":
        trigger.update(startCmd="sleep 100", readyCmd="test -f /etc/probe")
    try:
        request("POST", f"/v2/templates/{tid}/builds/{bid}", trigger)
        deadline = time.monotonic() + 300
        while time.monotonic() < deadline:
            state = request("GET", status_url)
            assert state["buildID"] == bid
            if state["status"] == "error":
                if fail and "exit status 78" in json.dumps(state.get("logs", [])):
                    return None
                raise RuntimeError(f"unexpected failure in {bid}: {state.get('reason', {})}")
            if state["status"] == "ready":
                assert not fail and state["profile"] == "e2b" and state["kind"] == kind
                assert state["templateID"].startswith("e2b-" + kind + "-")
                return state["templateID"]
            time.sleep(1)
        raise TimeoutError(bid)
    finally:
        cleanup(tid, status_url)
        print(kind, "removed registration and confirmed 404", flush=True)


def use(kind, template):
    import shlex
    # Image artifacts need an explicit network. Sandbox artifacts retain it.
    sandbox = Sandbox.create(template, timeout=120, headers=NETWORK if kind == "img" else {})
    try:
        def run(command):
            return sandbox.commands.run(command, user="root", cwd="/tmp").stdout.strip()

        assert run("uname -m") == "x86_64"
        if kind != "img":
            assert sandbox.files.read("/root/sentinel", user="root").strip() == "probe"
        sandbox.files.write("/tmp/pilot-probe", kind, user="root")
        assert sandbox.files.read("/tmp/pilot-probe", user="root") == kind
        run("curl -fsS --max-time 5 " + shlex.quote(URL))
        if kind == "img":
            sandbox.beta_pause() if hasattr(sandbox, "beta_pause") else sandbox.pause()
            sandbox = Sandbox.connect(sandbox.sandbox_id)
            assert sandbox.files.read("/tmp/pilot-probe", user="root") == kind
    finally:
        sandbox.kill()
    print(kind, "verified after history deletion", flush=True)


if __name__ == "__main__":
    if not __debug__ or "@sha256:" not in IMAGE or not os.environ.get("E2B_SANDBOX_URL"):
        raise ValueError("use assertions, a digest-qualified image and an explicit Proxy URL")
    build("sbx", fail=True)
    templates = {kind: build(kind) for kind in ("img", "sbx", "snp")}
    # A resumed default-size Image sandbox can consume the full test pool.
    # Run it last so pressure relief does not overlap build admission.
    for kind in ("sbx", "snp", "img"):
        use(kind, templates[kind])

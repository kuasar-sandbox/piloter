#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Install two standalone Workers and exercise a trusted single-file E2B template."""
import argparse
import base64
import contextlib
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
HEX = "[0-9a-f]{64}"


def read_seed(directory):
    def read(name, pattern):
        try:
            value = (directory / name).read_text(encoding="ascii").strip()
        except UnicodeError:
            raise ValueError(f"invalid {name}") from None
        if not re.fullmatch(pattern, value):
            raise ValueError(f"invalid {name}")
        return value

    location = read("location", "[a-zA-Z0-9_-]+")
    template = read("template-id", "e2b-img-[a-zA-Z0-9_-]+")
    ref = base64.urlsafe_b64decode(template.removeprefix("e2b-img-") + "===").decode("ascii")
    selected = re.fullmatch(r"file://([0-9a-f]{64})\.bundle@manifest:\1@location:" + location, ref)
    if not selected:
        raise ValueError("template-id must select one local Bundle in the supplied location")
    bundle = directory / (selected[1] + ".bundle")
    if not bundle.is_file() or not bundle.stat().st_size:
        raise ValueError("missing or empty Bundle")
    creds = {"MANIFEST_KEY": read("manifest-key", HEX), "API_SECRET": read("api-secret", HEX)}
    return template, bundle, location, ref, creds, read("api-key", "e2b_[0-9a-f]{72}")


# kubectl exec forwards the credential pair on stdin. Only the native tools
# receive it in their environment. Never interpolate values into the command.
IMPORT = r"""
import hashlib, json, os, pathlib, shutil, subprocess, sys, tempfile

filename, location, ref, expected, uid = sys.argv[1:]
if os.environ.get("PILOT_POD_UID") != uid:
    sys.exit("Worker Pod changed before import")
env = {**os.environ, **json.loads(sys.stdin.buffer.readline())}
env["PATH"] = "/opt/node-infra/bin:" + env["PATH"]
bucket = hashlib.sha256(location.encode()).hexdigest()
directory = pathlib.Path("/var/lib/node-infra/locations") / bucket[:2] / bucket[2:4] / location
directory.mkdir(mode=0o700, parents=True, exist_ok=True)

def checksum(file):
    h = hashlib.sha256()
    with file.open("rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()

with tempfile.TemporaryDirectory(dir=directory) as folder:
    temp = pathlib.Path(folder) / filename
    with temp.open("xb") as out:
        os.fchmod(out.fileno(), 0o600)
        shutil.copyfileobj(sys.stdin.buffer, out)
        out.flush()
        os.fsync(out.fileno())
    if checksum(temp) != expected:
        sys.exit("incomplete Bundle transfer")
    subprocess.run(["manifest-ctl", "load", "--no-progress", "--manifest-config",
                    "/etc/node-infra/manifest.yaml", "--output-mode=none", "--extract-tail",
                    str(temp.parent / "runtime.zip"), "--ref-location",
                    location + "=" + temp.parent.as_uri(), ref],
                   check=True, env=env, stdout=subprocess.DEVNULL)
    target = directory / filename
    try:
        os.link(temp, target)
    except FileExistsError:
        if target.is_symlink() or checksum(target) != expected:
            sys.exit("existing Bundle differs, refusing to overwrite")

def registration(op):
    command = ["node-ctl", "manifest-key", op, "--socket", "/run/sandbox/node-ctl.socket"]
    return subprocess.check_output(command, env=env, text=True).split()[0]

# Re-adding an existing pair could reset its TTL and registry permissions.
state = registration("check")
if state == "absent":
    registration("add")
elif state != "present":
    sys.exit("unknown credential registration status")
"""


def provision(kube, namespace):
    installed = subprocess.check_output(["kubectl", "-n", "pilot-system", "get",
                                         "deployment/pilot-operator", "--ignore-not-found", "-o", "name"])
    if installed.strip():
        raise ValueError("Pilot already installed. Supply --existing and the intended Worker names")
    env = dict(os.environ, PILOT_NAMESPACE=namespace)
    images = ROOT / "config/images.env"
    if not images.is_file():
        raise ValueError("missing config/images.env. Run from the extracted release archive")
    for line in images.read_text().splitlines():
        key, _, value = line.partition("=")
        if key in ("PILOT_IMAGE", "WORKER_IMAGE"):
            env.setdefault(key, value)
    subprocess.run([ROOT / "config/install.sh"], env=env, check=True)
    # Create-only: never update an existing site or resize a working group.
    subprocess.run([*kube, "create", "configmap", "pilot-site",
                    "--from-file=" + str(ROOT / "examples/site")], check=True)
    spec = json.loads(subprocess.check_output([*kube, "create", "--dry-run=client", "-o", "json",
                                               "-f", ROOT / "examples/worker-set.yaml"]))
    spec["spec"]["replicas"] = 2
    subprocess.run([*kube, "create", "-f", "-"], input=json.dumps(spec).encode(), check=True)
    return ["lab-0", "lab-1"]


def import_bundle(kube, worker, uid, bundle, location, ref, creds):
    digest = hashlib.sha256()
    with bundle.open("rb") as stream:
        for block in iter(lambda: stream.read(1 << 20), b""):
            digest.update(block)
        stream.seek(0)
        cmd = [*kube, "exec", "-i", worker, "-c", "worker", "--", "python3", "-c",
               IMPORT, bundle.name, location, ref, digest.hexdigest(), uid]
        with subprocess.Popen(cmd, stdin=subprocess.PIPE) as proc:
            with proc.stdin as pipe:
                pipe.write(json.dumps(creds).encode() + b"\n")
                shutil.copyfileobj(stream, pipe)
            if proc.wait() != 0:
                raise RuntimeError(f"Bundle import or key registration failed on {worker}")


@contextlib.contextmanager
def forward(kube, name):
    with tempfile.TemporaryDirectory() as directory:
        log = Path(directory) / "forward.log"
        with log.open("w") as out:
            proc = subprocess.Popen([*kube, "port-forward", "--address=127.0.0.1", "pod/" + name,
                                     ":3000", ":3001"], stdout=out)
        try:
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline and proc.poll() is None:
                ports = {remote: int(local) for local, remote in re.findall(
                    r"Forwarding from 127\.0\.0\.1:(\d+) -> (300[01])", log.read_text())}
                if len(ports) == 2:
                    yield ports
                    return
                time.sleep(0.2)
            raise RuntimeError("API and Proxy port forwarding did not start for " + name)
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()


def bootstrap_identity(status, operation):
    update = status.get("update", {})
    uid = status.get("authorizedPodUID")
    generation = status.get("activeDataGeneration")
    if (update.get("operationID") != operation or update.get("phase") != "WaitingForBootstrap"
            or not update.get("committed") or not status.get("permitIssued") or not generation
            or generation == update.get("sourceDataGeneration") or status.get("previousData")
            or not uid or status.get("podRef", {}).get("uid") != uid
            or uid not in status.get("dataWriterUIDs", []) or status.get("stoppedPodUID")):
        raise RuntimeError("no live, authorized replacement for this bootstrap operation")
    return uid, generation


def run(args):
    if not importlib.util.find_spec("e2b") or not shutil.which("kubectl"):
        raise ValueError("install kubectl and the e2b Python SDK first")
    template, bundle, location, ref, creds, key = read_seed(args.seed_dir)
    kube = ["kubectl", "-n", args.namespace]
    operation = getattr(args, "bootstrap_operation", None)
    if operation is not None and (not operation or not args.existing or len(args.existing) != 1):
        raise ValueError("--bootstrap-operation requires one --existing Worker and an operation ID")
    names = args.existing or provision(kube, args.namespace)
    for worker in names:
        if not re.fullmatch(r"[a-z][a-z0-9-]*-\d+", worker):
            raise ValueError("expected a Worker name such as lab-0")
        print("Checking", worker, flush=True)
        resource = "worker/" + worker
        if not args.existing:
            subprocess.run([*kube, "wait", "--for=create", resource, "--timeout=180s"], check=True)
        if not operation:
            subprocess.run([*kube, "wait", "--for=condition=Available", resource, "--timeout=5m"], check=True)
        status = json.loads(subprocess.check_output([*kube, "get", resource, "-o", "json"]))["status"]
        uid = status.get("authorizedPodUID")
        if not uid or status.get("podRef", {}).get("uid") != uid:
            raise RuntimeError(f"{worker} has no authorized Pod")
        if operation:
            identity = bootstrap_identity(status, operation)
        import_bundle(kube, worker, uid, bundle, location, ref, creds)
        with forward(kube, worker) as ports:
            env = dict(os.environ, E2B_API_KEY=key, TEMPLATE_ID=template, SANDBOX_USER=args.user,
                       E2B_API_URL=f"http://127.0.0.1:{ports['3000']}",
                       E2B_SANDBOX_URL=f"http://127.0.0.1:{ports['3001']}",
                       NO_PROXY="127.0.0.1,localhost", no_proxy="127.0.0.1,localhost",
                       PYTHONOPTIMIZE="0")
            subprocess.run([sys.executable, ROOT / "test/sandbox.py"], env=env, check=True)
        if operation:
            latest = json.loads(subprocess.check_output([*kube, "get", resource, "-o", "json"]))["status"]
            if identity != bootstrap_identity(latest, operation):
                raise RuntimeError("Worker changed during bootstrap, repeat checks")
            print(f"Verified {worker} Pod {uid}, generation {identity[1]}. Review and confirm with pilot-ctl worker bootstrap.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--seed-dir", type=Path, required=True, help="private Bundle and credentials directory")
    parser.add_argument("--existing", nargs="+", metavar="WORKER", help="use named Workers and skip installation")
    parser.add_argument("--bootstrap-operation", help="test a replacement waiting for bootstrap without publishing it")
    parser.add_argument("--namespace", default=os.getenv("PILOT_NAMESPACE", "research"))
    parser.add_argument("--user", default="user", help="guest user")
    try:
        run(parser.parse_args())
    except (OSError, RuntimeError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(str(error))

#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Verify a managed Pod over loopback before Pilot publishes its endpoints."""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "hack"))
import quickstart

PREFIX = "pilot.kuasar-sandbox.io/"


def identity(worker, pod):
    meta, status = worker["metadata"], worker.get("status", {})
    pm = pod["metadata"]
    uid = status.get("authorizedPodUID")
    generation = status.get("activeDataGeneration")
    container = status.get("containerID")
    annotations = pm.get("annotations", {})
    owner = any(o.get("controller") and o["uid"] == meta["uid"] and o["kind"] == "Worker"
                for o in pm.get("ownerReferences", []))
    waiting = any(c["type"] == "Ready" and c["status"] == "False" and
                  c["reason"] == "QualificationRequired" and c["observedGeneration"] == meta["generation"]
                  for c in status.get("conditions", []))
    running = any(c["name"] == "worker" and c.get("containerID") == container and
                  c.get("ready") and "running" in c["state"]
                  for c in pod.get("status", {}).get("containerStatuses", []))
    if (not uid or not generation or not container or not owner or not waiting or not running
            or not status.get("permitIssued") or status.get("stoppedPodUID") or status.get("bootstrapRequired")
            or status.get("podRef", {}).get("uid") != uid or pm["uid"] != uid
            or meta.get("deletionTimestamp") or pm.get("deletionTimestamp")
            or annotations.get(PREFIX + "authorized") != uid
            or annotations.get(PREFIX + "permit-issued") != uid
            or annotations.get(PREFIX + "data-generation") != generation
            or annotations.get(PREFIX + "runtime-profile") != "worker-v1"):
        raise ValueError("expected the authorized Pod of a Worker waiting for qualification")
    return meta["uid"], uid, generation, container, worker["spec"]["revisionName"]


def run(args):
    if not re.fullmatch(r"[a-z][a-z0-9-]*-[0-9]+", args.worker):
        raise ValueError("expected a Worker name")
    kube = ["kubectl", "-n", args.namespace]
    resource = "worker/" + args.worker

    def snapshot():
        def get(name):
            return json.loads(subprocess.check_output([*kube, "get", name, "-o", "json"], timeout=30))
        worker = get(resource)
        return identity(worker, get("pod/" + args.worker)), worker["metadata"]["resourceVersion"]

    execution, _ = snapshot()
    if args.seed_dir:
        template, bundle, location, ref, creds, key = quickstart.read_seed(args.seed_dir)
        quickstart.import_bundle(kube, args.worker, execution[1], bundle, location, ref, creds)
    else:
        template = os.getenv("TEMPLATE_ID")
        key = os.getenv("E2B_API_KEY")
        if not template or not key:
            raise ValueError("set TEMPLATE_ID and E2B_API_KEY for a provisioned verification template")
    with quickstart.forward(kube, args.worker) as ports:
        if snapshot()[0] != execution:
            raise ValueError("Worker changed before verification")
        env = dict(os.environ, E2B_API_KEY=key, TEMPLATE_ID=template, SANDBOX_USER=args.user,
                   E2B_API_URL=f"http://127.0.0.1:{ports['3000']}",
                   E2B_SANDBOX_URL=f"http://127.0.0.1:{ports['3001']}",
                   NO_PROXY="127.0.0.1,localhost", no_proxy="127.0.0.1,localhost", PYTHONOPTIMIZE="0")
        subprocess.run([sys.executable, ROOT / "test/sandbox.py"], env=env, check=True, timeout=240)
    latest, version = snapshot()
    if latest != execution:
        raise ValueError("Worker changed during verification")
    patch = {"metadata": {"uid": execution[0], "resourceVersion": version,
                          "annotations": {PREFIX + "qualified-pod": execution[1]}}}
    subprocess.run([*kube, "patch", resource, "--type=merge", "-p", json.dumps(patch)], check=True, timeout=30)
    print(f"Verified {args.worker} Pod {execution[1]}. Wait for Worker Available before routing.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--worker", required=True)
    parser.add_argument("--user", default="user", help="guest user")
    parser.add_argument("--seed-dir", type=Path, help="explicitly install a trusted test Bundle on a lab Worker")
    try:
        run(parser.parse_args())
    except (OSError, ValueError, KeyError, RuntimeError, subprocess.SubprocessError) as exc:
        sys.exit(str(exc))

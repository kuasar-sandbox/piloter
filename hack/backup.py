#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Read-only Kubernetes evidence and offline data backup for a stopped Worker."""

import argparse
import base64
from contextlib import contextmanager
from datetime import datetime, timezone
import fcntl
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys


GROUP = "pilot.kuasar-sandbox.io"
PREFIX = GROUP + "/"
FORMAT = "pilot-offline-v1"


class Refused(Exception):
    pass


def require(test, message):
    if not test:
        raise Refused(message)


def canonical(data):
    return json.dumps(data, sort_keys=True, separators=(",", ":")).encode()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def get(namespace, resource, name=""):
    require(not name.startswith("-"), "invalid object name")
    cmd = ["kubectl", "--request-timeout=15s", "-n", namespace, "get", resource]
    if name:
        cmd.append(name)
    result = subprocess.run(cmd + ["-o", "json"], stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, timeout=45, check=False)
    require(not result.returncode, f"cannot read {resource} {name}")
    value = json.loads(result.stdout)
    if name:
        m = value["metadata"]
        require(m["name"] == name and m.get("uid") and not m.get("deletionTimestamp"),
                f"missing or deleting {resource} {name}")
    return value


def identity(obj):
    m = obj["metadata"]
    return {"name": m["name"], "uid": m["uid"]}


def sites(args, spec, revision):
    # Mirror the same per-file precedence and digest as group.config().
    files, refs, explicit = {}, {}, {}
    for kind, default in (("ConfigMap", args.site_config), ("Secret", args.site_secret)):
        ref = "configMapRef" if kind == "ConfigMap" else "secretRef"
        name = spec.get(ref, {}).get("name", default)
        if not name:
            continue
        obj = get(args.namespace, kind.lower(), name)
        refs[kind] = identity(obj)
        if kind == "Secret":
            require(obj["metadata"]["labels"].get(PREFIX + "site") == "true", "unmarked site Secret")
        for file, data in obj.get("data", {}).items():
            is_explicit = ref in spec
            if file in files:
                require(explicit[file] != is_explicit, "ambiguous site inputs")
                if not is_explicit:
                    continue
            explicit[file] = is_explicit
            files[file] = base64.b64encode(data.encode()).decode() if kind == "ConfigMap" else data
    require(files.get("manifest.yaml") and sha(canonical(files))[:24] == revision,
            "site does not match the serving ControllerRevision; check site refs and defaults")
    return {"references": refs, "revision": revision}


def frozen_site(args, spec, revision, owner):
    data = revision["data"]
    version = data["siteRevision"]
    if "siteSecret" not in data:
        require("renderer" not in data, "missing frozen site reference")
        return sites(args, spec, version)
    name = data["siteSecret"]
    require(name == revision["metadata"]["name"] + "-site", "wrong frozen site name")
    secret = get(args.namespace, "secret", name)
    require(secret.get("immutable") and any(r.get("controller") and r["uid"] == owner
            for r in secret["metadata"]["ownerReferences"]), "frozen site owner mismatch")
    require(secret["data"].get("manifest.yaml") and sha(canonical(secret["data"]))[:24] == version,
            "frozen site does not match revision")
    return {"references": {"Secret": identity(secret)}, "revision": version}


def evidence(args):
    ns = args.namespace
    w = get(ns, "workers." + GROUP, args.worker)
    spec, status, meta = w["spec"], w["status"], w["metadata"]
    require(meta["annotations"].get(PREFIX + "maintenance") == "true"
            and spec["desiredState"] == "Maintenance"
            and status["observedGeneration"] == meta["generation"]
            and any(c["type"] == "Ready" and c["status"] == "False"
                    and c["reason"] == "Maintenance" and c["observedGeneration"] == meta["generation"]
                    for c in status["conditions"]), "Worker has not reached maintenance")
    pod = status["stoppedPodUID"]
    require(pod and pod == status["authorizedPodUID"] == status["podRef"]["uid"]
            and status["containerID"] and status["nodeUID"], "unverified prior execution")
    owners = [r for r in meta["ownerReferences"] if r.get("controller")]
    require(len(owners) == 1 and owners[0]["kind"] == "WorkerSet", "unknown WorkerSet")
    group = get(ns, "workersets." + GROUP, owners[0]["name"])
    uid, index = group["metadata"]["uid"], str(spec["ordinal"])
    require(owners[0]["uid"] == uid == meta["labels"][PREFIX + "set-uid"]
            and args.worker == group["metadata"]["name"] + "-" + index
            and spec["ordinal"] >= 0, "Worker identity mismatch")
    require(not status.get("previousData"), "pending data generation")
    generation = status.get("activeDataGeneration", "")
    slot = uid + "-" + index
    if generation and generation != "legacy":
        require(re.fullmatch(r"[0-9a-f]{24}", generation), "invalid data generation")
        slot += "-" + generation
    require(status["dataClaimName"] == "data-" + slot, "unexpected data claim name")
    claim = get(ns, "pvc", "data-" + slot)
    key = get(ns, "secret", "key-" + slot)
    record = get(ns, "configmap", "bound-" + slot)
    for obj, field in ((claim, "dataClaimUID"), (key, "dataKeyUID"), (record, "dataBindingUID")):
        labels = obj["metadata"]["labels"]
        require(obj["metadata"]["uid"] == status[field] and labels[PREFIX + "set-uid"] == uid
                and labels[PREFIX + "ordinal"] == index, field + " mismatch")
    require(key.get("immutable") and record.get("immutable"), "mutable binding or key")
    secret = base64.b64decode(key["data"]["key"], validate=True)
    require(re.fullmatch(rb"[0-9a-f]{64}", secret), "invalid database key")
    require(claim["metadata"]["name"] == status["dataClaimName"]
            and claim["status"]["phase"] == "Bound", "claim not bound")
    name = claim["spec"]["volumeName"]
    pv = get(ns, "pv", name)
    source, binding = pv["spec"], record["data"]
    ref = source["claimRef"]
    require(pv["status"]["phase"] == "Bound"
            and pv["metadata"]["uid"] == binding["volume"] == status["dataVolumeUID"]
            and binding["claim"] == ref["uid"] == status["dataClaimUID"]
            and ref["namespace"] == ns and ref["name"] == status["dataClaimName"]
            and binding["key"] == status["dataKeyUID"], "original volume binding mismatch")
    if "csi" in source:
        require(source["csi"]["driver"] == binding["driver"]
                and source["csi"]["volumeHandle"] == binding["handle"], "CSI volume mismatch")
    elif "local" in source or "hostPath" in source:
        path = source.get("local", source.get("hostPath"))["path"]
        node = get(ns, "node", status["nodeName"])
        require(node["metadata"]["uid"] == status["nodeUID"] == binding["node"]
                and path == binding["path"], "local volume mismatch")
    else:
        require(binding.get("source"), "unknown volume binding")
    for consumer in get(ns, "pods")["items"]:
        require(consumer["metadata"]["name"] != args.worker and not any(
            v.get("persistentVolumeClaim", {}).get("claimName") == ref["name"]
            for v in consumer["spec"].get("volumes", [])), "Pod or claim consumer remains")
    require(not any(a["spec"]["source"].get("persistentVolumeName") == name
                    for a in get(ns, "volumeattachments.storage.k8s.io")["items"]),
            "VolumeAttachment remains")
    rev = status["currentRevision"]
    require(rev and rev == spec["revisionName"], "pending Worker revision")
    revision = get(ns, "controllerrevisions.apps", "pilot-" + uid + "-" + rev)
    require(any(x.get("controller") and x["uid"] == uid
                for x in revision["metadata"]["ownerReferences"]), "revision owner mismatch")
    extra = {}
    if generation:
        digest = status["dataImageDigest"]
        require(status.get("permitIssued") and pod in status.get("dataWriterUIDs", [])
                and re.fullmatch(r"sha256:[0-9a-f]{64}", digest)
                and revision["data"]["image"].endswith("@" + digest),
                "unverified generation image or writer")
        if generation != "legacy":
            require(binding.get("generation") == generation and binding.get("imageDigest") == digest,
                    "binding generation mismatch")
        receipt = get(ns, "configmap", "bound-" + slot + "-history")
        proof = receipt["data"]
        require(receipt.get("immutable") and proof.get("pod") and proof["worker"] == meta["uid"]
                and proof["generation"] == generation and proof["imageDigest"] == digest
                and proof["binding"] == status["dataBindingUID"]
                and all(proof[k] == binding[k] for k in ("key", "claim", "volume")),
                "permit receipt mismatch")
        extra = {"dataGeneration": generation, "permitReceipt": identity(receipt)}
    return {
        **extra, "namespace": ns, "workerSet": identity(group), "worker": identity(w),
        "execution": {"node": status["nodeName"], "nodeUID": status["nodeUID"],
                      "containerID": status["containerID"], "stoppedPodUID": pod},
        "dataIdentity": {"PILOT_SET_UID": uid, "PILOT_ORDINAL": index, "PILOT_POD_UID": pod},
        "claim": identity(claim), "volume": identity(pv), "binding": identity(record),
        "keySecret": identity(key), "bindingSHA256": sha(canonical(binding)),
        "keyCheck": sha(b"pilot-offline-key-check\0" + secret),
        "revision": identity(revision), "image": revision["data"]["image"],
        "site": frozen_site(args, group["spec"], revision, uid),
    }, secret


@contextmanager
def locked(data, expected):
    require(not data.is_symlink(), "linked data root")
    root = data.resolve(strict=True)
    with open("/proc/self/mountinfo", encoding="utf-8") as mounts:
        for line in mounts:
            path = Path(re.sub(r"\\([0-7]{3})", lambda m: chr(int(m[1], 8)), line.split()[4]))
            require(root not in path.parents, "nested mount under data root")
    fd = os.open(root, os.O_RDONLY | os.O_NOFOLLOW | os.O_DIRECTORY)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as error:
            raise Refused("node-infra still holds the data directory") from error
        with os.fdopen(os.open(".pilot-identity", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                               dir_fd=fd), "rb") as f:
            info = os.fstat(f.fileno())
            require(stat.S_ISREG(info.st_mode) and 0 < info.st_size <= 16384
                    and json.loads(f.read(16384)) == expected, "volume .pilot-identity mismatch")
        yield root
        require(os.path.samestat(os.fstat(fd), root.stat()), "data root changed")
    finally:
        os.close(fd)


def index(root):
    # GNU tar --compare checks existing entries; also detect extra paths,
    # changed ownership/permissions, hard links, symlink targets and xattrs.
    digest = hashlib.sha256()
    links = {}

    def walk(folder):
        for name in sorted(os.listdir(folder)):
            path = folder / name
            info = path.lstat()
            rel = str(path.relative_to(root))
            attrs = {k: sha(os.getxattr(path, k, follow_symlinks=False))
                     for k in os.listxattr(path, follow_symlinks=False)}
            row = [rel, info.st_mode, info.st_uid, info.st_gid, attrs]
            if stat.S_ISLNK(info.st_mode):
                row.append(os.readlink(path))
            elif stat.S_ISREG(info.st_mode):
                row.extend([info.st_size, links.setdefault((info.st_dev, info.st_ino), rel)])
            else:
                require(stat.S_ISDIR(info.st_mode), "special file in offline data")
            digest.update(canonical(row) + b"\n")
            if stat.S_ISDIR(info.st_mode):
                walk(path)

    walk(root)
    return digest.hexdigest()


def tar(action, root, archive):
    archive.seek(0)
    create = action == "--create"
    flags = ["--format=pax", "--sparse", "--one-file-system", "."] if create else []
    if action == "--extract":
        flags.append("--same-permissions")
    result = subprocess.run(["tar", "--numeric-owner", "--acls", "--xattrs", "--xattrs-include=*",
                             action, "--file=-", *flags], cwd=root, check=False,
                            env={"PATH": os.environ["PATH"], "LC_ALL": "C"},
                            stdin=subprocess.DEVNULL if create else archive,
                            stdout=archive if create else subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    require(result.returncode == 0, f"GNU tar {action} failed or contents differ")


def digest(archive):
    archive.seek(0)
    value = hashlib.sha256()
    for block in iter(lambda: archive.read(1024 * 1024), b""):
        value.update(block)
    return value.hexdigest()


def authenticate(key, record):
    return hmac.digest(key, b"pilot-offline-receipt-v1\0" + canonical(record), "sha256").hex()


def run(args):
    before, key = evidence(args)
    require(not args.backup.is_symlink(), "linked backup directory")
    backup = args.backup.resolve()
    writing = args.action == "create"
    if args.action == "rehearse":
        require(args.scratch and not args.data, "rehearse requires --scratch only")
        data = args.scratch.resolve()
        require(not args.scratch.is_symlink() and data.parent.stat().st_mode & 0o077 == 0,
                "scratch requires a private parent")
        require(not data.exists() and not any((p / ".pilot-identity").exists() for p in data.parents),
                "scratch must be new and outside Worker data")
    else:
        require(args.data and not args.scratch, "create and verify require --data only")
        data = args.data
    require(not data.resolve().is_relative_to(backup) and not backup.is_relative_to(data.resolve()),
            "keep backups and data on separate paths")
    if writing:
        backup.mkdir(mode=0o700)
    require(backup.stat().st_mode & 0o077 == 0, "backup directory is not private")
    receipt = backup / "receipt.json"
    archive = backup / "data.tar"
    require(not receipt.is_symlink() and not archive.is_symlink(), "linked backup file")
    with archive.open("x+b" if writing else "rb") as stream:
        if not writing:
            record = json.loads(receipt.read_bytes())
            tag = record.pop("hmacSHA256")
            require(record["format"] == FORMAT and hmac.compare_digest(tag, authenticate(key, record)),
                    "receipt authentication failed")
            require(before == record["evidence"], "Kubernetes identity or configuration changed")
            require(digest(stream) == record["archiveSHA256"], "archive checksum mismatch")
            if args.action == "rehearse":
                data.mkdir(mode=0o700)
                tar("--extract", data, stream)
        with locked(data, before["dataIdentity"]) as root:
            inventory = index(root)
            if writing:
                tar("--create", root, stream)
                stream.flush()
                os.fsync(stream.fileno())
                record = {"format": FORMAT, "created": datetime.now(timezone.utc).isoformat(),
                          "evidence": before, "archiveSHA256": digest(stream),
                          "indexSHA256": inventory}
            require(inventory == record["indexSHA256"], "data inventory mismatch")
            tar("--compare", root, stream)
            require(evidence(args) == (before, key), "Worker state changed during operation")
    if writing:
        record["hmacSHA256"] = authenticate(key, record)
        with receipt.open("xb") as f:
            f.write(canonical(record) + b"\n")
            f.flush()
            os.fsync(f.fileno())
    print(f"{args.action} verified {args.namespace}/{args.worker} sha256={record['archiveSHA256']}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("create", "verify", "rehearse"))
    parser.add_argument("-n", "--namespace", required=True)
    parser.add_argument("--worker", required=True)
    parser.add_argument("--site-config", default="pilot-site")
    parser.add_argument("--site-secret", default="")
    parser.add_argument("--data", type=Path)
    parser.add_argument("--backup", type=Path, required=True)
    parser.add_argument("--scratch", type=Path)
    os.umask(0o077)
    try:
        run(parser.parse_args())
    except Refused as problem:
        sys.exit(f"refused: {problem}")
    except (OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError):
        sys.exit("refused: incomplete evidence, inaccessible data or invalid backup")


if __name__ == "__main__":
    main()

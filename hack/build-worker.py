#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Assemble the amd64 Pilot Worker offline, using Python 3.11+.

The input is the unmodified node-infra release-v0.4.0 Docker archive (.tar.gz),
the checked-out kuasar-sandbox source, and two Linux amd64 binaries. Build
both with CGO_ENABLED=0 and go build -buildvcs=false -trimpath -ldflags="-s -w".
Use the main repository's node-infra/runtime/build.py with Connector v0.3.0
for the runtime helper, and ./cmd/node-ctl in the orchestrator checkout.
The output is a gzipped OCI archive for containerd. No daemon or root needed.
"""
import argparse
import gzip
import hashlib
import io
import json
from pathlib import Path
import shutil
import tarfile
import tempfile

BASE_HASH = "1955cbeb9ad665837ca99a8a05ceb0bdbbc774c24f97a1f955abfaa3aa585a5e"
OCI = "application/vnd.oci.image."


def digest(source):
    source.seek(0)
    h = hashlib.file_digest(source, "sha256")
    source.seek(0)
    return "sha256:" + h.hexdigest()


def encode(data):
    return io.BytesIO(json.dumps(data, sort_keys=True, separators=(",", ":")).encode())


def add(archive, name, source, mode=0o644):
    member = tarfile.TarInfo(name)
    member.mode = mode
    member.size = source.seek(0, 2)
    source.seek(0)
    archive.addfile(member, source)


def blob(archive, source, media_type):
    identity = digest(source)
    add(archive, "blobs/sha256/" + identity.split(":")[1], source)
    return {"mediaType": OCI + media_type, "digest": identity, "size": source.tell()}


def layer(args, out):
    # Allowlist individual files. Never package a workspace, a home directory,
    # host configuration, credentials or an entire release staging directory.
    node = args.main / "node-infra"
    files = {
        "opt/node-infra/bin/node-ctl": args.node_ctl,
        "usr/libexec/node-infra/node-infra-runtime": args.runtime,
        "usr/libexec/node-infra/entrypoint": node / "runtime/entrypoint",
        "usr/libexec/node-infra/service": node / "runtime/service",
    }
    for path in ("usr/libexec/node-infra/cri", "usr/lib/systemd/system/node-infra-cri.service",
                 "usr/lib/systemd/system/node-infra-manage.service"):
        files[path] = node / "image/rootfs" / path
    with tarfile.open(fileobj=out, mode="w", format=tarfile.USTAR_FORMAT) as tar:
        for dest, path in sorted(files.items()):
            if not path.is_file() or path.is_symlink():
                raise ValueError(f"expected a regular file at {path}")
            with path.open("rb") as source:
                if path in (args.node_ctl, args.runtime):
                    header = source.read(20)
                    if header[:6] != b"\x7fELF\x02\x01" or header[18:20] != b">\0":
                        raise ValueError(f"expected a Linux amd64 ELF binary at {path}")
                add(tar, dest, source, 0o644 if dest.endswith(".service") else 0o755)


def assemble(args, base, out):
    metadata, = json.load(base.extractfile("manifest.json"))
    cfg = json.load(base.extractfile(metadata["Config"]))
    if (cfg["os"], cfg["architecture"]) != ("linux", "amd64"):
        raise ValueError("expected linux/amd64")
    layers = []
    ids = cfg["rootfs"]["diff_ids"]
    for path, expected in zip(metadata["Layers"], ids, strict=True):
        with base.extractfile(path) as src:
            entry = blob(out, src, "layer.v1.tar")
            if entry["digest"] != expected:
                raise ValueError(f"base layer mismatch in {path}")
            layers.append(entry)
    with tempfile.TemporaryFile() as scratch:
        layer(args, scratch)
        layers.append(blob(out, scratch, "layer.v1.tar"))
    ids.append(layers[-1]["digest"])
    cfg["history"].append({"created_by": "piloter/hack/build-worker.py"})
    labels = cfg["config"]["Labels"]
    labels["io.kuasar-sandbox.pilot.base"] = labels.pop("io.kuasar-sandbox.node-infra.release")
    labels.update({
        "org.opencontainers.image.title": "Pilot Worker",
        "org.opencontainers.image.version": args.tag.rsplit(":", 1)[-1],
        "org.opencontainers.image.revision": args.main_revision,
        "io.kuasar-sandbox.pilot.orchestrator": args.orchestrator_revision,
    })
    config = blob(out, encode(cfg), "config.v1+json")
    manifest = blob(out, encode({"schemaVersion": 2, "mediaType": OCI + "manifest.v1+json",
                                "config": config, "layers": layers}), "manifest.v1+json")
    manifest["platform"] = {"os": "linux", "architecture": "amd64"}
    manifest["annotations"] = {"org.opencontainers.image.ref.name": args.tag,
                               "io.containerd.image.name": args.tag}
    add(out, "oci-layout", encode({"imageLayoutVersion": "1.0.0"}))
    add(out, "index.json", encode({"schemaVersion": 2, "manifests": [manifest]}))
    return manifest["digest"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("base", "main", "runtime", "node-ctl", "output"):
        parser.add_argument("--" + name, required=True, type=Path)
    parser.add_argument("--main-revision", default="0a5c971b1bcfa276d60dd389762d0b8dec7320ad")
    parser.add_argument("--orchestrator-revision", default="b9592dbc84429da3486286e5e12879051395d6cb")
    parser.add_argument("--tag", default="ghcr.io/kuasar-sandbox/piloter/node-infra:v0.1.0-rc.1")
    args = parser.parse_args()
    with args.base.open("rb") as source, tempfile.TemporaryFile() as contents:
        if digest(source) != "sha256:" + BASE_HASH:
            raise ValueError("wrong release-v0.4.0 archive SHA-256")
        with gzip.GzipFile(fileobj=source, mode="rb") as stream:
            shutil.copyfileobj(stream, contents)
        contents.seek(0)
        with tarfile.open(fileobj=contents, mode="r:") as base, args.output.open("xb") as target:
            with gzip.GzipFile(filename="", fileobj=target, mode="wb", mtime=0, compresslevel=6) as zipped:
                with tarfile.open(fileobj=zipped, mode="w|", format=tarfile.USTAR_FORMAT) as archive:
                    image = assemble(args, base, archive)
    print(args.tag.rsplit(":", 1)[0] + "@" + image)
    with args.output.open("rb") as f:
        print(digest(f), args.output)


if __name__ == "__main__":
    main()

# SPDX-License-Identifier: Apache-2.0
"""Run with python3 -B test/test_backup.py -v on a Linux filesystem."""

import argparse
import base64
import copy
import fcntl
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "hack"))
import backup


def metadata(name, uid):
    return {"name": name, "uid": uid, "labels": {
        backup.PREFIX + "set-uid": "set-uid", backup.PREFIX + "ordinal": "0"}}


def encoded(value):
    return base64.b64encode(value.encode()).decode()


def objects():
    m = metadata("lab-0", "worker-uid")
    m.update({"annotations": {backup.PREFIX + "maintenance": "true"}, "generation": 2,
              "ownerReferences": [{"kind": "WorkerSet", "controller": True,
                                   "name": "lab", "uid": "set-uid"}]})
    site = {"manifest.yaml": "sensitive: site-value"}
    name = "data-set-uid-0"
    return {
        "workers." + backup.GROUP: {
            "metadata": m, "spec": {"desiredState": "Maintenance", "ordinal": 0,
                                    "revisionName": "rev"},
            "status": {"observedGeneration": 2, "currentRevision": "rev", "conditions": [{
                "type": "Ready", "status": "False", "reason": "Maintenance", "observedGeneration": 2}],
                "stoppedPodUID": "pod-uid", "authorizedPodUID": "pod-uid", "podRef": {"uid": "pod-uid"},
                "nodeName": "host", "nodeUID": "node-uid", "containerID": "cri://abc",
                "dataClaimName": name, "dataClaimUID": "claim-uid", "dataKeyUID": "key-uid",
                "dataBindingUID": "record-uid", "dataVolumeUID": "pv-uid"}},
        "workersets." + backup.GROUP: {"metadata": metadata("lab", "set-uid"), "spec": {}},
        "pvc": {"metadata": metadata(name, "claim-uid"), "status": {"phase": "Bound"},
                "spec": {"volumeName": "storage"}},
        "pv": {"metadata": metadata("storage", "pv-uid"), "status": {"phase": "Bound"},
               "spec": {"claimRef": {"namespace": "team", "name": name, "uid": "claim-uid"},
                        "csi": {"driver": "example.com", "volumeHandle": "disk-id"}}},
        "secret": {"metadata": metadata("key-set-uid-0", "key-uid"), "immutable": True,
                   "data": {"key": encoded("a" * 64)}},
        "configmap": {"metadata": metadata("bound-set-uid-0", "record-uid"), "immutable": True,
                      "data": {"claim": "claim-uid", "volume": "pv-uid", "key": "key-uid",
                               "driver": "example.com", "handle": "disk-id"}},
        "pilot-site": {"metadata": metadata("pilot-site", "site-uid"), "data": site},
        "pods": {"items": []}, "volumeattachments.storage.k8s.io": {"items": []},
        "controllerrevisions.apps": {
            "metadata": {"name": "pilot-set-uid-rev", "uid": "revision",
                         "ownerReferences": [{"controller": True, "uid": "set-uid"}]},
            "data": {"siteRevision": backup.sha(backup.canonical({
                name: encoded(value) for name, value in site.items()}))[:24], "image": "worker-image"}},
    }


class BackupTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.data = self.root / "original"
        self.data.mkdir()
        self.point = self.root / "backup"
        self.identity = self.data / ".pilot-identity"
        self.identity.write_text(json.dumps({"PILOT_SET_UID": "set-uid", "PILOT_ORDINAL": "0",
                                             "PILOT_POD_UID": "pod-uid"}))
        self.objects = objects()
        reader = patch.object(backup, "get", side_effect=lambda ns, resource, name="":
                              self.objects["pilot-site" if name == "pilot-site" else resource])
        reader.start()
        self.addCleanup(reader.stop)
        log = patch("sys.stdout", new_callable=io.StringIO)
        self.stdout = log.start()
        self.addCleanup(log.stop)

    def invoke(self, action, target=None):
        rehearsal = action == "rehearse"
        backup.run(argparse.Namespace(action=action, worker="lab-0", namespace="team",
                                      data=None if rehearsal else target or self.data,
                                      scratch=target if rehearsal else None, backup=self.point,
                                      site_config="pilot-site", site_secret=""))

    def test_roundtrip(self):
        db = self.data / "sparse"
        with db.open("wb") as file:
            file.seek(4 * 1024 * 1024)
            file.write(b"point")
        os.setxattr(db, "user.pilot", b"test")
        (self.data / "hard").hardlink_to(db)
        (self.data / "link").symlink_to("sparse")
        dest = self.root / "empty"
        self.invoke("create")
        self.invoke("verify")
        self.invoke("rehearse", dest)
        self.invoke("verify", dest)
        self.assertTrue((dest / "hard").samefile(dest / "sparse"))
        self.assertEqual(os.readlink(dest / "link"), "sparse")
        self.assertEqual(os.getxattr(dest / "sparse", "user.pilot"), b"test")
        self.assertLess((dest / "sparse").stat().st_blocks * 512, db.stat().st_size)
        self.assertEqual((dest / "sparse").read_bytes(), db.read_bytes())
        with self.assertRaises(backup.Refused):
            self.invoke("rehearse", dest)
        output = self.stdout.getvalue() + (self.point / "receipt.json").read_text()
        for value in ("a" * 64, encoded("a" * 64), "site-value", "disk-id"):
            self.assertNotIn(value, output)
        (dest / "extra").touch()
        with self.assertRaises(backup.Refused):
            self.invoke("verify", dest)

    def test_rejects_active_or_wrong_identity(self):
        worker = "workers." + backup.GROUP
        for resource, field, update in (
            (worker, "spec", {"desiredState": "Running"}),
            (worker, "status", {"stoppedPodUID": "other"}),
            (worker, "status", {"observedGeneration": 1}),
            ("configmap", "metadata", {"uid": "recreated"}),
            ("pv", "metadata", {"uid": "changed"}),
            ("pv", "spec", {"csi": {"driver": "example.com", "volumeHandle": "other"}}),
            ("pilot-site", "data", {"manifest.yaml": "new"}),
        ):
            with self.subTest(resource=resource, field=field):
                self.objects = objects()
                self.objects[resource][field].update(update)
                with self.assertRaises(backup.Refused):
                    self.invoke("create")
        self.objects = objects()
        self.objects["pods"]["items"].append({"metadata": {"name": "writer"}, "spec": {
            "volumes": [{"persistentVolumeClaim": {"claimName": "data-set-uid-0"}}]}})
        with self.assertRaises(backup.Refused):
            self.invoke("create")
        self.objects = objects()
        self.objects["volumeattachments.storage.k8s.io"]["items"].append(
            {"spec": {"source": {"persistentVolumeName": "storage"}}})
        with self.assertRaises(backup.Refused):
            self.invoke("create")
        self.assertFalse(self.point.exists())

    def test_lock_and_volume_identity(self):
        fd = os.open(self.data, os.O_RDONLY | os.O_DIRECTORY)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            with self.assertRaisesRegex(backup.Refused, "holds"):
                self.invoke("create")
        finally:
            os.close(fd)
        self.assertFalse((self.point / "receipt.json").exists())
        self.point = self.root / "wrong"
        self.identity.write_text('{"PILOT_SET_UID": "other"}')
        with self.assertRaisesRegex(backup.Refused, "identity"):
            self.invoke("create")

    def test_tampering(self):
        self.invoke("create")
        dest = self.root / "scratch"
        self.objects["secret"]["data"]["key"] = encoded("b" * 64)
        with self.assertRaisesRegex(backup.Refused, "authentication"):
            self.invoke("rehearse", dest)
        self.objects = objects()
        receipt = self.point / "receipt.json"
        valid = receipt.read_bytes()
        altered = json.loads(valid)
        altered["created"] = "changed"
        receipt.write_text(json.dumps(altered))
        with self.assertRaisesRegex(backup.Refused, "authentication"):
            self.invoke("rehearse", dest)
        receipt.write_bytes(valid)
        with (self.point / "data.tar").open("ab") as archive:
            archive.write(b"extra")
        with self.assertRaisesRegex(backup.Refused, "checksum"):
            self.invoke("rehearse", dest)
        self.assertFalse(dest.exists())

    def test_state_changed_mid_backup(self):
        initial = backup.evidence(argparse.Namespace(worker="lab-0", namespace="team",
                                                      site_config="pilot-site", site_secret=""))
        changed = copy.deepcopy(initial)
        changed[0]["worker"]["uid"] = "other"
        with patch.object(backup, "evidence", side_effect=[initial, changed]):
            with self.assertRaisesRegex(backup.Refused, "changed"):
                self.invoke("create")
        self.assertFalse((self.point / "receipt.json").exists())


if __name__ == "__main__":
    unittest.main()

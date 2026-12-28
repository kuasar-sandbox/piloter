# SPDX-License-Identifier: Apache-2.0
"""Offline checks for the exact stdin stream and in-Pod import code."""
import argparse
import base64
import contextlib
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "hack"))
import quickstart as qs


class QuickstartTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.key = "a" * 64
        self.secret = "b" * 64
        self.api_key = "e2b_" + "c" * 72
        root = "d" * 64
        self.ref = f"file://{root}.bundle@manifest:{root}@location:sample"
        self.template = "e2b-img-" + base64.urlsafe_b64encode(self.ref.encode()).decode().rstrip("=")
        files = {"template-id": self.template, "location": "sample", "manifest-key": self.key,
                 "api-secret": self.secret, "api-key": self.api_key}
        for name, data in files.items():
            (self.root / name).write_text(data + "\n")
        self.bundle = self.root / (root + ".bundle")
        self.bundle.write_bytes(b"sample\x00\n" * 12000)

    def test_invalid_seed(self):
        (self.root / "location").write_text("../escape")
        with self.assertRaises(ValueError):
            qs.read_seed(self.root)
        (self.root / "location").write_text("other")
        with self.assertRaisesRegex(ValueError, "template-id"):
            qs.read_seed(self.root)
        (self.root / "location").write_text("sample")
        (self.root / "api-key").write_text(self.api_key + "extra")
        with self.assertRaisesRegex(ValueError, "^invalid api-key$"):
            qs.read_seed(self.root)

    def test_stream_and_publish(self):
        def executable(name, body):
            cmd = self.root / name
            cmd.write_text("#!/bin/sh\nset -eu\n" + body)
            cmd.chmod(0o700)

        executable("kubectl", """
test "$1" = exec
while [ "$1" != -- ]; do shift; done
shift
exec "$@" 2>"$TESTDIR/external.log"
""")
        executable("manifest-ctl", """
test "$1" = load && test "${#MANIFEST_KEY}" = 64
test ! -f "$TESTDIR/invalid"
""")
        executable("node-ctl", """
test "$1" = manifest-key && test "${#API_SECRET}" = 64
if [ "$2" = check ]; then
  if [ -e "$TESTDIR/registered" ]; then echo present; else echo absent; fi
else
  echo added | tee -a "$TESTDIR/registered"
fi
""")
        env = {"TESTDIR": str(self.root), "PILOT_POD_UID": "test-uid",
               "PATH": str(self.root) + ":" + os.environ["PATH"]}
        remote = qs.IMPORT.replace("/var/lib/node-infra/locations", str(self.root / "data"))
        remote = remote.replace("/opt/node-infra/bin:", "")
        _, bundle, location, ref, creds, _ = qs.read_seed(self.root)

        def load():
            qs.import_bundle(["kubectl"], "lab-0", "test-uid", bundle, location, ref, creds)

        bucket = hashlib.sha256(b"sample").hexdigest()
        target = self.root / "data" / bucket[:2] / bucket[2:4] / "sample" / bundle.name
        with patch.dict(os.environ, env), patch.object(qs, "IMPORT", remote), \
                patch("quickstart.subprocess.Popen", wraps=subprocess.Popen) as commands:
            load()
            load()
            self.assertEqual(target.read_bytes(), bundle.read_bytes())
            self.assertEqual(target.stat().st_mode & 0o777, 0o600)
            self.assertEqual((self.root / "registered").read_text(), "added\n")
            with self.assertRaises(RuntimeError):
                bundle.write_bytes(b"conflict")
                load()
            self.assertNotEqual(target.read_bytes(), bundle.read_bytes())
            target.unlink()
            (self.root / "invalid").touch()
            with self.assertRaises(RuntimeError):
                load()
            self.assertFalse(target.exists())
            for key in (self.key, self.secret, self.api_key):
                self.assertNotIn(key, str(commands.call_args_list))

    def test_two_authorized_workers(self):
        args = argparse.Namespace(user="root", namespace="research", seed_dir=self.root, existing=None)
        state = {"status": {"authorizedPodUID": "uid", "podRef": {"uid": "uid"}}}
        with patch("quickstart.importlib.util.find_spec", return_value=True), \
                patch("quickstart.shutil.which", return_value="kubectl"), \
                patch("quickstart.provision", return_value=["lab-0", "lab-1"]), \
                patch("quickstart.subprocess.check_output", return_value=json.dumps(state)), \
                patch("quickstart.subprocess.run") as execute, \
                patch("quickstart.import_bundle") as upload, \
                patch("quickstart.forward", side_effect=lambda *_: contextlib.nullcontext(
                    {"3000": 10001, "3001": 10002})):
            qs.run(args)
            self.assertEqual([c.args[1] for c in upload.call_args_list], ["lab-0", "lab-1"])
            sdk = [c.kwargs["env"] for c in execute.call_args_list if "env" in c.kwargs]
            self.assertEqual(len(sdk), 2)
            for env in sdk:
                self.assertEqual(env["E2B_API_URL"], "http://127.0.0.1:10001")
                self.assertEqual(env["E2B_SANDBOX_URL"], "http://127.0.0.1:10002")
                self.assertEqual(env["E2B_API_KEY"], self.api_key)
                self.assertEqual(env["TEMPLATE_ID"], self.template)

    def test_replacement_requires_committed_operation(self):
        state = {"authorizedPodUID": "pod", "podRef": {"uid": "pod"}, "permitIssued": True,
                 "dataWriterUIDs": ["pod"], "activeDataGeneration": "next",
                 "update": {"operationID": "one", "phase": "WaitingForBootstrap",
                            "committed": True, "sourceDataGeneration": "prior"}}
        self.assertEqual(qs.bootstrap_identity(state, "one"), ("pod", "next"))
        with self.assertRaises(RuntimeError):
            qs.bootstrap_identity(state, "stale")
        for change in ({"stoppedPodUID": "pod"}, {"permitIssued": False},
                       {"activeDataGeneration": "prior"}, {"dataWriterUIDs": ["unknown"]}):
            with self.assertRaises(RuntimeError):
                qs.bootstrap_identity(dict(state, **change), "one")

    def test_fresh_install(self):
        kube = ["kubectl", "-n", "scratch"]
        sample = {"metadata": {"name": "lab"}, "spec": {"replicas": 1}}
        (self.root / "config").mkdir()
        (self.root / "config/images.env").write_text(
            f"WORKER_IMAGE=example.invalid/node@sha256:{'1' * 64}\n"
            f"PILOT_IMAGE=example.invalid/pilot@sha256:{'2' * 64}\n")
        with patch.dict(os.environ, {}, clear=True), \
                patch.object(qs, "ROOT", self.root), \
                patch("quickstart.subprocess.check_output", side_effect=[b"", json.dumps(sample)]), \
                patch("quickstart.subprocess.run") as execute:
            self.assertEqual(qs.provision(kube, "scratch"), ["lab-0", "lab-1"])
            install, site, group = execute.call_args_list
            env = install.kwargs["env"]
            self.assertEqual(env["PILOT_NAMESPACE"], "scratch")
            for image in ("WORKER_IMAGE", "PILOT_IMAGE"):
                self.assertRegex(env[image], "@sha256:[0-9a-f]{64}$")
            self.assertIn("pilot-site", site.args[0])
            self.assertEqual(json.loads(group.kwargs["input"])["spec"]["replicas"], 2)
        with patch("quickstart.subprocess.check_output", return_value=b"deployment/pilot-operator"), \
                patch("quickstart.subprocess.run") as execute:
            with self.assertRaisesRegex(ValueError, "--existing"):
                qs.provision(kube, "scratch")
            execute.assert_not_called()


if __name__ == "__main__":
    unittest.main()

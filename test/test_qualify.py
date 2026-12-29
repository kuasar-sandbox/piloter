# SPDX-License-Identifier: Apache-2.0
import argparse
import json
from pathlib import Path
import subprocess
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "config/node"))
import qualify as q


class Qualification(unittest.TestCase):
    def setUp(self):
        self.args = argparse.Namespace(worker="lab-0", namespace="research", user="root", seed_dir=None)
        self.worker = {
            "metadata": {"uid": "w", "generation": 1, "resourceVersion": "123"},
            "spec": {"revisionName": "rev"},
            "status": {"conditions": [{"type": "Ready", "reason": "QualificationRequired",
                                       "status": "False", "observedGeneration": 1}],
                       "containerID": "cid", "authorizedPodUID": "p", "activeDataGeneration": "g",
                       "podRef": {"uid": "p"}, "permitIssued": True}}
        self.pod = {
            "metadata": {"uid": "p", "ownerReferences": [{"kind": "Worker", "uid": "w", "controller": True}],
                         "annotations": {q.PREFIX + name: value for name, value in
                                         [("authorized", "p"), ("permit-issued", "p"),
                                          ("data-generation", "g"), ("runtime-profile", "worker-v1")]}},
            "status": {"containerStatuses": [{"name": "worker", "ready": True,
                                               "containerID": "cid", "state": {"running": {}}}]}}
        env = patch.dict(q.os.environ, {"TEMPLATE_ID": "sample", "E2B_API_KEY": "private-test-value"})
        env.start()
        self.addCleanup(env.stop)

    def test_changed_execution(self):
        for field in ("uid", "ownerReferences", "annotations"):
            bad = {**self.pod, "metadata": {k: v for k, v in self.pod["metadata"].items() if k != field}}
            with self.assertRaises((ValueError, KeyError)):
                q.identity(self.worker, bad)

    def test_success_failure_and_replacement(self):
        for scenario in ("failure", "replaced", "ok"):
            def get(cmd, **kw):
                return json.dumps(self.worker if "worker/lab-0" in cmd else self.pod).encode()
            with patch.object(q.quickstart, "forward") as ports, patch.object(
                    q.subprocess, "check_output", get), patch.object(q.subprocess, "run") as run:
                ports.return_value.__enter__.return_value = {"3000": 10000, "3001": 10001}
                if scenario == "failure":
                    run.side_effect = subprocess.CalledProcessError(1, "probe")
                    with self.assertRaises(subprocess.CalledProcessError):
                        q.run(self.args)
                elif scenario == "replaced":
                    run.side_effect = lambda *a, **kw: self.worker["spec"].update(revisionName="other")
                    with self.assertRaises(ValueError):
                        q.run(self.args)
                else:
                    q.run(self.args)
                    cmd = run.call_args.args[0]
                    self.assertIn("patch", cmd)
                    self.assertNotIn("private-test-value", str(cmd))
                    self.assertEqual(json.loads(cmd[-1])["metadata"], {
                        "uid": "w", "resourceVersion": "123", "annotations": {q.PREFIX + "qualified-pod": "p"}})
                self.assertEqual(run.call_count, 2 if scenario == "ok" else 1)


if __name__ == "__main__":
    unittest.main()

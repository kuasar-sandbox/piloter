# SPDX-License-Identifier: Apache-2.0
"""Create a disposable sandbox on a Worker, check its files and resume it."""
import os
import secrets
import time

from e2b import Sandbox
from e2b.exceptions import SandboxException


def connect(sid):
    # A small pool may still be recovering from the preceding reservation.
    # Only retry a known sandbox ID and this explicit capacity signal.
    deadline = time.monotonic() + 90
    while True:
        try:
            return Sandbox.connect(sid)
        except SandboxException as exc:
            if "node resources temporarily unavailable" not in str(exc) or time.monotonic() >= deadline:
                raise
            time.sleep(2)



user = os.environ.get("SANDBOX_USER", "user")
template = os.environ["TEMPLATE_ID"]
sandbox = Sandbox.create(template, timeout=120)
path = "/tmp/pilot-" + secrets.token_hex(8)
value = secrets.token_hex(16)
try:
    lines = []
    result = sandbox.commands.run(
        "echo first; sleep 0.1; echo second", user=user, cwd="/tmp", on_stdout=lines.append
    )
    assert result.exit_code == 0 and "".join(lines).splitlines() == ["first", "second"]
    sandbox.files.write(path, value, user=user)
    assert sandbox.files.read(path, user=user) == value
    if hasattr(sandbox, "beta_pause"):
        sandbox.beta_pause()
    else:
        sandbox.pause()
    sandbox = connect(sandbox.sandbox_id)
    assert sandbox.files.read(path, user=user) == value
finally:
    sandbox.kill()
print("Worker passed command streaming, file, pause, resume and delete checks")

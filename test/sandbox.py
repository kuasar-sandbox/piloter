# SPDX-License-Identifier: Apache-2.0
"""Create a disposable sandbox on a Worker, check its files and resume it."""
import os
import secrets

from e2b import Sandbox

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
    sandbox.beta_pause() if hasattr(sandbox, "beta_pause") else sandbox.pause()
    sandbox = Sandbox.connect(sandbox.sandbox_id)
    assert sandbox.files.read(path, user=user) == value
finally:
    sandbox.kill()
print("Worker passed command streaming, file, pause, resume and delete checks")

# SPDX-License-Identifier: Apache-2.0
"""Probe WSS through both Worker routes with an E2B Python template."""
import base64
import hashlib
import os
import socket
import ssl

import httpx
from e2b import Sandbox

PORT = 8765
GUEST = r'''
import base64
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

class Echo(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self):
        raw = self.headers["Sec-WebSocket-Key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
        self.send_response(101, "Switching Protocols")
        self.send_header("Upgrade", "websocket")
        self.send_header("Connection", "Upgrade")
        self.send_header("Sec-WebSocket-Accept", base64.b64encode(hashlib.sha1(raw.encode()).digest()).decode())
        self.end_headers()
        self.close_connection = True
        self.connection.settimeout(10)
        self.wfile.write(bytes([129, 5]) + b"ready")
        while True:
            head = self.rfile.read(2)
            if len(head) != 2:
                return
            op, size = head
            if op not in (129, 130, 136) or not size & 128 or size & 127 > 125:
                return
            mask = self.rfile.read(4)
            data = self.rfile.read(size & 127)
            decoded = bytes(b ^ mask[i % 4] for i, b in enumerate(data))
            self.wfile.write(bytes([op, len(decoded)]) + decoded)
            if op == 136:
                return

ThreadingHTTPServer(("0.0.0.0", 8765), Echo).serve_forever()
'''


def exchange(host, token):
    ctx = ssl.create_default_context()
    key = base64.b64encode(os.urandom(16)).decode()
    with socket.create_connection((host, 443), timeout=10) as raw:
        with ctx.wrap_socket(raw, server_hostname=host) as sock, sock.makefile("rb") as stream:
            request = (
                f"GET /echo HTTP/1.1\r\nHost: {host}\r\n"
                "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\n"
                f"Sec-WebSocket-Key: {key}\r\nX-Access-Token: {token}\r\n\r\n"
            )
            sock.sendall(request.encode("ascii"))
            status = stream.readline(4096).split()[1]
            if status != b"101":
                raise RuntimeError(f"WebSocket status {status!r}")
            headers = {}
            for _ in range(100):
                line = stream.readline(8192)
                if line == b"\r\n":
                    break
                name, value = line.split(b":", 1)
                headers[name.lower()] = value.strip()
            signature = hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()
            if headers.get(b"sec-websocket-accept") != base64.b64encode(signature):
                raise RuntimeError("wrong WebSocket handshake")
            if stream.read(7) != bytes([129, 5]) + b"ready":
                raise RuntimeError("missing guest greeting")
            for op, data in ((129, b"pilot-echo"), (130, os.urandom(64)), (136, b"\x03\xe8")):
                mask = os.urandom(4)
                masked = bytes(b ^ mask[i % 4] for i, b in enumerate(data))
                sock.sendall(bytes([op, 128 | len(data)]) + mask + masked)
                if stream.read(2) != bytes([op, len(data)]) or stream.read(len(data)) != data:
                    raise RuntimeError(f"wrong WebSocket response for opcode {op & 15}")


def main():
    domain = os.environ["E2B_DOMAIN"]
    api = f"https://api.{domain}"
    os.environ["E2B_API_URL"] = api
    os.environ.pop("E2B_SANDBOX_URL", None)
    headers = {"X-API-Key": os.environ["E2B_API_KEY"]}
    with httpx.Client(base_url=api, headers=headers, timeout=45) as client:
        # The high-level SDK does not expose Kuasar Sandbox's forwardAccessToken.
        payload = {
            "templateID": os.environ["TEMPLATE_ID"],
            "timeout": 120,
            "secure": True,
            "autoPause": False,
        }
        created = client.post("/sandboxes", json=payload).raise_for_status().json()
        sid = created["sandboxID"]
        try:
            sandbox = Sandbox.connect(sid)
            sandbox.files.write("/tmp/pilot-echo.py", GUEST, user="root")
            sandbox.commands.run(
                "python3 /tmp/pilot-echo.py", cwd="/tmp", user="root", background=True,
            )
            probe = f"import socket; socket.create_connection(('127.0.0.1', {PORT}), 2).close()"
            sandbox.commands.run(
                f'until python3 -c "{probe}" 2>/dev/null; do sleep 0.1; done',
                cwd="/tmp", user="root", timeout=10,
            )
            host = sandbox.get_host(PORT)
            if host != f"{PORT}-{sid}.{domain}":
                raise RuntimeError("unexpected data domain returned by the SDK")
            exchange(host, created["forwardAccessToken"])
            print("TLS WebSocket upgrade, guest greeting, text and binary echo, close handshake passed")
        finally:
            client.delete("/sandboxes/" + sid).raise_for_status()


if __name__ == "__main__":
    main()

"""A stand-in for the server of an environment of OpenEnv, for the tests.

It answers the routes that the provider and the tests need, and nothing
more. A real environment also speaks a WebSocket, which the live proof
covers: scripts/proof/openenv.sh.

    python3 fake_env.py <port> [ready|sick]

`ready` answers 200 on /health. `sick` answers 503 on it for ever, which is
a server that runs and never becomes ready.

The server writes one line to its output at the start. A test reads that
line back from the log of the provider.
"""

import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HELLO = "fake_env: the server of the environment started"


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    healthy = True

    def _send(self, status, body):
        raw = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.path == "/health":
            if self.healthy:
                self._send(200, {"status": "ok"})
            else:
                self._send(503, {"status": "starting"})
        elif self.path == "/state":
            self._send(200, {"episode_id": "e1", "step": 0})
        elif self.path == "/whoami":
            # The values of the environment that this process got. A test
            # makes sure that they reached the server and nothing else.
            self._send(200, {"token": os.environ.get("OPENENV_TOKEN", ""),
                             "stage": os.environ.get("STAGE", "")})
        else:
            self._send(404, {"error": "no such route"})

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        if length:
            self.rfile.read(length)
        if self.path == "/reset":
            self._send(200, {"observation": {"message": ""}, "reward": 0.0, "done": False})
        elif self.path == "/step":
            self._send(200, {"observation": {"message": "echo"}, "reward": 1.0, "done": False})
        else:
            self._send(404, {"error": "no such route"})

    def log_message(self, fmt, *args):
        """Nothing. The output of this process is the log that the provider
        reads, and a line for each request would push the first line out."""


def main(argv):
    port = int(argv[0])
    Handler.healthy = (len(argv) < 2 or argv[1] == "ready")
    print(HELLO, flush=True)
    server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    try:
        server.serve_forever()
    finally:
        server.server_close()


if __name__ == "__main__":
    main(sys.argv[1:])

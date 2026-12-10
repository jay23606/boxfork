"""A stand-in for the server of an environment of OpenEnv, for the tests.

It answers the routes that the provider and the tests need, and nothing
more. A real environment also speaks a WebSocket, which the live proof
covers: scripts/proof/openenv.sh.

    python3 fake_env.py <port> [ready|sick|mute]

`ready` answers 200 on /health. `sick` answers 503 on it for ever, which is
a server that runs and never becomes ready. `mute` takes a connection and
answers nothing at all, which is the server that a poll of /health waits the
whole of its own timeout for.

The server writes one line to its output at the start. A test reads that
line back from the log of the provider.
"""

import json
import os
import socket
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


def mute(port):
    """Take every connection and answer nothing, for ever.

    A poll of `/health` then waits the whole of its own timeout, five
    seconds, and the wait of the provider must still keep to the time that
    its caller gave it. The connections are kept so that none of them is
    closed, which would be an answer of a kind.
    """
    listener = socket.create_server(("127.0.0.1", port))
    held = []
    print(HELLO, flush=True)
    try:
        while True:
            held.append(listener.accept()[0])
    finally:
        listener.close()


def main(argv):
    port = int(argv[0])
    mode = argv[1] if len(argv) > 1 else "ready"
    if mode not in ("ready", "sick", "mute"):
        raise SystemExit("fake_env.py: %r is not a mode; give ready, sick or mute" % mode)
    if mode == "mute":
        mute(port)
        return
    Handler.healthy = (mode == "ready")
    # The listener comes before the hello line, so that a port which is
    # taken reads as what it is and not as a server that never answered.
    try:
        server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    except OSError as e:
        print("fake_env: cannot listen on 127.0.0.1:%d: %s" % (port, e), flush=True)
        raise SystemExit(3)
    print(HELLO, flush=True)
    try:
        server.serve_forever()
    finally:
        server.server_close()


if __name__ == "__main__":
    main(sys.argv[1:])

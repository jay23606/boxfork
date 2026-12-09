"""A TCP relay to the test server, on an event loop of its own.

It counts the connections that clients open to it, and it can speak TLS to
its clients, so that a test sees what goes over the wire.
"""

import asyncio
import contextlib
import os
import socket
import subprocess
import threading
import urllib.parse

_PEEK = socket.MSG_PEEK | getattr(socket, "MSG_DONTWAIT", 0)


def _closed_by_the_client(sock):
    """True once the client closed its end of a connection: a peek reads no
    bytes then. The kernel answers from the close itself, so it answers for
    every connection the client closed before it opened the one it opens next.

    The peek is on a copy of the socket, closed again at once: a copy that
    stayed open would hold the connection open after the relay closed it."""
    try:
        with sock.dup() as copy:
            return copy.recv(1, _PEEK) == b""
    except BlockingIOError:
        return False
    except OSError:
        return True


class Relay:
    def __init__(self, test, tls=None, target=None):
        parts = urllib.parse.urlsplit(target or os.environ["BOXFORK_URL"])
        self._to = (parts.hostname, parts.port)
        #: Connections accepted, and open at most at one time.
        self.accepted = self.most = 0
        #: The client's socket of each connection that counts as open.
        self._sockets = set()
        self._writers = set()
        self._tasks = set()
        self._loop = asyncio.new_event_loop()
        # A client that refuses the certificate is a case under test, not news.
        self._loop.set_exception_handler(lambda loop, context: None)
        self._thread = threading.Thread(target=self._loop.run_forever, name="relay", daemon=True)
        self._thread.start()
        self._server = self._call(asyncio.start_server(self._serve, "127.0.0.1", 0, ssl=tls))
        self.port = self._server.sockets[0].getsockname()[1]
        self.url = "%s://127.0.0.1:%d" % ("https" if tls else "http", self.port)
        test.addCleanup(self.close)

    @property
    def open(self):
        """How many connections are open. A connection the client closed
        leaves the count at the next accept, where the count must be exact,
        and when the relay reaches the end of the connection."""
        return len(self._sockets)

    @contextlib.contextmanager
    def held(self):
        """Stop the relay's loop while the block runs. What a client does in
        the block then reaches the relay in one wake-up, as it does on a busy
        machine: a close and the connection that follows it arrive together."""
        held, go = threading.Event(), threading.Event()

        def stop():
            held.set()
            go.wait()
        self._loop.call_soon_threadsafe(stop)
        held.wait(10)
        try:
            yield
        finally:
            go.set()

    def _call(self, coro):
        return asyncio.run_coroutine_threadsafe(coro, self._loop).result()

    async def _serve(self, reader, writer):
        self._tasks.add(asyncio.current_task())
        self.accepted += 1
        sock = writer.get_extra_info("socket")
        # The count has to be exact here, where it grows, because `most` is
        # taken from it. A connection the client closed is not open, also
        # before this relay reached the end of it: it reaches that end some
        # steps after the close, once both halves of the connection are
        # finished. A client closes a connection and opens the next one in
        # the same breath, and the closed one must not count towards it.
        self._sockets -= {s for s in self._sockets if _closed_by_the_client(s)}
        self._sockets.add(sock)
        self.most = max(self.most, len(self._sockets))
        try:
            up_reader, up_writer = await asyncio.open_connection(*self._to)
            self._writers |= {writer, up_writer}
            await asyncio.gather(self._pipe(reader, up_writer), self._pipe(up_reader, writer))
        finally:
            self._sockets.discard(sock)
            writer.close()

    @staticmethod
    async def _pipe(reader, writer):
        with contextlib.suppress(OSError):
            while True:
                data = await reader.read(1 << 16)
                if not data:
                    break
                writer.write(data)
                await writer.drain()
        writer.close()

    def close(self):
        async def stop():
            self._server.close()
            for w in list(self._writers):
                w.transport.abort()
            await asyncio.gather(*self._tasks, return_exceptions=True)
        self._call(stop())
        self._loop.call_soon_threadsafe(self._loop.stop)
        self._thread.join()
        self._loop.close()


def certificate(folder):
    """A certificate for localhost and 127.0.0.1 and its key, made with openssl: (cert, key)."""
    cert, key = os.path.join(folder, "relay-cert.pem"), os.path.join(folder, "relay-key.pem")
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", cert,
                    "-days", "1", "-subj", "/CN=localhost", "-addext", "subjectAltName=DNS:localhost,IP:127.0.0.1"],
                   check=True, capture_output=True)
    return cert, key

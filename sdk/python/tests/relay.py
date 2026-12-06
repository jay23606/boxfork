"""A TCP relay to the test server, on an event loop of its own.

It counts the connections that clients open to it, and it can speak TLS to
its clients, so that a test sees what goes over the wire.
"""

import asyncio
import contextlib
import os
import subprocess
import threading
import urllib.parse


class Relay:
    def __init__(self, test, tls=None, target=None):
        parts = urllib.parse.urlsplit(target or os.environ["BOXFORK_URL"])
        self._to = (parts.hostname, parts.port)
        #: Connections accepted, open now, and open at most at one time.
        self.accepted = self.open = self.most = 0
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

    def _call(self, coro):
        return asyncio.run_coroutine_threadsafe(coro, self._loop).result()

    async def _serve(self, reader, writer):
        self._tasks.add(asyncio.current_task())
        self.accepted += 1
        self.open += 1
        self.most = max(self.most, self.open)
        try:
            up_reader, up_writer = await asyncio.open_connection(*self._to)
            self._writers |= {writer, up_writer}
            await asyncio.gather(self._pipe(reader, up_writer), self._pipe(up_reader, writer))
        finally:
            self.open -= 1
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

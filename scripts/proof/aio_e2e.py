"""Proves the async Python client (boxfork.aio) end to end, on a real daemon.

From one thread and one event loop it starts several sandboxes at the same
time and drives them: streamed commands, uploads and downloads, a snapshot,
a reset and a kill. Then it proves the connections the client keeps: a
callback of a streamed command that calls the daemon while the streamed
commands hold every connection, a kept connection used again after a pause
longer than the daemon's ReadHeaderTimeout (10 s), and a new connection
after a pause longer than its IdleTimeout (2 min), when the daemon closed
the old one. A relay in this program counts the connections.

    BOXFORK_URL=http://127.0.0.1:7070 BOXFORK_API_KEY=abx_... python3 -I scripts/proof/aio_e2e.py

N is the number of sandboxes at the same time (default: 8). PROOF_DIR is the
directory in a sandbox for its files (default: /work). Prints PASS or FAIL
for each check; exits 1 if a check failed.
"""

import asyncio
import hashlib
import os
import sys
import tempfile
import time
import urllib.parse

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "sdk", "python", "src"))
from boxfork import AsyncSandbox, NotFound

URL = os.environ["BOXFORK_URL"].rstrip("/")
N = int(os.environ.get("N", "8"))
W = os.environ.get("PROOF_DIR", "/work")
#: The daemon's http.Server: ReadHeaderTimeout 10 s, IdleTimeout 2 min (cmd/boxfork/main.go).
PAST_HEADER_TIMEOUT, PAST_IDLE_TIMEOUT = 15, 135
FAILS = []


def check(name, ok, detail=""):
    print(("PASS  " if ok else "FAIL  ") + name + ("" if ok or not detail else ": " + str(detail)[:500]), flush=True)
    if not ok:
        FAILS.append(name)
    return ok


class Relay:
    """A TCP relay to the daemon on the running loop. It counts the connections
    the client opens, and closes the client's side when the daemon closes its own."""

    def __init__(self):
        self.accepted = 0
        self._server = None

    async def start(self):
        self._server = await asyncio.start_server(self._serve, "127.0.0.1", 0)
        return "http://127.0.0.1:%d" % self._server.sockets[0].getsockname()[1]

    async def _serve(self, reader, writer):
        self.accepted += 1
        to = urllib.parse.urlsplit(URL)
        up_reader, up_writer = await asyncio.open_connection(to.hostname, to.port or 80)
        await asyncio.gather(self._pipe(reader, up_writer), self._pipe(up_reader, writer))

    @staticmethod
    async def _pipe(reader, writer):
        """Copies one way. A close goes on as a close, and a reset as a reset."""
        try:
            while True:
                data = await reader.read(1 << 16)
                if not data:
                    break
                writer.write(data)
                await writer.drain()
        except OSError:
            writer.transport.abort()
            return
        writer.close()

    def close(self):
        self._server.close()


async def many(local, digest):
    """N sandboxes at the same time: create, streamed run, upload, download, snapshot, reset, kill."""
    began = time.monotonic()
    sbxs = await asyncio.gather(*(AsyncSandbox.create(timeout=600) for _ in range(N)))
    check("%d sandboxes start at the same time (%.1f s)" % (N, time.monotonic() - began),
          len({s.id for s in sbxs}) == N)
    listed = {info.id for info in await AsyncSandbox.list()}
    check("the daemon lists each of them", {s.id for s in sbxs} <= listed)

    async def streamed(i, sbx):
        seen = []

        async def note(text):
            seen.append((time.monotonic(), text))
        r = await sbx.run(f"echo first {i}; sleep 2; echo second {i}", on_stdout=note)
        ended = time.monotonic()
        early = bool(seen) and seen[0][1].startswith("first") and ended - seen[0][0] > 1
        return r.stdout == f"first {i}\nsecond {i}\n" and "".join(t for _, t in seen) == r.stdout, early
    results = await asyncio.gather(*(streamed(i, s) for i, s in enumerate(sbxs)))
    check("a streamed command in each gives its output to the callback", all(r[0] for r in results), results)
    check("the first line arrives before the command ends", all(r[1] for r in results), results)

    async def files(i, sbx):
        up = await sbx.files.upload(local, f"{W}/up.bin")
        mode = (await sbx.files.stat(f"{W}/up.bin")).mode
        back = os.path.join(os.path.dirname(local), f"back-{i}.bin")
        down = await sbx.files.download(f"{W}/up.bin", back)
        with open(back, "rb") as f:
            same = hashlib.sha256(f.read()).hexdigest() == digest
        return up == down == os.path.getsize(local) and same, mode
    results = await asyncio.gather(*(files(i, s) for i, s in enumerate(sbxs)))
    check("a file of 1 MiB goes in and out of each the same", all(r[0] for r in results), results)
    check("upload keeps the mode of the local file", all(r[1] == "0750" for r in results), results)

    first, second = sbxs[0], sbxs[1]
    await first.files.write(f"{W}/state", "saved")
    snap = await first.snapshot()
    await second.files.write(f"{W}/later", "x")
    await second.reset(snap)
    check("a reset gives the files of the snapshot", await second.files.read(f"{W}/state") == "saved")
    check("a file made before the reset is gone", not await second.files.exists(f"{W}/later"))
    after = await second.run("echo same id")
    check("the sandbox keeps its id through the reset, and runs", after.stdout == "same id\n"
          and (await second.info).state == "running", (after.stdout, (await second.info).state))

    killed = await asyncio.gather(*(s.kill() for s in sbxs))
    check("kill removes each sandbox", all(killed) and not ({s.id for s in sbxs} & {i.id for i in await AsyncSandbox.list()}))
    check("a second kill says it was already gone", not any(await asyncio.gather(*(s.kill() for s in sbxs))))
    try:
        await first.run("true")
        check("a command in a killed sandbox raises NotFound", False, "no error")
    except NotFound as e:
        check("a command in a killed sandbox raises NotFound", e.code == "sandbox_not_found", e.code)
    await snap.delete()


async def callbacks_that_call_the_daemon():
    """With 2 connections, 2 streamed commands hold both; their callbacks call the daemon all the same."""
    sbxs = await asyncio.gather(*(AsyncSandbox.create(timeout=300) for _ in range(2)))

    async def one(sbx):
        async def note(text):
            await sbx.files.write(f"{W}/note", text)
        await sbx.run("echo noted", on_stdout=note)
        return await sbx.files.read(f"{W}/note")
    try:
        got = await asyncio.wait_for(asyncio.gather(*(one(s) for s in sbxs)), 60)
        check("a callback that calls the daemon does not wait for the connections of streamed commands",
              got == ["noted\n"] * 2, got)
    except asyncio.TimeoutError:
        check("a callback that calls the daemon does not wait for the connections of streamed commands",
              False, "no answer in 60 s")
    await asyncio.gather(*(s.kill() for s in sbxs))


async def kept_connections():
    """A connection kept across pauses, while a long command keeps the client busy."""
    relay = Relay()
    url = await relay.start()
    sbx = await AsyncSandbox.create(url=url, timeout=600)
    # It holds one connection the whole time: the client keeps the others only while a call is under way.
    held = asyncio.ensure_future(sbx.run(f"sleep {PAST_HEADER_TIMEOUT + PAST_IDLE_TIMEOUT + 20}; echo held",
                                         on_stdout=lambda _t: None))
    await asyncio.sleep(1)
    r = await sbx.run("echo a")
    before = relay.accepted
    await asyncio.sleep(PAST_HEADER_TIMEOUT)
    r2 = await sbx.run("echo b")
    check("after %d s the next call uses the kept connection" % PAST_HEADER_TIMEOUT,
          (r.stdout, r2.stdout, relay.accepted) == ("a\n", "b\n", before), (r.stdout, r2.stdout, before, relay.accepted))
    await asyncio.sleep(PAST_IDLE_TIMEOUT)
    r3 = await sbx.run("echo c")
    check("after %d s the daemon closed it, and the client opens a new one" % PAST_IDLE_TIMEOUT,
          (r3.stdout, relay.accepted) == ("c\n", before + 1), (r3.stdout, before, relay.accepted))
    check("the long command ends with its output", (await held).stdout == "held\n")
    await sbx.kill()
    relay.close()


def main():
    with tempfile.TemporaryDirectory() as d:
        local = os.path.join(d, "one-mib.bin")
        data = os.urandom(1 << 20)
        with open(local, "wb") as f:
            f.write(data)
        os.chmod(local, 0o750)
        asyncio.run(many(local, hashlib.sha256(data).hexdigest()))
    os.environ["BOXFORK_MAX_CONNECTIONS"] = "2"
    asyncio.run(callbacks_that_call_the_daemon())
    del os.environ["BOXFORK_MAX_CONNECTIONS"]
    asyncio.run(kept_connections())
    print("%d check(s) failed" % len(FAILS))
    return 1 if FAILS else 0


if __name__ == "__main__":
    sys.exit(main())

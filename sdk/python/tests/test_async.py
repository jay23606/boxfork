"""Tests of what only the async client has: one thread with many sandboxes,
cancellation and the limit of connections; and that it has every call of the
sync client.

The calls both clients have are tested in test_sdk.py, against each client.
"""

import asyncio
import contextlib
import gc
import inspect
import json
import os
import subprocess
import sys
import threading
import time
import unittest
from unittest import mock
import warnings

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))

import boxfork
from boxfork import _api, aio, sandbox
from boxfork import AsyncSandbox, Sandbox
from boxfork._ahttp import DEFAULT_MAX_CONNECTIONS
from relay import Relay
from test_sdk import NO_OUTPUT, SOME_KEY, FakeDaemon, a_sandbox, an_error

SERVER = None
DIR = ""


def setUpModule():
    global SERVER, DIR
    binary = os.environ.get("BOXFORK_TESTSERVER") or os.path.join(
        os.path.dirname(__file__), "..", "..", "..", "bin", "boxfork-testserver")
    SERVER = subprocess.Popen([binary, "--gpus", "0"], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    hello = json.loads(SERVER.stdout.readline())
    os.environ["BOXFORK_URL"], os.environ["BOXFORK_API_KEY"] = hello["url"], hello["key"]
    DIR = hello["dir"]


def tearDownModule():
    SERVER.stdin.close()
    SERVER.wait(timeout=10)
    SERVER.stdout.close()


#: Sync and async twins, and the calls of each that take no time on the daemon.
TWINS = [
    (sandbox.Sandbox, aio.AsyncSandbox), (sandbox.Commands, aio.AsyncCommands), (sandbox.Files, aio.AsyncFiles),
    (sandbox.Snapshot, aio.AsyncSnapshot), (sandbox.Volume, aio.AsyncVolume), (sandbox.Pool, aio.AsyncPool),
    (sandbox.PortForward, aio.AsyncPortForward), (sandbox.PortStream, aio.AsyncPortStream),
]
NOT_AWAITED = {"Volume.at"}
#: The calls that need no await in either client: the end of an input is
#: one system call, and nothing waits for its answer.
PLAIN = {"PortStream.end_input"}
#: The calls whose async twin returns something that is awaited and is also
#: an "async with" block, so the call itself is not a coroutine function.
AWAITED_BLOCK = {"Sandbox.create", "Sandbox.forward"}


def public(cls):
    return {name for name in dir(cls) if not name.startswith("_")}


def parameters(fn):
    return [(p.name, p.kind, p.default) for p in inspect.signature(fn).parameters.values()]


class TestParity(unittest.TestCase):
    def test_each_call_of_the_sync_client_is_in_the_async_client(self):
        for sync, async_ in TWINS:
            self.assertEqual(public(sync), public(async_), sync.__name__)
            for name in public(sync):
                where = f"{sync.__name__}.{name}"
                one, other = inspect.getattr_static(sync, name), inspect.getattr_static(async_, name)
                if isinstance(one, property):
                    self.assertIsInstance(other, property, where)
                    continue
                one, other = getattr(sync, name), getattr(async_, name)
                if not callable(one):
                    self.assertEqual(one, other, where)
                    continue
                self.assertEqual(parameters(one), parameters(other), where)
                if where in NOT_AWAITED:
                    self.assertIs(one.__func__ if hasattr(one, "__func__") else one, other, where)
                elif where in PLAIN:
                    self.assertFalse(inspect.iscoroutinefunction(other), where)
                elif where not in AWAITED_BLOCK:
                    self.assertTrue(inspect.iscoroutinefunction(other), where)
            if hasattr(sync, "__enter__"):
                self.assertTrue(hasattr(async_, "__aenter__") and hasattr(async_, "__aexit__"), sync.__name__)
        for name in ("gpus", "host_info", "run_steps"):
            self.assertEqual(parameters(getattr(sandbox, name)), parameters(getattr(aio, name)), name)
            self.assertTrue(inspect.iscoroutinefunction(getattr(aio, name)), name)
        for name in ("AsyncSandbox", "AsyncPool", "AsyncSnapshot", "AsyncVolume"):
            self.assertIn(name, boxfork.__all__)

    def test_values_are_the_same_classes(self):
        """What a call returns is the same class from both clients, so code that reads it works with either."""
        for name in ("SandboxInfo", "CommandResult", "Entry", "Mount", "GPU"):
            self.assertIs(getattr(sandbox, name), getattr(aio, name), name)


def run(main):
    """Run a test's coroutine as a program does, and fail on any connection left open."""
    with warnings.catch_warnings(record=True) as seen:
        warnings.simplefilter("always")
        result = asyncio.run(main())
        gc.collect()
    leaks = [str(w.message) for w in seen if issubclass(w.category, ResourceWarning)]
    if leaks:
        raise AssertionError("left open: %s" % leaks)
    return result


@contextlib.contextmanager
def max_connections(n):
    saved = os.environ.get("BOXFORK_MAX_CONNECTIONS")
    os.environ["BOXFORK_MAX_CONNECTIONS"] = str(n)
    try:
        yield
    finally:
        if saved is None:
            os.environ.pop("BOXFORK_MAX_CONNECTIONS")
        else:
            os.environ["BOXFORK_MAX_CONNECTIONS"] = saved


def closed(relay, within=2.0):
    """True once the relay has no connection open: it sees a close a moment after the client makes it."""
    deadline = time.monotonic() + within
    while relay.open and time.monotonic() < deadline:
        time.sleep(0.02)
    return relay.open == 0


def gone(pid, within=10.0):
    deadline = time.monotonic() + within
    while time.monotonic() < deadline:
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return True
        time.sleep(0.02)
    return False


class Base(unittest.TestCase):
    def setUp(self):
        self.addCleanup(self.remove_everything)

    def remove_everything(self):
        for info in Sandbox.list():
            Sandbox.connect(info.id).kill()


class TestManyAtOnce(Base):
    def test_120_sandboxes_from_one_thread(self):
        relay = Relay(self)
        threads = set(threading.enumerate())
        n = 120

        async def one(i):
            async with AsyncSandbox.create(url=relay.url, metadata={"n": str(i)}) as sbx:
                r = await sbx.run(f"echo {i}; sleep 0.5")
                f = os.path.join(DIR, f"many-{i}.txt")
                await sbx.files.write(f, f"file {i}")
                return r.stdout, await sbx.files.read(f), (await sbx.info).metadata["n"]

        async def main():
            began = time.monotonic()
            results = await asyncio.gather(*(one(i) for i in range(n)))
            return results, time.monotonic() - began

        results, took = run(main)
        self.assertEqual(results, [(f"{i}\n", f"file {i}", str(i)) for i in range(n)])
        # At the same time, not one after the other: in a row it is a minute of sleep alone.
        self.assertLess(took, 20)
        self.assertEqual(set(threading.enumerate()), threads)
        self.assertEqual(Sandbox.list(), [])
        # 720 requests over at most 100 connections, used again and again, and none left open.
        self.assertLessEqual(relay.most, DEFAULT_MAX_CONNECTIONS)
        self.assertLess(relay.accepted, 360)
        self.assertTrue(closed(relay))

    def test_the_limit_of_connections(self):
        relay = Relay(self)

        async def main():
            sbx = await AsyncSandbox.create(url=relay.url)
            began = time.monotonic()
            streamed = {"on_stdout": lambda _t: None}
            results = await asyncio.gather(*(sbx.run("sleep 0.2; echo done", **(streamed if i % 2 else {}))
                                             for i in range(24)))
            took = time.monotonic() - began
            await sbx.kill()
            return results, took

        with max_connections(4):
            results, took = run(main)
        self.assertEqual([r.stdout for r in results], ["done\n"] * 24)
        # Six connections in all: one for the create, the same four for the 24
        # commands, streamed or not, and one for the kill. (The relay sees a
        # close a moment late, so it is the count of all, not of those open at
        # one time, that is exact.)
        self.assertLessEqual(relay.accepted, 6)
        # Four at a time: 24 commands are six rounds of 0.2 seconds.
        self.assertGreaterEqual(took, 1.1)
        for bad in ("0", "many"):
            with max_connections(bad), self.assertRaises(boxfork.BoxforkError) as raised:
                asyncio.run(AsyncSandbox.list())
            self.assertIn("BOXFORK_MAX_CONNECTIONS", str(raised.exception))


    def test_callbacks_that_call_the_daemon(self):
        """A callback of a streamed run may call the daemon, also when streamed runs hold every connection."""
        relay = Relay(self)

        async def one(sbx):
            async def note(text):
                await sbx.files.write(os.path.join(DIR, f"note-{sbx.id}"), text)

                async def deeper(more):
                    await sbx.files.write(os.path.join(DIR, f"deeper-{sbx.id}"), more)
                await sbx.run("echo deeper", on_stdout=deeper)
            return (await sbx.run("echo hi", on_stdout=note)).stdout

        async def main():
            sbxs = [await AsyncSandbox.create(url=relay.url) for _ in range(2)]
            got = await asyncio.wait_for(asyncio.gather(*(one(s) for s in sbxs)), 20)
            files = [(await s.files.read(os.path.join(DIR, f"note-{s.id}")),
                      await s.files.read(os.path.join(DIR, f"deeper-{s.id}"))) for s in sbxs]
            for s in sbxs:
                await s.kill()
            return got, files

        with max_connections(2):
            got, files = run(main)
        self.assertEqual(got, ["hi\n", "hi\n"])
        self.assertEqual(files, [("hi\n", "deeper\n")] * 2)
        # Each level of callbacks has up to 2 connections of its own: 3 levels here.
        self.assertLessEqual(relay.most, 6)
        self.assertTrue(closed(relay))


class TestCancel(Base):
    def test_a_cancelled_command_is_stopped(self):
        for streamed in (False, True):
            pidfile = os.path.join(DIR, f"pid-{streamed}")
            options = {"on_stdout": lambda _t: None} if streamed else {}

            async def main():
                sbx = await AsyncSandbox.create()
                began = time.monotonic()
                with self.assertRaises(asyncio.TimeoutError):
                    await asyncio.wait_for(sbx.run(f"echo $$ > {pidfile}; echo started; exec sleep 300", **options), 1)
                self.assertLess(time.monotonic() - began, 5)
                # Its connection went back: with one connection allowed, the next call has it.
                after = await asyncio.wait_for(sbx.run("echo after"), 10)
                await sbx.kill()
                return after

            with max_connections(1):
                after = run(main)
            self.assertEqual(after.stdout, "after\n")
            with open(pidfile) as f:
                pid = int(f.read())
            # The daemon saw the connection close and stopped the command.
            self.assertTrue(gone(pid), f"streamed={streamed}: process {pid} still runs")

    def test_a_call_cancelled_while_it_waits_for_a_connection(self):
        never = os.path.join(DIR, "never-ran")
        relay = Relay(self)

        async def main():
            sbx = await AsyncSandbox.create(url=relay.url)
            first = asyncio.ensure_future(sbx.run("sleep 0.5; echo first"))
            await asyncio.sleep(0.1)
            second = asyncio.ensure_future(sbx.run(f"touch {never}"))
            await asyncio.sleep(0.1)
            second.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await second
            got = (await first).stdout
            third = await asyncio.wait_for(sbx.run("echo third"), 10)
            await sbx.kill()
            return got, third.stdout

        with max_connections(1):
            self.assertEqual(run(main), ("first\n", "third\n"))
        self.assertFalse(os.path.exists(never))
        # Once nothing is under way, no connection is left open.
        self.assertTrue(closed(relay))


    def test_a_cancelled_task_of_steps_leaves_nothing(self):
        """A cancel of `run_steps` while a step runs: the error reaches the
        caller, and the sandbox and the snapshots of the helper go. The sync
        client has the same test with an interrupt, in test_sdk.py."""
        started = os.path.join(DIR, "steps-started")
        os.mkfifo(started)
        ran = os.path.join(DIR, "steps-ran")

        def step(n, *then):
            return "; ".join(["echo %d >> %s" % (n, ran)] + list(then))

        def wait_until_it_runs():
            with open(started) as f:
                return f.read()

        async def main():
            task = asyncio.ensure_future(aio.run_steps(
                [step(1), step(2, "echo go > " + started, "sleep 30"), step(3)], timeout=600))
            await asyncio.to_thread(wait_until_it_runs)  # step 2 runs now
            task.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await task
            return await AsyncSandbox.list(), await aio.AsyncSnapshot.list()

        self.assertEqual(run(main), ([], []))
        with open(ran) as f:
            self.assertEqual(f.read().split(), ["1", "2"])

    def test_a_cancelled_task_says_what_it_left_behind(self):
        """A cancel while the cleanup cannot remove what the task made.

        The `CancelledError` reaches the caller and a `LeftBehind` is in the
        chain of its context. It is not always the first link of that chain: a
        caller that awaits the task it cancelled gets one `CancelledError`
        more on Python 3.9 and 3.10, and `asyncio.wait_for` adds a
        `TimeoutError` on each version. So a caller walks the chain, as the
        reference says.
        """
        running, go = threading.Event(), threading.Event()
        self.addCleanup(go.set)

        def answer(method, where, _body):
            if (method, where) == ("POST", "/v1/sandboxes"):
                return 201, a_sandbox("sbx_1")
            if (method, where) == ("GET", "/v1/snapshots"):
                return 200, {"snapshots": []}
            if where.endswith("/exec"):
                running.set()
                go.wait(30)
                return None  # the client has gone; the connection just closes
            if method == "DELETE":
                return 500, an_error("internal", "the engine said no")
            return 200, NO_OUTPUT

        daemon = FakeDaemon(self, answer)

        async def main():
            task = asyncio.ensure_future(aio.run_steps(["echo one"], url=daemon.url,
                                                       api_key=SOME_KEY))
            await asyncio.to_thread(running.wait, 30)  # the step runs now
            task.cancel()
            go.set()
            with self.assertRaises(asyncio.CancelledError) as raised:
                await task
            return raised.exception

        chain, error = [], run(main)
        while error is not None:
            chain.append(error)
            error = error.__context__
        left = [error for error in chain if isinstance(error, boxfork.LeftBehind)]
        self.assertEqual(len(left), 1, [type(error).__name__ for error in chain])
        self.assertEqual((left[0].sandboxes, left[0].snapshots), (("sbx_1",), ()))
        self.assertEqual(list(left[0].mark), ["boxfork.run_steps"])
        self.assertIsNone(left[0].result)  # the task did not complete


class TestAsyncOnly(Base):
    def test_async_with_and_async_callbacks(self):
        async def main():
            seen = []

            async def note(text):
                await asyncio.sleep(0)
                seen.append(text)
            async with AsyncSandbox.create(metadata={"k": "v"}) as sbx:
                sid = sbx.id
                r = await sbx.run("echo one; echo two >&2", on_stdout=note, on_stderr=seen.append)
                self.assertEqual((await sbx.info).metadata, {"k": "v"})
                async with await AsyncSandbox.connect(sid) as again:
                    self.assertEqual(again.id, sid)
            return r, sorted(seen), await AsyncSandbox.list()

        r, seen, left = run(main)
        self.assertEqual((r.stdout, r.stderr, seen, left), ("one\n", "two\n", ["one\n", "two\n"], []))

    def test_an_error_in_the_block_still_removes_the_sandbox(self):
        async def main():
            with self.assertRaises(ZeroDivisionError):
                async with AsyncSandbox.create():
                    1 / 0
            return await AsyncSandbox.list()
        self.assertEqual(run(main), [])

    def test_nothing_is_left_open(self):
        relay = Relay(self)

        async def main():
            sbx = await AsyncSandbox.create(url=relay.url)
            await asyncio.gather(*(sbx.run("true") for _ in range(10)))
            await sbx.files.write(os.path.join(DIR, "open.txt"), "x")
            await sbx.kill()

        run(main)  # fails on a ResourceWarning
        self.assertTrue(closed(relay))

    def test_calls_one_after_the_other_use_one_connection(self):
        relay = Relay(self)

        async def main():
            sbx = await AsyncSandbox.create(url=relay.url)
            for i in range(10):
                await sbx.run(f"echo {i}")
                await sbx.files.write(os.path.join(DIR, "row.txt"), str(i))
            await sbx.kill()

        run(main)
        self.assertEqual(relay.accepted, 1)
        self.assertTrue(closed(relay))

    def test_an_upload_that_fails_leaves_no_bytes_on_the_connection(self):
        """A file that grew after its size was read: no byte past the size is sent, and the call after it works."""
        local = os.path.join(DIR, "grew.txt")
        with open(local, "wb") as f:
            f.write(b"A" * 100)
        real = _api.upload

        def stale(*args):
            req, size = real(*args)
            return req, size - 20

        async def main():
            sbx = await AsyncSandbox.create()
            with mock.patch.object(_api, "upload", stale), self.assertRaises(boxfork.BoxforkError) as raised:
                await sbx.files.upload(local, os.path.join(DIR, "grew-up.txt"))
            # At once, on the same loop: the call that comes next uses a connection of the pool.
            after = await asyncio.wait_for(sbx.run("echo after"), 10)
            await sbx.kill()
            return str(raised.exception), after.stdout

        with max_connections(1):
            message, after = run(main)
        self.assertIn("changed size during the upload", message)
        self.assertEqual(after, "after\n")
        self.assertFalse(os.path.exists(os.path.join(DIR, "grew-up.txt")))


class TestErrors(unittest.TestCase):
    def test_a_tls_handshake_that_times_out(self):
        """asyncio.TimeoutError is not an OSError before Python 3.11; it is DaemonUnreachable all the same."""
        async def main():
            with mock.patch("asyncio.open_connection", side_effect=asyncio.TimeoutError()):
                await AsyncSandbox.list(url="https://localhost:1", api_key="abx_some_key_0000000000000")

        with self.assertRaises(boxfork.DaemonUnreachable):
            run(main)


if __name__ == "__main__":
    unittest.main()

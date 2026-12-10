"""The two clients behind one face, so that one test runs against both.

A test gets the client under test as a namespace: ``Sandbox``, ``Pool``,
``Snapshot``, ``Volume``, ``gpus``, ``host_info``, the class ``Connection``
and ``conn``, which makes a connection to call methods on.

The sync client is used as it is. The async client is driven through a
bridge: each call runs on an event loop in a thread of its own, and the test
waits for its result. Thus a test written for the sync client runs unchanged
on the async one. Calls that tests make from several threads at once run at
the same time on the one loop.
"""

import asyncio
import inspect
import threading
import types

import boxfork
from boxfork import aio
from boxfork._ahttp import AsyncConnection, Response
from boxfork._http import Connection


class _Loop:
    def __init__(self):
        self.loop = asyncio.new_event_loop()
        self._thread = threading.Thread(target=self.loop.run_forever, name="bridge-loop", daemon=True)
        self._thread.start()

    def run(self, awaitable):
        async def wait():
            return await awaitable
        return asyncio.run_coroutine_threadsafe(wait(), self.loop).result()

    def close(self):
        self.loop.call_soon_threadsafe(self.loop.stop)
        self._thread.join()
        self.loop.close()


_loop = None


def _run(awaitable):
    global _loop
    if _loop is None:
        _loop = _Loop()
    return _loop.run(awaitable)


def close():
    """Stop the bridge's loop, if it was started."""
    global _loop
    if _loop is not None:
        _loop.close()
        _loop = None


_ASYNC = (aio.AsyncSandbox, aio.AsyncCommands, aio.AsyncFiles, aio.AsyncSnapshot, aio.AsyncVolume, aio.AsyncPool,
          aio.AsyncPortForward, aio.AsyncPortStream, AsyncConnection, Response)


def _bridged(value):
    if isinstance(value, list):
        return [_bridged(v) for v in value]
    if isinstance(value, _ASYNC):
        return Bridge(value)
    return value


def _finish(out):
    """A result as the sync client gives it: awaited, or entered if it is an ``async with`` block."""
    if isinstance(out, _ASYNC):
        return Bridge(out)
    if inspect.isawaitable(out):
        return _bridged(_run(out))
    if hasattr(out, "__aenter__"):
        return _Entered(out, _run(out.__aenter__()))
    return _bridged(out)


def _plain(values):
    return [unwrap(v) for v in values]


def unwrap(value):
    return object.__getattribute__(value, "_target") if isinstance(value, Bridge) else value


class Bridge:
    """An object of the async client, with each awaited call made a plain call."""

    def __init__(self, target):
        object.__setattr__(self, "_target", target)

    def __getattr__(self, name):
        value = getattr(object.__getattribute__(self, "_target"), name)
        if inspect.isawaitable(value):  # a property that asks the daemon, as info
            return _bridged(_run(value))
        if callable(value) and not isinstance(value, type):
            return lambda *args, **kwargs: _finish(value(*_plain(args), **dict(zip(kwargs, _plain(kwargs.values())))))
        return _bridged(value)

    def __setattr__(self, name, value):
        setattr(object.__getattribute__(self, "_target"), name, value)

    def __call__(self, *args, **kwargs):
        return _finish(object.__getattribute__(self, "_target")(*_plain(args), **dict(zip(kwargs, _plain(kwargs.values())))))

    def __enter__(self):
        return _bridged(_run(unwrap(self).__aenter__()))

    def __exit__(self, *exc):
        _run(unwrap(self).__aexit__(*exc))

    def __eq__(self, other):
        return unwrap(self) == unwrap(other)

    def __hash__(self):
        return hash(unwrap(self))

    def __repr__(self):
        return "Bridge(%r)" % (unwrap(self),)


class _Entered:
    def __init__(self, block, value):
        self._block, self._value = block, _bridged(value)

    def __enter__(self):
        return self._value

    def __exit__(self, *exc):
        _run(self._block.__aexit__(*exc))


def _returns_async(value):
    async def give(*_args, **_kwargs):
        return unwrap(value)
    return give


SYNC = types.SimpleNamespace(
    name="sync", Sandbox=boxfork.Sandbox, Pool=boxfork.Pool, Snapshot=boxfork.Snapshot, Volume=boxfork.Volume,
    gpus=boxfork.gpus, host_info=boxfork.host_info, run_steps=boxfork.run_steps,
    Connection=Connection, conn=Connection,
    returns=lambda value: (lambda *_args, **_kwargs: value))

ASYNC = types.SimpleNamespace(
    name="async", Sandbox=Bridge(aio.AsyncSandbox), Pool=Bridge(aio.AsyncPool), Snapshot=Bridge(aio.AsyncSnapshot),
    Volume=Bridge(aio.AsyncVolume), gpus=Bridge(aio.gpus), host_info=Bridge(aio.host_info),
    run_steps=Bridge(aio.run_steps),
    Connection=AsyncConnection, conn=lambda *args, **kwargs: Bridge(AsyncConnection(*args, **kwargs)),
    returns=_returns_async)

CLIENTS = {"sync": SYNC, "async": ASYNC}

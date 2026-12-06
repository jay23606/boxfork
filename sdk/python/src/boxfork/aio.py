"""The async client: the calls of :mod:`boxfork.sandbox`, for asyncio.

Each class here has the methods of its sync twin, with the same names and
arguments; each method that talks to the daemon is awaited::

    import asyncio
    from boxfork import AsyncSandbox

    async def main():
        async with AsyncSandbox.create("python:3.12") as sbx:
            print((await sbx.run("echo hi")).stdout)

    asyncio.run(main())

Many sandboxes are driven from one thread with ``asyncio.gather``. The calls
of one event loop to one daemon share at most ``BOXFORK_MAX_CONNECTIONS``
connections (100 unless set); the calls made in callbacks of streamed runs
have as many more, for each level of callbacks. A call that is cancelled,
for example by ``asyncio.wait_for``, closes its connection; the daemon then
stops a command that the call ran.
"""

from __future__ import annotations

import asyncio
import contextlib
import inspect
import time
from typing import Any, Awaitable, Callable, Dict, Generator, Iterable, List, Mapping, Optional, Sequence, Union

from . import _api
from ._ahttp import AsyncConnection, Cut, callback
from ._api import GPU, CommandResult, Entry, Mount, PoolFields, SandboxInfo, SnapshotFields, VolumeFields
from .errors import BoxforkError, NotFound

__all__ = ["AsyncSandbox", "AsyncSnapshot", "AsyncVolume", "AsyncPool", "AsyncCommands", "AsyncFiles",
           "gpus", "host_info"]


class AsyncCommands:
    """Runs commands in one sandbox. See :class:`boxfork.sandbox.Commands`."""

    def __init__(self, sandbox: "AsyncSandbox"):
        self._sb = sandbox

    async def run(self, cmd: Union[str, Sequence[str]], *, cwd: Optional[str] = None,
                  env: Optional[Mapping[str, str]] = None, timeout: Optional[float] = None,
                  stdin: Union[None, str, bytes] = None,
                  on_stdout: Optional[Callable[[str], Any]] = None,
                  on_stderr: Optional[Callable[[str], Any]] = None,
                  check: bool = False) -> CommandResult:
        """Run a command and wait for it to end. As the sync ``run``; a
        callback may also be an ``async`` function, which is awaited."""
        stream = on_stdout is not None or on_stderr is not None
        req = _api.exec_request(self._sb.id, cmd, cwd=cwd, env=env, timeout=timeout, stdin=stdin, stream=stream)
        if not stream:
            return _api.checked(_api.command_result(await self._sb._conn.send(req)), check)
        events = _api.ExecStream(on_stdout, on_stderr)
        async with self._sb._conn.open(req.method, req.path, json_body=req.json_body) as res:
            while True:
                try:
                    line = await res.readline()
                except Cut:
                    break
                if not line:
                    break
                got = events.feed(line)
                if isinstance(got, CommandResult):
                    # The rest is the end of the answer; read, the connection is used again.
                    with contextlib.suppress(Cut):
                        await res.read()
                    return _api.checked(got, check)
                if got:
                    with callback():
                        called = got[0](got[1])
                        if inspect.isawaitable(called):
                            await called
        raise BoxforkError(_api.STREAM_CUT)


class AsyncFiles:
    """Reads and writes files in one sandbox. Paths are absolute. See :class:`boxfork.sandbox.Files`."""

    def __init__(self, sandbox: "AsyncSandbox"):
        self._sb = sandbox

    async def read_bytes(self, path: str) -> bytes:
        req = _api.read_file(self._sb.id, path)
        async with self._sb._conn.open(req.method, req.path, query=req.query) as res:
            want = res.headers.get("Content-Length")
            try:
                data = await res.read()
            except Cut as e:
                raise _api.cut_short(path, e) from None
        _api.check_length(path, len(data), want)
        return data

    async def read(self, path: str) -> str:
        """Read a text file."""
        return (await self.read_bytes(path)).decode("utf-8")

    async def write(self, path: str, data: Union[str, bytes], *, executable: bool = False,
                    mode: Optional[int] = None) -> int:
        """Create or replace a file, making directories on the way. Returns its size."""
        if isinstance(data, str):
            data = data.encode("utf-8")
        req = _api.write_file(self._sb.id, path, executable=executable, mode=mode)
        async with self._sb._conn.open(req.method, req.path, query=req.query, body=data, length=len(data)) as res:
            return _api.written(await res.read())

    async def upload(self, local_path: str, path: str) -> int:
        """Copy a file of this machine into the sandbox, keeping its permissions.
        The local file is read on the event loop's thread."""
        req, size = _api.upload(self._sb.id, local_path, path)
        with open(local_path, "rb") as f:
            body = _api.upload_body(f, size, local_path)
            async with self._sb._conn.open(req.method, req.path, query=req.query, body=body, length=size) as res:
                return _api.written(await res.read())

    async def download(self, path: str, local_path: str) -> int:
        """Copy a file out of the sandbox, keeping its permissions. Nothing is
        left under local_path if it fails. The local file is written on the
        event loop's thread."""
        req = _api.read_file(self._sb.id, path)
        async with self._sb._conn.open(req.method, req.path, query=req.query) as res:
            with _api.Download(path, local_path, res.headers) as out:
                while True:
                    try:
                        chunk = await res.read(1 << 16)
                    except Cut as e:
                        raise _api.cut_short(path, e) from None
                    if not chunk:
                        break
                    out.write(chunk)
        return out.size

    async def list(self, path: str) -> List[Entry]:
        return _api.entries(await self._sb._conn.send(_api.list_dir(self._sb.id, path)))

    async def stat(self, path: str) -> Entry:
        return Entry._from(await self._sb._conn.send(_api.stat(self._sb.id, path)))

    async def exists(self, path: str) -> bool:
        try:
            await self.stat(path)
            return True
        except NotFound as e:
            if not _api.is_no_such_file(e):
                raise
            return False

    async def remove(self, path: str) -> None:
        """Remove a file, or a directory and everything in it."""
        await self._sb._conn.send(_api.remove(self._sb.id, path))

    async def make_dir(self, path: str) -> None:
        await self._sb._conn.send(_api.make_dir(self._sb.id, path))

    async def rename(self, old_path: str, new_path: str) -> None:
        await self._sb._conn.send(_api.rename(self._sb.id, old_path, new_path))


class AsyncSnapshot(SnapshotFields):
    """The files of a sandbox, saved. See :class:`boxfork.sandbox.Snapshot`."""

    @classmethod
    async def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["AsyncSnapshot"]:
        conn = AsyncConnection(url, api_key)
        return [cls._from(s, conn) for s in _api.snapshot_list(await conn.send(_api.LIST_SNAPSHOTS))]

    async def delete(self) -> None:
        """Delete the snapshot. Refused while a sandbox started from it exists."""
        await self._conn.send(_api.delete_snapshot(self.id))


class AsyncVolume(VolumeFields):
    """Storage that outlives sandboxes. See :class:`boxfork.sandbox.Volume`."""

    @classmethod
    async def create(cls, name: str, *, placement: Optional[Mapping[str, str]] = None,
                     url: Optional[str] = None, api_key: Optional[str] = None) -> "AsyncVolume":
        """Make an empty volume."""
        conn = AsyncConnection(url, api_key)
        return cls._from(await conn.send(_api.create_volume(name, placement)), conn)

    @classmethod
    async def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["AsyncVolume"]:
        """List the volumes on the host."""
        conn = AsyncConnection(url, api_key)
        return [cls._from(v, conn) for v in _api.volume_list(await conn.send(_api.LIST_VOLUMES))]

    async def delete(self) -> None:
        """Delete the volume and everything in it."""
        await self._conn.send(_api.delete_volume(self.name))


class AsyncPool(PoolFields):
    """Sandboxes kept started and waiting. See :class:`boxfork.sandbox.Pool`."""

    @classmethod
    async def create(cls, image: Optional[str] = None, *, size: int,
                     snapshot: Union[None, str, AsyncSnapshot] = None,
                     cpus: Optional[float] = None, memory_mb: Optional[int] = None, network: bool = True,
                     placement: Optional[Mapping[str, str]] = None,
                     url: Optional[str] = None, api_key: Optional[str] = None) -> "AsyncPool":
        """Keep ``size`` sandboxes ready, of an image or a snapshot."""
        conn = AsyncConnection(url, api_key)
        req = _api.create_pool(image=image, size=size, snapshot=snapshot, cpus=cpus, memory_mb=memory_mb,
                               network=network, placement=placement)
        return cls._from(await conn.send(req), conn)

    @classmethod
    async def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["AsyncPool"]:
        """List the pools on the host."""
        conn = AsyncConnection(url, api_key)
        return [cls._from(p, conn) for p in _api.pool_list(await conn.send(_api.LIST_POOLS))]

    async def refresh(self) -> "AsyncPool":
        """The pool as it is now. Raises :class:`NotFound` if it was deleted."""
        return AsyncPool._from(await self._conn.send(_api.get_pool(self.id)), self._conn)

    async def wait(self, timeout: float = 120.0) -> "AsyncPool":
        """Wait until the pool has all its sandboxes ready, and return it as it is then."""
        deadline = time.monotonic() + timeout
        while True:
            pool = await self.refresh()
            if _api.pool_done(pool, deadline, timeout):
                return pool
            await asyncio.sleep(_api.POOL_POLL)

    async def resize(self, size: int) -> "AsyncPool":
        """Keep ``size`` sandboxes ready from now on, and return the pool as it is then."""
        return AsyncPool._from(await self._conn.send(_api.resize_pool(self.id, size)), self._conn)

    async def delete(self) -> None:
        """Delete the pool and the sandboxes waiting in it."""
        await self._conn.send(_api.delete_pool(self.id))


class _Starting:
    """What :meth:`AsyncSandbox.create` returns: await it for the sandbox,
    or use it in ``async with`` to remove the sandbox at the end."""

    def __init__(self, started: Awaitable["AsyncSandbox"]):
        self._started = started
        self._sandbox: Optional[AsyncSandbox] = None

    def __await__(self) -> Generator[Any, None, "AsyncSandbox"]:
        return self._started.__await__()

    async def __aenter__(self) -> "AsyncSandbox":
        self._sandbox = await self._started
        return self._sandbox

    async def __aexit__(self, *exc: Any) -> None:
        if self._sandbox is not None:
            await self._sandbox.kill()


class AsyncSandbox:
    """An isolated Linux machine on a boxfork host, for asyncio. See :class:`boxfork.sandbox.Sandbox`.

    Used in an ``async with`` block, it is removed at the end::

        async with AsyncSandbox.create("python:3.12") as sbx:
            print((await sbx.run("python3 -V")).stdout)
    """

    def __init__(self, info: SandboxInfo, conn: AsyncConnection):
        self._info = info
        self._conn = conn
        self.id = info.id
        self.commands = AsyncCommands(self)
        self.files = AsyncFiles(self)

    @classmethod
    def create(cls, image: Optional[str] = None, *, snapshot: Union[None, str, AsyncSnapshot] = None,
               gpu: int = 0, cpus: Optional[float] = None, memory_mb: Optional[int] = None,
               timeout: Optional[float] = None, env: Optional[Mapping[str, str]] = None,
               metadata: Optional[Mapping[str, str]] = None, network: bool = True,
               suspend_after: Optional[float] = None,
               volumes: Optional[Iterable[Union[Mount, str]]] = None,
               placement: Optional[Mapping[str, str]] = None,
               url: Optional[str] = None, api_key: Optional[str] = None) -> _Starting:
        """Start a sandbox. Await the result, or use it in ``async with``.
        The arguments are those of :meth:`boxfork.sandbox.Sandbox.create`."""
        req = _api.create_sandbox(image=image, snapshot=snapshot, gpu=gpu, cpus=cpus, memory_mb=memory_mb,
                                  timeout=timeout, env=env, metadata=metadata, network=network,
                                  suspend_after=suspend_after, volumes=volumes, placement=placement)
        conn = AsyncConnection(url, api_key)

        async def start() -> AsyncSandbox:
            return cls(SandboxInfo._from(await conn.send(req)), conn)
        return _Starting(start())

    @classmethod
    async def connect(cls, sandbox_id: str, *, url: Optional[str] = None,
                      api_key: Optional[str] = None) -> "AsyncSandbox":
        """Attach to a sandbox that already exists."""
        conn = AsyncConnection(url, api_key)
        return cls(SandboxInfo._from(await conn.send(_api.get_sandbox(sandbox_id))), conn)

    @classmethod
    async def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List[SandboxInfo]:
        """List the sandboxes on the host."""
        return _api.sandbox_list(await AsyncConnection(url, api_key).send(_api.LIST_SANDBOXES))

    @property
    def info(self) -> Awaitable[SandboxInfo]:
        """The sandbox as the daemon sees it now: ``await sbx.info``."""
        return self._fetch_info()

    async def _fetch_info(self) -> SandboxInfo:
        self._info = SandboxInfo._from(await self._conn.send(_api.get_sandbox(self.id)))
        return self._info

    @property
    def gpus(self) -> List[GPU]:
        """The GPUs attached when the sandbox was started."""
        return list(self._info.gpus)

    async def run(self, cmd: Union[str, Sequence[str]], **options: Any) -> CommandResult:
        """Run a command. The same as ``commands.run``."""
        return await self.commands.run(cmd, **options)

    async def snapshot(self, *, metadata: Optional[Mapping[str, str]] = None) -> AsyncSnapshot:
        """Save the sandbox's files as they are now. Running processes are not saved."""
        return AsyncSnapshot._from(await self._conn.send(_api.snapshot(self.id, metadata)), self._conn)

    async def fork(self, count: int = 1, *, gpu: Optional[int] = None, timeout: Optional[float] = None,
                   metadata: Optional[Mapping[str, str]] = None) -> List["AsyncSandbox"]:
        """Make copies of the sandbox, each a new sandbox with the same files."""
        d = await self._conn.send(_api.fork(self.id, count, gpu, timeout, metadata))
        return [AsyncSandbox(info, self._conn) for info in _api.forked(d)]

    async def reset(self, snapshot: Union[str, AsyncSnapshot], *, env: Optional[Mapping[str, str]] = None) -> None:
        """Put the sandbox back to the files of a snapshot. It keeps its id.
        As :meth:`boxfork.sandbox.Sandbox.reset`."""
        self._info = SandboxInfo._from(await self._conn.send(_api.reset(self.id, snapshot, env)))

    async def pause(self) -> None:
        """Freeze every process. The timeout stops while it is paused."""
        self._info = SandboxInfo._from(await self._conn.send(_api.pause(self.id)))

    async def resume(self) -> None:
        self._info = SandboxInfo._from(await self._conn.send(_api.resume(self.id)))

    async def set_timeout(self, seconds: float) -> None:
        """Make the sandbox expire this many seconds from now; 0 means never."""
        self._info = SandboxInfo._from(await self._conn.send(_api.set_timeout(self.id, seconds)))

    async def kill(self) -> bool:
        """Remove the sandbox and everything in it. False if it was already gone."""
        try:
            await self._conn.send(_api.kill(self.id))
            return True
        except NotFound:
            return False

    async def __aenter__(self) -> "AsyncSandbox":
        return self

    async def __aexit__(self, *exc: Any) -> None:
        await self.kill()

    def __repr__(self) -> str:
        return f"AsyncSandbox({self.id!r})"


async def gpus(*, url: Optional[str] = None, api_key: Optional[str] = None) -> List[GPU]:
    """List the host's GPUs and which sandbox has each."""
    return _api.gpu_list(await AsyncConnection(url, api_key).send(_api.GPUS))


async def host_info(*, url: Optional[str] = None, api_key: Optional[str] = None) -> Dict[str, Any]:
    """What the daemon runs on. See :func:`boxfork.sandbox.host_info`."""
    return await AsyncConnection(url, api_key).send(_api.INFO)

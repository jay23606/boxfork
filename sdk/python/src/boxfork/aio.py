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
from typing import (Any, Awaitable, Callable, Dict, Generator, Iterable, List, Mapping, Optional, Sequence,
                    Tuple, Union)

from . import _api
from ._ahttp import AsyncConnection, Cut, callback
from ._api import (GPU, CommandResult, Entry, Mount, PoolFields, PortForwardFields, SandboxInfo, SnapshotFields,
                   StepsResult, VolumeFields)
from .errors import BoxforkError, LeftBehind, NotFound, StepFailed

__all__ = ["AsyncSandbox", "AsyncSnapshot", "AsyncVolume", "AsyncPool", "AsyncCommands", "AsyncFiles",
           "AsyncPortForward", "AsyncPortStream", "gpus", "host_info", "run_steps"]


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


class AsyncPortStream:
    """One open connection to a port of a sandbox, for asyncio.

    It has the calls of :class:`boxfork.sandbox.PortStream`, awaited::

        async with await sandbox.open_port(8000) as stream:
            await stream.sendall(b"GET / HTTP/1.0\\r\\n\\r\\n")
            stream.end_input()
            print(await stream.recv())

    :attr:`raw` is the reader and the writer of asyncio under it.
    """

    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter):
        self._reader, self._writer = reader, writer
        self._ended = False

    @property
    def raw(self) -> Tuple[asyncio.StreamReader, asyncio.StreamWriter]:
        """The reader and the writer of asyncio under the stream."""
        return (self._reader, self._writer)

    async def recv(self, size: int = _api.PORT_PIECE) -> bytes:
        """Up to ``size`` bytes of what the port sent; b"" at its end.

        A bridge that the sandbox ended raises :class:`~boxfork.BridgeCut`,
        so that the end of the stream of the program in the sandbox is the
        only end that reads as one. See :data:`._api.BRIDGE_CUT_ERRORS`.
        """
        try:
            return await self._reader.read(size)
        except _api.BRIDGE_CUT_ERRORS as e:
            raise _api.bridge_cut(e) from None

    async def sendall(self, data: bytes) -> None:
        """Send every byte of ``data`` to the port."""
        if self._ended:
            raise BoxforkError("the input of this bridge ended, so nothing more goes to the port of the sandbox")
        self._writer.write(data)
        await self._writer.drain()

    def end_input(self) -> None:
        """Say that nothing more follows. The program in the sandbox reads
        the end of its input and can still answer.

        Over HTTPS it raises :class:`~boxfork.BoxforkError`: asyncio has no
        end of a write side under TLS, and the bridge is left as it was.
        The sync client ends the input over HTTPS as well."""
        if not self._ended:
            _end_input(self._writer)
            self._ended = True

    async def close(self) -> None:
        """End the connection.

        What the caller already sent leaves first: the close of a stream
        of asyncio sends what asyncio still holds and closes the
        connection after it. This waits a maximum of
        :data:`._api.CLOSE_LINGER` seconds for that to be done, and
        asyncio finishes the rest of it in the background.
        """
        with contextlib.suppress(OSError, RuntimeError):
            self._writer.close()
        await _wait_closed(self._writer, _api.CLOSE_LINGER)

    async def __aenter__(self) -> "AsyncPortStream":
        return self

    async def __aexit__(self, *exc: Any) -> None:
        await self.close()

    def __repr__(self) -> str:
        return f"AsyncPortStream({self._writer!r})"


class AsyncPortForward(PortForwardFields):
    """A port of a sandbox that this machine reaches on a local port, for asyncio.

    It listens on 127.0.0.1 with a task of its own and gives each
    connection it takes to the port inside the sandbox, over a bridge of
    its own. See :class:`boxfork.sandbox.PortForward`::

        async with sandbox.forward(8000) as f:
            print(f.url)
    """

    def __init__(self, sandbox: "AsyncSandbox", port: int, local_port: int = 0):
        self.sandbox_id, self.port = sandbox.id, _api.check_port(port)
        self._conn = sandbox._conn
        self._asked = _api.check_port(local_port, "the local port", 0)
        self._server: Optional[asyncio.AbstractServer] = None
        self._closed = False
        # The connections that are open, as the tasks that carry them.
        self._carrying: "set[asyncio.Task]" = set()
        self._writers: "List[asyncio.StreamWriter]" = []

    async def _listen(self) -> "AsyncPortForward":
        self._server = await asyncio.start_server(self._carry, "127.0.0.1", self._asked)
        self.host, self.local_port = self._server.sockets[0].getsockname()[:2]
        return self

    async def _carry(self, local_reader: asyncio.StreamReader, local: asyncio.StreamWriter) -> None:
        """Give one local connection to the port in the sandbox."""
        task = asyncio.current_task()
        if task is not None:
            self._carrying.add(task)
        try:
            reader, writer = await self._conn.open_port(self.sandbox_id, self.port)
        except Exception as e:
            # A listener cannot raise into the caller. The local client
            # learns from the closed connection, and last_error says why.
            self._last_error = e
            local.close()
            return
        except BaseException:
            # Cancelled, which is how close() ends a connection that is
            # still opening its bridge: the local client gets nothing more,
            # so it learns from the closed connection here as well.
            local.close()
            raise
        finally:
            if task is not None and self._closed:
                self._carrying.discard(task)
        # This connection has its bridge, so the failure of an earlier one
        # is over: last_error says what happened to the last connection.
        self._last_error = None
        if self._closed:
            _drop(writer)
            local.close()
            return
        self._writers += [writer, local]
        to_port = asyncio.create_task(_pour(local_reader, writer, end=True))
        try:
            # What the port sent, to the local client.
            ended = await _pour(reader, local)
            # A forward that is closing ended this bridge itself, so the
            # end of it says nothing about the sandbox: the local client
            # gets the end of its stream, and the bytes it did not read
            # yet reach it.
            cut = isinstance(ended, _api.BRIDGE_CUT_ERRORS) and not self._closed
            if cut:
                # The bridge did not end on its own, so what the local
                # client has is not a whole answer: it gets a reset, which
                # is the one thing this connection says that an end of the
                # stream does not. Nothing is read away either.
                self._last_error = _api.bridge_cut(ended)
                sock = local.get_extra_info("socket")
                if sock is not None:
                    _api.reset_on_close(sock)
            else:
                # The program in the sandbox closed its side, so this
                # connection ends. The write side goes first, so the local
                # client reads the last bytes and then the end of the
                # stream; a close while input is unread would be a reset
                # that drops them.
                with contextlib.suppress(OSError, RuntimeError, NotImplementedError):
                    local.write_eof()
            # The bridge is read to its end, so every byte of the port is
            # out and it ends here: a writer that waits in a write to it is
            # freed by that.
            _drop(writer)
            if not cut:
                with contextlib.suppress(asyncio.TimeoutError, OSError):
                    await asyncio.wait_for(asyncio.shield(to_port), _api.FORWARD_LINGER)
        finally:
            to_port.cancel()
            _drop(writer)
            with contextlib.suppress(OSError):
                local.close()
            self._writers = [kept for kept in self._writers if kept is not writer and kept is not local]
            if task is not None:
                self._carrying.discard(task)

    async def close(self) -> None:
        """Stop listening and end the connections that are open."""
        if self._closed:
            return
        self._closed = True
        # The connections that are open end first, and the server closes
        # last. Two reasons, both of asyncio:
        #
        # - Since Python 3.12.1 ``wait_closed`` waits for every connection
        #   of the server, and these connections are ours to end: a local
        #   client that keeps one open, a WebSocket among them, would
        #   otherwise hold this call until the program in the sandbox
        #   closed its own side.
        # - A connection that has arrived and is not accepted yet is lost
        #   where the server closes first: asyncio drops it without an end
        #   of the stream, and the local client waits on a connection that
        #   nothing holds. Every connection is carried now, and one that
        #   comes after this ends at once, because the forward is closed.
        for writer in list(self._writers):
            with contextlib.suppress(OSError, RuntimeError):
                writer.transport.abort()
        self._writers.clear()
        for task in list(self._carrying):
            task.cancel()
        if self._carrying:
            await asyncio.gather(*list(self._carrying), return_exceptions=True)
        self._carrying.clear()
        if self._server is not None:
            self._server.close()
            with contextlib.suppress(Exception):
                await self._server.wait_closed()

    async def __aenter__(self) -> "AsyncPortForward":
        return self

    async def __aexit__(self, *exc: Any) -> None:
        await self.close()


class _Forwarding:
    """What :meth:`AsyncSandbox.forward` returns: await it for the forward,
    or use it in ``async with`` to close the forward at the end."""

    def __init__(self, forward: AsyncPortForward):
        self._forward = forward
        self._open = False

    def __await__(self) -> Generator[Any, None, AsyncPortForward]:
        return self._forward._listen().__await__()

    async def __aenter__(self) -> AsyncPortForward:
        self._open = True
        return await self._forward._listen()

    async def __aexit__(self, *exc: Any) -> None:
        if self._open:
            await self._forward.close()


def _end_input(writer: asyncio.StreamWriter) -> None:
    """End the write side of a bridge, so that the program in the sandbox
    reads the end of its input and can still answer.

    Over HTTPS it raises instead. asyncio has no end of a write side under
    TLS: its TLS transport cannot write one, and the transport under it
    holds records that the TLS layer has not handed it yet, so an end
    written there cuts those records off. The program in the sandbox would
    read a clean end of an input that is short of its last bytes, and
    nothing would say so. The write side is left as it is, and the bridge
    goes on.
    """
    if not writer.can_write_eof():
        raise BoxforkError(
            "end_input is not available over HTTPS with the async client: asyncio cannot end the write side "
            "of a connection under TLS. Use the sync client, which does, or a protocol with a length or a "
            "terminator of its own, or an http:// daemon")
    writer.write_eof()


async def _wait_closed(writer: asyncio.StreamWriter, seconds: float) -> None:
    """Wait a bounded time for a stream that is closing to be closed.

    The close of the stream is what sends the bytes that asyncio still
    holds, and nothing here cuts that short: the wait of the caller is
    what this bounds, and the close goes on in the background after it.

    The bound is for the goodbye of TLS, which waits for the daemon's own.
    The daemon sends that when the program in the sandbox closes its side,
    so a program that holds its side open, as a server of a WebSocket
    does, would otherwise hold this call for the shutdown timeout of
    asyncio, which is 30 seconds.

    The wait is a task that swallows what it gets, so a close that fails
    after the bound leaves no failure for asyncio to report to nobody.
    """
    async def quietly() -> None:
        with contextlib.suppress(Exception):
            await writer.wait_closed()

    await asyncio.wait([asyncio.ensure_future(quietly())], timeout=seconds)


def _drop(writer: asyncio.StreamWriter) -> None:
    """Drop a bridge: the connection goes and nothing of TLS is written.

    An ordinary close of a stream over TLS writes the goodbye of TLS and
    waits for the daemon's own, and the daemon sends that only when the
    program in the sandbox closes its side. A program that holds its side
    open, as a server of a WebSocket does, would hold the close for the
    shutdown timeout of asyncio. The sync client's close does not wait
    either.
    """
    with contextlib.suppress(OSError, RuntimeError):
        writer.transport.abort()


async def _pour(src: asyncio.StreamReader, dst: asyncio.StreamWriter, *, end: bool = False) -> Optional[BaseException]:
    """Bytes from one stream to the other, until the first one ends.

    What comes back is the failure of the first stream, or None where it
    reached the end of what it sends or the other side stopped taking what
    it is given. A caller reads it against :data:`._api.BRIDGE_CUT_ERRORS`:
    a bridge that did not end on its own is the one thing a raw stream says
    that is not an end of a stream, and only the first stream's own end is
    that.

    ``end`` passes the end of the first stream on to the write side of the
    second one, for the way from the local client to the port: the program
    in the sandbox reads the end of its input and can still answer after
    it. Over HTTPS there is no such end to pass on (see :func:`_end_input`),
    and this stops reading the local client and leaves the bridge open: the
    bytes that arrived are all out, and the answer of the port still
    reaches the local client.

    That way also goes on reading, and drops the bytes, once the bridge no
    longer takes them, because a close while input is unread is a reset on
    the other side, which drops the last of the answer.
    """
    gone = False
    try:
        while True:
            piece = await src.read(_api.PORT_PIECE)
            if not piece:
                break
            if gone:
                continue
            try:
                dst.write(piece)
                await dst.drain()
            except (OSError, RuntimeError):
                if not end:
                    return None
                gone = True
    except (OSError, asyncio.IncompleteReadError) as e:
        return e
    if end and not gone and dst.can_write_eof():
        with contextlib.suppress(OSError, RuntimeError):
            dst.write_eof()
    return None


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

    def forward(self, port: int, local_port: int = 0) -> _Forwarding:
        """Listen on a local port and give each connection to ``port`` in the sandbox.

        Await the result, or use it in ``async with`` to close the forward
        at the end. The arguments are those of
        :meth:`boxfork.sandbox.Sandbox.forward`.
        """
        return _Forwarding(AsyncPortForward(self, port, local_port))

    async def open_port(self, port: int) -> AsyncPortStream:
        """One connection to ``port`` in the sandbox, for a caller that wants no local listener.

        A port that nothing listens on raises :class:`~boxfork.APIError`
        with the code ``port_closed``.
        """
        return AsyncPortStream(*await self._conn.open_port(self.id, port))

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


async def run_steps(steps: Sequence[Union[str, Sequence[str]]], *, max_restarts: int = 3,
                    **options: Any) -> StepsResult:
    """Run a long task in steps, and continue in a new sandbox when the
    sandbox ended. As :func:`boxfork.run_steps`, for asyncio::

        out = await run_steps(["python3 prepare.py", "python3 train.py"],
                              image="python:3.12", timeout=3600)

    A cancel of the call removes the sandbox and the snapshots of the task,
    and then the `CancelledError` reaches the caller. A cancel during a save
    can leave a snapshot although the cleanup gives no error.
    :class:`LeftBehind` says how to find it, and where it sits in the chain
    of the context that the caller gets.
    """
    plan = _api.StepPlan(steps, max_restarts)
    options = _api.task_options(options)  # an option that can be read one time, read now
    mark = _api.steps_mark()  # on each snapshot of this task, for the cleanup
    start = options.get("snapshot")  # of the caller: the helper does not delete it
    sandbox = await AsyncSandbox.create(**options)
    boxes, made = [sandbox], []  # what the helper must remove at the end
    try:
        while not plan.done:
            try:
                if plan.step_done(await sandbox.run(plan.command)):
                    made.append(await sandbox.snapshot(metadata=mark))
                    await _drop_spare(made, (start, made[-1]))
                plan.step_saved()
            except StepFailed:
                raise  # the sandbox ran the step, so a new sandbox does not help
            except BoxforkError as error:
                ended = _api.sandbox_ended(error)
                if ended is None:
                    ended = _api.probe_ended(await _probe(sandbox))
                if not ended:
                    raise  # the sandbox answers, so the step itself failed
                plan.restarting(error)
                if await _gone(sandbox.kill) is None:
                    boxes.remove(sandbox)
                start = made[-1] if made else start
                await _drop_spare(made, (start,))
                sandbox = await AsyncSandbox.create(**_api.restart_options(options, start))
                boxes.append(sandbox)
    except BaseException as first:
        left = await _remove_all(boxes, made, mark, options)
        if left is not None:
            # The error of the task is the one the caller must see, and a
            # cancel or an interrupt always wins. So what is left rides with
            # it. The daemon raises DaemonUnreachable with its own context
            # suppressed, and that must not hide this.
            first.__context__, first.__suppress_context__ = left, False
        raise
    done = plan.result()
    left = await _remove_all(boxes, made, mark, options, done)
    if left is not None:
        raise left
    return done


async def _probe(sandbox: AsyncSandbox) -> Optional[BoxforkError]:
    """Ask a sandbox to run a command, to see whether it is still there."""
    try:
        await sandbox.run(_api.PROBE)
    except BoxforkError as e:
        return e
    return None


async def _gone(remove: Callable[[], Awaitable[Any]]) -> Optional[BoxforkError]:
    """Remove one thing and give the error that stopped it, or None when the
    thing is gone. A thing that was gone already is gone."""
    try:
        await remove()
    except NotFound:
        return None
    except BoxforkError as e:
        return e
    return None


async def _drop_spare(made: List[AsyncSnapshot], keep: Sequence[Any]) -> None:
    """Delete the snapshots of a task that nothing needs now. One that the
    daemon refuses stays in the list, for the end of the task."""
    for snap in list(made):
        if snap not in keep and await _gone(snap.delete) is None:
            made.remove(snap)


async def _remove_all(boxes: List[AsyncSandbox], made: List[AsyncSnapshot], mark: Mapping[str, str],
                      options: Mapping[str, Any],
                      result: Optional[StepsResult] = None) -> Optional[LeftBehind]:
    """Remove everything that a task made.

    It gives None when nothing is left, and a :class:`LeftBehind` with the ids
    and the first error of the daemon when something is.

    The sandboxes go first: the daemon refuses to delete a snapshot while a
    sandbox that was created from it exists. Then the snapshots that the
    helper has, and then each other snapshot that carries the mark of the
    task: a save whose answer was lost leaves one of those.
    """
    kept: List[str] = []
    stays: List[str] = []
    reasons: List[BoxforkError] = []
    known = {snap.id for snap in made}
    for sandbox in list(boxes):
        error = await _gone(sandbox.kill)
        if error is None:
            boxes.remove(sandbox)
        else:
            kept.append(sandbox.id)
            reasons.append(error)
    for snap in list(made):
        error = await _gone(snap.delete)
        if error is None:
            made.remove(snap)
        else:
            stays.append(snap.id)
            reasons.append(error)
    silent: Tuple[str, ...] = ()
    try:
        conn = AsyncConnection(options.get("url"), options.get("api_key"))
        answer = await conn.send(_api.LIST_SNAPSHOTS)
        silent = _api.unreachable(answer)
        listed = [AsyncSnapshot._from(s, conn) for s in _api.snapshot_list(answer)]
        rest = [snap for snap in _api.of_this_task(listed, mark) if snap.id not in known]
    except BoxforkError as error:
        reasons.append(error)
        rest = []
    for snap in rest:
        error = await _gone(snap.delete)
        if error is not None:
            stays.append(snap.id)
            reasons.append(error)
    if silent:
        reasons.append(_api.list_not_complete(silent))
    if not reasons:
        return None
    return LeftBehind(kept, stays, reasons[0], mark, result)

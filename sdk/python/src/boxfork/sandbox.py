"""Sandboxes: create them, run commands, move files, snapshot and fork.

This is the sync client. :mod:`boxfork.aio` is the async client with the
same calls; the shapes of requests and answers of both are in :mod:`._api`.
"""

from __future__ import annotations

import contextlib
import http.client
import socket
import threading
import time
from typing import Any, Callable, Dict, Iterable, List, Mapping, Optional, Sequence, Tuple, Union

from . import _api
from ._api import (GPU, CommandResult, Entry, Mount, PoolFields, PortForwardFields, SandboxInfo, SnapshotFields,
                   StepsResult, VolumeFields)
from ._http import Connection, end_and_close, end_both, end_read, end_write, sandbox_path
from .errors import BoxforkError, LeftBehind, NotFound, StepFailed


class Commands:
    """Runs commands in one sandbox."""

    def __init__(self, sandbox: "Sandbox"):
        self._sb = sandbox

    def run(self, cmd: Union[str, Sequence[str]], *, cwd: Optional[str] = None,
            env: Optional[Mapping[str, str]] = None, timeout: Optional[float] = None,
            stdin: Union[None, str, bytes] = None,
            on_stdout: Optional[Callable[[str], None]] = None,
            on_stderr: Optional[Callable[[str], None]] = None,
            check: bool = False) -> CommandResult:
        """Run a command and wait for it to end.

        A string runs under ``sh -c``, so pipes and ``&&`` work; a list runs
        exactly as given, with nothing re-splitting its arguments. Each call
        is a new process: a ``cd`` does not carry over, so use ``cwd``.

        ``timeout`` (seconds) kills the command when it runs out. ``stdin`` is
        handed to the command as its input, text or bytes. ``on_stdout`` and
        ``on_stderr`` are called with output as it arrives; they get all of
        it, however much, while the result keeps the first 4 MiB of each
        stream and says so with ``truncated``. With ``check`` a command that
        fails raises :class:`CommandError`.
        """
        stream = on_stdout is not None or on_stderr is not None
        req = _api.exec_request(self._sb.id, cmd, cwd=cwd, env=env, timeout=timeout, stdin=stdin, stream=stream)
        if not stream:
            return _api.checked(_api.command_result(self._sb._conn.send(req)), check)
        events = _api.ExecStream(on_stdout, on_stderr)
        with self._sb._conn.open(req.method, req.path, json_body=req.json_body) as res:
            for line in res:
                got = events.feed(line)
                if isinstance(got, CommandResult):
                    return _api.checked(got, check)
                if got:
                    got[0](got[1])
        raise BoxforkError(_api.STREAM_CUT)


class Files:
    """Reads and writes files in one sandbox. Paths are absolute."""

    def __init__(self, sandbox: "Sandbox"):
        self._sb = sandbox

    def read_bytes(self, path: str) -> bytes:
        req = _api.read_file(self._sb.id, path)
        with self._sb._conn.open(req.method, req.path, query=req.query) as res:
            want = res.headers.get("Content-Length")
            try:
                data = res.read()
            except (http.client.HTTPException, OSError) as e:
                raise _api.cut_short(path, e) from None
        _api.check_length(path, len(data), want)
        return data

    def read(self, path: str) -> str:
        """Read a text file."""
        return self.read_bytes(path).decode("utf-8")

    def write(self, path: str, data: Union[str, bytes], *, executable: bool = False,
              mode: Optional[int] = None) -> int:
        """Create or replace a file, making directories on the way. Returns its size."""
        if isinstance(data, str):
            data = data.encode("utf-8")
        req = _api.write_file(self._sb.id, path, executable=executable, mode=mode)
        with self._sb._conn.open(req.method, req.path, query=req.query, body=data, length=len(data)) as res:
            return _api.written(res.read())

    def upload(self, local_path: str, path: str) -> int:
        """Copy a file of this machine into the sandbox, keeping its permissions."""
        req, size = _api.upload(self._sb.id, local_path, path)
        with open(local_path, "rb") as f:
            body = _api.upload_body(f, size, local_path)
            with self._sb._conn.open(req.method, req.path, query=req.query, body=body, length=size) as res:
                return _api.written(res.read())

    def download(self, path: str, local_path: str) -> int:
        """Copy a file out of the sandbox, keeping its permissions.

        The copy gets the file's own permission bits, less this user's umask,
        as ``cp`` gives it. Nothing is left under local_path if it fails.
        """
        req = _api.read_file(self._sb.id, path)
        with self._sb._conn.open(req.method, req.path, query=req.query) as res:
            with _api.Download(path, local_path, res.headers) as out:
                while True:
                    try:
                        chunk = res.read(1 << 16)
                    except (http.client.HTTPException, OSError) as e:
                        raise _api.cut_short(path, e) from None
                    if not chunk:
                        break
                    out.write(chunk)
        return out.size

    def list(self, path: str) -> List[Entry]:
        return _api.entries(self._sb._conn.send(_api.list_dir(self._sb.id, path)))

    def stat(self, path: str) -> Entry:
        return Entry._from(self._sb._conn.send(_api.stat(self._sb.id, path)))

    def exists(self, path: str) -> bool:
        try:
            self.stat(path)
            return True
        except NotFound as e:
            if not _api.is_no_such_file(e):
                raise
            return False

    def remove(self, path: str) -> None:
        """Remove a file, or a directory and everything in it."""
        self._sb._conn.send(_api.remove(self._sb.id, path))

    def make_dir(self, path: str) -> None:
        self._sb._conn.send(_api.make_dir(self._sb.id, path))

    def rename(self, old_path: str, new_path: str) -> None:
        self._sb._conn.send(_api.rename(self._sb.id, old_path, new_path))


class PortStream:
    """One open connection to a port of a sandbox: a stream in both directions.

    It carries the bytes of that port and nothing of its own. Close it, or
    use it as a ``with`` block, when you are done with it::

        with sandbox.open_port(8000) as stream:
            stream.sendall(b"GET / HTTP/1.0\\r\\n\\r\\n")
            stream.end_input()
            print(stream.recv())

    :attr:`raw` is the socket under it, for code that wants one.
    """

    def __init__(self, sock: socket.socket):
        self._sock = sock
        self._ended = False

    @property
    def raw(self) -> socket.socket:
        """The socket under the stream."""
        return self._sock

    def recv(self, size: int = _api.PORT_PIECE) -> bytes:
        """Up to ``size`` bytes of what the port sent; b"" at its end.

        A bridge that the sandbox ended raises :class:`~boxfork.BridgeCut`,
        so that the end of the stream of the program in the sandbox is the
        only end that reads as one. Over HTTPS the end of the TLS stream
        with no goodbye of TLS in it is such an end; see
        :data:`._api.BRIDGE_CUT_ERRORS`.
        """
        try:
            return self._sock.recv(size)
        except _api.BRIDGE_CUT_ERRORS as e:
            raise _api.bridge_cut(e) from None

    def sendall(self, data: bytes) -> None:
        """Send every byte of ``data`` to the port."""
        if self._ended:
            raise BoxforkError("the input of this bridge ended, so nothing more goes to the port of the sandbox")
        self._sock.sendall(data)

    def end_input(self) -> None:
        """Say that nothing more follows. The program in the sandbox reads
        the end of its input and can still answer.

        It works over HTTPS as well: the write side of the socket under TLS
        is what ends, so the rest of the answer still arrives."""
        self._ended = True
        with contextlib.suppress(OSError):
            end_write(self._sock)

    def close(self) -> None:
        """End the connection."""
        self._sock.close()

    def __enter__(self) -> "PortStream":
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()

    def __repr__(self) -> str:
        return f"PortStream({self._sock!r})"


class PortForward(PortForwardFields):
    """A port of a sandbox that this machine reaches on a local port.

    It listens on 127.0.0.1 in a thread of its own and gives each
    connection it takes to the port inside the sandbox, over a bridge of
    its own. Close it, or use it as a ``with`` block, to stop listening and
    to end the connections that are open::

        with sandbox.forward(8000) as f:
            urllib.request.urlopen(f.url + "/reset")

    Anything that speaks to a local port speaks to the port of the sandbox:
    HTTP, a WebSocket or a protocol of your own. The local port is on the
    loopback of this machine, so nobody else reaches it.
    """

    def __init__(self, sandbox: "Sandbox", port: int, local_port: int = 0):
        self.sandbox_id, self.port = sandbox.id, _api.check_port(port)
        self._conn = sandbox._conn
        self._listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            self._listener.bind(("127.0.0.1", _api.check_port(local_port, "the local port", 0)))
            self._listener.listen(128)
        except BaseException:
            self._listener.close()
            raise
        self.host, self.local_port = self._listener.getsockname()[:2]
        self._lock = threading.Lock()
        self._closed = False
        # The connections that are open, and the threads that carry them.
        self._open: List[Tuple[socket.socket, socket.socket]] = []
        self._workers: List[threading.Thread] = []
        self._accepting = threading.Thread(target=self._accept, name="boxfork-forward", daemon=True)
        try:
            self._accepting.start()
        except RuntimeError:
            # A machine at its limit of threads. Nothing would take the
            # connections of this listener, so it does not stay open.
            self._listener.close()
            raise

    def _accept(self) -> None:
        while True:
            try:
                local, _ = self._listener.accept()
            except OSError:
                # The listener is closed, which is how close() ends this.
                return
            worker = threading.Thread(target=self._carry, args=(local,), name="boxfork-bridge", daemon=True)
            with self._lock:
                if self._closed:
                    local.close()
                    return
                self._workers = [w for w in self._workers if w.is_alive()]
                self._workers.append(worker)
            try:
                worker.start()
            except RuntimeError as e:
                # A machine at its limit of threads: nothing carries this
                # connection. The local client learns from the close,
                # last_error says why, and the thread that never started
                # leaves the list, because such a thread cannot be joined.
                self._last_error = e
                with self._lock:
                    self._workers = [w for w in self._workers if w is not worker]
                local.close()

    def _carry(self, local: socket.socket) -> None:
        """Give one local connection to the port in the sandbox."""
        try:
            bridge = self._conn.open_port(self.sandbox_id, self.port)
        except Exception as e:
            # A listener cannot raise into the caller. The local client
            # learns from the closed connection, and last_error says why.
            self._last_error = e
            local.close()
            return
        # This connection has its bridge, so the failure of an earlier one
        # is over: last_error says what happened to the last connection.
        self._last_error = None
        with self._lock:
            if self._closed:
                end_and_close(bridge)
                local.close()
                return
            self._open.append((local, bridge))
        to_port = threading.Thread(target=self._to_port, args=(local, bridge), name="boxfork-to-port", daemon=True)
        try:
            to_port.start()
        except RuntimeError as e:
            # The same limit of threads. Nothing would carry what the local
            # client sends, so this connection cannot do its work: a client
            # of HTTP or of a WebSocket waits for the answer to a request
            # that never reached the program in the sandbox. So it ends
            # here, and with a reset: its bridge was open and did not end on
            # its own, and an end of the stream would read as a whole, empty
            # answer. A close with the request unread is a reset on Linux
            # and an end of the stream on macOS, so the reset is made here.
            self._last_error = e
            with self._lock:
                self._open = [pair for pair in self._open if pair[0] is not local]
            end_and_close(bridge)
            _api.reset_on_close(local)
            end_read(local)
            local.close()
            return
        try:
            # What the port sent, to the local client.
            ended = _pour(bridge, local)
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
                _api.reset_on_close(local)
            else:
                # The program in the sandbox closed its side, so this
                # connection ends. The write side goes first, so the local
                # client reads the last bytes and then the end of the
                # stream; a close while input is unread would be a reset
                # that drops them.
                with contextlib.suppress(OSError):
                    local.shutdown(socket.SHUT_WR)
            # The bridge is read to its end, so every byte of the port is
            # out and it ends here: a thread that waits in a write to it is
            # freed by that, and the timeout alone would not free it.
            end_and_close(bridge)
            if not cut:
                with contextlib.suppress(OSError):
                    local.settimeout(_api.FORWARD_LINGER)
                _join(to_port, _api.FORWARD_LINGER + 1)
        finally:
            with self._lock:
                self._open = [pair for pair in self._open if pair[0] is not local]
            # Both sides end before they close, so that the thread which
            # waits in a read of either wakes: on Linux a close does not
            # wake it, because the call itself holds the socket. Only the
            # read side of the local connection ends, so that a reset of it
            # is still a reset.
            end_and_close(bridge)
            end_read(local)
            local.close()

    def _to_port(self, local: socket.socket, bridge: socket.socket) -> None:
        """What the local client sends, to the port in the sandbox. The end
        of its input is the end of the input of the program in the sandbox,
        which can still answer."""
        _pour(local, bridge, end=bridge)

    def close(self) -> None:
        """Stop listening and end the connections that are open."""
        with self._lock:
            if self._closed:
                return
            self._closed = True
            open_now, workers = list(self._open), list(self._workers)
            self._open.clear()
        # The thread that waits in accept must leave before the listener
        # closes. A socket that is closed while a thread waits in accept on
        # it stays open until that call comes back, because the call itself
        # holds the socket: the local port would then still take
        # connections after close.
        with contextlib.suppress(OSError):
            self._listener.shutdown(socket.SHUT_RDWR)
        _join(self._accepting, 1.0)
        if self._accepting.is_alive():
            # A connection of our own ends the wait, whatever the system
            # does with a shutdown of a listener. The thread sees that the
            # forward is closed and leaves.
            with contextlib.suppress(OSError):
                socket.create_connection(self.address, timeout=5.0).close()
            _join(self._accepting, _api.FORWARD_LINGER)
        self._listener.close()
        # Each side of each connection ends before it closes, for the same
        # reason as the listener: a close does not wake a read of the same
        # socket in another thread and sends no end of the stream, because
        # the call that waits holds the socket. The connection would stay
        # open, and the bridge, the helper in the sandbox and the lease on
        # the sandbox with it.
        for local, bridge in open_now:
            end_both(bridge)
            end_both(local)
        for local, bridge in open_now:
            with contextlib.suppress(OSError):
                bridge.close()
            with contextlib.suppress(OSError):
                local.close()
        # One wait for every worker, and not one wait for each of them. A
        # worker that waits in open_port is not woken: a bridge has no
        # timeout of its own, and the daemon can be waking a suspended
        # sandbox. Such a worker closes both of its sockets when it sees
        # that the forward is closed, so nothing leaks after this wait.
        deadline = time.monotonic() + _api.FORWARD_LINGER
        for worker in workers:
            _join(worker, max(0.0, deadline - time.monotonic()))

    def __enter__(self) -> "PortForward":
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()


def _join(worker: threading.Thread, seconds: float) -> None:
    """Wait for a worker of a forward, whatever state it is in.

    A worker that never started cannot be joined at all, and one that
    ended needs no wait. A machine at its limit of threads leaves a
    forward with such a worker, and close() must come back all the same.
    """
    if worker.is_alive():
        worker.join(seconds)


def _pour(src: socket.socket, dst: socket.socket, *, end: Optional[socket.socket] = None) -> Optional[OSError]:
    """Bytes from one socket to the other, until the first one ends.

    What comes back is the failure of the first socket, or None where it
    reached the end of what it sends or the second one stopped taking what
    it is given. A caller reads it against :data:`._api.BRIDGE_CUT_ERRORS`:
    a bridge that did not end on its own is the one thing a raw stream says
    that is not an end of a stream, and only the first socket's own end is
    that.

    ``end`` is the socket whose write side the end of the first one passes
    on to, for the way from the local client to the port: the program in
    the sandbox reads the end of its input and can still answer after it.
    That way also goes on reading, and drops the bytes, once the bridge no
    longer takes them, because a close while input is unread is a reset on
    the other side, which drops the last of the answer, and a reader that
    stopped would fill the connection up and leave the local client waiting
    in its write.
    """
    gone = False
    try:
        while True:
            piece = src.recv(_api.PORT_PIECE)
            if not piece:
                break
            if gone:
                continue
            try:
                dst.sendall(piece)
            except OSError:
                if end is None:
                    return None
                gone = True
    except OSError as e:
        return e
    if end is not None and not gone:
        with contextlib.suppress(OSError):
            end_write(end)
    return None


class Snapshot(SnapshotFields):
    """The files of a sandbox, saved. New sandboxes can be started from it."""

    @classmethod
    def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["Snapshot"]:
        conn = Connection(url, api_key)
        return [cls._from(s, conn) for s in _api.snapshot_list(conn.send(_api.LIST_SNAPSHOTS))]

    def delete(self) -> None:
        """Delete the snapshot. Refused while a sandbox started from it exists."""
        self._conn.send(_api.delete_snapshot(self.id))


class Volume(VolumeFields):
    """Storage that outlives sandboxes.

    A sandbox mounts a volume at a path, and what it writes there is still
    there for the next sandbox that mounts it::

        data = Volume.create("data")
        with Sandbox.create(volumes=[data.at("/data")]) as sbx:
            sbx.run("echo kept > /data/note")
        with Sandbox.create(volumes=["data:/data:ro"]) as sbx:
            print(sbx.run("cat /data/note").stdout)

    Sandboxes that mount the same volume share it: it is one directory, not
    a copy each. That holds for the copies a fork makes too.
    """

    @classmethod
    def create(cls, name: str, *, placement: Optional[Mapping[str, str]] = None,
               url: Optional[str] = None, api_key: Optional[str] = None) -> "Volume":
        """Make an empty volume. A name is lower-case letters, digits, '.',
        '_' and '-'; one that is taken raises :class:`APIError` with the
        code ``"already_exists"``.

        ``placement`` is as for :meth:`Sandbox.create`. Through a control
        service, the sandboxes that mount the volume start in its cluster."""
        conn = Connection(url, api_key)
        return cls._from(conn.send(_api.create_volume(name, placement)), conn)

    @classmethod
    def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["Volume"]:
        """List the volumes on the host."""
        conn = Connection(url, api_key)
        return [cls._from(v, conn) for v in _api.volume_list(conn.send(_api.LIST_VOLUMES))]

    def delete(self) -> None:
        """Delete the volume and everything in it. Refused while a sandbox
        has it mounted, a suspended one included."""
        self._conn.send(_api.delete_volume(self.name))


class Pool(PoolFields):
    """Sandboxes kept started and waiting, so that creating one takes no time.

    The host keeps ``size`` sandboxes of one kind running. A
    ``Sandbox.create`` that asks for exactly that kind is handed one of them
    at once, and the host starts a replacement in the background::

        pool = Pool.create("python:3.12", size=8).wait()
        sbx = Sandbox.create("python:3.12")      # already running

    "That kind" is the image or snapshot together with ``cpus``,
    ``memory_mb`` and ``network``. A request with a GPU, with ``env`` or with
    ``volumes`` is never served from a pool: it is started the ordinary way.
    When the pool is empty a request is started the ordinary way too, so a
    pool never makes a create fail.

    Waiting sandboxes do not count against the host's limit of sandboxes and
    do not expire; a sandbox's timeout starts when it is handed out. The host
    has a limit of its own on how many it keeps ready in all pools together
    (64 unless it was started with another), and refuses a pool beyond it
    with an :class:`APIError` whose ``code`` is ``"limit_reached"``.
    """

    @classmethod
    def create(cls, image: Optional[str] = None, *, size: int, snapshot: Union[None, str, Snapshot] = None,
               cpus: Optional[float] = None, memory_mb: Optional[int] = None, network: bool = True,
               placement: Optional[Mapping[str, str]] = None,
               url: Optional[str] = None, api_key: Optional[str] = None) -> "Pool":
        """Keep ``size`` sandboxes ready, of an image or a snapshot.

        It returns at once; the sandboxes are started in the background
        (:meth:`wait` waits for them). Left out, ``image``, ``cpus`` and
        ``memory_mb`` are the host's defaults, exactly as for
        ``Sandbox.create``, so that a pool made with no arguments serves a
        create made with none.

        Asking again for a pool of the same kind does not make a second one:
        it changes the size of the first. Through a control service that is
        so only in the same cluster: ``placement`` (as for
        :meth:`Sandbox.create`) picks it.
        """
        conn = Connection(url, api_key)
        req = _api.create_pool(image=image, size=size, snapshot=snapshot, cpus=cpus, memory_mb=memory_mb,
                               network=network, placement=placement)
        return cls._from(conn.send(req), conn)

    @classmethod
    def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["Pool"]:
        """List the pools on the host."""
        conn = Connection(url, api_key)
        return [cls._from(p, conn) for p in _api.pool_list(conn.send(_api.LIST_POOLS))]

    def refresh(self) -> "Pool":
        """The pool as it is now. Raises :class:`NotFound` if it was deleted."""
        return Pool._from(self._conn.send(_api.get_pool(self.id)), self._conn)

    def wait(self, timeout: float = 120.0) -> "Pool":
        """Wait until the pool has all its sandboxes ready, and return it as
        it is then. Raises :class:`BoxforkError` with the host's reason as
        soon as a sandbox for it cannot be started, and :class:`TimeoutError`
        after ``timeout`` seconds."""
        deadline = time.monotonic() + timeout
        while True:
            pool = self.refresh()
            if _api.pool_done(pool, deadline, timeout):
                return pool
            time.sleep(_api.POOL_POLL)

    def resize(self, size: int) -> "Pool":
        """Keep ``size`` sandboxes ready from now on, and return the pool as
        it is then. Sandboxes beyond a smaller size are removed. Raises
        :class:`NotFound` if the pool was deleted."""
        return Pool._from(self._conn.send(_api.resize_pool(self.id, size)), self._conn)

    def delete(self) -> None:
        """Delete the pool and the sandboxes waiting in it. Sandboxes that
        were handed out from it stay."""
        self._conn.send(_api.delete_pool(self.id))


class Sandbox:
    """An isolated Linux machine on an boxfork host.

    Start one with :meth:`create`, or attach to one that exists with
    :meth:`connect`. Used in a ``with`` block, it is removed at the end::

        with Sandbox.create("python:3.12", gpu=1) as sbx:
            print(sbx.run("nvidia-smi").stdout)
    """

    def __init__(self, info: SandboxInfo, conn: Connection):
        self._info = info
        self._conn = conn
        self.id = info.id
        self.commands = Commands(self)
        self.files = Files(self)

    @classmethod
    def create(cls, image: Optional[str] = None, *, snapshot: Union[None, str, Snapshot] = None,
               gpu: int = 0, cpus: Optional[float] = None, memory_mb: Optional[int] = None,
               timeout: Optional[float] = None, env: Optional[Mapping[str, str]] = None,
               metadata: Optional[Mapping[str, str]] = None, network: bool = True,
               suspend_after: Optional[float] = None,
               volumes: Optional[Iterable[Union[Mount, str]]] = None,
               placement: Optional[Mapping[str, str]] = None,
               url: Optional[str] = None, api_key: Optional[str] = None) -> "Sandbox":
        """Start a sandbox.

        ``image`` is a container image; left out, the host's default.
        ``snapshot`` starts from a snapshot's files instead. ``gpu`` attaches
        that many whole GPUs and raises :class:`GPUUnavailable` if they are
        not free. ``timeout`` is its lifetime in seconds: left out, the
        host's default; 0, it never expires. ``network=False`` cuts it off
        from the network.

        ``suspend_after`` is how many seconds the sandbox may sit idle, with
        no command or file operation and nothing left running in it, before
        it is suspended: its files are kept, its GPUs are freed for others,
        and the next command or file operation brings it back, without the
        processes it had (``state`` is then ``"suspended"``). 0 is never;
        left out, the host's default.

        ``volumes`` are volumes to mount, each a :class:`Mount` (see
        :meth:`Volume.at`) or a string like ``"data:/data"`` or
        ``"models:/models:ro"``. A volume must exist: make it with
        :meth:`Volume.create`.

        ``placement`` is for a control service in front of many hosts: the
        labels of the cluster to start the sandbox in, such as
        ``{"region": "eu-west-1", "cloud": "aws"}``. The cluster must have
        all of them, and the GPUs asked for. No cluster that matches raises
        :class:`APIError` with the code ``"no_cluster"``. A single host
        ignores it.
        """
        req = _api.create_sandbox(image=image, snapshot=snapshot, gpu=gpu, cpus=cpus, memory_mb=memory_mb,
                                  timeout=timeout, env=env, metadata=metadata, network=network,
                                  suspend_after=suspend_after, volumes=volumes, placement=placement)
        conn = Connection(url, api_key)
        return cls(SandboxInfo._from(conn.send(req)), conn)

    @classmethod
    def connect(cls, sandbox_id: str, *, url: Optional[str] = None, api_key: Optional[str] = None) -> "Sandbox":
        """Attach to a sandbox that already exists."""
        conn = Connection(url, api_key)
        return cls(SandboxInfo._from(conn.send(_api.get_sandbox(sandbox_id))), conn)

    @classmethod
    def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List[SandboxInfo]:
        """List the sandboxes on the host."""
        return _api.sandbox_list(Connection(url, api_key).send(_api.LIST_SANDBOXES))

    @property
    def info(self) -> SandboxInfo:
        """The sandbox as the daemon sees it now."""
        self._info = SandboxInfo._from(self._conn.send(_api.get_sandbox(self.id)))
        return self._info

    @property
    def gpus(self) -> List[GPU]:
        """The GPUs attached when the sandbox was started."""
        return list(self._info.gpus)

    def run(self, cmd: Union[str, Sequence[str]], **options: Any) -> CommandResult:
        """Run a command. The same as ``commands.run``."""
        return self.commands.run(cmd, **options)

    def snapshot(self, *, metadata: Optional[Mapping[str, str]] = None) -> Snapshot:
        """Save the sandbox's files as they are now. Running processes are not saved."""
        return Snapshot._from(self._conn.send(_api.snapshot(self.id, metadata)), self._conn)

    def fork(self, count: int = 1, *, gpu: Optional[int] = None, timeout: Optional[float] = None,
             metadata: Optional[Mapping[str, str]] = None) -> List["Sandbox"]:
        """Make copies of the sandbox, each a new sandbox with the same files.

        The copies have none of its running processes, and a change in one
        does not reach the others. ``gpu`` left out gives each copy as many
        GPUs as this sandbox has, each its own; ``gpu=0`` makes copies
        without one. It is all or nothing: if a copy cannot be made, none is.
        """
        d = self._conn.send(_api.fork(self.id, count, gpu, timeout, metadata))
        return [Sandbox(info, self._conn) for info in _api.forked(d)]

    def reset(self, snapshot: Union[str, Snapshot], *, env: Optional[Mapping[str, str]] = None) -> None:
        """Put the sandbox back to the files of a snapshot. It keeps its id.

        Everything written since is lost, and every process stops: a command
        or file operation that runs at that moment raises
        :class:`SandboxReset`. A download whose data had begun to arrive
        raises :class:`BoxforkError` instead, saying it was cut short: its
        status was sent before the reset. The id, timeout, metadata, network
        setting, volumes and GPUs stay. ``env`` sets environment variables of
        the new container; left out, those saved in the snapshot apply. The
        snapshot can be one of another sandbox. A paused sandbox is not reset:
        resume it first.
        """
        self._info = SandboxInfo._from(self._conn.send(_api.reset(self.id, snapshot, env)))

    def pause(self) -> None:
        """Freeze every process. The timeout stops while it is paused."""
        self._info = SandboxInfo._from(self._conn.send(_api.pause(self.id)))

    def resume(self) -> None:
        self._info = SandboxInfo._from(self._conn.send(_api.resume(self.id)))

    def set_timeout(self, seconds: float) -> None:
        """Make the sandbox expire this many seconds from now; 0 means never."""
        self._info = SandboxInfo._from(self._conn.send(_api.set_timeout(self.id, seconds)))

    def kill(self) -> bool:
        """Remove the sandbox and everything in it. False if it was already gone."""
        try:
            self._conn.send(_api.kill(self.id))
            return True
        except NotFound:
            return False

    def forward(self, port: int, local_port: int = 0) -> PortForward:
        """Listen on a local port and give each connection to ``port`` in the sandbox.

        It listens on 127.0.0.1, on ``local_port`` or on a free port when
        that is 0. ``address`` and ``url`` say where. Close it, or use it as
        a ``with`` block, to stop listening and to end the connections that
        are open.
        """
        return PortForward(self, port, local_port)

    def open_port(self, port: int) -> PortStream:
        """One connection to ``port`` in the sandbox, for a caller that wants no local listener.

        A port that nothing listens on raises :class:`~boxfork.APIError`
        with the code ``port_closed``.
        """
        return PortStream(self._conn.open_port(self.id, port))

    def __enter__(self) -> "Sandbox":
        return self

    def __exit__(self, *exc: Any) -> None:
        self.kill()

    def __repr__(self) -> str:
        return f"Sandbox({self.id!r})"


def gpus(*, url: Optional[str] = None, api_key: Optional[str] = None) -> List[GPU]:
    """List the host's GPUs and which sandbox has each."""
    return _api.gpu_list(Connection(url, api_key).send(_api.GPUS))


def host_info(*, url: Optional[str] = None, api_key: Optional[str] = None) -> Dict[str, Any]:
    """What the daemon runs on: version, isolation, engine, GPU count, whether snapshots work,
    whether sandboxes are kept apart from each other (``network_isolated``) and from the
    cloud's metadata service (``metadata_blocked``), the name servers a new sandbox gets
    (``name_servers``, ``name_servers_from``), and in the process isolation mode what the
    kernel holds a sandbox to, as the daemon measured it at its start (``kernel``: its
    ``release``, its ``landlock_abi``, ``ports``, where ports is false ``ports_why``, and ``ports_from`` and ``ports_to``, the
    window each sandbox's range of ports comes from)."""
    return Connection(url, api_key).send(_api.INFO)


def run_steps(steps: Sequence[Union[str, Sequence[str]]], *, max_restarts: int = 3,
              **options: Any) -> StepsResult:
    """Run a long task in steps, and continue in a new sandbox when the
    sandbox ended.

    The steps run in order in one sandbox. After each step but the last one,
    the helper saves the files of the sandbox as a snapshot. Nothing needs the
    files after the last step. A step is done when its files are saved. When a
    step loses its sandbox, before or during that save, the helper starts a
    new sandbox from the last snapshot and runs that step again. At the end it
    kills the sandbox and deletes its snapshots, also when the task fails or
    the program is interrupted::

        from boxfork import run_steps

        out = run_steps(["python3 prepare.py", "python3 train.py"],
                        image="python:3.12", timeout=3600, max_restarts=3)
        print(out.results[-1].stdout, out.restarts)

    ``steps`` is a list of commands, each one as :meth:`Sandbox.run` takes it.
    ``max_restarts`` is how many new sandboxes the helper can start. The other
    keyword arguments are those of :meth:`Sandbox.create`, such as ``image``,
    ``snapshot``, ``timeout``, ``volumes``, ``env``, ``url`` and ``api_key``.
    Each new sandbox gets the same options, with the last snapshot in place of
    the image. ``timeout`` is the lifetime of each sandbox of the task, and
    not a limit for the task or for one step. A step is a command only: it
    takes no option of :meth:`Sandbox.run`.

    A failed GPU check during a wake reaches the caller as
    :class:`GPUCheckFailed`. It does not start a replacement sandbox because
    the original sandbox stays suspended with its files.

    Three rules make a task safe. A step can run two times, because a new
    sandbox has the files of the step before it. A snapshot holds files and
    not processes, so a step must write to a file what the next step needs. A
    snapshot holds no volume and none of ``Snapshot.excluded_paths``, so a new
    sandbox sees those directories as the sandbox that ended left them. The
    helper deletes every snapshot it made, so the results of the task go to a
    volume, or they come back in ``results``.

    It raises :class:`StepFailed` when a step fails for a reason of its own,
    and :class:`TooManyRestarts` after ``max_restarts`` new sandboxes. Each
    other error of the daemon reaches the caller as it is, because only an end
    of the sandbox starts a new one.

    Each snapshot of the task carries the metadata ``boxfork.run_steps`` with
    the id of the task, and the cleanup deletes each snapshot of that mark.
    :class:`LeftBehind` says what a cleanup that fails gives the caller, and
    which case can leave a snapshot although the cleanup gives no error.
    """
    plan = _api.StepPlan(steps, max_restarts)
    options = _api.task_options(options)  # an option that can be read one time, read now
    mark = _api.steps_mark()  # on each snapshot of this task, for the cleanup
    start = options.get("snapshot")  # of the caller: the helper does not delete it
    sandbox = Sandbox.create(**options)
    boxes, made = [sandbox], []  # what the helper must remove at the end
    try:
        while not plan.done:
            try:
                if plan.step_done(sandbox.run(plan.command)):
                    made.append(sandbox.snapshot(metadata=mark))
                    _drop_spare(made, (start, made[-1]))
                plan.step_saved()
            except StepFailed:
                raise  # the sandbox ran the step, so a new sandbox does not help
            except BoxforkError as error:
                ended = _api.sandbox_ended(error)
                if ended is None:
                    ended = _api.probe_ended(_probe(sandbox))
                if not ended:
                    raise  # the sandbox answers, so the step itself failed
                plan.restarting(error)
                if _gone(sandbox.kill) is None:
                    boxes.remove(sandbox)
                start = made[-1] if made else start
                _drop_spare(made, (start,))
                sandbox = Sandbox.create(**_api.restart_options(options, start))
                boxes.append(sandbox)
    except BaseException as first:
        left = _remove_all(boxes, made, mark, options)
        if left is not None:
            # The error of the task is the one the caller must see, and an
            # interrupt or a cancel always wins. So what is left rides with
            # it. The daemon raises DaemonUnreachable with its own context
            # suppressed, and that must not hide this.
            first.__context__, first.__suppress_context__ = left, False
        raise
    done = plan.result()
    left = _remove_all(boxes, made, mark, options, done)
    if left is not None:
        raise left
    return done


def _probe(sandbox: Sandbox) -> Optional[BoxforkError]:
    """Ask a sandbox to run a command, to see whether it is still there."""
    try:
        sandbox.run(_api.PROBE)
    except BoxforkError as e:
        return e
    return None


def _gone(remove: Callable[[], Any]) -> Optional[BoxforkError]:
    """Remove one thing and give the error that stopped it, or None when the
    thing is gone. A thing that was gone already is gone."""
    try:
        remove()
    except NotFound:
        return None
    except BoxforkError as e:
        return e
    return None


def _drop_spare(made: List[Snapshot], keep: Sequence[Any]) -> None:
    """Delete the snapshots of a task that nothing needs now. One that the
    daemon refuses stays in the list, for the end of the task."""
    for snap in list(made):
        if snap not in keep and _gone(snap.delete) is None:
            made.remove(snap)


def _remove_all(boxes: List[Sandbox], made: List[Snapshot], mark: Mapping[str, str],
                options: Mapping[str, Any], result: Optional[StepsResult] = None) -> Optional[LeftBehind]:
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
        error = _gone(sandbox.kill)
        if error is None:
            boxes.remove(sandbox)
        else:
            kept.append(sandbox.id)
            reasons.append(error)
    for snap in list(made):
        error = _gone(snap.delete)
        if error is None:
            made.remove(snap)
        else:
            stays.append(snap.id)
            reasons.append(error)
    silent: Tuple[str, ...] = ()
    try:
        conn = Connection(options.get("url"), options.get("api_key"))
        answer = conn.send(_api.LIST_SNAPSHOTS)
        silent = _api.unreachable(answer)
        listed = [Snapshot._from(s, conn) for s in _api.snapshot_list(answer)]
        rest = [snap for snap in _api.of_this_task(listed, mark) if snap.id not in known]
    except BoxforkError as error:
        reasons.append(error)
        rest = []
    for snap in rest:
        error = _gone(snap.delete)
        if error is not None:
            stays.append(snap.id)
            reasons.append(error)
    if silent:
        reasons.append(_api.list_not_complete(silent))
    if not reasons:
        return None
    return LeftBehind(kept, stays, reasons[0], mark, result)

"""Sandboxes: create them, run commands, move files, snapshot and fork.

This is the sync client. :mod:`boxfork.aio` is the async client with the
same calls; the shapes of requests and answers of both are in :mod:`._api`.
"""

from __future__ import annotations

import http.client
import time
from typing import Any, Callable, Dict, Iterable, List, Mapping, Optional, Sequence, Union

from . import _api
from ._api import (GPU, CommandResult, Entry, Mount, PoolFields, SandboxInfo, SnapshotFields,
                   VolumeFields)
from ._http import Connection, sandbox_path
from .errors import BoxforkError, NotFound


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
    cloud's metadata service (``metadata_blocked``), and the name servers a new sandbox gets
    (``name_servers``, ``name_servers_from``)."""
    return Connection(url, api_key).send(_api.INFO)

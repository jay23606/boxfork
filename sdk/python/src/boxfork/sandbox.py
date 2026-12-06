"""Sandboxes: create them, run commands, move files, snapshot and fork."""

from __future__ import annotations

import base64
import codecs
import http.client
import json
import os
import re
import secrets
import time
import urllib.parse
from dataclasses import dataclass, field
from datetime import datetime
from typing import Any, Callable, Dict, Iterable, List, Mapping, Optional, Sequence, Tuple, Union

from ._http import Connection, sandbox_path
from .errors import BoxforkError, CommandError, NotFound, from_response


_FRACTION = re.compile(r"\.(\d+)")

#: The most of one output stream a streamed command's result keeps.
_KEEP = 4 << 20


def _time(value: Optional[str]) -> Optional[datetime]:
    if not value:
        return None
    # Python before 3.11 reads neither "Z" nor nine decimals of a second.
    value = value.replace("Z", "+00:00")
    value = _FRACTION.sub(lambda m: "." + m.group(1)[:6].ljust(6, "0"), value, count=1)
    return datetime.fromisoformat(value)


@dataclass(frozen=True)
class GPU:
    """A GPU of the host."""
    index: int
    uuid: str
    name: str
    memory_mb: int
    #: The sandbox that has it, or "" if it is free.
    sandbox_id: str = ""
    #: True when a program outside boxfork is using it.
    busy: bool = False
    #: True when the driver no longer lists it. It is not handed out.
    missing: bool = False
    #: True when the last sandbox given it could not use it. It is handed
    #: out only when no other GPU will do.
    suspect: bool = False


@dataclass(frozen=True)
class Mount:
    """A volume at a path in a sandbox."""
    #: The volume's name.
    name: str
    #: Where it is in the sandbox: an absolute path.
    path: str
    #: True if the sandbox can read the volume but not write to it.
    read_only: bool = False

    @classmethod
    def parse(cls, text: str) -> "Mount":
        """Read a mount written as on the command line: ``"name:/path"``,
        or ``"name:/path:ro"`` for read-only."""
        parts = text.split(":")
        if len(parts) not in (2, 3) or not parts[0] or not parts[1] or (len(parts) == 3 and parts[2] not in ("ro", "rw")):
            raise ValueError(f"{text!r} is not a volume to mount: write it as name:/path, "
                             "or name:/path:ro to mount it read-only")
        return cls(name=parts[0], path=parts[1], read_only=len(parts) == 3 and parts[2] == "ro")


def _mounts(volumes: Optional[Iterable[Union[Mount, str]]]) -> List[Dict[str, Any]]:
    if isinstance(volumes, (str, Mount)):
        volumes = [volumes]
    out = []
    for v in volumes or ():
        if isinstance(v, str):
            v = Mount.parse(v)
        if not isinstance(v, Mount):
            raise TypeError(f"a volume to mount is a Mount or a string like 'name:/path', not {type(v).__name__}")
        out.append({"name": v.name, "path": v.path, "read_only": v.read_only})
    return out


def _placement(placement: Mapping[str, str]) -> Dict[str, str]:
    if not isinstance(placement, Mapping):
        raise TypeError(f"placement is a mapping of labels, such as {{'region': 'eu-west-1'}}, not {type(placement).__name__}")
    for k, v in placement.items():
        if not isinstance(k, str) or not isinstance(v, str):
            raise TypeError(f"a placement label and its value are strings, not {k!r}: {v!r}")
    return dict(placement)


@dataclass(frozen=True)
class SandboxInfo:
    """What the daemon knows about a sandbox."""
    id: str
    image: str
    state: str
    isolation: str
    cpus: float
    memory_mb: int
    gpus: List[GPU]
    network: bool
    metadata: Dict[str, str]
    created_at: Optional[datetime]
    #: When the sandbox is removed. None if it never expires, or while paused.
    expires_at: Optional[datetime]
    #: The snapshot it was started from, or "".
    snapshot: str
    #: True when the sandbox itself was asked which GPUs it sees and named
    #: exactly the ones in ``gpus``.
    gpu_verified: bool = False
    #: Seconds it may sit idle before it is suspended; 0, never.
    suspend_after: int = 0
    #: Directories its image keeps in volumes of their own. What is written
    #: there is not in a snapshot or a copy of the sandbox, and a sandbox
    #: that has any is never suspended.
    unsaved_paths: Tuple[str, ...] = ()
    #: The volumes it has mounted: its own and the host's defaults.
    volumes: Tuple[Mount, ...] = ()

    @classmethod
    def _from(cls, d: Mapping[str, Any]) -> "SandboxInfo":
        return cls(
            id=d["id"], image=d.get("image", ""), state=d.get("state", ""), isolation=d.get("isolation", ""),
            cpus=d.get("cpus", 0), memory_mb=d.get("memory_mb", 0),
            gpus=[GPU(index=g["index"], uuid=g["uuid"], name=g["name"], memory_mb=g["memory_mb"], sandbox_id=d["id"])
                  for g in d.get("gpus") or []],
            network=d.get("network", False), metadata=dict(d.get("metadata") or {}),
            created_at=_time(d.get("created_at")), expires_at=_time(d.get("expires_at")),
            snapshot=d.get("snapshot", ""), gpu_verified=bool(d.get("gpu_verified", False)),
            suspend_after=int(d.get("suspend_after_seconds", 0)),
            unsaved_paths=tuple(d.get("unsaved_paths") or ()),
            volumes=tuple(Mount(name=v["name"], path=v["path"], read_only=bool(v.get("read_only", False)))
                          for v in d.get("volumes") or ()))


@dataclass(frozen=True)
class CommandResult:
    """How a command ended."""
    stdout: str
    stderr: str
    exit_code: int
    #: The signal that ended it, such as "SIGKILL", or "".
    signal: str = ""
    timed_out: bool = False
    #: True when the output was longer than the daemon keeps and its end was dropped.
    truncated: bool = False

    @property
    def ok(self) -> bool:
        return self.exit_code == 0 and not self.signal and not self.timed_out


@dataclass(frozen=True)
class Entry:
    """A file or directory in a sandbox."""
    name: str
    path: str
    #: "file", "dir", "symlink" or "other".
    type: str
    size: int
    #: Permission bits as octal text, such as "0644".
    mode: str
    modified_at: Optional[datetime]

    @classmethod
    def _from(cls, d: Mapping[str, Any]) -> "Entry":
        return cls(name=d["name"], path=d["path"], type=d["type"], size=d["size"], mode=d["mode"],
                   modified_at=_time(d.get("mtime")))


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
        body: Dict[str, Any] = {}
        if isinstance(cmd, str):
            body["cmd"] = cmd
        else:
            body["argv"] = list(cmd)
        if cwd:
            body["cwd"] = cwd
        if env:
            body["env"] = dict(env)
        if timeout:
            body["timeout_seconds"] = timeout
        if isinstance(stdin, (bytes, bytearray, memoryview)):
            # As bytes: input need not be text.
            body["stdin_base64"] = base64.b64encode(bytes(stdin)).decode("ascii")
        elif stdin is not None:
            body["stdin"] = stdin
        path = sandbox_path(self._sb.id, "/exec")
        if on_stdout is None and on_stderr is None:
            d = self._sb._conn.call("POST", path, json_body=body)
            if d.get("error"):
                raise BoxforkError("the command could not be started: " + d["error"])
            result = CommandResult(stdout=d["stdout"], stderr=d["stderr"], exit_code=d["exit_code"],
                                   signal=d.get("signal", ""), timed_out=d.get("timed_out", False),
                                   truncated=d.get("truncated", False))
        else:
            result = self._stream(path, body, on_stdout, on_stderr)
        if check and not result.ok:
            raise CommandError(result)
        return result

    def _stream(self, path, body, on_stdout, on_stderr) -> CommandResult:
        body["stream"] = True
        # What is kept for the result is bounded, as the daemon bounds it
        # when it is not streamed: a command that never stops printing must
        # not fill this process's memory.
        kept: Dict[str, List[bytes]] = {"stdout": [], "stderr": []}
        room = {"stdout": _KEEP, "stderr": _KEEP}
        truncated = False
        # Output is cut into pieces at arbitrary bytes; a character split
        # across two pieces must still come out whole.
        decoders = {"stdout": codecs.getincrementaldecoder("utf-8")("replace"),
                    "stderr": codecs.getincrementaldecoder("utf-8")("replace")}
        with self._sb._conn.open("POST", path, json_body=body) as res:
            for line in res:
                if not line.strip():
                    continue
                ev = json.loads(line)
                kind = ev.get("type")
                if kind in ("stdout", "stderr"):
                    data = base64.b64decode(ev.get("data") or "")
                    if len(data) > room[kind]:
                        truncated = True
                    if room[kind] > 0:
                        kept[kind].append(data[:room[kind]])
                        room[kind] -= len(kept[kind][-1])
                    callback = on_stdout if kind == "stdout" else on_stderr
                    text = decoders[kind].decode(data)
                    if callback and text:
                        callback(text)
                elif kind == "exit":
                    if ev.get("error"):
                        raise BoxforkError("the command could not be started: " + ev["error"])
                    return CommandResult(stdout=b"".join(kept["stdout"]).decode("utf-8", "replace"),
                                         stderr=b"".join(kept["stderr"]).decode("utf-8", "replace"),
                                         exit_code=ev.get("exit_code", -1), signal=ev.get("signal", ""),
                                         timed_out=ev.get("timed_out", False), truncated=truncated)
                elif kind == "error":
                    if ev.get("code"):
                        # The status said 200 before this happened; the code says what it was.
                        raise from_response(200, ev["code"], ev.get("message") or "the command failed")
                    raise BoxforkError(ev.get("message") or "the command failed")
        raise BoxforkError("the connection ended before the command did; whether it finished is not known")


class Files:
    """Reads and writes files in one sandbox. Paths are absolute."""

    def __init__(self, sandbox: "Sandbox"):
        self._sb = sandbox

    def _path(self, rest: str = "") -> str:
        return sandbox_path(self._sb.id, "/files" + rest)

    def read_bytes(self, path: str) -> bytes:
        with self._sb._conn.open("GET", self._path(), query={"path": path}) as res:
            want = res.headers.get("Content-Length")
            try:
                data = res.read()
            except (http.client.HTTPException, OSError) as e:
                raise BoxforkError(f"the download of {path} was cut short ({e})") from None
        if want is not None and len(data) != int(want):
            raise BoxforkError(f"the download of {path} was cut short: {len(data)} of {want} bytes arrived")
        return data

    def read(self, path: str) -> str:
        """Read a text file."""
        return self.read_bytes(path).decode("utf-8")

    def write(self, path: str, data: Union[str, bytes], *, executable: bool = False,
              mode: Optional[int] = None) -> int:
        """Create or replace a file, making directories on the way. Returns its size."""
        if isinstance(data, str):
            data = data.encode("utf-8")
        query = {"path": path}
        if mode is None and executable:
            mode = 0o755
        if mode is not None:
            query["mode"] = format(mode, "o")
        with self._sb._conn.open("PUT", self._path(), query=query, body=data, length=len(data)) as res:
            return json.loads(res.read())["size"]

    def upload(self, local_path: str, path: str) -> int:
        """Copy a file of this machine into the sandbox, keeping its permissions."""
        st = os.stat(local_path)
        query = {"path": path, "mode": format(st.st_mode & 0o777, "o")}
        with open(local_path, "rb") as f:
            with self._sb._conn.open("PUT", self._path(), query=query, body=f, length=st.st_size) as res:
                return json.loads(res.read())["size"]

    def download(self, path: str, local_path: str) -> int:
        """Copy a file out of the sandbox, keeping its permissions.

        The copy gets the file's own permission bits, less this user's umask,
        as ``cp`` gives it. Nothing is left under local_path if it fails.
        """
        folder = os.path.dirname(os.path.abspath(local_path))
        with self._sb._conn.open("GET", self._path(), query={"path": path}) as res:
            want = res.headers.get("Content-Length")
            try:
                mode = int(res.headers.get("X-Boxfork-Mode") or "", 8) & 0o777
            except ValueError:
                mode = 0
            tmp = os.path.join(folder, ".boxfork-download-" + secrets.token_hex(8))
            # Created with the mode it is to have: the system takes the umask off.
            fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode or 0o666)
            try:
                size = 0
                with os.fdopen(fd, "wb") as f:
                    while True:
                        try:
                            chunk = res.read(1 << 16)
                        except (http.client.HTTPException, OSError) as e:
                            raise BoxforkError(f"the download of {path} was cut short ({e})") from None
                        if not chunk:
                            break
                        f.write(chunk)
                        size += len(chunk)
                if want is not None and size != int(want):
                    raise BoxforkError(f"the download of {path} was cut short: {size} of {want} bytes arrived")
                os.replace(tmp, local_path)
            except BaseException:
                try:
                    os.unlink(tmp)
                except FileNotFoundError:
                    pass
                raise
        return size

    def list(self, path: str) -> List[Entry]:
        d = self._sb._conn.call("GET", self._path("/list"), query={"path": path})
        return [Entry._from(e) for e in d["entries"]]

    def stat(self, path: str) -> Entry:
        return Entry._from(self._sb._conn.call("GET", self._path("/stat"), query={"path": path}))

    def exists(self, path: str) -> bool:
        try:
            self.stat(path)
            return True
        except NotFound as e:
            # Only "no such file" means it does not exist. A missing
            # sandbox, or anything else that was not found, is an error.
            if e.code != "not_found":
                raise
            return False

    def remove(self, path: str) -> None:
        """Remove a file, or a directory and everything in it."""
        self._sb._conn.call("DELETE", self._path(), query={"path": path})

    def make_dir(self, path: str) -> None:
        self._sb._conn.call("POST", self._path("/mkdir"), json_body={"path": path})

    def rename(self, old_path: str, new_path: str) -> None:
        self._sb._conn.call("POST", self._path("/rename"), json_body={"from": old_path, "to": new_path})


@dataclass(frozen=True)
class Snapshot:
    """The files of a sandbox, saved. New sandboxes can be started from it."""
    id: str
    #: The sandbox it was taken of.
    sandbox_id: str
    image: str
    metadata: Dict[str, str]
    created_at: Optional[datetime]
    _conn: Connection = field(repr=False, compare=False)
    #: Directories of the sandbox that are not in the snapshot: where it had
    #: volumes mounted, and what its image keeps in volumes of its own.
    excluded_paths: Tuple[str, ...] = ()

    @classmethod
    def _from(cls, d: Mapping[str, Any], conn: Connection) -> "Snapshot":
        return cls(id=d["id"], sandbox_id=d.get("sandbox_id", ""), image=d.get("image", ""),
                   metadata=dict(d.get("metadata") or {}), created_at=_time(d.get("created_at")), _conn=conn,
                   excluded_paths=tuple(d.get("excluded_paths") or ()))

    @classmethod
    def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["Snapshot"]:
        conn = Connection(url, api_key)
        return [cls._from(s, conn) for s in conn.call("GET", "/v1/snapshots")["snapshots"]]

    def delete(self) -> None:
        """Delete the snapshot. Refused while a sandbox started from it exists."""
        self._conn.call("DELETE", "/v1/snapshots/" + self.id)


@dataclass(frozen=True)
class Volume:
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
    name: str
    created_at: Optional[datetime]
    #: The ids of the sandboxes that have it mounted.
    sandboxes: Tuple[str, ...]
    #: Where every new sandbox gets it mounted, when the host was set up to
    #: share it that way; otherwise "".
    default_path: str
    _conn: Connection = field(repr=False, compare=False)

    @classmethod
    def _from(cls, d: Mapping[str, Any], conn: Connection) -> "Volume":
        return cls(name=d["name"], created_at=_time(d.get("created_at")), sandboxes=tuple(d.get("sandboxes") or ()),
                   default_path=d.get("default_path", ""), _conn=conn)

    @classmethod
    def create(cls, name: str, *, placement: Optional[Mapping[str, str]] = None,
               url: Optional[str] = None, api_key: Optional[str] = None) -> "Volume":
        """Make an empty volume. A name is lower-case letters, digits, '.',
        '_' and '-'; one that is taken raises :class:`APIError` with the
        code ``"already_exists"``.

        ``placement`` is as for :meth:`Sandbox.create`. Through a control
        service, the sandboxes that mount the volume start in its cluster."""
        conn = Connection(url, api_key)
        body: Dict[str, Any] = {"name": name}
        if placement:
            body["placement"] = _placement(placement)
        return cls._from(conn.call("POST", "/v1/volumes", json_body=body), conn)

    @classmethod
    def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["Volume"]:
        """List the volumes on the host."""
        conn = Connection(url, api_key)
        return [cls._from(v, conn) for v in conn.call("GET", "/v1/volumes")["volumes"]]

    def at(self, path: str, *, read_only: bool = False) -> Mount:
        """This volume at a path, to pass to ``Sandbox.create(volumes=[...])``."""
        return Mount(name=self.name, path=path, read_only=read_only)

    def delete(self) -> None:
        """Delete the volume and everything in it. Refused while a sandbox
        has it mounted, a suspended one included."""
        self._conn.call("DELETE", "/v1/volumes/" + urllib.parse.quote(self.name, safe=""))


@dataclass(frozen=True)
class Pool:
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
    id: str
    #: The image its sandboxes start from; "" for a pool of a snapshot.
    image: str
    #: The snapshot its sandboxes start from; "" for a pool of an image.
    snapshot: str
    #: How many sandboxes the pool keeps ready.
    size: int
    cpus: float
    memory_mb: int
    network: bool
    created_at: Optional[datetime]
    #: How many were ready when this was read; see :meth:`refresh`.
    ready: int
    #: Why the last sandbox for the pool could not be started; "" when the
    #: last one could. The host tries again every half minute.
    last_error: str
    _conn: Connection = field(repr=False, compare=False)

    @classmethod
    def _from(cls, d: Mapping[str, Any], conn: Connection) -> "Pool":
        return cls(id=d["id"], image=d.get("image", ""), snapshot=d.get("snapshot", ""), size=d.get("size", 0),
                   cpus=d.get("cpus", 0), memory_mb=d.get("memory_mb", 0), network=d.get("network", False),
                   created_at=_time(d.get("created_at")), ready=d.get("ready", 0),
                   last_error=d.get("last_error", ""), _conn=conn)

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
        body: Dict[str, Any] = {"size": int(size)}
        if image:
            body["image"] = image
        if snapshot:
            body["snapshot"] = snapshot.id if isinstance(snapshot, Snapshot) else snapshot
        if cpus:
            body["cpus"] = cpus
        if memory_mb:
            body["memory_mb"] = memory_mb
        if not network:
            body["network"] = False
        if placement:
            body["placement"] = _placement(placement)
        return cls._from(conn.call("POST", "/v1/pools", json_body=body), conn)

    @classmethod
    def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List["Pool"]:
        """List the pools on the host."""
        conn = Connection(url, api_key)
        return [cls._from(p, conn) for p in conn.call("GET", "/v1/pools")["pools"]]

    def refresh(self) -> "Pool":
        """The pool as it is now. Raises :class:`NotFound` if it was deleted."""
        return Pool._from(self._conn.call("GET", "/v1/pools/" + urllib.parse.quote(self.id, safe="")), self._conn)

    def wait(self, timeout: float = 120.0) -> "Pool":
        """Wait until the pool has all its sandboxes ready, and return it as
        it is then. Raises :class:`BoxforkError` with the host's reason as
        soon as a sandbox for it cannot be started, and :class:`TimeoutError`
        after ``timeout`` seconds."""
        deadline = time.monotonic() + timeout
        while True:
            pool = self.refresh()
            if pool.ready >= pool.size:
                return pool
            if pool.last_error:
                raise BoxforkError("the pool's sandboxes cannot be started: " + pool.last_error)
            if time.monotonic() >= deadline:
                raise TimeoutError("pool %s has %d of %d sandboxes ready after %g seconds"
                                   % (pool.id, pool.ready, pool.size, timeout))
            time.sleep(0.05)

    def resize(self, size: int) -> "Pool":
        """Keep ``size`` sandboxes ready from now on, and return the pool as
        it is then. Sandboxes beyond a smaller size are removed. Raises
        :class:`NotFound` if the pool was deleted."""
        return Pool._from(self._conn.call("PATCH", "/v1/pools/" + urllib.parse.quote(self.id, safe=""),
                                          json_body={"size": int(size)}), self._conn)

    def delete(self) -> None:
        """Delete the pool and the sandboxes waiting in it. Sandboxes that
        were handed out from it stay."""
        self._conn.call("DELETE", "/v1/pools/" + urllib.parse.quote(self.id, safe=""))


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
        conn = Connection(url, api_key)
        return cls._create(conn, image=image, snapshot=snapshot, gpu=gpu, cpus=cpus, memory_mb=memory_mb,
                           timeout=timeout, env=env, metadata=metadata, network=network,
                           suspend_after=suspend_after, volumes=volumes, placement=placement)

    @classmethod
    def _create(cls, conn: Connection, *, image=None, snapshot=None, gpu=0, cpus=None, memory_mb=None,
                timeout=None, env=None, metadata=None, network=True, suspend_after=None,
                volumes=None, placement=None) -> "Sandbox":
        body: Dict[str, Any] = {}
        if image:
            body["image"] = image
        if snapshot:
            body["snapshot"] = snapshot.id if isinstance(snapshot, Snapshot) else snapshot
        if gpu:
            body["gpu"] = int(gpu)
        if cpus:
            body["cpus"] = cpus
        if memory_mb:
            body["memory_mb"] = memory_mb
        if timeout is not None:
            body["timeout_seconds"] = timeout
        if env:
            body["env"] = dict(env)
        if metadata:
            body["metadata"] = dict(metadata)
        if not network:
            body["network"] = False
        if suspend_after is not None:
            body["suspend_after_seconds"] = suspend_after
        if volumes:
            body["volumes"] = _mounts(volumes)
        if placement:
            body["placement"] = _placement(placement)
        return cls(SandboxInfo._from(conn.call("POST", "/v1/sandboxes", json_body=body)), conn)

    @classmethod
    def connect(cls, sandbox_id: str, *, url: Optional[str] = None, api_key: Optional[str] = None) -> "Sandbox":
        """Attach to a sandbox that already exists."""
        conn = Connection(url, api_key)
        return cls(SandboxInfo._from(conn.call("GET", sandbox_path(sandbox_id))), conn)

    @classmethod
    def list(cls, *, url: Optional[str] = None, api_key: Optional[str] = None) -> List[SandboxInfo]:
        """List the sandboxes on the host."""
        conn = Connection(url, api_key)
        return [SandboxInfo._from(s) for s in conn.call("GET", "/v1/sandboxes")["sandboxes"]]

    @property
    def info(self) -> SandboxInfo:
        """The sandbox as the daemon sees it now."""
        self._info = SandboxInfo._from(self._conn.call("GET", sandbox_path(self.id)))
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
        d = self._conn.call("POST", sandbox_path(self.id, "/snapshot"),
                            json_body={"metadata": dict(metadata)} if metadata else {})
        return Snapshot._from(d, self._conn)

    def fork(self, count: int = 1, *, gpu: Optional[int] = None, timeout: Optional[float] = None,
             metadata: Optional[Mapping[str, str]] = None) -> List["Sandbox"]:
        """Make copies of the sandbox, each a new sandbox with the same files.

        The copies have none of its running processes, and a change in one
        does not reach the others. ``gpu`` left out gives each copy as many
        GPUs as this sandbox has, each its own; ``gpu=0`` makes copies
        without one. It is all or nothing: if a copy cannot be made, none is.
        """
        body: Dict[str, Any] = {"count": count}
        if gpu is not None:
            body["gpu"] = int(gpu)
        if timeout is not None:
            body["timeout_seconds"] = timeout
        if metadata:
            body["metadata"] = dict(metadata)
        d = self._conn.call("POST", sandbox_path(self.id, "/fork"), json_body=body)
        return [Sandbox(SandboxInfo._from(s), self._conn) for s in d["sandboxes"]]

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
        body: Dict[str, Any] = {"snapshot": snapshot.id if isinstance(snapshot, Snapshot) else snapshot}
        if env:
            body["env"] = dict(env)
        self._info = SandboxInfo._from(self._conn.call("POST", sandbox_path(self.id, "/reset"), json_body=body))

    def pause(self) -> None:
        """Freeze every process. The timeout stops while it is paused."""
        self._info = SandboxInfo._from(self._conn.call("POST", sandbox_path(self.id, "/pause")))

    def resume(self) -> None:
        self._info = SandboxInfo._from(self._conn.call("POST", sandbox_path(self.id, "/resume")))

    def set_timeout(self, seconds: float) -> None:
        """Make the sandbox expire this many seconds from now; 0 means never."""
        self._info = SandboxInfo._from(self._conn.call(
            "POST", sandbox_path(self.id, "/timeout"), json_body={"timeout_seconds": seconds}))

    def kill(self) -> bool:
        """Remove the sandbox and everything in it. False if it was already gone."""
        try:
            self._conn.call("DELETE", sandbox_path(self.id))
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
    conn = Connection(url, api_key)
    return [GPU(index=g["index"], uuid=g["uuid"], name=g["name"], memory_mb=g["memory_mb"],
                sandbox_id=g.get("sandbox_id", ""), busy=g.get("busy", False),
                missing=g.get("missing", False), suspect=g.get("suspect", False))
            for g in conn.call("GET", "/v1/gpus")["gpus"]]


def host_info(*, url: Optional[str] = None, api_key: Optional[str] = None) -> Dict[str, Any]:
    """What the daemon runs on: version, isolation, engine, GPU count, whether snapshots work,
    and whether sandboxes are kept apart from each other (``network_isolated``) and from the
    cloud's metadata service (``metadata_blocked``)."""
    return Connection(url, api_key).call("GET", "/v1/info")

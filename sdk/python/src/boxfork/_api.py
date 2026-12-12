"""The shapes of the daemon's API, for the sync and the async client.

This is the one module that knows what a request holds and how an answer
reads. The two clients send what the builders here return and read answers
with the parsers here, so that they cannot drift apart. Nothing here talks to
the network.
"""

from __future__ import annotations

import base64
import codecs
import contextlib
import json
import os
import re
import secrets
import socket
import ssl
import struct
import time
import urllib.parse
from dataclasses import dataclass, field
from datetime import datetime
import urllib.request
from typing import (Any, BinaryIO, Callable, Dict, Iterable, Iterator, List, Mapping, NamedTuple, Optional, Sequence,
                    Tuple, Union)

from .errors import (APIError, BoxforkError, BridgeCut, CommandError, DaemonUnreachable, GPUCheckFailed, NotFound, StepFailed,
                     TooManyRestarts, from_response)

_FRACTION = re.compile(r"\.(\d+)")

#: The most of one output stream a streamed command's result keeps.
_KEEP = 4 << 20

#: The bytes of an upload read from its file at one time.
_PIECE = 1 << 16


class Request(NamedTuple):
    method: str
    path: str
    query: Optional[Dict[str, str]] = None
    json_body: Any = None


def _time(value: Optional[str]) -> Optional[datetime]:
    if not value:
        return None
    # Python before 3.11 reads neither "Z" nor nine decimals of a second.
    value = value.replace("Z", "+00:00")
    value = _FRACTION.sub(lambda m: "." + m.group(1)[:6].ljust(6, "0"), value, count=1)
    return datetime.fromisoformat(value)


def _quote(name: str) -> str:
    return urllib.parse.quote(name, safe="")


def sandbox_path(sandbox_id: str, rest: str = "") -> str:
    return "/v1/sandboxes/" + _quote(sandbox_id) + rest


def is_local(url: str) -> bool:
    """Whether the address is a daemon on this machine."""
    return urllib.parse.urlsplit(url).hostname in ("localhost", "127.0.0.1", "::1")


# ---- errors ----

def api_error(status: int, reason: str, raw: bytes) -> APIError:
    """The exception for an answer with an error status."""
    try:
        err = json.loads(raw)["error"]
        code, message = err["code"], err["message"]
    except (ValueError, KeyError, TypeError):
        # Not an answer of the daemon: its status is all there is to say.
        code, message = "http_error", f"the daemon answered {status} {reason}"
    return from_response(status, code, message)


#: The statuses of a redirect. The daemon never sends one, and no client follows one.
REDIRECTS = (301, 302, 303, 307, 308)


def redirect_refused(status: int, url: str, location: str) -> APIError:
    origin = "{0.scheme}://{0.netloc}".format(urllib.parse.urlsplit(url))
    return from_response(status, "http_error", (
        f"{origin} answered with a redirect to {location!r}, which the boxfork daemon never does; "
        "it was not followed, so that the API key goes nowhere else. Check the address."))


def unreachable_message(url: str, reason: Any) -> str:
    return f'the boxfork daemon at {url} could not be reached ({reason}); is "boxfork serve" running?'


def not_the_daemon(url: str, what: Any) -> BoxforkError:
    return BoxforkError(f"{url} did not answer as the boxfork daemon does: {what}")


def content_length(url: str, value: Optional[str]) -> Optional[int]:
    """The Content-Length of an answer, or None if it has none. A value
    that is not a whole number raises: the daemon never sends one, and the
    end of the answer is then not known."""
    if value is None:
        return None
    value = value.strip()
    if not (value.isascii() and value.isdigit()):
        raise not_the_daemon(url, f"Content-Length: {value[:40]!r}")
    return int(value)


def cut_answer(url: str, why: Any) -> BoxforkError:
    return BoxforkError(f"the answer of the daemon at {url} was cut short ({why})")


# ---- values ----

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


def gpu_list(d: Mapping[str, Any]) -> List[GPU]:
    return [GPU(index=g["index"], uuid=g["uuid"], name=g["name"], memory_mb=g["memory_mb"],
                sandbox_id=g.get("sandbox_id", ""), busy=g.get("busy", False),
                missing=g.get("missing", False), suspect=g.get("suspect", False))
            for g in d["gpus"]]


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
    #: Where a command starts when it names no directory: the working
    #: directory of its image. In the process isolation mode it is the
    #: sandbox's own folder, the one place besides its writable volumes where
    #: a file can be written, and it changes when the sandbox is reset. ""
    #: from a daemon that does not say.
    workdir: str = ""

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
                          for v in d.get("volumes") or ()),
            workdir=d.get("workdir", ""))


def sandbox_list(d: Mapping[str, Any]) -> List[SandboxInfo]:
    return [SandboxInfo._from(s) for s in d["sandboxes"]]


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


@dataclass(frozen=True)
class SnapshotFields:
    """The fields of :class:`Snapshot` and :class:`AsyncSnapshot`."""
    id: str
    #: The sandbox it was taken of.
    sandbox_id: str
    image: str
    metadata: Dict[str, str]
    created_at: Optional[datetime]
    _conn: Any = field(repr=False, compare=False)
    #: Directories of the sandbox that are not in the snapshot: where it had
    #: volumes mounted, and what its image keeps in volumes of its own.
    excluded_paths: Tuple[str, ...] = ()

    @classmethod
    def _from(cls, d: Mapping[str, Any], conn: Any):
        return cls(id=d["id"], sandbox_id=d.get("sandbox_id", ""), image=d.get("image", ""),
                   metadata=dict(d.get("metadata") or {}), created_at=_time(d.get("created_at")), _conn=conn,
                   excluded_paths=tuple(d.get("excluded_paths") or ()))


@dataclass(frozen=True)
class VolumeFields:
    """The fields of :class:`Volume` and :class:`AsyncVolume`."""
    name: str
    created_at: Optional[datetime]
    #: The ids of the sandboxes that have it mounted.
    sandboxes: Tuple[str, ...]
    #: Where every new sandbox gets it mounted, when the host was set up to
    #: share it that way; otherwise "".
    default_path: str
    _conn: Any = field(repr=False, compare=False)

    @classmethod
    def _from(cls, d: Mapping[str, Any], conn: Any):
        return cls(name=d["name"], created_at=_time(d.get("created_at")), sandboxes=tuple(d.get("sandboxes") or ()),
                   default_path=d.get("default_path", ""), _conn=conn)

    def at(self, path: str, *, read_only: bool = False) -> Mount:
        """This volume at a path, to pass to ``Sandbox.create(volumes=[...])``."""
        return Mount(name=self.name, path=path, read_only=read_only)


@dataclass(frozen=True)
class PoolFields:
    """The fields of :class:`Pool` and :class:`AsyncPool`."""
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
    _conn: Any = field(repr=False, compare=False)

    @classmethod
    def _from(cls, d: Mapping[str, Any], conn: Any):
        return cls(id=d["id"], image=d.get("image", ""), snapshot=d.get("snapshot", ""), size=d.get("size", 0),
                   cpus=d.get("cpus", 0), memory_mb=d.get("memory_mb", 0), network=d.get("network", False),
                   created_at=_time(d.get("created_at")), ready=d.get("ready", 0),
                   last_error=d.get("last_error", ""), _conn=conn)


# ---- requests ----

def _snapshot_id(snapshot: Any) -> str:
    return snapshot.id if isinstance(snapshot, SnapshotFields) else snapshot


def create_sandbox(*, image=None, snapshot=None, gpu=0, cpus=None, memory_mb=None, timeout=None, env=None,
                   metadata=None, network=True, suspend_after=None, volumes=None, placement=None) -> Request:
    body: Dict[str, Any] = {}
    if image:
        body["image"] = image
    if snapshot:
        body["snapshot"] = _snapshot_id(snapshot)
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
    return Request("POST", "/v1/sandboxes", json_body=body)


def get_sandbox(sandbox_id: str) -> Request:
    return Request("GET", sandbox_path(sandbox_id))


LIST_SANDBOXES = Request("GET", "/v1/sandboxes")
LIST_SNAPSHOTS = Request("GET", "/v1/snapshots")
LIST_VOLUMES = Request("GET", "/v1/volumes")
LIST_POOLS = Request("GET", "/v1/pools")
GPUS = Request("GET", "/v1/gpus")
INFO = Request("GET", "/v1/info")


def snapshot(sandbox_id: str, metadata: Optional[Mapping[str, str]]) -> Request:
    return Request("POST", sandbox_path(sandbox_id, "/snapshot"), json_body={"metadata": dict(metadata)} if metadata else {})


def fork(sandbox_id: str, count: int, gpu: Optional[int], timeout: Optional[float],
         metadata: Optional[Mapping[str, str]]) -> Request:
    body: Dict[str, Any] = {"count": count}
    if gpu is not None:
        body["gpu"] = int(gpu)
    if timeout is not None:
        body["timeout_seconds"] = timeout
    if metadata:
        body["metadata"] = dict(metadata)
    return Request("POST", sandbox_path(sandbox_id, "/fork"), json_body=body)


def forked(d: Mapping[str, Any]) -> List[SandboxInfo]:
    return [SandboxInfo._from(s) for s in d["sandboxes"]]


def reset(sandbox_id: str, snapshot: Any, env: Optional[Mapping[str, str]]) -> Request:
    body: Dict[str, Any] = {"snapshot": _snapshot_id(snapshot)}
    if env:
        body["env"] = dict(env)
    return Request("POST", sandbox_path(sandbox_id, "/reset"), json_body=body)


def pause(sandbox_id: str) -> Request:
    return Request("POST", sandbox_path(sandbox_id, "/pause"))


def resume(sandbox_id: str) -> Request:
    return Request("POST", sandbox_path(sandbox_id, "/resume"))


def set_timeout(sandbox_id: str, seconds: float) -> Request:
    return Request("POST", sandbox_path(sandbox_id, "/timeout"), json_body={"timeout_seconds": seconds})


def kill(sandbox_id: str) -> Request:
    return Request("DELETE", sandbox_path(sandbox_id))


def delete_snapshot(snapshot_id: str) -> Request:
    return Request("DELETE", "/v1/snapshots/" + snapshot_id)


def snapshot_list(d: Mapping[str, Any]) -> List[Mapping[str, Any]]:
    return d["snapshots"]


def create_volume(name: str, placement: Optional[Mapping[str, str]]) -> Request:
    body: Dict[str, Any] = {"name": name}
    if placement:
        body["placement"] = _placement(placement)
    return Request("POST", "/v1/volumes", json_body=body)


def volume_list(d: Mapping[str, Any]) -> List[Mapping[str, Any]]:
    return d["volumes"]


def delete_volume(name: str) -> Request:
    return Request("DELETE", "/v1/volumes/" + _quote(name))


def create_pool(*, image=None, size, snapshot=None, cpus=None, memory_mb=None, network=True,
                placement=None) -> Request:
    body: Dict[str, Any] = {"size": int(size)}
    if image:
        body["image"] = image
    if snapshot:
        body["snapshot"] = _snapshot_id(snapshot)
    if cpus:
        body["cpus"] = cpus
    if memory_mb:
        body["memory_mb"] = memory_mb
    if not network:
        body["network"] = False
    if placement:
        body["placement"] = _placement(placement)
    return Request("POST", "/v1/pools", json_body=body)


def pool_list(d: Mapping[str, Any]) -> List[Mapping[str, Any]]:
    return d["pools"]


def get_pool(pool_id: str) -> Request:
    return Request("GET", "/v1/pools/" + _quote(pool_id))


def resize_pool(pool_id: str, size: int) -> Request:
    return Request("PATCH", "/v1/pools/" + _quote(pool_id), json_body={"size": int(size)})


def delete_pool(pool_id: str) -> Request:
    return Request("DELETE", "/v1/pools/" + _quote(pool_id))


#: How long :meth:`Pool.wait` sleeps between two looks.
POOL_POLL = 0.05


def pool_done(pool: PoolFields, deadline: float, timeout: float) -> bool:
    """For :meth:`Pool.wait`: True when the pool is full; raises when waiting is useless or too long."""
    if pool.ready >= pool.size:
        return True
    if pool.last_error:
        raise BoxforkError("the pool's sandboxes cannot be started: " + pool.last_error)
    if time.monotonic() >= deadline:
        raise TimeoutError("pool %s has %d of %d sandboxes ready after %g seconds"
                           % (pool.id, pool.ready, pool.size, timeout))
    return False


# ---- commands ----

def exec_request(sandbox_id: str, cmd: Union[str, Sequence[str]], *, cwd: Optional[str],
                 env: Optional[Mapping[str, str]], timeout: Optional[float],
                 stdin: Union[None, str, bytes], stream: bool) -> Request:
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
    if stream:
        body["stream"] = True
    return Request("POST", sandbox_path(sandbox_id, "/exec"), json_body=body)


def command_result(d: Mapping[str, Any]) -> CommandResult:
    if d.get("error"):
        raise BoxforkError("the command could not be started: " + d["error"])
    return CommandResult(stdout=d["stdout"], stderr=d["stderr"], exit_code=d["exit_code"],
                         signal=d.get("signal", ""), timed_out=d.get("timed_out", False),
                         truncated=d.get("truncated", False))


def checked(result: CommandResult, check: bool) -> CommandResult:
    if check and not result.ok:
        raise CommandError(result)
    return result


STREAM_CUT = "the connection ended before the command did; whether it finished is not known"


class ExecStream:
    """Reads the events of a streamed command, one line of JSON at a time.

    :meth:`feed` returns the output to hand to a callback, as (callback,
    text), or the result once the command ended.
    """

    def __init__(self, on_stdout: Optional[Callable[[str], Any]], on_stderr: Optional[Callable[[str], Any]]):
        self._callbacks = {"stdout": on_stdout, "stderr": on_stderr}
        # What is kept for the result is bounded, as the daemon bounds it
        # when it is not streamed: a command that never stops printing must
        # not fill this process's memory.
        self._kept: Dict[str, List[bytes]] = {"stdout": [], "stderr": []}
        self._room = {"stdout": _KEEP, "stderr": _KEEP}
        self._truncated = False
        # Output is cut into pieces at arbitrary bytes; a character split
        # across two pieces must still come out whole.
        self._decoders = {"stdout": codecs.getincrementaldecoder("utf-8")("replace"),
                          "stderr": codecs.getincrementaldecoder("utf-8")("replace")}

    def feed(self, line: bytes) -> Union[None, CommandResult, Tuple[Callable[[str], Any], str]]:
        if not line.strip():
            return None
        ev = json.loads(line)
        kind = ev.get("type")
        if kind in ("stdout", "stderr"):
            data = base64.b64decode(ev.get("data") or "")
            if len(data) > self._room[kind]:
                self._truncated = True
            if self._room[kind] > 0:
                self._kept[kind].append(data[:self._room[kind]])
                self._room[kind] -= len(self._kept[kind][-1])
            text = self._decoders[kind].decode(data)
            callback = self._callbacks[kind]
            return (callback, text) if callback and text else None
        if kind == "exit":
            if ev.get("error"):
                raise BoxforkError("the command could not be started: " + ev["error"])
            return CommandResult(stdout=b"".join(self._kept["stdout"]).decode("utf-8", "replace"),
                                 stderr=b"".join(self._kept["stderr"]).decode("utf-8", "replace"),
                                 exit_code=ev.get("exit_code", -1), signal=ev.get("signal", ""),
                                 timed_out=ev.get("timed_out", False), truncated=self._truncated)
        if kind == "error":
            if ev.get("code"):
                # The status said 200 before this happened; the code says what it was.
                raise from_response(200, ev["code"], ev.get("message") or "the command failed")
            raise BoxforkError(ev.get("message") or "the command failed")
        return None


# ---- a long task in steps ----

#: The command that asks a sandbox whether it is still there.
PROBE = "true"

#: The metadata key that each snapshot of a :func:`boxfork.run_steps` task
#: carries. Its value is the id of that one task.
MARK = "boxfork.run_steps"


def steps_mark() -> Dict[str, str]:
    """The metadata for each snapshot of one task of steps.

    The daemon writes a snapshot down with its metadata before it asks the
    engine to save the files, and it finishes the save although its caller
    hung up. So a snapshot of an answer that never arrives carries the mark
    too, and the cleanup of the task finds it without its id.
    """
    return {MARK: secrets.token_hex(8)}


def of_this_task(snapshots: Iterable[Any], mark: Mapping[str, str]) -> List[Any]:
    """The snapshots that carry the mark of one task. Each other snapshot
    belongs to somebody else, the caller's own included."""
    return [snap for snap in snapshots if snap.metadata.get(MARK) == mark[MARK]]


def unreachable(answer: Mapping[str, Any]) -> Tuple[str, ...]:
    """The clusters that did not answer a list, which a control service in
    front of several clusters names in that answer. A single daemon names
    none. A list that names one of them is not a complete list."""
    return tuple(answer.get("unreachable") or ())


def list_not_complete(clusters: Sequence[str]) -> BoxforkError:
    """Why a cleanup cannot say that nothing of its task is left.

    A snapshot of the task can be on a cluster that did not answer the list,
    and the cleanup has no id for it. The mark is how a caller finds it when
    the cluster is back.
    """
    return BoxforkError("the list of the snapshots left out the cluster %s, which did not answer; "
                        "a snapshot of this task can still be there" % ", ".join(clusters))


@dataclass(frozen=True)
class StepsResult:
    """What a :func:`boxfork.run_steps` task did."""
    #: The result of each step, in the sequence of the steps. For a step that
    #: ran two times it is the result of the run that completed.
    results: Tuple[CommandResult, ...]
    #: How many new sandboxes the helper started after an end of a sandbox.
    restarts: int


def sandbox_ended(e: BoxforkError) -> Optional[bool]:
    """Whether an error of a step is the end of its sandbox: True it is,
    False it is not, and None the sandbox itself must answer.

    A 404 is the one answer that says the sandbox is gone. A daemon that
    cannot be reached says nothing about the sandbox. `gpu_check_failed` says
    the sandbox is still there, so it is not an end. Each other error can come
    from the command or from an end of the sandbox, and only the sandbox tells
    the two apart.
    """
    if isinstance(e, NotFound):
        return True
    if isinstance(e, DaemonUnreachable):
        return False
    if isinstance(e, GPUCheckFailed):
        return False
    return None


def probe_ended(e: Optional[BoxforkError]) -> bool:
    """Whether the answer to the probe says that the sandbox is gone. ``e`` is
    the error of the probe, or None when the sandbox ran it.

    A sandbox that is gone gives one of two answers: a 404, or 500 `internal`
    while the daemon still has a record of a container that stopped. A 502
    `gpu_check_failed` leaves the sandbox in place (suspended on a failed
    wake), so it is not an end either. Each other answer is about something
    else, such as the key, a sandbox that somebody paused, or the request. A
    new sandbox does not help with those, so the error of the step goes to the
    caller.

    A control service in front of several clusters answers 502 or 503
    `cluster_unavailable` when it cannot reach the cluster of the sandbox.
    That says as little about the sandbox as no answer at all, so the code and
    not the status tells the two apart.
    """
    if e is None or isinstance(e, DaemonUnreachable):
        return False
    if isinstance(e, GPUCheckFailed):
        return False
    return isinstance(e, NotFound) or (isinstance(e, APIError) and e.code == "internal")


def task_options(options: Mapping[str, Any]) -> Dict[str, Any]:
    """The options of a task, with each one read one time.

    ``volumes`` takes any iterable, and a generator can be read one time. Each
    sandbox of a task gets these options, so a sandbox after the first one
    would get no volume.
    """
    out = dict(options)
    if out.get("volumes") is not None:
        out["volumes"] = list(out["volumes"])
    return out


def restart_options(options: Mapping[str, Any], snapshot: Any) -> Dict[str, Any]:
    """The options for the next sandbox of a task: the files of the snapshot,
    or the image again while there is no snapshot. The daemon refuses an image
    and a snapshot together."""
    out = dict(options)
    if snapshot is not None:
        out.pop("image", None)
        out["snapshot"] = snapshot
    return out


class StepPlan:
    """Which step of a task is next, and what an error of a step means.

    It holds the policy of :func:`boxfork.run_steps` and does no input or
    output, so the sync client and the async client share it.
    """

    def __init__(self, steps: Any, max_restarts: int):
        if isinstance(steps, str):
            raise ValueError("steps is a list of commands, and not one string")
        self.steps: List[Any] = list(steps)
        if not self.steps:
            raise ValueError("give at least one step")
        if max_restarts < 0:
            raise ValueError("max_restarts is 0 or more")
        self.max_restarts = max_restarts
        self.results: List[CommandResult] = []
        #: The result of the step that ran, until the files of that step are
        #: saved. The step is not done while this holds it: the sandbox can
        #: end during the save, and the files of the step go with it.
        self.ran: Optional[CommandResult] = None
        #: How many new sandboxes the task started.
        self.restarts = 0

    @property
    def done(self) -> bool:
        return len(self.results) == len(self.steps)

    @property
    def command(self) -> Any:
        """The command of the step that is next."""
        return self.steps[len(self.results)]

    def step_done(self, result: CommandResult) -> bool:
        """Record a step that ran, which :meth:`step_saved` makes final.

        It raises :class:`StepFailed` when the step failed for a reason of its
        own. It gives True when the files of the sandbox must be saved, which
        is after each step but the last one: nothing needs the files after the
        last step.
        """
        if not result.ok:
            raise StepFailed(len(self.results) + 1, self.command, result, tuple(self.results))
        self.ran = result
        return len(self.results) + 1 < len(self.steps)

    def step_saved(self) -> None:
        """The files of the step that ran are safe, so the step is done."""
        self.results.append(self.ran)
        self.ran = None

    def restarting(self, error: BoxforkError) -> None:
        """Count one new sandbox for the step that is next. It raises
        :class:`TooManyRestarts` at the limit of ``max_restarts``.

        A step that ran but whose files are not saved is not done. So it is
        the step that is next, and it runs again in the new sandbox.
        """
        if self.restarts >= self.max_restarts:
            raise TooManyRestarts(len(self.results) + 1, self.command, self.restarts, error,
                                  tuple(self.results))
        self.restarts += 1
        self.ran = None

    def result(self) -> StepsResult:
        return StepsResult(results=tuple(self.results), restarts=self.restarts)


# ---- files ----

def files_path(sandbox_id: str, rest: str = "") -> str:
    return sandbox_path(sandbox_id, "/files" + rest)


def read_file(sandbox_id: str, path: str) -> Request:
    return Request("GET", files_path(sandbox_id), {"path": path})


def write_file(sandbox_id: str, path: str, *, executable: bool = False, mode: Optional[int] = None) -> Request:
    query = {"path": path}
    if mode is None and executable:
        mode = 0o755
    if mode is not None:
        query["mode"] = format(mode, "o")
    return Request("PUT", files_path(sandbox_id), query)


def written(raw: bytes) -> int:
    return json.loads(raw)["size"]


def list_dir(sandbox_id: str, path: str) -> Request:
    return Request("GET", files_path(sandbox_id, "/list"), {"path": path})


def entries(d: Mapping[str, Any]) -> List[Entry]:
    return [Entry._from(e) for e in d["entries"]]


def stat(sandbox_id: str, path: str) -> Request:
    return Request("GET", files_path(sandbox_id, "/stat"), {"path": path})


def remove(sandbox_id: str, path: str) -> Request:
    return Request("DELETE", files_path(sandbox_id), {"path": path})


def make_dir(sandbox_id: str, path: str) -> Request:
    return Request("POST", files_path(sandbox_id, "/mkdir"), json_body={"path": path})


def rename(sandbox_id: str, old_path: str, new_path: str) -> Request:
    return Request("POST", files_path(sandbox_id, "/rename"), json_body={"from": old_path, "to": new_path})


def is_no_such_file(e: APIError) -> bool:
    # Only "no such file" means it does not exist. A missing sandbox, or
    # anything else that was not found, is an error.
    return e.code == "not_found"


def cut_short(path: str, why: Any) -> BoxforkError:
    return BoxforkError(f"the download of {path} was cut short ({why})")


def check_length(path: str, got: int, want: Optional[str]) -> None:
    if want is not None and got != int(want):
        raise BoxforkError(f"the download of {path} was cut short: {got} of {want} bytes arrived")


class Download:
    """The local side of a download: a hidden file next to the target,
    renamed over it only when every byte arrived.

    Used as a ``with`` block; if the block fails, nothing is left."""

    def __init__(self, path: str, local_path: str, headers: Mapping[str, str]):
        self.path, self.local_path = path, local_path
        self.want = headers.get("Content-Length")
        try:
            mode = int(headers.get("X-Boxfork-Mode") or "", 8) & 0o777
        except ValueError:
            mode = 0
        folder = os.path.dirname(os.path.abspath(local_path))
        self._tmp = os.path.join(folder, ".boxfork-download-" + secrets.token_hex(8))
        # Created with the mode it is to have: the system takes the umask off.
        self._file = os.fdopen(os.open(self._tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode or 0o666), "wb")
        self.size = 0

    def write(self, chunk: bytes) -> None:
        self._file.write(chunk)
        self.size += len(chunk)

    def __enter__(self) -> "Download":
        return self

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        self._file.close()
        if exc_type is None:
            try:
                check_length(self.path, self.size, self.want)
                os.replace(self._tmp, self.local_path)
                return
            except BaseException:
                self._discard()
                raise
        self._discard()

    def _discard(self) -> None:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(self._tmp)


def upload(sandbox_id: str, local_path: str, path: str) -> Tuple[Request, int]:
    """The request of an upload, which keeps the file's permissions, and the file's size."""
    st = os.stat(local_path)
    return Request("PUT", files_path(sandbox_id), {"path": path, "mode": format(st.st_mode & 0o777, "o")}), st.st_size


def upload_body(f: BinaryIO, size: int, local_path: str) -> Iterator[bytes]:
    """The bytes of an upload: exactly ``size``, the Content-Length sent.

    A file that is no longer that size fails the upload before its last
    piece is sent. The daemon then never has the whole body, and keeps no
    part of the file; the connection is closed, not used again.
    """
    held, left = b"", size
    while left:
        piece = f.read(min(_PIECE, left))
        if not piece:
            raise BoxforkError(f"{local_path} changed size during the upload: it had {size} bytes, now it has fewer")
        left -= len(piece)
        if held:
            yield held
        held = piece
    if f.read(1):
        raise BoxforkError(f"{local_path} changed size during the upload: it had {size} bytes, now it has more")
    if held:
        yield held


# ---- ports ----

# A port bridge is an open connection to a port of a sandbox. The daemon
# answers 101 and the connection then carries the bytes of that port in both
# directions, with nothing of the bridge itself in them. The two clients
# read and write that connection in their own way, and everything that is
# not input or output is here.

#: What the connection of a port bridge becomes.
PORT_UPGRADE = "boxfork-port"

#: The bytes of a port that a forward carries at one time.
PORT_PIECE = 1 << 16

#: The most of the head of an answer that a client reads.
MAX_HEAD = 16 << 10

#: How long a forward reads away what a local client still sends, once the
#: program in the sandbox closed its side. A close while input is unread is
#: a reset on the other side, and a reset drops the last of the answer.
FORWARD_LINGER = 10.0

#: How long close() of a bridge of the async client waits for the close to be
#: done. The close sends what asyncio still holds and then says the goodbye
#: of TLS, which waits for the daemon's own; the daemon sends that when the
#: program in the sandbox closes its side. So a program that holds its side
#: open is what reaches this bound, and asyncio finishes the close in the
#: background after it.
CLOSE_LINGER = 2.0


#: What a client knows of a bridge that did not end on its own. The daemon
#: resets the connection for that, which is the one thing it can say in a
#: stream of raw bytes, and a client must not read a part of an answer as
#: the whole of it.
BRIDGE_CUT = ("the connection to the port of the sandbox ended before the program in the sandbox closed its side, "
              "so what was read is not a whole answer: the sandbox was killed or reset, it reached its timeout, "
              "or the daemon stopped")


#: What a bridge that did not end on its own looks like to a client.
#:
#: A reset of the connection is one: that is what the daemon sends. Over
#: HTTPS an end of the TLS stream with no goodbye of TLS in it is one as
#: well. The daemon writes that goodbye for an ordinary end and never for a
#: reset, so a TLS stream that ends without one did not end on its own.
#: Both are in the list because a system does not report a reset under TLS
#: the same way on every version of Python: 3.10, 3.11 and 3.12 give the
#: end of the TLS stream where 3.9, 3.13 and later give the reset.
BRIDGE_CUT_ERRORS = (ConnectionResetError, ssl.SSLEOFError)


def bridge_cut(why: BaseException) -> BridgeCut:
    return BridgeCut(f"{BRIDGE_CUT} ({why})")


def reset_on_close(sock: socket.socket) -> None:
    """Make the next close of this socket a reset of the connection.

    A forward passes a bridge that the sandbox ended on to its local client
    this way: a reset is the one thing a raw byte stream says that an end of
    the stream does not.
    """
    with contextlib.suppress(OSError):
        # SO_LINGER, on and with no time: the close sends a reset and drops
        # what is still to send.
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))


def check_port(port: Any, what: str = "the port of the sandbox", least: int = 1) -> int:
    """The port, or an error that says what a port is. ``least`` is 0 for a
    local port, where zero asks for a free one."""
    if isinstance(port, bool) or not isinstance(port, int) or not least <= port <= 65535:
        free = ", or 0 for a free port" if least == 0 else ""
        raise BoxforkError(f"{what} is {port!r}; it is a whole number from 1 to 65535{free}")
    return port


def port_path(sandbox_id: str, port: int) -> str:
    """The route of a port of a sandbox."""
    return sandbox_path(sandbox_id, "/ports/" + str(check_port(port)))


def upgrade_head(target: str, host_header: str, api_key: str) -> bytes:
    """The request that opens a port bridge, as the bytes to send."""
    return (f"POST {target} HTTP/1.1\r\n"
            f"Host: {host_header}\r\n"
            f"Authorization: Bearer {api_key}\r\n"
            f"User-Agent: boxfork-python\r\n"
            "Connection: Upgrade\r\n"
            f"Upgrade: {PORT_UPGRADE}\r\n"
            "Content-Length: 0\r\n\r\n").encode("latin-1")


def head_read(raw: bytes) -> bool:
    """Whether the head of the answer is complete. A client reads the head
    one byte at a time, so that it reads nothing of the stream that follows
    it: a connection keeps no bytes that were read too soon."""
    if len(raw) > MAX_HEAD:
        raise BoxforkError(f"the daemon sent more than {MAX_HEAD} bytes of headers and no end of them")
    return raw.endswith(b"\r\n\r\n") or raw.endswith(b"\n\n")


def parse_head(url: str, raw: bytes) -> Tuple[int, str, Dict[str, str], Optional[int]]:
    """The status, the reason, the headers and the Content-Length of an
    answer. The names of the headers come back in lower case."""
    lines = raw.decode("latin-1").replace("\r\n", "\n").strip("\n").split("\n")
    parts = lines[0].split(None, 2)
    if len(parts) < 2 or not parts[0].startswith("HTTP/") or not parts[1].isdigit():
        raise not_the_daemon(url, repr(lines[0][:80]))
    headers: Dict[str, str] = {}
    for line in lines[1:]:
        name, _, value = line.partition(":")
        headers[name.strip().lower()] = value.strip()
    return int(parts[1]), parts[2] if len(parts) > 2 else "", headers, content_length(url, headers.get("content-length"))


def port_opened(url: str, status: int, reason: str, headers: Mapping[str, str], body: bytes) -> None:
    """Checks the answer of the upgrade, and raises for anything that is
    not an open bridge.

    The daemon answers before it hands the connection over, so a port that
    nothing listens on is an error of the API here, with its code, and never
    a connection that answers nothing.
    """
    if status in REDIRECTS:
        raise redirect_refused(status, url, headers.get("location", ""))
    if status != 101:
        raise api_error(status, reason, body)
    if headers.get("upgrade", "").lower() != PORT_UPGRADE:
        raise not_the_daemon(url, f"it answered 101 and upgraded to {headers.get('upgrade', '')!r}")


def ports_need_no_proxy(url: str) -> None:
    """A port bridge goes to the daemon itself. An HTTP proxy named for
    that address is refused here, with what to do: the bridge is one
    connection that lasts, and a proxy for it is not proven."""
    if is_local(url) or urllib.request.proxy_bypass(urllib.parse.urlsplit(url).netloc):
        return
    scheme = urllib.parse.urlsplit(url).scheme
    proxy = urllib.request.getproxies().get(scheme, "")
    if proxy:
        raise BoxforkError(
            f"a connection to a port of a sandbox does not go through the HTTP proxy for {scheme} that this machine "
            f"names ({proxy}); open the bridge from a machine that reaches {url} without a proxy, or add that address "
            "to the no_proxy variable of the environment")


class PortForwardFields:
    """What a forward of a port is, for the sync and the async client.

    A forward listens on a port of this machine and gives each connection
    it takes to a port inside a sandbox.
    """

    #: The sandbox whose port this reaches.
    sandbox_id: str
    #: The port inside the sandbox.
    port: int
    #: The local address and the local port that the listener took.
    host: str
    local_port: int

    #: The failure of the last local connection, or None: one that could
    #: not be given a bridge, and one whose bridge the sandbox ended. A
    #: listener cannot raise into the caller, so the local connection is
    #: closed or reset and the reason is kept here. A connection that gets
    #: its bridge clears it, so a failure that is over does not read as one
    #: that is now.
    _last_error: Optional[BaseException] = None

    @property
    def last_error(self) -> Optional[BaseException]:
        """Why the last local connection failed; None when the last one did
        not fail.

        It holds the failure of a connection that got no bridge, and
        :class:`~boxfork.BridgeCut` for a connection whose bridge the
        sandbox ended. A connection that gets its bridge clears it.
        """
        return self._last_error

    @property
    def address(self) -> Tuple[str, int]:
        """The local address, as (host, port)."""
        return (self.host, self.local_port)

    @property
    def url(self) -> str:
        """The local address as an HTTP address, for a client that takes one."""
        host = f"[{self.host}]" if ":" in self.host else self.host
        return f"http://{host}:{self.local_port}"

    def __repr__(self) -> str:
        return f"{type(self).__name__}({self.url} -> port {self.port} of {self.sandbox_id})"

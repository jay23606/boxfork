"""Give any model the sandbox tools.

The tools are plain JSON Schema, so they fit whichever API a model is served
through. A :class:`Toolkit` hands them over in the shape that API expects and
carries out the calls the model makes::

    kit = Toolkit()
    reply = client.chat.completions.create(model=..., messages=messages, tools=kit.tools())
    for call in reply.choices[0].message.tool_calls or []:
        messages.append(kit.run_tool_call(call).as_openai_message())

Nothing here talks to a model or knows about one.
"""

from __future__ import annotations

import contextlib
import json
import re
import threading
import urllib.parse
from dataclasses import dataclass
from typing import Any, Dict, Iterator, List, Mapping, Optional, Set

from ._http import Connection, sandbox_path
from .errors import AgentboxError, APIError, NotFound

#: The shapes tool definitions can be handed over in.
FORMATS = ("openai", "openai-responses", "anthropic", "gemini", "raw")


@dataclass(frozen=True)
class ToolResult:
    """The outcome of a tool call."""
    #: The outcome, written for the model to read. Hand this back to it.
    text: str
    #: The same outcome as values, for a program.
    data: Any = None
    #: True when the call did not do what was asked. The text says why.
    is_error: bool = False
    #: The kind of failure, such as "sandbox_not_found"; "" if it worked.
    code: str = ""
    #: The id the model gave the call, if it gave one.
    call_id: str = ""

    def as_openai_message(self) -> Dict[str, Any]:
        """The result as a ``tool`` message for a Chat Completions conversation."""
        return {"role": "tool", "tool_call_id": self.call_id, "content": self.text}

    def as_anthropic_block(self) -> Dict[str, Any]:
        """The result as a ``tool_result`` block for a Messages conversation."""
        return {"type": "tool_result", "tool_use_id": self.call_id, "content": self.text, "is_error": self.is_error}


def _strip(schema: Any, keys: Set[str]) -> Any:
    if isinstance(schema, dict):
        return {k: _strip(v, keys) for k, v in schema.items() if k not in keys}
    if isinstance(schema, list):
        return [_strip(v, keys) for v in schema]
    return schema


def _get(obj: Any, key: str) -> Any:
    return obj.get(key) if isinstance(obj, Mapping) else getattr(obj, key, None)


_FENCE = re.compile(r"^```[ \t]*([A-Za-z0-9_+-]*)[^\n]*\n(.*?)^```[ \t]*$", re.S | re.M)
# How a block of each language is run: file name, command.
_RUNNERS = {
    "python": ("snippet.py", "python3 {}"), "py": ("snippet.py", "python3 {}"), "python3": ("snippet.py", "python3 {}"),
    "bash": ("snippet.sh", "bash {}"), "sh": ("snippet.sh", "sh {}"), "shell": ("snippet.sh", "sh {}"),
    "javascript": ("snippet.js", "node {}"), "js": ("snippet.js", "node {}"),
}


class Toolkit:
    """One agent's use of the sandbox tools, from start to :meth:`close`.

    The toolkit gives the model a sandbox of its own the first time a tool
    needs one, so ``sandbox_exec`` works with no setup. It keeps the
    sandboxes the model starts alive while they are used, caps how many it
    may have, and removes them all on :meth:`close` (or at the end of a
    ``with`` block) unless ``keep`` is set.

    ``image`` and ``gpu`` describe the toolkit's own sandbox. ``idle_timeout``
    (seconds) is how long a sandbox it started lives without being used; a
    command still running in one counts as use. A toolkit may be used from
    several threads at once. Once closed it carries out no more calls.
    """

    def __init__(self, *, url: Optional[str] = None, api_key: Optional[str] = None,
                 image: Optional[str] = None, gpu: int = 0, idle_timeout: float = 1800,
                 max_sandboxes: int = 16, keep: bool = False):
        if idle_timeout <= 0:
            raise AgentboxError("idle_timeout must be more than zero")
        if gpu < 0:
            raise AgentboxError("gpu cannot be negative")
        self._conn = Connection(url, api_key)
        self.image, self.gpu = image, gpu
        self.idle_timeout, self.max_sandboxes, self.keep = idle_timeout, max_sandboxes, keep
        self._raw: Optional[List[Dict[str, Any]]] = None
        self._lock = threading.Lock()       # guards the fields below
        self._own_lock = threading.Lock()   # held while the own sandbox is started
        self._own = ""
        # Sandboxes this toolkit started and has not removed. The value is
        # whether it looks after their lifetime: true unless the model chose
        # a timeout itself.
        self._started: Dict[str, bool] = {}
        # How many more sandboxes the calls under way may start. They count
        # towards the cap from the moment a call is let through.
        self._reserved = 0
        # By sandbox, the calls under way that can take long.
        self._long: Dict[str, int] = {}
        self._closed = False

    # ---- definitions ----

    def _definitions(self) -> List[Dict[str, Any]]:
        if self._raw is None:
            self._raw = self._conn.call("GET", "/v1/tools")["tools"]
        return self._raw

    def tools(self, format: str = "openai") -> List[Dict[str, Any]]:
        """The tool definitions, in the shape a model API expects.

        ``"openai"``
            Chat Completions function tools. Most providers and local servers
            that say they are OpenAI-compatible take this shape.
        ``"openai-responses"``
            The flatter shape of the Responses API.
        ``"anthropic"``
            The Messages API.
        ``"gemini"``
            Function declarations, for the ``function_declarations`` list of a tool.
        ``"raw"``
            As the daemon gives them: name, title, description, input_schema.
        """
        defs = self._definitions()
        if format == "raw":
            return [dict(d) for d in defs]
        if format == "openai":
            return [{"type": "function", "function": {"name": d["name"], "description": d["description"],
                                                      "parameters": d["input_schema"]}} for d in defs]
        if format == "openai-responses":
            return [{"type": "function", "name": d["name"], "description": d["description"],
                     "parameters": d["input_schema"]} for d in defs]
        if format == "anthropic":
            return [{"name": d["name"], "description": d["description"], "input_schema": d["input_schema"]}
                    for d in defs]
        if format == "gemini":
            # Its schema dialect is a subset that has no additionalProperties.
            return [{"name": d["name"], "description": d["description"],
                     "parameters": _strip(d["input_schema"], {"additionalProperties"})} for d in defs]
        raise AgentboxError(f"unknown format {format!r}; use one of {', '.join(FORMATS)}")

    # ---- session rules ----

    def _session_tools(self) -> Set[str]:
        return {d["name"] for d in self._definitions() if d.get("session_sandbox")}

    def _closed_result(self) -> "ToolResult":
        return ToolResult(text="This toolkit has been closed and carries out no more calls. Make a new Toolkit.",
                          is_error=True, code="closed")

    def _room(self, want: int) -> Optional[ToolResult]:
        """Set space aside for ``want`` more sandboxes, or refuse a call that
        would take the toolkit over its cap. :meth:`_track` gives it back."""
        with self._lock:
            if self._closed:
                return self._closed_result()
            have = len(self._started) + self._reserved
            if self.max_sandboxes <= 0 or have + want <= self.max_sandboxes:
                self._reserved += want
                return None
            starting = f", counting {self._reserved} being started now" if self._reserved else ""
        return ToolResult(
            text=f"This session may have at most {self.max_sandboxes} sandboxes at once and has {have}{starting}. "
                 "Remove one with sandbox_kill first; sandbox_list shows them.",
            is_error=True, code="limit_reached")

    def _track(self, created: List[str], removed: List[str], looked_after: bool, reserved: int = 0) -> List[str]:
        """Record what a call started and removed, and give back the space
        set aside for it.

        A sandbox started by a call that was still under way when the toolkit
        was closed is removed here, as close() could not know of it. Those
        are returned.
        """
        with self._lock:
            self._reserved -= reserved
            late = list(created) if self._closed and not self.keep else []
            if not late:
                for sid in created:
                    self._started[sid] = looked_after
            for sid in removed:
                self._started.pop(sid, None)
                if self._own == sid:
                    self._own = ""
        for sid in late:
            try:
                self._conn.call("DELETE", sandbox_path(sid))
            except NotFound:
                pass
            except AgentboxError:
                with self._lock:
                    self._started[sid] = looked_after  # listed, so that close() can be called again
        return late

    def _call(self, name: str, arguments: Mapping[str, Any]) -> Dict[str, Any]:
        return self._conn.call("POST", "/v1/tools/" + urllib.parse.quote(name, safe=""), json_body=dict(arguments))

    def _longest(self, name: Optional[str] = None) -> float:
        """The longest a call of the named tool can take, in seconds; of any tool with no name."""
        return max((float(d.get("longest_seconds") or 0) for d in self._definitions()
                    if name is None or d["name"] == name), default=0)

    @contextlib.contextmanager
    def _held(self, name: str, sandbox_id: Any) -> Iterator[None]:
        """Keep the sandbox a call runs in for as long as the call can take.

        A sandbox's expiry is otherwise only pushed back when a call returns,
        so a command longer than what was left would lose its sandbox half-way.
        """
        if not isinstance(sandbox_id, str) or not sandbox_id or self._longest(name) <= 0:
            yield
            return
        with self._lock:
            self._long[sandbox_id] = self._long.get(sandbox_id, 0) + 1
        self._touch(sandbox_id)
        try:
            yield
        finally:
            with self._lock:
                left = self._long.get(sandbox_id, 0) - 1
                if left > 0:
                    self._long[sandbox_id] = left
                else:
                    self._long.pop(sandbox_id, None)

    def _own_sandbox(self):
        """Returns (id, is_new, failure)."""
        with self._own_lock:
            with self._lock:
                own = self._own
            if own:
                return own, False, None
            full = self._room(1)
            if full:
                return "", False, full
            reserved = 1
            try:
                args: Dict[str, Any] = {"timeout_seconds": self.idle_timeout}
                if self.image:
                    args["image"] = self.image
                if self.gpu:
                    args["gpu"] = self.gpu
                res = self._call("sandbox_create", args)
                created = res.get("created") or []
                ok = not res.get("is_error") and len(created) == 1
                late, reserved = self._track(created, [], True, reserved), 0
                if late:
                    return "", False, self._closed_result()
                if not ok:
                    return "", False, ToolResult(
                        text="A sandbox for this session could not be started. " + res.get("text", ""),
                        is_error=True, code=res.get("code") or "failed")
                with self._lock:
                    self._own = created[0]
                return created[0], True, None
            finally:
                if reserved:
                    self._track([], [], False, reserved)

    def run_tool(self, name: str, arguments: Any = None, *, call_id: str = "") -> ToolResult:
        """Carry out one tool call and return what to hand back to the model.

        ``arguments`` is the call's arguments as a dict, or as the JSON text
        models produce. A call that fails does not raise: the result says
        what went wrong in words the model can act on, with ``is_error`` set.
        """
        try:
            names = [d["name"] for d in self._definitions()]
            if not isinstance(name, str) or name not in names:
                # Said here: a name is part of an address, and one that is
                # not a tool's is not sent anywhere.
                return ToolResult(text=f"There is no tool named {name!r}. The tools are: {', '.join(names)}.",
                                  is_error=True, code="unknown_tool", call_id=call_id)
            res = self._run(name, arguments, call_id)
            return res if res.call_id == call_id else ToolResult(res.text, res.data, res.is_error, res.code, call_id)
        except APIError as e:
            return ToolResult(text=f"The agentbox daemon refused the call: {e.message}",
                              is_error=True, code=e.code, call_id=call_id)
        except AgentboxError as e:
            return ToolResult(text=str(e), is_error=True, code="unreachable", call_id=call_id)

    def _run(self, name: str, arguments: Any, call_id: str) -> ToolResult:
        if arguments is None or arguments == "":
            arguments = {}
        if isinstance(arguments, (str, bytes)):
            try:
                arguments = json.loads(arguments)
            except ValueError as e:
                return ToolResult(text=f"Invalid arguments: they are not valid JSON ({e}).",
                                  is_error=True, code="invalid_request", call_id=call_id)
        if not isinstance(arguments, Mapping):
            return ToolResult(text="Invalid arguments: they must be a JSON object.",
                              is_error=True, code="invalid_request", call_id=call_id)
        args = dict(arguments)
        with self._lock:
            if self._closed:
                return self._closed_result()

        note = ""
        # Left out, null or empty, the toolkit's own sandbox is meant. A
        # sandbox_id of any other kind is the daemon's to refuse.
        own = name in self._session_tools() and args.get("sandbox_id") in (None, "")
        if own:
            sid, is_new, failure = self._own_sandbox()
            if failure:
                return failure
            args["sandbox_id"] = sid
            if is_new:
                note = f"Sandbox {sid} was started for this session and is used whenever sandbox_id is left out."

        # A sandbox the model starts without choosing a timeout is looked
        # after by the toolkit: it lives while it is used.
        looked_after, reserved = False, 0
        if name in ("sandbox_create", "sandbox_fork"):
            want = 1
            count = args.get("count")
            # Counted as the daemon reads it: any other spelling of count, or
            # a count that is not a whole number, is refused there.
            if name == "sandbox_fork" and isinstance(count, int) and not isinstance(count, bool) and count > 1:
                want = count
            full = self._room(want)
            if full:
                return full
            reserved = want
            if "timeout_seconds" not in args:
                args["timeout_seconds"], looked_after = self.idle_timeout, True

        try:
            with self._held(name, args.get("sandbox_id")):
                res = self._call(name, args)
            if own and res.get("code") == "sandbox_not_found":
                # The toolkit's sandbox expired or was removed behind its back.
                # The call did nothing, so it is safe to make again in a new one.
                gone = args["sandbox_id"]
                self._track([], [gone], False)
                sid, _, failure = self._own_sandbox()
                if failure:
                    return failure
                args["sandbox_id"] = sid
                with self._held(name, sid):
                    res = self._call(name, args)
                note = (f"The session's sandbox {gone} no longer existed (it expired or was removed), so a new, "
                        f"empty one, {sid}, was started. Files from before are gone.")
            late, reserved = self._track(res.get("created") or [], res.get("removed") or [], looked_after, reserved), 0
        finally:
            if reserved:
                self._track([], [], False, reserved)
        if late:
            return ToolResult(text="The toolkit was closed while this call was under way, so what the call started "
                                   f"was removed again: {', '.join(late)}.", is_error=True, code="closed")
        self._touch(args.get("sandbox_id"))
        text = res.get("text", "")
        if note:
            text = note + "\n\n" + text
        return ToolResult(text=text, data=res.get("data"), is_error=bool(res.get("is_error")),
                          code=res.get("code", ""), call_id=call_id)

    def _touch(self, sandbox_id: Any) -> None:
        """Push back the expiry of a sandbox the toolkit looks after: to the
        idle time from now, and by as much more as a call can take for as
        long as one that can take long is under way in it."""
        if not isinstance(sandbox_id, str):
            return
        with self._lock:
            looked_after = self._started.get(sandbox_id, False)
            busy = self._long.get(sandbox_id, 0) > 0
        if looked_after:
            try:
                self._conn.call("POST", sandbox_path(sandbox_id, "/timeout"),
                                json_body={"timeout_seconds": self.idle_timeout + (self._longest() if busy else 0)})
            except AgentboxError:
                pass  # one that is gone is found out on its next use

    def run_tool_call(self, call: Any) -> ToolResult:
        """Carry out a tool call as a model API returned it.

        Takes the tool-call objects (or dicts) of the common APIs: Chat
        Completions (``call.function.name`` and ``.arguments``), Responses
        (``name``, ``arguments``, ``call_id``), Messages (``name``, ``input``,
        ``id``) and Gemini (``name``, ``args``). The result carries the
        call's id, for the message that hands it back.
        """
        call_id = _get(call, "call_id") or _get(call, "id") or ""
        function = _get(call, "function")
        if function is not None:
            name, arguments = _get(function, "name"), _get(function, "arguments")
        else:
            name = _get(call, "name")
            arguments = next((v for v in (_get(call, k) for k in ("input", "arguments", "args")) if v is not None), None)
        if not isinstance(name, str) or not name:
            return ToolResult(text="The tool call names no tool.", is_error=True, code="invalid_request",
                              call_id=str(call_id))
        if arguments is not None and not isinstance(arguments, (str, bytes, Mapping)):
            arguments = dict(arguments)  # a provider's own mapping type
        return self.run_tool(name, arguments, call_id=str(call_id))

    def run_code_blocks(self, text: str, *, timeout: float = 120, workdir: str = "/tmp") -> Optional[str]:
        """For a model without tool calling: run the code in its reply.

        Finds the fenced code blocks marked python, bash, sh or javascript in
        ``text``, runs each in turn in the toolkit's own sandbox, and returns
        their output as text to send back to the model. Returns None if the
        reply holds no such block. Blocks in other languages, or with no
        language, are left alone: they are usually output or examples. Each
        block is saved under ``workdir`` in the sandbox before it is run.
        """
        outputs = []
        for n, (lang, code) in enumerate(_FENCE.findall(text), 1):
            runner = _RUNNERS.get(lang.lower())
            if not runner or not code.strip():
                continue
            path = f"{workdir.rstrip('/')}/agentbox-block-{n}-{runner[0]}"
            written = self.run_tool("sandbox_write_file", {"path": path, "content": code})
            if written.is_error:
                outputs.append(f"[block {n}, {lang}] could not be run: {written.text}")
                continue
            ran = self.run_tool("sandbox_exec", {"command": runner[1].format(path), "timeout_seconds": timeout})
            outputs.append(f"[block {n}, {lang}]\n{ran.text}")
        return "\n\n".join(outputs) if outputs else None

    # ---- lifetime ----

    @property
    def sandboxes(self) -> List[str]:
        """The sandboxes this toolkit started and has not removed."""
        with self._lock:
            return list(self._started)

    def close(self) -> None:
        """Remove the sandboxes the toolkit started, unless it was told to keep them.

        From here on the toolkit carries out no more calls, and what a call
        still under way starts is removed as soon as that call returns.

        Every sandbox is tried. If some could not be removed, raises
        AgentboxError naming them; they stay in ``sandboxes``, so ``close()``
        can be called again, and otherwise they expire on their own.
        """
        with self._lock:
            self._closed = True
        if self.keep:
            return
        left: List[str] = []
        for sid in self.sandboxes:
            try:
                self._conn.call("DELETE", sandbox_path(sid))
            except NotFound:
                pass  # already gone, which is what was wanted
            except AgentboxError as e:
                left.append(f"{sid} ({e})")
                continue
            self._track([], [sid], False)
        if left:
            raise AgentboxError("these sandboxes could not be removed and are left to expire: " + "; ".join(left))

    def __enter__(self) -> "Toolkit":
        return self

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        try:
            self.close()
        except AgentboxError:
            if exc_type is None:
                raise
            # The error already on its way out of the block is the one to see.

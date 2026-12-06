"""Proves the MCP server end to end, as an agent uses it.

Starts "boxfork mcp" over stdio, as an MCP client does, and drives it with
scripted tool calls: it lists the tools, runs code in the session's own
sandbox, creates a sandbox, writes and reads a file, takes a snapshot,
resets to it, forks, kills, and hangs up. Each check reads what the agent
sees in the tool results, and the daemon's HTTP API makes sure of the state
from the outside: the sandboxes the tools name exist, and the ones the
session started are gone when it ends.

    BOXFORK_URL=http://127.0.0.1:7070 BOXFORK_API_KEY=abx_... python3 -I scripts/proof/mcp_e2e.py

BOXFORK names the boxfork command (default: boxfork). PROOF_DIR is the
directory in a sandbox for its files (default: /work). Prints PASS or FAIL
for each check; exits 1 if a check failed.
"""

import json
import os
import queue
import re
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

URL = os.environ["BOXFORK_URL"].rstrip("/")
KEY = os.environ["BOXFORK_API_KEY"]
# The directory in a sandbox the files go to. On boxfork-testserver, whose
# sandboxes are processes of this computer, give one under its directory.
W = os.environ.get("PROOF_DIR", "/work")
FAILS = []
TOOLS = {"sandbox_create", "sandbox_exec", "sandbox_read_file", "sandbox_write_file", "sandbox_snapshot",
         "sandbox_fork", "sandbox_reset", "sandbox_list", "sandbox_kill", "gpu_list"}


def check(name, ok, detail=""):
    print(("PASS  " if ok else "FAIL  ") + name + ("" if ok or not detail else ": " + str(detail)[:500]))
    if not ok:
        FAILS.append(name)
    return ok


def api(method, path):
    """The status and the JSON body of a call to the daemon's HTTP API."""
    req = urllib.request.Request(URL + path, method=method, headers={"Authorization": "Bearer " + KEY})
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            return r.status, json.loads(r.read() or b"null")
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read() or b"null")


def sandbox_ids():
    return {s["id"] for s in api("GET", "/v1/sandboxes")[1]["sandboxes"]}


class Client:
    """An MCP client over the stdio of a child process: one JSON-RPC message a line."""

    def __init__(self, argv):
        self.proc = subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=sys.stderr)
        self.lines = queue.Queue()
        self.next_id = 0
        threading.Thread(target=self._read, daemon=True).start()

    def _read(self):
        for line in self.proc.stdout:
            self.lines.put(line)
        self.lines.put(None)

    def send(self, msg):
        self.proc.stdin.write((json.dumps(msg) + "\n").encode())
        self.proc.stdin.flush()

    def request(self, method, params=None, timeout=180):
        self.next_id += 1
        msg = {"jsonrpc": "2.0", "id": self.next_id, "method": method}
        if params is not None:
            msg["params"] = params
        self.send(msg)
        deadline = time.monotonic() + timeout
        while True:
            line = self.lines.get(timeout=max(0.1, deadline - time.monotonic()))
            if line is None:
                raise RuntimeError("the MCP server closed its output")
            answer = json.loads(line)
            if answer.get("id") == self.next_id:
                return answer

    def tool(self, name, arguments):
        """The text and the isError of a tool call."""
        answer = self.request("tools/call", {"name": name, "arguments": arguments})
        if "error" in answer:
            return "JSON-RPC error: " + json.dumps(answer["error"]), True
        result = answer["result"]
        return "".join(c.get("text", "") for c in result["content"]), result.get("isError", False)

    def close(self, timeout=60):
        """Hangs up as an agent does: closes the server's input. Returns its exit code."""
        self.proc.stdin.close()
        return self.proc.wait(timeout=timeout)


def main():
    before = sandbox_ids()
    c = Client([os.environ.get("BOXFORK", "boxfork"), "mcp"])

    init = c.request("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                    "clientInfo": {"name": "boxfork-ci", "version": "1"}})
    check("initialize answers as the boxfork server", init.get("result", {}).get("serverInfo", {}).get("name") == "boxfork", init)
    c.send({"jsonrpc": "2.0", "method": "notifications/initialized"})

    listed = c.request("tools/list")
    names = {t["name"] for t in listed.get("result", {}).get("tools", [])}
    check("tools/list gives the ten sandbox tools", names == TOOLS, sorted(names))

    text, err = c.tool("sandbox_exec", {"command": "echo $((6 * 7)) && echo to-stderr >&2"})
    check("sandbox_exec runs code with no setup", not err and "exit code: 0" in text and "42" in text, text)
    check("sandbox_exec gives the stderr apart", "stderr:\nto-stderr" in text, text)
    own = sandbox_ids() - before
    check("the session started one sandbox of its own", len(own) == 1, own)

    text, err = c.tool("sandbox_exec", {"command": "exit 3"})
    check("sandbox_exec gives the exit code of a failed command", "exit code: 3" in text, text)

    text, err = c.tool("sandbox_create", {"timeout_seconds": 600})
    m = re.search(r"Created sandbox (\S+)", text)
    made = m.group(1) if m else ""
    check("sandbox_create gives an id", not err and made, text)
    check("the daemon has that sandbox", made in sandbox_ids(), made)

    text, err = c.tool("sandbox_write_file", {"sandbox_id": made, "path": W + "/a.txt", "content": "version one\n"})
    check("sandbox_write_file writes", not err and "Wrote 12 bytes" in text, text)
    text, err = c.tool("sandbox_read_file", {"sandbox_id": made, "path": W + "/a.txt"})
    check("sandbox_read_file reads it back", not err and text.startswith("version one"), text)

    text, err = c.tool("sandbox_snapshot", {"sandbox_id": made})
    m = re.search(r"as snapshot (\S+?)\.", text)
    snap = m.group(1) if m else ""
    check("sandbox_snapshot gives a snapshot id", not err and snap, text)
    check("the daemon has that snapshot", api("GET", "/v1/snapshots/" + snap)[0] == 200, snap)

    c.tool("sandbox_write_file", {"sandbox_id": made, "path": W + "/a.txt", "content": "version two\n"})
    c.tool("sandbox_write_file", {"sandbox_id": made, "path": W + "/later.txt", "content": "later\n"})
    text, err = c.tool("sandbox_reset", {"sandbox_id": made, "snapshot_id": snap})
    check("sandbox_reset answers", not err and "Reset " + made in text, text)
    text, _ = c.tool("sandbox_read_file", {"sandbox_id": made, "path": W + "/a.txt"})
    check("after the reset the file is as in the snapshot, under the same id", text.startswith("version one"), text)
    text, _ = c.tool("sandbox_exec", {"sandbox_id": made, "command": "test -e %s/later.txt; echo $?" % W})
    check("after the reset a file written later is gone", "stdout:\n1" in text, text)

    text, err = c.tool("sandbox_fork", {"sandbox_id": made, "count": 2, "timeout_seconds": 600})
    copies = re.findall(r"^(\S+)  image ", text, re.M)
    check("sandbox_fork gives two ids", not err and len(copies) == 2, text)
    for i, copy in enumerate(copies):
        text, _ = c.tool("sandbox_read_file", {"sandbox_id": copy, "path": W + "/a.txt"})
        check("copy %d has the files" % (i + 1), text.startswith("version one"), text)

    text, _ = c.tool("sandbox_list", {})
    check("sandbox_list lists the sandboxes", all(i in text for i in [made] + copies), text)

    text, err = c.tool("sandbox_kill", {"sandbox_id": made})
    check("sandbox_kill removes the sandbox", not err and "Removed sandbox " + made in text, text)
    status, body = api("GET", "/v1/sandboxes/" + made)
    check("the daemon says sandbox_not_found for it", status == 404 and body["error"]["code"] == "sandbox_not_found", body)

    text, err = c.tool("sandbox_exec", {"sandbox_id": made, "command": "true"})
    check("a tool call on a removed sandbox is an error the agent can read", err and "No sandbox has that id" in text, text)
    text, err = c.tool("gpu_list", {})
    check("gpu_list answers on a host with no GPU", not err and "no GPUs" in text, text)

    code = c.close()
    check("the server ends when the agent hangs up", code == 0, code)
    left = sandbox_ids() - before
    check("the sandboxes the session started are gone", not left, left)
    api("DELETE", "/v1/snapshots/" + snap)

    print("%d check(s) failed" % len(FAILS))
    return 1 if FAILS else 0


if __name__ == "__main__":
    sys.exit(main())

"""Proves the tool kit for any LLM (boxfork.Toolkit) end to end, with a
scripted model in place of a real one: no model API and no API key.

The agent loop is the one a user writes: it gives the model the tools,
carries out each tool call the model makes with the tool kit, and hands the
results back. The scripted model reads those results, as a real model does,
and decides from them. It uses the Chat Completions shape first, then the
Messages shape, then a reply with a code block and no tool call. The checks
read what the model was given back: output, files, snapshot ids and error
codes. The daemon's HTTP API then makes sure that the tool kit removed the
sandboxes it started.

    BOXFORK_URL=http://127.0.0.1:7070 BOXFORK_API_KEY=abx_... python3 -I scripts/proof/toolkit_e2e.py

PROOF_DIR is the directory in a sandbox for its files (default: /work).
Prints PASS or FAIL for each check; exits 1 if a check failed.
"""

import json
import os
import re
import sys
import urllib.request

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "sdk", "python", "src"))
from boxfork import Toolkit

URL = os.environ["BOXFORK_URL"].rstrip("/")
KEY = os.environ["BOXFORK_API_KEY"]
W = os.environ.get("PROOF_DIR", "/work")
FAILS = []

FIB = """n=$1; a=0; b=1; i=0
while [ $i -lt $n ]; do t=$((a + b)); a=$b; b=$t; i=$((i + 1)); done
echo "fib($n) = $a"
"""


def check(name, ok, detail=""):
    print(("PASS  " if ok else "FAIL  ") + name + ("" if ok or not detail else ": " + str(detail)[:500]))
    if not ok:
        FAILS.append(name)
    return ok


def sandbox_ids():
    req = urllib.request.Request(URL + "/v1/sandboxes", headers={"Authorization": "Bearer " + KEY})
    with urllib.request.urlopen(req, timeout=60) as r:
        return {s["id"] for s in json.loads(r.read())["sandboxes"]}


class ScriptedModel:
    """Stands in for a chat model that calls tools. Each turn looks at what
    the tools gave back, as a model would, and picks the next step."""

    def __init__(self):
        self.turn = 0

    def chat(self, messages, tools):
        """A Chat Completions assistant message, as a dict."""
        self.turn += 1
        names = {t["function"]["name"] for t in tools if t.get("type") == "function"}
        if "sandbox_exec" not in names or "sandbox_write_file" not in names:
            return {"role": "assistant", "content": "I was given no sandbox tools."}
        if self.turn == 1:
            return {"role": "assistant", "content": None, "tool_calls": [
                {"id": "call_1", "type": "function", "function": {
                    "name": "sandbox_write_file", "arguments": json.dumps({"path": W + "/fib.sh", "content": FIB})}},
                {"id": "call_2", "type": "function", "function": {
                    "name": "sandbox_exec", "arguments": json.dumps({"command": "sh %s/fib.sh 10" % W})}},
            ]}
        last = messages[-1]["content"]
        m = re.search(r"fib\(10\) = (\d+)", last)
        return {"role": "assistant", "content": "The answer is %s." % m.group(1) if m else "The code did not work: " + last}


def main():
    before = sandbox_ids()
    model = ScriptedModel()
    kit = Toolkit()

    # 1. Chat Completions: the loop a user writes.
    messages = [{"role": "user", "content": "What is the 10th Fibonacci number? Compute it."}]
    results = []
    for _ in range(5):
        reply = model.chat(messages, kit.tools("openai"))
        messages.append(reply)
        if not reply.get("tool_calls"):
            break
        for call in reply["tool_calls"]:
            result = kit.run_tool_call(call)
            results.append(result)
            messages.append(result.as_openai_message())
    check("the model got the tools in the Chat Completions shape", model.turn >= 2)
    check("each tool message carries the id of its call", [m.get("tool_call_id") for m in messages if m["role"] == "tool"] == ["call_1", "call_2"],
          messages)
    check("the file was written", results and not results[0].is_error, results[:1])
    check("the code ran in a sandbox and its output reached the model", len(results) > 1 and "fib(10) = 55" in results[1].text,
          results[1:2])
    check("the model's answer comes from that output", messages[-1]["content"] == "The answer is 55.", messages[-1])
    own = kit.sandboxes
    check("the tool kit started one sandbox of its own", len(own) == 1 and set(own) <= sandbox_ids(), own)

    # 2. Messages: tool_use blocks, snapshot and reset.
    tools = kit.tools("anthropic")
    check("the tools come in the Messages shape", all("input_schema" in t for t in tools) and len(tools) == 10, len(tools))
    snap_result = kit.run_tool_call({"type": "tool_use", "id": "toolu_1", "name": "sandbox_snapshot", "input": {}})
    block = snap_result.as_anthropic_block()
    check("a tool_result block carries the id of its tool_use", block["tool_use_id"] == "toolu_1" and not block["is_error"], block)
    m = re.search(r"as snapshot (\S+?)\.", snap_result.text)
    snap = m.group(1) if m else ""
    check("sandbox_snapshot gives a snapshot id", snap, snap_result.text)
    kit.run_tool_call({"type": "tool_use", "id": "toolu_2", "name": "sandbox_write_file",
                       "input": {"path": W + "/fib.sh", "content": "echo broken"}})
    reset = kit.run_tool_call({"type": "tool_use", "id": "toolu_3", "name": "sandbox_reset", "input": {"snapshot_id": snap}})
    check("sandbox_reset puts the sandbox back", not reset.is_error, reset.text)
    again = kit.run_tool_call({"type": "tool_use", "id": "toolu_4", "name": "sandbox_exec",
                               "input": {"command": "sh %s/fib.sh 12" % W}})
    check("after the reset the code is as in the snapshot", "fib(12) = 144" in again.text, again.text)
    check("the sandbox keeps its id through the reset", kit.sandboxes == own, kit.sandboxes)

    # 3. A model without tool calling: the code in its reply is run.
    out = kit.run_code_blocks("Let me check.\n```sh\necho from-a-code-block; uname -s\n```\n")
    check("a code block in a reply runs in the sandbox", out is not None and "from-a-code-block" in out and "Linux" in out, out)
    check("a reply with no code block runs nothing", kit.run_code_blocks("Just words.") is None)

    # 4. Errors the model can read and the program can branch on.
    bad = kit.run_tool_call({"id": "call_9", "type": "function", "function": {"name": "sandbox_exec", "arguments": "{not json"}})
    check("arguments that are not JSON are an error, not a crash", bad.is_error and bad.code, (bad.code, bad.text))
    gone = kit.run_tool("sandbox_exec", {"sandbox_id": "nosuchsandbox", "command": "true"})
    check("a sandbox that is not there gives sandbox_not_found", gone.is_error and gone.code == "sandbox_not_found", (gone.code, gone.text))

    # 5. The end of the agent's work.
    kit.close()
    check("close removes the sandboxes the tool kit started", not (set(own) & sandbox_ids()) and kit.sandboxes == [], kit.sandboxes)
    check("nothing else the tool kit started is left", not (sandbox_ids() - before), sandbox_ids() - before)
    after = kit.run_tool("sandbox_exec", {"command": "true"})
    check("a closed tool kit runs no more calls", after.is_error, after.text)
    req = urllib.request.Request(URL + "/v1/snapshots/" + snap, method="DELETE", headers={"Authorization": "Bearer " + KEY})
    urllib.request.urlopen(req, timeout=60).close()

    print("%d check(s) failed" % len(FAILS))
    return 1 if FAILS else 0


if __name__ == "__main__":
    sys.exit(main())

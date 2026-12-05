# agentbox for Python

The Python SDK for [agentbox](../../README.md): isolated CPU and GPU sandboxes
on your own machines. It uses only the standard library and needs Python 3.9
or later.

```sh
pip install ./sdk/python
```

It finds the daemon at `AGENTBOX_URL` (default `http://127.0.0.1:7070`) and
takes the key from `AGENTBOX_API_KEY`. On the daemon's own machine it reads the
key file itself, so nothing needs to be set. A daemon on this machine is
reached directly, whatever proxy the environment names, and a redirect is
never followed: the key goes to the daemon and nowhere else.

## Sandboxes

```python
from agentbox import Sandbox

with Sandbox.create("python:3.12", timeout=600) as sbx:   # removed at the end
    sbx.files.write("/work/hello.py", "print('hello')")
    result = sbx.run("python3 /work/hello.py")
    print(result.stdout, result.exit_code)

    sbx.run("pip install numpy", on_stdout=print)         # output as it arrives
    sbx.run(["python3", "-c", "import numpy"], check=True)  # raises if it fails

    snapshot = sbx.snapshot()                   # the files, saved
    copies = sbx.fork(4)                        # four sandboxes with the same files
    later = Sandbox.create(snapshot=snapshot)
```

`Sandbox.create(gpu=1)` attaches a whole GPU and raises `GPUUnavailable` if
none is free; `sbx.info.gpu_verified` says whether the sandbox was seen to have
it. With `suspend_after=600` a sandbox that has run nothing for ten minutes is
suspended, which frees its GPU, and its next use brings it back with its files.

A snapshot, a fork and a suspension carry files, not running processes. They
also leave out any directory the image keeps in a volume of its own, as
database images do: `sbx.info.unsaved_paths` and `snapshot.excluded_paths`
list those, and such a sandbox cannot be given `suspend_after`.

`Volume.create("data")` makes storage that outlives sandboxes, and
`Sandbox.create(volumes=[data.at("/data")])` mounts it; `"data:/data:ro"`
written as a string does the same, read-only. Sandboxes that mount a volume
share it, a fork's copies included. `Volume.list()` shows which sandboxes have
each one mounted, and `volume.delete()` is refused while any does. What is on
a volume is not in a snapshot.

`run(stdin=...)` takes text or bytes. With `on_stdout` or `on_stderr` the
callbacks get all the output, and the result keeps the first 4 MiB of each
stream and sets `truncated` if there was more. `sbx.files` also has
`read_bytes`, `upload`, `download`, `list`, `stat`, `exists`, `remove`,
`make_dir` and `rename`; `upload` and `download` keep a file's permissions.

## Tools for a model

```python
from agentbox import Toolkit

with Toolkit(image="python:3.12") as kit:
    tools = kit.tools("openai")     # or "openai-responses", "anthropic", "gemini"
    ...                             # call any model with them
    result = kit.run_tool_call(tool_call)       # as the model's API returned it
    messages.append(result.as_openai_message()) # or .as_anthropic_block()
```

The toolkit starts a sandbox for the model on its first call, keeps it alive
while it is used, and removes what it started on `close()`. A call that fails
does not raise: the result's text tells the model what went wrong. A toolkit
can be used from several threads, holds the model to `max_sandboxes` (16
unless set), and carries out no more calls once closed.

For a model without tool calling, `kit.run_code_blocks(reply)` runs the fenced
`python`, `bash`, `sh` and `javascript` blocks in a reply and returns their
output, or `None` if there are none.

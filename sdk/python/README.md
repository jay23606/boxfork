# boxfork for Python

This is the Python SDK for [boxfork](https://github.com/mvplab-ai/boxfork), which gives isolated CPU and GPU sandboxes on your own machines.
The SDK uses only the standard library and needs Python 3.9 or later.

```sh
pip install boxfork
```

From a clone of the repository, use `pip install ./sdk/python`.

The SDK finds the daemon at `BOXFORK_URL` (default `http://127.0.0.1:7070`).
It takes the API key from `BOXFORK_API_KEY`.
On the machine of the daemon, the SDK reads the key file itself, so you do not need to set anything.

The SDK connects directly to a daemon on this machine and ignores any proxy that the environment gives.
The SDK does not follow a redirect.
Thus the API key goes to the daemon and to no other place.

## Sandboxes

```python
from boxfork import Sandbox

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

`Sandbox.create(gpu=1)` attaches a whole GPU.
It raises `GPUUnavailable` if no GPU is free.
`sbx.info.gpu_verified` tells you if the check saw that the sandbox has the GPU.
With `suspend_after=600`, the daemon suspends a sandbox that ran nothing for ten minutes.
The suspension releases the GPU of the sandbox.
The next use wakes the sandbox with its files.

A snapshot, a fork and a suspension contain files, not processes that run.
They also do not contain a directory that the image keeps in a volume of its own.
Database images have such directories.
`sbx.info.unsaved_paths` and `snapshot.excluded_paths` list these directories.
You cannot give `suspend_after` to such a sandbox.

`Volume.create("data")` creates storage that stays when sandboxes go.
`Sandbox.create(volumes=[data.at("/data")])` mounts it.
The string `"data:/data:ro"` does the same, read-only.
Sandboxes that mount a volume share it, and this includes the copies of a fork.
`Volume.list()` shows which sandboxes mount each volume.
The daemon refuses `volume.delete()` while a sandbox mounts the volume.

A snapshot does not contain the data of a volume.

`run(stdin=...)` accepts text or bytes.
With `on_stdout` or `on_stderr`, the callbacks get all the output.
The result keeps the first 4 MiB of each stream and sets `truncated` if there was more output.

`sbx.files` also has these methods:

- `read_bytes`
- `upload`
- `download`
- `list`
- `stat`
- `exists`
- `remove`
- `make_dir`
- `rename`

`upload` and `download` keep the permissions of a file.

## Many sandboxes from one thread

`AsyncSandbox` has each call of `Sandbox` for `asyncio`. Use `await` with each call that goes to the daemon:

```python
import asyncio
from boxfork import AsyncSandbox

async def one(i):
    async with AsyncSandbox.create("python:3.12") as sbx:
        return (await sbx.run(f"echo {i}")).stdout

async def main():
    print(await asyncio.gather(*(one(i) for i in range(100))))

asyncio.run(main())
```

The calls of one event loop share a maximum of 100 connections to a daemon. `BOXFORK_MAX_CONNECTIONS` changes the limit.
A cancelled call closes its connection, and the daemon stops its command.
[examples/async_many.py](https://github.com/mvplab-ai/boxfork/blob/main/sdk/python/examples/async_many.py) runs 100 sandboxes and prints the times.
The tool kit is sync only. In an async program, use `asyncio.to_thread(kit.run_tool_call, call)`.

## Tools for a model

```python
from boxfork import Toolkit

with Toolkit(image="python:3.12") as kit:
    tools = kit.tools("openai")     # or "openai-responses", "anthropic", "gemini"
    ...                             # call any model with them
    result = kit.run_tool_call(tool_call)       # as the model's API returned it
    messages.append(result.as_openai_message()) # or .as_anthropic_block()
```

The toolkit starts a sandbox for the model on the first call of the model.
It keeps the sandbox alive while the model uses it.
On `close()`, the toolkit removes all that it started.
A call that fails does not raise an exception: the text of the result tells the model what went wrong.

You can use a toolkit from more than one thread.
A toolkit limits the model to `max_sandboxes` (the default is 16).
A closed toolkit does no more calls.

For a model that cannot call tools, use `kit.run_code_blocks(reply)`.
It runs the fenced `python`, `bash`, `sh` and `javascript` blocks in a reply and returns their output.
It returns `None` if the reply has no such blocks.

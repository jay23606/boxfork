# agentbox for TypeScript

The TypeScript SDK for [agentbox](../../README.md): isolated CPU and GPU
sandboxes on your own machines. It has no dependencies and runs on Node 20 or
later and on Bun.

It finds the daemon at `AGENTBOX_URL` (default `http://127.0.0.1:7070`) and
takes the key from `AGENTBOX_API_KEY`. On the daemon's own machine it reads the
key file itself, so nothing needs to be set. A redirect is never followed, and
the key does not show when a sandbox or toolkit is logged.

**Proxies.** Bun sends requests through a proxy named in `http_proxy`, and so
does Node when started with `NODE_USE_ENV_PROXY=1`; neither can be told to go
around it for one request. So that the key of a daemon on this machine is not
handed to that proxy, the SDK then sends nothing and says so, until the
program is started with the daemon's host exempt:
`NO_PROXY=localhost,127.0.0.1,[::1]`. Node without that setting ignores such
proxies and needs nothing.

## Sandboxes

```ts
import { Sandbox } from "agentbox";

const sbx = await Sandbox.create({ image: "node:22", timeout: 600 });
await sbx.files.write("/work/hello.js", "console.log('hello')");
const result = await sbx.run("node /work/hello.js");
console.log(result.stdout, result.exitCode);

await sbx.run("npm install left-pad", { onStdout: (t) => process.stdout.write(t) });
await sbx.run(["node", "-e", "require('left-pad')"], { check: true }); // throws if it fails

const snapshot = await sbx.snapshot();           // the files, saved
const copies = await sbx.fork(4);                // four sandboxes with the same files
const later = await Sandbox.create({ snapshot });
await sbx.kill();
```

`Sandbox.create({ gpu: 1 })` attaches a whole GPU and throws `GPUUnavailable`
if none is free; `(await sbx.info()).gpuVerified` says whether the sandbox was
seen to have it. With `suspendAfter: 600` a sandbox that has run nothing for
ten minutes is suspended, which frees its GPU, and its next use brings it back
with its files.

A snapshot, a fork and a suspension carry files, not running processes. They
also leave out any directory the image keeps in a volume of its own, as
database images do: `(await sbx.info()).unsavedPaths` and
`snapshot.excludedPaths` list those, and such a sandbox cannot be given
`suspendAfter`.

`await Volume.create("data")` makes storage that outlives sandboxes, and
`Sandbox.create({ volumes: [data.at("/data")] })` mounts it; `"data:/data:ro"`
written as a string does the same, read-only. Sandboxes that mount a volume
share it, a fork's copies included. `Volume.list()` shows which sandboxes have
each one mounted, and `volume.delete()` is refused while any does. What is on
a volume is not in a snapshot.

`run`'s `stdin` takes a string or a `Uint8Array`. With `onStdout` or
`onStderr` the callbacks get all the output, and the result keeps the first
4 MiB of each stream and sets `truncated` if there was more. `sbx.files` also
has `readBytes`, `upload`, `download`, `list`, `stat`, `exists`, `remove`,
`makeDir` and `rename`; `upload` and `download` keep a file's permissions.
With `await using sbx = await Sandbox.create()` the sandbox is removed at the
end of the block.

## Tools for a model

```ts
import { Toolkit } from "agentbox";

const kit = new Toolkit({ image: "python:3.12" });
const tools = await kit.tools("openai"); // or "openai-responses", "anthropic", "gemini"
// ...call any model with them...
const result = await kit.runToolCall(toolCall);  // as the model's API returned it
messages.push(result.asOpenAIMessage());         // or .asAnthropicBlock()
await kit.close();
```

The toolkit starts a sandbox for the model on its first call, keeps it alive
while it is used, and removes what it started on `close()`. A call that fails
does not throw: the result's text tells the model what went wrong. A toolkit
holds the model to `maxSandboxes` (16 unless set), calls made at once
included, and carries out no more calls once closed.

For a model without tool calling, `kit.runCodeBlocks(reply)` runs the fenced
`python`, `bash`, `sh` and `javascript` blocks in a reply and returns their
output, or `undefined` if there are none.

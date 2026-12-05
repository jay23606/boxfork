# agentbox

Isolated CPU and GPU sandboxes for AI agents, on your own machines.

One binary runs on a Linux machine with Docker. It gives every agent, script
or person a Linux sandbox to run code in: start one, run commands, read and
write files, snapshot it, fork it into copies, and attach a whole GPU when the
work needs one. It works with any model and with none.

**Status:** early. The core, snapshot and fork, volumes, the SDKs, the CLI,
the MCP server, the GPU checks and the installer are built and tested. It has run on
Docker with gVisor on Ubuntu 24.04 (arm64) and on Podman on macOS. It has not
run on a machine with an NVIDIA GPU, on x86_64 or on a cloud account yet, so
everything about GPUs is unproven.

## Install it

On a Linux machine, one command sets up gVisor, the service and, on a GPU
machine, the NVIDIA Container Toolkit:

```sh
make dist VERSION=0.1.0     # on a computer with Go 1.26 or later
scp dist/install.sh dist/agentbox-linux-amd64.tar.gz <user>@<machine>:
ssh <user>@<machine> sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz
```

[docs/install.md](docs/install.md) has the details: upgrading, HTTPS, running
it as a container, removing it. There are guides for
[AWS](docs/aws.md) and [Google Cloud](docs/gcp.md), including a script that
installs agentbox while a new machine boots; neither guide has been run on a
real account yet.

## Run it from source

```sh
make build              # needs Go 1.26 or later
./bin/agentbox serve    # needs a running container engine
```

The first start prints an API key once and keeps it in the data directory. The
API listens on `127.0.0.1:7070`; `--tls-cert` and `--tls-key` serve it over
HTTPS. With gVisor (`runsc`) installed, sandboxes run under it; without it
they are plain containers, and the daemon says so: run only code you trust in
those.

## Use it

From a terminal:

```sh
agentbox create --image python:3.12       # prints a sandbox id
agentbox exec <id> -- python3 -c 'print(6 * 7)'
agentbox cp ./data.csv <id>:/work/data.csv
agentbox fork <id> --count 3
agentbox kill <id>
```

From Python ([sdk/python](sdk/python)):

```python
from agentbox import Sandbox

with Sandbox.create("python:3.12", gpu=1) as sbx:
    sbx.files.write("/work/train.py", code)
    print(sbx.run("python3 /work/train.py").stdout)
    copies = sbx.fork(4)          # four sandboxes with the same files
```

From TypeScript ([sdk/typescript](sdk/typescript)), which has version 1's calls;
new features come to the Python SDK first (see [ROADMAP.md](ROADMAP.md)):

```ts
import { Sandbox } from "agentbox";

const sbx = await Sandbox.create({ image: "node:22" });
console.log((await sbx.run("node --version")).stdout);
await sbx.kill();
```

## Sandboxes kept ready

Starting a sandbox takes about a tenth of a second. A pool takes that away:
the daemon keeps a number of sandboxes of one kind started and waiting, hands
one out the moment a sandbox of that kind is asked for, and starts its
replacement in the background.

```sh
agentbox pool --image python:3.12 --size 8     # prints a pool id
agentbox pools                                 # READY shows 8/8 once they run
agentbox create --image python:3.12            # one of the eight, already running
agentbox rmpool <pool>
```

```python
from agentbox import Pool, Sandbox

Pool.create("python:3.12", size=8).wait()
sbx = Sandbox.create("python:3.12")            # already running
```

Nothing changes for whoever creates sandboxes: the same call, sooner, for a
sandbox the daemon has just checked still runs. On the test machine (Docker with gVisor, 20 rounds each) a
create took a median of 139 ms without a pool and 1.5 ms from one, and the
pool was full again 143 ms after a sandbox was taken from it.

- **What is served from a pool.** A create for the pool's image or snapshot
  with the pool's `cpus`, `memory_mb` and network setting. The image has to
  be written as the pool has it: `ubuntu` and `ubuntu:24.04` are two kinds.
  Left out, all of these are the daemon's defaults on both sides, so
  `agentbox pool --size 4` serves a plain `agentbox create`.
- **What is not.** A create with a GPU, with environment variables or with
  volumes of its own is started the ordinary way, and so is any create while
  the pool is empty. A create that finds nothing in the pool it can use is
  never refused for that: it is started as if there were no pool.
- **A pool of a snapshot.** `agentbox pool --snapshot <id> --size 8` keeps
  copies of a prepared environment ready, which is the fast way to hand many
  identical environments to parallel runs. The snapshot cannot be deleted
  while it has a pool.
- **What waiting costs.** A waiting sandbox is a started container: it holds
  the memory its idle processes use, not the limit it was given. On the test
  machine under gVisor eight waiting `ubuntu:24.04` sandboxes took about
  11 MiB each by Docker's count, and the machine's used memory rose by about
  27 MB for each. Waiting sandboxes are not listed and do not expire; a
  sandbox's timeout starts when it is handed out.
- **How many.** Waiting sandboxes do not count against `--max-sandboxes`.
  What bounds them is `agentbox serve --max-pooled <n>`: the most the host
  keeps ready in all its pools together, 64 unless set. A pool that would go
  beyond it is refused, and `--max-pooled 0` keeps none.
- **What stays as it was.** A waiting sandbox was started from its image as
  the image was at that moment. After pulling a newer image under the same
  name, delete the pool and make it again. What the daemon itself gives a
  sandbox is another matter: after a restart with another build, isolation,
  `--dns` or `--volume`, the sandboxes that were waiting are replaced, not
  handed out.
- **A waiting sandbox that died.** The daemon asks the engine about a
  waiting sandbox at the moment it hands it out. One whose container was
  killed or ran out of memory is removed and replaced, and the request gets
  another.

Asking for a pool that exists changes its size. Pools and the sandboxes
waiting in them survive a restart of the daemon. When a sandbox for a pool
cannot be started, `agentbox pools` shows why in its last column and the
daemon tries again every half minute.

## Volumes

A sandbox's files go when it does. A volume is storage that stays: make one,
mount it at a path in any sandbox, and what is written there is still there
for the next sandbox that mounts it.

```sh
agentbox mkvolume data
agentbox create --volume data:/data            # read and write
agentbox create --volume data:/data:ro         # read only
agentbox volumes                               # which exist, and who has them mounted
agentbox rmvolume data                         # refused while a sandbox has it mounted
```

```python
from agentbox import Sandbox, Volume

data = Volume.create("data")
with Sandbox.create(volumes=[data.at("/data")]) as sbx:
    sbx.run("echo kept > /data/note")
with Sandbox.create(volumes=["data:/data:ro"]) as sbx:
    print(sbx.run("cat /data/note").stdout)   # kept
```

- Sandboxes that mount the same volume share it: it is one directory, not a
  copy each. The copies a fork makes mount the same volumes as the original,
  so they share them too.
- A snapshot does not hold what is on a volume, and lists the mount paths as
  `excluded_paths`. A suspended sandbox gets its volumes back when it wakes.
- A volume is the container engine's own, made by agentbox. A sandbox cannot
  be given a directory of the host this way, and agentbox does not mount or
  delete a volume it did not make.
- A new volume is handed to the user the sandbox's commands run as, so an
  image that does not run as root can write to it. That happens once, while
  the volume is still empty: a volume first filled by one user is that
  user's, and a sandbox whose image runs as another may not be able to write
  there.
- A suspended sandbox whose volume was deleted outside agentbox cannot wake:
  its calls are refused with `sandbox_stuck` until a volume of that name
  exists again or the sandbox is killed.
- A volume has no size limit of its own, and killing sandboxes does not
  delete it. Delete it yourself when it is no longer wanted.

### One model cache for every sandbox

`serve --volume models:/models:ro` mounts one volume read-only in every new
sandbox, so model weights are downloaded once for the machine and not once per
sandbox. To fill it, start a sandbox that mounts the same volume at the same
path without `:ro`; that one can write to it.

```sh
# once: download into the shared volume
id=$(agentbox create --image python:3.12-slim --volume models:/models \
       --env HF_HUB_CACHE=/models/hub)
agentbox exec $id -- pip install -q huggingface_hub
agentbox exec $id -- python3 -c \
  "from huggingface_hub import snapshot_download as d; d('hf-internal-testing/tiny-random-bert')"
agentbox kill $id

# every sandbox after that: the model is there, read-only
id=$(agentbox create --image python:3.12-slim --env HF_HUB_CACHE=/models/hub)
```

With `HF_HUB_CACHE` pointing at the shared path, Hugging Face's library finds
a model that is in the cache without downloading it, and with
`HF_HUB_OFFLINE=1` or `--no-network` it does so without the network. A model
that is not in the cache cannot be added from a read-only sandbox: the
download fails with "Read-only file system". This was run with
`huggingface_hub` 2.6.0 on real containers; other libraries need their own
variable pointed at the shared path.

## GPUs

A sandbox created with `--gpu 1` (`gpu=1` in the SDKs) gets a whole GPU to
itself, and one created without gets none.

- **Checked on attach.** Each new GPU sandbox is asked which GPUs it sees. If
  the answer is not the ones it was given, it is removed and the create fails.
  A sandbox that named exactly its own GPUs says `gpu_verified`. Where
  `nvidia-smi` is not in the sandbox, its GPU device files are counted
  instead: the wrong number fails the create, the right number passes
  unverified. `serve --gpu-check require` accepts only verified sandboxes;
  `off` asks nothing. The answer comes from inside the sandbox, so it guards
  against a broken GPU setup, not against an image built to lie.
- **Health.** A GPU that stops answering the host's `nvidia-smi` is not handed
  out, and `agentbox gpus` shows it as not answering. A GPU whose sandbox
  failed the check above is handed out only when no other will do, until a
  sandbox has seen it again.
- **Freed when idle, if you ask.** `create --suspend-after 10m` (or
  `serve --gpu-idle-suspend 15m` for every GPU sandbox) suspends a sandbox
  that has run nothing for that long: its files are saved, its container is
  removed and its GPU is free for others. Its next command, file operation,
  snapshot or fork brings it back with its files, on any free GPU. Processes
  do not survive a suspension, and a sandbox with a process still running is
  not suspended. This is off unless asked for. Two kinds of sandbox are never
  suspended: one whose image keeps a directory in a volume of its own
  (database images do; the sandbox lists them as `unsaved_paths`), because
  that directory would not be saved; and one that has already been suspended
  about a hundred times, because the container engine will not stack more
  saved layers. Mounting a volume of your own at that directory covers the
  first case: it is then kept on the volume and the sandbox can be suspended.

## Give it to an agent

**Over MCP.** `agentbox mcp` serves the sandbox tools on standard input and
output. In Claude Code:

```sh
claude mcp add agentbox -- agentbox mcp
```

Any other MCP client takes the same command. The agent gets a sandbox of its
own on its first call, and its sandboxes are removed when it disconnects,
however it disconnects. A sandbox it started lives while it is used, a command
still running in it included.

**With any model that calls tools.** The tools are plain JSON Schema, so they
fit OpenAI-compatible APIs (GLM, DeepSeek, local servers and others),
Anthropic's and Gemini's:

```python
from agentbox import Toolkit

with Toolkit() as kit:
    reply = client.chat.completions.create(model=..., messages=messages,
                                           tools=kit.tools("openai"))
    for call in reply.choices[0].message.tool_calls or []:
        messages.append(kit.run_tool_call(call).as_openai_message())
```

**With a model that cannot call tools.** `kit.run_code_blocks(reply_text)` runs
the fenced code blocks in a reply and returns their output as text.

The nine tools: `sandbox_create`, `sandbox_exec`, `sandbox_read_file`,
`sandbox_write_file`, `sandbox_snapshot`, `sandbox_fork`, `sandbox_list`,
`sandbox_kill`, `gpu_list`.

## What a sandbox can reach

- **The internet**, unless it was created with the network off
  (`--no-network`).
- **Not the other sandboxes**, on Docker. Podman does not support the
  setting, and `agentbox info` says which it is.
- **Not the cloud's metadata service.** On a cloud machine that service, at
  `169.254.169.254`, hands whoever asks the machine's start-up script and,
  where the machine has a role or service account, credentials for it. The
  daemon keeps sandboxes from it with a rule in the machine's firewall. That
  needs the daemon to run as root on the machine Docker runs on, which is
  how the installer sets it up. `agentbox info` says whether the rule is in
  place, and `serve --block-metadata require` refuses to start, and to put
  a sandbox on the network, where it cannot be set. Run as a container, or on
  Podman, the daemon cannot set it:
  [docs/install.md](docs/install.md#the-clouds-metadata-service) says what
  to do then. The rule covers what the machine forwards to the cloud. A
  credentials helper that runs on the machine itself and answers at such an
  address, as the agent on an Amazon ECS instance does, is the machine's own
  service, and the next point applies to it.
- **Names resolve.** Under gVisor a sandbox cannot reach Docker's built-in
  name server, so the daemon points each sandbox at the name servers Docker
  itself asks. `serve --dns <address>` names others.
- **The machine's own services**, where they listen on more than
  `127.0.0.1`: to a sandbox the machine is one hop away. That includes the
  agentbox API when it is served to other machines; it still asks for the
  key.

## What it does not do yet

- A snapshot or fork carries files, not running processes. It also leaves
  out what is in memory (`/dev/shm`) and any directory the image keeps in a
  volume of its own; a snapshot lists those as `excluded_paths`.
- Volumes have no size limit, and a model given the tools below cannot make
  or mount one: volumes are set up by whoever starts the sandbox.
- One machine only, and one daemon per container engine.
- No Docker inside a sandbox.
- One API key for the whole daemon: every client of it sees every sandbox.

## Develop

```sh
make test    # Go, Python, TypeScript and installer tests
```

The tests need no container engine: they run the real daemon on an in-memory
engine. The Python tests need Python 3.9 or later, the TypeScript tests need
[Bun](https://bun.sh) (`cd sdk/typescript && bun install` once).

## Licence

Apache-2.0. See [LICENSE](LICENSE).

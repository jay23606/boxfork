# User guide

This page is for you when you have a first sandbox and want to use more of boxfork.
At the end, you know how to use pools, the kept connection, volumes, GPUs, the agent tools and the network rules of a sandbox.
You can read it in about 15 minutes.

Read the [README](../README.md) first: it tells you what boxfork is, how to install it and how to create a first sandbox.
The [tutorial](tutorial.md) does the same steps one by one.
The [CLI reference](reference/cli.md), the [Python SDK reference](reference/python-sdk.md) and the [HTTP API reference](reference/http-api.md) give each flag, call and field.
This page tells you how the features work together and what to expect from them.

## In short

- One command puts a coding agent in a fresh sandbox with a copy of your project.
- A pool keeps sandboxes started, so a create request from a pool took 1.5 ms instead of 139 ms.
- After the first command, the daemon sends commands through a kept connection, so each command took 4 ms instead of 13 ms.
- A volume keeps data after a sandbox goes, and one read-only volume can give the same model weights to each sandbox.
- A GPU sandbox gets whole GPUs, and the daemon checks which GPUs the sandbox sees.
- One command gives the sandbox tools to an agent over MCP, and the same tools work with each model API that calls tools.
- A sandbox can reach the internet but not the metadata service of the cloud, and on Docker not the other sandboxes.

## Contents

- [Sandboxes kept ready](#sandboxes-kept-ready)
- [Commands that follow one another](#commands-that-follow-one-another)
- [Run a coding agent in a sandbox](#run-a-coding-agent-in-a-sandbox)
- [Open a terminal in a sandbox](#open-a-terminal-in-a-sandbox)
- [Reach a port in a sandbox](#reach-a-port-in-a-sandbox)
- [Many sandboxes from one program](#many-sandboxes-from-one-program)
- [Train with OpenEnv](#train-with-openenv)
- [Volumes](#volumes)
- [GPUs](#gpus)
- [Give it to an agent](#give-it-to-an-agent)
- [Long tasks, and a sandbox that ends in the middle of one](#long-tasks-and-a-sandbox-that-ends-in-the-middle-of-one)
- [What a sandbox can reach](#what-a-sandbox-can-reach)
- [What it does not do yet](#what-it-does-not-do-yet)

## Sandboxes kept ready

A pool gives you a sandbox without the wait for its start.
Without a pool, the start of a sandbox takes about a tenth of a second.
With a pool, the daemon keeps a number of sandboxes of one kind started: these are the waiting sandboxes.
When a client asks for a sandbox of that kind, the daemon hands out a waiting sandbox immediately and starts a replacement in the background.

```sh
boxfork pool --image python:3.12 --size 8     # prints a pool id
boxfork pools                                 # READY shows 8/8 once they run
boxfork create --image python:3.12            # one of the eight, already running
boxfork rmpool <pool>
```

```python
from boxfork import Pool, Sandbox

Pool.create("python:3.12", size=8).wait()
sbx = Sandbox.create("python:3.12")            # already running
```

Nothing changes for a client that creates sandboxes: it uses the same call and gets the sandbox sooner.
Immediately before the daemon hands out a sandbox, it makes sure that the sandbox still runs.

We measured these times on the test machine (Docker with gVisor, 20 rounds for each measurement):

- Without a pool, a create request took a median of 139 ms.
- From a pool, a create request took a median of 1.5 ms.
- The pool was full again 143 ms after a client took a sandbox from it.

The details of a pool are these:

- **What a pool serves.** A pool serves a create request for its image or its snapshot.
  The request must also have the `cpus`, the `memory_mb` and the network setting of the pool.
  Write the image as the pool has it, because `ubuntu` and `ubuntu:24.04` are two kinds.
  If you omit these values, the request and the pool get the defaults of the daemon, so `boxfork pool --size 4` serves a plain `boxfork create`.
- **What a pool does not serve.** The daemon starts these sandboxes in the usual way:
  - a sandbox with a GPU
  - a sandbox with environment variables
  - a sandbox with volumes of its own
  - each sandbox that a client creates while the pool is empty

  The daemon does not refuse a create request when the pool has no sandbox that the request can use.
  It starts that sandbox as if there is no pool.
- **A pool of a snapshot.** `boxfork pool --snapshot <id> --size 8` keeps copies of a prepared environment ready.
  It is the fast way to give many identical environments to parallel runs.
  You cannot delete the snapshot while it has a pool.
- **The cost of a waiting sandbox.** A waiting sandbox is a started container.
  It holds the memory that its idle processes use, not the memory limit that it got.
  We measured eight waiting `ubuntu:24.04` sandboxes on the test machine under gVisor.
  Docker counted about 11 MiB for each sandbox, and the used memory of the machine increased by about 27 MB for each.

  Waiting sandboxes do not show in the list of sandboxes, and they do not expire.
  The timeout of a sandbox starts when the daemon hands it out.
- **The number of waiting sandboxes.** Waiting sandboxes do not count against `--max-sandboxes`.
  Their limit is `boxfork serve --max-pooled <n>`: the maximum number of sandboxes that the host keeps ready in all its pools together.
  The default is 64.
  The daemon refuses a pool that goes above this limit, and `--max-pooled 0` keeps no waiting sandboxes.
- **What does not change.** The daemon started a waiting sandbox from its image as the image was at that time.
  After you pull a newer image with the same name, delete the pool and create it again.
  The things that the daemon itself gives to a sandbox are different.
  When you restart the daemon with a different build, isolation, `--dns` or `--volume`, it replaces the waiting sandboxes and does not hand them out.
- **A waiting sandbox that died.** The daemon asks the engine about a waiting sandbox at the moment when it hands out the sandbox.
  If something killed the container, or the container had no more memory, the daemon removes the sandbox and replaces it.
  The request gets a different waiting sandbox.

If you ask for a pool that exists, the daemon changes the size of that pool.
Pools and their waiting sandboxes stay after a restart of the daemon.
If the daemon cannot start a sandbox for a pool, `boxfork pools` shows the cause in its last column.
The daemon tries again each half minute.

## Commands that follow one another

The kept connection makes the second command in a sandbox, and each command after it, faster.
You do not have to do anything to use it.

For the first command in a sandbox, the engine starts the helper in the sandbox.
The daemon then keeps its connection to the helper open: this is the kept connection.
The daemon sends each subsequent command through it, and the helper starts the command, so the engine does not start a new process.

We measured these median times on the test machine (Docker with gVisor, 30 rounds for each measurement):

- The first command in a sandbox took 17 ms.
- Each subsequent command took 4 ms.
- Without the kept connection, each command took 13 ms.

Nothing changes for a client that runs commands: it uses the same call and gets the same answer sooner.

The kept connection applies to commands that the daemon answers in one piece:

- `run()` in the Python SDK without `on_stdout` or `on_stderr`
- `sandbox_exec` for an agent
- `POST /v1/sandboxes/{id}/exec` without `stream`

A command whose output the daemon streams still gets a connection of its own, and so does a file operation.
`boxfork exec` in the CLI streams the output, so it does not use the kept connection.

- **The cost.** While the kept connection is open, the helper holds about 15 MB of the memory of the sandbox.
- **When the daemon closes it.** The daemon closes the kept connection a minute after the last command of the sandbox.
  Then an unused sandbox runs only its first process.
  `boxfork serve --connection-idle <time>` changes the minute, and `--connection-idle 0` gives each command a connection of its own, as before.
- **What a sandbox can do to it.** The helper runs in the sandbox, so a process in the sandbox can kill the helper or stop it.
  If a process kills the helper, you lose the commands that ran at that time, and the next command opens a new connection.
  If a process stops the helper, the next command gets an error after ten seconds, and the command after that opens a new connection.
  The daemon does not trust the data that the helper sends.

## Run a coding agent in a sandbox

`boxfork run` puts a coding agent in a fresh sandbox with a copy of this directory.
The agent changes the copy, so your own directory does not change.

```sh
$ export ANTHROPIC_API_KEY=...
$ cd ~/projects/service
$ boxfork run --env ANTHROPIC_API_KEY claude
boxfork: setting sbx_k3v7q2mzj5xw4n6a up, one time for this image and setup line
...
boxfork: the setup is kept as the snapshot snap_p4c6w2yzr7mq3b5d, which the next run of it starts from
boxfork: copying /home/you/projects/service to /work of sbx_k3v7q2mzj5xw4n6a: 212 files, 884 KiB
...
boxfork: the sandbox is kept: sbx_k3v7q2mzj5xw4n6a, with the work in /work, and it goes in 3h58m02s
boxfork:   get the work:  boxfork cp sbx_k3v7q2mzj5xw4n6a:/work work-sbx_k3v7q2mzj5xw4n6a
boxfork:   remove it:     boxfork kill sbx_k3v7q2mzj5xw4n6a
```

The two recipes are `claude` for Claude Code and `codex` for the OpenAI Codex CLI.
For any other program, give the image and the program yourself:

```sh
boxfork run --image python:3.12 --setup 'pip install ipython' -- ipython
```

What to expect:

- **The first run installs the program.** It takes the time of one `npm install`, and you see its output.
  The command then keeps the sandbox as a snapshot.
  Each run after it starts from that snapshot and installs nothing.
  `--fresh` does the setup again, for a newer version of the program.
- **The key goes to the agent only with `--env`.** Nothing else of your environment reaches the sandbox.
  `--env ANTHROPIC_API_KEY` passes the variable of your environment.
  Use that form for a secret: `--env NAME=value` puts the value in the arguments of `boxfork`, which each user of your machine reads in `ps`.
  Without the key the command writes one line and goes on, so an agent can ask for a login of its own.
- **The sandbox lives four hours.** The timeout of the sandbox ends the session, and four hours is what this command asks for.
  `--timeout 8h` asks for more, and `--timeout 0` asks for a sandbox that never ends.
  A daemon that permits less gives the most it permits, and the command says so in one line.
- **The work is in the sandbox at the end.** The command keeps the sandbox and writes the command that gets the work.
  `--out ./work` copies `/work` to a directory of your machine instead, and `--rm` then removes the sandbox.
  Where the copy left something behind, `--rm` keeps the sandbox and the end says what to run to get the rest.
  The command looks at the sandbox first: where the sandbox is gone, it says so and prints no command.
- **The copy is a copy.** The command copies this directory, `.git` included, to `/work`.
  It does not copy a symlink, so a link that points outside the directory puts no file in the sandbox.
  The bounds are 10000 files and 1 GiB. `--dir` gives a different directory, and `--no-copy` copies nothing.
- **What comes back is the work of the agent.** `--out`, and `boxfork cp <id>:/work ./work`, bring the tree back.
  They make directories and regular files only, with the modes of boxfork.
  They write no entry named `.git` or `HEAD`, so git finds no repository of the sandbox, and `--with-git` brings each one out.
  The contents are still the code of the agent: read a change before you run it.
  The page [security.md](security.md#what-comes-back-from-a-sandbox-is-not-trusted) gives each guarantee and each gap.
- **The network is on.** The agent calls its model over it, and `--no-network` takes that away.
  The page [security.md](security.md#an-agent-in-a-sandbox) gives what the sandbox protects in such a run.

The [CLI reference](reference/cli.md#boxfork-run) gives each flag, each rule of the copy and each exit status.
The two recipes ran on a real engine under gVisor: the setup line installed the program, and the program gave its version.
Nobody ran a real coding agent with a real key in a sandbox yet.

## Open a terminal in a sandbox

`boxfork shell` gives you a terminal in a sandbox. Use it to look around, to build something by hand, or to debug.

```sh
$ sb=$(boxfork create --timeout 1h)
$ boxfork shell "$sb"
root@f2c1a9b3d4e5:/# ls /etc | wc -l
94
root@f2c1a9b3d4e5:/# exit
```

The sandbox starts its own shell: `bash` where the image has it, else `sh`.
To start a different program, put it after two dashes: `boxfork shell "$sb" -- python3`.

A terminal is not a command. These are the differences from `boxfork exec`:

- The program in the sandbox gets a terminal of its own. Thus `vim`, `top` and a shell prompt work.
- `Ctrl-C` goes to the program in the sandbox and not to `boxfork`.
- The two outputs of the program come back as one stream, because a terminal joins them.
  Both go to your standard output, so `2> errors.txt` catches nothing in such a session.
  Give `--no-tty` to keep the two outputs apart.
- The size of your terminal goes to the sandbox, also each time you change the size of your window.
- The exit status of `boxfork shell` is the exit status of the program.

### A session with a pipe

A session also works with a pipe or a file for its input:

```sh
$ printf 'ls /etc | wc -l\n' | boxfork shell "$sb"
94
$ boxfork shell --no-tty "$sb" -- make 2> errors.txt
```

`boxfork shell` asks for a terminal whenever its own standard input is one, and your keyboard is one.
Where its output goes does not change that, and a command after the two dashes does not change it either.
Thus the second example gives `--no-tty`.
A terminal in the sandbox joins the two outputs of the program, so `errors.txt` stays empty without the flag.

The program then gets no terminal, as with `ssh` without `-t`. Thus:

- The end of your input is the end of the input of the program. A shell reads an end of file there and ends.
- Each byte reaches the program as it is, so a file of any kind goes through a session.
- The two outputs stay apart: the output of the program is the output of `boxfork shell`, and its error output is the error output.
- boxfork changes no settings of your own terminal.

Give `--tty` for a terminal in the sandbox although your input is a pipe, and `--no-tty` for the other way round.

A session follows the same rules as a command:

- A suspended sandbox wakes for a session.
- The daemon does not suspend a sandbox while a session is open, also when you type nothing for an hour.
  The idle time of the sandbox starts again when the session ends.
- The timeout of the sandbox still ends the session. Use `boxfork create --timeout` for a session that must last.
- One sandbox takes more than one session at the same time. Each session has its own size.
- A session does not use the kept connection. The engine starts the program for each session.
- If you go away, for example when your window closes, the daemon ends the program of the session.
  It sends `SIGHUP` to each process of the session, which it finds by a mark in the environment.
  The mark reaches more than the hangup of a real terminal does: also a process under `setsid`, and one in a pane of `tmux`.
  A program that ignores a hangup stays until the sandbox goes.
- A job that you leave in the background keeps running, and the daemon never ends it:

  ```sh
  $ boxfork shell "$sb"
  root@f2c1a9b3d4e5:/# python3 train.py > log &
  root@f2c1a9b3d4e5:/# exit
  ```

  The job keeps its sandbox from a suspension while it runs, and a restart of the daemon for an upgrade does not touch it.
  Read its output with `boxfork exec "$sb" -- cat log`.
- The daemon ends only the sessions that it knows about.
  If the daemon is killed, and not stopped, the program of each open session runs on until the timeout of the sandbox ends it.
  End it yourself with `boxfork exec`, or kill the sandbox.

A session is not available everywhere yet:

- A cluster on Kubernetes refuses it. Its exec API has no call that changes the size of a terminal.
- A control service refuses it. Open the session on the daemon of the cluster of the sandbox.
- The Python SDK and the TypeScript SDK do not have it. Use the CLI, or the HTTP API directly.

## Reach a port in a sandbox

A program in a sandbox can serve a TCP port, and the daemon gives you a connection to it.
Use it for a web application that you build in a sandbox.
Use it also for an environment of reinforcement learning, which serves its moves on a port.

The daemon opens no network connection into a sandbox.
It runs the helper in the sandbox, and the bytes of the port pass through that process.
Thus a sandbox needs no network of its own and no open port of the machine.

`boxfork port-forward` gives you a port of your own machine:

```sh
$ sb=$(boxfork create --image python:3.12-slim --timeout 1h)
$ boxfork exec "$sb" 'nohup python3 -u -m http.server 8000 >/tmp/log 2>&1 & until grep -q "Serving HTTP" /tmp/log; do sleep 0.1; done'
$ boxfork port-forward "$sb" 8080:8000 &
127.0.0.1:8080
$ curl -sS http://127.0.0.1:8080/ | head -n 1
<!DOCTYPE HTML>
```

The last number is the port in the sandbox, and the one before it is the port on your machine.
With one number alone, a free local port is chosen and printed:

```sh
$ boxfork port-forward "$sb" 8000
127.0.0.1:52341
```

The command listens on `127.0.0.1`, so nobody else on your network reaches the port.

**Caution:** Do not give another address unless you mean to publish the port.
Everybody who reaches `0.0.0.0:8080:8000` reaches the port of the sandbox, and without the API key.

In Python, `forward` does the same work in your own program:

```python
import urllib.request
from boxfork import Sandbox

with Sandbox.create("python:3.12-slim") as sbx:
    sbx.run("nohup python3 -u -m http.server 8000 >/tmp/log 2>&1 & "
            "until grep -q 'Serving HTTP' /tmp/log; do sleep 0.1; done")
    with sbx.forward(8000) as ports:
        with urllib.request.urlopen(ports.url) as answer:
            print(answer.status)
```

`open_port` gives one connection and no local listener, for code that speaks the protocol itself:

```python
with sbx.open_port(8000) as stream:
    stream.sendall(b"GET / HTTP/1.0\r\n\r\n")
    stream.end_input()
    print(stream.recv())
```

What to know about a port:

- The port is a port of the sandbox's own loopback. A sandbox without a network has its loopback, so this works there too.
- The bridge reaches a port of the sandbox. It reaches nothing that the sandbox itself can reach.
- A port that nothing listens on is an error that says so. Start the program first, and open the connection again.
- One sandbox takes many connections at the same time: one for each client that needs the port.
- A connection keeps the sandbox from a suspension while it is open, and it wakes a suspended sandbox.
  The timeout of the sandbox still ends it.

[reference/cli.md](reference/cli.md#boxfork-port-forward) gives the command, [reference/python-sdk.md](reference/python-sdk.md#ports) gives the two calls, and [security.md](security.md#a-port-bridge) gives what a holder of the API key reaches.

## Many sandboxes from one program

A trainer for reinforcement learning or an evaluation often runs hundreds of sandboxes at the same time.
Use the async client of the Python SDK for this. It has each call of the sync client, and one thread can control all sandboxes:

```python
import asyncio
from boxfork import AsyncSandbox

async def episode(i):
    async with AsyncSandbox.create("python:3.12-slim", timeout=600) as sbx:
        await sbx.files.write("/work/task.txt", f"task {i}")
        return (await sbx.run("cat /work/task.txt")).stdout

async def main():
    results = await asyncio.gather(*(episode(i) for i in range(100)), return_exceptions=True)
    print(sum(not isinstance(r, Exception) for r in results), "of 100 ran")

asyncio.run(main())
```

What to expect:

- The calls to one daemon share a maximum of 100 connections. `BOXFORK_MAX_CONNECTIONS` changes the limit.
- `asyncio.wait_for` around a call cancels it. The daemon then stops the command of the call.
- Use `return_exceptions=True` with `asyncio.gather`. Then one sandbox that fails does not stop the others.
- The start of the containers is the limit, not the client. 100 sandboxes took 7 to 12 s on a laptop, with the async client and with 100 threads. See [performance.md](performance.md#many-sandboxes-from-one-python-program).
- A pool removes the start from a create. See [Sandboxes kept ready](#sandboxes-kept-ready).
- A sandbox with gVisor uses about 30 processes and threads of the host. If the daemon runs in a container, the limit of processes of that container applies to all sandboxes.

`sbx.reset(snapshot)` starts the next episode in the same sandbox. The [Python SDK reference](reference/python-sdk.md#the-async-client) gives the differences of the async client.

## Train with OpenEnv

[OpenEnv](https://github.com/huggingface/OpenEnv) is a shared contract for the environments of reinforcement learning.
An environment is a container image, and its server answers `reset`, `step` and `state` on port 8000.
TRL, SkyRL and other trainers talk to that server through a client of OpenEnv.
OpenEnv starts the image through a provider, and it has one for Docker, for Modal and for Daytona.

`boxfork-openenv` is the provider for boxfork.
Each environment of a training run is then a sandbox on your own machines, under the isolation of the daemon.
The package is not on PyPI yet, so this command installs it from the repository:

```sh
pip install "boxfork-openenv @ git+https://github.com/mvplab-ai/boxfork#subdirectory=integrations/openenv"
```

```python
from boxfork_openenv import BoxforkProvider
from openenv.core.mcp_client import MCPToolClient

IMAGE = "registry.hf.space/openenv-echo-env:latest"

with MCPToolClient.from_docker_image(IMAGE, provider=BoxforkProvider()).sync() as env:
    env.reset()
    print(env.call_tool("echo_message", message="hello"))
```

The provider creates a sandbox from the image, starts the server of the environment in it, and gives OpenEnv a local address.
That address is a forward to port 8000 of the sandbox, so the trainer needs no open port of the host.
`close()` of the client, and the end of a `with` block, kill the sandbox.

A trainer that runs many environments at the same time makes one provider for each of them.
A pool makes each create fast:

```python
from boxfork_openenv import BoxforkProvider, pooled_sandboxes

pool = pooled_sandboxes(IMAGE, 64).wait()
envs = [MCPToolClient.from_docker_image(IMAGE, provider=BoxforkProvider()).sync()
        for _ in range(64)]
```

What to expect:

- Give the pool the same `cpus`, `memory_mb` and `network` that the providers ask for. The daemon hands out a waiting sandbox only for a request of that kind.
- The variables in `env_vars` go to the command that starts the server. The create of the sandbox carries none of them, which is also why a pool can serve it. They reach the server and every process the server starts, as a container gives them.
- A client of OpenEnv keeps one WebSocket open, so the steps of one episode share one bridge.
- A control service and a cluster on Kubernetes refuse a forward. Point the provider at the daemon of one machine.
- The package needs boxfork 0.3 or a later version, the SDK and the daemon both. The port bridge arrived in 0.3.
- The local port asks for no key. Every process of the machine that runs the trainer reaches the environment while the forward is open.
- Each environment uses about 115 processes and threads of the machine at its peak, measured twice on an arm64 machine with gVisor: 114 and 117. The sandbox with gVisor uses about 30 of them, and the server of the environment and the forward use the rest.
- A pool removes the start of the container, and not the start of the server of the environment. That server imports its packages, and it is most of the time of a start.

[integrations/openenv/README.md](../integrations/openenv/README.md) gives the options and the limits.
[examples/trl_grpo.py](../integrations/openenv/examples/trl_grpo.py) trains with GRPO of TRL on these environments.
It needs `trl` 0.29 or later, which is the first version with `environment_factory`, and `transformers` 5.2 or later.

## Volumes

A volume keeps data after a sandbox goes.
The files of a sandbox go with the sandbox, but the data on a volume stays for the next sandbox that mounts it.
Create a volume one time, then mount it at a path in any sandbox:

```sh
boxfork mkvolume data
boxfork create --volume data:/data            # read and write
boxfork create --volume data:/data:ro         # read only
boxfork volumes                               # which exist, and who has them mounted
boxfork rmvolume data                         # refused while a sandbox has it mounted
```

```python
from boxfork import Sandbox, Volume

data = Volume.create("data")
with Sandbox.create(volumes=[data.at("/data")]) as sbx:
    sbx.run("echo kept > /data/note")
with Sandbox.create(volumes=["data:/data:ro"]) as sbx:
    print(sbx.run("cat /data/note").stdout)   # kept
```

Expect these things from a volume:

- Sandboxes that mount the same volume share it: the volume is one directory, not one copy for each sandbox.
  The copies that a fork makes mount the same volumes as the original sandbox, so they also share them.
- A snapshot does not contain the data of a volume, and it lists the mount paths as `excluded_paths`.
  A suspended sandbox gets its volumes back when it wakes.
- A volume is a volume of the engine, and boxfork creates it.
  You cannot give a directory of the host to a sandbox in this way.
  Also, boxfork does not mount or delete a volume that it did not create.
- The daemon makes the user that runs the commands of the sandbox the owner of a new volume.
  Thus an image that does not run as root can write to the volume.
  This occurs one time, while the volume is still empty: if one user fills a volume first, the volume belongs to that user.
  Then it is possible that a sandbox whose image runs as a different user cannot write there.
- If something outside boxfork deleted the volume of a suspended sandbox, the sandbox cannot wake.
  The daemon refuses its calls with `sandbox_stuck` until a volume with that name exists again or you kill the sandbox.
- A volume has no size limit of its own, and the daemon does not delete a volume when you kill sandboxes.
  Delete the volume yourself when you do not need it.

### One model cache for every sandbox

A model cache lets each sandbox use model weights without a download of its own.
`serve --volume models:/models:ro` mounts one volume read-only in each new sandbox, so you download the weights one time for the machine.
To fill the model cache, create a sandbox that mounts the same volume at the same path without `:ro`.
That sandbox can write to the volume.

```sh
# once: download into the shared volume
id=$(boxfork create --image python:3.12-slim --volume models:/models \
       --env HF_HUB_CACHE=/models/hub)
boxfork exec $id -- pip install -q huggingface_hub
boxfork exec $id -- python3 -c \
  "from huggingface_hub import snapshot_download as d; d('hf-internal-testing/tiny-random-bert')"
boxfork kill $id

# every sandbox after that: the model is there, read-only
id=$(boxfork create --image python:3.12-slim --env HF_HUB_CACHE=/models/hub)
```

Set `HF_HUB_CACHE` to the shared path.
Then the library of Hugging Face finds a model that is in the cache and does not download it.
With `HF_HUB_OFFLINE=1` or `--no-network`, the library does this without the network.
A read-only sandbox cannot add a model that is not in the cache: the download fails with "Read-only file system".
We ran this with `huggingface_hub` 2.6.0 on real containers.
For a different library, set the variable of that library to the shared path.

## GPUs

A GPU sandbox gets a whole GPU for itself, so it does not share the GPU with a different sandbox.
Create it with `--gpu 1` (`gpu=1` in the SDKs).
A sandbox that you create without this option gets no GPU.

- **The check when the daemon attaches a GPU.** The daemon asks each new GPU sandbox which GPUs it sees.
  If the answer is not the GPUs that the sandbox got, the daemon removes the sandbox and the create request fails.
  A sandbox that gave exactly its own GPUs shows `gpu_verified`.

  If `nvidia-smi` is not in the sandbox, the daemon counts the GPU device files of the sandbox as an alternative.
  With an incorrect number, the create request fails.
  With the correct number, the create request passes, but the sandbox stays unverified.

  `serve --gpu-check require` accepts only verified sandboxes, and with `off` the daemon asks nothing.
  The answer comes from the sandbox.
  Thus the check protects against a defective GPU setup, but not against an image that somebody built to lie.
- **Health.** When a GPU does not answer the `nvidia-smi` of the host, the daemon does not give that GPU to a sandbox.
  `boxfork gpus` shows that the GPU does not answer.
  If a sandbox failed the check above on a GPU, the daemon gives that GPU only when no other GPU is available.
  This continues until a sandbox sees that GPU again.
- **An idle sandbox releases its GPU, if you ask for this.** This gives the GPU of an idle sandbox to other sandboxes.
  `create --suspend-after 10m` suspends a sandbox that ran nothing for that time, and `serve --gpu-idle-suspend 15m` does the same for each GPU sandbox.
  The daemon saves the files of the sandbox and removes its container, so the GPU is free for other sandboxes.
  This function is off unless you ask for it.

  The next command, file operation, snapshot or fork wakes the sandbox with its files, on free GPUs that match its first request.
  Processes do not stay after a suspension, and the daemon does not suspend a sandbox in which a process still runs.

  The daemon does not suspend these two kinds of sandbox:

  - A sandbox whose image keeps a directory in a volume of its own, because the suspension does not save that directory.
    Database images do this.
    The sandbox lists these directories as `unsaved_paths`.
  - A sandbox that the daemon already suspended about a hundred times, because the engine does not stack more saved layers.

  For the first kind, mount a volume of your own at that directory.
  Then the directory stays on the volume, and the daemon can suspend the sandbox.

## Give it to an agent

An agent needs an isolated place to run the code that it writes.
boxfork gives the sandbox tools to an agent in three ways:

- over MCP, for an agent app
- as tool definitions, for each model that calls tools
- as a runner of code blocks, for a model that cannot call tools

**Over MCP.** `boxfork mcp` serves the sandbox tools on standard input and standard output.
In Claude Code, use this command:

```sh
claude mcp add boxfork -- boxfork mcp
```

All other MCP clients use the same command.
The agent gets a sandbox of its own on its first call.

- When the agent disconnects, `boxfork mcp` removes the sandboxes that the agent started.
- This does not occur with `--keep`, or when something kills the `boxfork mcp` process or stops the machine.
  Then each sandbox stays until its own timeout, and a sandbox with `timeout_seconds` 0 has no timeout.
- While the agent uses a sandbox that it started, the session moves the timeout of that sandbox later.
  A `sandbox_exec` command that still runs counts as use, but a command in the background does not.
- The session does not change a timeout that the agent chose.
- The agent can see, use and kill all sandboxes of the daemon, not only its own, because one API key gives access to all sandboxes.
  Give an agent its own daemon when it must not touch the sandboxes of other agents or persons.

**With any model that calls tools.** The tools are plain JSON Schema, so they are compatible with these APIs:

- OpenAI-compatible APIs (GLM, DeepSeek, local servers and others)
- the API of Anthropic
- the API of Gemini

```python
from boxfork import Toolkit

with Toolkit() as kit:
    reply = client.chat.completions.create(model=..., messages=messages,
                                           tools=kit.tools("openai"))
    for call in reply.choices[0].message.tool_calls or []:
        messages.append(kit.run_tool_call(call).as_openai_message())
```

The [tutorial](tutorial.md#a-model-that-calls-tools) gives a full loop.

**With a model that cannot call tools.** `kit.run_code_blocks(reply_text)` runs the fenced code blocks in a reply and returns their output as text.

These are the ten tools:

- `sandbox_create`
- `sandbox_exec`
- `sandbox_read_file`
- `sandbox_write_file`
- `sandbox_snapshot`
- `sandbox_fork`
- `sandbox_reset`
- `sandbox_list`
- `sandbox_kill`
- `gpu_list`

[reference/mcp-and-tools.md](reference/mcp-and-tools.md) gives each tool and its fields.

## Long tasks, and a sandbox that ends in the middle of one

By default, a sandbox is made for short work.
It lives for 5 minutes, and a command lives as long as the request of its client.
A task of hours needs three things from you now.
It needs a longer timeout, a program that does not need its client, and a place for its results that stays.
This section says what ends a sandbox, what your program sees then, and how to continue the work.

### How long a sandbox lives

- A sandbox ends when its timeout passes. The default is 5 minutes, and `--default-timeout` of the daemon changes it.
- Give a longer one at the start: `boxfork create --timeout 12h`, or `timeout=43200` in the Python SDK.
- `0` asks for a sandbox that never ends. A host with `--max-timeout` refuses `0` and each timeout over its limit.
- Change the timeout of a sandbox that runs with `set_timeout` in the Python SDK, or with `POST /v1/sandboxes/{id}/timeout`. The new time counts from that moment.
- A sandbox of `boxfork run` lives for 4 hours when you give no `--timeout`.

The timeout does not look at what the sandbox does. A sandbox that is in the middle of a task ends at its timeout as each other sandbox does.

### A command needs its client

A command that you start through the API lives as long as its request.
If your program stops, or the connection breaks, the daemon stops the command and each process that the command started.

For a task that must continue without you, start the program in the background and send its output to a file:

```sh
boxfork exec "$sb" -- sh -c 'nohup python3 train.py > /tmp/log 2>&1 &'
boxfork exec "$sb" -- tail -n 5 /tmp/log
```

The program then runs until it ends or the sandbox ends.
It keeps its sandbox from a suspension while it runs, and a restart of the daemon does not touch it.
You must look yourself if it still runs and how it ended. A job that the daemon follows for you is not built yet ([#131](https://github.com/mvplab-ai/boxfork/issues/131)).

### What ends a sandbox

| Event | What happens |
|---|---|
| The timeout passes | The sandbox ends. |
| You kill it | The sandbox ends. |
| The sandbox uses all its memory | The sandbox ends. The log of the daemon has `sandbox ended on its own` with `oom_killed=true`. |
| The daemon restarts, or you upgrade it | Nothing. The sandboxes continue to run, and the daemon finds them again. |
| The engine restarts, or the machine restarts | Each sandbox ends. At its start, the daemon drops each sandbox whose container is gone. |
| A node of Kubernetes is drained | With `--move-on-drain`, the sandbox moves to a different node, with its files and its identifier. Its processes do not move. |
| A pod of Kubernetes is lost | The Sandbox object goes to `Failed`. The operator makes no new pod. |

When a sandbox ends, its files and its processes are gone.
Two things stay: a **volume**, and a **snapshot** that you made before.

### What your program sees

The daemon keeps no record of a sandbox that ended. So the answers do not say why:

- After a kill or a timeout, a command that was running and each later call get 404 `sandbox_not_found`. The Python SDK raises `NotFound`.
- When the container stops on its own, a command that was running gets 500 `internal` with the message `the command's connection to the sandbox was lost`.
  The Python SDK raises `APIError`.
- For a maximum of 20 seconds after that, the sandbox is still in the list, and a command on it gets 500 `internal`.
  `GET /v1/sandboxes/{id}` answers 200 with the state `running` in that time.
  So no call of a client tells you in that time that the container stopped.
  Then the daemon removes the sandbox, and each call gets 404 `sandbox_not_found`.
- The reason is only in the log of the daemon. [troubleshooting.md](troubleshooting.md#a-command-fails-the-connection-was-lost) tells you how to read it.

These answers come from runs on gVisor with release 0.3.0, in which the container of a sandbox was stopped during a command.
The answer of `GET /v1/sandboxes/{id}` in the 20 seconds was measured on a build of 0.3.0 with one more change, which does not touch that route.
A record of the end, with its reason, is not built yet ([#130](https://github.com/mvplab-ai/boxfork/issues/130)).

### Continue a task after its sandbox ended

A snapshot saves the files of a sandbox, and a new sandbox can start from it.
So the pattern has three parts.
Do the task in steps, and make a snapshot after each step.
When the sandbox ended, start a new sandbox from the last snapshot.

`run_steps` of the Python SDK does the pattern for you:

```python
from boxfork import run_steps

out = run_steps(
    [
        "mkdir -p /work && echo one >> /work/progress",
        "sleep 20 && echo two >> /work/progress",
        "echo three >> /work/progress && cat /work/progress",
    ],
    image="python:3.12",
    timeout=3600,
    max_restarts=3,
)
print(out.results[-1].stdout, end="")
print("new starts:", out.restarts)
```

This example ran as it is on gVisor, two times.
One time the sandbox of its task was killed through the API in the middle of step 2.
The other time the container of that sandbox was stopped with `docker kill`.
Both times the helper started a new sandbox from the snapshot of step 1, and did step 2 again and then step 3.
It printed `one`, `two`, `three` and `new starts: 1`, and it left no sandbox, no container and no snapshot.

A task whose step 2 writes 400 MB ran three more times on gVisor.
The daemon needs about 3 seconds to save the files of that step, which makes that window easy to reach.
A kill through the API in that window gave `one`, `two`, `three` and `new starts: 1`, and it left nothing.
Ctrl-C in that window gave a `KeyboardInterrupt` with a `LeftBehind` that named the sandbox that stayed.
The daemon removed that sandbox in the 25 seconds after the task.

The third of those runs stopped the program with `SIGKILL` in that window, so no cleanup ran.
The daemon finished the save after the program was gone, and the snapshot was there at the look 25 seconds later.
Both snapshots of that task carried the mark of the task, so a look for that mark found them.

`max_restarts` is the number of new sandboxes that the helper can start.
After that number it raises `TooManyRestarts`, which names the step and what the daemon said of the last end.
A step that fails for a reason of its own raises `StepFailed`, and the helper does not run that step again.
Both errors give the result of each step that completed, in `completed`.
An error that is about the key, the request, or a sandbox that somebody paused reaches the caller as it is.

The other keyword arguments are the arguments of `Sandbox.create`: an image or a snapshot, a timeout, volumes, `env` and the rest.
`boxfork.aio.run_steps` is the same call for `asyncio`.
See [reference/python-sdk.md](reference/python-sdk.md#the-helper-for-a-long-task) for each argument, each error and each rule.

Six rules make the pattern safe.
The helper applies the last three.
The first three are for the person who writes the steps:

- **A step can run two times.** The snapshot is from the end of the step before. Write a step so that a second run from that state gives the same result.
- **A snapshot has files, not processes.** A program that keeps its state only in memory loses it. Write the state to a file before the step ends.
- **A snapshot does not hold a volume.** A new sandbox mounts the volume as the sandbox that ended left it.
  A snapshot also does not hold what the image keeps in a volume of its own. `Snapshot.excluded_paths` gives those directories.
  A step that writes there loses those files in a new sandbox, and the daemon gives no error for that.
- **Tell an end of the sandbox from an error of the command.** The helper asks the sandbox to run `true`. If that works, the error is about the command, and a new sandbox does not help.
- **A step is done when its files are saved.** The sandbox can end while the helper saves them. The helper then runs that step again in the new sandbox.
- **Delete the snapshots at the end.** The daemon refuses to delete a snapshot while a sandbox that started from it runs, so the helper deletes them after the kill.

The helper also deletes a snapshot as soon as nothing needs it.
A task holds the last snapshot, and after a new start also the snapshot that its sandbox came from.
It makes the next snapshot before it deletes the spare one, so for that moment the host has one snapshot more.

It kills the sandbox and deletes the snapshots also when a step fails, and also after Ctrl-C.
So the files of the last sandbox go with it.
Put a result that must stay on a volume.
`results` also gives the result of each step.

Each snapshot of one task carries the metadata `boxfork.run_steps`.
The cleanup deletes each snapshot with the mark of its own task, also one whose identifier it never read.
One case can leave a snapshot although the cleanup gives no error: Ctrl-C during a save.
The daemon finishes a save also when its caller hung up.
It can record that snapshot after the cleanup read the list.

Then the mark is how you find it.
Look in `Snapshot.list()` for the key `boxfork.run_steps`, at a time when no task runs.
See [reference/python-sdk.md](reference/python-sdk.md#what-a-cleanup-that-fails-gives) for the code, and for what a cleanup that fails gives the caller.

The helper does the work of this program, which uses the SDK directly:

```python
from boxfork import BoxforkError, Sandbox

IMAGE = "python:3.12"
STEPS = [
    "mkdir -p /work && echo one >> /work/progress",
    "sleep 20 && echo two >> /work/progress",
    "echo three >> /work/progress",
]


def start(snapshot):
    """A new sandbox, with the files of the snapshot if there is one."""
    if snapshot is None:
        return Sandbox.create(IMAGE, timeout=3600)
    return Sandbox.create(snapshot=snapshot, timeout=3600)


def is_there(sandbox):
    """True if the sandbox still runs a command."""
    try:
        return sandbox.run("true").exit_code == 0
    except BoxforkError:
        return False


snapshots = []  # the last one has the files after the last step that completed
sandbox = start(None)
step = 0
new_starts = 0
try:
    while step < len(STEPS):
        print("step", step + 1, flush=True)
        try:
            result = sandbox.run(STEPS[step])
        except BoxforkError:
            if is_there(sandbox):
                raise  # the sandbox runs, so the error is about the command
            new_starts += 1
            if new_starts > 3:
                raise
            sandbox = start(snapshots[-1] if snapshots else None)
            continue  # run the same step again, from the files of the snapshot
        if result.exit_code != 0:
            raise SystemExit(f"step {step + 1} failed: {result.stderr}")
        snapshots.append(sandbox.snapshot())
        step += 1
    print(sandbox.run("cat /work/progress").stdout, end="")
    print("new starts:", new_starts)
finally:
    try:
        sandbox.kill()
    except BoxforkError:
        pass  # it ended already
    # A snapshot cannot be deleted while a sandbox that started from it runs.
    for snapshot in snapshots:
        snapshot.delete()
```

This example also ran as it is on gVisor. The container of its sandbox was stopped in the middle of step 2.
The program started a new sandbox from the snapshot of step 1, and did step 2 again and then step 3.
It printed `one`, `two`, `three` and `new starts: 1`.
It left no sandbox and no snapshot.

The helper does three things more.
It deletes a snapshot as soon as nothing needs it.
It gives the result of each step, and it cleans up after Ctrl-C.

A volume is the second way: files on a volume stay when the sandbox ends, and the next sandbox mounts the same volume.
Use it for results and for large data, such as the checkpoints of a model. [Volumes](#volumes) tells you how.

### What is not built yet

The daemon does not do this work for you yet. Issue [#137](https://github.com/mvplab-ai/boxfork/issues/137) has the plan:

- A record of a sandbox that ended, with the reason ([#130](https://github.com/mvplab-ai/boxfork/issues/130)).
- A job that runs without its client, with its output and its exit status ([#131](https://github.com/mvplab-ai/boxfork/issues/131)).
- Snapshots on a schedule ([#132](https://github.com/mvplab-ai/boxfork/issues/132)), and a sandbox that comes back from the last one ([#133](https://github.com/mvplab-ai/boxfork/issues/133)).
- A timeout that does not end a sandbox in the middle of a task ([#134](https://github.com/mvplab-ai/boxfork/issues/134)).
- A proof of a sandbox that runs for days ([#136](https://github.com/mvplab-ai/boxfork/issues/136)). No sandbox of boxfork ran for longer than hours in a test.

The helper of the Python SDK is built ([#135](https://github.com/mvplab-ai/boxfork/issues/135)): `run_steps` above.
The TypeScript SDK does not have it.

## What a sandbox can reach

A sandbox often runs code that you do not trust, so it is important to know what it can reach on the network.
This list gives each destination and the rule for it:

- **The internet.** A sandbox can reach the internet, unless you created it with the network off (`--no-network`).
- **Not the other sandboxes, on Docker.** On Docker, a sandbox cannot reach the other sandboxes.
  Podman does not support this setting, and `boxfork info` shows which of the two applies.
- **Not the metadata service of the cloud.** On a cloud machine, this service is at `169.254.169.254`.
  It gives the start-up script of the machine to each program that asks.
  If the machine has a role or a service account, the service also gives credentials for it.
  The daemon keeps sandboxes away from the service with a rule in the firewall of the machine.

  For this rule, the daemon must run as root on the machine on which Docker runs, and the installer sets it up in this way.
  `boxfork info` shows if the rule is in position.
  With `serve --block-metadata require`, the daemon does not start where it cannot set the rule.
  With this option, the daemon also does not put a sandbox on the network where it cannot set the rule.

  The daemon cannot set the rule when it runs as a container or on Podman.
  [install.md](install.md#the-clouds-metadata-service) tells you what to do then.

  The rule applies to the traffic that the machine forwards to the cloud.
  A program that gives credentials can run on the machine itself and answer at such an address.
  The agent on an Amazon ECS instance is an example.
  Such a program is a service of the machine itself, and the last item of this list applies to it.
- **Names resolve.** Under gVisor, a sandbox cannot reach the built-in name server of Docker.
  Thus the daemon gives each sandbox the name servers that Docker itself asks.
  Where Docker asks a name server that a sandbox cannot reach, the daemon gives the name servers of the machine.
  A default Ubuntu machine is such a machine, because its name server is the stub of systemd-resolved at `127.0.0.53`.
  `serve --dns <address>` gives different name servers.
- **The services of the machine itself.** A sandbox can reach these services where they listen on more than `127.0.0.1`, because for a sandbox the machine is one hop away.
  This includes the boxfork API when the daemon serves it to other machines, but the API still asks for the API key.

## What it does not do yet

boxfork has these limits now:

- A snapshot or a fork contains files, not processes that run.
  It also does not contain the data in memory (`/dev/shm`) or a directory that the image keeps in a volume of its own.
  A snapshot lists these paths as `excluded_paths`.
- Volumes have no size limit.
- A model that has the tools above cannot create or mount a volume.
  The person or the program that creates the sandbox sets up the volumes.
- One daemon serves one engine on one machine.
  Kubernetes runs sandboxes on many machines, and `boxfork-control` puts many daemons or clusters behind one address.
  [install.md](install.md#on-kubernetes), [k3s.md](k3s.md) and [clusters.md](clusters.md) tell you how.
  GPU nodes on Kubernetes are not proven, and a managed cluster such as EKS or GKE is not proven.
  `boxfork-control` on two real machines is not proven.
- The daemon keeps no record of a sandbox that ended, follows no job for you, and brings no sandbox back.
  [Long tasks](#long-tasks-and-a-sandbox-that-ends-in-the-middle-of-one) gives what you can do now, and issue [#137](https://github.com/mvplab-ai/boxfork/issues/137) has the plan.
- You cannot run Docker in a sandbox.
- The daemon has one API key, so each client of the daemon sees all sandboxes.

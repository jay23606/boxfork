# boxfork-openenv

A provider of [OpenEnv](https://github.com/huggingface/OpenEnv) that runs each environment in a boxfork sandbox.

An environment of OpenEnv is a container image.
Its server answers `reset`, `step` and `state` over HTTP and over a WebSocket on port 8000.
A trainer such as TRL or SkyRL talks to that server through a client of OpenEnv.

This package gives OpenEnv a provider that starts the image as a sandbox on your own machines.
The sandbox runs under the isolation of the daemon, gVisor where the daemon has it.
The daemon opens no network connection into a sandbox and no port of the host.
The one way in is the port bridge, which gives the trainer a local port on `127.0.0.1` of its own machine.

That local port carries the bytes of the environment and it asks for no key.
So every process and every user of that machine reaches the environment while the forward is open.
A shared machine is thus a machine where somebody else can drive your environment.

## Install

```sh
pip install boxfork-openenv
```

The package needs Python 3.10 or a later version, which is what OpenEnv asks for.
It depends on `boxfork`, on `openenv` and on PyYAML.
The Python SDK of boxfork itself keeps no dependency.

**It needs boxfork 0.3 or a later version, the SDK and the daemon both.**
The provider reaches the server of the environment through the port bridge, which arrived in 0.3.
An SDK of 0.2 has no `Sandbox.forward`, and a daemon of 0.2 answers no port of a sandbox.
A sandbox that an earlier daemon made answers the code `helper_too_old`: make the sandbox again.

You also need a daemon. [install.md](https://github.com/mvplab-ai/boxfork/blob/main/docs/install.md) gives the one command that installs it.
The provider reads `$BOXFORK_URL` and `$BOXFORK_API_KEY`, and finds a daemon on your own machine without them.

## Use it

```python
from boxfork_openenv import BoxforkProvider
from envs.echo_env import EchoEnv

IMAGE = "registry.hf.space/openenv-echo-env:latest"

with EchoEnv.from_docker_image(IMAGE, provider=BoxforkProvider()).sync() as env:
    print(env.reset().observation)
    print(env.list_tools())
    print(env.call_tool("echo_message", message="hello"))
```

The echo environment serves tools, and `EchoEnv` of OpenEnv is `MCPToolClient` with nothing added, so `call_tool` is how a step reaches it.
An environment with an action of its own takes `env.step(ItsAction(...))` instead.

The same provider serves the asynchronous client:

```python
env = await EchoEnv.from_docker_image(IMAGE, provider=BoxforkProvider())
try:
    print((await env.reset()).observation)
finally:
    await env.close()
```

`close()` of the client, and the end of a `with` block, kill the sandbox.
A start that fails kills it too, and so does a wait that ends in a timeout, in a server that stopped, or in Ctrl-C.
One end is beyond a provider.
A run that `SIGKILL` stops runs no code of its own, so its sandboxes stay until their `timeout` ends them, four hours by default.
Give `timeout` a shorter life for a run that you must be able to kill that way.

## Many environments at the same time

One provider owns one sandbox, as the providers of OpenEnv for Modal and for Daytona do.
A trainer that runs 64 environments makes 64 providers, which is what `from_docker_image` does for each call.

A pool makes each create fast.
The daemon keeps sandboxes of one image started, and hands one out at once:

```python
from boxfork_openenv import BoxforkProvider, pooled_sandboxes

pool = pooled_sandboxes(IMAGE, 64).wait()
envs = [EchoEnv.from_docker_image(IMAGE, provider=BoxforkProvider()).sync()
        for _ in range(64)]
try:
    ...
finally:
    for env in envs:
        env.close()
    pool.delete()
```

Give the pool the same `cpus`, `memory_mb` and `network` that the providers ask for.
The daemon hands out a waiting sandbox only for a request of exactly that kind.
The provider never deletes a pool, because a pool outlives one environment.

## Train with TRL

[examples/trl_grpo.py](https://github.com/mvplab-ai/boxfork/blob/main/integrations/openenv/examples/trl_grpo.py) runs GRPO of TRL on the echo environment, with one sandbox for each rollout:

```sh
python3 examples/trl_grpo.py rollouts      # no model, no GPU
python3 examples/trl_grpo.py train         # GRPO with TRL
```

TRL takes an `environment_factory`, a callable that gives one environment for each rollout.
That argument reached TRL in 0.29.0, and TRL raises an `ImportError` for it on transformers older than 5.2.0.
TRL calls the feature experimental and warns that its API can change.

Three rules follow from the way TRL reads such an environment:

- **Every public method of the instance becomes a tool that the policy can call**, `reset` apart, and `get_reward` apart from TRL 1.8.0. TRL renders each one with `transformers.utils.get_json_schema`, which needs a type hint on every argument and a docstring with a line for every argument. A method without them stops the run before the first step.
- **A method whose name starts with `_` is not a tool.** The close of the environment needs that underscore. A public `close` is a tool, and the policy can then kill its own sandbox in the middle of a rollout.
- **TRL closes no environment.** No release that takes `environment_factory` has a hook for it. TRL 1.x keeps the instances in a pool and resets them for the next batch. The run owns the close, or every sandbox stays alive for the whole of its `timeout`.

Name the tool after the tool of the environment it passes the work to.
The policy reads one name in the observation that `reset` returns and another in the tool schema, and it will call the wrong one.

## Options

| Option | Default | Meaning |
|---|---|---|
| `image` | none | The image of the environment, for a caller that gives none to `start_container`. |
| `cmd` | from `openenv.yaml` | The command that starts the server in the sandbox. |
| `env_vars` | none | Environment variables for the command that starts the server. |
| `port` | asked of the sandbox | The port that the server listens on inside the sandbox. Left out, the provider reads `BOXFORK_PORT` in the sandbox, and it uses `8000` where that variable is not set. |
| `local_port` | a free port | The port of your machine that the forward listens on. |
| `timeout` | 4 hours | The life of the sandbox in seconds. `0` is a sandbox that never expires. |
| `cpus` | the default of the daemon | Cores for the sandbox. A daemon in the process isolation mode refuses a value. |
| `memory_mb` | the default of the daemon | Memory for the sandbox, in MiB. A daemon in the process isolation mode refuses a value. |
| `network` | `True` | `False` cuts the sandbox off from the network. |
| `pool` | none | Keep this many sandboxes of this kind started. Read the warning below. |
| `metadata` | none | Labels for the sandbox, which `boxfork ls` shows. |
| `ready_timeout` | 120 seconds | How long `wait_for_ready` waits when the caller gives no time. |
| `url`, `api_key` | the environment | The address of the daemon and the API key. |

`start_container` takes `image`, `port` and `env_vars`, which OpenEnv gives it, and these options of the table: `cmd`, `local_port`, `pool`, `timeout`, `cpus`, `memory_mb`, `network` and `metadata`.
It also takes `workers`, which `from_env` of OpenEnv lifts out of its own keyword arguments.
`workers=1` is the only number this provider serves, and the limits below say why.
`ready_timeout`, `url` and `api_key` belong to the constructor alone, and `start_container` refuses them.

**`pool=N` resizes a pool that exists, and leaves it running.**
The daemon keeps one pool for each kind of sandbox.
So `pool=N` changes the size of the pool of that kind, instead of making a second one.
A trainer that called `pooled_sandboxes(IMAGE, 64)` and also passes `pool=8` shrinks its own pool to 8.
The provider never deletes a pool, so N sandboxes keep running after the run.
Use `pooled_sandboxes` for a trainer, and `pool` only for one environment on its own.

## Where the environment variables go

The provider gives the variables to the command that starts the server.
It never puts them in the request that creates the sandbox.
`boxfork run --env` keeps the same rule. Two results follow:

- The daemon writes no variable of the caller to its state file.
- A pool can serve the sandbox. The daemon never hands out a waiting sandbox for a create that carries `env`.

They reach the server and every process that the server starts.
For a coding environment that includes the code which the server runs for the policy.
A container gives the same, and no more: a token in `env_vars` is a token that the image can read.

### What a failure reports, and what it hides

A failure of the start reports the last lines of the output of the server.
That output is the bytes of an image that you did not write, and it reaches your terminal and the log of your CI.
No message of the provider holds a value of `env_vars`.

The provider replaces, in that output:

- Each value that it put in the environment, matched exactly, longest value first.
- Each character that drives a terminal, such as an escape sequence that clears a screen. A newline and a tab stay.

It does not replace:

- A value that the server changed. A part of a value, a value in another form such as base64, and a value with anything between its characters all defeat the match.
- A value of one or two characters. Such a value, the `1` of `DEBUG=1` for example, replaces every place those characters appear. That makes the output hard to read and hides nothing.

The default is `network=True`, and a server with the network can send a token anywhere.
So the replacement matters for `network=False`, and for a log that other people read.
An environment whose image you do not trust is an environment whose output you do not publish.

## How it works

1. The provider creates a sandbox from the image of the environment.
2. It reads the `app` field of `/app/env/openenv.yaml` in the sandbox.
3. It finds the port of the server: `port`, or else `BOXFORK_PORT` of the sandbox, or else 8000.
4. It starts `python -m uvicorn <app> --host 127.0.0.1 --port <port>` in the background, with the variables of the caller.
5. It opens a forward to that port, and gives OpenEnv the local address.
6. `wait_for_ready` polls `/health` through the forward until the answer is 200.

The first process of a sandbox is the helper of boxfork, and not the `CMD` of the image.
Thus the provider starts the server itself. The providers of OpenEnv for Modal and for Daytona do the same.
[decisions.md](https://github.com/mvplab-ai/boxfork/blob/main/docs/decisions.md) records the port bridge as decision 26.

An image without `openenv.yaml` needs `cmd`:

```python
BoxforkProvider(cmd="cd /app && exec python -m uvicorn app:app --host 127.0.0.1 --port 8000")
```

## Limits

- **The provider cannot read the `CMD` of an image.** The daemon clears that `CMD` when it creates the sandbox, and its API reports no part of the configuration of an image. An image without `openenv.yaml` needs `cmd`.
- **One connection for each step costs one exec.** A client of OpenEnv keeps one WebSocket open, so it pays that cost one time. A client that opens a connection for each step pays about 10 ms for each step.
- **A control service and a cluster on Kubernetes refuse a forward.** They answer the code `unsupported`. Point the provider at the daemon of one machine.
- **The port of `openenv.yaml` is not read.** The provider uses `BOXFORK_PORT` of the sandbox or port 8000, and `port` asks for another one. The provider of OpenEnv for Modal reads that field no more than this one does.
- **The question for the port is one command, in the process isolation mode only.** Each start in a sandbox of that mode runs one command that reads `BOXFORK_PORT` and `TMPDIR`. A sandbox that is a container is asked nothing.
- **`port` means the port inside the sandbox.** For the provider for Docker of OpenEnv it means the port of the host that 8000 is mapped to. Here the local port is a different number, which `base_url` gives, and `local_port` asks for one.
- **One worker of uvicorn.** An environment of OpenEnv keeps the state of its episode in the process of its server. A second worker is thus a second episode, and a step of one session reaches the wrong one. `from_env(repo, provider=BoxforkProvider(), workers=2)` is refused with that reason. The provider for Docker of OpenEnv takes the number and ignores it.
- **A bridge does not go through an HTTP proxy.** A proxy that your machine names for the address of the daemon makes the forward fail. The poll of `/health` asks no proxy.
- **Each environment uses about 115 processes of the machine at its peak, measured.** One environment and its client took the machine from 424 processes to 538, and from 408 to 525 in a second run: 114 and 117 for the one. Eight from a pool took it from 432 to 1348, 114 for each. The sandbox with gVisor uses about 30, and the server, the shim of the engine and the forward use the rest. A machine with a limit of processes holds that many environments and no more.
- **A pool makes the create instant, and that concentrates the peak.** Without a pool the time of each create spreads the start of the servers out. With a pool every server starts at the same moment. Give the sandbox `memory_mb`, or start fewer environments at the same time, when a server stops with no output.

## With a daemon in the process isolation mode

A daemon with `--isolation process` makes no container. Each sandbox is a folder and a Linux user of its own, and all sandboxes share one loopback.
So each sandbox gets a range of TCP ports of its own, and `BOXFORK_PORT` in the sandbox names the first port of that range.
The provider reads that variable, and the server of the environment listens on that port.
The daemon refuses a port bridge to a port outside the range.

- The provider needs a daemon of a build that has this mode. An earlier daemon has no such mode, and its sandboxes have no `BOXFORK_PORT`.
- A sandbox of the mode has no image: it runs the programs of the container that the daemon runs in.
  So run the daemon in a container of the image of the environment, and give the provider the image `process:local`.
- The provider sends no `cpus` and no `memory_mb` unless you give them, and such a daemon refuses both.
- A sandbox of the mode writes only in its own folder, and not in the `/tmp` of the machine.
  So the provider asks the sandbox in one command for its port and for the directory of `TMPDIR`.
  The server writes its output in that directory.
  A sandbox that is a container is asked nothing: it keeps port 8000 and `/tmp`.
- A sandbox of the mode gets `PATH`, `LD_LIBRARY_PATH` and the `NVIDIA_*` and `CUDA_*` variables of the daemon, which runs in the container of the image.
  So the provider needs no `PATH` from you. Start the daemon with `--pass-env` for each other variable of the image that the server needs.
  For the echo environment that is `--pass-env PYTHONPATH`.
- [security.md](https://github.com/mvplab-ai/boxfork/blob/main/docs/security.md#the-process-isolation-mode) gives what the mode does not protect. Run only environments that you trust in it.

[openenv-process.sh](https://github.com/mvplab-ai/boxfork/blob/main/scripts/proof/openenv-process.sh) measures this shape.
It runs a daemon of the mode in a container of the image of the echo environment, with the default rights of Docker.
It starts many environments at the same time through the provider, each on a port of the range of its own sandbox.
It kills the daemon and starts it again in the middle of their work, and the environments step again.
Three runs on one machine, kernel 7.1.8 on arm64.
In the run of 16 environments the provider got no variable: the daemon gave `PATH`, and `PYTHONPATH` with `--pass-env`.

| What | 8 environments, 3 episodes | 16 environments, 5 episodes | 8 environments, 2 episodes, the image as its own client |
|---|---|---|---|
| The start of one environment, all at the same time | 5.18 s, at most 5.20 s | 8.71 s, at most 9.67 s | 5.18 s, at most 5.22 s |
| Steps each second, all environments together | 174.1 | 320.9 | 175.3 |
| Steps before the restart of the daemon, and after it | 72 and 72 | 240 and 240 | 48 and 48 |
| The environments that stepped on with their client after the restart | 8 of 8 | 16 of 16 | 8 of 8 |

The start of an environment is most of all the start of its server of Python in the sandbox.
The job "a provider of OpenEnv" of CI runs this script as well.

## The numbers of one machine

Two runs of [openenv.sh](https://github.com/mvplab-ai/boxfork/blob/main/scripts/proof/openenv.sh), with 8 environments and 3 episodes each, on the same machine at different times:

| What | Without a pool | With a pool |
|---|---|---|
| The create of one sandbox, 8 at the same time | 0.26 to 0.27 s | 0.01 s |
| The start of one environment, 8 at the same time | 15.4 to 24.5 s | 16.3 to 25.7 s |
| Steps each second, 8 environments, in the episodes | 30 to 39 | 32 to 53 |

One environment on its own started in 7.4 s and in 11.9 s, and one episode of three steps took 0.16 s.
At its peak it took the machine from 424 to 538 processes, and from 408 to 525.

Read these as runs of one machine and not as a law.
Only the create is steady; the rest moves with whatever else the machine does, and the two runs above differ by half.

The machine: arm64, 9 cores, 11.9 GB of memory, gVisor (`runsc release-20261130.0`), docker 29.10.1.
It is itself a container with `pids.max = 2048`, which is what holds the run to about 14 environments.
The image is a local arm64 build of the echo environment of OpenEnv, 1.6 GB, because the image that OpenEnv publishes is amd64.

A pool removes the start of the container, which is the whole 0.26 s of the create.
It does not make the server of the environment start quicker, and that server is the rest of the 15 s.
The server imports FastAPI, Gradio and OpenEnv before it answers.
So a pool helps a short episode much more than it helps a cold start of a trainer.

Four runs of the steps each second gave 41.0, 45.8, 39.3 and 30.2 without a pool, and 34.2, 33.4, 52.7 and 32.2 with one.

## Not proven

- One live proof ran: [openenv.sh](https://github.com/mvplab-ai/boxfork/blob/main/scripts/proof/openenv.sh) with the echo environment of OpenEnv, under gVisor on arm64. The other environments of OpenEnv are not tested.
- The image that OpenEnv publishes for the echo environment is amd64 only. The proof builds the same environment for arm64 from the published Space.
- A GPU for an environment is not tested. `BoxforkProvider` takes no `gpu` option at this time.
- The provider runs against the daemon of one machine. A control service is not tested, and a forward through one is refused.
- `train` of [examples/trl_grpo.py](https://github.com/mvplab-ai/boxfork/blob/main/integrations/openenv/examples/trl_grpo.py) ran for one optimiser step on a CPU. It used `Qwen/Qwen2.5-0.5B-Instruct`, trl 1.19.0 and transformers 5.27.0, against the real API of the daemon on the engine in memory of `make testserver`. The policy called the tool, the environment answered, and the reward of the rollout came from that answer. A GPU, vLLM, a run of many steps, and the example against a container engine are not tested.
- The sandboxes of that engine are ordinary processes of one machine and share its network. So the two environments of that run reached one server through two forwards. [openenv.sh](https://github.com/mvplab-ai/boxfork/blob/main/scripts/proof/openenv.sh) proves many environments with a server of their own, under gVisor. It drives the client of OpenEnv and not the example.
- The reward of an echo is 1 for every well formed call. A group whose rollouts all call the tool thus has no spread of reward, and the step moves no weight. The example proves the path and not a task to learn from.
- The floor of `trl>=0.29` comes from reading every wheel from 0.24.0 to 1.19.0. The run itself used trl 1.19.0.

## Tests

```sh
make testserver              # the real API of the daemon on an engine in memory
make test-openenv            # the tests of this package
```

The tests of the package are not a part of `make test`.
They need the `openenv` package from PyPI, and Python 3.10. The required jobs of CI have neither.
[testing.md](https://github.com/mvplab-ai/boxfork/blob/main/docs/testing.md) gives the jobs of CI and the checks of each one.

## Licence

Apache-2.0, as the rest of boxfork. OpenEnv is BSD-3-Clause.

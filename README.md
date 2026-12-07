# boxfork

[![fast](https://github.com/mvplab-ai/boxfork/actions/workflows/fast.yml/badge.svg?branch=main)](https://github.com/mvplab-ai/boxfork/actions/workflows/fast.yml)
[![e2e](https://github.com/mvplab-ai/boxfork/actions/workflows/e2e.yml/badge.svg?branch=main)](https://github.com/mvplab-ai/boxfork/actions/workflows/e2e.yml)
[![release](https://img.shields.io/github/v/release/mvplab-ai/boxfork)](https://github.com/mvplab-ai/boxfork/releases/latest)
[![PyPI](https://img.shields.io/pypi/v/boxfork)](https://pypi.org/project/boxfork/)
[![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

**The open-source AI sandbox for agents: CPU and GPU sandboxes that you can snapshot and fork, on your own machine.**

[![A fork: one sandbox becomes two sandboxes with the same files](site/public/media/boxfork-fork.gif)](https://boxfork.dev/)

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh   # on a Linux machine
pip install boxfork                                                                             # the Python SDK
```

```python
from boxfork import Sandbox

with Sandbox.create("python:3.12", gpu=1) as sbx:
    sbx.files.write("/work/train.py", code)
    print(sbx.run("python3 /work/train.py").stdout)
    copies = sbx.fork(4)          # four sandboxes with the same files
```

Watch [how boxfork works](https://boxfork.dev/) in 84 seconds, and read the documentation at [boxfork.dev](https://boxfork.dev/).
The [quickstart](https://boxfork.dev/start/quickstart/) takes 5 minutes.

If boxfork is useful to you, give the repository a star. A star helps other people to find the project.

An AI agent writes code, and then it must run that code.
boxfork gives the agent an isolated Linux sandbox for that code.
One binary changes a Linux machine into a sandbox service, with a whole GPU for each sandbox that needs one.
Your code and your data stay on your machine.

boxfork gives the same kind of agent sandbox as hosted services such as E2B, Modal and Daytona, but you run it yourself.
The name tells you what it does: a box, which is the sandbox, that you can fork.

## Why boxfork is important

AI agents do more than write text.
They install packages, run tests, change files and train models.
The code that a model writes can be incorrect, and a prompt from an attacker can make it hostile.

Thus an agent must run its code on a machine that it can damage without risk to your data.
This machine is a sandbox.
An agent that trains or runs a model also needs a GPU in its sandbox.

A team that needs sandboxes has two usual choices today, and each choice has a cost:

- **A hosted sandbox service.** The service runs your code and your data on the computers of a different company.
  You pay a price for the time that you use.
  You cannot run the service in your own network.
- **A sandbox platform that you run yourself.** The open-source platforms that we examined need a cluster and many components, or they give no GPU.

boxfork is a third choice:

| | Hosted service | Platform that you run yourself | boxfork |
|---|---|---|---|
| Where your code and data go | To the computers of the provider | To your machines | To your machine |
| What you set up | An account | Often a cluster and many components | One binary on one Linux machine |
| GPU | It depends on the service | It depends on the platform | One whole GPU for each sandbox, with a check |
| What you pay | A price for the time that you use | Your machines | Your machine, with no markup |
| A private network with no internet | Not possible | Possible | Possible |

## What boxfork gives you

- **One binary and one command.** There is no Kubernetes, no database and no account.
  On a Linux machine, the installer sets up gVisor and the service.
- **Strong isolation.** Each sandbox runs under [gVisor](https://gvisor.dev).
  gVisor gives each sandbox a kernel of its own that runs as a program.
  The system calls of the code in a sandbox go to that kernel, not to the kernel of your machine.
- **CPU and GPU in one API.** `gpu=1` gives a sandbox a whole NVIDIA GPU.
  The daemon makes sure that the sandbox sees its own GPU and no other GPU.
  If you turn it on, a sandbox that stays idle releases its GPU for other sandboxes.
- **Snapshot and fork.** Prepare an environment one time, then copy it.
  An agent can try ten solutions in parallel from the same state.
  A training run can start many episodes from one snapshot.
- **Fast.** A pool keeps sandboxes started, so a create took 1.5 ms.
  A command after the first command in a sandbox took 4 ms.
  These are medians from our test machine, which is slow and nested ([measurements](docs/performance.md)).
- **Any model and any agent.** Agent apps connect through MCP.
  Models that call tools get plain JSON Schema tool definitions.
  The tool kit gives them in the formats of OpenAI-compatible APIs such as GLM and DeepSeek, of the Anthropic API and of the Gemini API.
  Programs use the Python SDK or the HTTP API.
  The daemon itself never calls a model.
- **Any cloud.** boxfork runs on each Linux machine that has Docker.
  This includes AWS, Google Cloud, a GPU cloud and a server in your office.
  There are guides for [AWS](docs/aws.md) and [Google Cloud](docs/gcp.md).
- **Free and open.** The licence is Apache-2.0.
  There is no account, no licence key and no telemetry.

## Who it is for

- Teams that must keep their code and data in their own network.
- Builders of agents that need a GPU in the sandbox, to run a model, to fine-tune it or to train it.
- Reinforcement learning and evaluation, where many identical RL environments start from one snapshot.
- Persons who own or rent a GPU machine and want their agents to use all of it.
- Persons who need a safe place to run code that they do not trust, with no AI at all.

## How it works

```text
   Your agent, program or terminal
   Python SDK · CLI · MCP server · HTTP API
                     │
                     │  HTTP, with the API key
                     ▼
   ┌───────────────────────────────────────────┐
   │ boxfork daemon: one Go binary            │
   │ sandboxes · snapshots · pools · volumes   │
   │ GPU allocator · timeouts · one state file │
   └───────────────────────────────────────────┘
                     │
                     │  Docker Engine API
                     ▼
   Docker with gVisor, on one Linux machine
   ┌────────────┐   ┌────────────┐   ┌────────────┐
   │ sandbox    │   │ sandbox    │   │ fork of a  │
   │ + helper   │   │ + helper   │   │ snapshot   │
   │            │   │ + 1 GPU    │   │ + helper   │
   └────────────┘   └────────────┘   └────────────┘
```

- The daemon is the only process that runs all the time.
  It keeps its state in one JSON file.
- The daemon puts a small helper program in each sandbox.
  The helper runs commands and moves files.
- The daemon starts the helper through the engine, and does not open a network connection into a sandbox.
  Thus you can use all functions of a sandbox that has no network.
- The CLI, the SDKs and the MCP server are clients of the same HTTP API.

[docs/architecture.md](docs/architecture.md) gives the full design.
[docs/decisions.md](docs/decisions.md) gives the reason for each important decision.

## Status

boxfork is new.
The six steps of version 1 are built, and tests show each of them:

- the core: sandboxes, commands, files, timeouts, pause and resume
- snapshot and fork
- the Python SDK, the TypeScript SDK, the CLI, the MCP server and the tool kit for any model
- the GPU checks, GPU health and the release of an idle GPU
- volumes and one model cache for all sandboxes
- the installer, with guides for AWS and Google Cloud

boxfork ran on Docker with gVisor on Ubuntu 24.04 (arm64) and on Podman on macOS.
It also ran on a Google Cloud VM (x86_64) with an NVIDIA L4. There, a GPU sandbox ran `nvidia-smi` and a CUDA program under gVisor.
Machines with more than one GPU and other GPU types are not proven. See [gcp.md](docs/gcp.md#what-ran-on-a-real-project).

The tool kit for models ran with one live model, GLM 5.4. Other models are not tested yet.

boxfork runs on one machine. The first step of Kubernetes support is built: a `Sandbox` resource, its operator and the API service.
The proof ran on one kind cluster with gVisor. See [the Kubernetes section of install.md](docs/install.md#on-kubernetes).

More than one boxfork daemon or Kubernetes cluster can join one control service, `boxfork-control`. You then use one address for all of them, and a label such as `region=eu` chooses where a sandbox runs. See [clusters.md](docs/clusters.md).
On Kubernetes, snapshots, forks and pools work too: a fork can start on another node. See [the Kubernetes section of install.md](docs/install.md#on-kubernetes).

The work on version 2 started.
Pools and the kept connection for commands are complete.
[ROADMAP.md](ROADMAP.md) gives each proof that remains and the work that comes next.
[What it does not do yet](docs/guide.md#what-it-does-not-do-yet) gives the limits of the current build.

## Quick start

### Install it on a Linux machine

On a Linux machine, one command installs gVisor and the service.
On a GPU machine, the command also installs the NVIDIA Container Toolkit.

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh
```

The command installs the latest release from [GitHub Releases](https://github.com/mvplab-ai/boxfork/releases).
[Verify a release](docs/install.md#verify-a-release) tells you how to make sure that the files are the files that the project built.
To build a release from the source:

```sh
make dist VERSION=0.1.0     # on a computer with Go 1.26 or later
scp dist/install.sh dist/boxfork-linux-amd64.tar.gz <user>@<machine>:
ssh <user>@<machine> sudo sh install.sh --from ./boxfork-linux-amd64.tar.gz
```

[docs/install.md](docs/install.md) tells you how to upgrade, how to use HTTPS, how to run the daemon as a container and how to remove boxfork.
The guides for [AWS](docs/aws.md) and [Google Cloud](docs/gcp.md) include a script that installs boxfork while a new machine starts.
We did not do the steps of these two guides on a real account.

### Run it from source

```sh
make build              # needs Go 1.26 or later
./bin/boxfork serve    # needs a running container engine
```

On the first start, the daemon prints an API key one time.
The daemon keeps the API key in the data directory.
The API listens on `127.0.0.1:7070`.
With `--tls-cert` and `--tls-key`, the daemon serves the API over HTTPS.

If gVisor (`runsc`) is installed, the sandboxes run under gVisor.
If gVisor is not installed, the sandboxes are plain containers, and the daemon tells you this.

**Caution:** Run only code that you trust in plain containers.

### Use it from a terminal

```sh
boxfork create --image python:3.12       # prints a sandbox id
boxfork exec <id> -- python3 -c 'print(6 * 7)'
boxfork cp ./data.csv <id>:/work/data.csv
boxfork fork <id> --count 3
boxfork kill <id>
```

### Use it from Python

```sh
pip install boxfork
```

```python
from boxfork import Sandbox

with Sandbox.create("python:3.12") as sbx:
    sbx.files.write("/work/hello.py", "print('hello')")
    print(sbx.run("python3 /work/hello.py").stdout)
```

The Python SDK is on [PyPI](https://pypi.org/project/boxfork/), and its source is in [sdk/python](sdk/python).
New features come to the Python SDK first.
The [TypeScript SDK](sdk/typescript) has all calls except the pool calls, and issue [#55](https://github.com/mvplab-ai/boxfork/issues/55) brings it level.

### Give it to an agent

An agent app that speaks MCP starts `boxfork mcp`.
In Claude Code, use this command:

```sh
claude mcp add boxfork -- boxfork mcp
```

All other MCP clients use the same command.
The agent gets a sandbox of its own on its first call.
When the agent disconnects, `boxfork mcp` removes the sandboxes that the agent started, unless you start it with `--keep`.

A model that calls tools gets the same tools as plain JSON Schema:

```python
from boxfork import Toolkit

with Toolkit() as kit:
    reply = client.chat.completions.create(model=..., messages=messages,
                                           tools=kit.tools("openai"))
    for call in reply.choices[0].message.tool_calls or []:
        messages.append(kit.run_tool_call(call).as_openai_message())
```

The [user guide](docs/guide.md#give-it-to-an-agent) gives the ten tools and the rules for the sandboxes of an agent.
The [tutorial](docs/tutorial.md) gives a full loop for a model, and a recorded run with GLM 5.4.

## Documentation

| Page | What it tells you |
|---|---|
| [docs/tutorial.md](docs/tutorial.md) | A tutorial, step by step: the first sandbox, snapshot and fork, Python, and a sandbox for an LLM |
| [docs/guide.md](docs/guide.md) | How to use pools, volumes, GPUs, agents and the network of a sandbox |
| [docs/install.md](docs/install.md) | How to install, upgrade and remove boxfork, and how to use HTTPS |
| [docs/k3s.md](docs/k3s.md) | How to run boxfork on three Linux machines with k3s |
| [docs/reference/cli.md](docs/reference/cli.md) | Each command and flag of the CLI |
| [docs/reference/python-sdk.md](docs/reference/python-sdk.md) | Each call of the Python SDK |
| [docs/reference/http-api.md](docs/reference/http-api.md) | Each route, field and error code of the HTTP API |
| [docs/reference/mcp-and-tools.md](docs/reference/mcp-and-tools.md) | The MCP server and the tools for models |
| [docs/security.md](docs/security.md) | The threat model: what boxfork protects and what it does not protect |
| [docs/architecture.md](docs/architecture.md) | The parts of the system and how they work together |
| [docs/README.md](docs/README.md) | The index of all pages |

## Contribute

boxfork is new, so each contribution has a large effect now.
Each issue on GitHub gives the goal, the place in the code, the steps and the condition for done.

1. Read [CONTRIBUTING.md](CONTRIBUTING.md).
2. Set up your computer with [docs/development.md](docs/development.md).
3. Select an issue with the label [`good first issue`](https://github.com/mvplab-ai/boxfork/labels/good%20first%20issue), or an item from [ROADMAP.md](ROADMAP.md).
4. Write a comment on the issue, so that two persons do not do the same work.
5. Send a pull request.

These commands build boxfork and run all tests.
The tests do not need a container engine.

```sh
make build
make test    # Go, Python, TypeScript and installer tests
```

`make test` needs Go 1.26 or later, Python 3.9 or later and [Bun](https://bun.sh).
The first run installs the locked packages of the TypeScript SDK, and needs the network for that.

Do not open a public issue for a security problem.
[SECURITY.md](SECURITY.md) tells you how to send a private report.

## Licence

The licence is Apache-2.0.
See [LICENSE](LICENSE).

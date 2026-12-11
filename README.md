<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="site/src/assets/mark-dark.svg">
  <img src="site/src/assets/mark-light.svg" width="72" height="72" alt="The boxfork mark: a box with a line through it">
</picture>

# boxfork

**A sandbox for each agent. Fork it like a file.**<br>
[A self-hosted alternative to E2B, Modal and Daytona.](#boxfork-and-the-other-choices)

The open-source sandbox for AI agents.<br>
CPU and GPU sandboxes that you can snapshot and fork, on your own machine.

[![release](https://img.shields.io/github/v/release/mvplab-ai/boxfork)](https://github.com/mvplab-ai/boxfork/releases/latest)
[![PyPI](https://img.shields.io/pypi/v/boxfork)](https://pypi.org/project/boxfork/)
[![fast](https://github.com/mvplab-ai/boxfork/actions/workflows/fast.yml/badge.svg?branch=main)](https://github.com/mvplab-ai/boxfork/actions/workflows/fast.yml)
[![e2e](https://github.com/mvplab-ai/boxfork/actions/workflows/e2e.yml/badge.svg?branch=main)](https://github.com/mvplab-ai/boxfork/actions/workflows/e2e.yml)
[![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![stars](https://img.shields.io/github/stars/mvplab-ai/boxfork?style=flat)](https://github.com/mvplab-ai/boxfork/stargazers)

[Quickstart](https://boxfork.dev/start/quickstart/) ·
[Documentation](https://boxfork.dev/) ·
[Tutorial](docs/tutorial.md) ·
[Self-hosting](#self-hosting-for-the-person-who-runs-the-machine) ·
[Roadmap](ROADMAP.md) ·
[Discussions](https://github.com/mvplab-ai/boxfork/discussions)

[![A fork: one sandbox becomes two sandboxes with the same files](site/public/media/boxfork-fork.gif)](https://boxfork.dev/)

</div>

An AI agent writes code, and then it must run that code.
With boxfork, the agent gets an isolated Linux sandbox for that code, on a machine that you own.
One binary changes a Linux machine into a sandbox service.

The host is a Linux machine or a Linux VM.
The installer needs root, and it sets up gVisor.
On macOS, build from the source with `make build`.
The sandboxes are then plain containers, and gVisor does not run.
Run only code that you trust in those containers.

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh   # on a Linux machine
pip install boxfork                                                                             # the Python SDK
```

Your laptop needs only a client. A release has the program `boxfork` for Linux only.
On macOS, `pip install boxfork` gives the Python SDK, but the CLI and `boxfork mcp` need a build from the source with Go.
[Which machine needs what](docs/self-hosting.md#which-machine-needs-what) gives each part.

```python
from boxfork import Sandbox

with Sandbox.create("python:3.12") as sbx:
    sbx.files.write("/work/hello.py", "print('hello')")
    print(sbx.run("python3 /work/hello.py").stdout)
    copies = sbx.fork(2)          # two sandboxes with the same files
```

On a host with one free NVIDIA GPU, the same call takes `gpu=1`:

```python
with Sandbox.create("python:3.12", gpu=1) as sbx: print(sbx.run("python3 -c 'print(6 * 7)'").stdout)
```

> **If boxfork is useful to you, give the repository a star.** A star helps other people to find the project.

## Why boxfork

AI agents install packages, run tests, change files and train models.
The code that a model writes can be incorrect, and a prompt from an attacker can make it hostile.
Thus an agent must run its code on a machine that it can damage without risk to your data.

Today that machine is your laptop, or the computers of a hosted sandbox service.
A third choice is boxfork: the same kind of sandbox as E2B, Modal and Daytona give, on your own machine.
The name tells you what it does: a box, which is the sandbox, that you can fork.

## What you get

| Sandboxes | Speed and size |
|---|---|
| **Fork a sandbox that runs.** Prepare an environment one time, then copy it. An agent can try four solutions in parallel from the same state. | **A new sandbox in 1.5 ms.** A pool keeps sandboxes started. A command in a sandbox took 4 ms. |
| **Strong isolation.** Each sandbox runs under [gVisor](https://gvisor.dev), which gives it a kernel of its own in user space. [Security model](#security-model) says what that protects. | **A whole GPU for a sandbox.** `gpu=1` gives an NVIDIA GPU, with a check when the sandbox starts. |
| **One binary.** There is no Kubernetes, no database and no account. One command installs it. | **Kubernetes, when one machine is too small.** An operator moves sandboxes with their files when a node drains. |
| **Reset for RL.** `sandbox.reset(snapshot)` puts the files back in 64 ms from a pool, with the same ID. | **Free and open.** The licence is Apache-2.0. There is no licence key and no telemetry. |

## What people do with it

| Job | Command | Measured time |
|---|---|---|
| Put a coding agent in a fresh sandbox, with a copy of your project | `boxfork run --env ANTHROPIC_API_KEY claude` | Not measured |
| Give a sandbox to Claude Code or a different MCP client | `claude mcp add boxfork -- boxfork mcp` | Not measured |
| Prepare one environment, then copy it for tries in parallel | `boxfork fork <sandbox> --count 4` | About 490 ms for a fork into one copy |
| Put a sandbox back to a snapshot between two episodes of reinforcement learning | `boxfork reset <sandbox> <snapshot>` | 64 ms from a pool of the snapshot, 168 ms without a pool |
| Run a job on a whole NVIDIA GPU | `boxfork create --gpu 1` | 452 ms to start, in one run on an NVIDIA L4 |

The times of the reset are medians from one slow test machine, a virtual machine in a second virtual machine.
They show the relation between two paths, not the speed of a server.
The time of the fork is one early run on that machine. The GPU time is one run on Google Cloud. [docs/performance.md](docs/performance.md) gives the method.

## Works with

| You use | How boxfork connects |
|---|---|
| **A coding agent in a sandbox** | `boxfork run claude` puts Claude Code, or the Codex CLI, in a fresh sandbox with a copy of this directory. |
| **Claude Code, Cursor and other MCP clients** | `claude mcp add boxfork -- boxfork mcp`. All other MCP clients start the same command. |
| **A model that calls tools** | The tool kit gives the tools in the formats of OpenAI-compatible APIs, of the Anthropic API and of the Gemini API. |
| **Python** | `pip install boxfork`. There is a client with threads and a client for `asyncio`. |
| **TypeScript** | The [TypeScript SDK](sdk/typescript) in this repository. |
| **A terminal or a different language** | The `boxfork` CLI and a plain [HTTP API](docs/reference/http-api.md). |
| **OpenEnv, TRL and SkyRL** | `pip install boxfork-openenv` gives OpenEnv a provider, so each environment of a training run is a sandbox. See [integrations/openenv](integrations/openenv). |
| **Kubernetes** | A Helm chart, an operator and a `Sandbox` resource. See [install.md](docs/install.md#on-kubernetes). |

The daemon itself never calls a model.
CI tests the MCP server with a scripted MCP client, and the tool kit with a scripted model.
The tool kit also ran with one live model, GLM 5.4. Other models and agent apps are not tested yet.

## boxfork and the other choices

| | Hosted service | Platform that you run yourself | boxfork |
|---|---|---|---|
| Where your code and data go | To the computers of the provider | To your machines | To your machine |
| What you set up | An account | Often a cluster and many components | One binary on one Linux machine |
| GPU | It depends on the service | It depends on the platform | One whole GPU for each sandbox, with a check |
| What you pay | A price for the time that you use | Your machines | Your machine, with no markup |
| A private network with no internet | Not possible | Possible | Possible |

The hosted services are more mature, and they do more.
Use boxfork when your code and data must stay on your machines, or when you already have the machines.

## The numbers

| Operation | Time |
|---|---|
| Create a sandbox | 139 ms. 1.5 ms from a pool. |
| Run a command | 4 ms, after the first command in the sandbox |
| Reset to a snapshot | 168 ms. 64 ms from a pool. |
| Fork into one copy | About 490 ms |
| Start a GPU sandbox, NVIDIA L4 | 452 ms |
| Move 4 sandboxes off a Kubernetes node that drains | 15 seconds, and no write was lost |

These are medians from our test machine, which is slow and nested.
[docs/performance.md](docs/performance.md) gives the method and each measurement.

## How it works

<p align="center">
  <img src="site/public/media/architecture.svg" width="820" alt="Your agent, program or terminal talks to the boxfork daemon over HTTP. The daemon controls Docker with gVisor on one Linux machine. Each sandbox has a helper.">
</p>

- The daemon is the only process that runs all the time. It keeps its state in one JSON file.
- The daemon puts a small helper program in each sandbox. The helper runs commands and moves files.
- The daemon does not open a network connection into a sandbox. Thus a sandbox with no network has all functions.
- The CLI, the SDKs and the MCP server are clients of the same HTTP API.

[docs/architecture.md](docs/architecture.md) gives the full design.
[docs/decisions.md](docs/decisions.md) gives the reason for each important decision.
[docs/security.md](docs/security.md) gives what boxfork protects and what it does not protect.

## Security model

A sandbox runs code that nobody trusts. This is what stands between that code and your machine, and what does not:

- **gVisor is a kernel in user space, not a virtual machine.** Each sandbox has a kernel of its own that runs as a program. That kernel takes each system call of the sandbox, and no call goes directly to the kernel of your machine.
- **A way out needs more than one defect.** Code that breaks the kernel of gVisor is in a process that gVisor limits to a small set of system calls. To get further, such code needs a second defect, in the kernel of your machine. [The security model of gVisor](https://gvisor.dev/docs/architecture_guide/security/) gives the design.
- **boxfork adds limits of its own.** A sandbox gets no path of the host, no published port and no privileged mode. The daemon checks for each sandbox that the engine used gVisor. On Docker on Linux, a sandbox cannot reach a different sandbox.
- **Without gVisor, a sandbox is a plain container.** This is the case on macOS, and on Linux when `runsc` is not installed. A defect in the kernel is then a way out. Start the daemon with `--isolation gvisor`, and it refuses to run without gVisor.
- **On a machine where no container can be made, `--isolation process` makes none.** A sandbox is then a folder and a Linux user of its own, kept apart by that user, Landlock and a seccomp filter. It is for your own code, `--isolation auto` never selects it, and [docs/security.md](docs/security.md#the-process-isolation-mode) gives each gap of it.
- **Some things are not protected.** gVisor does not stop an attack through a side channel of the hardware. A sandbox with a GPU sends calls to the NVIDIA driver in the kernel of your machine. A sandbox with a network can reach the internet, and the API has one key for all clients.
- **For code that nobody trusts on a machine with other tenants,** give each tenant a machine of its own. A microVM backend with a kernel for each sandbox on virtual hardware is planned and not built ([#37](https://github.com/mvplab-ai/boxfork/issues/37)).

No sandbox is proven to have no defect, and nobody from outside the project examined boxfork yet.
The page [docs/security.md](docs/security.md) gives each boundary, the full list of gaps and how to keep gVisor current.
Issue [#124](https://github.com/mvplab-ai/boxfork/issues/124) is the plan to close the gaps and to prove the boundary by attack.

## Quick start

The [quickstart](https://boxfork.dev/start/quickstart/) takes 5 minutes.

### Install it on a Linux machine

One command installs gVisor and the service.
On a GPU machine, the command also installs the NVIDIA Container Toolkit.

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh
export BOXFORK_API_KEY="$(sudo cat /var/lib/boxfork/api-key)"
boxfork info
```

The section [Self-hosting](#self-hosting-for-the-person-who-runs-the-machine) below tells you how to reach the API from your own computer, and how to upgrade and remove boxfork.

### Use it from a terminal

On the Linux machine, the installer put `boxfork` on the `PATH`. On macOS, build it with `make build`, because no release has it for macOS.

```sh
boxfork create --image python:3.12       # prints a sandbox id
boxfork exec <id> -- python3 -c 'print(6 * 7)'
boxfork shell <id>                       # a terminal in the sandbox
boxfork port-forward <id> 8080:8000      # a local port for a port in the sandbox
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

One command puts a coding agent in a sandbox with a copy of this directory:

```sh
export ANTHROPIC_API_KEY=...
boxfork run --env ANTHROPIC_API_KEY claude
```

The agent works in `/work` of the sandbox, so your own directory does not change.
The sandbox lives four hours, and `--timeout` asks for another time.
At the end the command says where the work is, and `--out ./work` brings it back.
The copy out makes directories and regular files only, and it leaves each git repository of the sandbox behind.
The recipe `codex` does the same for the OpenAI Codex CLI, with `OPENAI_API_KEY`.
The [user guide](docs/guide.md#run-a-coding-agent-in-a-sandbox) gives the recipes and each rule.

An agent app that speaks MCP starts `boxfork mcp`.
In Claude Code, use this command:

```sh
claude mcp add boxfork -- boxfork mcp
```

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

<details>
<summary><b>Run it from the source, also on a Mac</b></summary>

```sh
make build              # needs Go 1.26 or later
./bin/boxfork serve    # needs a running container engine
```

On the first start, the daemon prints an API key one time.
The API listens on `127.0.0.1:7070`.

On macOS, gVisor does not run, so each sandbox is a plain container.
On Linux, the sandboxes run under gVisor when `runsc` is installed.
When it is not installed, the sandboxes are plain containers, and the daemon tells you this.

**Caution:** Run only code that you trust in plain containers.

</details>

## Status

boxfork is new. The first release was on 6 December 2026. [CHANGELOG.md](CHANGELOG.md) gives the changes of each release.

**Built and proven**

- The core on one machine: sandboxes, commands, files, timeouts, snapshot, fork, reset, pools and volumes.
- The Python SDK, the TypeScript SDK, the CLI, the MCP server and the tool kit for any model.
- A coding agent in a sandbox with `boxfork run`, a terminal with `boxfork shell`, and a port of a sandbox through the API with `boxfork port-forward`.
- A provider of [OpenEnv](https://github.com/huggingface/OpenEnv): the client of OpenEnv ran an environment in a sandbox under gVisor ([integrations/openenv](integrations/openenv)).
- A long task that continues after its sandbox ended: `run_steps` in the Python SDK saves the files after each step ([guide.md](docs/guide.md#long-tasks-and-a-sandbox-that-ends-in-the-middle-of-one)).
- A GPU sandbox: `nvidia-smi` and a CUDA program ran under gVisor on an NVIDIA L4 on Google Cloud ([gcp.md](docs/gcp.md#what-ran-on-a-real-project)).
- Kubernetes: the operator, snapshots, forks, pools and the move of sandboxes when a node drains.
- More than one daemon or cluster behind one address, with `boxfork-control` ([clusters.md](docs/clusters.md)).
- For each pull request, CI installs boxfork with gVisor on a new machine and runs about 300 end-to-end checks ([testing.md](docs/testing.md#what-ci-runs)).
- Each release installs on x86_64 and on arm64 before it is published.
- A container that you rent, with `--isolation process`. Use release 0.4.1 or later, because 0.4.0 had the two defects below.
  A sandbox is a folder and a Linux user of its own, kept apart by Landlock and a seccomp filter. It is for your own code.
- The proof script of `--isolation process` ran by hand in a container with the default rights of Docker, on one arm64 machine. CI runs it in such a container on x86_64 runners. Environments of OpenEnv ran there ([security.md](docs/security.md#the-process-isolation-mode)).
- Release 0.4.0 of `--isolation process` in a GPU container that Runpod rents, on kernel 6.8: 232 of 233 checks passed ([#156](https://github.com/mvplab-ai/boxfork/issues/156)).
  The run found two defects. A sandbox did not get the use of its GPU, and the first sandbox got the user of an account of the image.
  Release 0.4.1 corrects both.
- The build of 0.4.1 in a Pod of Runpod with two NVIDIA A40: 251 checks passed.
  There each GPU sandbox used its own GPU and was refused the other.

**Not proven yet**

- Machines with more than one GPU, and GPU types other than the L4, with a container. The process isolation mode ran on two NVIDIA A40.
- GPU nodes on Kubernetes, and a managed cluster such as EKS or GKE.
- The tool kit with models other than GLM 5.4.
- `--isolation process` on a kernel with a Landlock ABI below 4, with MIG, and on arm64 with a GPU ([#156](https://github.com/mvplab-ai/boxfork/issues/156)).
  Also the provider of OpenEnv in a rented container.
  Also in a pod of Kubernetes without privileges, and on a runner of a build service.

[ROADMAP.md](ROADMAP.md) gives each proof that remains and the work that comes next.
[What it does not do yet](docs/guide.md#what-it-does-not-do-yet) gives the limits of the current build.

## Roadmap

| When | What |
|---|---|
| **Now** | Reinforcement learning: the provider of OpenEnv is built. Next are a few hundred environments on one cluster ([#100](https://github.com/mvplab-ai/boxfork/issues/100)), and the port bridge on Kubernetes ([#99](https://github.com/mvplab-ai/boxfork/issues/99)) |
| **Now** | Security hardening: people try to break a sandbox, and they do not get through ([#124](https://github.com/mvplab-ai/boxfork/issues/124)). It starts with a plain statement of the isolation ([#105](https://github.com/mvplab-ai/boxfork/issues/105)), safe defaults ([#111](https://github.com/mvplab-ai/boxfork/issues/111)) and an attack suite in CI ([#120](https://github.com/mvplab-ai/boxfork/issues/120)) |
| **Next** | An allowlist for the network of a sandbox ([#106](https://github.com/mvplab-ai/boxfork/issues/106)), and an audit log ([#107](https://github.com/mvplab-ai/boxfork/issues/107)) |
| **Next** | Long-running sandboxes: a task continues after its sandbox ended, and the client learns why it ended ([#137](https://github.com/mvplab-ai/boxfork/issues/137)) |
| **Next** | A trusted isolation level for your own code ([#16](https://github.com/mvplab-ai/boxfork/issues/16)), and one GPU for many sandboxes ([#17](https://github.com/mvplab-ai/boxfork/issues/17)) |
| **Next** | Adapters for agent frameworks ([#73](https://github.com/mvplab-ai/boxfork/issues/73)), and the TypeScript SDK level with Python ([#55](https://github.com/mvplab-ai/boxfork/issues/55)) |
| **Next** | The CLI for macOS ([#150](https://github.com/mvplab-ai/boxfork/issues/150)), a plugin for coding agents ([#151](https://github.com/mvplab-ai/boxfork/issues/151)), and an OpenAPI file of the API ([#152](https://github.com/mvplab-ai/boxfork/issues/152)) |
| **Later** | A microVM backend, for a kernel of its own for each sandbox and for snapshots that keep memory and processes ([#37](https://github.com/mvplab-ai/boxfork/issues/37)) |

[ROADMAP.md](ROADMAP.md) has the full list, with an issue for each item.

## Documentation

The site [boxfork.dev](https://boxfork.dev/) has all pages, with a search.

| Page | What it tells you |
|---|---|
| [docs/tutorial.md](docs/tutorial.md) | A tutorial, step by step: the first sandbox, snapshot and fork, Python, and a sandbox for an LLM |
| [docs/guide.md](docs/guide.md) | How to use pools, volumes, GPUs, agents and the network of a sandbox |
| [docs/self-hosting.md](docs/self-hosting.md) | How to host boxfork yourself: the ways, what the machine needs, the path on one machine, and how to operate it and keep it safe |
| [docs/install.md](docs/install.md) | How to install, upgrade and remove boxfork, and how to use HTTPS |
| [docs/k3s.md](docs/k3s.md) | How to run boxfork on three Linux machines with k3s |
| [docs/reference/cli.md](docs/reference/cli.md) | Each command and flag of the CLI |
| [docs/reference/python-sdk.md](docs/reference/python-sdk.md) | Each call of the Python SDK |
| [docs/reference/http-api.md](docs/reference/http-api.md) | Each route, field and error code of the HTTP API |
| [docs/reference/mcp-and-tools.md](docs/reference/mcp-and-tools.md) | The MCP server and the tools for models |
| [docs/security.md](docs/security.md) | The threat model: what boxfork protects and what it does not protect |
| [docs/architecture.md](docs/architecture.md) | The parts of the system and how they work together |
| [docs/README.md](docs/README.md) | The index of all pages |
| [CHANGELOG.md](CHANGELOG.md) | The changes of each release that a user sees |

---

## Self-hosting: for the person who runs the machine

This part is for you if you install boxfork on a machine and operate it for your agents or your team.
There is no hosted boxfork service: you host it yourself.
One program, the daemon, runs as a systemd service on a Linux machine with Docker and gVisor.
Your code and your data stay on that machine. There is no account, no licence key and no telemetry.
The page [docs/self-hosting.md](docs/self-hosting.md) is the full guide, with a command for each check.

### Choose how to host it

| Way | Use it when | Guide |
|---|---|---|
| One Linux machine | You want the simple start. The block below does this. | [docs/install.md](docs/install.md) |
| A cloud VM | You want the machine in your own AWS or Google Cloud account | [AWS](docs/aws.md), [Google Cloud](docs/gcp.md) |
| A GPU machine | Sandboxes need NVIDIA GPUs | [A GPU machine](docs/self-hosting.md#a-gpu-machine) |
| The daemon as a container | All software on the machine runs in containers | [As a container](docs/install.md#as-a-container) |
| A few machines with k3s | You have a few Linux machines and no Kubernetes | [three machines with k3s](docs/k3s.md) |
| A Kubernetes cluster | You run Kubernetes already | [On Kubernetes](docs/install.md#on-kubernetes) |
| Many machines behind one address | You have more than one daemon or cluster | [docs/clusters.md](docs/clusters.md) |
| A container that you rent | A cloud rents you a container and not a machine, and you run only your own code | [In a container that you rent](docs/install.md#in-a-container-that-you-rent) |

Docker and gVisor do not run in a container that you rent, so there the daemon runs with `--isolation process`.
A sandbox is then a folder and a Linux user of its own. The kernel of the machine is open to it, so that mode is for your own code only.

You need a Linux machine, virtual or physical, x86_64 or arm64, with `sudo`. We tested Ubuntu 24.04.
Docker Engine from docker.com can be on the machine already. If Docker is missing, the installer installs it.
A GPU machine needs the NVIDIA driver from its machine image. The machine needs no open port other than SSH.

### Host it on one machine

```sh
# 1. On the machine: install Docker if it is missing, gVisor, boxfork and its service.
#    At the end of the output, the line "isolation" must show "gvisor", and the test sandbox must pass.
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh

# 2. On the machine: get the API key. Only root can read the file.
export BOXFORK_API_KEY="$(sudo cat /var/lib/boxfork/api-key)"

# 3. A first sandbox: run Python in it, and then kill it.
id=$(boxfork create --image python:3.12)
boxfork exec $id -- python3 -c 'print(6 * 7)'    # prints 42
boxfork kill $id

# 4. On your own computer: a tunnel to the API, and the Python SDK.
ssh -N -L 7070:127.0.0.1:7070 <user>@<machine> &
export BOXFORK_URL=http://127.0.0.1:7070
export BOXFORK_API_KEY=<the key from step 2>
pip install boxfork
```

[Verify a release](docs/install.md#verify-a-release) tells you how to make sure that the files are the files that the project built.
The CLI on your own computer is the same program, built for your computer: `make build` puts it in `bin/boxfork`.

### Serve the API over HTTPS

For clients outside a private network, give the daemon a certificate.
You need a domain name that points to the machine, and certbot on the machine:

```sh
sudo certbot certonly --standalone -d box.example.com \
  --deploy-hook "systemctl restart boxfork || true"
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh -s -- \
  --listen 0.0.0.0:443 \
  --tls-cert /etc/letsencrypt/live/box.example.com/fullchain.pem \
  --tls-key /etc/letsencrypt/live/box.example.com/privkey.pem
```

Then set `BOXFORK_URL=https://box.example.com` on each client.
Port 80 must be open for certbot, and port 443 must be open to each client.
[Serving the API to other machines](docs/install.md#serving-the-api-to-other-machines) also gives the way for a private network.

### Settings

Each setting has a default that works on a new machine. The installer has its own options for the first four rows.
Give each other flag of `boxfork serve` in one `--extra-args` value, for example `--extra-args "--max-sandboxes 50 --default-timeout 15m"`.
The settings stay in `/etc/boxfork/boxfork.env`.

| Setting | Default | What it does |
|---|---|---|
| `--listen` | `127.0.0.1:7070` | The address of the API. The default address is open only to the machine itself. |
| `--isolation` | `auto` | With `gvisor`, the daemon does not start without gVisor. With `auto`, it uses plain containers and writes a warning where gVisor does not work. `process` is for a container that you rent, for your own code only. |
| `--tls-cert`, `--tls-key` | none: plain HTTP | The certificate and its key, to serve the API over HTTPS. |
| `--extra-args` | empty | The other flags of `boxfork serve`. A new value replaces the old one. |
| `--max-sandboxes` | `0`: no limit | The maximum number of sandboxes at one time. |
| `--default-timeout` | `5m` | The life of a sandbox that sets none. |
| `--max-timeout` | `0`: no limit | The longest life that a sandbox can ask for. |
| `--max-pooled` | `64` | The maximum number of waiting sandboxes in all pools together. |
| `--gpu-idle-suspend` | `0`: never | Suspend a GPU sandbox after this idle time, so that its GPU is free for other sandboxes. |
| `--gpu-check` | `auto` | Ask each new GPU sandbox which GPUs it sees. With `require`, the daemon also removes a sandbox that cannot look. |
| `--volume` | none | Mount a volume in each new sandbox, for example `models:/models:ro` for model weights. |
| `--block-metadata` | `auto` | Keep sandboxes from the metadata service of the cloud. With `require`, the daemon does not start without that block. |
| `--dns` | the name servers of Docker | A name server for the sandboxes. |

[Settings for hosting](docs/self-hosting.md#settings-for-hosting) gives more rows, and [docs/reference/configuration.md](docs/reference/configuration.md) gives each flag.

### What runs on your machine

One request goes this way:

```text
client (CLI, SDK, MCP server) -> HTTP API of the daemon -> manager -> Docker with gVisor -> helper in the sandbox
```

| Part | What it does | Where it is |
|---|---|---|
| The program `boxfork` | The daemon, the CLI and the MCP server. It also contains the helper. | `/usr/local/bin/boxfork` |
| The service | Starts `boxfork serve` at boot, and again 2 seconds after an error | `/etc/systemd/system/boxfork.service` |
| The settings | The flags of the service | `/etc/boxfork/boxfork.env` |
| The data directory | The API key and the state file | `/var/lib/boxfork` |
| Docker with gVisor | One container for each sandbox, under the runtime `runsc`. Docker also keeps the images, the snapshots and the volumes. | The storage of Docker |
| The helper | Runs the commands and moves the files in a sandbox | `/.boxfork/guest` in each sandbox |

The installer adds Docker if it is missing, gVisor and, on a GPU machine, the NVIDIA Container Toolkit.
It adds the runtime `runsc` to the settings of Docker, and reloads Docker.
The daemon makes the Docker network `boxfork` and the firewall chain `BOXFORK-METADATA`.
[What runs on your machine](docs/self-hosting.md#what-runs-on-your-machine) gives each change and a command that shows it.

### Operate, upgrade and remove

| Task | Command |
|---|---|
| See that the daemon answers. It needs no key. | `curl http://127.0.0.1:7070/v1/health` |
| See the isolation, the GPUs and the block of the metadata service | `boxfork info` |
| Read the log | `journalctl -u boxfork` |
| Apply a change of `/etc/boxfork/boxfork.env`. The sandboxes continue to run. | `sudo systemctl restart boxfork` |
| Upgrade. The sandboxes continue to run, and the service keeps its settings. | The command of step 1 again |
| Keep the files of a sandbox before a restart of the machine, which ends the sandboxes | `boxfork snapshot <sandbox>` |
| Before a move of the machine, keep the API key, the state file, the settings, the images of the snapshots and the volumes | [What is lost without each](docs/self-hosting.md#where-the-data-is) |
| Find the cause of a problem | [docs/troubleshooting.md](docs/troubleshooting.md) |
| Remove the service and the binary. The sandboxes, the data, Docker and gVisor stay. | `curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh \| sudo sh -s -- --uninstall` |

### Three rules for safety

1. **The API key is full control.** One key opens all sandboxes, and it has no users and no scopes. Keep it secret.
2. **Keep the API on the machine, or behind HTTPS and a firewall.** Plain HTTP sends the key without encryption.
3. **Give no other person an account on the machine.** A person who can use Docker has the power of root and can read the key.

[Keep it safe](docs/self-hosting.md#keep-it-safe) gives the full list with a command for each item, and [docs/security.md](docs/security.md) gives the threat model.

## Contribute: for the person who changes the code

boxfork is new, so each contribution has a large effect now.
The first pull request from outside the project arrived one day after the repository became public.

1. Read [CONTRIBUTING.md](CONTRIBUTING.md) and the [code of conduct](CODE_OF_CONDUCT.md).
2. Set up your computer with [docs/development.md](docs/development.md).
3. Select an issue with the label [`good first issue`](https://github.com/mvplab-ai/boxfork/labels/good%20first%20issue), or an item from [ROADMAP.md](ROADMAP.md).
4. Write a comment on the issue, so that two persons do not do the same work.
5. Send a pull request.

Each issue gives the goal, the place in the code, the steps and the condition for done.
For a question or an idea, use [Discussions](https://github.com/mvplab-ai/boxfork/discussions).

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

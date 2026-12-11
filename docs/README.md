# Documentation of boxfork

This page is the index of all documentation of boxfork. The pages are for users who run sandboxes, for people who call the API from their own code, and for contributors.
To select the first page, find your aim in the first table and read its pages in the order that the table gives. If you are new to boxfork, start with the tutorial.

All pages follow the writing rules in [STYLE.md](STYLE.md).

## Where to start

| Your aim | Read these pages, in this order |
|---|---|
| Learn boxfork step by step | [tutorial.md](tutorial.md) |
| Host boxfork on your own machines | [self-hosting.md](self-hosting.md), then the page of the way that you choose |
| Install boxfork and use it | [../README.md](../README.md), [install.md](install.md), [guide.md](guide.md), [reference/cli.md](reference/cli.md) |
| Install it on a cloud machine | [aws.md](aws.md) or [gcp.md](gcp.md), then [install.md](install.md) |
| Run it on a few Linux machines with Kubernetes | [k3s.md](k3s.md) |
| Put many hosts behind one address | [clusters.md](clusters.md) |
| Use it from Python | [reference/python-sdk.md](reference/python-sdk.md) |
| Give a sandbox to a model or to an agent | [reference/mcp-and-tools.md](reference/mcp-and-tools.md) |
| Call the HTTP API from a different language | [reference/http-api.md](reference/http-api.md) |
| Understand how it works | [architecture.md](architecture.md), then [decisions.md](decisions.md) |
| Make your first contribution | [../CONTRIBUTING.md](../CONTRIBUTING.md), [development.md](development.md), [testing.md](testing.md), [architecture.md](architecture.md) |
| Find work to do | [../ROADMAP.md](../ROADMAP.md), then the issues and the project board on GitHub |
| Change one part of the daemon | [architecture.md](architecture.md), then the page for that part in the "Internals" table |
| Judge if it is safe for your use | [security.md](security.md), [internals/network.md](internals/network.md) |
| Correct a problem | [troubleshooting.md](troubleshooting.md) |

## For users

| Page | Content |
|---|---|
| [../README.md](../README.md) | Why boxfork is important, what it gives, its status and a quick start |
| [tutorial.md](tutorial.md) | A tutorial, step by step, from the first sandbox to a sandbox for an LLM |
| [guide.md](guide.md) | How to use pools, the kept connection, volumes, GPUs, agents and the network of a sandbox |
| [self-hosting.md](self-hosting.md) | How to host boxfork yourself: the ways, what the machine needs, the path on one machine, operation, safety, removal |
| [install.md](install.md) | The installer: install, upgrade, HTTPS, the container image, removal |
| [clusters.md](clusters.md) | The control service: many daemons behind one address, placement, what stops when it stops |
| [aws.md](aws.md) | A guide for a machine on AWS |
| [gcp.md](gcp.md) | A guide for a machine on Google Cloud |
| [k3s.md](k3s.md) | A guide for a cluster of three Linux machines with k3s |
| [troubleshooting.md](troubleshooting.md) | Problems and their solutions |
| [security.md](security.md) | What boxfork protects and what it does not protect |
| [llms.txt](https://boxfork.dev/llms.txt) | The setups and the rules for an agent, in short. Its source is `site/public/llms.txt`. |
| [../skills/boxfork/SKILL.md](../skills/boxfork/SKILL.md) | A skill for an agent: when to use a sandbox, the tools, the rules and the errors. The site serves it at `/skill.md`. |

## Reference

A reference page lists each item of an interface. It does not explain the design.

| Page | Content |
|---|---|
| [reference/http-api.md](reference/http-api.md) | Each route of the HTTP API: the request, the response, the errors |
| [reference/cli.md](reference/cli.md) | Each command and each flag of `boxfork` |
| [reference/configuration.md](reference/configuration.md) | The flags of `boxfork serve`, the data directory, the service |
| [reference/python-sdk.md](reference/python-sdk.md) | Each class and each method of the Python SDK, and the tool kit |
| [reference/mcp-and-tools.md](reference/mcp-and-tools.md) | The MCP server and the tools that a model gets |

## For contributors

| Page | Content |
|---|---|
| [../CONTRIBUTING.md](../CONTRIBUTING.md) | The rules for a contribution, from the clone to the pull request |
| [../AGENTS.md](../AGENTS.md) | The bar, the commands and the map of the repository, for a coding agent |
| [development.md](development.md) | The tools, the build, a daemon on your laptop, the layout of the repository |
| [testing.md](testing.md) | The kinds of test, break-it checks, proof scripts on a real engine |
| [architecture.md](architecture.md) | The full system: the parts, the life of a request, the states, the locks, the limits |
| [decisions.md](decisions.md) | The record of each design decision, with the reason and the cost |
| [performance.md](performance.md) | The measured times, the method, and the procedure to measure again |
| [STYLE.md](STYLE.md) | The writing rules and the names that all pages use |
| [../ROADMAP.md](../ROADMAP.md) | What is built, what is not proven, what comes next |
| [../SECURITY.md](../SECURITY.md) | The procedure to report a vulnerability |
| [../CODE_OF_CONDUCT.md](../CODE_OF_CONDUCT.md) | The rules of behavior in each place of the project, and how to report a problem |
| [../CHANGELOG.md](../CHANGELOG.md) | The changes of each release that a user sees |

## Internals

Each page describes one part of the code in depth.
A page gives how the part works, the rules that a change must keep, the failure cases, and the tests.
Read [architecture.md](architecture.md) first.

| Page | Part of the code | Content |
|---|---|---|
| [internals/manager.md](internals/manager.md) | `internal/sandbox/manager.go`, `state.go` | Records, the create path, kill, timeouts, the sweep, the state file, the start of the daemon |
| [internals/commands-and-files.md](internals/commands-and-files.md) | `internal/sandbox/run.go`, `files.go` | How a command runs and how file operations work |
| [internals/kept-connection.md](internals/kept-connection.md) | `internal/sandbox/kept.go` | The connection that the daemon keeps open for the commands of a sandbox |
| [internals/snapshots-and-forks.md](internals/snapshots-and-forks.md) | `internal/sandbox/snapshot.go` | Snapshots, sandboxes from a snapshot, forks |
| [internals/pools.md](internals/pools.md) | `internal/sandbox/pool.go` | Pools of started sandboxes and the hand-out |
| [internals/suspend.md](internals/suspend.md) | `internal/sandbox/suspend.go` | Idle suspend and wake |
| [internals/reset.md](internals/reset.md) | `internal/sandbox/reset.go` | The reset of a sandbox to a snapshot under the same ID |
| [internals/volumes.md](internals/volumes.md) | `internal/sandbox/volume.go` | Volumes and the model cache |
| [internals/helper.md](internals/helper.md) | `internal/guest`, `cmd/boxfork-guest` | The helper in each sandbox and its protocol, byte by byte |
| [internals/engine.md](internals/engine.md) | `internal/engine` | The engine interface, the Docker driver, the test engine, a new backend |
| [internals/network.md](internals/network.md) | `internal/hostfw`, `cmd/boxfork/metadata.go` | What a sandbox can reach, and how the daemon enforces it |
| [internals/gpu.md](internals/gpu.md) | `internal/gpu` | GPU discovery, the GPU allocator, the checks |
| [internals/control.md](internals/control.md) | `internal/join`, `control/` | The connections of a daemon that joins, the SQLite file and the router of the control service |
| [internals/kubernetes.md](internals/kubernetes.md) | `operator/`, `internal/sandbox/adopt.go` | The `Sandbox` resource, the operator, the Kubernetes engine, the API service, the chart |

## On GitHub

| Place | Content |
|---|---|
| Issues | One issue for each open item of the roadmap. Each issue has a goal, a reason, the place in the code, a procedure and a condition for "done". |
| Milestones | One milestone for each stage of the roadmap. |
| Labels | `area:` gives the part of the code. `kind:` gives the type of work. `needs:` says what stops the work. `good first issue` marks a small item. |
| Project board "boxfork roadmap" | All open items with their status. Group the board by the field "Stage". |

**Note:** The pages in this directory are the one source of the documentation.
The [wiki](https://github.com/mvplab-ai/boxfork/wiki) has only a home page, a FAQ and links to these pages.

## What is not proven

Each page says what is not proven for its topic. These are the general limits now:

- A GPU sandbox ran on one NVIDIA L4 on Google Cloud on 6 December 2026 ([gcp.md](gcp.md#what-ran-on-a-real-project)). In the process isolation mode, GPU sandboxes ran on two NVIDIA A40. With a container, more than one GPU, other GPU types, and a snapshot, a fork or a reset of a GPU sandbox are not proven.
- On x86_64, the daemon runs in CI on GitHub-hosted runners with Docker and gVisor. It also ran with the installer on that Google Cloud VM.
- The Google Cloud guide ran on a real project, with Way 1 and a GPU VM. The k3s guide ran on three Google Cloud VMs. The AWS guide and Way 2 of the Google Cloud guide did not run on a real account.
- By hand, the runs on a real engine were on Docker with gVisor on arm64 in a nested virtual machine, and on Podman on macOS.
  On Google Cloud, they used Docker with gVisor on the VM with the L4, and k3s with gVisor on three VMs.
- CI has no GPU. CI runs the proof scripts for Kubernetes on kind clusters with gVisor. See [testing.md](testing.md#what-ci-runs).

[../ROADMAP.md](../ROADMAP.md) has one item for each of these limits.

## How to change the documentation

1. Read [STYLE.md](STYLE.md).
2. Change the page in the same pull request as the code.
3. Run `make docs-check`.
4. If you add a page, add it to this index.

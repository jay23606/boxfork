# Changelog

This page lists the changes of each release of boxfork that a user sees. It is for a person who installs, upgrades or uses boxfork.
Each release has these parts, when it has items for them: Added, Changed, Fixed and Security.
The notes of each release on [GitHub Releases](https://github.com/mvplab-ai/boxfork/releases) list each commit.

To upgrade a machine, run the install command again. [docs/self-hosting.md](docs/self-hosting.md#upgrade) gives the steps.

## Unreleased

### Changed

- A failed GPU check answers with 502 `gpu_check_failed`. No sandbox remains after
  a create or fork. A failed reset keeps the sandbox as it was; a failed wake
  leaves it suspended with its files. `run_steps` gives the error to its caller
  instead of treating the sandbox as ended (pull request [#165](https://github.com/mvplab-ai/boxfork/pull/165)).

## 0.4.1 - 11 December 2026

### Fixed

- In the process isolation mode, a sandbox with a GPU now uses its GPU ([#156](https://github.com/mvplab-ai/boxfork/issues/156)).
  In 0.4.0 Landlock refused to open `/dev/nvidiactl` and the file of the GPU to write, so `nvidia-smi` said `Failed to initialize NVML: Unknown Error`.
  A sandbox now opens the control files of the driver and the file of each of its GPUs, and no file of a different GPU.
  A sandbox without a GPU opens none of them, also to read. A GPU whose file is not in the container is refused with `gpu_unavailable`.

  The daemon sets `CUDA_VISIBLE_DEVICES` and `NVIDIA_VISIBLE_DEVICES` of each sandbox to its own GPUs, and refuses `--gpu-driver cdi` with the mode.
  [The GPUs of a sandbox](docs/security.md#the-gpus-of-a-sandbox) gives what the rules do not hold.

  This build ran in a Pod of Runpod with two NVIDIA A40. Each GPU sandbox used its own GPU and was refused the other.
- In the process isolation mode, no sandbox gets the user or the group of an account of the machine ([#156](https://github.com/mvplab-ai/boxfork/issues/156)).
  In 0.4.0, in a container of 65,536 users, the first sandbox got user 1000.
  That was the account `ubuntu` of the image, so the sandbox owned the files of that account.
  In such a container the users of sandboxes now come from 40000 to 59999.
  In each container, the daemon gives no number that `/etc/passwd` or `/etc/group` gives to an account.

  The proof script puts accounts there to measure it, and stops at its start where a sandbox cannot run its probe.
  In the Pod with two NVIDIA A40, the sandboxes of this build ran as users from 40000 up.
- A command whose input the helper takes during a pause, a resume or a snapshot no longer fails with "the sandbox's helper stopped taking what it was sent".
  This occurred when the daemon wrote its state file for longer than 10 seconds at that moment, for example on a slow disk.
  The daemon waited for that write to know whether the sandbox was frozen, and then ended the connection although the helper had taken the input.

## 0.4.0 - 11 December 2026

### Added

- `boxfork timeout <sandbox> <duration>` changes how long a sandbox lives from now. The command refuses a negative duration ([#50](https://github.com/mvplab-ai/boxfork/issues/50), pull request [#129](https://github.com/mvplab-ai/boxfork/pull/129)).
- A guide to host boxfork yourself: [docs/self-hosting.md](docs/self-hosting.md), and a section of the README (pull request [#148](https://github.com/mvplab-ai/boxfork/pull/148)).
- For an agent: the site serves `llms.txt` and `/skill.md`. The source of the skill is [skills/boxfork/SKILL.md](skills/boxfork/SKILL.md).
- [AGENTS.md](AGENTS.md) gives the bar and the commands to a coding agent that changes this repository.
- The error tables of the HTTP API and of the tools say which errors are safe to send again, and what to do.
- [SECURITY.md](SECURITY.md) takes reports by email too, and gives an answer within 7 days. [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) gives the rules of behavior.
- `--isolation process`, a third isolation mode for a container that you rent, where Docker and gVisor do not run ([#79](https://github.com/mvplab-ai/boxfork/issues/79), pull request [#153](https://github.com/mvplab-ai/boxfork/pull/153)).
  A sandbox is a folder and a Linux user of its own.
  That user, Landlock, a seccomp filter, no new privileges and a limit of processes keep two sandboxes apart.
  It is for your own code only, and `--isolation auto` never selects it. [docs/security.md](docs/security.md#the-process-isolation-mode) gives what it does not protect.
- `--pids-limit` of `boxfork serve`, and `--pass-env`, which gives a variable of the environment of the daemon to each sandbox of the process mode.
- Each sandbox reports `workdir`, the directory where a command starts when it names none. In the process mode it is the folder of the sandbox.
- `GET /v1/info` and `boxfork info` report `kernel` in the process mode.
  It gives the release, the Landlock ABI, whether the kernel holds a sandbox to its ports, and the window of ports.
- The provider of OpenEnv runs an environment in a sandbox of the process mode.

### Changed

- `boxfork ls` has a column `WORKDIR` at the end, in each mode.
- The sandbox helper is version 6. The daemon puts its own helper on the machine when it starts in the process mode.
- The provider of OpenEnv asks a sandbox that is a container for nothing before it starts the server, and uses port 8000 and `/tmp` there.

### Fixed

- The documentation said that nothing ran on a GPU, on x86_64 or on a cloud account, and that no release existed. It now says what ran.
- The trial container of the gVisor check at the start of the daemon gets `NVIDIA_VISIBLE_DEVICES=void`. Thus it does not see the GPUs of the machine ([#52](https://github.com/mvplab-ai/boxfork/issues/52), pull request [#128](https://github.com/mvplab-ai/boxfork/pull/128)).

## 0.3.1 - 10 December 2026

### Added

- `run_steps` in the Python SDK, for the sync client and the async client. It runs a long task in steps and makes a snapshot after each step.
  When a sandbox ends, it continues in a new sandbox from the last snapshot ([#135](https://github.com/mvplab-ai/boxfork/issues/135), pull request [#145](https://github.com/mvplab-ai/boxfork/pull/145)).
- The package `boxfork-openenv` on PyPI: a provider of OpenEnv, so that each environment of a training run is a sandbox. It has an example for TRL (pull requests [#141](https://github.com/mvplab-ai/boxfork/pull/141) and [#144](https://github.com/mvplab-ai/boxfork/pull/144)).
- The guide tells you what ends a sandbox and how to continue a long task (pull request [#138](https://github.com/mvplab-ai/boxfork/pull/138)).
  The README has a security model (pull request [#139](https://github.com/mvplab-ai/boxfork/pull/139)).

### Changed

- A release publishes two Python packages to PyPI: `boxfork` and `boxfork-openenv`.

## 0.3.0 - 9 December 2026

### Added

- A port bridge: a client reaches a TCP port in a sandbox through the API, and the sandbox publishes no port.
  It is `boxfork port-forward`, `forward()` and `open_port()` in the Python SDK, and the route `POST /v1/sandboxes/{id}/ports/{port}` (pull request [#104](https://github.com/mvplab-ai/boxfork/pull/104)).

### Changed

- The control service refuses a connection to a port of a sandbox.
- The daemon answers `helper_too_old` only for a helper that does not know the command.

## 0.2.0 - 9 December 2026

### Added

- `boxfork run` puts a coding agent in a fresh sandbox, with a copy of a directory. The recipes are `claude` and `codex` (pull request [#94](https://github.com/mvplab-ai/boxfork/pull/94)).
- `boxfork shell` opens a terminal in a sandbox, through the route `POST /v1/sandboxes/{id}/shell`. A session without a terminal takes input from a pipe (pull request [#92](https://github.com/mvplab-ai/boxfork/pull/92)).
- `boxfork cp` copies a directory into a sandbox or out of it.
- `boxfork info` and `GET /v1/info` give the name servers that a new sandbox gets, and where they come from (pull request [#95](https://github.com/mvplab-ai/boxfork/pull/95)).

### Fixed

- A sandbox under gVisor on a machine with systemd-resolved, such as a default Ubuntu machine, resolves names. The daemon gives it the name servers of the machine (pull request [#95](https://github.com/mvplab-ai/boxfork/pull/95)).

### Security

- `boxfork run` and `boxfork cp` do not trust what comes out of a sandbox. The copy out has bounds, follows no link that arrives after the walk, and leaves each git repository of the sandbox behind (pull request [#94](https://github.com/mvplab-ai/boxfork/pull/94)).
- A message about a refused `--env` gives the name of the variable and not its value.

## 0.1.1 - 7 December 2026

### Added

- The Python SDK is on PyPI: `pip install boxfork` (pull requests [#85](https://github.com/mvplab-ai/boxfork/pull/85) and [#88](https://github.com/mvplab-ai/boxfork/pull/88)).

### Changed

- The Helm chart uses the images of the release from GHCR by default (pull request [#84](https://github.com/mvplab-ai/boxfork/pull/84)).

## 0.1.0 - 6 December 2026

The first release.

### Added

- One daemon on one Linux machine. It runs sandboxes under gVisor, with commands, files, timeouts, pause and resume.
- Snapshot and fork, and a reset to a snapshot under the same ID.
- Pools of started sandboxes, and the kept connection for commands.
- Volumes, and a read-only model cache for all sandboxes.
- GPU sandboxes with a check at creation, and an idle suspend with a wake.
- The CLI, and the Python SDK with a sync client and an async client.
- The TypeScript SDK.
- The MCP server with ten tools, and the tool kit for a model that calls tools.
- The installer, the first-boot script for a cloud machine, and the daemon as a container image.
- Kubernetes: a Helm chart, an operator, and the resources `Sandbox` and `SandboxSnapshot`.
  A node agent saves snapshots, and the operator moves the sandboxes of a node that drains.
- `boxfork-control`: many daemons and Kubernetes clusters behind one address, with a placement by labels.
- Releases on GitHub Releases and GHCR, with attestations that Sigstore signs. The archives and the images are for x86_64 and arm64.

### Security

- A firewall rule keeps sandboxes from the metadata service of a cloud.

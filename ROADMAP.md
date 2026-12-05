# Roadmap

agentbox runs sandboxes for AI agents on one Linux machine: CPU and GPU,
snapshot and fork, one binary. This file says what is built, what comes next
and what has not been proven yet.

## Version 1: a working GPU sandbox on one machine

All six steps are written and tested.

| Step | What | State |
|---|---|---|
| 1 | Daemon, CPU and GPU sandboxes, commands, files, timeouts, pause and resume | built |
| 2 | Snapshot and fork (files only) | built |
| 3 | Python SDK, CLI, MCP server (local), tool kit for any LLM | built |
| 4 | GPU check at creation, GPU health, idle suspend and wake | built |
| 5 | Volumes and a shared read-only model cache | built |
| 6 | Installer, first-boot script, container image, AWS and Google Cloud guides | built |

Proven on a real machine: Docker with gVisor on Ubuntu 24.04 (arm64).

Not proven yet, because it needs hardware or accounts this project does not
have:

- A machine with an NVIDIA GPU. The GPU code has only met stand-ins.
- x86_64.
- A real AWS account and a real Google Cloud project, for the two guides.
- Docker set to use nftables, for the metadata-service block.
- A system without `apt` (Fedora, RHEL), for the installer.
- A live model driving the tool kit.

## Version 2: faster and complete

In this order. The first two come from measurements: creating a sandbox takes
about 100 ms and a command about 11 ms, with or without gVisor, so gVisor
itself has nothing to tune.

1. **Speed**
   - Warm pool: sandboxes kept ready per image or snapshot, handed out at
     once. **Built.** A create from a pool took a median of 1.5 ms on the
     test machine, against 139 ms without one.
   - One open connection per sandbox for commands.
2. **RL kit** (Python)
   - Reset a sandbox to a snapshot.
   - Async Python SDK.
   - Environment wrapper with `reset()` and `step()`.
   - A "trusted" isolation level for your own code, allowed by the administrator.
   - Shared-GPU mode for trusted sandboxes.
3. **Product layers**
   - Code interpreter: run Python step by step with state kept.
   - Named templates.
   - Preview URLs for a port in a sandbox.
   - Dashboard built into the binary.
4. **Reach**
   - Remote MCP endpoint.
   - Persistent desktop template.
   - More cloud guides, Terraform templates.

## Later

- **Other SDKs.** Python is the SDK that gets new features. A TypeScript SDK
  with version 1's calls is in `sdk/typescript`; bringing it level with
  Python, and SDKs for other languages, wait until someone needs them. The
  HTTP API and the MCP server cover every other language meanwhile.
- **MicroVM backend** behind the same API: stronger isolation, snapshots that
  keep running processes, Docker inside a sandbox. Needs KVM.
- **Several machines** under one control point.
- **Hosted service:** several API keys, limits and usage records per key,
  sign-up and billing.
- **CI/CD:** a job layer with queue, stored logs, artifacts and secrets.
- **A proxy that gives any OpenAI-style model endpoint a code interpreter.**
  Not scheduled.

## Known limits

- Run one daemon per Docker. A second one removes the first one's sandboxes
  when it starts.
- A sandbox can reach services that listen on the Docker host itself.
- The machine is assumed to have no untrusted local users.
- A snapshot keeps files, not running processes.

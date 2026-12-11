# Security policy

This page tells you how to report a vulnerability in boxfork, what to put in the report and which parts the report can be about.
It also tells you what happens after a report, and which versions get fixes.

## Report a vulnerability

Do not open a public issue for a vulnerability.
A public issue shows the problem to all readers before a correction exists.
Use one of these two private ways:

- **The form on GitHub.** Open the Security tab of the repository, and click "Report a vulnerability".
  The direct link is <https://github.com/mvplab-ai/boxfork/security/advisories/new>.
  The form sends a private report to the maintainers of the repository.
- **Email.** Send the report to <support@mvplab.ai>.

Put the data from the section "What to include in a report" in the report.

## What happens after a report

We answer each report within 7 days, to tell you that we received it. Then we do these steps:

1. We confirm the problem, and we ask you if something is not clear.
2. We correct the problem.
3. We publish a release that has the correction.
4. We publish the details in a security advisory on GitHub, with the credit of the section "Credit".

We do not give a time for the correction. We do not pay a reward for a report.

## What to include in a report

- The part of boxfork that has the problem. The section "Scope" gives the parts.
- The version: the output of `boxfork version`, the tag of the release, or the commit of `main` that you used.
- The output of `boxfork info`. It gives the engine, the isolation and the GPUs.
- The machine: the operating system, the chip type, the engine and its version, and the version of gVisor.
- The steps that show the problem. A short script is the best form.
- The effect: what an attacker can do after the steps.
- The access that the attacker must have first. For example: code in a sandbox, an API key, or a user account on the host.
- What you did not test.
- If other persons know about the problem, and where it is public.
- The name for the credit, or a request for no name. See the section "Credit".

Do not put a real API key or a different secret in the report.

## Scope

A report about one of these parts is in scope:

| Part | Where it is |
|---|---|
| The daemon | [cmd/boxfork](cmd/boxfork) and [internal](internal) |
| The helper in each sandbox | [cmd/boxfork-guest](cmd/boxfork-guest) and [internal/guest](internal/guest) |
| The installer | [scripts/install.sh](scripts/install.sh) |
| The first-boot script for a cloud machine | [scripts/cloud-startup.sh](scripts/cloud-startup.sh) |
| The Python SDK | [sdk/python](sdk/python) |
| The TypeScript SDK | [sdk/typescript](sdk/typescript) |
| The MCP server | `boxfork mcp`, in [internal/mcp](internal/mcp) |

A report about one of these parts is not in scope. Send it to the project that owns the part.

- The engine: Docker or Podman.
- gVisor.
- The NVIDIA driver.
- A plain container that the administrator selected with `--isolation container`. Such a sandbox shares the kernel of the host, and [docs/security.md](docs/security.md) says so.

A defect in boxfork that gives a plain container when the administrator asked for gVisor is in scope.

Before you send a report, read the section [What is not protected](docs/security.md#what-is-not-protected) of the threat model.
It gives the gaps that we know.

## Supported versions

The releases of boxfork are on [GitHub Releases](https://github.com/mvplab-ai/boxfork/releases). The first release, 0.1.0, was on 6 December 2026.

| Version | Security fixes |
|---|---|
| The latest release | Yes |
| An older release | No. Upgrade to the latest release: run the install command again. |
| The branch `main` | Use it only for development. Report a problem in `main` in the same way. |

[docs/install.md](docs/install.md#2-install) tells you how the installer upgrades a machine in place.

## Credit

The security advisory of a fix names the person who reported the problem, if that person agrees.
Say in the report which name to use. If you want no name in the advisory, say that.

## Threat model

[docs/security.md](docs/security.md) gives the threat model.
It tells you what the daemon trusts, the boundaries that it keeps, and what it does not protect.

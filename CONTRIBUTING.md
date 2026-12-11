# How to contribute to boxfork

This page tells you how to make a change to boxfork and how to send the change.
It is for a person who does not know the code.

boxfork is a daemon in Go that runs sandboxes for AI agents as containers.
The repository also contains the helper, the CLI, the MCP server and the Python SDK.

Read these pages before you start:

- [docs/architecture.md](docs/architecture.md) gives the parts of the system and their names.
- [docs/development.md](docs/development.md) gives the tools, the commands and the layout of the repository.
- [docs/testing.md](docs/testing.md) gives the kinds of test and the method of the break-it check.
- [docs/STYLE.md](docs/STYLE.md) gives the rules for all documentation.
- [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) gives the rules of behavior in each place of the project.

The licence is Apache-2.0. See [LICENSE](LICENSE).
Section 5 of the licence applies to each change that you send: the change gets the same licence.

## Changes that are welcome

- A correction of a defect, with a test that shows the defect.
- A test for behavior that has no test. A break-it check finds such behavior.
- A report of a run on hardware or software that the project did not use. See "Not proven" below.
- An item from version 2 in [ROADMAP.md](ROADMAP.md).
- A new feature in the Python SDK. Python gets new features first.
- A call of the Python SDK that the TypeScript SDK does not have. Issue [#55](https://github.com/mvplab-ai/boxfork/issues/55) gives the list.
- A correction or an addition to the documentation.

Open an issue before you write code for these changes:

- A change to the HTTP API, to the protocol of the helper or to the state file.
- A dependency on a Go module or a Python package. The project has none at this time.
- A new feature in the TypeScript SDK, or an SDK for a different language.
- An item from the section "Later" in [ROADMAP.md](ROADMAP.md).

The issue lets us agree on the design before you do the work.
[docs/decisions.md](docs/decisions.md) records the decisions that are hard to change. Read the applicable record first.

## How to find work

- Issues with the label [`good first issue`](https://github.com/mvplab-ai/boxfork/labels/good%20first%20issue) are small and have a clear end.
- Issues with the label [`help wanted`](https://github.com/mvplab-ai/boxfork/labels/help%20wanted) are larger. Nobody works on them.
- The [milestones](https://github.com/mvplab-ai/boxfork/milestones) group the issues of one release.
- [ROADMAP.md](ROADMAP.md) gives the order of the work and the list of things that are not proven.

Write a comment on the issue when you start the work.
Then two persons do not do the same work.

## From clone to pull request

1. Make a copy of the repository in your GitHub account.
2. Clone your copy to your computer.
3. Install the tools from [docs/development.md](docs/development.md#required-tools).
4. Run `make build`.
5. Run `make test`. Make sure that all tests pass before you change a file.
6. Make a branch for your change.
7. Write a test that fails because the change is missing.
8. Make the change. Make sure that the test passes.
9. Change the documentation in the same branch.
10. Run `make test` and `make docs-check`. Correct each failure.
11. If the change adds a safety rule, do a break-it check on the rule.
12. If the test engine cannot show the behavior, do a run on a real engine.
13. Commit the change. Use the style from "Commit messages" below.
14. Push the branch and open a pull request to the branch `main`.

These commands do steps 2, 4, 5 and 6:

```sh
git clone https://github.com/<your account>/boxfork.git
cd boxfork
make build
make test
git switch -c <name of your branch>
```

## What a pull request must contain

- **One topic.** Put a second topic in a second pull request.
- **A test that fails without the change.** For a defect, the test shows the defect. For a feature, the test shows the new behavior.
- **The documentation, in the same pull request.** This includes the page in `docs/`, the help text of a flag and `README.md`, where the change touches them.
- **A clean `make test`.** It runs the Go tests, the tests of the operator, the tests of the two SDKs and the tests of the installer.
- **A pull request that passes CI.** The workflows `fast` and `e2e` must pass. A maintainer does not merge a pull request with a failed job.
- **A clean `make docs-check`.** It applies the mechanical rules of [docs/STYLE.md](docs/STYLE.md) to each Markdown file.
- **An end-to-end check of the outcome of a new feature.** Add a check to a proof script that CI runs, for example [scripts/proof/journey.sh](scripts/proof/journey.sh). The check reads what a user sees: output, files, ids, exit codes or error codes. [docs/testing.md](docs/testing.md#what-ci-runs) maps each feature to its check.
- **A break-it check for each new safety rule.** Give the defect that you put in and the test that found it.
- **A run on a real engine**, when the test engine cannot show the behavior. Give the engine, its version, the isolation, the chip type and the output.
- **A clear statement of what you did not prove.**

The template for a pull request has a checklist with these items.

GitHub Actions runs the tests for each push and each pull request. [docs/testing.md](docs/testing.md#what-ci-runs) tells what each job runs.
CI has no GPU. The workflow `k8s-e2e` runs the proof scripts for Kubernetes on kind clusters, but it is not a required check.
For a change to the GPU code or to Kubernetes, the results in your pull request are important. Copy the last lines of the output of each command.

## The test bar

Do not lower a test bar to make a change pass.
This rule has no exceptions for a pull request that also contains a different change.

These are examples of a lower test bar:

- You delete a test or an assertion that fails.
- You add a skip, a retry or a longer time limit to a test that fails.
- You change the expected value to the value that the new code gives, without a reason.
- You remove `-race` or `go vet` from `make test-go`, or `-W error` from `make test-python`.
- You remove a file from `make docs-check`.

If you think that a test is incorrect, say so in the pull request.
Change the test in a commit that contains only that change, and give the reason in the commit message.

## Conventions in the code

### Go

- **Standard library only.** [go.mod](go.mod) has no `require` line. The daemon stays one small binary.
- **Go 1.26.** [go.mod](go.mod) gives the version.
- **Format.** Run `gofmt`. The command `gofmt -l cmd internal` prints nothing for a correct tree.
- **Package comment.** Each package starts with a comment that says what the package is for. See [internal/engine/engine.go](internal/engine/engine.go).
- **Comments give the reason.** A comment says why the code does something, in full sentences and simple words. It does not repeat the code.
- **Error messages.** An error message starts with a small letter. It says what is wrong in the words of the user, and what to do when that is known.
- **Error context.** Add the operation before an error from a lower layer: `fmt.Errorf("creating the sandbox: %w", err)`.
- **Error types.** An error that the client caused has a type in [internal/sandbox](internal/sandbox). `writeErr` in [internal/api/server.go](internal/api/server.go) gives each type one HTTP status and one code.
- **Logs.** Use `log/slog`. The message is a short sentence in small letters. The values follow as keys and values.
- **Time.** Code in [internal/sandbox](internal/sandbox) reads the time from `Config.Now`, not from `time.Now`. Then a test can control the time.
- **Names in the API.** A JSON field is in snake case, for example `memory_mb`. A flag is in kebab case, for example `--max-pooled`.

This comment from [cmd/boxfork/main.go](cmd/boxfork/main.go) is an example of a comment that gives the reason:

```go
// O_EXCL: two daemons starting at once must not each believe in a
// different key.
```

This error message from the same file is an example of a message that says what to do:

```go
fmt.Errorf("the API key file %s can be read by other users of this machine (mode %04o); run: chmod 600 %s", ...)
```

### Tests in Go

- **The name of a test is a sentence.** The name says what must be true: `TestAConnectionNobodyUsesIsClosed`, `TestFailedCreateLeavesNothing`.
- **A test uses the test engine.** The function `setup` in [internal/sandbox/manager_test.go](internal/sandbox/manager_test.go) makes a manager, a test engine and a clock.
- **A failure message says what the test saw.** Write `t.Fatalf("expires at %v, want %v", got, want)`, not only "wrong value".
- **A test does not sleep to wait for time.** Move the clock of the test. See [docs/testing.md](docs/testing.md#how-tests-control-time).
- **A test leaves nothing.** Use `t.TempDir()` for files.

### Packages

| Path | Content |
|---|---|
| [cmd/boxfork](cmd/boxfork) | The program `boxfork`: the daemon (`serve`), the commands of the CLI and the MCP server (`mcp`). |
| [cmd/boxfork-guest](cmd/boxfork-guest) | The `main` function of the helper. |
| [cmd/boxfork-testserver](cmd/boxfork-testserver) | The real HTTP API on the test engine, for the tests of the SDKs. |
| [internal/api](internal/api) | The HTTP API: routes, the API key, errors, limits on a request. |
| [internal/apitest](internal/apitest) | A daemon on the test engine, for the tests of clients. |
| [internal/client](internal/client) | The Go client of the HTTP API. The CLI and the MCP server use it. |
| [internal/engine](internal/engine) | The `Engine` interface and the client of the Docker Engine API. |
| [internal/engine/enginetest](internal/engine/enginetest) | The test engine. |
| [internal/gpu](internal/gpu) | The GPU allocator and the reader of `nvidia-smi`. |
| [internal/guest](internal/guest) | The code of the helper and the protocol between the daemon and the helper. |
| [internal/guestbin](internal/guestbin) | The helper programs, embedded in the daemon. |
| [internal/hostfw](internal/hostfw) | The firewall rules that keep sandboxes from the metadata service of a cloud. |
| [internal/mcp](internal/mcp) | The MCP server and the rules of a session. |
| [internal/sandbox](internal/sandbox) | The manager: sandboxes, commands, files, snapshots, forks, pools, suspend, volumes, the state file. |
| [internal/tools](internal/tools) | The tools that a model can call, and the code that runs a call. |
| [scripts](scripts) | The installer, the first-boot script, their tests, the proof scripts, the checker for the documentation. |
| [sdk/python](sdk/python) | The Python SDK. |
| [sdk/typescript](sdk/typescript) | The TypeScript SDK. It has all calls except the pool calls. It gets new features after the Python SDK. Issue [#55](https://github.com/mvplab-ai/boxfork/issues/55) brings it level. |

All Go packages are below `internal/` or `cmd/`. No Go package is a public library.

### Shell scripts

- The installer and the first-boot script are POSIX shell. `make test-install` runs their tests with `sh`, and also with `dash` if `dash` is installed.
- Each script starts with a comment that says what the script does and gives an example command.
- [scripts/install.sh](scripts/install.sh) writes below the directory in `BOXFORK_INSTALL_ROOT`. Only its tests set this variable. Keep this rule for each new path.

### Python

- The Python SDK uses only the standard library. [sdk/python/pyproject.toml](sdk/python/pyproject.toml) has an empty list of dependencies.
- The SDK supports Python 3.9 and later versions.
- The tests use `unittest`. `make test-python` runs them with `-W error`, thus a warning is a failure.

### Documentation

- All documentation follows [docs/STYLE.md](docs/STYLE.md). Use the technical names and the technical verbs from its tables.
- Take each statement from the code. Give the source file as a link.
- Say what is not proven.

## Compatibility

A daemon must work with clients, sandboxes and state files that an earlier build made.
An operator upgrades the daemon while sandboxes run: the installer starts the new binary and the sandboxes stay.

### The HTTP API

All routes start with `/v1`. [internal/api/server.go](internal/api/server.go) has the list.

- Do not remove a route, a field or an error code. Do not change the name or the meaning.
- When you add a field to a request, make it optional. The zero value must give the behavior from before the change.
- When you add a field to an answer, do not change the fields that exist.
- An error code such as `sandbox_not_found` is part of the API. The SDKs and the tools read the code, not the message.
- The daemon refuses a request that has a field that it does not know. Thus an old daemon refuses a new field from a new client. Say so in the documentation of the field.

Change the Go client, the CLI, the Python SDK and the reference pages in the same pull request.

### The protocol of the helper

The daemon copies the helper into a sandbox when it creates the sandbox.
A sandbox keeps that helper until the sandbox goes.
Thus, after an upgrade, a new daemon talks to old helpers.

- Do not change the meaning of a frame type or of a helper command in [internal/guest/proto.go](internal/guest/proto.go).
- When you add a helper command, the daemon must have a path for a helper that does not know the command.
  `openKept` in [internal/sandbox/kept.go](internal/sandbox/kept.go) is the example: an old helper answers "unknown command" to `serve`, and the daemon then uses one connection for each command.
- The daemon ignores a frame type that it does not know. Keep this behavior.
- When you change the helper, increase `Version` in [internal/guest/main.go](internal/guest/main.go).
- Write a test with a stand-in for the old helper. `TestASandboxOfAnEarlierBuildRunsCommandsTheOldWay` is the example.

A pool is a special case.
A change to the helper changes the mark that `setupOf` in [internal/sandbox/pool.go](internal/sandbox/pool.go) calculates.
The daemon then replaces the waiting sandboxes and does not hand out the old ones.

### The state file

The new daemon reads the state file that the old daemon wrote. [internal/sandbox/state.go](internal/sandbox/state.go) has the format.

- Do not change the name of a JSON key. Do not change the meaning of a value.
- Add a field with `omitempty`. A missing field must mean the behavior from before the change.
- Do not write an environment variable or a different secret to the state file. `TestStateFileHoldsNoEnvironment` is the test for this rule.
- Write a test that starts a manager on a state file in the old format. `TestRestartRecovery` shows how a test starts a second manager on the same file.

The state file has the field `version` with the value 1. No code reads this field at this time.
If you must change the format in a way that is not compatible, open an issue first.

## Commit messages

Read `git log` for examples. These are the rules that the log shows:

- The first line gives the area, then a colon, then the change in a few words. It has no period at the end.
- An empty line follows.
- The body says what changed and why, in full sentences. Each line has a maximum of approximately 72 characters.
- A list with `-` gives the separate parts of a large change.
- When a change makes something faster, the body gives the numbers and the machine.
- The body says what you did not prove.

Example:

```text
First-boot script: only the run that installs says why

A second run that found the lock held printed the reason for running
the installer and then left the install to the first run. The reason is
now printed once the lock is taken.
```

## Security problems

Do not open a public issue for a security problem.
Send a private report with the form "Report a vulnerability" in the Security tab of the repository.
[SECURITY.md](SECURITY.md) gives the procedure. [docs/security.md](docs/security.md) gives the threat model.

## Not proven

These things are not proven at this time. A report of a run on one of them is a useful contribution.

- A GPU sandbox ran on one NVIDIA L4 on Google Cloud, and in the process isolation mode on two NVIDIA A40. With a container, machines with more than one GPU, other GPU types and GPU nodes on Kubernetes are not proven.
- On x86_64, the daemon runs in CI on GitHub-hosted runners with Docker and gVisor. It also ran on one Google Cloud VM.
- Nobody did a run on a real AWS account. On Google Cloud, Way 1 of the guide and the k3s guide ran on a real project.
- By hand, the daemon ran on Docker with gVisor on arm64 in a nested virtual machine, on Podman, and on Google Cloud VMs.
- CI has no GPU. A GPU change needs a run on a machine with a GPU.

# Instructions for a coding agent

This page is for a coding agent that changes the code or the documentation of this repository.
It gives the bar that a change must pass, the commands, and where things are.
[CONTRIBUTING.md](CONTRIBUTING.md) is the full set of rules, and it wins where the two pages differ.

## The bar

Do not lower this bar to make a change pass:

- **Tests.** A change has a test that fails without the change. `make test` passes before and after the change.
  Do not delete a failing test or assertion, and do not add a skip, a retry or a longer time limit to a failing test.
  Keep `-race`, `go vet`, `-W error` and each file of `make docs-check`. See [The test bar](CONTRIBUTING.md#the-test-bar).
- **Compatibility.** A new daemon works with old clients, old helpers in sandboxes that run, and old state files.
  Do not remove or rename a route, a field or an error code of the HTTP API. Do not change the meaning of a frame or a helper command.
  Add a field of the state file with `omitempty`. See [Compatibility](CONTRIBUTING.md#compatibility).
- **Documentation.** Change the documentation in the same pull request as the code.
  All pages follow ASD-STE100 as [docs/STYLE.md](docs/STYLE.md) gives it. `make docs-check` must pass.
  Take each statement from the code, and give the source file as a link.
- **Not proven.** Say what you did not prove. Keep the sections "Not proven" and "Limits" of each page true.
  Do not write that something works if nobody ran it.
- **Commits.** Use the style of `git log` and of [Commit messages](CONTRIBUTING.md#commit-messages).
  Add no attribution lines to a commit message or to a pull request: no `Co-Authored-By` and no link to a session of an AI tool.
- **Security.** Do not open a public issue for a vulnerability. [SECURITY.md](SECURITY.md) gives the procedure.

## Commands

| Task | Command |
|---|---|
| Build `bin/boxfork` | `make build` |
| Build `bin/boxfork-control` | `make control` |
| Run all tests | `make test` |
| Run one part of the tests | `make test-go`, `make test-control`, `make test-operator`, `make test-python`, `make test-typescript`, `make test-install` |
| Run the tests of the provider of OpenEnv | `make test-openenv` |
| Check the documentation | `make docs-check` |
| Build the site | `npm ci` and then `npm run build` in `site/` |
| Build a release into `dist/` | `make dist VERSION=<version>` |

The tests need no container engine. `make test` needs Go 1.26 or later, Python 3.9 or later and Bun.
[docs/development.md](docs/development.md) gives the tools, and [docs/testing.md](docs/testing.md) gives the kinds of test.

## Where things are

| Path | Content |
|---|---|
| [cmd/boxfork](cmd/boxfork) | The program `boxfork`: the daemon, the CLI and the MCP server |
| [internal/sandbox](internal/sandbox) | The manager: sandboxes, snapshots, pools, suspend, volumes, the state file |
| [internal/api](internal/api) | The HTTP API |
| [internal/guest](internal/guest) | The helper in each sandbox, and its protocol |
| [internal/engine](internal/engine) | The Docker driver and the test engine |
| [sdk/python](sdk/python), [sdk/typescript](sdk/typescript) | The SDKs |
| [operator](operator), [control](control) | Kubernetes, and the control service `boxfork-control` |
| [scripts](scripts) | The installer, the proof scripts and the checkers of the documentation |
| [docs](docs) | All documentation. [docs/README.md](docs/README.md) is the index. |
| [site](site) | The site boxfork.dev. It copies the pages from `docs/`. |

[docs/architecture.md](docs/architecture.md) gives the design, and [docs/decisions.md](docs/decisions.md) gives the reason for each decision.

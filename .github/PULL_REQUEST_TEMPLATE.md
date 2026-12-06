<!-- Read CONTRIBUTING.md before you open a pull request. Delete each item that does not apply, and say why. -->

## Change

<!-- Say what changed and why. One pull request has one topic. -->

## Issue

<!-- Give the issue, for example: Closes #12. -->

## Checklist

- [ ] The pull request has one topic.
- [ ] A test fails without the change and passes with it. The name of the test is in the description.
- [ ] `make test` passes. The last lines of its output are below.
- [ ] `make docs-check` passes. The last lines of its output are below.
- [ ] CI passes: all jobs of the workflows `fast` and `e2e`.
- [ ] A new feature has an end-to-end check of its outcome in a proof script that CI runs.
- [ ] The documentation changes in this pull request: the page in `docs/`, the help text of a flag and `README.md`, where the change touches them.
- [ ] If the change completes or adds an item, I changed its row in `ROADMAP.md` and its issue.
- [ ] I did not lower a test bar. I did not delete a test or an assertion. I did not add a skip, a retry or a longer time limit.
- [ ] I did not change an expected value to the value of the new code without a reason.
- [ ] The HTTP API stays compatible. The change does not remove or change a route, a field or an error code. A new field in a request is optional.
- [ ] The protocol of the helper stays compatible. A new helper command has a path for an old helper. For a change to the helper, I increased `Version` in `internal/guest/main.go`.
- [ ] The state file stays compatible. No JSON key changes its name or meaning. A new field has `omitempty`.
- [ ] Each new safety rule has a break-it check. The defect that I put in and the test that found it are below.
- [ ] If the test engine cannot show the behavior, I did a run on a real engine. The engine, its version, the isolation, the chip type and the output are below.

## Output

```text
$ make test

$ make docs-check

```

## Not proven

<!-- Say what you did not prove. -->

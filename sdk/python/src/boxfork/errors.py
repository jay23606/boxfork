"""Errors raised by the SDK."""

from __future__ import annotations


class BoxforkError(Exception):
    """Base class of every error this SDK raises."""


class DaemonUnreachable(BoxforkError):
    """No answer came from the daemon: it is not running, or the address is wrong."""


class APIError(BoxforkError):
    """The daemon answered with an error."""

    def __init__(self, status: int, code: str, message: str):
        super().__init__(message)
        self.status = status
        self.code = code
        self.message = message


class NotFound(APIError):
    """The sandbox, snapshot, volume, pool or file does not exist. A sandbox may have timed out."""


class Unauthorized(APIError):
    """The API key is missing or wrong."""


class GPUUnavailable(APIError):
    """The host has no free GPU of the kind asked for."""


class GPUCheckFailed(APIError):
    """A container does not see the GPUs it was given, or its GPU driver fails.

    The fault is in the engine or the driver, not in the request. On a create
    or fork, no sandbox is made. On a reset, the sandbox stays as it was. On a
    wake, the sandbox stays suspended with its files. ``code`` is
    ``gpu_check_failed``.
    """


class SandboxReset(APIError):
    """The sandbox was reset to a snapshot while the command or file operation ran, and it was stopped.

    The sandbox now has the snapshot's files. Run the command again if it is still wanted.
    """


class BridgeCut(BoxforkError):
    """A connection to a port of a sandbox ended before the program in the
    sandbox closed its side.

    The daemon resets the connection for that, which is the one thing it can
    say in a stream of raw bytes: the sandbox was killed or reset, it reached
    its timeout, or the daemon stopped. What was read is not a whole answer.
    """


class CommandError(BoxforkError):
    """A command run with check=True ended with a non-zero exit code, a signal or a timeout."""

    def __init__(self, result, what: str = "the command"):
        why = "timed out" if result.timed_out else (
            f"was ended by signal {result.signal}" if result.signal else f"exited with code {result.exit_code}")
        tail = (result.stderr or result.stdout).strip()[-500:]
        super().__init__(f"{what} {why}" + (f": {tail}" if tail else ""))
        self.result = result


class StepFailed(CommandError):
    """A step of :func:`boxfork.run_steps` failed for a reason of its own: an
    exit code that is not 0 or a signal.

    The sandbox still ran, so a new sandbox does not help and the helper does
    not run the step again.
    """

    def __init__(self, step: int, command, result, completed=()):
        super().__init__(result, f"step {step} ({command!r})")
        #: The number of the step, from 1.
        self.step = step
        #: The command of the step.
        self.command = command
        #: The result of each step that completed before this one, as
        #: ``StepsResult.results`` holds them. The helper deletes its
        #: snapshots, so these results are what is left of those steps.
        self.completed = tuple(completed)


class TooManyRestarts(BoxforkError):
    """The sandbox of a :func:`boxfork.run_steps` task ended more times than
    ``max_restarts`` permits."""

    def __init__(self, step: int, command, restarts: int, reason: BoxforkError, completed=()):
        ended = (f"its sandbox ended again after {restarts} new ones, which is the limit of max_restarts;"
                 " of the last end the daemon said" if restarts else
                 "its sandbox ended, and max_restarts is 0; of that end the daemon said")
        super().__init__(f"step {step} ({command!r}) did not finish: {ended}: {reason}")
        #: The number of the step, from 1.
        self.step = step
        #: The command of the step.
        self.command = command
        #: How many new sandboxes the helper started.
        self.restarts = restarts
        #: The error of the last end, as far as the daemon gives it.
        self.reason = reason
        #: The result of each step that completed, as ``StepsResult.results``
        #: holds them.
        self.completed = tuple(completed)


class LeftBehind(BoxforkError):
    """What a :func:`boxfork.run_steps` task could not remove.

    After a task that completed, the caller gets this in place of the result,
    and ``result`` holds what the task did. So the work of the task is not
    lost with the leak.

    After a task that failed, the error of the task reaches the caller and
    this one is the context of that error. An interrupt and a cancel reach the
    caller the same way.

    A sandbox stays until its timeout, and a snapshot stays. Remove them with
    ``Sandbox.connect(id).kill()`` and ``Snapshot.list()``, and delete each
    snapshot whose ``metadata`` holds ``mark``.
    """

    def __init__(self, sandboxes, snapshots, reason: BoxforkError, mark, result=None):
        stays = " and ".join(what for what in (
            "the sandboxes " + ", ".join(sandboxes) if sandboxes else "",
            "the snapshots " + ", ".join(snapshots) if snapshots else "") if what)
        super().__init__("run_steps could not remove everything that it made: %s; the reason: %s. "
                         "Each snapshot of the task has the metadata %s."
                         % (stays or "it cannot say what stays", reason, mark))
        #: The ids of the sandboxes that the helper could not kill.
        self.sandboxes = tuple(sandboxes)
        #: The ids of the snapshots that the helper could not delete.
        self.snapshots = tuple(snapshots)
        #: The first error of the daemon that stopped the removal.
        self.reason = reason
        #: The metadata that each snapshot of the task carries. It finds a
        #: snapshot whose id the helper never heard.
        self.mark = dict(mark)
        #: What the task did, for a task that completed; None for one that failed.
        self.result = result


def from_response(status: int, code: str, message: str) -> APIError:
    if status == 401:
        return Unauthorized(status, code, message)
    if status == 404:
        return NotFound(status, code, message)
    if code == "gpu_unavailable":
        return GPUUnavailable(status, code, message)
    if code == "gpu_check_failed":
        return GPUCheckFailed(status, code, message)
    if code == "sandbox_reset":
        return SandboxReset(status, code, message)
    return APIError(status, code, message)

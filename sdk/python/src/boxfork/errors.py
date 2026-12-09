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

    def __init__(self, result):
        why = "timed out" if result.timed_out else (
            f"was ended by signal {result.signal}" if result.signal else f"exited with code {result.exit_code}")
        tail = (result.stderr or result.stdout).strip()[-500:]
        super().__init__(f"the command {why}" + (f": {tail}" if tail else ""))
        self.result = result


def from_response(status: int, code: str, message: str) -> APIError:
    if status == 401:
        return Unauthorized(status, code, message)
    if status == 404:
        return NotFound(status, code, message)
    if code == "gpu_unavailable":
        return GPUUnavailable(status, code, message)
    if code == "sandbox_reset":
        return SandboxReset(status, code, message)
    return APIError(status, code, message)

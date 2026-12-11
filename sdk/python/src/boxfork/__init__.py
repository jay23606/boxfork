"""boxfork: isolated CPU and GPU sandboxes for AI agents, on your own machines.

    from boxfork import Sandbox

    with Sandbox.create("python:3.12") as sbx:
        sbx.files.write("/work/hello.py", "print('hello')")
        print(sbx.run("python3 /work/hello.py").stdout)

The same calls for asyncio are in :mod:`boxfork.aio`: ``AsyncSandbox``,
``AsyncPool``, ``AsyncSnapshot`` and ``AsyncVolume``.
"""

from .errors import (BoxforkError, APIError, BridgeCut, CommandError, DaemonUnreachable, GPUCheckFailed, GPUUnavailable, LeftBehind,
                     NotFound, SandboxReset, StepFailed, TooManyRestarts, Unauthorized)
from .sandbox import (GPU, CommandResult, Entry, Mount, Pool, PortForward, PortStream, Sandbox, SandboxInfo, Snapshot, Volume,
                      gpus, host_info, run_steps, StepsResult)
from .aio import AsyncPool, AsyncPortForward, AsyncPortStream, AsyncSandbox, AsyncSnapshot, AsyncVolume
from .toolkit import Toolkit, ToolResult

__all__ = [
    "Sandbox", "SandboxInfo", "Snapshot", "Volume", "Pool", "Mount", "CommandResult", "Entry", "GPU", "gpus", "host_info",
    "PortForward", "PortStream", "run_steps", "StepsResult",
    "AsyncSandbox", "AsyncSnapshot", "AsyncVolume", "AsyncPool", "AsyncPortForward", "AsyncPortStream",
    "Toolkit", "ToolResult",
    "BoxforkError", "APIError", "NotFound", "Unauthorized", "GPUUnavailable", "GPUCheckFailed", "SandboxReset", "DaemonUnreachable",
    "CommandError", "BridgeCut", "StepFailed", "TooManyRestarts", "LeftBehind",
]
__version__ = "0.4.1"

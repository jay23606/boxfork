"""boxfork: isolated CPU and GPU sandboxes for AI agents, on your own machines.

    from boxfork import Sandbox

    with Sandbox.create("python:3.12") as sbx:
        sbx.files.write("/work/hello.py", "print('hello')")
        print(sbx.run("python3 /work/hello.py").stdout)
"""

from .errors import (BoxforkError, APIError, CommandError, DaemonUnreachable, GPUUnavailable, NotFound, SandboxReset,
                     Unauthorized)
from .sandbox import (GPU, CommandResult, Entry, Mount, Pool, Sandbox, SandboxInfo, Snapshot, Volume, gpus,
                      host_info)
from .toolkit import Toolkit, ToolResult

__all__ = [
    "Sandbox", "SandboxInfo", "Snapshot", "Volume", "Pool", "Mount", "CommandResult", "Entry", "GPU", "gpus", "host_info",
    "Toolkit", "ToolResult",
    "BoxforkError", "APIError", "NotFound", "Unauthorized", "GPUUnavailable", "SandboxReset", "DaemonUnreachable",
    "CommandError",
]
__version__ = "0.1.0"

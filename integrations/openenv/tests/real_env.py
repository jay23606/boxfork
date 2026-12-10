"""A real server of an environment of OpenEnv, for the tests.

The application comes from `create_app` of OpenEnv, which is what the CLI of
OpenEnv puts in an image that it builds. Thus a test that drives a client of
OpenEnv against this server goes through the WebSocket, the HTTP routes and
the MCP route of OpenEnv itself. `fake_env.py` speaks HTTP alone, and the
client of OpenEnv needs the WebSocket, so the two files do not replace one
another: `test_provider.py` calls the provider, and `test_real_env.py`
drives the client.

The environment echoes the message of an action, counts the steps of the
episode, reports the token that the caller put in its environment, and has
one tool of its own, so a test can read the tools of the environment.

    python3 real_env.py <port> [ready|unready]

`ready` serves the environment. `unready` serves the same environment with
one change: `/health` answers 503 for ever. That is a server that runs and
never becomes ready, which is what the provider must report as a timeout and
what OpenEnv must answer by releasing the provider.

The imports are the standard library, the `openenv` package and the packages
that it brings: FastAPI, uvicorn and FastMCP. Nothing else.
"""

import os
import socket
import sys
from typing import Any, Optional

import uvicorn
from fastmcp import FastMCP
from openenv.core.env_server.http_server import create_app
from openenv.core.env_server.mcp_environment import MCPEnvironment
from openenv.core.env_server.types import Action, Observation, State

#: The line that the server writes before it serves, as `fake_env.py` writes
#: one. It is the first line of the log of the provider in the sandbox, so a
#: run that fails shows whether the server of the environment ever started.
HELLO = "real_env: the server of the environment started"

#: The one tool of the environment. A test reads it with the tool client of
#: OpenEnv and calls it.
TOOL_NAME = "shout"


class EchoAction(Action):
    """What a step of this environment takes."""

    message: str = ""


class EchoObservation(Observation):
    """What a step of this environment gives back."""

    message: str = ""
    token: str = ""
    steps: int = 0


def build_tools() -> FastMCP:
    """The MCP server that holds the tools of the environment."""
    tools = FastMCP("real-env-tools")

    @tools.tool()
    def shout(text: str) -> str:
        """Return the text in capitals."""
        return text.upper()

    return tools


class EchoEnv(MCPEnvironment):
    """An environment that echoes the message of an action.

    `MCPEnvironment` is the class of OpenEnv for an environment with tools.
    It answers `list_tools` and `call_tool` itself and hands every other
    action to `_step_impl`.
    """

    SUPPORTS_CONCURRENT_SESSIONS = True

    def __init__(self) -> None:
        super().__init__(build_tools())
        self._state = State(episode_id="e1", step_count=0)

    def reset(self, seed: Optional[int] = None, episode_id: Optional[str] = None,
              **kwargs: Any) -> EchoObservation:
        self._state = State(episode_id=episode_id or "e1", step_count=0)
        return EchoObservation(message="", steps=0, reward=0.0,
                               token=os.environ.get("OPENENV_TOKEN", ""))

    def _step_impl(self, action: Action, timeout_s: Optional[float] = None,
                   **kwargs: Any) -> EchoObservation:
        self._state.step_count += 1
        return EchoObservation(message=getattr(action, "message", ""),
                               steps=self._state.step_count, reward=1.0,
                               token=os.environ.get("OPENENV_TOKEN", ""))

    @property
    def state(self) -> State:
        return self._state


#: The application, as a module of an environment of OpenEnv holds it.
app = create_app(EchoEnv, EchoAction, EchoObservation, env_name="real_env")


class NeverReady:
    """The real application, with `/health` answering 503 for ever.

    Every other route is the one of the application, so this is a server
    that runs and serves and never reports itself ready.
    """

    BODY = b'{"status": "starting"}'

    def __init__(self, wrapped: Any) -> None:
        self._wrapped = wrapped

    async def __call__(self, scope: Any, receive: Any, send: Any) -> None:
        if scope.get("type") == "http" and scope.get("path") == "/health":
            await send({"type": "http.response.start", "status": 503,
                        "headers": [(b"content-type", b"application/json"),
                                    (b"content-length", str(len(self.BODY)).encode())]})
            await send({"type": "http.response.body", "body": self.BODY})
            return
        await self._wrapped(scope, receive, send)


def main(argv: Any) -> None:
    port = int(argv[0])
    mode = argv[1] if len(argv) > 1 else "ready"
    if mode not in ("ready", "unready"):
        raise SystemExit(f"real_env.py: {mode!r} is not a mode; give ready or unready")
    served = NeverReady(app) if mode == "unready" else app
    # A port that is taken must read as what it is, and not as a server that
    # never answered, so the check comes first. The port comes from
    # `ports.py`, below the range that the kernel hands out, so nothing
    # takes it between this check and the listener of uvicorn.
    try:
        with socket.socket() as one:
            one.bind(("127.0.0.1", port))
    except OSError as e:
        print("real_env: cannot listen on 127.0.0.1:%d: %s" % (port, e), flush=True)
        raise SystemExit(3)
    # The provider reads the output of the server when it reports a failure,
    # so the line goes out before the server serves.
    print(HELLO, flush=True)
    uvicorn.run(served, host="127.0.0.1", port=port, log_level="warning")


if __name__ == "__main__":
    main(sys.argv[1:])

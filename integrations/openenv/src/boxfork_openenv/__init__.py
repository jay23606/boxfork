"""boxfork-openenv: a provider of OpenEnv that runs each environment in a sandbox.

    from boxfork_openenv import BoxforkProvider
    from envs.echo_env import EchoEnv

    with EchoEnv.from_docker_image(IMAGE, provider=BoxforkProvider()).sync() as env:
        print(env.reset().observation)

The provider starts the image of the environment as a boxfork sandbox, starts
the server of the environment in the sandbox, and gives OpenEnv a local
address that reaches port 8000 of the sandbox through the port bridge of the
daemon. The sandbox runs under the isolation of the daemon, gVisor where the
daemon has it.

:func:`pooled_sandboxes` keeps sandboxes of one image started, so that the
create of each environment of a trainer takes no time.
"""

from .provider import (DEFAULT_PORT, DEFAULT_READY_TIMEOUT, DEFAULT_TIMEOUT, ENV_YAML, FILE_PREFIX,
                       START_OPTIONS, BoxforkProvider, LeftBehind, ServerDied, answers_200, env_yaml_path, hide, openenv_app,
                       isolation_of, log_path, pid_path, plain, pooled_sandboxes, process_places, sandbox_port,
                       server_command, server_output,
                       server_runs,
                       start_server)

__all__ = [
    "BoxforkProvider",
    "ServerDied",
    "LeftBehind",
    "pooled_sandboxes",
    "openenv_app",
    "env_yaml_path",
    "server_command",
    "sandbox_port",
    "process_places",
    "isolation_of",
    "start_server",
    "server_runs",
    "server_output",
    "answers_200",
    "hide",
    "plain",
    "DEFAULT_PORT",
    "DEFAULT_TIMEOUT",
    "DEFAULT_READY_TIMEOUT",
    "FILE_PREFIX",
    "log_path",
    "pid_path",
    "ENV_YAML",
    "START_OPTIONS",
]
__version__ = "0.3.1"

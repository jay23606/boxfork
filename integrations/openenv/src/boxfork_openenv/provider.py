"""The provider of OpenEnv that runs each environment in a boxfork sandbox.

An environment of OpenEnv is a container image. Its server answers ``reset``,
``step`` and ``state`` over HTTP and over a WebSocket on port 8000. This
module starts that image as a sandbox, starts the server in the sandbox, and
gives OpenEnv a local address that reaches the port through the port bridge
of the daemon.

The parts that read and write in a sandbox are functions of this module, and
each one takes the sandbox. :class:`BoxforkProvider` puts them in the order
that the contract of OpenEnv asks for.

The imports are the standard library, the Python SDK of boxfork, PyYAML and
the core package of OpenEnv. Nothing else.
"""

from __future__ import annotations

import shlex
import time
import urllib.error
import urllib.request
from typing import Any, Dict, Iterable, Mapping, Optional, Sequence, Set, Tuple

import yaml
from boxfork import Pool, PortForward, Sandbox

# The module, not the package: the package of the providers also imports
# UVProvider, which needs more of OpenEnv than a provider of containers does.
from openenv.core.containers.runtime.providers import ContainerProvider

#: The port that an environment of OpenEnv serves.
DEFAULT_PORT = 8000

#: The life of the sandbox, in seconds. `boxfork run` uses the same four hours.
DEFAULT_TIMEOUT = 4 * 60 * 60

#: Seconds that :meth:`BoxforkProvider.wait_for_ready` waits. The providers
#: of OpenEnv for Modal and for Daytona wait the same time, because a sandbox
#: pulls an image and then starts a server.
DEFAULT_READY_TIMEOUT = 120.0

#: The start of the names that the provider writes in the sandbox. The id of
#: the sandbox follows it, so that two sandboxes never share a file.
#:
#: A sandbox of a container engine has a `/tmp` of its own, and one name
#: would do. A sandbox of the test server is a process of the host, and
#: there every sandbox of every run of the tests writes the same `/tmp`. One
#: name made two suites running at the same time read each other's output.
FILE_PREFIX = "/tmp/boxfork-openenv-server"

#: Where the CLI of OpenEnv puts `openenv.yaml` in an image that it builds.
ENV_YAML = "/app/env/openenv.yaml"

#: Lines of the output of the server that a failure reports.
LOG_LINES = 40

#: Characters of the output of the server that a failure reports.
LOG_CHARS = 2000

#: The seconds between two polls of `/health`. The last one repeats.
#:
#: A poll that finds no server opens a local connection, and that costs one
#: exec of the helper on the daemon and two threads in this process. A
#: server needs seconds to start, so a quicker first poll buys nothing and
#: 64 environments that start together make the cost real. The provider of
#: OpenEnv for Docker polls every 0.5 s, and the one for Modal every 1 s.
POLL_DELAYS = (0.25, 0.5, 1.0)

#: Seconds that one poll of `/health` waits for its answer. A server that
#: takes a connection and answers nothing holds a poll for the whole of it.
POLL_TIMEOUT = 5.0

#: The shortest poll. A wait whose deadline has nearly come still asks once,
#: because a server that answers at the last moment is a ready server.
MIN_POLL = 0.05

# The options that start_container takes. A caller that names anything else
# gets a failure, and not a sandbox that quietly differs from the one the
# caller asked for. `env` is not in the list on purpose: an environment
# variable of the caller belongs to the server, and the note on
# BoxforkProvider says why.
START_OPTIONS = frozenset({
    "cmd", "local_port", "pool", "timeout", "cpus", "memory_mb", "network", "metadata",
    # `from_env` of OpenEnv lifts this one out of its keyword arguments and
    # gives it to start_container, so a provider that does not take it
    # refuses every caller who writes it. One is the only number this
    # provider serves; WORKERS_OF_UVICORN says why.
    "workers",
})

#: The number of workers of uvicorn that the provider serves. An environment
#: of OpenEnv keeps the state of its episode in the process of its server,
#: so a second worker is a second episode.
WORKERS_OF_UVICORN = 1


def log_path(sandbox_id: str, tmp: str = "/tmp") -> str:
    """Where the server of that sandbox writes its output.

    `tmp` is the sandbox's directory for temporary files: `/tmp` in a
    sandbox that is a container, and the directory that `TMPDIR` names in a
    sandbox of the `process` isolation, which may write in its own folder
    alone; see :func:`process_places`.
    """
    return f"{FILE_PREFIX.replace('/tmp', tmp.rstrip('/') or '/', 1)}-{sandbox_id}.log"


def pid_path(sandbox_id: str, tmp: str = "/tmp") -> str:
    """Where the provider writes the process id of that sandbox's server.
    `tmp` is as for :func:`log_path`."""
    return f"{FILE_PREFIX.replace('/tmp', tmp.rstrip('/') or '/', 1)}-{sandbox_id}.pid"


class ServerDied(RuntimeError):
    """The server of the environment stopped while the provider waited for it."""


class LeftBehind(RuntimeError):
    """A sandbox that the provider could not kill, and its id.

    It never reaches a caller on its own. It rides as the context of an
    exit that must win, which is a `KeyboardInterrupt` or a `SystemExit` of
    the user during the wait, so that the traceback still names the sandbox
    that stays.
    """


# ----------------------------------------------------------------------
# The work in a sandbox. Each function takes the sandbox.
# ----------------------------------------------------------------------


def openenv_app(yaml_text: str) -> Optional[str]:
    """The `app` field of the text of an `openenv.yaml`, or None.

    `openenv.yaml` gives the application of ASGI as `<module>:<name>`, for
    example `server.app:app`. A text that is not a mapping, a text without
    the field, and a field that is not a string, each give None.
    """
    try:
        data = yaml.safe_load(yaml_text)
    except yaml.YAMLError:
        return None
    if not isinstance(data, dict):
        return None
    app = data.get("app")
    if not isinstance(app, str):
        return None
    return app.strip() or None


def env_yaml_path(sandbox: Any) -> Optional[str]:
    """The path of `openenv.yaml` in the sandbox, or None.

    The CLI of OpenEnv puts the file at `/app/env/openenv.yaml`. An image of
    an earlier layout keeps it somewhere else below `/app`.
    """
    if sandbox.files.exists(ENV_YAML):
        return ENV_YAML
    # The errors of find go nowhere, so a message about a directory that is
    # missing is not taken for a path.
    found = sandbox.run(
        "find /app -maxdepth 4 -name openenv.yaml -print 2>/dev/null | head -n 1")
    path = found.stdout.strip()
    return path if path.startswith("/") else None


def sandbox_port(sandbox: Any) -> int:
    """The port of the sandbox that the server of the environment listens on.

    A sandbox of the `process` isolation of the daemon is not a container: it
    is a folder and a Linux user of its own, every sandbox shares one
    loopback, and the daemon gives each one a range of TCP ports of its own.
    The sandbox reads the first of them from `BOXFORK_PORT`. The server takes
    that port, because a port outside the range is refused: by the kernel
    where it governs ports, and by the daemon for the port bridge.

    A sandbox that is a container has a loopback of its own and no such
    range. It gets `DEFAULT_PORT`, 8000, as it always did.
    """
    found = sandbox.run('printf %s "${BOXFORK_PORT:-}"')
    text = (found.stdout or "").strip()
    if not text.isdigit():
        return DEFAULT_PORT
    return check_port(int(text))


def isolation_of(sandbox: Any) -> str:
    """The isolation the daemon reports for a sandbox, or "" where it says
    none."""
    info = getattr(sandbox, "info", None)
    return getattr(info, "isolation", "") or ""


def process_places(sandbox: Any) -> Tuple[int, str]:
    """The port and the directory for temporary files of a sandbox of the
    `process` isolation, in one command.

    Such a sandbox is a folder and a Linux user of the container the daemon
    runs in. It listens on a port of its own range (see :func:`sandbox_port`)
    and writes in its own folder alone: the `/tmp` of the machine is every
    sandbox's and none of them may write there. The daemon names a
    directory of the folder in `TMPDIR`, and the server's output goes there.
    """
    found = sandbox.run('printf "%s %s" "${BOXFORK_PORT:-}" "${TMPDIR:-/tmp}"')
    port_text, _, tmp = (found.stdout or "").strip().partition(" ")
    port = check_port(int(port_text)) if port_text.isdigit() else DEFAULT_PORT
    return port, tmp.strip() or "/tmp"


def server_command(sandbox: Any, port: int = DEFAULT_PORT) -> str:
    """The command that starts the server of the environment in the sandbox.

    The command comes from the `app` field of `openenv.yaml`:
    `cd <root of the environment> && exec python -m uvicorn <app> --host
    127.0.0.1 --port <port>`. The root of the environment is the directory of
    `openenv.yaml`.

    The server listens on the loopback of the sandbox alone. The bridge
    dials `127.0.0.1` and then `::1` inside the sandbox (decision 26), so
    nothing else has to reach the port. The provider of OpenEnv for Modal
    gives `0.0.0.0`, which its tunnel needs; a sandbox needs no such thing,
    and every address of the sandbox would also offer the server, which runs
    the code of the policy, to other sandboxes wherever the engine does not
    separate them.

    `exec` makes the server the process whose id the provider writes. Thus
    the check for a server that stopped reads the server itself.

    Raises:
        ValueError: The sandbox has no `openenv.yaml`, or that file has no
            `app` field. The message says to give the command as `cmd`.
    """
    path = env_yaml_path(sandbox)
    if path is None:
        raise ValueError(
            "the provider found no openenv.yaml in the sandbox, and the API of "
            "the daemon reports no CMD of an image. Give the command of the "
            "server as cmd, for example cmd='cd /app/env && exec python -m "
            "uvicorn server.app:app --host 127.0.0.1 --port 8000'.")
    app = openenv_app(sandbox.files.read(path))
    if app is None:
        raise ValueError(
            f"{path} in the sandbox has no app field, so the provider cannot "
            "build the command of the server. Give the command as cmd.")
    root = path.rsplit("/", 1)[0] or "/"
    return (f"cd {shlex.quote(root)} && exec python -m uvicorn {shlex.quote(app)} "
            f"--host 127.0.0.1 --port {port}")


def start_server(sandbox: Any, cmd: str, env_vars: Optional[Mapping[str, str]] = None,
                 tmp: str = "/tmp") -> None:
    """Start the server in the sandbox and leave it running.

    A job that a command leaves in the background keeps running, and the
    daemon never ends it. The output goes to a file, so the job holds no pipe
    of the command open and the command returns at once.

    The environment variables reach this command alone. The request that
    created the sandbox carried none of them.

    The log file is made first, in the foreground. A redirection of the job
    that fails, which an image with a `/tmp` that cannot be written gives,
    is the failure of a job whose status nothing reads: the status of the
    whole command would be the status of the `echo` that follows, zero. The
    caller would then read `ServerDied` with the message of a server that
    wrote nothing, which is what a sandbox without enough memory gives.

    Raises:
        RuntimeError: The command that starts the server failed, or the log
            file of the server could not be made.
    """
    log, pid = log_path(sandbox.id, tmp), pid_path(sandbox.id, tmp)
    start = (f": > {log} || exit 1\n"
             f"nohup sh -c {shlex.quote(cmd)} >> {log} 2>&1 &\n"
             f"echo $! > {pid}\n")
    result = sandbox.run(start, env=env_vars)
    if not result.ok:
        raise RuntimeError(
            "the command that starts the server failed with exit code "
            f"{result.exit_code}: {shorten(result.stderr or result.stdout)}")


def server_runs(sandbox: Any, tmp: str = "/tmp") -> bool:
    """Whether the process of the server is still in the sandbox.

    A failure of the check itself counts as a server that runs. The caller
    then waits for the whole time that it asked for, and reads a timeout.
    """
    try:
        seen = sandbox.run(
            f"kill -0 $(cat {pid_path(sandbox.id, tmp)}) 2>/dev/null && echo RUNS || echo GONE")
    except Exception:
        return True
    return "GONE" not in seen.stdout


def server_output(sandbox: Any, secrets: Iterable[str] = (), tmp: str = "/tmp") -> str:
    """The last lines of the output of the server in the sandbox.

    Each value in `secrets` is replaced, and :func:`hide` says what that
    does and does not cover. The characters that drive a terminal go as
    well; see :func:`plain`.
    """
    log = log_path(sandbox.id, tmp)
    try:
        text = sandbox.run(f"tail -n {LOG_LINES} {log} 2>/dev/null").stdout
    except Exception as e:
        return f"the provider could not read {log} in the sandbox: {e}"
    if not text.strip():
        # A server that the kernel stopped writes nothing at all. That is
        # what a machine without enough memory or without enough processes
        # gives, and the message must not leave the reader with no next step.
        return (f"the server wrote nothing to {log} in the sandbox. A server that "
                "the kernel stopped for memory or for processes writes nothing: give the "
                "sandbox more with memory_mb, or start fewer environments at the same time.")
    return (f"The last lines of {log} in the sandbox:\n"
            f"{shorten(plain(hide(text, secrets)))}")


def hide(text: str, secrets: Iterable[str]) -> str:
    """Each value of `secrets` in the text, replaced by three stars.

    The longest value goes first, so that one value which holds another
    leaves no tail: `hf_abc` taken out of `hf_abc123456` first would leave
    `123456` in the text.

    **The match is exact, and that is the whole of it.** A server that
    prints a part of a value, the value in another form, or the value with
    anything between its characters defeats this. A value of one or two
    characters, such as the `1` of `DEBUG=1`, replaces every place those
    characters appear.
    """
    for value in sorted({value for value in secrets if value}, key=len, reverse=True):
        text = text.replace(value, "***")
    return text


def plain(text: str) -> str:
    """The text without the characters that drive a terminal.

    The output of the server is the bytes of an image that the caller did
    not write, and it reaches the terminal of a trainer and the log of CI.
    An escape sequence there clears a screen or hides a line. A newline and
    a tab stay; every other character that does not print becomes `?`, so
    that the reader sees something was taken out.
    """
    return "".join(c if c in "\n\t" or c.isprintable() else "?" for c in text)


def shorten(text: str) -> str:
    """The end of the text, at most LOG_CHARS characters."""
    text = text or ""
    if len(text) <= LOG_CHARS:
        return text
    return "...(the start is left out)...\n" + text[-LOG_CHARS:]


#: The opener that every poll of `/health` uses, made one time.
_OPENER: Optional[urllib.request.OpenerDirector] = None


def answers_200(url: str, timeout: float = POLL_TIMEOUT) -> bool:
    """Whether a GET of the address answers 200.

    The request asks no proxy. The local port of a forward is on the loopback
    of this machine, and a proxy that this machine names for HTTP does not
    reach it. A bridge of the SDK refuses a proxy for the same reason.
    """
    global _OPENER
    if _OPENER is None:
        _OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    try:
        with _OPENER.open(url, timeout=timeout) as answer:
            return answer.status == 200
    except urllib.error.HTTPError as e:
        # A status of 400 and above arrives as an error that holds the body
        # open. Only 200 is ready, so the status alone does not matter.
        e.close()
        return False
    except (urllib.error.URLError, OSError):
        return False


def delays(every: Sequence[float] = POLL_DELAYS) -> Iterable[float]:
    """The seconds to wait between polls. The last value repeats."""
    for one in every[:-1]:
        yield one
    while True:
        yield every[-1]


def pooled_sandboxes(
    image: str,
    size: int,
    *,
    cpus: Optional[float] = None,
    memory_mb: Optional[int] = None,
    network: bool = True,
    url: Optional[str] = None,
    api_key: Optional[str] = None,
) -> Pool:
    """Keep `size` sandboxes of one image started, for many environments.

    A trainer that starts many environments calls this one time. It then
    makes a provider for each environment with the same `image`, `cpus`,
    `memory_mb` and `network`. The daemon hands out a waiting sandbox only
    for a request of exactly that kind::

        pool = pooled_sandboxes(IMAGE, 16).wait()
        envs = [EchoEnv.from_docker_image(IMAGE, provider=BoxforkProvider()).sync()
                for _ in range(16)]
        ...
        pool.delete()

    The call returns at once, and `wait()` of the pool waits for the
    sandboxes. The pool stays until the caller deletes it.
    """
    return Pool.create(image, size=size, cpus=cpus, memory_mb=memory_mb, network=network,
                       url=url, api_key=api_key)


def check_port(port: int) -> int:
    """The port, when it is a port. A bad one raises `ValueError` here, and
    not after the provider started a sandbox and a server."""
    if not isinstance(port, int) or isinstance(port, bool) or not 1 <= port <= 65535:
        raise ValueError(f"{port!r} is not a port of a sandbox; give a number from 1 to 65535")
    return port


# ----------------------------------------------------------------------
# The provider
# ----------------------------------------------------------------------


class BoxforkProvider(ContainerProvider):
    """A provider of OpenEnv that runs one environment in a boxfork sandbox.

    The provider owns one sandbox, as the providers of OpenEnv for Modal and
    for Daytona do. A trainer that runs many environments at the same time
    makes one provider for each of them, which is what
    `EnvClient.from_docker_image` does::

        from boxfork_openenv import BoxforkProvider
        from envs.echo_env import EchoEnv

        with EchoEnv.from_docker_image(IMAGE, provider=BoxforkProvider()).sync() as env:
            print(env.reset().observation)

    The same provider serves the asynchronous client of OpenEnv. OpenEnv
    starts a container with plain blocking code in both cases, and the local
    listener of the forward takes a connection of `asyncio` as it takes any
    other connection.

    **The environment variables go to the command that starts the server.**
    The provider never gives them to the request that creates the sandbox.
    The CLI of boxfork keeps the same rule for `boxfork run --env`. They
    reach the server and every process that the server starts, which for a
    coding environment includes the code that it runs for the policy; that
    is what a container gives and no more. Two results follow:

    - The daemon writes no environment variable of the caller to its state
      file.
    - A pool can serve the sandbox. The daemon never hands out a waiting
      sandbox for a request that carries `env`.
    """

    def __init__(
        self,
        *,
        image: Optional[str] = None,
        cmd: Optional[str] = None,
        env_vars: Optional[Mapping[str, str]] = None,
        port: Optional[int] = None,
        local_port: int = 0,
        timeout: Optional[float] = DEFAULT_TIMEOUT,
        cpus: Optional[float] = None,
        memory_mb: Optional[int] = None,
        network: bool = True,
        pool: Optional[int] = None,
        metadata: Optional[Mapping[str, str]] = None,
        ready_timeout: float = DEFAULT_READY_TIMEOUT,
        url: Optional[str] = None,
        api_key: Optional[str] = None,
    ):
        """
        Args:
            image: The image of the environment, for a caller that gives none
                to :meth:`start_container`. A client of OpenEnv that owns the
                start of the provider needs this one.
            cmd: The command that starts the server in the sandbox. Left out,
                the provider reads `openenv.yaml` in the sandbox.
            env_vars: Environment variables for the server, for a caller that
                gives none to :meth:`start_container`.
            port: The port that the server listens on inside the sandbox. The
                forward reaches that port. The local port is a different one,
                and `base_url` gives it. None asks the sandbox: one of the
                `process` isolation names the first port of its own range in
                `BOXFORK_PORT`, and a sandbox that is a container gives 8000.
                See :func:`sandbox_port`.
            local_port: The port of this machine that the forward listens on.
                0 asks for a free one.
            timeout: The life of the sandbox in seconds. 0 is a sandbox that
                never expires. None asks for the default of the daemon.
            cpus: Cores for the sandbox. None asks for the default of the
                daemon.
            memory_mb: Memory for the sandbox, in MiB. None asks for the
                default of the daemon.
            network: False cuts the sandbox off from the network. An
                environment that downloads a model or a data set needs the
                network, thus the default is True.
            pool: Keep this many sandboxes of this kind started, so that the
                create of the next environment takes no time. The provider
                asks for the pool before it creates the sandbox, with exactly
                the image, the cores, the memory and the network setting that
                it then asks for. A trainer that starts many environments can
                instead make one pool with :func:`pooled_sandboxes` and leave
                this out. The provider never deletes a pool.
            metadata: Labels for the sandbox, which `boxfork ls` shows.
            ready_timeout: Seconds that :meth:`wait_for_ready` waits when the
                caller gives no time. OpenEnv calls that method with no time
                of its own.
            url: The address of the daemon. None reads `$BOXFORK_URL`, and
                then a daemon on this machine.
            api_key: The API key. None reads `$BOXFORK_API_KEY`, and then the
                key file of a daemon on this machine.
        """
        self._image = image
        self._cmd = cmd
        self._env_vars = dict(env_vars) if env_vars else None
        self._port = None if port is None else check_port(port)
        self._local_port = local_port
        self._timeout = timeout
        self._cpus = cpus
        self._memory_mb = memory_mb
        self._network = network
        self._pool = pool
        self._metadata = dict(metadata) if metadata else None
        self._ready_timeout = ready_timeout
        self._url = url
        self._api_key = api_key

        self._sandbox: Optional[Sandbox] = None
        # The sandbox's directory for temporary files, where the server's
        # output and process id go; see process_places.
        self._tmp = "/tmp"
        self._forward: Optional[PortForward] = None
        self._base_url: Optional[str] = None
        # Set by a second start that the guard refused, and read by the one
        # stop_container that OpenEnv runs for it.
        self._one_stop_is_not_mine = False
        # The values that the provider put in the environment of the server.
        # A failure reports the output of the server, and these values must
        # not reach an error that the log of a trainer or of CI keeps.
        self._secrets: Set[str] = set()

    # ------------------------------------------------------------------
    # The contract of ContainerProvider
    # ------------------------------------------------------------------

    def start_container(
        self,
        image: Optional[str] = None,
        port: Optional[int] = None,
        env_vars: Optional[Dict[str, str]] = None,
        **kwargs: Any,
    ) -> str:
        """Create a sandbox from the image, and start the server of the
        environment in it.

        The provider finds the command of the server in this order:

        1. `cmd`, of this call or of the constructor.
        2. The `app` field of `openenv.yaml` in the sandbox. See
           :func:`server_command`.

        The `CMD` of the image is not a third step. The daemon starts each
        sandbox with the helper as its first process, it clears the `CMD` of
        the image, and its API reports no part of the configuration of an
        image. Thus no client reads that `CMD`. An image without
        `openenv.yaml` needs `cmd`.

        Args:
            image: The image of the environment. None uses the image of the
                constructor.
            port: The port of the server inside the sandbox. None uses the
                port of the constructor, and then the sandbox's own; see
                :func:`sandbox_port`.
            env_vars: Environment variables for the server. None uses those
                of the constructor.
            **kwargs: `cmd`, `local_port`, `pool`, `timeout`, `cpus`,
                `memory_mb`, `network` and `metadata`, each as the
                constructor takes it. Anything else raises `ValueError`.

        Returns:
            The local address of the forward, for example
            `http://127.0.0.1:52341`.

        Raises:
            ValueError: An option or an argument is wrong, or the provider
                found no command of a server.
            RuntimeError: The provider already has a sandbox.
        """
        unknown = set(kwargs) - START_OPTIONS
        if unknown:
            raise ValueError(
                f"BoxforkProvider does not take these options: {', '.join(sorted(unknown))}. "
                f"It takes {', '.join(sorted(START_OPTIONS))}. Environment variables go in "
                "env_vars, which reaches the server of the environment and not the sandbox.")
        if self._sandbox is not None:
            # OpenEnv answers a start that raised with stop_container(), and
            # that call would kill the sandbox of the first environment,
            # whose own client is still using it. The refusal thus arms one
            # stop that does nothing. A stop after a start that worked kills
            # the sandbox, as it always does.
            self._one_stop_is_not_mine = True
            raise RuntimeError(
                "this BoxforkProvider already has a sandbox. Call stop_container() or "
                "close() before you start another one: a second start would leave the "
                "first sandbox running. One environment needs one provider. The first "
                "stop_container() after this failure does nothing, because OpenEnv "
                "runs one for a start that raised and the first sandbox is still in "
                "use; call it again to kill that sandbox.")

        image = self._image if image is None else image
        if image is None:
            raise ValueError(
                "BoxforkProvider needs an image. Give it to the constructor or to "
                "start_container().")
        workers = kwargs.get("workers", WORKERS_OF_UVICORN)
        if workers != WORKERS_OF_UVICORN:
            raise ValueError(
                f"BoxforkProvider serves workers={WORKERS_OF_UVICORN} alone, and "
                f"{workers!r} is not that number. An environment of OpenEnv keeps the "
                "state of its episode in the process of its server, so a second worker "
                "of uvicorn is a second episode, and a step of one session would reach "
                "the wrong one. from_env of OpenEnv lifts workers out of its keyword "
                f"arguments: leave it out, or give {WORKERS_OF_UVICORN}.")
        port = self._port if port is None else check_port(port)
        env_vars = self._env_vars if env_vars is None else dict(env_vars)
        cmd = kwargs.get("cmd") or self._cmd
        local_port = kwargs.get("local_port", self._local_port)
        pool = kwargs.get("pool", self._pool)
        timeout = kwargs.get("timeout", self._timeout)
        cpus = kwargs.get("cpus", self._cpus)
        memory_mb = kwargs.get("memory_mb", self._memory_mb)
        network = kwargs.get("network", self._network)
        metadata = kwargs.get("metadata", self._metadata)

        if pool is not None:
            # The kind of a pool is the image together with the cores, the
            # memory and the network setting. These are the values that the
            # create below asks for, thus the daemon can hand out a waiting
            # sandbox. A pool of the same kind that exists is resized, and
            # not made a second time.
            pooled_sandboxes(image, pool, cpus=cpus, memory_mb=memory_mb, network=network,
                             url=self._url, api_key=self._api_key)

        self._secrets = {value for value in (env_vars or {}).values() if value}
        try:
            self._sandbox = Sandbox.create(
                image, cpus=cpus, memory_mb=memory_mb, timeout=timeout, network=network,
                metadata=metadata, url=self._url, api_key=self._api_key)
        except BaseException:
            # A create that failed made nothing, and the guard above says
            # that no earlier sandbox is open. Only the recorded values go.
            self._secrets = set()
            raise

        try:
            if isolation_of(self._sandbox) == "process":
                # Only the sandbox knows its own range of ports and the
                # folder it may write in; one command asks for both.
                own_port, self._tmp = process_places(self._sandbox)
                if port is None:
                    port = own_port
            elif port is None:
                # A sandbox that is a container, or one the daemon says
                # nothing about: the sandbox tells which port is its own
                # where it has a range, and the answer is 8000 where not.
                port = (DEFAULT_PORT if isolation_of(self._sandbox) in ("container", "gvisor")
                        else sandbox_port(self._sandbox))
            if cmd is None:
                cmd = server_command(self._sandbox, port)
            start_server(self._sandbox, cmd, env_vars, self._tmp)
            self._forward = self._sandbox.forward(port, local_port)
            self._base_url = self._forward.url
        except BaseException as first:
            self._clean_up_after(first)
            raise
        return self._base_url

    def _clean_up_after(self, first: BaseException) -> None:
        """Kill the sandbox after a failure, and let the right one speak.

        `stop_container` kills in a `finally`, so the sandbox goes even when
        the close of the forward fails.

        A kill that raises, which a daemon that restarts gives, is the
        louder failure when `first` is an `Exception`: OpenEnv answers
        either one with the same cleanup and the same re-raise. When `first`
        is an exit of the user, that exit wins. A `KeyboardInterrupt` that
        reached a trainer as a `DaemonUnreachable` would be swallowed by its
        `except Exception: retry`, and the user would press Ctrl-C again for
        nothing. The failure of the kill then rides with the interrupt as
        its context, naming the sandbox that is left.
        """
        left = self._sandbox.id if self._sandbox is not None else ""
        try:
            self.stop_container()
        except Exception as cleanup:
            if isinstance(first, Exception):
                raise
            first.__context__ = LeftBehind(
                f"the provider could not kill the sandbox {left}: {cleanup!r}. It "
                "stays until its timeout. Call stop_container() again once the "
                "daemon answers.")

    def wait_for_ready(self, base_url: str, timeout_s: Optional[float] = None) -> None:
        """Wait until `/health` of the environment answers 200.

        The request goes to the local address of the forward, thus through
        the bridge and the helper into the sandbox.

        **Any exit but a ready server kills the sandbox and closes the
        forward**: a timeout, a server that stopped, and a `KeyboardInterrupt`
        of the user. Thus a run that stops leaves nothing. A caller that
        wants the sandbox after a failure reads the message, which holds the
        last lines of the output of the server, because the sandbox is gone
        by then.

        Args:
            base_url: The address that :meth:`start_container` returned.
            timeout_s: Seconds to wait. None uses `ready_timeout` of the
                constructor, 120 seconds.

        Raises:
            ServerDied: The server stopped. The message holds the last lines
                of its output. `ServerDied` is a `RuntimeError`.
            TimeoutError: The server runs, and `/health` did not answer 200
                in time. The message holds the last lines of its output.
        """
        try:
            self._wait_until_ready(base_url, timeout_s)
        except BaseException as first:
            # OpenEnv answers an `Exception` of its own start with
            # stop_container, and nothing else. A `KeyboardInterrupt` or a
            # `SystemExit` goes past that, and the wait is where the seconds
            # of a start go, so an interrupt of the user usually lands here.
            # Every example writes `BoxforkProvider()` inline, so the caller
            # holds no handle, and the sandbox would keep its memory and its
            # cores for the whole timeout, four hours by default.
            self._clean_up_after(first)
            raise

    def _wait_until_ready(self, base_url: str, timeout_s: Optional[float]) -> None:
        """Poll `/health` until it answers 200. See :meth:`wait_for_ready`."""
        timeout_s = self._ready_timeout if timeout_s is None else timeout_s
        health = base_url.rstrip("/") + "/health"
        deadline = time.monotonic() + timeout_s
        wait = delays()
        while True:
            # No poll waits past the deadline. A server that takes a
            # connection and answers nothing holds a poll for the whole
            # timeout of the poll, five seconds, and a wait of three
            # seconds then took about eight.
            left = deadline - time.monotonic()
            if answers_200(health, timeout=max(MIN_POLL, min(POLL_TIMEOUT, left))):
                return
            # The deadline is read before the exec that reads the server,
            # because that exec is a call to the daemon and takes its own
            # time.
            if time.monotonic() >= deadline:
                raise TimeoutError(
                    f"the environment did not answer 200 on /health in {timeout_s} s.\n"
                    f"{self.server_output()}")
            # A server that stopped never answers. Report that at once,
            # rather than after the whole wait: the output of the server
            # says why it stopped.
            if self._sandbox is not None and not server_runs(self._sandbox, self._tmp):
                raise ServerDied(
                    "the server of the environment stopped while the provider waited "
                    f"for it.\n{self.server_output()}")
            # No sleep runs past the deadline either.
            time.sleep(max(0.0, min(next(wait), deadline - time.monotonic())))

    def stop_container(self) -> None:
        """Close the forward and kill the sandbox.

        The method does the same thing a second time and raises nothing once
        the kill has worked, and :meth:`close` and the end of a `with` block
        call it.

        **Only a kill that worked is a stop.** A kill that raises, which a
        daemon that restarts gives, leaves the sandbox with this provider,
        and the next call tries again. `EnvClient` of OpenEnv is built for
        that: it keeps its cleanup pending until `stop_container()` returns
        without raising, and calls the method again on the next `close()`
        and before the next start. A provider that forgot the sandbox would
        answer that retry without error and leave the sandbox to run out its
        timeout.

        One stop does nothing: the one that OpenEnv runs for a second start
        that this provider refused. The guard of :meth:`start_container`
        says why.
        """
        if self._one_stop_is_not_mine:
            self._one_stop_is_not_mine = False
            return
        self._base_url = None
        try:
            if self._forward is not None:
                self._forward.close()
                self._forward = None
        finally:
            if self._sandbox is not None:
                # `kill()` gives False for a sandbox that the daemon no
                # longer has, and raises for nothing else. So a kill that
                # returns at all has done its work.
                self._sandbox.kill()
                self._sandbox = None
                self._secrets = set()
                self._tmp = "/tmp"

    def close(self) -> None:
        """Kill the sandbox. The provider holds nothing else.

        OpenEnv calls this method at the end of a `with` block on a provider.
        A caller that holds a plain `ContainerProvider` calls it to release
        the sandbox.

        **It kills whatever a refused start armed.** `EnvClient` of OpenEnv
        answers a start that raised with `stop_container()`, and only the
        `__exit__` of `ContainerProvider` calls `close()`. So this method is
        the caller saying it is done, and the one stop that does nothing is
        never this one.
        """
        self._one_stop_is_not_mine = False
        self.stop_container()

    # ------------------------------------------------------------------
    # What the provider adds to the contract
    # ------------------------------------------------------------------

    @property
    def base_url(self) -> str:
        """The local address of the forward.

        Raises:
            RuntimeError: The provider has no sandbox.
        """
        if self._base_url is None:
            raise RuntimeError(
                "this BoxforkProvider has no address. Call start_container() first.")
        return self._base_url

    @property
    def sandbox(self) -> Sandbox:
        """The sandbox of the environment, for code that reads its files or
        runs a command in it.

        Raises:
            RuntimeError: The provider has no sandbox.
        """
        if self._sandbox is None:
            raise RuntimeError(
                "this BoxforkProvider has no sandbox. Call start_container() first.")
        return self._sandbox

    @property
    def sandbox_id(self) -> str:
        """The id of the sandbox, which `boxfork ls` and the API show."""
        return self.sandbox.id

    def server_output(self) -> str:
        """The last lines of the output of the server of the environment."""
        if self._sandbox is None:
            return "the output of the server is gone with the sandbox."
        return server_output(self._sandbox, self._secrets, self._tmp)

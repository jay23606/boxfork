"""The real client of OpenEnv against a real server of an environment.

`test_provider.py` calls the methods of the provider itself, against a
stand-in that speaks HTTP alone. The client of OpenEnv speaks a WebSocket,
so these tests start the real server of an environment, built with
`create_app` of OpenEnv, in a sandbox of the test server of boxfork, and
drive it with the client classes of OpenEnv: the synchronous one, the
asynchronous one, and the client that owns the start of the provider. Thus
they prove `from_docker_image`, the start that the client owns, the kill
that `close()` reaches, and the cleanup of OpenEnv when a start fails.

The sandboxes of the test server are not isolated: a path is a path of this
machine and a command runs on this machine. The server of the environment
is therefore a python process of this machine, and the tests give its
command as `cmd`, as `test_provider.py` does. The kill of such a sandbox
does not reach that process, which a container engine would end with the
container, so each test ends the server that it started itself. See
:meth:`Base.end_the_server`.

The whole file needs no container engine and no image of an environment.
"""

import asyncio
import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.parse

HERE = os.path.dirname(os.path.abspath(__file__))
REAL_ENV = os.path.join(HERE, "real_env.py")
SERVER = None

sys.path.insert(0, os.path.join(HERE, "..", "src"))
sys.path.insert(0, os.path.join(HERE, "..", "..", "..", "sdk", "python", "src"))
# `unittest discover -s tests` puts this directory on the path, and a caller
# that names the module another way does not.
sys.path.insert(0, HERE)

import bound
import boxfork
import boxfork_openenv as bo
from openenv.core.generic_client import GenericEnvClient
from openenv.core.mcp_client import MCPToolClient

import real_env


def setUpModule():
    """Start the test server and point the SDK at it.

    `unittest discover` imports each module on its own, so this module needs
    its own copy of the setup of `test_provider.py`.
    """
    global SERVER
    binary = os.environ.get("BOXFORK_TESTSERVER") or os.path.join(
        HERE, "..", "..", "..", "bin", "boxfork-testserver")
    SERVER = subprocess.Popen([binary, "--gpus", "0"], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    hello = json.loads(SERVER.stdout.readline())
    os.environ["BOXFORK_URL"], os.environ["BOXFORK_API_KEY"] = hello["url"], hello["key"]


def tearDownModule():
    SERVER.stdin.close()
    SERVER.wait(timeout=10)
    SERVER.stdout.close()


def free_port():
    """A port of this machine that nothing listens on."""
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def sandbox_ids():
    return {info.id for info in boxfork.Sandbox.list()}


def pool_ids():
    return {pool.id for pool in boxfork.Pool.list()}


def address_of(base_url):
    """The host and the port of an address that the provider returned."""
    parts = urllib.parse.urlsplit(base_url)
    return parts.hostname, parts.port


def real_env_cmd(port, mode="ready", pid_path=None):
    """The command that starts the real server of the environment on a port.

    `exec` makes the server the process of the command, so `$$` of the shell
    is the process id of the server. The command writes it where the caller
    asks, and :meth:`Base.end_the_server` reads it back. A sandbox of the
    test server is not a container: the kill of the sandbox does not reach
    the process, and a real server of OpenEnv holds some 200 MB, so each
    test ends the server that it started.
    """
    said_pid = "" if pid_path is None else "echo $$ > %s; " % pid_path
    return "%sexec %s -I %s %d %s" % (said_pid, sys.executable, REAL_ENV, port, mode)


class Base(bound.TestCase):
    """Each test leaves no sandbox, no pool and no server, whatever it
    proved."""

    def setUp(self):
        super().setUp()
        self.before = sandbox_ids()
        self.before_pools = pool_ids()
        self.addCleanup(self.nothing_is_left)
        workspace = tempfile.TemporaryDirectory(prefix="boxfork-openenv-")
        self.addCleanup(workspace.cleanup)
        self.workspace = workspace.name

    def nothing_is_left(self):
        left = self.left()
        for sandbox_id in left:
            boxfork.Sandbox.connect(sandbox_id).kill()
        pools = pool_ids() - self.before_pools
        for pool in boxfork.Pool.list():
            if pool.id in pools:
                pool.delete()
        self.assertEqual(left, set(), "the test left a sandbox")
        self.assertEqual(pools, set(), "the test left a pool")

    def left(self):
        """The sandboxes that the daemon lists and that the test made."""
        return sandbox_ids() - self.before

    def command(self, port, mode="ready"):
        """The command of a server of this test, which the test then ends."""
        pid_path = os.path.join(self.workspace, "server-%d.pid" % port)
        self.addCleanup(self.end_the_server, pid_path)
        return real_env_cmd(port, mode, pid_path)

    def end_the_server(self, pid_path):
        """End the process of a server that this test started.

        The process of a server outlives the sandbox on the engine of the
        test server, and on a container engine it does not, so this is a
        cleanup of the test and never a thing that a test proves.
        """
        if not os.path.exists(pid_path):
            return                      # the start never reached the server
        with open(pid_path) as said:
            pid = int(said.read())
        try:
            os.kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            return
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return
            time.sleep(0.05)
        self.fail(f"the server of the environment, process {pid}, stayed after a SIGKILL")

    def sync_env(self, provider, port, **kwargs):
        """A connected synchronous client of OpenEnv, started by OpenEnv."""
        return GenericEnvClient.from_docker_image(
            "python:3.12", provider=provider, cmd=self.command(port), port=port,
            **kwargs).sync()


class TestTheSynchronousClient(Base):
    """`EnvClient.from_docker_image(...).sync()` drives the environment
    through the forward of the provider."""

    @bound.within(60)
    def test_reset_and_steps_and_state_answer_over_the_websocket(self):
        port = free_port()
        provider = bo.BoxforkProvider()
        env = self.sync_env(provider, port, env_vars={"OPENENV_TOKEN": "tok-sync"})
        with env:
            self.assertEqual(self.left(), {provider.sandbox_id},
                             "the daemon lists the sandbox of the environment")
            first = env.reset()
            self.assertEqual(first.observation["token"], "tok-sync",
                             "the variable of the caller reached the server")
            self.assertEqual(first.observation["steps"], 0)
            self.assertEqual(first.reward, 0.0)
            self.assertFalse(first.done)

            for number, message in enumerate(["one", "two", "three"], start=1):
                result = env.step({"message": message})
                self.assertEqual(result.observation["message"], message)
                self.assertEqual(result.observation["steps"], number)
                self.assertEqual(result.reward, 1.0)

            self.assertEqual(env.state()["step_count"], 3,
                             "the server kept the session of this client")

            # A second reset starts another episode on the same session.
            self.assertEqual(env.reset().observation["steps"], 0)
            self.assertEqual(env.step({"message": "again"}).observation["steps"], 1)
        self.assertEqual(self.left(), set(), "the end of the with block killed the sandbox")

    @bound.within(60)
    def test_close_kills_the_sandbox_and_releases_the_local_port(self):
        port = free_port()
        provider = bo.BoxforkProvider()
        env = self.sync_env(provider, port)
        sandbox_id = provider.sandbox_id
        base_url = env.base_url
        host, local_port = address_of(base_url)
        self.assertEqual(host, "127.0.0.1", "nobody else on the network reaches the port")
        self.assertNotEqual(local_port, port,
                            "the client talks to the forward and not to the port of the server")
        self.assertIn(sandbox_id, sandbox_ids())

        self.assertEqual(env.step({"message": "before the close"}).observation["steps"], 1)
        env.close()

        self.assertNotIn(sandbox_id, sandbox_ids(), "close() of the client killed the sandbox")
        with self.assertRaises(OSError):
            socket.create_connection((host, local_port), timeout=5).close()


class TestTheAsynchronousClient(Base):
    """The same provider serves the asynchronous client of OpenEnv."""

    @bound.within(60)
    def test_reset_and_steps_answer_over_the_websocket(self):
        port = free_port()
        provider = bo.BoxforkProvider()
        seen = {}

        async def main():
            env = await GenericEnvClient.from_docker_image(
                "python:3.12", provider=provider, cmd=self.command(port), port=port,
                env_vars={"OPENENV_TOKEN": "tok-async"})
            async with env:
                seen["sandboxes"] = self.left()
                seen["sandbox_id"] = provider.sandbox_id
                seen["token"] = (await env.reset()).observation["token"]
                seen["steps"] = [(await env.step({"message": m})).observation
                                 for m in ["one", "two"]]
                seen["state"] = await env.state()

        asyncio.run(main())

        self.assertEqual(seen["sandboxes"], {seen["sandbox_id"]},
                         "the daemon lists the sandbox of the environment")
        self.assertEqual(seen["token"], "tok-async")
        self.assertEqual([one["message"] for one in seen["steps"]], ["one", "two"])
        self.assertEqual([one["steps"] for one in seen["steps"]], [1, 2])
        self.assertEqual(seen["state"]["step_count"], 2)
        self.assertEqual(self.left(), set(),
                         "the end of the async with block killed the sandbox")


class TestTheStartThatTheClientOwns(Base):
    """A client that gets a provider and no address starts the environment
    itself: `EnvClient(provider=BoxforkProvider(image=...))`."""

    @bound.within(60)
    def test_the_client_starts_the_environment_and_kills_it_at_the_end(self):
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port), port=port,
                                      env_vars={"OPENENV_TOKEN": "tok-owned"})
        client = GenericEnvClient(provider=provider)
        self.assertEqual(self.left(), set(), "the client starts nothing before it connects")

        with client.sync() as env:
            self.assertEqual(self.left(), {provider.sandbox_id})
            self.assertEqual(env.reset().observation["token"], "tok-owned")
            self.assertEqual(env.step({"message": "owned"}).observation["message"], "owned")
            self.assertEqual(address_of(env.base_url)[0], "127.0.0.1")
        self.assertEqual(self.left(), set())


class TestTheToolsOfTheEnvironment(Base):
    """The tool client of OpenEnv reads and calls the tools of the
    environment through the forward."""

    @bound.within(60)
    def test_list_tools_and_call_tool_answer_through_the_forward(self):
        port = free_port()
        env = MCPToolClient.from_docker_image(
            "python:3.12", provider=bo.BoxforkProvider(),
            cmd=self.command(port), port=port).sync()
        with env:
            tools = env.list_tools()
            self.assertEqual([tool.name for tool in tools], [real_env.TOOL_NAME])
            self.assertEqual(tools[0].description, "Return the text in capitals.")
            self.assertIn("text", tools[0].input_schema["properties"])
            self.assertEqual(env.call_tool(real_env.TOOL_NAME, text="a tool of its own"),
                             "A TOOL OF ITS OWN")
        self.assertEqual(self.left(), set())


class TestWhatAFailedStartLeaves(Base):
    """OpenEnv releases the provider itself when the start fails."""

    @bound.within(30)
    def test_a_server_that_never_becomes_ready_leaves_no_sandbox(self):
        port = free_port()
        provider = bo.BoxforkProvider(ready_timeout=3)
        with self.assertRaises(TimeoutError) as caught:
            GenericEnvClient.from_docker_image(
                "python:3.12", provider=provider,
                cmd=self.command(port, "unready"), port=port).sync()
        said = str(caught.exception)
        self.assertIn("did not answer 200", said)
        # The failure says where the output of the server is. That the
        # output itself reaches the message is the subject of
        # `test_provider.TestTheWaitForTheEnvironment`, which proves it
        # against a server that starts in milliseconds; a real server of
        # OpenEnv needs a second to write its first line, and a test that
        # asserted that line here would race the deadline of the wait.
        self.assertIn(bo.FILE_PREFIX, said)
        self.assertEqual(self.left(), set(),
                         "OpenEnv stopped the provider, so no sandbox is left")
        with self.assertRaises(RuntimeError):
            provider.sandbox


class TestASecondStartOnOneProvider(Base):
    """One provider serves one environment. A caller that gives the same
    provider to a second `from_docker_image` must get a refusal, and the
    first environment must come through it untouched: OpenEnv answers a
    start that raised with `provider.stop_container()`, and that call would
    have killed a sandbox whose client is still using it.
    """

    @bound.within(90)
    def test_a_refused_second_start_leaves_the_first_environment_running(self):
        provider = bo.BoxforkProvider()
        first = self.sync_env(provider, free_port())
        self.addCleanup(first.close)
        self.assertEqual(first.step({"message": "a"}).observation["message"], "a")

        with self.assertRaises(RuntimeError) as caught:
            self.sync_env(provider, free_port())
        self.assertIn("already has a sandbox", str(caught.exception))

        self.assertEqual(self.left(), {provider.sandbox_id},
                         "the sandbox of the first environment is still there")
        self.assertEqual(first.step({"message": "b"}).observation["steps"], 2,
                         "the first environment still answers")


class TestTwoEnvironments(Base):
    """A trainer runs many environments at the same time, one provider for
    each of them."""

    @bound.within(90)
    def test_two_environments_keep_their_own_session(self):
        ports = [free_port(), free_port()]
        providers = [bo.BoxforkProvider(), bo.BoxforkProvider()]
        first = self.sync_env(providers[0], ports[0], env_vars={"OPENENV_TOKEN": "tok-1"})
        self.addCleanup(first.close)
        second = self.sync_env(providers[1], ports[1], env_vars={"OPENENV_TOKEN": "tok-2"})
        self.addCleanup(second.close)

        self.assertEqual(self.left(), {providers[0].sandbox_id, providers[1].sandbox_id})
        self.assertNotEqual(first.base_url, second.base_url)
        self.assertEqual(first.reset().observation["token"], "tok-1")
        self.assertEqual(second.reset().observation["token"], "tok-2")

        for _ in range(3):
            first.step({"message": "first"})
        self.assertEqual(second.step({"message": "second"}).observation["steps"], 1,
                         "the steps of one environment do not reach the other")
        self.assertEqual(first.state()["step_count"], 3)
        self.assertEqual(second.state()["step_count"], 1)

        first.close()
        self.assertEqual(self.left(), {providers[1].sandbox_id},
                         "the close of one environment leaves the other running")
        self.assertEqual(second.step({"message": "still here"}).observation["steps"], 2)
        second.close()
        self.assertEqual(self.left(), set())


if __name__ == "__main__":
    unittest.main()

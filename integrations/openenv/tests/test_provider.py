"""The provider against the test server of boxfork and a fake environment.

The test server runs the real HTTP API of the daemon on an in-memory engine.
That engine runs the real helper, so a port bridge goes through the true
protocol of the helper and reaches a port of the machine that runs the
tests. Thus these tests prove the forward, the wait for a server, and what
the provider leaves behind, with no container engine.

The sandboxes of that server are not isolated: a path is a path of this
machine. These tests therefore give the command of the server as `cmd`.
`test_command.py` proves the command that the provider reads from
`openenv.yaml`.
"""

import concurrent.futures
import json
import os
import socket
import subprocess
import sys
import threading
import time
import unittest
import urllib.error
import urllib.parse
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "..", "..", "sdk", "python", "src"))

import boxfork
import bound
import servers
from ports import free_port
import boxfork_openenv as bo

HERE = os.path.dirname(os.path.abspath(__file__))
FAKE_ENV = os.path.join(HERE, "fake_env.py")
SERVER = None


def setUpModule():
    """Start the test server and point the SDK at it."""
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


def get_json(url, timeout=30):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(url, timeout=timeout) as answer:
        return answer.status, json.loads(answer.read())


def post_json(url, body=b"{}", timeout=30):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    request = urllib.request.Request(url, data=body, method="POST",
                                     headers={"Content-Type": "application/json"})
    with opener.open(request, timeout=timeout) as answer:
        return answer.status, json.loads(answer.read())


def sandbox_ids():
    return {info.id for info in boxfork.Sandbox.list()}


def address_of(base_url):
    """The host and the port of an address that the provider returned."""
    parts = urllib.parse.urlsplit(base_url)
    return parts.hostname, parts.port


def fake_env_cmd(port, mode="ready"):
    """The command that starts the fake environment on a port.

    `exec` makes the server the process of the command, so the pid that the
    provider records with `echo $! > …` is the server's own.
    """
    return "exec %s -I %s %d %s" % (sys.executable, FAKE_ENV, port, mode)


class Base(bound.TestCase):
    """Each test leaves no sandbox and no server of a fake environment.

    A sandbox of the test server is not a container: its engine is in
    memory, a command of a sandbox runs on this machine, and the kill of
    the sandbox does not reach it. A container engine ends the server with
    the container. So each test ends the server that it started, with
    :meth:`command`, and a test that starts one another way says why.
    """

    def setUp(self):
        super().setUp()
        self.before = sandbox_ids()
        self.addCleanup(self.nothing_is_left)
        # Every server that this test starts, by the sandbox it runs in.
        # `start_server` is where the provider records the pid, and it
        # returns only after that record is written, so this covers a start
        # that fails afterwards as well as one that works.
        self.servers = []
        real = bo.provider.start_server

        def record(sandbox, cmd, env_vars=None, tmp="/tmp"):
            self.servers.append(sandbox.id)
            return real(sandbox, cmd, env_vars, tmp)

        bo.provider.start_server = record
        self.addCleanup(setattr, bo.provider, "start_server", real)
        self.addCleanup(self.end_the_servers)

    def end_the_servers(self):
        """End every server that this test started, and take its files."""
        stayed = [servers.end_the_server_of(bo.pid_path(one)) for one in self.servers]
        for one in self.servers:
            servers.forget(one)
        said = [one for one in stayed if one]
        if said:
            self.fail("; ".join(said))

    def nothing_is_left(self):
        left = sandbox_ids() - self.before
        for sandbox_id in left:
            boxfork.Sandbox.connect(sandbox_id).kill()
        self.assertEqual(left, set(), "the test left a sandbox")

    def command(self, port, mode="ready"):
        """The command of a fake environment, for a test that ends it."""
        return fake_env_cmd(port, mode)


    def started(self, **options):
        """A provider with a fake environment of its own, started and ready."""
        provider, base_url = self.starting(**options)
        provider.wait_for_ready(base_url, timeout_s=60)
        return provider, base_url

    def starting(self, mode="ready", **options):
        """A provider with a fake environment of its own, started."""
        port = options.pop("port", None) or free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port, mode),
                                      port=port, **options)
        self.addCleanup(provider.stop_container)
        base_url = provider.start_container()
        self.env_port = port
        return provider, base_url


class TestTheForward(Base):
    """The provider gives OpenEnv a local address that reaches the port of
    the environment in the sandbox."""

    def test_the_address_is_a_local_port_and_not_the_port_of_the_environment(self):
        provider, base_url = self.started()
        host, local_port = address_of(base_url)
        self.assertEqual(host, "127.0.0.1", "nobody else on the network reaches the port")
        self.assertEqual(base_url, provider.base_url)
        self.assertNotEqual(local_port, self.env_port,
                            "the local port is not the port inside the sandbox")

    def test_reset_and_step_answer_through_the_forward(self):
        provider, base_url = self.started()
        status, body = post_json(base_url + "/reset")
        self.assertEqual(status, 200)
        self.assertEqual(body["reward"], 0.0)
        for _ in range(3):
            status, body = post_json(base_url + "/step")
            self.assertEqual(status, 200)
            self.assertEqual(body["observation"]["message"], "echo")

    def test_the_state_of_the_environment_answers_through_the_forward(self):
        provider, base_url = self.started()
        status, body = get_json(base_url + "/state")
        self.assertEqual(status, 200)
        self.assertEqual(body["episode_id"], "e1")

    def test_a_caller_can_ask_for_the_local_port(self):
        want = free_port()
        provider, base_url = self.started(local_port=want)
        self.assertEqual(base_url, "http://127.0.0.1:%d" % want)

    def test_the_local_port_is_gone_when_the_provider_stops(self):
        provider, base_url = self.started()
        address = address_of(base_url)
        provider.stop_container()
        with self.assertRaises(OSError):
            socket.create_connection(address, timeout=5).close()


class TestTheEnvironmentVariables(Base):
    """A variable of the caller reaches the server of the environment, and
    the request that creates the sandbox carries none of them."""

    def test_a_variable_reaches_the_server_of_the_environment(self):
        provider, base_url = self.started(env_vars={"OPENENV_TOKEN": "a-secret", "STAGE": "test"})
        status, body = get_json(base_url + "/whoami")
        self.assertEqual(status, 200)
        self.assertEqual(body["token"], "a-secret")
        self.assertEqual(body["stage"], "test")

    # The sandbox of the test server is not a container, so its engine does
    # not give an exec the environment of a create. Thus a test here cannot
    # show that the create carried no variable.
    # `test_command.TestWhatTheCreateOfTheSandboxCarries` reads the request
    # itself, and `scripts/proof/openenv.sh` 3 reads the environment of a
    # sandbox on a real engine under gVisor.

    def test_a_variable_of_the_caller_does_not_change_the_kind_of_the_sandbox(self):
        """A variable of the caller leaves the sandbox the kind of the pool.

        The daemon hands out no waiting sandbox for a create that carries
        `env`, so a provider that passed the variables to the create would
        make itself unservable. Three tests together say it does not:
        `test_command.TestWhatTheCreateOfTheSandboxCarries` reads the
        request and finds no `env`; this one shows the sandbox still has the
        kind of its pool with variables set; and `TestThePool` below shows
        the daemon serving a create of that kind.

        This test used to claim it proved the serving. It cannot: the pool
        is asked for in the same call that creates the sandbox, so it is
        never ready in time to serve it.
        """
        self.addCleanup(self.remove_pools)
        provider, base_url = self.started(pool=1, env_vars={"OPENENV_TOKEN": "a-secret"})
        self.assertEqual(get_json(base_url + "/whoami")[1]["token"], "a-secret")
        pool = boxfork.Pool.list()[0]
        for field in ("image", "cpus", "memory_mb", "network"):
            with self.subTest(field=field):
                self.assertEqual(getattr(pool, field),
                                 getattr(provider.sandbox.info, field))

    def remove_pools(self):
        for pool in boxfork.Pool.list():
            pool.delete()


class TestTheWaitForTheEnvironment(Base):
    """wait_for_ready returns on 200, and says why when it cannot."""

    def test_the_wait_returns_when_health_answers_200(self):
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port), port=port)
        self.addCleanup(provider.stop_container)
        base_url = provider.start_container()
        provider.wait_for_ready(base_url, timeout_s=60)
        self.assertEqual(get_json(base_url + "/health")[1]["status"], "ok")

    def test_a_server_that_never_becomes_ready_gives_a_timeout_with_its_output(self):
        provider, base_url = self.starting("sick")
        with self.assertRaises(TimeoutError) as caught:
            provider.wait_for_ready(base_url, timeout_s=3)
        said = str(caught.exception)
        self.assertIn("did not answer 200", said)
        self.assertIn(bo.FILE_PREFIX, said, "the failure says where the output is")
        self.assertIn("the server of the environment started", said,
                      "the failure must hold the last lines of the output of the server")

    def test_a_server_that_stopped_is_reported_at_once_with_its_output(self):
        port = free_port()
        provider = bo.BoxforkProvider(
            image="python:3.12", port=port,
            cmd="echo 'ModuleNotFoundError: no module named torch' >&2; exit 1")
        self.addCleanup(provider.stop_container)
        base_url = provider.start_container()
        began = time.monotonic()
        with self.assertRaises(bo.ServerDied) as caught:
            provider.wait_for_ready(base_url, timeout_s=60)
        took = time.monotonic() - began
        said = str(caught.exception)
        self.assertIn("ModuleNotFoundError", said)
        self.assertLess(took, 30, "a server that stopped must not wait out the whole timeout")
        self.assertIsInstance(caught.exception, RuntimeError)

    def test_a_server_that_answers_nothing_does_not_hold_the_wait_past_its_time(self):
        """A poll of a server that takes a connection and answers nothing
        waits the whole of its own timeout, five seconds. The deadline was
        read after that poll and after an exec of the helper, so a wait of
        two seconds took about eight."""
        provider, base_url = self.starting("mute")
        began = time.monotonic()
        with self.assertRaises(TimeoutError):
            provider.wait_for_ready(base_url, timeout_s=2)
        took = time.monotonic() - began
        self.assertLess(took, 4.0,
                        "the wait must keep to the %g s that its caller gave it" % 2)

    def test_the_value_of_a_variable_does_not_reach_a_failure(self):
        port = free_port()
        provider = bo.BoxforkProvider(
            image="python:3.12", port=port, env_vars={"OPENENV_TOKEN": "hf_abc123"},
            cmd="echo \"refused the token $OPENENV_TOKEN\" >&2; exit 1")
        self.addCleanup(provider.stop_container)
        base_url = provider.start_container()
        with self.assertRaises(bo.ServerDied) as caught:
            provider.wait_for_ready(base_url, timeout_s=60)
        said = str(caught.exception)
        self.assertIn("refused the token", said)
        self.assertNotIn("hf_abc123", said)
        self.assertIn("***", said)


class TestTwoEnvironmentsAtTheSameTime(Base):
    """Each provider reads the output of its own server.

    A sandbox of the test server is a process of the host, so the files of
    its server are the host's. With one name for every sandbox, two
    environments wrote one log, and two runs of this suite read each
    other's output. That is what review 1's single unexplained failure
    was.
    """

    def marked(self, mark):
        """A provider whose server writes a line of its own first."""
        port = free_port()
        provider = bo.BoxforkProvider(
            image="python:3.12", port=port,
            cmd="echo %s; %s" % (mark, self.command(port)))
        self.addCleanup(provider.stop_container)
        base_url = provider.start_container()
        provider.wait_for_ready(base_url, timeout_s=60)
        return provider

    def test_each_of_two_providers_reads_the_output_of_its_own_server(self):
        marks = ("mark-of-the-first", "mark-of-the-second")
        running = [(mark, self.marked(mark)) for mark in marks]
        for mark, provider in running:
            said = provider.server_output()
            with self.subTest(mark=mark):
                self.assertIn(mark, said, "a provider reads its own server")
                for other in marks:
                    if other != mark:
                        self.assertNotIn(other, said,
                                         "and no other server's output")

    def test_two_providers_at_once_have_two_pid_files(self):
        first, second = self.marked("mark-a"), self.marked("mark-b")
        self.assertNotEqual(bo.pid_path(first.sandbox_id),
                            bo.pid_path(second.sandbox_id))
        self.assertNotEqual(bo.log_path(first.sandbox_id),
                            bo.log_path(second.sandbox_id))


class TestWhenTheLogOfTheServerCannotBeWritten(Base):
    """The reason reaches the caller, and not a message about memory."""

    def test_a_log_that_cannot_be_written_says_so_and_leaves_no_sandbox(self):
        bad = "/boxfork-openenv-no-such-directory/server"
        real = bo.provider.FILE_PREFIX
        bo.provider.FILE_PREFIX = bad
        self.addCleanup(setattr, bo.provider, "FILE_PREFIX", real)
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port), port=port)
        self.addCleanup(provider.stop_container)

        with self.assertRaises(RuntimeError) as caught:
            provider.start_container()
        said = str(caught.exception)
        self.assertIn("the command that starts the server failed", said)
        self.assertIn(bad, said, "the message names the file that could not be written")
        self.assertNotIn("memory_mb", said,
                         "that message is for a server that the kernel stopped")
        with self.assertRaises(RuntimeError):
            provider.sandbox


class TestWhatAWaitThatDoesNotEndWellLeaves(Base):
    """A wait that does not reach a ready server leaves no sandbox.

    OpenEnv answers a start that raised an `Exception` by calling
    `stop_container`. A `KeyboardInterrupt` and every other `BaseException`
    go past that, and the wait is where the time of a start goes: 6 to 15
    seconds for each environment. An example writes `BoxforkProvider()`
    inline, so the caller holds no handle to kill the sandbox with, and it
    would stay for the whole timeout, four hours by default.
    """

    def interrupt_the_poll(self, kind=KeyboardInterrupt):
        """Make the next poll of `/health` raise, as Ctrl-C does."""
        def pressed(url, timeout=5.0):
            raise kind("the user pressed Ctrl-C")
        real = bo.provider.answers_200
        bo.provider.answers_200 = pressed
        self.addCleanup(setattr, bo.provider, "answers_200", real)

    def test_an_interrupt_while_the_provider_waits_leaves_no_sandbox(self):
        provider, base_url = self.starting("sick")
        sandbox_id = provider.sandbox_id
        self.assertIn(sandbox_id, sandbox_ids())
        self.interrupt_the_poll()
        with self.assertRaises(KeyboardInterrupt):
            provider.wait_for_ready(base_url, timeout_s=60)
        self.assertNotIn(sandbox_id, sandbox_ids(),
                         "the sandbox of a wait that was interrupted must go")
        with self.assertRaises(RuntimeError):
            provider.sandbox

    def test_an_exit_of_the_program_while_the_provider_waits_leaves_no_sandbox(self):
        provider, base_url = self.starting("sick")
        sandbox_id = provider.sandbox_id
        self.interrupt_the_poll(SystemExit)
        with self.assertRaises(SystemExit):
            provider.wait_for_ready(base_url, timeout_s=60)
        self.assertNotIn(sandbox_id, sandbox_ids())

    def test_a_wait_that_runs_out_of_time_leaves_no_sandbox(self):
        provider, base_url = self.starting("sick")
        sandbox_id = provider.sandbox_id
        with self.assertRaises(TimeoutError):
            provider.wait_for_ready(base_url, timeout_s=2)
        self.assertNotIn(sandbox_id, sandbox_ids())

    def test_a_wait_for_a_server_that_stopped_leaves_no_sandbox(self):
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", port=port,
                                      cmd="echo 'no module named torch' >&2; exit 1")
        self.addCleanup(provider.stop_container)
        base_url = provider.start_container()
        sandbox_id = provider.sandbox_id
        with self.assertRaises(bo.ServerDied):
            provider.wait_for_ready(base_url, timeout_s=60)
        self.assertNotIn(sandbox_id, sandbox_ids())

    def test_the_local_port_of_an_interrupted_wait_is_gone_too(self):
        """The forward goes with the sandbox, so nothing of this machine is
        left listening."""
        provider, base_url = self.starting("sick")
        address = address_of(base_url)
        self.interrupt_the_poll()
        with self.assertRaises(KeyboardInterrupt):
            provider.wait_for_ready(base_url, timeout_s=60)
        with self.assertRaises(OSError):
            socket.create_connection(address, timeout=5).close()


class TestWhatTheProviderLeaves(Base):
    """A provider that stops, or that fails, leaves no sandbox."""

    def test_stop_container_kills_the_sandbox(self):
        provider, base_url = self.started()
        sandbox_id = provider.sandbox_id
        self.assertIn(sandbox_id, sandbox_ids())
        provider.stop_container()
        self.assertNotIn(sandbox_id, sandbox_ids())

    def test_stop_container_a_second_time_changes_nothing(self):
        provider, base_url = self.started()
        provider.stop_container()
        provider.stop_container()
        provider.close()
        with self.assertRaises(RuntimeError):
            provider.base_url

    def test_the_end_of_a_with_block_on_the_provider_kills_the_sandbox(self):
        port = free_port()
        with bo.BoxforkProvider(image="python:3.12", cmd=self.command(port), port=port) as provider:
            provider.start_container()
            sandbox_id = provider.sandbox_id
        self.assertNotIn(sandbox_id, sandbox_ids())

    def test_an_exception_of_the_caller_in_a_with_block_leaves_no_sandbox(self):
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port), port=port)
        sandbox_id = None
        with self.assertRaises(ZeroDivisionError):
            with provider:
                provider.start_container()
                sandbox_id = provider.sandbox_id
                1 / 0
        self.assertIsNotNone(sandbox_id)
        self.assertNotIn(sandbox_id, sandbox_ids())

    def test_a_start_that_fails_after_the_create_leaves_no_sandbox(self):
        """A local port that is taken makes the forward fail, after the
        provider created the sandbox and started the server. Nothing stays."""
        taken = socket.create_server(("127.0.0.1", 0))
        self.addCleanup(taken.close)
        before = sandbox_ids()
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port), port=port,
                                      local_port=taken.getsockname()[1])
        with self.assertRaises(OSError):
            provider.start_container()
        self.assertEqual(sandbox_ids() - before, set())
        with self.assertRaises(RuntimeError):
            provider.sandbox

    def test_a_second_start_is_refused_rather_than_leave_a_sandbox_running(self):
        provider, base_url = self.started()
        with self.assertRaises(RuntimeError) as caught:
            provider.start_container(image="python:3.12")
        self.assertIn("already has a sandbox", str(caught.exception))
        # The first sandbox is still the one of the provider.
        self.assertEqual(provider.base_url, base_url)
        # The refusal arms one stop that does nothing, which is the one that
        # OpenEnv runs for a start that raised. The next test proves why.
        # The cleanup of `started` holds the first; this is the one that
        # kills.
        self.addCleanup(provider.stop_container)

    def test_a_refused_second_start_leaves_the_first_environment_alone(self):
        """OpenEnv answers a start that raised with `stop_container()`.

        `from_docker_image(..., provider=one_that_has_a_sandbox)` is the way
        a caller reaches this: the refusal says it protects the first
        sandbox, so the stop that follows must not kill it. The client of
        the first environment is still using it.
        """
        provider, base_url = self.started()
        sandbox_id = provider.sandbox_id
        with self.assertRaises(RuntimeError):
            provider.start_container(image="python:3.12")

        provider.stop_container()       # what OpenEnv does next
        self.assertIn(sandbox_id, sandbox_ids(), "the first environment is still there")
        self.assertEqual(get_json(base_url + "/health")[1]["status"], "ok",
                         "and its client still reaches it")

        provider.stop_container()       # the owner of the first environment
        self.assertNotIn(sandbox_id, sandbox_ids())

    def test_the_end_of_a_with_block_kills_it_after_a_caught_second_start(self):
        """`close()` is not the stop that OpenEnv runs for a refused start.

        OpenEnv answers a start that raised with `stop_container()`, and
        only the `__exit__` of its base class calls `close()`. So `close()`
        is the caller, or that `__exit__`, saying it is done, and it kills
        whatever the guard armed.
        """
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port), port=port)
        self.addCleanup(provider.stop_container)
        with provider:
            provider.start_container()
            sandbox_id = provider.sandbox_id
            with self.assertRaises(RuntimeError):
                provider.start_container(image="python:3.12")
        self.assertNotIn(sandbox_id, sandbox_ids(),
                         "the end of a with block must kill the sandbox")

    def test_close_kills_it_after_a_caught_second_start(self):
        provider, base_url = self.started()
        sandbox_id = provider.sandbox_id
        with self.assertRaises(RuntimeError):
            provider.start_container(image="python:3.12")
        provider.close()
        self.assertNotIn(sandbox_id, sandbox_ids(), "close() must kill the sandbox")

    def test_a_refused_second_start_arms_one_stop_and_not_every_stop(self):
        """A provider that started an environment again after a refusal
        answers the next stop as it always did."""
        provider, first = self.started()
        with self.assertRaises(RuntimeError):
            provider.start_container(image="python:3.12")
        provider.stop_container()       # the one that OpenEnv asked for
        provider.stop_container()       # this one kills
        port = free_port()
        second = provider.start_container(cmd=self.command(port), port=port)
        self.addCleanup(provider.stop_container)
        sandbox_id = provider.sandbox_id
        provider.stop_container()
        self.assertNotIn(sandbox_id, sandbox_ids(),
                         "a stop after a start that worked kills the sandbox")

    def test_a_provider_that_stopped_can_start_another_environment(self):
        provider, first = self.started()
        first_id = provider.sandbox_id
        provider.stop_container()
        port = free_port()
        second = provider.start_container(cmd=self.command(port), port=port)
        self.addCleanup(provider.stop_container)
        provider.wait_for_ready(second, timeout_s=60)
        self.assertNotEqual(provider.sandbox_id, first_id)
        self.assertEqual(get_json(second + "/health")[1]["status"], "ok")


class TestThePool(Base):
    """A pool of the image serves the create of the sandbox."""

    def test_the_provider_asks_for_a_pool_of_the_kind_that_it_creates(self):
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port),
                                      port=port, pool=1, memory_mb=512)
        self.addCleanup(provider.stop_container)
        self.addCleanup(self.remove_pools)
        base_url = provider.start_container()
        provider.wait_for_ready(base_url, timeout_s=60)
        pools = boxfork.Pool.list()
        self.assertEqual(len(pools), 1)
        self.assertEqual(pools[0].image, "python:3.12")
        self.assertEqual(pools[0].memory_mb, 512)
        self.assertEqual(provider.sandbox.info.memory_mb, 512,
                         "the sandbox must have the kind of the pool, or no pool serves it")

    def test_pooled_sandboxes_keeps_sandboxes_of_one_image_started(self):
        self.addCleanup(self.remove_pools)
        pool = bo.pooled_sandboxes("python:3.12", 2).wait(timeout=60)
        self.assertEqual(pool.size, 2)
        self.assertEqual(pool.ready, 2)
        self.assertEqual(pool.image, "python:3.12")

    def test_a_pool_stays_when_the_provider_stops(self):
        """A pool outlives one environment, so the provider never deletes
        it. The trainer that made it deletes it."""
        self.addCleanup(self.remove_pools)
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port),
                                      port=port, pool=1)
        self.addCleanup(provider.stop_container)
        provider.start_container()
        provider.stop_container()
        self.assertEqual(len(boxfork.Pool.list()), 1)

    #: How many bursts a dip gets to appear in. The dip is a transient, so
    #: one burst that misses it is no defect; a pool that never serves
    #: misses it in every burst. The daemon's rule itself is proven exactly,
    #: in Go, by `internal/sandbox/pool_test.go`
    #: `TestOnlyARequestForExactlyThePoolsSandboxIsServedFromIt`.
    BURSTS = 5

    def ever_dipped(self, pool, create):
        """Whether the pool ever held fewer sandboxes ready than its size.

        Up to :data:`BURSTS` tries, stopping at the first dip. A pool of the
        kind of the create dips; a pool of another kind cannot, so the
        answer for one is as firm as the answer for the other.
        """
        for _ in range(self.BURSTS):
            if self.least_ready(pool, create()) < pool.size:
                return True
            pool.wait(timeout=60)
        return False

    def least_ready(self, pool, create):
        """The fewest sandboxes the pool held ready while `create` ran.

        A pool that served a create starts a replacement at once, and the
        engine of the test server is in memory, so the dip lasts a few
        milliseconds. A thread reads the pool for the whole of the run, and
        the lowest reading it took is the answer. Measured over 15 runs of
        each case: a create of the pool's kind dipped 15 times out of 15,
        and a create of another kind none. :meth:`ever_dipped` takes several
        bursts anyway, because one missed reading is not a defect.
        """
        least, stop = [pool.size], threading.Event()

        def watch():
            while not stop.is_set():
                least[0] = min(least[0], pool.refresh().ready)

        eye = threading.Thread(target=watch)
        eye.start()
        try:
            create()
        finally:
            stop.set()
            eye.join()
        return least[0]

    def burst(self, **options):
        """Create sandboxes of one kind, as many at a time as a pool holds."""
        made = []
        self.addCleanup(lambda: [one.kill() for one in made])

        def create():
            with concurrent.futures.ThreadPoolExecutor(8) as run:
                made.extend(run.map(
                    lambda _: boxfork.Sandbox.create("python:3.12", **options), range(8)))
        return create

    def test_a_create_of_the_kind_of_the_pool_takes_a_sandbox_from_it(self):
        """The example and the README both say to give the pool the cpus,
        the memory and the network of the providers. This is what that
        buys."""
        self.addCleanup(self.remove_pools)
        kind = {"cpus": 1, "memory_mb": 512, "network": True}
        pool = bo.pooled_sandboxes("python:3.12", 2, **kind).wait(timeout=60)
        self.assertEqual(pool.ready, 2)
        self.assertTrue(self.ever_dipped(pool, lambda: self.burst(**kind)),
                        "a create of the pool's kind must take a sandbox from the pool")

    def test_a_create_of_another_kind_leaves_the_pool_alone(self):
        """The daemon matches the image, the cores, the memory and the
        network setting exactly, so one wrong value wastes the whole pool."""
        self.addCleanup(self.remove_pools)
        pool = bo.pooled_sandboxes("python:3.12", 2, cpus=1, memory_mb=512,
                                   network=True).wait(timeout=60)
        for differs in ({"cpus": 2, "memory_mb": 512}, {"cpus": 1, "memory_mb": 256}):
            with self.subTest(**differs):
                self.assertFalse(
                    self.ever_dipped(pool, lambda: self.burst(network=True, **differs)),
                    "the pool must keep every sandbox for a create of its own kind")

    def test_the_pool_option_resizes_the_pool_that_exists_and_leaves_it_running(self):
        """`Pool.create` changes the size of a pool of the same kind rather
        than make a second one. A trainer that made a pool of its own and
        also passes `pool=N` resizes its own pool to N, and the pool keeps
        N sandboxes running after the run. The README says so, because the
        two together are a surprise."""
        self.addCleanup(self.remove_pools)
        bo.pooled_sandboxes("python:3.12", 3, memory_mb=512).wait(timeout=60)
        port = free_port()
        provider = bo.BoxforkProvider(image="python:3.12", cmd=self.command(port),
                                      port=port, pool=1, memory_mb=512)
        self.addCleanup(provider.stop_container)
        provider.start_container()

        pools = boxfork.Pool.list()
        self.assertEqual(len(pools), 1, "one pool of this kind, resized and not doubled")
        self.assertEqual(pools[0].size, 1, "the option resized the pool of the trainer")

        provider.stop_container()
        after = boxfork.Pool.list()
        self.assertEqual(len(after), 1, "the pool keeps sandboxes running after the run")
        self.assertEqual(after[0].size, 1)

    def remove_pools(self):
        for pool in boxfork.Pool.list():
            pool.delete()


if __name__ == "__main__":
    unittest.main()

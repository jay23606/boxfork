"""The command of the server, and where the provider sends what.

These tests need no daemon. Each one gives the functions of the module a
stand-in for a sandbox, which records what the provider asked of it. The
test server is no use here: its sandboxes are not isolated, so a path such
as /app/env/openenv.yaml is a path of the machine that runs the tests.
"""

import inspect
import os
import shlex
import socket
import struct
import sys
import threading
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "..", "..", "sdk", "python", "src"))

import bound
from ports import free_port
import boxfork_openenv as bo
from boxfork_openenv import provider as p

ECHO_YAML = """\
spec_version: 1
name: echo_env
version: 0.1.0
type: space
runtime: fastapi
app: server.app:app
port: 8000
"""


class Result:
    """What a command gave, in the shape that CommandResult has."""

    def __init__(self, stdout="", stderr="", exit_code=0):
        self.stdout, self.stderr, self.exit_code = stdout, stderr, exit_code
        self.signal, self.timed_out, self.truncated = "", False, False

    @property
    def ok(self):
        return self.exit_code == 0 and not self.signal and not self.timed_out


class Files:
    def __init__(self, sandbox):
        self._sb = sandbox

    def exists(self, path):
        self._sb.asked.append(("exists", path))
        return path in self._sb.files_there

    def read(self, path):
        self._sb.asked.append(("read", path))
        return self._sb.files_there[path]


class FakeSandbox:
    """A stand-in for a sandbox that records each command and each file."""

    def __init__(self, files_there=None, answers=None, fail=False):
        self.id = "sbx_fake"
        self.files_there = dict(files_there or {})
        self.answers = dict(answers or {})
        self.fail = fail
        self.asked = []
        self.commands = []
        self.files = Files(self)

    def run(self, cmd, **options):
        self.commands.append((cmd, options))
        if self.fail:
            return Result(stderr="no such file or directory", exit_code=127)
        for text, answer in self.answers.items():
            if text in cmd:
                return answer
        return Result()


class TestThePortOfTheSandbox(bound.TestCase):
    """sandbox_port asks the sandbox which port is its own.

    A sandbox of the process isolation of the daemon shares one loopback
    with every other sandbox and has a range of TCP ports of its own, which
    it reads from BOXFORK_PORT. A sandbox that is a container has a loopback
    of its own and keeps 8000.
    """

    def test_a_sandbox_that_names_its_own_port(self):
        sb = FakeSandbox(answers={"BOXFORK_PORT": Result(stdout="20000")})
        self.assertEqual(bo.sandbox_port(sb), 20000)

    def test_a_sandbox_that_names_none_keeps_the_usual_port(self):
        sb = FakeSandbox()
        self.assertEqual(bo.sandbox_port(sb), bo.DEFAULT_PORT)

    def test_a_port_with_spaces_around_it(self):
        sb = FakeSandbox(answers={"BOXFORK_PORT": Result(stdout=" 20032\n")})
        self.assertEqual(bo.sandbox_port(sb), 20032)

    def test_an_answer_that_is_not_a_port_keeps_the_usual_port(self):
        for said in ["", "none", "0x50", "-1"]:
            with self.subTest(said=said):
                sb = FakeSandbox(answers={"BOXFORK_PORT": Result(stdout=said)})
                self.assertEqual(bo.sandbox_port(sb), bo.DEFAULT_PORT)

    def test_a_number_that_is_no_port_is_refused(self):
        sb = FakeSandbox(answers={"BOXFORK_PORT": Result(stdout="70000")})
        with self.assertRaises(ValueError):
            bo.sandbox_port(sb)

    def test_it_asks_the_sandbox_once(self):
        sb = FakeSandbox(answers={"BOXFORK_PORT": Result(stdout="20000")})
        bo.sandbox_port(sb)
        self.assertEqual(len(sb.commands), 1, sb.commands)
        self.assertIn("BOXFORK_PORT", sb.commands[0][0])


class TestTheFolderOfAProcessSandbox(bound.TestCase):
    """A sandbox of the process isolation writes in its own folder alone,
    so the output and the process id of its server go to the directory that
    TMPDIR names, and the port and that directory are asked in one command.
    """

    def test_one_command_gives_the_port_and_the_directory(self):
        sb = FakeSandbox(answers={"BOXFORK_PORT": Result(stdout="20064 /data/process/sandboxes/abc/.tmp")})
        self.assertEqual(bo.process_places(sb), (20064, "/data/process/sandboxes/abc/.tmp"))
        self.assertEqual(len(sb.commands), 1, sb.commands)
        self.assertIn("TMPDIR", sb.commands[0][0])

    def test_a_sandbox_that_names_neither_keeps_the_usual_ones(self):
        self.assertEqual(bo.process_places(FakeSandbox()), (bo.DEFAULT_PORT, "/tmp"))

    def test_the_files_of_the_server_go_to_that_directory(self):
        tmp = "/data/process/sandboxes/abc/.tmp"
        self.assertEqual(bo.log_path("sbx_one", tmp), tmp + "/boxfork-openenv-server-sbx_one.log")
        self.assertEqual(bo.pid_path("sbx_one", tmp), tmp + "/boxfork-openenv-server-sbx_one.pid")
        # A sandbox that is a container keeps /tmp.
        self.assertEqual(bo.log_path("sbx_one"), "/tmp/boxfork-openenv-server-sbx_one.log")
        sb = FakeSandbox()
        bo.start_server(sb, "exec one", tmp=tmp)
        bo.server_runs(sb, tmp)
        bo.server_output(sb, tmp=tmp)
        said = " ".join(cmd for cmd, _ in sb.commands)
        self.assertIn(bo.log_path("sbx_fake", tmp), said)
        self.assertIn(bo.pid_path("sbx_fake", tmp), said)
        self.assertNotIn("/tmp/boxfork-openenv", said, "nothing of a process sandbox's server goes to the machine's /tmp")


class TestTheAppField(bound.TestCase):
    """openenv_app reads the app field of an openenv.yaml."""

    def test_the_app_field_of_a_real_openenv_yaml(self):
        self.assertEqual(bo.openenv_app(ECHO_YAML), "server.app:app")

    def test_a_comment_and_a_quoted_value_do_not_change_the_field(self):
        text = '# the app\napp: "pkg.mod:api"   # the ASGI app\nport: 8000\n'
        self.assertEqual(bo.openenv_app(text), "pkg.mod:api")

    def test_a_nested_app_field_is_not_the_app(self):
        self.assertIsNone(bo.openenv_app("validation:\n  app: wrong\n"))

    def test_a_file_without_the_field_gives_nothing(self):
        self.assertIsNone(bo.openenv_app("name: echo_env\nport: 8000\n"))

    def test_a_file_that_is_not_yaml_gives_nothing(self):
        self.assertIsNone(bo.openenv_app("app: [unclosed\n  - broken: : :\n"))

    def test_a_file_that_is_not_a_mapping_gives_nothing(self):
        self.assertIsNone(bo.openenv_app("- one\n- two\n"))

    def test_an_app_field_that_is_not_text_gives_nothing(self):
        self.assertIsNone(bo.openenv_app("app: 8000\n"))

    def test_an_empty_app_field_gives_nothing(self):
        self.assertIsNone(bo.openenv_app('app: "   "\n'))


class TestWhereOpenenvYamlIs(bound.TestCase):
    """env_yaml_path finds the file of the new layout and of the old one."""

    def test_the_path_of_the_layout_that_the_cli_builds(self):
        sbx = FakeSandbox(files_there={bo.ENV_YAML: ECHO_YAML})
        self.assertEqual(bo.env_yaml_path(sbx), bo.ENV_YAML)
        self.assertEqual(sbx.commands, [], "the fast path runs no command")

    def test_an_image_of_an_older_layout_is_found_with_find(self):
        sbx = FakeSandbox(answers={"find /app": Result(stdout="/app/openenv.yaml\n")})
        self.assertEqual(bo.env_yaml_path(sbx), "/app/openenv.yaml")

    def test_a_message_of_find_is_not_taken_for_a_path(self):
        sbx = FakeSandbox(answers={"find /app": Result(stdout="find: /app: No such file\n")})
        self.assertIsNone(bo.env_yaml_path(sbx))

    def test_an_image_without_the_file_gives_nothing(self):
        self.assertIsNone(bo.env_yaml_path(FakeSandbox()))


class TestTheCommandOfTheServer(bound.TestCase):
    """server_command builds the command that the provider for Modal builds."""

    def test_the_command_for_the_layout_that_the_cli_builds(self):
        sbx = FakeSandbox(files_there={bo.ENV_YAML: ECHO_YAML})
        self.assertEqual(
            bo.server_command(sbx, 8000),
            "cd /app/env && exec python -m uvicorn server.app:app --host 127.0.0.1 --port 8000")

    def test_the_root_of_the_environment_is_the_directory_of_the_file(self):
        sbx = FakeSandbox(answers={"find /app": Result(stdout="/app/inner/openenv.yaml\n")})
        sbx.files_there["/app/inner/openenv.yaml"] = ECHO_YAML
        self.assertIn("cd /app/inner && ", bo.server_command(sbx))

    def test_the_port_reaches_the_command(self):
        sbx = FakeSandbox(files_there={bo.ENV_YAML: ECHO_YAML})
        self.assertTrue(bo.server_command(sbx, 9123).endswith("--port 9123"))

    def test_the_command_serves_the_loopback_of_the_sandbox_and_nothing_else(self):
        """The bridge dials 127.0.0.1 and then ::1 inside the sandbox
        (decision 26), so the loopback is the whole of what has to answer.
        Every address of the sandbox also offers the server, which runs the
        code of the policy, to other sandboxes wherever the engine does not
        separate them; docs/security.md says Podman does not."""
        sbx = FakeSandbox(files_there={bo.ENV_YAML: ECHO_YAML})
        got = bo.server_command(sbx)
        self.assertIn("--host 127.0.0.1", got)
        self.assertNotIn("0.0.0.0", got)

    def test_an_image_without_openenv_yaml_says_to_give_the_command(self):
        with self.assertRaises(ValueError) as caught:
            bo.server_command(FakeSandbox())
        said = str(caught.exception)
        self.assertIn("cmd", said)
        self.assertIn("no CMD of an image", said)

    def test_a_file_without_an_app_field_says_to_give_the_command(self):
        sbx = FakeSandbox(files_there={bo.ENV_YAML: "name: echo_env\n"})
        with self.assertRaises(ValueError) as caught:
            bo.server_command(sbx)
        self.assertIn("no app field", str(caught.exception))

    def test_a_name_with_a_space_cannot_break_out_of_the_command(self):
        sbx = FakeSandbox(answers={"find /app": Result(stdout="/app/an env/openenv.yaml\n")})
        sbx.files_there["/app/an env/openenv.yaml"] = "app: 'a b:app'\n"
        got = bo.server_command(sbx)
        self.assertIn("cd '/app/an env' && ", got)
        self.assertIn("uvicorn 'a b:app' ", got)


class TestWhereTheFilesOfTheServerAre(bound.TestCase):
    """The log file and the pid file of a server hold the id of its sandbox.

    One name for every sandbox is what made two runs of the suite read each
    other's output: a sandbox of the test server is a process of the host,
    so its `/tmp` is the host's. Review 2 then found that setting the names
    back to one shared name failed no test at all, so the regression would
    have come back in silence. These hold it.
    """

    def named(self, sandbox_id):
        """A stand-in sandbox with an id of its own."""
        sandbox = FakeSandbox(answers={"kill -0": Result(stdout="RUNS\n"),
                                       "tail -n": Result(stdout="a line\n")})
        sandbox.id = sandbox_id
        return sandbox

    def test_the_name_of_each_file_holds_the_id_of_the_sandbox(self):
        for path in (bo.log_path("sbx_one"), bo.pid_path("sbx_one")):
            with self.subTest(path=path):
                self.assertIn("sbx_one", path)

    def test_two_sandboxes_have_two_log_files_and_two_pid_files(self):
        self.assertNotEqual(bo.log_path("sbx_one"), bo.log_path("sbx_two"))
        self.assertNotEqual(bo.pid_path("sbx_one"), bo.pid_path("sbx_two"))
        self.assertNotEqual(bo.log_path("sbx_one"), bo.pid_path("sbx_one"))

    def test_a_start_writes_to_the_files_of_its_own_sandbox(self):
        one, two = self.named("sbx_one"), self.named("sbx_two")
        bo.start_server(one, "exec one")
        bo.start_server(two, "exec two")
        said = one.commands[0][0]
        self.assertIn("sbx_one", said, "the start names the sandbox it is for")
        self.assertIn(bo.log_path("sbx_one"), said)
        self.assertIn(bo.pid_path("sbx_one"), said)
        self.assertNotIn("sbx_two", said, "a start names no other sandbox")
        self.assertIn("sbx_two", two.commands[0][0])
        self.assertNotIn("sbx_one", two.commands[0][0])

    def test_the_check_and_the_output_read_the_files_of_their_own_sandbox(self):
        one = self.named("sbx_one")
        bo.server_runs(one)
        bo.server_output(one)
        asked = " ".join(cmd for cmd, _ in one.commands)
        self.assertIn(bo.pid_path("sbx_one"), asked)
        self.assertIn(bo.log_path("sbx_one"), asked)
        self.assertNotIn("sbx_two", asked)


class TestTheServerKeepsRunning(bound.TestCase):
    """start_server uses the form that the documentation of the SDK gives for
    a job that keeps running after the command returns."""

    def test_the_command_leaves_the_server_in_the_background(self):
        sbx = FakeSandbox()
        bo.start_server(sbx, "exec python -m uvicorn app:app")
        cmd, options = sbx.commands[0]
        self.assertIn("nohup sh -c ", cmd)
        self.assertIn("exec python -m uvicorn app:app", cmd)
        self.assertTrue(cmd.rstrip().endswith("echo $! > %s" % bo.pid_path(sbx.id)))

    def test_the_output_of_the_server_goes_to_a_file_and_no_pipe(self):
        sbx = FakeSandbox()
        bo.start_server(sbx, "python -m uvicorn app:app")
        cmd = sbx.commands[0][0]
        self.assertIn("%s 2>&1 &" % bo.log_path(sbx.id), cmd)

    def test_the_log_file_is_made_in_the_foreground_so_its_failure_is_read(self):
        """A `/tmp` that cannot be written made the redirection of the job
        fail, and the status of the script was the status of the `echo` that
        followed it: zero. So the real reason went nowhere, and the wait
        reported a server that wrote nothing, which is what a sandbox
        without enough memory gives."""
        sbx = FakeSandbox()
        bo.start_server(sbx, "python -m uvicorn app:app")
        first = sbx.commands[0][0].strip().splitlines()[0]
        self.assertIn(bo.log_path(sbx.id), first, "the first line makes the log file")
        self.assertNotIn("&", first, "and it makes it in the foreground")
        self.assertIn("exit 1", first, "so that a failure is the status of the command")

    def test_a_command_with_a_quotation_mark_stays_one_command(self):
        sbx = FakeSandbox()
        bo.start_server(sbx, "python -c 'print(1)'; touch /tmp/escaped")
        cmd = sbx.commands[0][0]
        # The whole command of the server is one argument of sh -c.
        self.assertIn(shlex.quote("python -c 'print(1)'; touch /tmp/escaped"), cmd)

    def test_the_environment_variables_reach_the_command_of_the_server(self):
        sbx = FakeSandbox()
        bo.start_server(sbx, "python -m uvicorn app:app", {"HF_TOKEN": "secret"})
        self.assertEqual(sbx.commands[0][1]["env"], {"HF_TOKEN": "secret"})

    def test_a_start_that_failed_says_the_exit_code_and_the_output(self):
        sbx = FakeSandbox(fail=True)
        with self.assertRaises(RuntimeError) as caught:
            bo.start_server(sbx, "python -m uvicorn app:app")
        said = str(caught.exception)
        self.assertIn("127", said)
        self.assertIn("no such file or directory", said)


class Forward:
    """A stand-in for a forward of a port."""

    def __init__(self, sandbox, port, local_port):
        self.sandbox_id, self.port, self.local_port = sandbox.id, port, local_port
        self.closed = False

    @property
    def url(self):
        return "http://127.0.0.1:%d" % (self.local_port or 52341)

    def close(self):
        self.closed = True


class Recorder(FakeSandbox):
    """A stand-in for boxfork.Sandbox that records what created it."""

    created = []
    pools = []

    def __init__(self, image, kwargs):
        super().__init__(files_there={bo.ENV_YAML: ECHO_YAML})
        self.image, self.create_options = image, kwargs
        self.killed = False
        self.forwards = []

    @classmethod
    def create(cls, image=None, **kwargs):
        made = cls(image, kwargs)
        cls.created.append(made)
        return made

    def forward(self, port, local_port=0):
        made = Forward(self, port, local_port)
        self.forwards.append(made)
        return made

    def kill(self):
        self.killed = True
        return True


class DaemonGone(OSError):
    """What the SDK raises when the daemon cannot be reached."""


class StandInSandbox(bound.TestCase):
    """A test that puts a stand-in in place of `boxfork.Sandbox`.

    The request itself, and what a kill that raises does, are the things to
    check. The test server cannot show either: its engine is in memory, a
    sandbox there is not a container, and its kill always works.
    """

    def setUp(self):
        super().setUp()
        Recorder.created = []
        Recorder.pools = []
        self.real_sandbox, self.real_pool = p.Sandbox, p.Pool
        p.Sandbox = Recorder
        p.Pool = FakePool
        FakePool.made = []
        self.addCleanup(self.put_back)

    def put_back(self):
        p.Sandbox, p.Pool = self.real_sandbox, self.real_pool

    def stubborn(self, kills_that_fail):
        """A stand-in whose kill raises the first `kills_that_fail` times."""
        class Stubborn(Recorder):
            left = kills_that_fail

            def kill(self):
                if Stubborn.left > 0:
                    Stubborn.left -= 1
                    raise DaemonGone("the daemon is restarting")
                return super().kill()

        p.Sandbox = Stubborn
        return Stubborn

    def started(self, **options):
        provider = bo.BoxforkProvider(image="echo-env:latest", **options)
        base_url = provider.start_container()
        return provider, base_url, Recorder.created[-1]


class TestWhatTheCreateOfTheSandboxCarries(StandInSandbox):
    """The request that creates the sandbox carries no environment variable
    of the caller. The command that starts the server carries them all."""

    def test_the_create_carries_no_environment_variable_of_the_caller(self):
        provider, base_url, sandbox = self.started(env_vars={"HF_TOKEN": "a-secret"})
        self.assertNotIn("env", sandbox.create_options)
        self.assertNotIn("a-secret", repr(sandbox.create_options))

    def test_the_command_of_the_server_carries_every_variable_of_the_caller(self):
        provider, base_url, sandbox = self.started(env_vars={"HF_TOKEN": "a-secret",
                                                             "STAGE": "test"})
        starts = [(cmd, options) for cmd, options in sandbox.commands if "nohup" in cmd]
        self.assertEqual(len(starts), 1)
        self.assertEqual(starts[0][1]["env"], {"HF_TOKEN": "a-secret", "STAGE": "test"})

    def test_the_commands_that_look_for_openenv_yaml_carry_no_variable(self):
        provider, base_url, sandbox = self.started(env_vars={"HF_TOKEN": "a-secret"})
        for cmd, options in sandbox.commands:
            if "nohup" not in cmd:
                self.assertIsNone(options.get("env"), cmd)

    def test_the_create_carries_the_options_of_the_sandbox(self):
        provider, base_url, sandbox = self.started(
            cpus=2, memory_mb=2048, timeout=1800, network=False, metadata={"run": "7"})
        self.assertEqual(sandbox.image, "echo-env:latest")
        self.assertEqual(sandbox.create_options["cpus"], 2)
        self.assertEqual(sandbox.create_options["memory_mb"], 2048)
        self.assertEqual(sandbox.create_options["timeout"], 1800)
        self.assertEqual(sandbox.create_options["network"], False)
        self.assertEqual(sandbox.create_options["metadata"], {"run": "7"})

    def test_the_life_of_the_sandbox_is_four_hours_as_boxfork_run_uses(self):
        provider, base_url, sandbox = self.started()
        self.assertEqual(sandbox.create_options["timeout"], 4 * 60 * 60)

    def test_the_network_is_on_because_an_environment_fetches_things(self):
        provider, base_url, sandbox = self.started()
        self.assertEqual(sandbox.create_options["network"], True)

    def test_the_forward_reaches_the_port_of_the_server(self):
        provider, base_url, sandbox = self.started(port=8123)
        self.assertEqual(sandbox.forwards[0].port, 8123)
        self.assertIn("--port 8123", sandbox.commands[-1][0])
        self.assertEqual(base_url, sandbox.forwards[0].url)

    def test_the_pool_has_the_kind_that_the_create_asks_for(self):
        provider, base_url, sandbox = self.started(pool=8, cpus=2, memory_mb=2048,
                                                   network=False)
        self.assertEqual(len(FakePool.made), 1)
        image, options = FakePool.made[0]
        self.assertEqual(image, "echo-env:latest")
        self.assertEqual(options["size"], 8)
        for key in ("cpus", "memory_mb", "network"):
            self.assertEqual(options[key], sandbox.create_options[key],
                             f"a pool of a different {key} never serves the create")

    def test_no_pool_is_asked_for_when_the_caller_asks_for_none(self):
        self.started()
        self.assertEqual(FakePool.made, [])

    def test_stop_closes_the_forward_and_kills_the_sandbox(self):
        provider, base_url, sandbox = self.started()
        provider.stop_container()
        self.assertTrue(sandbox.forwards[0].closed)
        self.assertTrue(sandbox.killed)

    def test_a_forward_that_fails_leaves_no_sandbox_and_no_values(self):
        class Breaks(Recorder):
            def forward(self, port, local_port=0):
                raise OSError("the local port is taken")

        p.Sandbox = Breaks
        provider = bo.BoxforkProvider(image="echo-env:latest", env_vars={"HF_TOKEN": "x"})
        with self.assertRaises(OSError):
            provider.start_container()
        self.assertTrue(Breaks.created[-1].killed, "the sandbox of a failed start must go")
        self.assertIn("gone with the sandbox", provider.server_output())


class TestWhenTheCleanupOfAWaitAlsoFails(StandInSandbox):
    """The exit of the user wins over a kill that could not run.

    `wait_for_ready` kills the sandbox on any exit but a ready server. When
    that kill raises, which a daemon that restarts gives, the interrupt of
    the user must still reach the caller: a trainer answers an `Exception`
    with a retry, and `DaemonUnreachable` in place of `KeyboardInterrupt`
    would swallow the Ctrl-C and the user would press it again for nothing.
    """

    def interrupted(self, kind=KeyboardInterrupt):
        """A provider whose next poll of `/health` raises, and whose kill
        raises too."""
        def pressed(url, timeout=5.0):
            raise kind("the user pressed Ctrl-C")
        real = p.answers_200
        p.answers_200 = pressed
        self.addCleanup(setattr, p, "answers_200", real)
        self.stubborn(1)
        provider = bo.BoxforkProvider(image="echo-env:latest")
        return provider, provider.start_container()

    def test_a_ctrl_c_reaches_the_caller_and_not_the_failure_of_the_kill(self):
        provider, base_url = self.interrupted()
        with self.assertRaises(KeyboardInterrupt) as caught:
            provider.wait_for_ready(base_url, timeout_s=60)
        rode_with_it = caught.exception.__context__
        self.assertIsInstance(rode_with_it, bo.LeftBehind,
                              "the failure of the kill rides with the interrupt")
        self.assertIn(Recorder.created[-1].id, str(rode_with_it),
                      "and it names the sandbox that is left")
        self.assertIn("stop_container()", str(rode_with_it),
                      "and says what to call when the daemon answers")

    def test_an_exit_of_the_program_reaches_the_caller_too(self):
        provider, base_url = self.interrupted(SystemExit)
        with self.assertRaises(SystemExit):
            provider.wait_for_ready(base_url, timeout_s=60)

    def test_a_failure_of_the_kill_is_the_louder_of_two_ordinary_failures(self):
        """A timeout and a kill that raised are both `Exception`s, and
        OpenEnv answers either one the same way, so the cleanup speaks."""
        self.stubborn(1)
        provider = bo.BoxforkProvider(image="echo-env:latest", ready_timeout=0)
        base_url = provider.start_container()
        with self.assertRaises(DaemonGone):
            provider.wait_for_ready(base_url)

    def test_a_ctrl_c_during_the_start_reaches_the_caller_too(self):
        """`start_container` cleans up the same way the wait does, so the
        same rule holds there: the exit of the user wins over a kill that
        could not run. An interrupt lands here when the server is slow to
        start, or the forward slow to open."""
        def pressed(sandbox, cmd, env_vars=None, tmp="/tmp"):
            raise KeyboardInterrupt("the user pressed Ctrl-C")
        real = p.start_server
        p.start_server = pressed
        self.addCleanup(setattr, p, "start_server", real)
        self.stubborn(1)

        provider = bo.BoxforkProvider(image="echo-env:latest")
        with self.assertRaises(KeyboardInterrupt) as caught:
            provider.start_container()
        rode_with_it = caught.exception.__context__
        self.assertIsInstance(rode_with_it, bo.LeftBehind)
        self.assertIn(Recorder.created[-1].id, str(rode_with_it))

    def test_the_sandbox_of_an_interrupted_wait_whose_kill_failed_is_kept(self):
        """The provider still holds it, so a retry of the stop kills it."""
        provider, base_url = self.interrupted()
        with self.assertRaises(KeyboardInterrupt):
            provider.wait_for_ready(base_url, timeout_s=60)
        self.assertIs(provider.sandbox, Recorder.created[-1])
        provider.stop_container()
        self.assertTrue(Recorder.created[-1].killed)


class TestTheWorkersThatFromEnvPassesOn(StandInSandbox):
    """`from_env` of OpenEnv lifts `port`, `env_vars` and `workers` out of
    its keyword arguments and gives them to `start_container`. So
    `from_env(repo, provider=BoxforkProvider(), workers=...)` reaches the
    provider, and the provider must answer it rather than refuse every
    caller who writes it. The provider for Docker of OpenEnv takes the
    number and ignores it; `UVProvider` gives it to uvicorn.
    """

    def with_workers(self, number):
        """What `from_env(..., workers=number)` reaches the provider with."""
        return bo.BoxforkProvider(image="echo-env:latest").start_container(workers=number)

    def test_one_worker_is_a_number_the_provider_serves(self):
        self.assertTrue(self.with_workers(1))
        self.assertNotIn("--workers", Recorder.created[-1].commands[-1][0])

    def test_more_than_one_worker_is_refused_and_the_message_says_why(self):
        with self.assertRaises(ValueError) as caught:
            self.with_workers(2)
        said = str(caught.exception)
        self.assertIn("workers", said)
        self.assertIn("episode", said, "the message says why one process is the limit")

    def test_a_number_of_workers_that_is_refused_creates_no_sandbox(self):
        with self.assertRaises(ValueError):
            self.with_workers(4)
        self.assertEqual(Recorder.created, [],
                         "the check comes before the create, as every option check does")


class TestWhatAStopThatFailedLeaves(StandInSandbox):
    """Only a kill that worked discharges the duty to kill the sandbox.

    `EnvClient._stop_provider` of OpenEnv keeps `_provider_cleanup_pending`
    until `stop_container()` returns without raising, and calls the method
    again on the next `close()` and before the next start. A provider that
    forgot the sandbox answers that retry without error, OpenEnv records the
    cleanup as done, and the sandbox runs out its timeout.
    """

    def test_a_kill_that_raised_is_tried_again_by_the_next_stop(self):
        self.stubborn(1)
        provider, base_url, sandbox = self.started()
        with self.assertRaises(DaemonGone):
            provider.stop_container()
        self.assertFalse(sandbox.killed, "the kill raised, so nothing was killed")
        self.assertIs(provider.sandbox, sandbox,
                      "the provider still holds the sandbox that it must kill")
        provider.stop_container()
        self.assertTrue(sandbox.killed, "the retry of the stop kills it")
        with self.assertRaises(RuntimeError):
            provider.sandbox

    def test_a_kill_that_raised_leaves_close_of_openenv_something_to_do(self):
        """`close()` is the method that OpenEnv calls, and it is the same
        retry."""
        self.stubborn(1)
        provider, base_url, sandbox = self.started()
        with self.assertRaises(DaemonGone):
            provider.close()
        provider.close()
        self.assertTrue(sandbox.killed)

    def test_a_kill_that_raised_does_not_let_the_provider_start_another(self):
        """A second start would leave the first sandbox running, which is
        what the guard of start_container is for."""
        self.stubborn(1)
        provider, base_url, sandbox = self.started()
        with self.assertRaises(DaemonGone):
            provider.stop_container()
        with self.assertRaises(RuntimeError) as caught:
            provider.start_container()
        self.assertIn("already has a sandbox", str(caught.exception))

    def test_the_forward_is_closed_once_and_not_again_by_the_retry(self):
        self.stubborn(1)
        provider, base_url, sandbox = self.started()
        with self.assertRaises(DaemonGone):
            provider.stop_container()
        self.assertTrue(sandbox.forwards[0].closed, "the forward goes before the kill")
        self.assertEqual(len(sandbox.forwards), 1)
        provider.stop_container()
        self.assertTrue(sandbox.killed)

    def test_a_sandbox_that_the_daemon_says_is_gone_is_forgotten(self):
        """`kill()` of the SDK gives False for a sandbox that is already
        gone, and raises for nothing. So that is a stop that worked."""
        class Gone(Recorder):
            def kill(self):
                self.killed = True
                return False

        p.Sandbox = Gone
        provider, base_url, sandbox = self.started()
        provider.stop_container()
        with self.assertRaises(RuntimeError):
            provider.sandbox


class FakePool:
    """A stand-in for boxfork.Pool that records each pool it is asked for."""

    made = []

    @classmethod
    def create(cls, image=None, **kwargs):
        cls.made.append((image, kwargs))
        return cls()

    def wait(self, timeout=120.0):
        return self


class TestWhetherTheServerRuns(bound.TestCase):
    def test_a_server_that_answers_runs(self):
        sbx = FakeSandbox(answers={"kill -0": Result(stdout="RUNS\n")})
        self.assertTrue(bo.server_runs(sbx))

    def test_a_server_that_stopped_does_not_run(self):
        sbx = FakeSandbox(answers={"kill -0": Result(stdout="GONE\n")})
        self.assertFalse(bo.server_runs(sbx))

    def test_a_check_that_itself_failed_counts_as_a_server_that_runs(self):
        class Broken(FakeSandbox):
            def run(self, cmd, **options):
                raise OSError("the daemon is gone")

        self.assertTrue(bo.server_runs(Broken()))


class TestTheOutputOfTheServer(bound.TestCase):
    def test_the_last_lines_of_the_log_come_back(self):
        sbx = FakeSandbox(answers={"tail -n": Result(stdout="ImportError: no module torch\n")})
        got = bo.server_output(sbx)
        self.assertIn("ImportError: no module torch", got)
        self.assertIn(bo.log_path(sbx.id), got)

    def test_a_log_that_is_empty_says_so(self):
        sbx = FakeSandbox(answers={"tail -n": Result(stdout="   \n")})
        said = bo.server_output(sbx)
        self.assertIn("wrote nothing", said)
        # A server that the kernel stopped writes nothing, so the message
        # must leave the reader with a next step.
        self.assertIn("memory_mb", said)

    def test_a_value_of_an_environment_variable_does_not_reach_the_text(self):
        sbx = FakeSandbox(answers={"tail -n": Result(stdout="token=hf_abc123 refused\n")})
        got = bo.server_output(sbx, {"hf_abc123"})
        self.assertNotIn("hf_abc123", got)
        self.assertIn("***", got)
        self.assertIn("refused", got)

    def test_one_value_that_holds_another_leaves_no_tail_of_the_longer_one(self):
        """The shortest value replaced first leaves the tail of a longer one
        in the text: `hf_abc` taken out of `hf_abc123456` leaves `123456`.
        The order of the values is the caller's, so the replacement must not
        depend on it."""
        sbx = FakeSandbox(answers={"tail -n": Result(stdout="token=hf_abc123456 refused\n")})
        got = bo.server_output(sbx, ["hf_abc", "hf_abc123456"])
        self.assertNotIn("hf_abc", got)
        self.assertNotIn("123456", got)
        self.assertIn("refused", got)

    def test_an_escape_sequence_of_the_server_does_not_reach_the_reader(self):
        """The output is the bytes of an image that the caller did not
        write, and it reaches the terminal of a trainer and the log of CI.
        An escape sequence in it would drive that terminal."""
        sbx = FakeSandbox(answers={"tail -n": Result(
            stdout="\x1b[2J\x1b[1;1Hthe server stopped\x07\r\n")})
        got = bo.server_output(sbx)
        self.assertIn("the server stopped", got)
        for hidden in ("\x1b", "\x07", "\r"):
            self.assertNotIn(hidden, got, "a control character must not reach the reader")
        self.assertIn("\n", got, "a line of the output is still a line")

    def test_a_log_that_cannot_be_read_says_why(self):
        class Broken(FakeSandbox):
            def run(self, cmd, **options):
                raise OSError("the sandbox is gone")

        self.assertIn("the sandbox is gone", bo.server_output(Broken()))

    def test_only_the_end_of_a_very_long_log_comes_back(self):
        sbx = FakeSandbox(answers={"tail -n": Result(stdout="x" * 9000 + "the last line")})
        got = bo.server_output(sbx)
        self.assertIn("the last line", got)
        self.assertIn("the start is left out", got)
        self.assertLess(len(got), 2600)


class TestWhatThePollOfHealthReadsAsNotReady(bound.TestCase):
    """A poll that does not get an answer of 200 is a server that is not
    ready, whatever the reason, and it raises nothing into the wait.

    The forward of the SDK gives the poll three of these. A port with
    nothing on it yet closes the local connection, because the daemon
    answers `port_closed` before it hands any connection over. A bridge
    that the sandbox ended reaches the local client as a **reset**, so that
    a client which reads to the end of a stream does not take a part of an
    answer for the whole of it. And a forward resets a local connection
    that it cannot carry, for example one whose second thread cannot start.
    """

    def serving(self, answer):
        """A local server that gives `answer` to one connection and stops.

        `answer` takes the socket. The address of the server comes back.
        """
        listener = socket.create_server(("127.0.0.1", 0))
        self.addCleanup(listener.close)

        def serve():
            try:
                taken, _ = listener.accept()
            except OSError:
                return
            with taken:
                answer(taken)

        thread = threading.Thread(target=serve, daemon=True)
        thread.start()
        self.addCleanup(thread.join, 5)
        return "http://127.0.0.1:%d/health" % listener.getsockname()[1]

    def test_a_connection_that_is_reset_is_a_server_that_is_not_ready(self):
        def reset(taken):
            # SO_LINGER with a time of 0 makes the close a reset.
            taken.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER,
                             struct.pack("ii", 1, 0))

        self.assertFalse(bo.answers_200(self.serving(reset), timeout=5))

    def test_a_connection_that_ends_with_no_answer_is_not_ready_either(self):
        self.assertFalse(bo.answers_200(self.serving(lambda taken: None), timeout=5))

    def test_a_port_that_nothing_listens_on_is_not_ready(self):
        """`ports.free_port` gives a port below the range the kernel hands
        out, so nothing takes it between this line and the poll."""
        port = free_port()
        self.assertFalse(bo.answers_200("http://127.0.0.1:%d/health" % port, timeout=5))


class TestThePollsGetFurtherApart(bound.TestCase):
    """A poll that finds no server costs one exec of the helper, so a wait
    that gets long polls less often."""

    def test_the_first_polls_are_quick_and_the_last_one_repeats(self):
        wait = bo.provider.delays((0.05, 0.2, 1.0))
        self.assertEqual([next(wait) for _ in range(5)], [0.05, 0.2, 1.0, 1.0, 1.0])

    def test_the_wait_never_polls_more_than_four_times_a_second(self):
        """A poll opens a connection, and that is one exec of the helper and
        two threads. 64 environments that start together make the cost real."""
        self.assertGreaterEqual(min(bo.provider.POLL_DELAYS), 0.25)
        self.assertEqual(max(bo.provider.POLL_DELAYS), bo.provider.POLL_DELAYS[-1])


class TestTheOptionsOfStartContainer(bound.TestCase):
    """The provider refuses an option it does not know, rather than start a
    sandbox that quietly differs from the one the caller asked for."""

    def test_an_option_that_the_provider_does_not_know_is_refused(self):
        with self.assertRaises(ValueError) as caught:
            bo.BoxforkProvider(image="x").start_container(gpu=1, volumes={})
        said = str(caught.exception)
        self.assertIn("gpu", said)
        self.assertIn("volumes", said)
        self.assertIn("cmd", said, "the message names the options that it takes")

    def test_env_is_not_an_option_and_the_message_says_where_they_go(self):
        with self.assertRaises(ValueError) as caught:
            bo.BoxforkProvider(image="x").start_container(env={"HF_TOKEN": "secret"})
        said = str(caught.exception)
        self.assertIn("env_vars", said)
        self.assertNotIn("secret", said, "no message holds the value of a variable")

    def test_a_provider_without_an_image_says_where_to_give_one(self):
        with self.assertRaises(ValueError) as caught:
            bo.BoxforkProvider().start_container()
        self.assertIn("needs an image", str(caught.exception))

    def test_a_port_that_is_not_a_port_is_refused_before_a_sandbox_starts(self):
        for bad in (0, 65536, -1, "8000", True, 8000.0):
            with self.subTest(port=bad):
                with self.assertRaises(ValueError):
                    bo.BoxforkProvider(port=bad)

    def test_the_contract_of_openenv_needs_no_argument_of_start_container(self):
        """A client of OpenEnv that owns the start calls start_container()
        with no argument, and refuses a provider whose method needs one."""
        signature = inspect.signature(bo.BoxforkProvider().start_container)
        needed = [name for name, parameter in signature.parameters.items()
                  if parameter.default is inspect.Parameter.empty
                  and parameter.kind not in (inspect.Parameter.VAR_POSITIONAL,
                                             inspect.Parameter.VAR_KEYWORD)]
        self.assertEqual(needed, [])


class TestTheProviderIsOneOfOpenenv(bound.TestCase):
    def test_the_provider_is_a_container_provider_of_openenv(self):
        from openenv.core.containers.runtime.providers import ContainerProvider

        self.assertTrue(issubclass(bo.BoxforkProvider, ContainerProvider))

    def test_a_provider_with_no_sandbox_has_no_address_and_says_so(self):
        provider = bo.BoxforkProvider(image="x")
        for read in ("base_url", "sandbox", "sandbox_id"):
            with self.subTest(read=read):
                with self.assertRaises(RuntimeError):
                    getattr(provider, read)

    def test_stop_container_without_a_sandbox_does_nothing_and_raises_nothing(self):
        provider = bo.BoxforkProvider(image="x")
        provider.stop_container()
        provider.stop_container()
        provider.close()

    def test_the_output_of_a_server_that_is_gone_says_so(self):
        self.assertIn("gone with the sandbox", bo.BoxforkProvider(image="x").server_output())


if __name__ == "__main__":
    unittest.main()

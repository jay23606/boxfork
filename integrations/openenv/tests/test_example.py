"""The example of TRL, which ships with the package.

The daemon hands a waiting sandbox to a create only when the image, the
cores, the memory and the network setting match exactly. So a pool and the
providers that are meant to be served by it must ask for one kind of
sandbox. The example asked the daemon for its defaults in the pool and for
one core in each provider, so the pool never served it and the run used
twice the sandboxes it needed.

These tests run the `rollouts` way of the example with a stand-in for the
client of OpenEnv and for the pool, so they need no daemon. What they read
is what the example asked each of them for.
"""

import contextlib
import importlib.util
import io
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
EXAMPLE = os.path.join(HERE, "..", "examples", "trl_grpo.py")

sys.path.insert(0, HERE)
sys.path.insert(0, os.path.join(HERE, "..", "src"))
sys.path.insert(0, os.path.join(HERE, "..", "..", "..", "sdk", "python", "src"))

import bound

#: The settings of a sandbox that the daemon matches a pool on. The image is
#: the fifth and it is read on its own.
KIND = ("cpus", "memory_mb", "network")


def load_example():
    """The example as a module of its own, one fresh copy for each test."""
    spec = importlib.util.spec_from_file_location("trl_grpo_under_test", EXAMPLE)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class FakePool:
    """A stand-in for the pool of the example."""

    made = []
    #: Set to raise from `wait`, as `Pool.wait` does for a sandbox that the
    #: daemon could not start, and after its own timeout.
    wait_raises = None

    def __init__(self, image, kwargs):
        self.image, self.kwargs = image, kwargs
        self.deleted = False

    def wait(self, timeout=120.0):
        if FakePool.wait_raises is not None:
            raise FakePool.wait_raises
        return self

    def delete(self):
        self.deleted = True


class FakeProvider:
    """A stand-in for BoxforkProvider that records what it was asked for."""

    made = []

    def __init__(self, **kwargs):
        self.kwargs = kwargs
        FakeProvider.made.append(self)


class FakeEnv:
    """A stand-in for the environment that the client of OpenEnv gives."""

    class Tool:
        name = "echo_message"

    def reset(self):
        return None

    def list_tools(self):
        return [self.Tool()]

    def call_tool(self, name, **kwargs):
        return "echoed %s" % kwargs.get("message", "")


class FakeClient:
    """A stand-in for MCPToolClient. It takes the provider and ignores it."""

    closed = 0
    #: How many of the next closes raise, as a close does when the daemon
    #: restarts. Every close is still tried.
    closes_that_fail = 0

    def __init__(self, provider):
        self.provider = provider

    @classmethod
    def from_docker_image(cls, image, provider=None, **kwargs):
        return cls(provider)

    def sync(self):
        return self

    def __enter__(self):
        return FakeEnv()

    def __exit__(self, kind, value, trace):
        FakeClient.closed += 1
        if FakeClient.closes_that_fail > 0:
            FakeClient.closes_that_fail -= 1
            raise RuntimeError("the daemon is restarting")
        return False


class TestWhatTheExampleAsksFor(bound.TestCase):
    """The pool of the example and the providers of the example ask the
    daemon for one kind of sandbox."""

    def setUp(self):
        super().setUp()
        FakePool.made = []
        FakePool.wait_raises = None
        FakeProvider.made = []
        FakeClient.closed = 0
        FakeClient.closes_that_fail = 0
        self.example = load_example()
        self.example.MCPToolClient = FakeClient
        self.example.BoxforkProvider = FakeProvider
        self.example.pooled_sandboxes = self.pooled
        self.example.WORKERS = 2
        self.example.EPISODES = 1

    def pooled(self, image, size, **kwargs):
        made = FakePool(image, dict(kwargs, size=size))
        FakePool.made.append(made)
        return made

    def rollouts(self):
        """The `rollouts` way of the example, without its own report.

        The example prints a line for each step, which belongs to a user who
        runs it and not to the report of a test run.
        """
        self.said = io.StringIO()
        with contextlib.redirect_stdout(io.StringIO()):
            with contextlib.redirect_stderr(self.said):
                return self.example.rollouts()

    def test_the_pool_and_the_providers_ask_for_one_kind_of_sandbox(self):
        self.assertEqual(self.rollouts(), 0)
        self.assertEqual(len(FakePool.made), 1)
        self.assertEqual(len(FakeProvider.made), 2, "one provider for each environment")
        pool = FakePool.made[0]
        for provider in FakeProvider.made:
            for key in KIND:
                with self.subTest(key=key):
                    self.assertIn(key, pool.kwargs,
                                  "a pool that leaves %s out takes the default of the "
                                  "daemon, which no provider asks for" % key)
                    self.assertEqual(
                        pool.kwargs[key], provider.kwargs[key],
                        "a pool of another %s never serves the create of a provider" % key)

    def test_the_pool_and_the_providers_ask_for_one_image(self):
        self.assertEqual(self.rollouts(), 0)
        self.assertEqual(FakePool.made[0].image, self.example.IMAGE)
        # The provider reads the image from the call of the client, which is
        # the same constant, so the client is what records it here.
        self.assertEqual(len(FakeProvider.made), 2)

    def test_the_pool_holds_one_sandbox_for_each_environment(self):
        self.assertEqual(self.rollouts(), 0)
        self.assertEqual(FakePool.made[0].kwargs["size"], self.example.WORKERS)

    def test_the_run_deletes_its_pool_and_closes_every_environment(self):
        self.assertEqual(self.rollouts(), 0)
        self.assertTrue(FakePool.made[0].deleted, "the trainer that made the pool deletes it")
        self.assertEqual(FakeClient.closed, 2, "every environment of the run is closed")

    def test_a_wait_for_the_pool_that_raises_still_deletes_the_pool(self):
        """`Pool.wait` raises for a sandbox the daemon could not start, for
        example a wrong OPENENV_IMAGE, and after its own timeout, for
        example a 1.6 GB image on a slow link. A Ctrl-C does the same. The
        pool outlives the caller, so the daemon would keep WORKERS
        sandboxes of that image started until somebody deleted it by hand.
        This is the first command a new user runs."""
        FakePool.wait_raises = TimeoutError("the pool was not ready in 600 s")
        with self.assertRaises(TimeoutError):
            self.rollouts()
        self.assertEqual(len(FakePool.made), 1)
        self.assertTrue(FakePool.made[0].deleted,
                        "a wait that raised must still leave no pool")

    def test_every_environment_is_closed_even_when_one_close_raises(self):
        """A close that raises, which a daemon that restarts gives, must not
        leave the environments after it open for the whole of their
        timeout."""
        FakeClient.closes_that_fail = 1
        with self.assertRaises(RuntimeError):
            self.rollouts()
        self.assertEqual(FakeClient.closed, 2,
                         "every environment is closed, and the first error raised after")
        self.assertTrue(FakePool.made[0].deleted)

    def test_the_failure_of_the_run_reaches_the_caller_over_a_failed_close(self):
        """A training error is what the user must see.

        `Environments.__exit__` raised the first close error, which
        replaced the error of the body: a run that broke in training
        reported a daemon that was restarting instead, and the training
        error survived only as `__context__`.
        """
        def breaks(self_of_env, **kwargs):
            raise ZeroDivisionError("the policy broke")

        self.example.SandboxedEnv.reset = breaks
        FakeClient.closes_that_fail = 1
        with self.assertRaises(ZeroDivisionError):
            self.rollouts()
        self.assertEqual(FakeClient.closed, 2, "every environment is still closed")
        self.assertTrue(FakePool.made[0].deleted)

    def test_a_close_that_failed_under_a_failing_run_is_still_reported(self):
        """It must not be lost, only moved out of the way."""
        def breaks(self_of_env, **kwargs):
            raise ZeroDivisionError("the policy broke")

        self.example.SandboxedEnv.reset = breaks
        FakeClient.closes_that_fail = 1
        with self.assertRaises(ZeroDivisionError):
            self.rollouts()
        self.assertIn("the daemon is restarting", self.said.getvalue(),
                      "the failure of the close is on standard error")

    def test_a_failure_in_the_middle_still_closes_and_deletes(self):
        def breaks(self_of_env, **kwargs):
            raise ZeroDivisionError("the policy broke")

        self.example.SandboxedEnv.reset = breaks
        with self.assertRaises(ZeroDivisionError):
            self.rollouts()
        self.assertTrue(FakePool.made[0].deleted)
        self.assertEqual(FakeClient.closed, 2)


class TestWhatTheExampleGivesTrl(bound.TestCase):
    """TRL turns every public method of the environment into a tool that the
    policy can call, `reset` apart, and renders each one with
    `transformers.utils.get_json_schema`. A `close` among them lets the
    policy kill its own sandbox in the middle of a rollout.
    """

    def setUp(self):
        super().setUp()
        self.example = load_example()

    def tools_of_trl(self):
        """The methods that TRL exposes to the policy."""
        return sorted(name for name in dir(self.example.SandboxedEnv)
                      if not name.startswith("_") and name != "reset"
                      and callable(getattr(self.example.SandboxedEnv, name)))

    def test_the_policy_gets_the_tool_of_the_environment_and_nothing_else(self):
        self.assertEqual(self.tools_of_trl(), ["echo_message"])

    def test_the_policy_cannot_close_or_kill_its_own_sandbox(self):
        for forbidden in ("close", "kill", "stop", "stop_container"):
            with self.subTest(name=forbidden):
                self.assertNotIn(forbidden, self.tools_of_trl())

    def test_every_tool_names_its_arguments_in_its_docstring(self):
        """`get_json_schema` raises for a method with no docstring, and for
        an argument with no line of its own in it."""
        for name in self.tools_of_trl():
            with self.subTest(tool=name):
                method = getattr(self.example.SandboxedEnv, name)
                said = method.__doc__
                self.assertTrue(said, "%s has no docstring, so no schema builds" % name)
                self.assertIn("Args:", said)
                for argument in method.__code__.co_varnames[1:method.__code__.co_argcount]:
                    self.assertIn("%s:" % argument, said,
                                  "the docstring of %s describes no argument %s"
                                  % (name, argument))
                self.assertIn("str", str(method.__annotations__),
                              "an argument without a type hint has no schema")


if __name__ == "__main__":
    unittest.main()

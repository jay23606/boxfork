#!/usr/bin/env python3
"""Train with TRL on an environment of OpenEnv in boxfork sandboxes.

TRL takes an `environment_factory`: a callable that gives one environment
for each rollout. The factory here builds a client of OpenEnv with
`BoxforkProvider`, so each environment of the training run is a sandbox
under the isolation of the daemon.

Two ways to run it:

    python3 trl_grpo.py rollouts      # no model, no GPU
    python3 trl_grpo.py train         # GRPO with TRL

`rollouts` starts the environments and runs episodes with a policy that
needs no model. It proves the whole path of the environment on a machine
with no GPU, and it is the first step of the training loop. `train` adds
GRPO of TRL. The published example of OpenEnv for TRL uses vLLM, which
needs a GPU; this one keeps `use_vllm=False`, so a small model on a CPU
runs the whole loop too, and that is slow.

`environment_factory` reached TRL in 0.29.0, and TRL raises an ImportError
for it on transformers older than 5.2.0. TRL calls the feature
experimental and warns that its API can change.

What each way needs:

    rollouts    the package boxfork-openenv
    train       boxfork-openenv, and: pip install "trl>=0.29"
                    "transformers>=5.2" torch datasets jmespath

boxfork-openenv is not on PyPI yet. The README of the package gives the
command that installs it from the repository.

Set BOXFORK_URL and BOXFORK_API_KEY for a daemon on another machine. A
daemon on this machine needs neither.
"""

from __future__ import annotations

import os
import sys
import time

from openenv.core.mcp_client import MCPToolClient

from boxfork_openenv import BoxforkProvider, pooled_sandboxes

#: The echo environment of OpenEnv. Its own client class adds nothing to
#: MCPToolClient, so this example uses MCPToolClient for any environment
#: that serves tools.
IMAGE = os.environ.get("OPENENV_IMAGE", "registry.hf.space/openenv-echo-env:latest")

#: The command that starts the server of the environment in the sandbox.
#: None lets the provider read `openenv.yaml`, which the published images
#: of OpenEnv carry. An image without that file needs the command.
CMD = os.environ.get("OPENENV_CMD") or None

#: The kind of sandbox that one environment runs in. A pool hands out a
#: waiting sandbox only for a create that asks for exactly this image,
#: these cores, this memory and this network setting, so the pool of
#: `rollouts` and every provider below read the same four values.
CPUS = float(os.environ.get("CPUS", "1"))
MEMORY_MB = int(os.environ.get("MEMORY_MB", "1024"))
NETWORK = True

#: The life of one sandbox in seconds. Four hours is the default of the
#: daemon, and a short run needs less.
TIMEOUT = int(os.environ.get("TIMEOUT", "1800"))

#: How many environments run at the same time in the `rollouts` way. One
#: sandbox for each. In the `train` way TRL sets the number.
WORKERS = int(os.environ.get("WORKERS", "4"))

#: Episodes of each environment in the `rollouts` way.
EPISODES = int(os.environ.get("EPISODES", "2"))

MODEL_ID = os.environ.get("MODEL_ID", "Qwen/Qwen2.5-0.5B-Instruct")

PROMPTS = [
    "Say hello to the environment.",
    "Ask the environment for the length of a word.",
    "Send a short message and read it back.",
    "Greet the environment in one word.",
]


class SandboxedEnv:
    """One environment of OpenEnv in a boxfork sandbox.

    TRL makes one of these for each rollout and never closes one. No
    release of TRL that takes `environment_factory` has a hook that closes
    an environment, and TRL 1.x keeps the instances in a pool and resets
    them for the next batch instead. So the run owns the close, which
    :class:`Environments` below does, and which kills the sandbox. A run
    that skipped it would leave `per_device_train_batch_size *
    steps_per_generation` sandboxes alive for TIMEOUT seconds each.

    TRL turns every public method of the instance into a tool that the
    policy can call, `reset` apart, and renders each one with
    `transformers.utils.get_json_schema`. That function needs a type hint
    on every argument and a docstring with a line for every argument, and
    it raises for a method with neither. The one tool here is `echo_message`,
    named after the tool of the environment that it passes the message to,
    so that the name the policy reads in `reset` is the name it can call.
    The close is `_close`, because a leading underscore keeps a method out
    of the tools: a policy must not be able to kill its own sandbox.

    From TRL 1.8.0 a `get_reward` method is not a tool either, and TRL
    takes what it returns as the reward of the rollout. An earlier TRL
    makes it a tool, so this class defines none and
    `reward_of_the_environment` below reads the `reward` field instead.
    """

    def __init__(self) -> None:
        self._client = MCPToolClient.from_docker_image(
            IMAGE,
            provider=BoxforkProvider(
                cmd=CMD,
                timeout=TIMEOUT,
                cpus=CPUS,
                memory_mb=MEMORY_MB,
                network=NETWORK,
                # The environment of a trainer often needs a token. It
                # reaches the server of the environment and nothing else.
                env_vars={k: v for k, v in os.environ.items()
                          if k in ("HF_TOKEN",) and v},
            ),
        ).sync()
        try:
            self.env = self._client.__enter__()
        except BaseException:
            self._close()
            raise
        self.reward = 0.0

    def reset(self, **kwargs) -> str:
        """Start an episode and tell the policy what the environment has.

        TRL calls this for each rollout with the fields of the row of the
        data set, and adds what it returns to the last message of the
        prompt. It is not a tool.
        """
        self.reward = 0.0
        self.env.reset()
        # Only the tools of this class reach the policy, and TRL puts their
        # schemas in the prompt. Naming a tool of the environment that this
        # class does not pass on, such as echo_with_length, would teach the
        # policy a name that TRL then refuses.
        return "\n\nCall the echo_message tool with a short message."

    def echo_message(self, message: str) -> str:
        """Send a message to the environment, which echoes it back.

        Args:
            message: The message for the environment to echo.

        Returns:
            The answer of the environment.
        """
        message = message.strip()[:120] or "hello"
        answer = self.env.call_tool("echo_message", message=message)
        self.reward = 1.0 if message in str(answer) else 0.0
        return str(answer)

    def _close(self) -> None:
        client = self._client
        self._client = None
        if client is not None:
            client.__exit__(None, None, None)


class Environments:
    """The factory that TRL calls, and the close that TRL has not.

    It keeps every environment it made, so that the end of the run closes
    every sandbox, and it works the same on a TRL that makes one
    environment for each rollout up front and on a TRL that pools them.
    """

    def __init__(self) -> None:
        self.made: list[SandboxedEnv] = []

    def __call__(self) -> SandboxedEnv:
        one = SandboxedEnv()
        self.made.append(one)
        return one

    def __enter__(self) -> "Environments":
        return self

    def __exit__(self, kind, value, trace) -> None:
        made = len(self.made)
        # Each close in its own try: one that raises, which a daemon that
        # restarts gives, must not leave the rest open for their TIMEOUT.
        failures = []
        while self.made:
            try:
                self.made.pop()._close()
            except Exception as e:
                failures.append(e)
        if made:
            print("closed %d environments" % made)
        for failure in failures:
            print("the close of an environment failed: %r" % failure, file=sys.stderr)
        if failures and kind is None:
            # The run itself ended well, so a close that did not is the only
            # thing there is to report.
            raise failures[0]
        # The body of the block raised, and that error is the one the caller
        # has to see: a run that broke in training must not report a daemon
        # that was restarting instead. The closes above said their piece on
        # standard error.
        return None


def rollouts() -> int:
    """Start the environments and run episodes, with no model and no GPU."""
    pool = pooled_sandboxes(IMAGE, WORKERS, cpus=CPUS, memory_mb=MEMORY_MB,
                            network=NETWORK)
    print("a pool of %d sandboxes of %s" % (WORKERS, IMAGE))
    steps = 0
    began = time.monotonic()
    try:
        # The wait is inside: it raises for a sandbox that the daemon could
        # not start, and after its own timeout, and a pool outlives its
        # caller. A pool that nobody deletes keeps WORKERS sandboxes of the
        # image started.
        pool.wait(timeout=600)
        with Environments() as environments:
            for n in range(WORKERS):
                started = time.monotonic()
                environments()
                print("environment %d started in %.2f s"
                      % (n + 1, time.monotonic() - started))
            for episode in range(EPISODES):
                for n, one in enumerate(environments.made):
                    print("episode %d of environment %d: %s"
                          % (episode + 1, n + 1, one.reset().strip()))
                    for prompt in PROMPTS:
                        answer = one.echo_message(prompt.split()[-1])
                        steps += 1
                        print("   step %-3d reward %.0f  %s"
                              % (steps, one.reward, answer))
    finally:
        pool.delete()
    seconds = time.monotonic() - began
    print("%d steps in %.1f s, %.1f steps each second" % (steps, seconds, steps / seconds))
    return 0


def reward_of_the_environment(environments, **kwargs):
    """The reward that each environment gave for its rollout.

    TRL calls this with the environments of one group, which
    `echo_message` set the reward on. The published example of OpenEnv for
    TRL has the same two lines.

    An echo gives 1 to every well formed call, so a group whose rollouts
    all call the tool has no spread of reward. GRPO then has no advantage,
    and the step moves no weight. That is this environment and not the
    path: a task to learn from needs a reward that varies.
    """
    return [float(one.reward) for one in environments]


def train() -> int:
    """GRPO of TRL on the environments. This one needs a GPU to be quick."""
    try:
        from datasets import Dataset
        from trl import GRPOConfig, GRPOTrainer
    except ImportError as e:
        print("the train way needs TRL: pip install \"trl>=0.29\" "
              "\"transformers>=5.2\" torch datasets jmespath (%s)" % e,
              file=sys.stderr)
        return 2

    # A prompt of a chat model is a list of messages, as the published
    # example of OpenEnv for TRL builds it.
    dataset = Dataset.from_dict(
        {"prompt": [[{"role": "user", "content": one}] for one in PROMPTS]})
    config = GRPOConfig(
        output_dir="outputs/openenv-grpo",
        # vLLM is quicker and needs a GPU. The published example of OpenEnv
        # for TRL sets use_vllm=True.
        use_vllm=False,
        # torch takes the Metal GPU of a Mac on its own, and the generation
        # of TRL then mixes devices and raises. USE_CPU=1 holds the whole
        # run on the CPU. A machine with CUDA needs none of this.
        use_cpu=os.environ.get("USE_CPU") == "1",
        # One environment for each rollout: TRL makes
        # per_device_train_batch_size * steps_per_generation of them.
        per_device_train_batch_size=2,
        num_generations=2,
        # One optimiser step, which is what a proof of the path needs.
        # MAX_STEPS=-1 trains for the epochs of the data set instead.
        max_steps=int(os.environ.get("MAX_STEPS", "1")),
        # Room for a tool call of a chat model, which is some 40 tokens.
        max_completion_length=64,
        # No reference model, so a run on a CPU holds one model and not two.
        beta=0.0,
        report_to="none",
    )
    # TRL closes no environment, thus the run closes every one of them,
    # whether the training ends or raises.
    with Environments() as environments:
        trainer = GRPOTrainer(
            model=MODEL_ID,
            reward_funcs=[reward_of_the_environment],
            train_dataset=dataset,
            args=config,
            environment_factory=environments,
        )
        trainer.train()
    return 0


def main(argv) -> int:
    what = argv[0] if argv else "rollouts"
    if what == "rollouts":
        return rollouts()
    if what == "train":
        return train()
    print(__doc__.strip(), file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

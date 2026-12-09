#!/usr/bin/env python3
"""Train with TRL on an environment of OpenEnv in boxfork sandboxes.

TRL takes an `environment_factory`: a callable that gives one environment
for each rollout worker. The factory here builds a client of OpenEnv with
`BoxforkProvider`, so each environment of the training run is a sandbox
under the isolation of the daemon.

Two ways to run it:

    python3 trl_grpo.py rollouts      # no model, no GPU
    python3 trl_grpo.py train         # GRPO with TRL; needs a GPU

`rollouts` starts the environments and runs episodes with a policy that
needs no model. It proves the whole path of the environment on a machine
with no GPU, and it is the first step of the training loop. `train` adds
GRPO of TRL. The published example of OpenEnv for TRL uses vLLM, which
needs a GPU; this one keeps `use_vllm=False` so that a small model on a CPU
also starts, and that is slow.

What each way needs:

    rollouts    pip install boxfork-openenv
    train       pip install boxfork-openenv "trl>=0.24" transformers torch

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

#: How many environments run at the same time. One sandbox for each.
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

    TRL makes one of these for each rollout worker, and closes it at the
    end of the run. The close kills the sandbox.
    """

    def __init__(self) -> None:
        self._client = MCPToolClient.from_docker_image(
            IMAGE,
            provider=BoxforkProvider(
                # Four hours is the default, and a short run needs less.
                timeout=1800,
                cpus=1,
                memory_mb=1024,
                # The environment of a trainer often needs a token. It
                # reaches the server of the environment and nothing else.
                env_vars={k: v for k, v in os.environ.items()
                          if k in ("HF_TOKEN",) and v},
            ),
        ).sync()
        self.env = self._client.__enter__()
        self.reward = 0.0

    def __enter__(self) -> "SandboxedEnv":
        return self

    def __exit__(self, kind, value, trace) -> None:
        self.close()

    def reset(self, **kwargs) -> str:
        self.reward = 0.0
        self.env.reset()
        names = sorted(tool.name for tool in self.env.list_tools())
        return "The environment gives these tools: " + ", ".join(names)

    def step(self, action: str) -> str:
        """One step: the action names a message, and the environment echoes
        it. The reward is 1 when the answer holds the message."""
        message = action.strip()[:120] or "hello"
        answer = self.env.call_tool("echo_message", message=message)
        self.reward = 1.0 if message in str(answer) else 0.0
        return str(answer)

    def close(self) -> None:
        client = self._client
        self._client = None
        if client is not None:
            client.__exit__(None, None, None)


def rollouts() -> int:
    """Start the environments and run episodes, with no model and no GPU."""
    pool = pooled_sandboxes(IMAGE, WORKERS)
    print("a pool of %d sandboxes of %s" % (WORKERS, IMAGE))
    pool.wait(timeout=600)
    made = []
    steps = 0
    began = time.monotonic()
    try:
        for n in range(WORKERS):
            started = time.monotonic()
            made.append(SandboxedEnv())
            print("environment %d started in %.2f s" % (n + 1, time.monotonic() - started))
        for episode in range(EPISODES):
            for n, one in enumerate(made):
                print("episode %d of environment %d: %s" % (episode + 1, n + 1, one.reset()))
                for prompt in PROMPTS:
                    answer = one.step(prompt.split()[-1])
                    steps += 1
                    print("   step %-3d reward %.0f  %s" % (steps, one.reward, answer))
    finally:
        for one in made:
            one.close()
        pool.delete()
    seconds = time.monotonic() - began
    print("%d steps in %.1f s, %.1f steps each second" % (steps, seconds, steps / seconds))
    return 0


def reward_of_the_environment(environments, **kwargs):
    """The reward that each environment gave for its rollout.

    TRL calls this with the environments of one group, which `step` set the
    reward on. The published example of OpenEnv for TRL has the same two
    lines.
    """
    return [float(one.reward) for one in environments]


def train() -> int:
    """GRPO of TRL on the environments. This one needs a GPU to be quick."""
    try:
        from datasets import Dataset
        from trl import GRPOConfig, GRPOTrainer
    except ImportError as e:
        print("the train way needs TRL: pip install \"trl>=0.24\" transformers torch "
              "datasets (%s)" % e, file=sys.stderr)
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
        num_train_epochs=1,
        per_device_train_batch_size=1,
        num_generations=2,
        generation_batch_size=2,
        max_completion_length=32,
        report_to="none",
    )
    trainer = GRPOTrainer(
        model=MODEL_ID,
        reward_funcs=[reward_of_the_environment],
        train_dataset=dataset,
        args=config,
        environment_factory=SandboxedEnv,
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

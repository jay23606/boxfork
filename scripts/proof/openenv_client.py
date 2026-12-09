#!/usr/bin/env python3
"""The checks of openenv.sh that need the client of OpenEnv.

openenv.sh runs one check for each call and reads the lines of `key=value`
that the check prints. A failure prints the reason on standard error and the
status is not zero.

    python3 openenv_client.py one <image>
    python3 openenv_client.py one_async <image>
    python3 openenv_client.py create <image> <count> [pool]
    python3 openenv_client.py many <image> <count> <episodes> [pool]
    python3 openenv_client.py pool_kinds <image>
    python3 openenv_client.py example <image> <workers> <episodes>

`one` starts one environment through BoxforkProvider, runs `reset` and
several steps with the client of OpenEnv, and reads the kernel and the
environment of the server in the sandbox. `one_async` does the same with the
asynchronous client. `create` times the create of the sandbox alone, which
is the part that a pool removes. `many` starts `count` environments at the
same time, each for `episodes` episodes, and gives the time to start one and
the steps each second. The word `pool` keeps that many sandboxes of the
image started first.

$ENV_CLIENT is a directory that holds the `client.py` of the environment,
such as a clone of the Space openenv/echo_env. Without it the check uses
`MCPToolClient` of OpenEnv, which is the class that the client of the echo
environment is.
"""

import asyncio
import concurrent.futures
import os
import statistics
import sys
import threading
import time
import traceback

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
# The SDK and the provider of this checkout, and not an installed copy.
sys.path.insert(0, os.path.join(ROOT, "integrations", "openenv", "src"))
sys.path.insert(0, os.path.join(ROOT, "sdk", "python", "src"))

import boxfork
import boxfork_openenv as bo
from boxfork_openenv import BoxforkProvider, pooled_sandboxes

#: The message that each step sends, and that the environment echoes.
MESSAGES = ["hello", "a second message", "and a third"]


def say(key, value):
    print("%s=%s" % (key, value), flush=True)


def env_client():
    """The client class of the environment.

    The client of the echo environment of OpenEnv is `MCPToolClient` with
    nothing added, so the fallback runs the same code.
    """
    directory = os.environ.get("ENV_CLIENT", "")
    if directory:
        sys.path.insert(0, directory)
        import client

        for name in dir(client):
            value = getattr(client, name)
            if isinstance(value, type) and name.endswith("Env"):
                return value
        raise RuntimeError("%s/client.py holds no class whose name ends in Env" % directory)
    from openenv.core.mcp_client import MCPToolClient

    return MCPToolClient


def provider_of(image, **options):
    return BoxforkProvider(image=image, **options)


def start(image, client_class, **options):
    """One environment, started and connected. Gives the client, the
    provider and the seconds that the start took."""
    provider = provider_of(image, **options)
    began = time.monotonic()
    env = client_class.from_docker_image(image, provider=provider).sync()
    return env, provider, time.monotonic() - began


def episode(env, client_class):
    """One episode: a reset and a step for each message. Gives the number of
    steps, and raises when an answer is wrong."""
    env.reset()
    for message in MESSAGES:
        answer = env.call_tool("echo_message", message=message)
        text = answer if isinstance(answer, str) else str(answer)
        if message not in text:
            raise RuntimeError("echo_message gave %r for %r" % (answer, message))
    return len(MESSAGES)


def check_one(image):
    """One environment: the client of OpenEnv, the kernel of the sandbox and
    the place of the environment variables."""
    client_class = env_client()
    say("client_class", client_class.__name__)
    token = "a-token-of-the-trainer"
    env, provider, took = start(image, client_class,
                                env_vars={"OPENENV_PROOF_TOKEN": token},
                                metadata={"openenv.proof": "one"})
    try:
        say("start_seconds", "%.2f" % took)
        say("base_url", provider.base_url)
        say("sandbox", provider.sandbox_id)
        say("isolation", provider.sandbox.info.isolation)

        tools = sorted(tool.name for tool in env.list_tools())
        say("tools", ",".join(tools))

        began = time.monotonic()
        steps = episode(env, client_class)
        say("steps", steps)
        say("episode_seconds", "%.2f" % (time.monotonic() - began))

        # A second episode on the same environment.
        steps += episode(env, client_class)
        say("steps_of_two_episodes", steps)

        answer = env.call_tool("echo_with_length", message="Test")
        say("echo_with_length", str(answer).replace("\n", " ")[:80])

        # The kernel of the sandbox. gVisor gives its own.
        say("kernel", provider.sandbox.run("uname -r").stdout.strip())

        # Where the server listens, read inside the sandbox. /proc/net/tcp
        # gives the address as hex, little-endian: 0100007F is 127.0.0.1 and
        # 00000000 is every address. State 0A is a socket that listens.
        say("listen_address", provider.sandbox.run(
            "awk 'NR > 1 && $4 == \"0A\" { split($2, a, \":\"); "
            "if (a[2] == \"%04X\") print a[1] }' /proc/net/tcp"
            % bo.DEFAULT_PORT).stdout.strip() or "none")

        # The server has the variable of the caller, and the sandbox itself
        # does not: the create of the sandbox carried none of them.
        seen = provider.sandbox.run(
            "tr '\\0' '\\n' < /proc/$(cat %s)/environ | grep -c OPENENV_PROOF_TOKEN=%s"
            % (bo.pid_path(provider.sandbox_id), token))
        say("token_in_the_server", seen.stdout.strip())
        shell = provider.sandbox.run("echo [$OPENENV_PROOF_TOKEN]")
        say("token_in_the_sandbox", shell.stdout.strip())
        say("state_route", str(env.state() is not None))
    finally:
        env.close()
    say("sandbox_after_close", "")
    return 0


def check_one_async(image):
    """The same environment through the asynchronous client of OpenEnv.

    OpenEnv starts a container with plain blocking code in both cases, so
    one provider serves both clients. The forward of the provider is the
    forward of the sync client of boxfork, and its local listener takes a
    connection of `asyncio` as it takes any other connection.
    """
    client_class = env_client()

    async def go():
        provider = provider_of(image, metadata={"openenv.proof": "async"})
        began = time.monotonic()
        env = await client_class.from_docker_image(image, provider=provider)
        say("async_start_seconds", "%.2f" % (time.monotonic() - began))
        say("async_base_url", provider.base_url)
        try:
            await env.reset()
            steps = 0
            for message in MESSAGES:
                answer = await env.call_tool("echo_message", message=message)
                if message not in str(answer):
                    raise RuntimeError("echo_message gave %r for %r" % (answer, message))
                steps += 1
            say("async_steps", steps)
            say("async_kernel", provider.sandbox.run("uname -r").stdout.strip())
        finally:
            await env.close()

    asyncio.run(go())
    say("async_closed", "")
    return 0


def check_create(image, count, with_pool):
    """The time to create the sandbox alone, with a pool and without one.

    A pool removes the start of the container from a create, and nothing
    else. The start of an environment of OpenEnv also starts its server,
    which imports its packages, and a pool does not make that quicker. This
    check gives the part that a pool does remove.
    """
    pool = None
    if with_pool:
        began = time.monotonic()
        pool = pooled_sandboxes(image, count).wait(timeout=900)
        say("pool_ready_seconds", "%.1f" % (time.monotonic() - began))
        say("pool_ready", pool.ready)
        say("pool_size", pool.size)

    def one():
        began = time.monotonic()
        sandbox = boxfork.Sandbox.create(image, timeout=600)
        took = time.monotonic() - began
        sandbox.kill()
        return took

    took = []
    failures = []
    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=count) as threads:
            for done in concurrent.futures.as_completed([threads.submit(one) for _ in range(count)]):
                try:
                    took.append(done.result())
                except Exception as e:
                    failures.append("%s: %s" % (type(e).__name__, e))
    finally:
        if pool is not None:
            pool.delete()
    say("created", len(took))
    say("failed", len(failures))
    for reason in failures[:3]:
        print("      a failure: %s" % reason, file=sys.stderr)
    if took:
        say("create_seconds_median", "%.2f" % statistics.median(took))
        say("create_seconds_max", "%.2f" % max(took))
    return 0 if not failures else 1


def check_pool_kinds(image):
    """A pool serves a create of its own kind, and no create of another.

    The daemon matches a pool on the image, the cores, the memory and the
    network setting exactly, so a pool of one kind and providers of another
    make the trainer run twice the sandboxes it needs. The kind here is the
    one that the example of TRL asks for, read from the example itself.
    """
    module = example_module()
    kind = {"cpus": module.CPUS, "memory_mb": module.MEMORY_MB, "network": module.NETWORK}
    say("kind", ",".join("%s=%s" % (key, kind[key]) for key in sorted(kind)))
    pool = pooled_sandboxes(image, 2, **kind).wait(timeout=900)
    say("pool_ready", pool.ready)
    try:
        say("least_ready_for_the_kind_of_the_pool",
            least_ready(pool, lambda: boxfork.Sandbox.create(image, timeout=600, **kind)))
        pool.wait(timeout=900)
        say("pool_ready_again", pool.refresh().ready)
        other = dict(kind, cpus=kind["cpus"] + 1)
        say("least_ready_for_another_kind",
            least_ready(pool, lambda: boxfork.Sandbox.create(image, timeout=600, **other)))
    finally:
        pool.delete()
    return 0


def least_ready(pool, create):
    """The fewest sandboxes the pool held ready while `create` ran.

    A pool that served a create starts a replacement at once, so the dip
    lasts only as long as that replacement takes: seconds on a container
    engine, milliseconds on the engine in memory of the test server. A
    thread reads the pool for the whole of the create, and the lowest
    reading it took is the answer.
    """
    least, stop = [pool.size], threading.Event()

    def watch():
        while not stop.is_set():
            least[0] = min(least[0], pool.refresh().ready)

    eye = threading.Thread(target=watch)
    eye.start()
    try:
        create().kill()
    finally:
        stop.set()
        eye.join()
    return least[0]


def example_module():
    """The example of TRL, as a module."""
    import importlib.util

    path = os.path.join(ROOT, "integrations", "openenv", "examples", "trl_grpo.py")
    spec = importlib.util.spec_from_file_location("trl_grpo_of_the_proof", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def check_example(image, workers, episodes):
    """The rollouts way of the example of TRL, on this engine.

    The example is what a user runs first, so the proof runs it unchanged,
    with its own pool serving its own providers.
    """
    module = example_module()
    module.IMAGE = image
    module.WORKERS = int(workers)
    module.EPISODES = int(episodes)
    began = time.monotonic()
    code = module.rollouts()
    say("example_exit", code)
    say("example_seconds", "%.1f" % (time.monotonic() - began))
    say("example_environments", module.WORKERS)
    return code


def one_environment(image, client_class, episodes, options):
    """The work of one environment of the check `many`.

    It gives the seconds that the start took, the steps, and the moment that
    the episodes began and ended. The steps each second must come from the
    span of the episodes, and not from the whole run: the start of 64
    environments takes much longer than the steps do.
    """
    env, provider, took = start(image, client_class, **options)
    try:
        steps = 0
        began = time.monotonic()
        for _ in range(episodes):
            steps += episode(env, client_class)
        return took, steps, began, time.monotonic()
    finally:
        env.close()


def check_many(image, count, episodes, with_pool):
    """Many environments at the same time, each for a few episodes."""
    client_class = env_client()
    pool = None
    if with_pool:
        began = time.monotonic()
        pool = pooled_sandboxes(image, count).wait(timeout=900)
        say("pool_ready_seconds", "%.1f" % (time.monotonic() - began))
        say("pool_ready", pool.ready)
    options = {"metadata": {"openenv.proof": "many"}}
    starts, windows, failures = [], [], []
    began = time.monotonic()
    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=count) as pool_of_threads:
            running = [pool_of_threads.submit(one_environment, image, client_class, episodes, options)
                       for _ in range(count)]
            for done in concurrent.futures.as_completed(running):
                try:
                    took, steps, from_when, to_when = done.result()
                    starts.append(took)
                    windows.append((steps, from_when, to_when))
                except Exception as e:
                    failures.append("%s: %s" % (type(e).__name__, e))
        wall = time.monotonic() - began
    finally:
        if pool is not None:
            pool.delete()

    say("environments", count)
    say("ready", len(starts))
    say("failed", len(failures))
    for reason in failures[:3]:
        print("      a failure: %s" % reason, file=sys.stderr)
    if starts:
        say("start_seconds_median", "%.2f" % statistics.median(starts))
        say("start_seconds_max", "%.2f" % max(starts))
    steps = sum(s for s, _, _ in windows)
    say("steps", steps)
    say("wall_seconds", "%.1f" % wall)
    if windows:
        # The span in which the episodes ran. The start of the environments
        # is a different number, and it is above.
        span = max(to_when for _, _, to_when in windows) - min(f for _, f, _ in windows)
        say("steps_seconds", "%.1f" % span)
        say("steps_each_second", "%.1f" % (steps / span) if span > 0 else "0")
        say("steps_each_second_with_the_start", "%.1f" % (steps / wall) if wall > 0 else "0")
    return 0 if not failures else 1


def main(argv):
    if not argv:
        print(__doc__.strip(), file=sys.stderr)
        return 2
    what, rest = argv[0], argv[1:]
    try:
        if what == "one":
            return check_one(rest[0])
        if what == "one_async":
            return check_one_async(rest[0])
        if what == "create":
            return check_create(rest[0], int(rest[1]), len(rest) > 2 and rest[2] == "pool")
        if what == "many":
            return check_many(rest[0], int(rest[1]), int(rest[2]),
                              len(rest) > 3 and rest[3] == "pool")
        if what == "pool_kinds":
            return check_pool_kinds(rest[0])
        if what == "example":
            return check_example(rest[0], rest[1], rest[2])
        print("no check named %r" % what, file=sys.stderr)
        return 2
    except Exception:
        traceback.print_exc(limit=6, file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

"""Many environments of OpenEnv in sandboxes of the process isolation mode,
and a restart of the daemon in the middle of their work.

openenv-process.sh runs this beside a daemon of that mode, in a container
that shares the daemon's loopback. It starts `count` environments at the
same time with BoxforkProvider, each on a port of its own sandbox's range,
runs `episodes` episodes in each, then writes the file `restart-now` in
$SHARED and waits for the file `restarted`, which the shell writes once it
has killed the daemon and started it again. Then each environment runs its
episodes again. It prints lines of `key=value` for the shell to check; a
failure prints the reason on standard error and the status is not zero.

    python3 openenv_process.py <count> <episodes>

The image of the echo environment keeps its programs in a virtual
environment of Python. A sandbox of this mode gets the daemon's own list of
variables, not the image's, so the path to them is given to the server
here, as OPENENV_PATH and OPENENV_PYTHONPATH.
"""

import concurrent.futures
import os
import statistics
import sys
import time
import traceback

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import openenv_client as oc

IMAGE = "process:local"
SHARED = os.environ.get("SHARED", "/shared")


def say(key, value):
    print("%s=%s" % (key, value), flush=True)


def options():
    env = {}
    for name in ("PATH", "PYTHONPATH"):
        value = os.environ.get("OPENENV_" + name)
        if value:
            env[name] = value
    return {"env_vars": env} if env else {}


def start_one(client_class):
    env, provider, took = oc.start(IMAGE, client_class, **options())
    found = provider._sandbox.run('printf "%s %s" "$BOXFORK_PORT_MIN" "$BOXFORK_PORT_MAX"').stdout.split()
    return env, provider, took, found


def episodes_of(env, client_class, count):
    steps = 0
    began = time.monotonic()
    for _ in range(count):
        steps += oc.episode(env, client_class)
    return steps, began, time.monotonic()


def again(env, provider, client_class, count):
    """The episodes after the restart: with the client the environment had,
    or, where its connection died with the daemon, with a new client on the
    same local address. Gives how it went and the steps."""
    try:
        steps, _, _ = episodes_of(env, client_class, count)
        return "same-client", steps, env
    except Exception as first:
        fresh = client_class(base_url=provider._base_url).sync()
        try:
            steps, _, _ = episodes_of(fresh, client_class, count)
        except Exception as second:
            raise RuntimeError("after the restart: %r, and with a new client: %r" % (first, second))
        try:
            env.close()
        except Exception:
            # The old client's connection died with the daemon; closing it
            # can only say so, and the sandbox is closed with the new one.
            print("      closing the old client after the restart failed", file=sys.stderr)
        return "new-client", steps, fresh


def main(argv):
    count, episodes = int(argv[0]), int(argv[1])
    client_class = oc.env_client()
    began = time.monotonic()
    with concurrent.futures.ThreadPoolExecutor(max_workers=count) as pool:
        started = list(pool.map(lambda _: start_one(client_class), range(count)))
    say("environments", len(started))
    say("start_seconds_all", "%.1f" % (time.monotonic() - began))
    starts = [took for _, _, took, _ in started]
    say("start_seconds_median", "%.2f" % statistics.median(starts))
    say("start_seconds_max", "%.2f" % max(starts))
    ranges = {tuple(found) for _, _, _, found in started}
    ports = {int(p._base_url.rsplit(":", 1)[1]) for _, p, _, _ in started}
    say("ranges_of_their_own", len(ranges))
    say("local_ports", len(ports))
    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=count) as pool:
            runs = list(pool.map(lambda s: episodes_of(s[0], client_class, episodes), started))
        steps = sum(n for n, _, _ in runs)
        span = max(e for _, _, e in runs) - min(b for _, b, _ in runs)
        say("steps_before", steps)
        say("steps_each_second", "%.1f" % (steps / span if span > 0 else 0))

        open(os.path.join(SHARED, "restart-now"), "w").close()
        waited = time.monotonic()
        while not os.path.exists(os.path.join(SHARED, "restarted")):
            if time.monotonic() - waited > 300:
                raise RuntimeError("the daemon was not restarted within 300 seconds")
            time.sleep(0.1)
        say("restart_seconds", "%.1f" % (time.monotonic() - waited))

        with concurrent.futures.ThreadPoolExecutor(max_workers=count) as pool:
            after = list(pool.map(lambda s: again(s[0], s[1], client_class, episodes), started))
        say("steps_after", sum(n for _, n, _ in after))
        say("same_client_after", sum(1 for how, _, _ in after if how == "same-client"))
        say("new_client_after", sum(1 for how, _, _ in after if how == "new-client"))
        started = [(env, p, t, f) for (_, p, t, f), (_, _, env) in zip(started, after)]
    finally:
        for env, _, _, _ in started:
            try:
                env.close()
            except Exception as e:
                print("      a close failed: %r" % e, file=sys.stderr)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except Exception:
        traceback.print_exc(limit=8, file=sys.stderr)
        sys.exit(1)

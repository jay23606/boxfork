"""A small command line on the Python SDK, for proof scripts in shell.

Each command does one thing through the SDK in sdk/python, as it is, and
prints the result. BOXFORK_URL and BOXFORK_API_KEY name the API. An error of
the SDK is one line on stderr, its class and its code, and the exit code 1.

    python3 -I scripts/proof/sdk_cli.py create [--no-network] [--snapshot SNAP] [--cpus N] [--gpu N] [--suspend-after S] [--placement K=V]... [--time]
                                                             prints the id; with --time, also the seconds it took
    python3 -I scripts/proof/sdk_cli.py list                     prints the ids of the sandboxes, one a line
    python3 -I scripts/proof/sdk_cli.py state ID                 prints its state, such as running or suspended
    python3 -I scripts/proof/sdk_cli.py run ID ARG...            prints stdout; exits with the command's code
    python3 -I scripts/proof/sdk_cli.py write ID PATH TEXT
    python3 -I scripts/proof/sdk_cli.py read ID PATH             prints the file
    python3 -I scripts/proof/sdk_cli.py kill ID
    python3 -I scripts/proof/sdk_cli.py info                     prints the host's info as JSON
    python3 -I scripts/proof/sdk_cli.py snapshot ID              prints the snapshot's id and the seconds it took
    python3 -I scripts/proof/sdk_cli.py fork ID COUNT            prints the copies' ids, one a line, then the seconds
    python3 -I scripts/proof/sdk_cli.py snapshots                prints the ids of the snapshots
    python3 -I scripts/proof/sdk_cli.py delete-snapshot SNAP
    python3 -I scripts/proof/sdk_cli.py pool-create SIZE [--snapshot SNAP] [--cpus N]
                                                             prints the pool's id
    python3 -I scripts/proof/sdk_cli.py pool-wait POOL SECONDS   waits until it is full; prints the seconds
    python3 -I scripts/proof/sdk_cli.py pool POOL                prints the pool's ready, size and last error as JSON
    python3 -I scripts/proof/sdk_cli.py pool-delete POOL
"""

import json
import os
import sys
import time


def option(args, name, default=None):
    """The value after --name in args, or default."""
    if name in args:
        i = args.index(name)
        if i + 1 < len(args):
            return args[i + 1]
    return default


def options(args, name):
    """Each value after --name in args."""
    return [args[i + 1] for i, a in enumerate(args[:-1]) if a == name]


def main(argv):
    if not argv:
        print(__doc__, file=sys.stderr)
        return 2
    # The SDK of this checkout, not one that is installed.
    sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "sdk", "python", "src"))
    from boxfork import Pool, Sandbox, Snapshot, host_info

    cmd, args = argv[0], argv[1:]
    if cmd == "where" and not args:
        # The directory of the SDK that this script runs, so that a proof can
        # see that it ran the SDK of this checkout and not one installed.
        import boxfork
        print(os.path.dirname(os.path.realpath(boxfork.__file__)))
        return 0
    if cmd == "create":
        cpus = option(args, "--cpus")
        suspend = option(args, "--suspend-after")
        start = time.monotonic()
        placement = dict(p.split("=", 1) for p in options(args, "--placement"))
        gpus = option(args, "--gpu")
        sbx = Sandbox.create(network="--no-network" not in args, snapshot=option(args, "--snapshot"),
                             cpus=float(cpus) if cpus else None, gpu=int(gpus) if gpus else 0, timeout=600,
                             suspend_after=float(suspend) if suspend else None, placement=placement or None)
        took = time.monotonic() - start
        print(sbx.id + (" %.3f" % took if "--time" in args else ""))
        return 0
    if cmd == "list" and not args:
        for sbx in Sandbox.list():
            print(sbx.id)
        return 0
    if cmd == "run" and len(args) >= 2:
        result = Sandbox.connect(args[0]).run(args[1:], timeout=60)
        sys.stdout.write(result.stdout)
        sys.stderr.write(result.stderr)
        return result.exit_code
    if cmd == "write" and len(args) == 3:
        Sandbox.connect(args[0]).files.write(args[1], args[2])
        return 0
    if cmd == "read" and len(args) == 2:
        sys.stdout.write(Sandbox.connect(args[0]).files.read(args[1]))
        return 0
    if cmd == "kill" and len(args) == 1:
        print("killed" if Sandbox.connect(args[0]).kill() else "not killed")
        return 0
    if cmd == "info" and not args:
        print(json.dumps(host_info(), sort_keys=True))
        return 0
    if cmd == "state" and len(args) == 1:
        print(Sandbox.connect(args[0]).info.state)
        return 0
    if cmd == "snapshot" and len(args) == 1:
        sbx = Sandbox.connect(args[0])
        start = time.monotonic()
        snap = sbx.snapshot()
        print("%s %.3f" % (snap.id, time.monotonic() - start))
        return 0
    if cmd == "fork" and len(args) == 2:
        sbx = Sandbox.connect(args[0])
        start = time.monotonic()
        copies = sbx.fork(int(args[1]), timeout=600)
        took = time.monotonic() - start
        for c in copies:
            print(c.id)
        print("%.3f" % took)
        return 0
    if cmd == "snapshots" and not args:
        for s in Snapshot.list():
            print(s.id)
        return 0
    if cmd == "delete-snapshot" and len(args) == 1:
        for s in Snapshot.list():
            if s.id == args[0]:
                s.delete()
                return 0
        print("no snapshot " + args[0], file=sys.stderr)
        return 1
    if cmd == "pool-create" and len(args) >= 1:
        cpus = option(args, "--cpus")
        pool = Pool.create(size=int(args[0]), snapshot=option(args, "--snapshot"), cpus=float(cpus) if cpus else None)
        print(pool.id)
        return 0
    if cmd in ("pool", "pool-wait", "pool-delete") and len(args) >= 1:
        pools = [p for p in Pool.list() if p.id == args[0]]
        if not pools:
            print("no pool " + args[0], file=sys.stderr)
            return 1
        pool = pools[0]
        if cmd == "pool-delete":
            pool.delete()
            return 0
        if cmd == "pool-wait":
            start = time.monotonic()
            pool.wait(timeout=float(args[1]) if len(args) > 1 else 300)
            print("%.3f" % (time.monotonic() - start))
            return 0
        print(json.dumps({"ready": pool.ready, "size": pool.size, "last_error": pool.last_error}, sort_keys=True))
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except Exception as e:
        if not type(e).__module__.startswith("boxfork"):
            raise
        # An error of the SDK is one line, with the API's code: what a proof
        # checks.
        code = getattr(e, "code", "")
        print("%s%s: %s" % (type(e).__name__, " " + code if code else "", e), file=sys.stderr)
        sys.exit(1)

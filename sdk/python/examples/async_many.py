"""Run 100 sandboxes at the same time from one thread, with the async client.

Each sandbox is created, runs a command, gets a file written and read back,
and is killed. The program prints the wall time and how long each step took.

    python3 async_many.py                 # 100 sandboxes, async, one thread
    python3 async_many.py -n 200
    python3 async_many.py --sync          # the same work with the sync client, one thread per sandbox

The daemon's address and key come from BOXFORK_URL and BOXFORK_API_KEY, or
from the key file of a daemon on this machine.
"""

import argparse
import asyncio
import statistics
import sys
import time
from concurrent.futures import ThreadPoolExecutor

from boxfork import AsyncSandbox, Sandbox

STEPS = ("create", "run", "write", "read", "kill")


async def one_async(i, image, times):
    began = time.monotonic()
    sbx = await AsyncSandbox.create(image, timeout=600, metadata={"example": "async_many"})
    times["create"].append(time.monotonic() - began)
    try:
        t = time.monotonic()
        out = (await sbx.run(f"echo sandbox {i}", check=True)).stdout
        times["run"].append(time.monotonic() - t)
        t = time.monotonic()
        await sbx.files.write("/tmp/note.txt", f"note {i}")
        times["write"].append(time.monotonic() - t)
        t = time.monotonic()
        note = await sbx.files.read("/tmp/note.txt")
        times["read"].append(time.monotonic() - t)
    finally:
        t = time.monotonic()
        await sbx.kill()
        times["kill"].append(time.monotonic() - t)
    assert out == f"sandbox {i}\n" and note == f"note {i}", (out, note)


def one_sync(i, image, times):
    began = time.monotonic()
    sbx = Sandbox.create(image, timeout=600, metadata={"example": "async_many"})
    times["create"].append(time.monotonic() - began)
    try:
        t = time.monotonic()
        out = sbx.run(f"echo sandbox {i}", check=True).stdout
        times["run"].append(time.monotonic() - t)
        t = time.monotonic()
        sbx.files.write("/tmp/note.txt", f"note {i}")
        times["write"].append(time.monotonic() - t)
        t = time.monotonic()
        note = sbx.files.read("/tmp/note.txt")
        times["read"].append(time.monotonic() - t)
    finally:
        t = time.monotonic()
        sbx.kill()
        times["kill"].append(time.monotonic() - t)
    assert out == f"sandbox {i}\n" and note == f"note {i}", (out, note)


def main():
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("-n", type=int, default=100, help="how many sandboxes (100)")
    p.add_argument("--image", default=None, help="the image; left out, the daemon's default")
    p.add_argument("--sync", action="store_true", help="use the sync client, one thread per sandbox")
    args = p.parse_args()

    times = {step: [] for step in STEPS}
    cpu, began = time.process_time(), time.monotonic()
    if args.sync:
        with ThreadPoolExecutor(max_workers=args.n) as pool:
            futures = [pool.submit(one_sync, i, args.image, times) for i in range(args.n)]
            errors = [f.exception() for f in futures]
    else:
        async def run_all():
            # return_exceptions: one sandbox that fails does not stop the others.
            return await asyncio.gather(*(one_async(i, args.image, times) for i in range(args.n)),
                                        return_exceptions=True)
        errors = asyncio.run(run_all())
    wall = time.monotonic() - began
    errors = [e for e in errors if e is not None]

    kind = "sync client, %d threads" % args.n if args.sync else "async client, one thread"
    print(f"{args.n} sandboxes, {kind}: {wall:.2f} s wall, {time.process_time() - cpu:.2f} s CPU of this process")
    print(f"{'step':8} {'p50 s':>7} {'p95 s':>7} {'max s':>7}")
    for step in STEPS:
        values = sorted(times[step])
        p95 = values[min(len(values) - 1, int(len(values) * 0.95))] if values else 0
        if values:
            print(f"{step:8} {statistics.median(values):7.2f} {p95:7.2f} {values[-1]:7.2f}")
    if errors:
        print(f"{len(errors)} of {args.n} failed; the first: {errors[0]!r}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())

"""Ending the server that a test started in a sandbox.

A sandbox of the test server is a process of this machine, so the kill of a
sandbox does not reach the server that the provider started in it. A
container engine ends that server with the container; here each test ends
its own, or a real server of OpenEnv at some 190 MB stays for the rest of
the day.

**The pid comes from the provider's own file.** `start_server` writes it
with `echo $! > …` in the foreground of its start script, so the file is
there as soon as `start_container` has returned.

An earlier version of these tests wrote a file of their own instead, from
inside the background job that runs the server, and that write could land
after the test had looked for the file. The test then left the server
running, and the temporary directory it removed took the late write as
`OSError: [Errno 66] Directory not empty`. Ten rounds of two suites side by
side caught it once, with the stray server and the leftover directory both
still there afterwards.
"""

import os
import pathlib
import signal
import time

#: Seconds to wait for a process to go after a `SIGKILL`.
WITHIN = 10.0


def end(pid, within=WITHIN):
    """End a process and wait for it. Gives a reason, or None when it went."""
    try:
        os.kill(pid, signal.SIGKILL)
    except ProcessLookupError:
        return None
    deadline = time.monotonic() + within
    while time.monotonic() < deadline:
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return None
        time.sleep(0.02)
    return "the server of the environment, process %d, stayed after a SIGKILL" % pid


def forget(sandbox_id):
    """Take away the files that the provider wrote for that sandbox.

    A sandbox of the test server writes them in the `/tmp` of this machine,
    and nothing else removes them: 3312 of them had gathered there before
    this existed.
    """
    import boxfork_openenv as bo

    for path in (bo.pid_path(sandbox_id), bo.log_path(sandbox_id)):
        # A start that never reached the server wrote neither file, and
        # `missing_ok` says so without hiding a failure that matters, such
        # as a path that cannot be written.
        pathlib.Path(path).unlink(missing_ok=True)


def end_the_server_of(pid_path, within=WITHIN):
    """End the server whose pid the provider wrote at `pid_path`.

    A path with no file is a start that never reached the server, which is
    not a thing to wait for.
    """
    if not os.path.exists(pid_path):
        return None
    with open(pid_path) as said:
        text = said.read().strip()
    return end(int(text), within) if text else None

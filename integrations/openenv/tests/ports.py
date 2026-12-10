"""Ports for the tests, which the kernel does not hand to another program.

`bind(("127.0.0.1", 0))` asks the kernel for an ephemeral port, reads it, and
lets it go again. The server in the sandbox binds that port a moment later,
and in that moment the kernel can give the same port to any other program
that asks for one: this suite starts some forty servers, and two runs of it
on one machine ask at the same time. A test then fails for a reason that has
nothing to do with the provider, and the message says that a server never
became ready.

So these ports come from below the ephemeral range, where the kernel assigns
nothing of its own accord. Only a program that asks for that exact port can
take one. The search starts at a place that this process alone owns, so a
second copy of the suite looks somewhere else.

The ephemeral range starts at 32768 on Linux and at 49152 on macOS, which
:data:`LAST` stays below.
"""

import os
import socket
import threading

#: The lowest port the tests take. Above the ports that need a privilege, and
#: clear of the ranges that common programs of a developer's machine use.
FIRST = 20000

#: The highest port the tests take, below the ephemeral range of Linux.
LAST = 32767

SPAN = LAST - FIRST + 1

_lock = threading.Lock()

#: Where this process starts looking. The id of the process spreads two runs
#: of the suite apart, so they do not walk the same ports in the same order.
_next = (os.getpid() * 1009) % SPAN


def is_free(port):
    """Whether this machine has nothing on that port.

    The socket asks for no `SO_REUSEADDR`, so a port that is in `TIME_WAIT`
    reads as taken and the caller looks further. That is the careful way
    round: a port that a server of an earlier test has only just let go is
    not a port to hand out again.
    """
    with socket.socket() as one:
        try:
            one.bind(("127.0.0.1", port))
        except OSError:
            return False
    return True


def free_port():
    """A port of this machine that nothing listens on.

    Raises:
        RuntimeError: Every port of the range is taken.
    """
    global _next
    with _lock:
        for _ in range(SPAN):
            port = FIRST + (_next % SPAN)
            _next += 1
            if is_free(port):
                return port
    raise RuntimeError(
        "every port from %d to %d is taken on this machine" % (FIRST, LAST))

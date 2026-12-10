"""A bound on the time of one test, so that a test which hangs fails by name.

A regression that never returns holds the whole suite and names no test: the
run ends with the time limit of CI, and the report says only that the suite
did not finish. The review of this package found one such regression, a
deadline that :meth:`BoxforkProvider.wait_for_ready` did not read; the test
of that deadline hung, and no test failed.

So every test class of this package derives from :class:`TestCase`. It rings
an alarm after :data:`DEFAULT` seconds, and `unittest` reports the ring as an
error of the test that was running. A test that needs longer, or that wants a
tighter bound of its own, says so with :func:`within`.
"""

import signal
import unittest

# Linux and macOS have SIGALRM, and the daemon runs on those two.
if not hasattr(signal, "SIGALRM"):
    raise RuntimeError(
        "the tests of boxfork-openenv need SIGALRM to bound the time of a test, "
        "and this platform has no SIGALRM. Run them on Linux or on macOS.")

#: Seconds that one test may take.
#:
#: A bound is for a test that hangs, and not for a machine that is busy, so
#: it is generous. The slowest test of this suite takes a few seconds on a
#: quiet machine; two copies of the suite side by side made the whole run
#: four times slower, 348 seconds against 83, and bounds of 60 and 90
#: seconds fired on tests that were only waiting their turn. A hang does not
#: end, so a bound this wide still turns one into a failure that names it,
#: well inside the time limit of the job.
DEFAULT = 300.0


class TookTooLong(BaseException):
    """A test went past the bound of its own time.

    It is a `BaseException` and not an `Exception` on purpose, as
    `KeyboardInterrupt` is. A test here drives code that answers an
    `Exception` with a cleanup and a retry, and that code would swallow the
    ring and leave the test hanging and green. `unittest` records a
    `BaseException` of a test as an error of that test and goes on to the
    next one.
    """


def within(seconds):
    """Give one test a bound of its own, in place of :data:`DEFAULT`."""
    def mark(method):
        method.bound_seconds = seconds
        return method
    return mark


class TestCase(unittest.TestCase):
    """A test case whose test fails by name when it takes too long.

    The alarm covers `setUp`, the test, `tearDown` and the cleanups, because
    a hang in a cleanup is as silent as a hang in a test.
    """

    #: Seconds that a test of this class may take. :func:`within` gives one
    #: test another bound.
    seconds = DEFAULT

    def bound(self):
        """The seconds that this test may take."""
        test = getattr(self, self._testMethodName, None)
        return getattr(test, "bound_seconds", self.seconds)

    def run(self, result=None):
        seconds = self.bound()
        name = self.id()

        def ring(signum, frame):
            raise TookTooLong("%s took longer than %g s" % (name, seconds))

        before = signal.signal(signal.SIGALRM, ring)
        # The time that an alarm of a test around this one had left. A test
        # of this bound itself runs a test case, and that one must give the
        # alarm back rather than cancel it.
        left = signal.setitimer(signal.ITIMER_REAL, seconds)[0]
        try:
            return super().run(result)
        finally:
            signal.setitimer(signal.ITIMER_REAL, left)
            signal.signal(signal.SIGALRM, before)

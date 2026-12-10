"""The bound on the time of one test.

A test that hangs must fail by name, and not hold the suite until the time
limit of the job ends the run with no test named. These tests drive
`bound.TestCase` with a result of their own, so a test that goes past its
bound is a thing this file can read.
"""

import os
import sys
import time
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import bound


def outcome(case):
    """Run one test case on a result of its own, and give that result."""
    result = unittest.TestResult()
    case.run(result)
    return result


class TestWhatABoundDoesToATestThatHangs(bound.TestCase):
    """The ring of the alarm is an error of the test that was running."""

    @bound.within(20)
    def test_a_test_that_runs_past_its_bound_is_an_error_of_that_test(self):
        class Slow(bound.TestCase):
            @bound.within(0.2)
            def test_it_hangs(self):
                time.sleep(30)

        began = time.monotonic()
        result = outcome(Slow("test_it_hangs"))
        took = time.monotonic() - began
        self.assertEqual(result.testsRun, 1)
        self.assertEqual(len(result.failures), 0)
        self.assertEqual(len(result.errors), 1, "the ring must be an error of the test")
        case, text = result.errors[0]
        self.assertIn("test_it_hangs", case.id(), "the error names the test that hung")
        self.assertIn("TookTooLong", text)
        self.assertIn("0.2 s", text, "the message says the bound it went past")
        self.assertLess(took, 10, "the bound ends the test, and does not wait for it")

    @bound.within(20)
    def test_a_test_that_hangs_in_a_cleanup_is_an_error_of_that_test(self):
        """A hang after the body of a test is as silent as one inside it."""
        class Slow(bound.TestCase):
            @bound.within(0.2)
            def test_it_cleans_up_for_ever(self):
                self.addCleanup(time.sleep, 30)

        result = outcome(Slow("test_it_cleans_up_for_ever"))
        self.assertEqual(len(result.errors), 1)
        self.assertIn("TookTooLong", result.errors[0][1])

    def test_a_test_that_keeps_to_its_bound_passes_and_leaves_no_alarm(self):
        class Quick(bound.TestCase):
            @bound.within(10)
            def test_it_returns(self):
                pass

        self.assertTrue(outcome(Quick("test_it_returns")).wasSuccessful())
        # The bound of this test is the one that is armed again afterwards.
        self.assertEqual(self.bound(), bound.DEFAULT)


class TestTheBoundOfEveryTest(bound.TestCase):
    def test_a_test_without_a_bound_of_its_own_takes_the_default(self):
        self.assertEqual(self.bound(), bound.DEFAULT)
        self.assertGreater(bound.DEFAULT, 0)

    @bound.within(37)
    def test_a_test_with_a_bound_of_its_own_takes_that_one(self):
        self.assertEqual(self.bound(), 37)

    def test_the_ring_is_not_an_exception_that_a_cleanup_can_swallow(self):
        """Code under test answers an `Exception` with a retry, so the ring
        must not be one."""
        self.assertTrue(issubclass(bound.TookTooLong, BaseException))
        self.assertFalse(issubclass(bound.TookTooLong, Exception))


if __name__ == "__main__":
    unittest.main()

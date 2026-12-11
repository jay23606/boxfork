// Package kerneltest is for the tests that need something of the machine
// they run on: root, a kernel with Landlock and a seccomp filter that it
// enforces, or the sandbox helper built into the test. Such a test has
// nothing to assert where that is missing, so it stops; this package says
// whether that stop is a skip or a failure.
package kerneltest

import (
	"os"
	"testing"
)

// Require is the variable that makes every stop a failure. CI sets it in
// the run that has root, Landlock and a seccomp filter, so that a test of
// the process isolation mode that could not run there turns that run red
// instead of passing as a skip.
const Require = "BOXFORK_REQUIRE_KERNEL"

// Absent stops a test whose machine lacks what it needs, and says what is
// missing: a failure where Require is set, and a skip elsewhere.
func Absent(t testing.TB, format string, args ...any) {
	t.Helper()
	if os.Getenv(Require) != "" {
		t.Fatalf("%s is set, so this machine must have what the test needs: "+format, append([]any{Require}, args...)...)
	}
	t.Skipf(format, args...)
}

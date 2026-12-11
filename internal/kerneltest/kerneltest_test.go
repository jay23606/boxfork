package kerneltest

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestAbsentFailsWhereTheRunRequiresTheKernel runs a test that stops for
// something missing, once with Require set and once without, in a process
// of its own, and reads how it ended.
func TestAbsentFailsWhereTheRunRequiresTheKernel(t *testing.T) {
	if os.Getenv("KERNELTEST_CHILD") != "" {
		Absent(t, "the machine has no %s", "feature")
		return
	}
	for _, c := range []struct {
		require string
		failed  bool
		says    string
	}{
		{"", false, "SKIP"},
		{"1", true, "FAIL"},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestAbsentFailsWhereTheRunRequiresTheKernel$", "-test.v")
		cmd.Env = append(os.Environ(), "KERNELTEST_CHILD=1", Require+"="+c.require)
		out, err := cmd.CombinedOutput()
		if (err != nil) != c.failed {
			t.Errorf("with %s=%q the test ended with %v, want failed=%v:\n%s", Require, c.require, err, c.failed, out)
		}
		if !strings.Contains(string(out), c.says) || !strings.Contains(string(out), "the machine has no feature") {
			t.Errorf("with %s=%q the test said:\n%s", Require, c.require, out)
		}
	}
}

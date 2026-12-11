package process

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// TestAProcessWhoseStatusWasLostIsAnError holds the shape of the crash the
// proof of this mode found: the wait of a process of a sandbox came back
// with no status at all, because something else had collected the process,
// and reading that state killed the daemon. There is nothing true to report
// then, so it is an error.
func TestAProcessWhoseStatusWasLostIsAnError(t *testing.T) {
	lost := errors.New("waitid: no child processes")
	code, err := exitStatus(nil, lost, "/bin/sh")
	if err == nil {
		t.Fatal("a process whose status was lost was reported as having ended in a known way")
	}
	if !errors.Is(err, lost) {
		t.Errorf("the error does not hold what the wait said: %v", err)
	}
	if !strings.Contains(err.Error(), "/bin/sh") {
		t.Errorf("the error does not name the program: %v", err)
	}
	// Not 0: a caller told 0 would read a process that was killed as one
	// that finished its work.
	if code != 0 || err == nil {
		t.Errorf("the status came out as %d with error %v", code, err)
	}
}

func TestTheStatusAProcessChose(t *testing.T) {
	for _, want := range []int{0, 1, 7, 127} {
		state := ranProcess(t, "exit "+strconv.Itoa(want))
		code, err := exitStatus(state, nil, "/bin/sh")
		if err != nil {
			t.Fatalf("a process that ended with %d: %v", want, err)
		}
		if code != want {
			t.Errorf("a process that ended with %d came out as %d", want, code)
		}
	}
}

// TestASignalIsNotAnExitStatus holds what a shell does with one: 128 and
// the number of the signal.
func TestASignalIsNotAnExitStatus(t *testing.T) {
	// 15 is SIGTERM, which the shell sends to itself.
	state := ranProcess(t, "kill -TERM $$")
	code, err := exitStatus(state, nil, "/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	if code != 128+15 {
		t.Errorf("a process a signal ended came out as %d, want %d", code, 128+15)
	}
}

// ranProcess runs a line of shell and returns the state the kernel gave for
// it, so that the status is read from a real process and not from a stand-in.
func ranProcess(t *testing.T, line string) *os.ProcessState {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Run()
	if cmd.ProcessState == nil {
		t.Fatalf("the kernel gave no status for %q", line)
	}
	return cmd.ProcessState
}

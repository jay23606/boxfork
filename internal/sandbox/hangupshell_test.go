//go:build linux || darwin

package sandbox

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The line of shell that a sandbox of an earlier build gets is run here for
// real, against a process table of the test's own. A line that is never run
// is a line that nobody knows works: the first build of this feature
// reported a hangup it did not do.
//
// The line reads /proc, so the test gives it a directory of its own in
// place of that one. The processes in it are real processes of the test,
// and the hangup must reach them.

// procTable makes a directory that looks like /proc: one directory for each
// process, with the entries of its environment in an "environ" file, which
// a zero byte separates.
func procTable(t *testing.T, procs map[int][]string) string {
	t.Helper()
	dir := t.TempDir()
	for pid, env := range procs {
		at := filepath.Join(dir, strconv.Itoa(pid))
		if err := os.Mkdir(at, 0o755); err != nil {
			t.Fatal(err)
		}
		var raw []byte
		for _, entry := range env {
			raw = append(raw, []byte(entry)...)
			raw = append(raw, 0)
		}
		if err := os.WriteFile(filepath.Join(at, "environ"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// runHangUpLine runs the line of shell against dir and gives its exit
// status and what it wrote to its error output.
func runHangUpLine(t *testing.T, dir, mark string) (int, string) {
	t.Helper()
	// The line is the one the daemon sends, with the one path it reads
	// changed to the directory of the test.
	line := strings.ReplaceAll(hangUpShell, "/proc/", dir+"/")
	if strings.Contains(line, "/proc/") {
		t.Fatalf("the line still reads /proc of this machine: %s", line)
	}
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Env = append(os.Environ(), hangUpEnv+"="+mark)
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	err := cmd.Run()
	var ended *exec.ExitError
	switch {
	case err == nil:
		return 0, errOut.String()
	case errors.As(err, &ended):
		return ended.ExitCode(), errOut.String()
	}
	t.Fatalf("running the line of shell: %v", err)
	return 0, ""
}

// sleeper starts a process that waits, and that the hangup ends.
//
// The hangup of this test must reach that process, so the process must not
// have the hangup ignored. A process that was started with a signal ignored
// passes that on to every child, and "nohup go test" is such a process. A
// signal that this process catches is set to its default action in a child,
// which is what exec does with every signal that the parent catches.
func sleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(caught) })
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	return cmd
}

// stillRunning says whether a process of the test has not ended. It does
// not wait: the line of shell has already ended by the time a test asks,
// so every signal that it sends is sent.
func stillRunning(t *testing.T, cmd *exec.Cmd) bool {
	t.Helper()
	var status syscall.WaitStatus
	pid, err := syscall.Wait4(cmd.Process.Pid, &status, syscall.WNOHANG, nil)
	if err != nil {
		t.Fatalf("asking after the process: %v", err)
	}
	return pid == 0
}

// awaitGone waits for a process to end and says whether it did.
func awaitGone(cmd *exec.Cmd) bool {
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(20 * time.Second):
		return false
	}
}

// The line of shell ends the process that carries the mark of the session,
// and leaves the one that does not.
func TestTheLineOfShellOfAnEarlierBuildEndsWhatTheSessionLeft(t *testing.T) {
	const mark = SessionEnv + "=term_one"
	marked := sleeper(t)
	other := sleeper(t)
	dir := procTable(t, map[int][]string{
		marked.Process.Pid: {"PATH=/usr/bin", mark},
		other.Process.Pid:  {"PATH=/usr/bin", SessionEnv + "=term_two"},
	})

	if code, why := runHangUpLine(t, dir, mark); code != 0 {
		t.Fatalf("the line ended with %d: %s", code, why)
	}
	if !awaitGone(marked) {
		t.Fatal("the process that carries the mark of the session is still running")
	}
	if !stillRunning(t, other) {
		t.Fatal("the process of another session was ended as well")
	}
}

// A process table in which nothing matches is no failure: the program of
// the session ended by itself, which is what the hangup wanted.
func TestTheLineOfShellOfAnEarlierBuildTakesNoMatchForDone(t *testing.T) {
	const mark = SessionEnv + "=term_one"
	other := sleeper(t)
	dir := procTable(t, map[int][]string{
		other.Process.Pid: {"PATH=/usr/bin"},
	})

	if code, why := runHangUpLine(t, dir, mark); code != 0 {
		t.Fatalf("the line ended with %d: %s", code, why)
	}
	if !stillRunning(t, other) {
		t.Fatal("a process that carries no mark was ended")
	}
}

// A sandbox the line could not look in is a failure, and the daemon must
// not read it as a hangup that was done: a directory with no process in it
// is not a process table.
func TestTheLineOfShellOfAnEarlierBuildFailsWhereItCanDoNothing(t *testing.T) {
	code, why := runHangUpLine(t, procTable(t, nil), SessionEnv+"=term_one")
	if code == 0 {
		t.Fatal("the line reported a hangup as done in a sandbox with no process table")
	}
	if !strings.Contains(why, "no processes") {
		t.Fatalf("the line ended with %d and said %q, which does not say what is wrong", code, why)
	}
}

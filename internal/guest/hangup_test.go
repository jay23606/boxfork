package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The helper is told which environment entry marks a session; it needs no
// name of its own for it. The daemon's name is sandbox.SessionEnv, and this
// test uses another one to show that the helper matches what it is given.
const mark = "MARK=term_one"

// environs writes an environ file for each process of a fake /proc.
func environs(t *testing.T, procs map[string][]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, env := range procs {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if env == nil {
			continue
		}
		body := ""
		for _, kv := range env {
			body += kv + "\x00"
		}
		if err := os.WriteFile(filepath.Join(dir, name, "environ"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The hangup finds each process of one session by its mark, and only those.
func TestHangUpFindsTheProcessesOfOneSession(t *testing.T) {
	procs := map[string][]string{
		"1":  {"PATH=/usr/bin"},
		"42": {"PATH=/usr/bin"},
		"17": {"PATH=/usr/bin", mark, "TERM=xterm-256color"},
		"18": {mark},
		"19": {"MARK=term_two"},
		"20": {"OTHER=" + mark},
		"21": {"MARK=term_one_and_more"},
		"22": nil,
	}
	var killed []int
	n, err := hangUpIn(environs(t, procs), 42, mark, func(pid int) error {
		killed = append(killed, pid)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Ints(killed)
	if len(killed) != 2 || killed[0] != 17 || killed[1] != 18 {
		t.Fatalf("the hangup went to %v, want [17 18]", killed)
	}
	if n != 2 {
		t.Fatalf("it reported %d processes, want 2", n)
	}
}

// A mark with no value stands for every session: it is how a daemon ends
// the sessions that a daemon before it left in a sandbox.
func TestHangUpWithoutAValueFindsEverySession(t *testing.T) {
	procs := map[string][]string{
		"1":  {"PATH=/usr/bin"},
		"42": {"PATH=/usr/bin"},
		"17": {mark},
		"19": {"MARK=term_two"},
		"20": {"MARKED=term_three"},
		"21": {"MARK="},
	}
	var killed []int
	n, err := hangUpIn(environs(t, procs), 42, "MARK=", func(pid int) error {
		killed = append(killed, pid)
		return nil
	})
	if err != nil || n != 3 {
		t.Fatalf("it reported %d processes (%v), want 3", n, err)
	}
	sort.Ints(killed)
	if len(killed) != 3 || killed[0] != 17 || killed[1] != 19 || killed[2] != 21 {
		t.Fatalf("the hangup went to %v, want [17 19 21]", killed)
	}
}

// The first process of a sandbox and the helper itself never get the
// hangup: the sandbox would go with its first process.
func TestHangUpLeavesTheFirstProcessAndItself(t *testing.T) {
	procs := map[string][]string{
		"1":  {mark},
		"42": {mark},
		"43": {mark},
	}
	var killed []int
	n, err := hangUpIn(environs(t, procs), 42, mark, func(pid int) error {
		killed = append(killed, pid)
		return nil
	})
	if err != nil || n != 1 || len(killed) != 1 || killed[0] != 43 {
		t.Fatalf("the hangup went to %v (%d, %v), want [43]", killed, n, err)
	}
}

// A process that ends between the listing and the signal is not a failure:
// it is already gone, which is what the hangup wanted.
func TestHangUpPassesOverAProcessThatIsAlreadyGone(t *testing.T) {
	procs := map[string][]string{
		"1":  {"PATH=/usr/bin"},
		"42": {"PATH=/usr/bin"},
		"17": {mark},
		"18": {mark},
	}
	n, err := hangUpIn(environs(t, procs), 42, mark, func(pid int) error {
		if pid == 17 {
			return os.ErrProcessDone
		}
		return nil
	})
	if err != nil || n != 1 {
		t.Fatalf("it reported %d processes (%v), want 1", n, err)
	}
}

// Without a process table the answer is an error. The daemon must not read
// "nothing was left running" from a sandbox it could not look in.
func TestHangUpWithoutAProcessTableFails(t *testing.T) {
	if _, err := hangUpIn(filepath.Join(t.TempDir(), "nope"), 42, mark, func(int) error { return nil }); err == nil {
		t.Fatal("a /proc that cannot be read was not an error")
	}
	// A directory that holds no process at all is not a process table.
	if _, err := hangUpIn(t.TempDir(), 42, mark, func(int) error { return nil }); err == nil {
		t.Fatal("a directory with no processes was not an error")
	}
}

// The command answers one line: OK and how many processes got the hangup.
func TestTheHangUpCommandAnswersOneLine(t *testing.T) {
	procs := map[string][]string{
		"1":  {"PATH=/usr/bin"},
		"42": {"PATH=/usr/bin"},
		"17": {mark},
	}
	dir := environs(t, procs)
	var killed []int
	real := hangUpProcs
	t.Cleanup(func() { hangUpProcs = real })
	hangUpProcs = func(m string) (int, error) {
		return hangUpIn(dir, 42, m, func(pid int) error { killed = append(killed, pid); return nil })
	}

	var out, errOut bytes.Buffer
	if code := Main([]string{"hangup", mark}, nil, &out, &errOut); code != 0 {
		t.Fatalf("the command ended with %d: %s", code, errOut.String())
	}
	if got := strings.TrimSpace(out.String()); got != HangUpOK+" 1" {
		t.Fatalf("it answered %q, want %q", got, HangUpOK+" 1")
	}

	// A sandbox it cannot look in answers ERR and a reason, and the status
	// is not zero: the daemon must not read it as done.
	hangUpProcs = func(string) (int, error) { return 0, os.ErrNotExist }
	out.Reset()
	errOut.Reset()
	if code := Main([]string{"hangup", mark}, nil, &out, &errOut); code == 0 {
		t.Fatalf("a hangup that could not be done ended with 0: %s", out.String())
	}
	if got := strings.TrimSpace(out.String()); !strings.HasPrefix(got, HangUpErr+" ") {
		t.Fatalf("it answered %q, want a line that starts with %q", got, HangUpErr)
	}
}

// A mark the command cannot use is a usage error, and no hangup at all: a
// mark that matched everything would end the whole sandbox.
func TestTheHangUpCommandRefusesAMarkItCannotUse(t *testing.T) {
	real := hangUpProcs
	t.Cleanup(func() { hangUpProcs = real })
	tried := 0
	hangUpProcs = func(string) (int, error) { tried++; return 0, nil }

	var out, errOut bytes.Buffer
	for _, args := range [][]string{{"hangup"}, {"hangup", ""}, {"hangup", "no-equals-sign"}, {"hangup", "=a"}, {"hangup", "a", "b"}} {
		out.Reset()
		errOut.Reset()
		if code := Main(args, nil, &out, &errOut); code != 2 {
			t.Errorf("%v ended with %d, want 2", args, code)
		}
	}
	if tried != 0 {
		t.Fatalf("it looked for processes %d times for marks it cannot use, want 0", tried)
	}
}

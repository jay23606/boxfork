package guest

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// CountProcs reports how many processes the sandbox has besides its first
// process, the caller, and a helper the daemon keeps open for commands. It is
// a variable so that tests on a machine without /proc can stand in for it.
var CountProcs = func() (int, error) { return countProcs("/proc", os.Getpid()) }

// runProcs prints CountProcs. The daemon asks before it suspends an idle
// sandbox: one with anything still running is not idle, whatever the clock
// says, because suspending keeps files and nothing else.
func runProcs(out, errOut io.Writer) int {
	n, err := CountProcs()
	if err != nil {
		fmt.Fprintln(errOut, "guest: counting processes:", err)
		return 1
	}
	fmt.Fprintln(out, n)
	return 0
}

// countProcs counts the process directories under dir, leaving out process 1,
// self, processes that have ended and only wait to be collected, and the
// helper that serves the daemon's commands: that one is the daemon's own and
// goes when the daemon lets go of it, while a command it runs is counted like
// any other process.
func countProcs(dir string, self int) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n, seen := 0, false
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		seen = true
		if pid == 1 || pid == self {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(dir, e.Name(), "stat"))
		if err != nil {
			// It ended between the listing and the read.
			continue
		}
		if procState(stat) == 'Z' {
			continue
		}
		if cmdline, err := os.ReadFile(filepath.Join(dir, e.Name(), "cmdline")); err == nil && string(cmdline) == Path+"\x00serve\x00" {
			continue
		}
		n++
	}
	if !seen {
		// A directory with no processes at all is not a process table. Saying
		// "nothing is running" from it would be a guess.
		return 0, fmt.Errorf("%s lists no processes", dir)
	}
	return n, nil
}

// procState reads the state letter from the text of a /proc/<pid>/stat file,
// "pid (name) S ...". The name may itself hold spaces and brackets, so the
// state is what follows the last closing bracket.
func procState(stat []byte) byte {
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 || i+2 >= len(stat) {
		return 0
	}
	return stat[i+2]
}

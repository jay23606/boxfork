package guest

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The hangup ends what a terminal session left running in the sandbox.
//
// A client that goes away does not end the program by itself: the engine
// keeps the terminal of the exec open after the daemon closes its
// connection to it, so nothing in the sandbox sees that the terminal is
// gone. The daemon thus sends the hangup, which is the signal a program
// gets when a real terminal goes away.
//
// The helper does the work, and not a line of shell: a shell line needs
// programs that an image does not have to have, and an image without them
// answered that it had ended a session when it had ended nothing.
//
// The daemon says which processes with one environment entry, such as
// "BOXFORK_SESSION=term_abc". An entry with no value, "BOXFORK_SESSION=",
// is every session of the sandbox, which is how a daemon ends the sessions
// that a daemon before it left there.

// The first word of the answer of the hangup command.
const (
	// HangUpOK is followed by how many processes got the signal.
	HangUpOK = "OK"
	// HangUpErr is followed by the reason. The daemon must not read the
	// hangup as done after it.
	HangUpErr = "ERR"
)

// hangUpProcs sends the hangup in this sandbox and reports how many
// processes got it. It is a variable, and it holds the signal as well as
// the walk of /proc, so that a test on a machine that is not a sandbox
// stands in for the whole of it and signals nothing of that machine.
var hangUpProcs = func(mark string) (int, error) {
	return hangUpIn("/proc", os.Getpid(), mark, func(pid int) error {
		return syscall.Kill(pid, syscall.SIGHUP)
	})
}

// runHangUp sends the hangup and answers one line.
func runHangUp(args []string, out, errOut io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(errOut, "usage: guest hangup <NAME>=<value>")
		return 2
	}
	name, _, ok := strings.Cut(args[0], "=")
	if !ok || name == "" {
		// A mark that is not an entry could match every process of the
		// sandbox, and the hangup would end the sandbox's own work.
		fmt.Fprintf(errOut, "guest: %q is not an environment entry; it must be <NAME>=<value>\n", args[0])
		return 2
	}
	n, err := hangUpProcs(args[0])
	if err != nil {
		fmt.Fprintf(out, "%s %s\n", HangUpErr, strings.ReplaceAll(err.Error(), "\n", " "))
		return 1
	}
	fmt.Fprintf(out, "%s %d\n", HangUpOK, n)
	return 0
}

// hangUpIn sends the hangup to each process under dir whose environment has
// the entry mark, and reports how many got it. A mark with no value, such as
// "BOXFORK_SESSION=", matches any value of that name.
//
// The first process is left alone, because the sandbox ends with it, and so
// is the caller, which carries the mark when the daemon runs this for a
// session of its own.
func hangUpIn(dir string, self int, mark string, kill func(pid int) error) (int, error) {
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
		raw, err := os.ReadFile(filepath.Join(dir, e.Name(), "environ"))
		if err != nil {
			// It ended between the listing and the read, or its environment
			// is another user's to read. Either way it is not ended here.
			continue
		}
		if !MarkedBy(environOf(raw), mark) {
			continue
		}
		if err := kill(pid); err != nil {
			// It ended between the read and the signal, which is what the
			// hangup wanted.
			continue
		}
		n++
	}
	if !seen {
		// A directory with no processes at all is not a process table.
		// Saying "nothing was left running" from it would be a guess.
		return 0, fmt.Errorf("%s lists no processes", dir)
	}
	return n, nil
}

// environOf reads the entries of an environ file, which a zero byte
// separates.
func environOf(raw []byte) []string {
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

// MarkedBy reports whether an environment holds the entry mark. It is how
// the hangup picks the processes of one terminal session: the daemon gives
// each session a mark such as "BOXFORK_SESSION=term_abc", and the program
// of the session carries it, as does every process that program starts.
//
// A mark with no value, such as "BOXFORK_SESSION=", is every session.
//
// The helper matches the environment of a process with this, and the test
// engine matches the environment of a session with it as well, so that the
// two agree on what one hangup ends.
func MarkedBy(env []string, mark string) bool {
	name, value, _ := strings.Cut(mark, "=")
	for _, entry := range env {
		if value == "" {
			if strings.HasPrefix(entry, name+"=") {
				return true
			}
			continue
		}
		if entry == mark {
			return true
		}
	}
	return false
}

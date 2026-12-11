package process

import (
	"fmt"
	"os"
	"syscall"
)

// exitStatus is what a process of a sandbox ended with: the status it chose,
// or 128 and the signal that ended it, as a shell says it.
//
// state is nil where the kernel had no status left to give, which happens
// when something else collected the process before its own wait did. There
// is then nothing true to report, so it is an error and not a number: a
// caller that was told 0 would read a process that was killed as one that
// finished its work. err is what the wait itself answered, for the message.
func exitStatus(state *os.ProcessState, err error, name string) (int, error) {
	switch {
	case state == nil:
		return 0, fmt.Errorf("the exit status of %s was lost, so it is not known how it ended: %w", name, err)
	case state.ExitCode() >= 0:
		return state.ExitCode(), nil
	default:
		// A signal ended it, which is not an exit status of its own.
		code := 128
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
		return code, nil
	}
}

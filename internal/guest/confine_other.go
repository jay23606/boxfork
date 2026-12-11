//go:build !(linux && (amd64 || arm64))

package guest

import (
	"errors"
	"fmt"
	"io"
)

// ErrNoConfinement says that this machine cannot keep sandboxes apart the
// way the process isolation mode does. That mode rests on a Linux kernel
// and on the instruction sets the launcher is written for.
var ErrNoConfinement = errors.New("a sandbox of the process isolation mode needs Linux on amd64 or arm64")

// LandlockABI answers for a machine that has no Landlock, because it is
// not Linux.
func LandlockABI() (int, error) { return 0, ErrNoConfinement }

// SeccompOK answers for a machine that takes no seccomp filter.
func SeccompOK() error { return ErrNoConfinement }

// Enforcement is what a kernel's Landlock really holds a process to; see
// the Linux build of this file.
type Enforcement struct {
	Files bool
	Ports bool
	Why   string
}

// Enforces answers for a machine with no Landlock to measure.
func Enforces() (Enforcement, error) {
	return Enforcement{Why: ErrNoConfinement.Error()}, ErrNoConfinement
}

// ConfinedAs answers for a machine whose processes the launcher cannot
// read.
func ConfinedAs(int) (int, error) { return 0, ErrNoConfinement }

// runConfine refuses on such a machine. The daemon never gets this far: it
// will not start the mode at all here.
func runConfine(_ []string, errOut io.Writer) int {
	fmt.Fprintln(errOut, "guest confine:", ErrNoConfinement)
	return 1
}

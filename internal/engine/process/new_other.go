//go:build !(linux && (amd64 || arm64))

package process

import (
	"errors"
	"log/slog"
	"time"

	"boxfork/internal/engine"
)

// Config is how an Engine is set up; see the Linux build of this package,
// which is the only one that has an engine.
type Config struct {
	Root     string
	Image    string
	MaxProcs int
	MaxFiles int
	Log      *slog.Logger
	Now      func() time.Time
}

// Facts are what the kernel of a machine enforces. On this one there is no
// such kernel.
type Facts struct {
	LandlockABI int    `json:"landlock_abi"`
	Ports       bool   `json:"ports"`
	PortsWhy    string `json:"ports_why,omitempty"`
	Kernel      string `json:"kernel"`
}

// ErrNeedsLinux says that this machine cannot run sandboxes as processes.
// The mode rests on a Linux kernel, on Landlock and on a seccomp filter.
var ErrNeedsLinux = errors.New("the process isolation mode needs Linux on amd64 or arm64")

// New refuses on such a machine, and says so in the words the daemon shows
// whoever started it.
func New(Config) (engine.Engine, error) { return nil, ErrNeedsLinux }

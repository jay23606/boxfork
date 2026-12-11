//go:build !(linux && (amd64 || arm64))

package process

import (
	"errors"
	"log/slog"
	"time"
)

// Config is how an Engine is set up; see the Linux build of this package,
// which is the only one that has an engine.
type Config struct {
	Root     string
	Image    string
	MaxProcs int
	MaxFiles int
	Helper   []byte
	Inherit  map[string]string
	Log      *slog.Logger
	Now      func() time.Time
}

// ErrNeedsLinux says that this machine cannot run sandboxes as processes.
// The mode rests on a Linux kernel, on Landlock and on a seccomp filter.
var ErrNeedsLinux = errors.New("the process isolation mode needs Linux on amd64 or arm64")

// New refuses on such a machine, and says so in the words the daemon shows
// whoever started it.
func New(Config) (Mode, error) { return nil, ErrNeedsLinux }

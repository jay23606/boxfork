package guest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// The launcher of the process isolation mode.
//
// In that mode a sandbox is a folder and a Linux user of its own, and its
// programs are plain processes of the container the daemon runs in. What
// keeps one sandbox from the next is applied to each of those processes
// between the fork and the exec: the user, the limits, no new privileges,
// Landlock and a seccomp filter. A Go program can run nothing between a
// fork and an exec, so the daemon starts this command instead, and this
// command applies all of it to its own thread and then execs what was
// asked for.
//
// Landlock and a seccomp filter hold for the thread that sets them, and an
// exec keeps them, so the whole of it runs on one locked thread. The
// command never execs the target when a step fails: a program that cannot
// be confined does not run.

// ConfineSpec is what the launcher applies before it execs the target. The
// daemon writes it; only the daemon can, because only the daemon knows
// which user and which ports a sandbox has.
type ConfineSpec struct {
	// UID and GID are the sandbox's own user and group. Zero is refused:
	// nothing of a sandbox runs as root.
	UID int `json:"uid"`
	GID int `json:"gid"`
	// Dir is the sandbox's folder: the working directory and the home of
	// everything that runs in the sandbox.
	Dir string `json:"dir"`
	// Write are the paths the sandbox may write under, Read the paths it
	// may read and run, and Devices the device files it may read, write
	// and send an ioctl to. A path that is not under one of them cannot
	// even be read.
	Write   []string `json:"write,omitempty"`
	Read    []string `json:"read,omitempty"`
	Devices []string `json:"devices,omitempty"`
	// Bind are the port ranges the sandbox may listen on. Empty: none.
	Bind []PortRange `json:"bind,omitempty"`
	// Connect are the port ranges it may connect to, and AnyPort lets it
	// connect to every port, which is what a sandbox with a network gets.
	Connect []PortRange `json:"connect,omitempty"`
	AnyPort bool        `json:"any_port,omitempty"`
	// MaxProcs is the most processes the sandbox's user may have at once,
	// and MaxFiles the most open files one of its processes may have.
	// Zero leaves the limit as it is.
	MaxProcs int `json:"max_procs,omitempty"`
	MaxFiles int `json:"max_files,omitempty"`
	// Subreaper makes the target collect the sandbox's orphaned
	// processes. It is set on the sandbox's first process only.
	Subreaper bool `json:"subreaper,omitempty"`
	// Env is the whole environment of the target: the launcher passes on
	// nothing of its own.
	Env []string `json:"env,omitempty"`
}

// PortRange is a range of TCP ports, both ends included.
type PortRange struct {
	Lo int `json:"lo"`
	Hi int `json:"hi"`
}

// EncodeConfineSpec packs a spec into one word of a command line.
func EncodeConfineSpec(spec ConfineSpec) string {
	b, _ := json.Marshal(spec)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeConfineSpec unpacks what EncodeConfineSpec wrote.
func DecodeConfineSpec(arg string) (ConfineSpec, error) {
	raw, err := base64.RawURLEncoding.DecodeString(arg)
	if err != nil {
		return ConfineSpec{}, fmt.Errorf("the confinement spec is not encoded as it should be: %w", err)
	}
	var spec ConfineSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return ConfineSpec{}, fmt.Errorf("the confinement spec cannot be read: %w", err)
	}
	return spec, nil
}

// ConfineArgv is the command line that runs argv confined by spec. The
// daemon builds every process of a sandbox this way, so there is no path
// to a sandbox's work that leaves the confinement out.
func ConfineArgv(helper string, spec ConfineSpec, argv []string) []string {
	out := make([]string, 0, len(argv)+4)
	out = append(out, helper, "confine", EncodeConfineSpec(spec), "--")
	return append(out, argv...)
}

// splitConfine takes the spec and the target apart. The "--" is required:
// without it a spec that failed to be written could be taken for a target.
func splitConfine(args []string) (ConfineSpec, []string, error) {
	if len(args) < 3 || args[1] != "--" {
		return ConfineSpec{}, nil, fmt.Errorf("usage: guest confine <spec> -- <command> [argument...]")
	}
	spec, err := DecodeConfineSpec(args[0])
	if err != nil {
		return ConfineSpec{}, nil, err
	}
	return spec, args[2:], nil
}

// checkConfineSpec refuses a spec that would not confine. The launcher
// checks it before it changes anything about itself, so a spec the daemon
// got wrong stops the process instead of running it with less than it
// should have.
func checkConfineSpec(spec ConfineSpec) error {
	switch {
	case spec.UID <= 0 || spec.GID <= 0:
		return fmt.Errorf("the confinement spec names user %d and group %d; nothing of a sandbox runs as root", spec.UID, spec.GID)
	case spec.Dir == "" || spec.Dir[0] != '/':
		return fmt.Errorf("the confinement spec names %q as the sandbox's folder, which is not an absolute path", spec.Dir)
	case len(spec.Read) == 0:
		return fmt.Errorf("the confinement spec names no path the sandbox may read, so nothing in it could run")
	}
	for _, r := range append(append([]PortRange{}, spec.Bind...), spec.Connect...) {
		if r.Lo < 1 || r.Hi > 65535 || r.Lo > r.Hi {
			return fmt.Errorf("the confinement spec names ports %d to %d, which is not a range of TCP ports", r.Lo, r.Hi)
		}
	}
	return nil
}

package guest

import (
	"encoding/json"
	"fmt"
	"io"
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
	// Network is whether the sandbox has a network at all. Without one the
	// seccomp filter refuses every datagram socket of the internet
	// families and every send that would connect a TCP socket by itself
	// (TCP Fast Open): Landlock governs TCP ports at the bind and the
	// connect calls and nothing else, and nothing holds a UDP port to a
	// range. See filterFor.
	Network bool `json:"network,omitempty"`
	// EphemeralBind lets the sandbox bind port 0, which asks the kernel to
	// pick a free port from its ephemeral range. The daemon keeps every
	// sandbox's range below that range, so the port the kernel picks is no
	// sandbox's. It needs Network: a sandbox without a network listens on
	// its own range alone.
	EphemeralBind bool `json:"ephemeral_bind,omitempty"`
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

// ConfineSpecFD is the descriptor the launcher reads its spec from: a pipe
// the daemon writes the spec into and closes. The launcher reads it to its
// end and closes it before it does anything else.
//
// The spec is never on the launcher's command line. Every process of the
// machine may read the command line of every other one, and the spec
// holds the whole environment the sandbox's creator gave it, so a spec on
// the command line would be one sandbox's secrets in the hands of all the
// others for as long as the launcher runs. The launcher's descriptors are
// root's to read until it gives up the user, and it has closed this one by
// then.
const ConfineSpecFD = 3

// maxConfineSpec is the most a spec may hold. The daemon writes a few
// kilobytes; a spec that runs on past this is not one the daemon wrote.
const maxConfineSpec = 1 << 20

// EncodeConfineSpec packs a spec for the launcher's descriptor.
func EncodeConfineSpec(spec ConfineSpec) []byte {
	b, _ := json.Marshal(spec)
	return b
}

// DecodeConfineSpec unpacks what EncodeConfineSpec wrote.
func DecodeConfineSpec(raw []byte) (ConfineSpec, error) {
	var spec ConfineSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return ConfineSpec{}, fmt.Errorf("the confinement spec cannot be read: %w", err)
	}
	return spec, nil
}

// readConfineSpec reads the spec the daemon wrote to the launcher's
// descriptor, to its end.
func readConfineSpec(r io.Reader) (ConfineSpec, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxConfineSpec+1))
	if err != nil {
		return ConfineSpec{}, fmt.Errorf("reading the confinement spec from descriptor %d: %w", ConfineSpecFD, err)
	}
	if len(raw) > maxConfineSpec {
		return ConfineSpec{}, fmt.Errorf("the confinement spec on descriptor %d is longer than %d bytes, which no spec of the daemon is", ConfineSpecFD, maxConfineSpec)
	}
	return DecodeConfineSpec(raw)
}

// ConfineArgv is the command line that runs argv under the launcher. The
// daemon builds every process of a sandbox this way, so there is no path
// to a sandbox's work that leaves the confinement out. The spec does not
// go on it: see ConfineSpecFD.
func ConfineArgv(helper string, argv []string) []string {
	out := make([]string, 0, len(argv)+3)
	out = append(out, helper, "confine", "--")
	return append(out, argv...)
}

// splitConfine takes the target out of the launcher's arguments. The "--"
// is required, so that nothing a later change put before the target can be
// taken for the target itself.
func splitConfine(args []string) ([]string, error) {
	if len(args) < 2 || args[0] != "--" {
		return nil, fmt.Errorf("usage: guest confine -- <command> [argument...], with the spec on descriptor %d", ConfineSpecFD)
	}
	return args[1:], nil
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
	case spec.AnyPort && !spec.Network:
		return fmt.Errorf("the confinement spec lets the sandbox connect to every port and says it has no network, which cannot both be true")
	case spec.EphemeralBind && !spec.Network:
		return fmt.Errorf("the confinement spec lets the sandbox ask the kernel for a free port and says it has no network, which cannot both be true")
	}
	for _, r := range append(append([]PortRange{}, spec.Bind...), spec.Connect...) {
		if r.Lo < 1 || r.Hi > 65535 || r.Lo > r.Hi {
			return fmt.Errorf("the confinement spec names ports %d to %d, which is not a range of TCP ports", r.Lo, r.Hi)
		}
	}
	return nil
}

// portsNeedABI says why a kernel of a Landlock ABI cannot hold a sandbox to
// its ports, or nothing where it can: the rules for TCP ports came with
// ABI 4. The daemon reports it, so that a report of no ports always says
// why.
func portsNeedABI(abi int) string {
	if abi >= 4 {
		return ""
	}
	return fmt.Sprintf("this kernel's Landlock ABI is %d, and Landlock governs TCP ports from ABI 4", abi)
}

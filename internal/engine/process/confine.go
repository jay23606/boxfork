package process

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// The environment entries a sandbox of this engine is given beside the ones
// its creator asked for. A sandbox has a range of ports of its own and is
// told it: nothing else on the machine would tell it, and a server it runs
// on a port outside the range is refused by the kernel.
const (
	// EnvPort is the first port of the sandbox's range: the one a single
	// server in it can take without asking anything.
	EnvPort = "BOXFORK_PORT"
	// EnvPortMin and EnvPortMax are the whole range, both ends included.
	EnvPortMin = "BOXFORK_PORT_MIN"
	EnvPortMax = "BOXFORK_PORT_MAX"
	// EnvCUDADevices and EnvNVIDIADevices name the GPUs the sandbox was
	// given, by UUID.
	EnvCUDADevices   = "CUDA_VISIBLE_DEVICES"
	EnvNVIDIADevices = "NVIDIA_VISIBLE_DEVICES"
)

// defaultPath is what a sandbox gets when nothing named a search path. The
// programs are the machine's own, so it is the machine's usual list.
const defaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// readPaths is what a sandbox may read and run: the whole machine but the
// paths of hidden and the way to them. Those are the engine's own folder
// and the NVIDIA device files of the machine; see readable. The programs
// of a sandbox are the programs of the container the daemon runs in, so
// there is nothing to copy and nothing to mount. Not one path of it may be
// written, except what writePaths names.
//
// At each directory on the way from / to a hidden path, every entry is
// given but the ones that lead on to a hidden path, and a hidden path
// itself is not: a sandbox reaches its own folder, its volumes and the
// files of its GPUs through rules of their own (see confine). So Landlock
// is a second wall between sandboxes, beside the user each one runs as: a
// folder that its owner opened to everyone is still not readable by
// another sandbox, and neither is a volume that a sandbox did not mount,
// nor a GPU that it was not given.
//
// A link among those entries is left out, so that a link that leads to a
// hidden path opens no way there; the place a link leads to is readable
// where an entry of its own gives it. What is made in one of those
// directories after a process of the sandbox started is not readable by
// that process, and is by the next one. A directory on the way, / among
// them, cannot be listed.
func readPaths(hidden []string, list func(dir string) ([]os.DirEntry, error)) ([]string, error) {
	for _, h := range hidden {
		if !filepath.IsAbs(h) || filepath.Clean(h) == "/" {
			return nil, fmt.Errorf("%q is no path below / that a sandbox can be kept from", h)
		}
	}
	// leadsTo reports whether p is a hidden path, or a directory on the way
	// to one.
	leadsTo := func(p string) (hiddenPath, onTheWay bool) {
		for _, h := range hidden {
			h = filepath.Clean(h)
			hiddenPath = hiddenPath || h == p
			onTheWay = onTheWay || strings.HasPrefix(h, p+"/")
		}
		return hiddenPath, onTheWay
	}
	var out []string
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := list(dir)
		if err != nil {
			return err
		}
		var next []string
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			hiddenPath, onTheWay := leadsTo(p)
			switch {
			case hiddenPath || e.Type()&os.ModeSymlink != 0:
			case onTheWay:
				next = append(next, p)
			default:
				out = append(out, p)
			}
		}
		for _, p := range next {
			if err := walk(p); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("/"); err != nil {
		return nil, err
	}
	return out, nil
}

// devicePaths are the files a sandbox may read, write and send an ioctl to
// without being able to make or delete anything there: the device files
// every program expects, and the kernel's own files under /proc, which a
// program writes to say something about itself. Each of them is already
// kept to the sandbox's own processes by the user it runs as.
//
// /dev/shm is not among them. It is one directory for the whole machine,
// so a sandbox that could write there would have a way to pass anything to
// the next sandbox. A sandbox that shares memory between its own programs
// does it in its own folder.
var devicePaths = []string{
	"/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom",
	"/dev/tty", "/dev/ptmx", "/dev/pts", "/dev/console",
	"/proc",
}

// What a sandbox of this mode takes from the daemon's own environment. A
// sandbox runs the programs of the container the daemon runs in, and in a
// rented container, a container of GPUs above all, the image's environment
// is what makes those programs work: PATH with a virtual environment or
// conda in it, LD_LIBRARY_PATH, and the variables of the CUDA stack. The
// rest of that environment is not given: it often holds a token of the
// machine's owner, which must not reach a sandbox. --pass-env names more.
var (
	inheritedNames    = []string{"PATH", "LD_LIBRARY_PATH", "LANG", "LC_ALL", "TZ"}
	inheritedPrefixes = []string{"NVIDIA_", "CUDA_"}
)

// Inherited is what a sandbox takes from environ, the daemon's own
// environment: the names above, every name that begins with one of the
// prefixes above, and the names of extra. A name environ does not have is
// not given at all.
func Inherited(environ, extra []string) map[string]string {
	out := map[string]string{}
	for _, e := range environ {
		k, v, ok := strings.Cut(e, "=")
		if !ok || k == "" {
			continue
		}
		take := slices.Contains(inheritedNames, k) || slices.Contains(extra, k)
		for _, p := range inheritedPrefixes {
			take = take || strings.HasPrefix(k, p)
		}
		if take {
			out[k] = v
		}
	}
	return out
}

// withInherited is the environment a sandbox is made with: what it inherits,
// and over it what its creator asked for, which wins.
func withInherited(inherited, creator map[string]string) map[string]string {
	if len(inherited) == 0 {
		return creator
	}
	out := make(map[string]string, len(inherited)+len(creator))
	for k, v := range inherited {
		out[k] = v
	}
	for k, v := range creator {
		out[k] = v
	}
	return out
}

// baseEnv is the environment of everything that runs in a sandbox, before
// what a single command adds. It is the whole environment: the launcher
// passes on nothing of the daemon's own.
func (b *Box) baseEnv() []string {
	env := map[string]string{
		"HOME":     b.Dir,
		"PWD":      b.Dir,
		"TMPDIR":   b.tmpDir(),
		"USER":     b.User,
		"LOGNAME":  b.User,
		"PATH":     defaultPath,
		"SHELL":    "/bin/sh",
		"HOSTNAME": b.Name,
	}
	// Its creator's own entries, which may replace any of the above except
	// the ones below them: those say where the sandbox is and which ports
	// are its own, and a sandbox does not get to say otherwise.
	for k, v := range b.Env {
		env[k] = v
	}
	env[EnvPort] = strconv.Itoa(b.PortLo)
	env[EnvPortMin] = strconv.Itoa(b.PortLo)
	env[EnvPortMax] = strconv.Itoa(b.PortHi)
	env["HOME"] = b.Dir
	env["TMPDIR"] = b.tmpDir()
	// The GPUs that are the sandbox's own, as the daemon gave them, and not
	// what the container the daemon runs in names: that container's list
	// holds every GPU it has. CUDA uses the GPUs that CUDA_VISIBLE_DEVICES
	// names, by UUID, and none where it is empty; NVIDIA_VISIBLE_DEVICES
	// says the same in the words of the NVIDIA Container Toolkit, where
	// "void" is no GPU. Landlock lets the sandbox open no other GPU in any
	// case.
	visible := strings.Join(b.GPUs, ",")
	env[EnvCUDADevices] = visible
	if visible == "" {
		visible = "void"
	}
	env[EnvNVIDIADevices] = visible
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	// One order, so that two sandboxes made from the same request get the
	// same environment and a test can read it.
	sort.Strings(out)
	return out
}

// tmpDir is the sandbox's own place for temporary files. Nothing may write
// to the machine's /tmp, which every sandbox would share, so each sandbox
// is pointed at a directory of its own inside its folder.
func (b *Box) tmpDir() string { return filepath.Join(b.Dir, ".tmp") }

// engineRoot is the folder of the engine this box is in, two levels above
// the box's own (root/sandboxes/<id>).
func (b *Box) engineRoot() root { return root(filepath.Dir(filepath.Dir(b.Dir))) }

// volumeFolder is the folder of a volume this box mounts. The path the box
// mounts it at is a link to this folder.
//
// The rules of a volume are for this folder and never for that path. The
// launcher opens each path of its rules as root, before it becomes the
// sandbox's user, and the kernel follows every link on the way. The path a
// volume is mounted at is the client's, and it can lead through a folder
// that a sandbox owns, such as one that a sandbox made in a volume it
// shares: that sandbox could put a link of its own in the place of the
// volume's link, and a rule for the path would be for wherever that link
// leads. This folder is a path of the daemon's, through folders of root's
// that no sandbox writes. A rule for it holds the files the path reaches,
// as Landlock looks at the file a path leads to and not at the path.
func (b *Box) volumeFolder(m engine.Mount) string { return b.engineRoot().volumePath(m.Volume) }

// readable is what this sandbox may read: readPaths of the engine's folder
// and of the NVIDIA device files, and its folder and the folder of every
// volume it mounts, read-only ones included. Where the machine cannot be
// listed, the sandbox reads its own folder and nothing else: no program of
// it would run, which says so.
func (b *Box) readable() []string {
	gpus, err := machineGPUFiles.all()
	var out []string
	if err == nil {
		out, err = readPaths(append([]string{string(b.engineRoot())}, gpus...), os.ReadDir)
	}
	if err != nil {
		out = nil
	}
	out = append(out, b.Dir)
	for _, m := range b.Mounts {
		out = append(out, b.volumeFolder(m))
	}
	return out
}

// writable is what this sandbox may write under: its own folder and the
// folder of every volume it mounts that is not read-only. A read-only
// volume needs nothing here: nothing outside these folders can be written
// at all.
func (b *Box) writable() []string {
	out := []string{b.Dir}
	for _, m := range b.Mounts {
		if !m.ReadOnly {
			out = append(out, b.volumeFolder(m))
		}
	}
	return out
}

// devices are the device files this sandbox may read, write and send an
// ioctl to: devicePaths, and where it was given GPUs, the files of those
// GPUs and the control files of the driver; see gpuFiles. Where the files
// of its GPUs cannot be found now, it gets none of them: a sandbox gets no
// GPU that the daemon cannot name by its file.
func (b *Box) devices() []string {
	gpus, err := machineGPUFiles.of(b.GPUs)
	if err != nil || len(gpus) == 0 {
		return devicePaths
	}
	return append(slices.Clip(devicePaths), gpus...)
}

// writePaths are the paths where writable says a sandbox may write, as its
// programs and its client see them: its own folder and the paths it
// mounts its writable volumes at. They are for what a client is told, and
// never for a rule; see volumeFolder.
func (b *Box) writePaths() []string {
	out := []string{b.Dir}
	for _, m := range b.Mounts {
		if !m.ReadOnly {
			out = append(out, m.Path)
		}
	}
	return out
}

// confine is the confinement of everything that runs in this sandbox. env
// is what one command adds to the sandbox's own environment.
func (b *Box) confine(env []string, first bool) guest.ConfineSpec {
	spec := guest.ConfineSpec{
		UID: b.UID, GID: b.GID, Dir: b.Dir,
		Read: b.readable(), Write: b.writable(), Devices: b.devices(),
		// Its own ports and no others: a server of this sandbox cannot take
		// a port of the next one, and the port a bridge reaches is this
		// sandbox's own.
		Bind:      []guest.PortRange{{Lo: b.PortLo, Hi: b.PortHi}},
		MaxProcs:  b.MaxProcs,
		MaxFiles:  b.MaxFiles,
		Subreaper: first,
		Env:       mergeEnv(b.baseEnv(), env),
	}
	if b.Network {
		// A sandbox with a network reaches what the container reaches, so
		// the ports it may connect to are not held to a range. That a
		// sandbox can reach a port of another sandbox is what one network
		// for all of them means; see docs/security.md.
		spec.Network, spec.AnyPort = true, true
		// A program that asks the kernel for any free port, as a kernel of
		// Jupyter, Ray or a test runner does, gets one from the kernel's
		// ephemeral range, which no sandbox's range is in.
		spec.EphemeralBind = true
	}
	// Without a network it connects to no TCP port at all, and the filter
	// gives it no datagram socket. A rule of Landlock names a port and no
	// address, so a rule for the sandbox's own ports would be a rule for
	// those port numbers on every host there is, and "no network" has to
	// mean none. The programs of such a sandbox reach each other over a
	// socket of the machine itself, in the sandbox's own folder. The port
	// bridge is the one thing that connects to its ports, and it carries a
	// rule of its own; see confineBridge.
	return spec
}

// confineBridge is the confinement of a port bridge of this sandbox. The
// bridge is the daemon's own door into the sandbox, so it may connect to
// the sandbox's own ports and to nothing else, and it listens on none: a
// client of the API must not reach past the sandbox it asked for.
func (b *Box) confineBridge(env []string) guest.ConfineSpec {
	spec := b.confine(env, false)
	spec.Bind, spec.Connect, spec.AnyPort, spec.EphemeralBind = nil, []guest.PortRange{{Lo: b.PortLo, Hi: b.PortHi}}, false, false
	// A bridge carries a stream of TCP and nothing else, so it takes the
	// filter of a sandbox without a network: no datagram socket at all.
	spec.Network = false
	return spec
}

// outsideFolder is the helper's answer to a file operation that would write
// outside the paths the sandbox may write, with the folder named, and ""
// for any other operation. The kernel refuses such a write in any case; the
// helper would say only that a temporary file beside the target could not
// be made, and a client has to be told where it may write instead.
func (b *Box) outsideFolder(encoded string) string {
	spec, err := guest.DecodeFSSpec(encoded)
	if err != nil || !guest.FSWrites(spec.Op) {
		return ""
	}
	paths := []string{spec.Path}
	if spec.Op == "rename" {
		paths = append(paths, spec.To)
	}
	for _, p := range paths {
		if p == "" || b.mayWrite(p) {
			continue
		}
		volumes := b.writePaths()[1:]
		where := "its own folder, " + b.Dir
		if len(volumes) > 0 {
			where += ", and the volumes it mounts that are not read-only: " + strings.Join(volumes, ", ")
		}
		h := guest.FSHeader{Code: guest.CodePermission, Message: fmt.Sprintf("%s is outside the paths this sandbox may write: in the process isolation mode a sandbox writes only in %s. Its commands start in that folder, which the sandbox reports as its workdir", p, where)}
		line, _ := json.Marshal(h)
		return string(line)
	}
	return ""
}

// mayWrite reports whether a path is under a path the sandbox may write. A
// path that is not absolute is the helper's to read against its working
// directory, which is the sandbox's folder.
func (b *Box) mayWrite(p string) bool {
	if !filepath.IsAbs(p) {
		p = filepath.Join(b.Dir, p)
	}
	p = filepath.Clean(p)
	for _, w := range b.writePaths() {
		if p == w || strings.HasPrefix(p, strings.TrimSuffix(w, "/")+"/") {
			return true
		}
	}
	return false
}

// confineFor is the confinement of one process of the sandbox: a port
// bridge's own where argv is the helper's bridge, and the sandbox's
// otherwise. execCheck has already refused a bridge to a port that is not
// the sandbox's.
func (b *Box) confineFor(argv, env []string) guest.ConfineSpec {
	if _, ok := bridgePort(argv); ok {
		return b.confineBridge(env)
	}
	return b.confine(env, false)
}

// mergeEnv puts what one command adds on top of the sandbox's own
// environment. A later entry for the same name wins, as it does for a
// process that is given two.
func mergeEnv(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(extra))
	named := func(e string) string { k, _, _ := strings.Cut(e, "="); return k }
	add := make(map[string]bool, len(extra))
	for _, e := range extra {
		add[named(e)] = true
	}
	for _, e := range base {
		if !add[named(e)] {
			out = append(out, e)
		}
	}
	return append(out, extra...)
}

// bridgePort reads the port a bridge was asked for out of the helper's
// command line, and reports whether this is a bridge at all.
func bridgePort(argv []string) (int, bool) {
	if len(argv) != 3 || argv[0] != guest.Path || argv[1] != "bridge" {
		return 0, false
	}
	port, err := strconv.Atoi(argv[2])
	if err != nil {
		return 0, false
	}
	return port, true
}

// checkBridge refuses a bridge to a port that is not this sandbox's own.
// The kernel refuses it as well, where it governs ports; this says why.
func (b *Box) checkBridge(port int) error {
	if port < b.PortLo || port > b.PortHi {
		return fmt.Errorf("%w: port %d is not this sandbox's: in the process isolation mode every sandbox has a range of ports of its own, and this one has %d to %d. A server in the sandbox reads the range from %s and %s, or takes the one port %s names", engine.ErrInvalid, port, b.PortLo, b.PortHi, EnvPortMin, EnvPortMax, EnvPort)
	}
	return nil
}

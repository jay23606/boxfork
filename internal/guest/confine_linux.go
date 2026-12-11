//go:build linux && (amd64 || arm64)

package guest

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"
)

// The numbers of the Landlock system calls. The three are the same on amd64
// and on arm64: they were added to the one numbering that both follow.
const (
	sysLandlockCreateRuleset = 444
	sysLandlockAddRule       = 445
	sysLandlockRestrictSelf  = 446
)

// landlockVersion asks landlock_create_ruleset for the kernel's ABI instead
// of a ruleset.
const landlockVersion = 1 << 0

// What Landlock can be asked to govern about files.
const (
	fsExecute = 1 << iota
	fsWriteFile
	fsReadFile
	fsReadDir
	fsRemoveDir
	fsRemoveFile
	fsMakeChar
	fsMakeDir
	fsMakeReg
	fsMakeSock
	fsMakeFifo
	fsMakeBlock
	fsMakeSym
	fsRefer    // from ABI 2
	fsTruncate // from ABI 3
	fsIoctlDev // from ABI 5
)

// fileRights are the rights a path that is not a directory can have. The
// rest of them are about what a directory holds, and the kernel refuses a
// rule that asks for one of those for anything but a directory.
const fileRights = fsExecute | fsWriteFile | fsReadFile | fsTruncate | fsIoctlDev

// What Landlock can be asked to govern about TCP ports, from ABI 4.
const (
	netBindTCP = 1 << iota
	netConnectTCP
)

// The kinds of Landlock rule.
const (
	rulePathBeneath = 1
	ruleNetPort     = 2
)

// prctl calls the daemon and the launcher make.
const (
	prSetNoNewPrivs     = 38
	prSetSeccomp        = 22
	prGetSeccomp        = 21
	prSetChildSubreaper = 36
	seccompModeFilter   = 2
)

// LandlockABI is the Landlock ABI of this kernel, or an error when the
// kernel has no Landlock at all. The number says what Landlock can be
// asked to govern here: files from 1, moving a file between directories
// from 2, shortening a file from 3, TCP ports from 4, an ioctl on a device
// from 5.
func LandlockABI() (int, error) {
	abi, _, errno := syscall.RawSyscall(sysLandlockCreateRuleset, 0, 0, landlockVersion)
	if errno != 0 {
		return 0, fmt.Errorf("this kernel has no Landlock: %w", errno)
	}
	return int(abi), nil
}

// SeccompOK reports whether this kernel takes a seccomp filter. A kernel
// built without one answers the question with an error.
func SeccompOK() error {
	// PR_GET_SECCOMP of a process under no filter answers 0. A kernel
	// without seccomp answers EINVAL.
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prGetSeccomp, 0, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("this kernel takes no seccomp filter: %w", errno)
	}
	return nil
}

// Enforcement is what a kernel's Landlock really holds a process to. It
// is measured and not read off the ABI: a kernel can report an ABI, take
// a ruleset and every rule of it without a word, and then hold nothing to
// it. Kernel 7.1 on the machine this was written on does that for ports.
type Enforcement struct {
	// Files is whether a read of a path no rule allows is refused. The
	// process isolation mode rests on this: without it a sandbox could
	// read and write the whole machine.
	Files bool
	// Ports is whether a listen on a TCP port no rule allows is refused.
	// Without it a sandbox can take a port of another sandbox's range.
	Ports bool
	// Why says what could not be measured, where something could not be.
	Why string
}

// Enforces measures what this kernel's Landlock really enforces.
//
// It makes a ruleset that governs reading a file and listening on a TCP
// port, allows neither anywhere, and holds one thread of this process to
// it. On that thread it then reads a file and listens on a port: each one
// that is refused is one the kernel enforces. The thread is given up
// afterwards and is never used for anything else, so nothing else of this
// process is held to that ruleset.
func Enforces() (Enforcement, error) {
	out := make(chan Enforcement, 1)
	// A goroutine that locks its thread and ends takes the thread with it,
	// which is what keeps the restriction off the rest of the daemon.
	go func() {
		runtime.LockOSThread()
		out <- measure()
	}()
	return <-out, nil
}

// measure is the body of Enforces, on the thread it restricts.
func measure() Enforcement {
	var e Enforcement
	abi, err := LandlockABI()
	if err != nil {
		e.Why = err.Error()
		return e
	}
	attr := make([]byte, 16)
	binary.NativeEndian.PutUint64(attr[0:], fsReadFile)
	size := uintptr(8)
	if abi >= 4 {
		binary.NativeEndian.PutUint64(attr[8:], netBindTCP)
		size = 16
	}
	fd, _, errno := syscall.RawSyscall(sysLandlockCreateRuleset, uintptr(unsafe.Pointer(&attr[0])), size, 0)
	if errno != 0 {
		e.Why = "making a ruleset to measure: " + errno.Error()
		return e
	}
	defer syscall.Close(int(fd))
	if err := prctl(prSetNoNewPrivs, 1); err != nil {
		e.Why = "asking for no new privileges: " + err.Error()
		return e
	}
	if _, _, errno := syscall.RawSyscall(sysLandlockRestrictSelf, fd, 0, 0); errno != 0 {
		e.Why = "applying a ruleset to measure: " + errno.Error()
		return e
	}
	// No rule allows either of these, so a kernel that enforces refuses
	// both.
	if f, err := syscall.Open("/proc/self/stat", syscall.O_RDONLY, 0); err != nil {
		e.Files = err == syscall.EACCES || err == syscall.EPERM
	} else {
		syscall.Close(f)
	}
	if abi >= 4 {
		e.Ports, e.Why = measurePorts(e.Why)
	}
	return e
}

// measurePorts listens on a port no rule allows, in the two ways a
// program listens on a port: the bind call on a socket of its own, and the
// Go library's own listener. Both have to be refused for the kernel to be
// said to govern ports, because a sandbox runs whichever of them it likes.
//
// Kernel 7.1.8 refuses the first and allows the second, for a reason this
// could not find; see the note in docs/security.md. A kernel that answers
// like that governs nothing a sandbox cannot get around, so it is reported
// as governing nothing.
//
// A port that something else holds says nothing, so a few are tried: no
// measurement of this may depend on a port being free.
func measurePorts(why string) (bool, string) {
	last := error(nil)
	for _, port := range []int{45001, 45002, 45003, 45004} {
		s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
		if err != nil {
			return false, join(why, "making a socket to measure: "+err.Error())
		}
		err = syscall.Bind(s, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}})
		syscall.Close(s)
		switch {
		case err == nil:
			return false, join(why, "a listen on a port no rule allowed was not refused")
		case err == syscall.EACCES || err == syscall.EPERM:
			// The same port, through the library a program is more likely
			// to use.
			ln, lerr := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if lerr == nil {
				ln.Close()
				return false, join(why, "the bind call was refused for a port no rule allowed, and a listener of the Go library on the same port was not")
			}
			return true, why
		default:
			last = err
		}
	}
	return false, join(why, "every port tried was taken, the last by: "+last.Error())
}

func join(why, add string) string {
	if why == "" {
		return add
	}
	return why + "; " + add
}

// handledFS is what a ruleset of this ABI can govern about files. A right
// the kernel does not know cannot be asked for: the kernel refuses the
// whole ruleset for it.
func handledFS(abi int) uint64 {
	var fs uint64 = fsExecute | fsWriteFile | fsReadFile | fsReadDir |
		fsRemoveDir | fsRemoveFile | fsMakeChar | fsMakeDir | fsMakeReg |
		fsMakeSock | fsMakeFifo | fsMakeBlock | fsMakeSym
	// Without this right the kernel refuses every move of a file from one
	// directory to another, so a sandbox could not move its own files
	// about. It is asked for and given on the sandbox's own folder.
	if abi >= 2 {
		fs |= fsRefer
	}
	if abi >= 3 {
		fs |= fsTruncate
	}
	// Without this right on its terminal a program could not ask the
	// terminal its size, so it is asked for and given on the device files.
	if abi >= 5 {
		fs |= fsIoctlDev
	}
	return fs
}

// runConfine implements `guest confine -- <command> [argument...]`, with the
// spec on descriptor ConfineSpecFD.
//
// It applies the confinement to its own thread and execs the command. It
// returns only when something stopped it, and it then runs nothing: a
// program that could not be confined does not run at all.
func runConfine(args []string, errOut io.Writer) int {
	// The spec first, and the descriptor closed at once, so that nothing of
	// it is open in this process past this line and nothing of it reaches
	// the program this execs.
	in := os.NewFile(ConfineSpecFD, "the confinement spec")
	spec, err := readConfineSpec(in)
	in.Close()
	var argv []string
	if err == nil {
		argv, err = splitConfine(args)
	}
	if err == nil {
		err = checkConfineSpec(spec)
	}
	if err == nil {
		err = confine(spec, argv)
	}
	fmt.Fprintln(errOut, "guest confine:", oneLine(err.Error()))
	return 1
}

// confine is runConfine's work. It never returns nil: either the exec
// replaced this program or something stopped it.
func confine(spec ConfineSpec, argv []string) error {
	// Landlock and a seccomp filter hold for the thread that sets them, and
	// an exec keeps what the thread that execs had. So all of it is set on
	// this one thread, which is never given up again.
	runtime.LockOSThread()

	// Before everything else: without this a seccomp filter and Landlock
	// need a privilege this process is about to give away, and a program
	// with the set-user-id bit could still gain rights.
	if err := prctl(prSetNoNewPrivs, 1); err != nil {
		return fmt.Errorf("asking for no new privileges: %w", err)
	}
	if spec.Subreaper {
		// The sandbox's first process collects the sandbox's processes that
		// lose their parent, so a sandbox that ran a thousand commands does
		// not leave a thousand of them behind.
		if err := prctl(prSetChildSubreaper, 1); err != nil {
			return fmt.Errorf("asking to collect the sandbox's orphaned processes: %w", err)
		}
	}

	// The ruleset is built while this process can still open any path. What
	// it holds is only read by the kernel, so it is built before the user
	// is given up and applied after.
	ruleset, err := buildRuleset(spec)
	if err != nil {
		return err
	}
	defer syscall.Close(ruleset)

	if err := setLimits(spec); err != nil {
		return err
	}
	// The groups first: after the user is given up this process may no
	// longer choose its groups, and one left over would be rights kept.
	if err := syscall.Setgroups([]int{spec.GID}); err != nil {
		return fmt.Errorf("setting the sandbox's groups: %w", err)
	}
	if err := syscall.Setgid(spec.GID); err != nil {
		return fmt.Errorf("becoming group %d: %w", spec.GID, err)
	}
	if err := syscall.Setuid(spec.UID); err != nil {
		return fmt.Errorf("becoming user %d: %w", spec.UID, err)
	}
	// Said back by the kernel, not taken on trust: everything that keeps
	// one sandbox from another rests on this one step.
	if uid, gid := syscall.Geteuid(), syscall.Getegid(); uid != spec.UID || gid != spec.GID {
		return fmt.Errorf("this process was to run as user %d and group %d and runs as %d and %d", spec.UID, spec.GID, uid, gid)
	}

	if _, _, errno := syscall.RawSyscall(sysLandlockRestrictSelf, uintptr(ruleset), 0, 0); errno != 0 {
		return fmt.Errorf("applying Landlock: %w", errno)
	}
	if err := syscall.Chdir(spec.Dir); err != nil {
		return fmt.Errorf("entering the sandbox's folder: %w", err)
	}
	filter, err := seccompFilter()
	if err != nil {
		return err
	}
	if err := setSeccomp(filter); err != nil {
		return fmt.Errorf("applying the seccomp filter: %w", err)
	}
	// Last of all, and on this same thread, so that the program starts with
	// every one of the steps above.
	return fmt.Errorf("running %s: %w", argv[0], syscall.Exec(argv[0], argv, spec.Env))
}

func prctl(option, arg uintptr) error {
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, option, arg, 0, 0, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

// setLimits caps what the sandbox's user may take of the machine. The
// limits are set before the user is given up, because a process that is no
// longer root can only lower them further.
func setLimits(spec ConfineSpec) error {
	// A core file would be written where the kernel is told to write it,
	// which is not the sandbox's to choose.
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return fmt.Errorf("setting the limit on core files: %w", err)
	}
	if spec.MaxProcs > 0 {
		n := uint64(spec.MaxProcs)
		// Linux counts this one for each user, which is what makes it a
		// limit of the sandbox and not of one process of it.
		if err := syscall.Setrlimit(rlimitNProc, &syscall.Rlimit{Cur: n, Max: n}); err != nil {
			return fmt.Errorf("setting the limit of %d processes: %w", spec.MaxProcs, err)
		}
	}
	if spec.MaxFiles > 0 {
		n := uint64(spec.MaxFiles)
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: n, Max: n}); err != nil {
			return fmt.Errorf("setting the limit of %d open files: %w", spec.MaxFiles, err)
		}
	}
	return nil
}

// What Go's syscall package leaves out on one instruction set or the other,
// and what the kernel has the same on both of ours.
const (
	// rlimitNProc is the limit on how many processes one user may have.
	rlimitNProc = 6
	// oPath opens a path to name it, without opening what is there, which
	// is what Landlock takes to say which directory a rule is for.
	oPath = 0x200000
)

// buildRuleset makes the Landlock ruleset of a sandbox and returns its file
// descriptor. The caller closes it.
func buildRuleset(spec ConfineSpec) (int, error) {
	abi, err := LandlockABI()
	if err != nil {
		return -1, err
	}
	fs := handledFS(abi)
	// A ruleset that governs nothing about ports leaves every port open, so
	// the ports are only governed where the kernel can and where the
	// sandbox is to be held to a range.
	var net uint64
	if abi >= 4 {
		if len(spec.Bind) > 0 || !spec.AnyPort {
			net |= netBindTCP
		}
		if !spec.AnyPort {
			net |= netConnectTCP
		}
	}
	// struct landlock_ruleset_attr: the files, then the ports, then what is
	// scoped. Only as much of it is passed as is filled in, so an older
	// kernel is not asked about a field it does not have.
	attr := make([]byte, 16)
	binary.NativeEndian.PutUint64(attr[0:], fs)
	binary.NativeEndian.PutUint64(attr[8:], net)
	size := uintptr(8)
	if abi >= 4 {
		size = 16
	}
	fd, _, errno := syscall.RawSyscall(sysLandlockCreateRuleset, uintptr(unsafe.Pointer(&attr[0])), size, 0)
	if errno != 0 {
		return -1, fmt.Errorf("making the Landlock ruleset: %w", errno)
	}
	ruleset := int(fd)
	// Everything of the machine the sandbox may read and run: the programs
	// and the libraries it uses. Nothing of it may be written.
	for _, p := range spec.Read {
		if err := allowPath(ruleset, p, fs&(fsExecute|fsReadFile|fsReadDir)); err != nil {
			syscall.Close(ruleset)
			return -1, err
		}
	}
	// Its own folder and its writable volumes: everything the ruleset
	// governs, so that it is an ordinary place to work in.
	for _, p := range spec.Write {
		if err := allowPath(ruleset, p, fs); err != nil {
			syscall.Close(ruleset)
			return -1, err
		}
	}
	// The device files and the kernel's own files: read and written, and an
	// ioctl sent to them, but nothing made or deleted there.
	for _, p := range spec.Devices {
		if err := allowPath(ruleset, p, fs&(fsExecute|fsReadFile|fsReadDir|fsWriteFile|fsTruncate|fsIoctlDev)); err != nil {
			syscall.Close(ruleset)
			return -1, err
		}
	}
	if net&netBindTCP != 0 {
		if err := allowPorts(ruleset, netBindTCP, spec.Bind); err != nil {
			syscall.Close(ruleset)
			return -1, err
		}
	}
	if net&netConnectTCP != 0 {
		if err := allowPorts(ruleset, netConnectTCP, spec.Connect); err != nil {
			syscall.Close(ruleset)
			return -1, err
		}
	}
	return ruleset, nil
}

// allowPath lets the sandbox do access to everything under path. A path
// this machine does not have is left out: the paths are what a sandbox may
// use, not what it must have.
func allowPath(ruleset int, path string, access uint64) error {
	if access == 0 {
		return nil
	}
	fd, err := syscall.Open(path, oPath|syscall.O_CLOEXEC, 0)
	if err != nil {
		if err == syscall.ENOENT {
			return nil
		}
		return fmt.Errorf("opening %s to allow it: %w", path, err)
	}
	defer syscall.Close(fd)
	// A right that only a directory can have is refused for anything else,
	// so a rule for one file asks only for what a file can have.
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("looking at %s to allow it: %w", path, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		access &= fileRights
		if access == 0 {
			return nil
		}
	}
	// struct landlock_path_beneath_attr, which the kernel reads packed:
	// the rights, and then the directory, with no room between them.
	var attr [12]byte
	binary.NativeEndian.PutUint64(attr[0:], access)
	binary.NativeEndian.PutUint32(attr[8:], uint32(fd))
	if _, _, errno := syscall.RawSyscall6(sysLandlockAddRule, uintptr(ruleset), rulePathBeneath, uintptr(unsafe.Pointer(&attr[0])), 0, 0, 0); errno != 0 {
		return fmt.Errorf("allowing %s: %w", path, errno)
	}
	return nil
}

// allowPorts lets the sandbox use each port of the ranges. Landlock takes
// one port at a time, so a range is one rule a port.
func allowPorts(ruleset int, access uint64, ranges []PortRange) error {
	for _, r := range ranges {
		for port := r.Lo; port <= r.Hi; port++ {
			// struct landlock_net_port_attr: the rights, then the port.
			var attr [16]byte
			binary.NativeEndian.PutUint64(attr[0:], access)
			binary.NativeEndian.PutUint64(attr[8:], uint64(port))
			if _, _, errno := syscall.RawSyscall6(sysLandlockAddRule, uintptr(ruleset), ruleNetPort, uintptr(unsafe.Pointer(&attr[0])), 0, 0, 0); errno != 0 {
				return fmt.Errorf("allowing port %d: %w", port, errno)
			}
		}
	}
	return nil
}

// sockFilter is one instruction of a seccomp filter.
type sockFilter struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

// The instructions the filter is made of.
const (
	bpfLoadWord    = 0x20 // BPF_LD | BPF_W | BPF_ABS
	bpfJumpIfEqual = 0x15 // BPF_JMP | BPF_JEQ | BPF_K
	bpfReturn      = 0x06 // BPF_RET | BPF_K
)

// What the filter answers with.
const (
	// seccompAllow lets the call through.
	seccompAllow = 0x7fff0000
	// seccompRefuse answers the call with "operation not permitted", so a
	// program sees a refusal it can report instead of being killed.
	seccompRefuse = 0x00050000 | uint32(syscall.EPERM)
)

// Where the kernel puts what the filter reads.
const (
	seccompNumber = 0 // the system call's number
	seccompArch   = 4 // which instruction set it was made from
)

// seccompFilter builds the filter every process of a sandbox runs under. It
// refuses the calls a sandbox does not need and that widen what the kernel
// gives it: tracing another process, the mount calls, loading a module,
// reading the kernel's log, and the rest of refusedCalls.
//
// It is a list of refusals and not a list of what is allowed, because a
// sandbox runs the user's own programs: a compiler, a package manager, a
// language's runtime. Which calls those make is not a list anyone can keep.
func seccompFilter() ([]sockFilter, error) {
	calls := refusedCalls()
	if len(calls) == 0 || len(calls) > 250 {
		// The jumps below are one byte each, so the list has to fit in them.
		return nil, fmt.Errorf("the seccomp filter refuses %d calls, which it cannot hold", len(calls))
	}
	out := make([]sockFilter, 0, len(calls)+5)
	// A program made for another instruction set would be read with the
	// wrong numbers, so it is refused as a whole: the sandbox runs the
	// programs of this machine.
	out = append(out,
		sockFilter{code: bpfLoadWord, k: seccompArch},
		sockFilter{code: bpfJumpIfEqual, k: auditArch, jt: 1},
		sockFilter{code: bpfReturn, k: seccompRefuse},
		sockFilter{code: bpfLoadWord, k: seccompNumber},
	)
	// Each refusal jumps over the rest of them and over the answer that
	// lets a call through.
	for i, c := range calls {
		out = append(out, sockFilter{code: bpfJumpIfEqual, k: uint32(c.nr), jt: uint8(len(calls) - i)})
	}
	out = append(out,
		sockFilter{code: bpfReturn, k: seccompAllow},
		sockFilter{code: bpfReturn, k: seccompRefuse},
	)
	return out, nil
}

// setSeccomp puts the filter on this thread. prctl is used and not the
// seccomp call itself, because its number is not the same on every
// instruction set and prctl's is.
func setSeccomp(filter []sockFilter) error {
	// struct sock_fprog: how many instructions, and where they are.
	prog := struct {
		len uint16
		_   [6]byte
		at  *sockFilter
	}{len: uint16(len(filter)), at: &filter[0]}
	_, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetSeccomp, seccompModeFilter, uintptr(unsafe.Pointer(&prog)), 0, 0, 0)
	runtime.KeepAlive(filter)
	if errno != 0 {
		return errno
	}
	return nil
}

// ConfinedAs reports the user a process of this machine runs as, for a
// caller that has to know whether the confinement took. It is here, beside
// the launcher, so that the one answer serves the launcher's own check and
// the daemon's.
func ConfinedAs(pid int) (int, error) {
	st, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	if err != nil {
		return 0, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("this system does not say who a process belongs to")
	}
	return int(sys.Uid), nil
}

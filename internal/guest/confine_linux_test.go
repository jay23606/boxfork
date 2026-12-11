//go:build linux && (amd64 || arm64)

package guest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"boxfork/internal/guestbin"
	"boxfork/internal/kerneltest"
)

// These tests are about the launcher of the process isolation mode: the
// filter it puts on a sandbox's processes, what it refuses to run, and what
// a program that went through it may do. The last two run the real helper
// binary, because what is being tested is what happens between a fork and
// an exec, and nothing of that can be seen from inside this process.
//
// Each test says what is missing where it cannot run, so a run on a machine
// without root, without Landlock or without a seccomp filter says so
// instead of passing quietly.

// theSpareUser is the user the launcher is told to become in these tests.
// It is no user of a Linux machine's own and no user of a sandbox: it is
// only a number for the kernel to hold a process to.
const theSpareUser = 65123

// launcherWait is how long a launcher has to confine a program and end.
const launcherWait = 30 * time.Second

// childMark turns this test binary into the program the launcher confines.
// The checks of TestAConfinedProgramRunsAsItsOwnUserAndIsHeldToItsFolder
// have to be made from inside the confinement, and the one that matters
// most is a ptrace call, which no program of an ordinary image makes to
// order.
const childMark = "BOXFORK_TEST_CONFINED_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(childMark) != "" {
		os.Exit(confinedChild(os.Stdout))
	}
	os.Exit(m.Run())
}

// confinedChild says what this process may do, one line a rule, for the
// test that reads the lines back.
func confinedChild(out io.Writer) int {
	// Before anything else opens a descriptor of its own: the pipe the
	// launcher read its spec from must be closed by the time it execs.
	fmt.Fprintf(out, "pipes=%s\n", pipesBeyondTheThree())
	fmt.Fprintf(out, "uid=%d\n", os.Geteuid())
	// The sandbox's own folder, which the launcher made this process's
	// working directory.
	if err := os.WriteFile(writtenByTheSandbox, []byte("x"), 0o600); err != nil {
		fmt.Fprintf(out, "own-folder=refused: %v\n", err)
	} else {
		fmt.Fprintln(out, "own-folder=written")
	}
	// The machine's /tmp, which every sandbox would share. Its permissions
	// let anyone write there, so what refuses this is Landlock.
	name := fmt.Sprintf("/tmp/boxfork-should-not-be-here-%d", os.Getpid())
	if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
		fmt.Fprintf(out, "machine-tmp=refused: %v\n", err)
	} else {
		os.Remove(name)
		fmt.Fprintln(out, "machine-tmp=written")
	}
	// PTRACE_TRACEME, which the kernel grants any process that is not
	// already traced, so what refuses this is the seccomp filter. The
	// answer is written before anything else happens: a process that is
	// traced stops at its next signal.
	_, _, errno := syscall.RawSyscall(syscall.SYS_PTRACE, ptraceTraceMe, 0, 0)
	if errno != 0 {
		fmt.Fprintf(out, "ptrace=refused: %v\n", errno)
	} else {
		fmt.Fprintln(out, "ptrace=allowed")
	}
	// A listener of the Go library on a port outside the range the spec
	// gives, which asks for multipath TCP first.
	if ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(outsideTheRange)); err != nil {
		fmt.Fprintf(out, "golisten=refused: %v\n", err)
	} else {
		ln.Close()
		fmt.Fprintln(out, "golisten=allowed")
	}
	// A listener that asks the kernel to pick its port, as a kernel of
	// Jupyter or a test runner does: port 0.
	fmt.Fprintf(out, "port0=%s\n", bindPortZero())
	// A socket of multipath TCP, which Landlock's port rules do not govern,
	// and a socket of UDP, which the sandbox of these tests has no network
	// for. Nothing but the seccomp filter refuses either one.
	for _, s := range []struct {
		name       string
		typ, proto int
	}{{"mptcp", syscall.SOCK_STREAM, 262}, {"udp", syscall.SOCK_DGRAM, 0}, {"tcp", syscall.SOCK_STREAM, 0}} {
		if fd, err := syscall.Socket(syscall.AF_INET, s.typ, s.proto); err != nil {
			fmt.Fprintf(out, "%s=refused: %v\n", s.name, err)
		} else {
			syscall.Close(fd)
			fmt.Fprintf(out, "%s=allowed\n", s.name)
		}
	}
	return 0
}

// pipesBeyondTheThree names each descriptor above the standard three that
// is a pipe, or says "none". The confined program's own outputs are pipes
// of the test, on descriptors 1 and 2, and nothing else of it is.
func pipesBeyondTheThree() string {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return "unknown: " + err.Error()
	}
	var pipes []string
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil || fd <= 2 {
			continue
		}
		if to, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(to, "pipe:") {
			pipes = append(pipes, fmt.Sprintf("%d:%s", fd, to))
		}
	}
	if len(pipes) == 0 {
		return "none"
	}
	return strings.Join(pipes, ",")
}

// ptraceTraceMe is PTRACE_TRACEME, the one ptrace request a process makes
// about itself.
const ptraceTraceMe = 0

// bindPortZero binds a socket of plain TCP to port 0 of the loopback and
// says the port the kernel picked, or why it was refused.
func bindPortZero() string {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return "refused: " + err.Error()
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		return "refused: " + err.Error()
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		return "refused: " + err.Error()
	}
	return "allowed:" + strconv.Itoa(sa.(*syscall.SockaddrInet4).Port)
}

// outsideTheRange is a port outside the range aConfinement gives.
const outsideTheRange = 20040

// writtenByTheSandbox is the file the confined program writes in the
// sandbox's folder.
const writtenByTheSandbox = "written-by-the-sandbox"

// TestTheTableOfThisInstructionSetNumbersCallsAsTheGoLibraryDoes holds the
// numbers of the table of the instruction set this test runs on against
// the Go library's own, for every call the library names. The tables are
// written out so that both are built on every machine; this is what keeps
// a number in them from being a number of the wrong call.
func TestTheTableOfThisInstructionSetNumbersCallsAsTheGoLibraryDoes(t *testing.T) {
	byName := map[string]int{
		"socket": nativeCalls.socket, "socketpair": nativeCalls.socketpair, "clone": nativeCalls.clone,
		"sendto": nativeCalls.sendto, "sendmsg": nativeCalls.sendmsg, "sendmmsg": nativeCalls.sendmmsg,
	}
	for _, c := range nativeCalls.refusedCalls() {
		byName[c.name] = c.nr
	}
	if len(goNumbers) < 20 {
		t.Fatalf("only %d calls are held against the Go library; the list of this instruction set is too short to say anything", len(goNumbers))
	}
	for name, want := range goNumbers {
		got, ok := byName[name]
		if !ok {
			t.Errorf("the table of %s has no %s", runtime.GOARCH, name)
			continue
		}
		if got != want {
			t.Errorf("the table of %s numbers %s %d, and the Go library numbers it %d", runtime.GOARCH, name, got, want)
		}
	}
	if nativeCalls.arch != runtime.GOARCH {
		t.Errorf("the table built into the %s helper is the one of %s", runtime.GOARCH, nativeCalls.arch)
	}
}

// TestTheFilterAnswersWithLinuxsOwnErrorNumbers holds the error numbers the
// filter answers with, which are written out, against this kernel's.
func TestTheFilterAnswersWithLinuxsOwnErrorNumbers(t *testing.T) {
	for _, n := range []struct {
		name      string
		ours, gos uint32
	}{
		{"EPERM", linuxEPERM, uint32(syscall.EPERM)},
		{"ENOSYS", linuxENOSYS, uint32(syscall.ENOSYS)},
		{"EPROTONOSUPPORT", linuxEPROTONOSUPPORT, uint32(syscall.EPROTONOSUPPORT)},
		{"ESOCKTNOSUPPORT", linuxESOCKTNOSUPPORT, uint32(syscall.ESOCKTNOSUPPORT)},
		{"EOPNOTSUPP", linuxEOPNOTSUPP, uint32(syscall.EOPNOTSUPP)},
		{"EAFNOSUPPORT", linuxEAFNOSUPPORT, uint32(syscall.EAFNOSUPPORT)},
	} {
		if n.ours != n.gos {
			t.Errorf("the filter answers %s with %d, and this kernel numbers it %d", n.name, n.ours, n.gos)
		}
	}
}

// TestTheLauncherRunsNothingItCannotConfine is the whole promise of the
// launcher: a program that cannot be confined does not run at all. Each
// case gives it a spec that cannot be applied and looks for the trace the
// program would have left.
func TestTheLauncherRunsNothingItCannotConfine(t *testing.T) {
	needsRoot(t)
	helper := theHelper(t)
	cases := []struct {
		what string
		spec func(dir string) ConfineSpec
		says string
	}{
		{
			what: "a sandbox as root",
			spec: func(dir string) ConfineSpec {
				s := aConfinement(dir)
				s.UID, s.GID = 0, 0
				return s
			},
			says: "root",
		},
		{
			what: "a folder that is not there",
			spec: func(dir string) ConfineSpec {
				s := aConfinement(dir)
				s.Dir = filepath.Join(dir, "no-such-folder")
				return s
			},
			says: "folder",
		},
		{
			what: "no path the sandbox may read",
			spec: func(dir string) ConfineSpec {
				s := aConfinement(dir)
				s.Read = nil
				return s
			},
			says: "read",
		},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			// Anyone may write in it, so a program that ran leaves the trace
			// whatever user the launcher had got to.
			dir := openDir(t)
			trace := filepath.Join(dir, "the-program-ran")
			_, errOut, code := ranLauncher(t, helper, c.spec(dir), "/bin/sh", "-c", "echo ran > "+trace)
			if code == 0 {
				t.Errorf("the launcher ended with status 0 for %s; a confinement that cannot be applied is a failure", c.what)
			}
			if !strings.HasPrefix(errOut, "guest confine:") {
				t.Errorf("the launcher's error output is %q, want a line that says it is the launcher speaking", errOut)
			}
			if !strings.Contains(errOut, c.says) {
				t.Errorf("the launcher said %q, which does not say that the trouble is %s", strings.TrimSpace(errOut), c.what)
			}
			if _, err := os.Stat(trace); err == nil {
				t.Errorf("the program ran with %s: it left %s behind", c.what, trace)
			} else if !os.IsNotExist(err) {
				t.Errorf("looking for the trace the program would have left: %v", err)
			}
		})
	}
}

// TestEnforcesLeavesTheRestOfThisProcessAsItWas is the one thing the
// measurement must not do. It restricts a thread of the live daemon to find
// out what the kernel holds a process to, and a daemon that lost the right
// to read a file or to listen on a port would be a daemon that cannot serve
// anything.
func TestEnforcesLeavesTheRestOfThisProcessAsItWas(t *testing.T) {
	if _, err := LandlockABI(); err != nil {
		kerneltest.Absent(t, "this kernel has no Landlock, so there is nothing to measure: %v", err)
	}
	const readable = "/proc/self/stat"
	if _, err := os.ReadFile(readable); err != nil {
		kerneltest.Absent(t, "this process cannot read %s even before the measurement: %v", readable, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		kerneltest.Absent(t, "this process cannot listen on a port even before the measurement: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	// Twice: the daemon measures at every start, and a measurement that
	// took a thread's rights with it would show on the second one.
	for i := 1; i <= 2; i++ {
		held, err := Enforces()
		if err != nil {
			t.Fatalf("measurement %d: %v", i, err)
		}
		if held.Why != "" {
			t.Logf("measurement %d could not measure everything: %s", i, held.Why)
		}
		if _, err := os.ReadFile(readable); err != nil {
			t.Fatalf("after measurement %d this process can no longer read %s: %v", i, readable, err)
		}
		again, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatalf("after measurement %d this process can no longer listen on port %d, which it could before: %v", i, port, err)
		}
		again.Close()
	}
}

// TestAConfinedProgramRunsAsItsOwnUserAndIsHeldToItsFolder runs the real
// launcher on a real spec and reads what the program it started says about
// what the kernel lets it do. Every rule is one assertion of its own, so a
// failure names the rule that broke.
func TestAConfinedProgramRunsAsItsOwnUserAndIsHeldToItsFolder(t *testing.T) {
	needsRoot(t)
	needsEnforcedLandlock(t)
	if err := SeccompOK(); err != nil {
		kerneltest.Absent(t, "this kernel takes no seccomp filter, so a refused call cannot be refused: %v", err)
	}
	helper := theHelper(t)
	base := openDir(t)
	// The program the launcher confines is this test binary, which says
	// what it may do and nothing else; see confinedChild.
	child := filepath.Join(base, "child")
	copyBinary(t, self(t), child)
	dir := filepath.Join(base, "sandbox")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, theSpareUser, theSpareUser); err != nil {
		t.Fatalf("giving the sandbox's folder to user %d: %v", theSpareUser, err)
	}
	spec := aConfinement(dir)
	spec.Env = []string{childMark + "=1", "HOME=" + dir, "PATH=/usr/bin:/bin"}
	out, errOut, code := ranLauncher(t, helper, spec, child)
	if code != 0 {
		t.Fatalf("the confined program ended with status %d; it said %q and the launcher said %q", code, out, errOut)
	}
	said := saidByTheChild(t, out)

	if got := said["pipes"]; got != "none" {
		t.Errorf("the confined program holds the pipe the launcher read its spec from (%s): the launcher must close it before it execs", got)
	}
	if got := said["uid"]; got != strconv.Itoa(theSpareUser) {
		t.Errorf("the confined program runs as user %q, want %d: nothing of a sandbox runs as the daemon's own user", got, theSpareUser)
	}
	if got := said["own-folder"]; got != "written" {
		t.Errorf("the confined program cannot write in the sandbox's own folder: %s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, writtenByTheSandbox)); err != nil {
		t.Errorf("the file the confined program wrote is not in the sandbox's folder: %v", err)
	}
	if got := said["machine-tmp"]; !strings.HasPrefix(got, "refused") {
		t.Errorf("the confined program wrote to the machine's /tmp, which every sandbox would share: %s", got)
	}
	if got := said["ptrace"]; !strings.HasPrefix(got, "refused") {
		t.Errorf("the confined program may make a ptrace call, so it may read and write another process: %s", got)
	}
	if got, want := said["mptcp"], "refused: "+syscall.EPROTONOSUPPORT.Error(); got != want {
		t.Errorf("the confined program's socket of multipath TCP: %s, want %s, so that a program falls back to plain TCP, which Landlock governs", got, want)
	}
	if got, want := said["udp"], "refused: "+syscall.ESOCKTNOSUPPORT.Error(); got != want {
		t.Errorf("the confined program, which has no network, made a UDP socket: %s, want %s", got, want)
	}
	if got := said["tcp"]; got != "allowed" {
		t.Errorf("the confined program cannot make a socket of plain TCP: %s", got)
	}
	// This spec has no network and no rule for port 0, so a listener that
	// asks the kernel to pick its port is refused where ports are governed.
	if held, err := Enforces(); err == nil && held.Ports && !strings.HasPrefix(said["port0"], "refused") {
		t.Errorf("a program with no rule for port 0 bound it: %s", said["port0"])
	}
	// What the daemon reports about ports is what a confined program meets:
	// a listener outside its range is refused exactly where the
	// measurement says the kernel governs ports.
	held, err := Enforces()
	if err != nil {
		t.Fatalf("measuring what the kernel enforces: %v", err)
	}
	refused := strings.HasPrefix(said["golisten"], "refused") && strings.Contains(said["golisten"], "permission denied")
	if refused != held.Ports {
		t.Errorf("a listener of the Go library outside the range was %s, and the measurement says ports=%v (%s)", said["golisten"], held.Ports, held.Why)
	}
}

// TestAProgramWithANetworkMayAskTheKernelForAPort is the rule for port 0 of
// a sandbox with a network. The kernel picks the port from its ephemeral
// range, which the daemon keeps every sandbox's range out of, so a program
// that asks for any port, as a kernel of Jupyter, Ray or a test runner
// does, gets one that no sandbox has; and the rule opens no fixed port.
func TestAProgramWithANetworkMayAskTheKernelForAPort(t *testing.T) {
	needsRoot(t)
	needsEnforcedLandlock(t)
	held, err := Enforces()
	if err != nil || !held.Ports {
		kerneltest.Absent(t, "this kernel holds no program to its ports (%v, %s), so a rule for port 0 shows nothing", err, held.Why)
	}
	helper := theHelper(t)
	base := openDir(t)
	child := filepath.Join(base, "child")
	copyBinary(t, self(t), child)
	dir := filepath.Join(base, "sandbox")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, theSpareUser, theSpareUser); err != nil {
		t.Fatal(err)
	}
	spec := aConfinement(dir)
	spec.Network, spec.AnyPort, spec.EphemeralBind = true, true, true
	spec.Env = []string{childMark + "=1", "HOME=" + dir, "PATH=/usr/bin:/bin"}
	out, errOut, code := ranLauncher(t, helper, spec, child)
	if code != 0 {
		t.Fatalf("the confined program ended with status %d; it said %q and the launcher said %q", code, out, errOut)
	}
	said := saidByTheChild(t, out)
	got, ok := strings.CutPrefix(said["port0"], "allowed:")
	if !ok {
		t.Fatalf("a program with a rule for port 0 could not bind it: %s", said["port0"])
	}
	port, _ := strconv.Atoi(got)
	file, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		t.Fatal(err)
	}
	var lo, hi int
	fmt.Sscan(string(file), &lo, &hi)
	if port < lo || port > hi {
		t.Errorf("the kernel picked port %d, outside its ephemeral range %d to %d", port, lo, hi)
	}
	if got := said["golisten"]; !strings.Contains(got, "permission denied") {
		t.Errorf("the rule for port 0 let a program listen on the fixed port %d outside its range: %s", outsideTheRange, got)
	}
}

// saidByTheChild reads the lines the confined program wrote as the rules
// they answer for.
func saidByTheChild(t *testing.T, out string) map[string]string {
	t.Helper()
	said := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			said[k] = v
		}
	}
	for _, rule := range []string{"pipes", "uid", "own-folder", "machine-tmp", "ptrace", "golisten", "port0", "mptcp", "udp", "tcp"} {
		if _, ok := said[rule]; !ok {
			t.Fatalf("the confined program said nothing about %s; all it said was %q", rule, out)
		}
	}
	return said
}

// aConfinement is a spec that confines: the one the cases above break in
// one way each.
func aConfinement(dir string) ConfineSpec {
	return ConfineSpec{
		UID: theSpareUser, GID: theSpareUser, Dir: dir,
		Read: []string{"/"}, Write: []string{dir}, Devices: []string{"/dev/null"},
		Bind: []PortRange{{Lo: 20000, Hi: 20031}},
		Env:  []string{"PATH=/usr/bin:/bin"},
	}
}

// ranLauncher runs the real launcher on a target and gives back what it
// wrote to each of its outputs and the status it ended with. It is bounded:
// a launcher that neither confines nor ends fails the test instead of
// holding it up.
func ranLauncher(t *testing.T, helper string, spec ConfineSpec, argv ...string) (out, errOut string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), launcherWait)
	defer cancel()
	full := ConfineArgv(helper, argv)
	cmd := exec.CommandContext(ctx, full[0], full[1:]...)
	// The target takes everything from the spec, as it does under the
	// daemon: nothing of this process's own environment reaches it.
	cmd.Env = []string{}
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	// The spec on its descriptor, as the daemon gives it.
	specR, specW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.ExtraFiles = []*os.File{specR}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the launcher: %v", err)
	}
	specR.Close()
	specW.Write(EncodeConfineSpec(spec))
	specW.Close()
	err = cmd.Wait()
	if ctx.Err() != nil {
		t.Fatalf("the launcher did not end within %s; it said %q and %q", launcherWait, o.String(), e.String())
	}
	var ended *exec.ExitError
	if err != nil && !errors.As(err, &ended) {
		t.Fatalf("running the launcher: %v", err)
	}
	return o.String(), e.String(), cmd.ProcessState.ExitCode()
}

// theHelper puts the real sandbox helper on this machine and returns its
// path. The helper is the launcher: a test that does not have it tests
// nothing.
func theHelper(t *testing.T) string {
	t.Helper()
	bin, err := guestbin.For(runtime.GOARCH)
	if err != nil {
		kerneltest.Absent(t, "the sandbox helper for %s is not built into this test, so the launcher cannot be run: %v", runtime.GOARCH, err)
	}
	path := filepath.Join(t.TempDir(), "guest")
	if err := os.WriteFile(path, bin, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// self is this test binary, which is the program the launcher confines.
func self(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		kerneltest.Absent(t, "this test cannot say where its own binary is, so it has no program to confine: %v", err)
	}
	return path
}

// copyBinary copies a program to a path anyone may read and run, because
// the program the launcher execs is exec'd as the sandbox's user.
func copyBinary(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(to, 0o755); err != nil {
		t.Fatal(err)
	}
}

// openDir is a directory under the machine's own /tmp that anyone may walk
// through, because a confined program walks to its folder as a user of its
// own. A directory of the test's own would be the test's user's alone.
func openDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "boxfork-confine")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o711); err != nil {
		t.Fatal(err)
	}
	return dir
}

func needsRoot(t *testing.T) {
	t.Helper()
	if uid := os.Geteuid(); uid != 0 {
		kerneltest.Absent(t, "the launcher gives up the user it starts as, which needs this test to be root; it runs as user %d", uid)
	}
}

// needsEnforcedLandlock skips where this kernel takes a Landlock ruleset
// and holds nothing to it, which is a kernel on which nothing of this can
// be shown.
func needsEnforcedLandlock(t *testing.T) {
	t.Helper()
	if _, err := LandlockABI(); err != nil {
		kerneltest.Absent(t, "this kernel has no Landlock, which is what keeps a sandbox to its own folder: %v", err)
	}
	held, err := Enforces()
	if err != nil {
		kerneltest.Absent(t, "what this kernel's Landlock enforces could not be measured: %v", err)
	}
	if !held.Files {
		kerneltest.Absent(t, "this kernel takes a Landlock ruleset and holds nothing to it (%s), so a write outside a sandbox's folder is not refused here", held.Why)
	}
}

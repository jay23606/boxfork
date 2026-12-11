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

// writtenByTheSandbox is the file the confined program writes in the
// sandbox's folder.
const writtenByTheSandbox = "written-by-the-sandbox"

// TestSeccompFilterRefusesEveryCallOfTheListAndLetsTheRestThrough reads the
// program the filter is made of, instruction by instruction. A filter whose
// jumps land one instruction out would let a refused call through, or
// refuse every call there is, and the kernel takes it either way.
func TestSeccompFilterRefusesEveryCallOfTheListAndLetsTheRestThrough(t *testing.T) {
	filter, err := seccompFilter()
	if err != nil {
		t.Fatalf("the filter could not be built: %v", err)
	}
	calls := refusedCalls()
	if len(filter) != len(calls)+6 {
		t.Fatalf("the filter is %d instructions for %d refused calls, want %d: four to read the instruction set and the call, one a call, and two answers", len(filter), len(calls), len(calls)+6)
	}
	// The instruction set first: a program made for another one carries
	// other numbers than the ones below, so it is refused as a whole before
	// a single number is read.
	opening := []sockFilter{
		{code: bpfLoadWord, k: seccompArch},
		{code: bpfJumpIfEqual, k: auditArch, jt: 1},
		{code: bpfReturn, k: seccompRefuse},
		{code: bpfLoadWord, k: seccompNumber},
	}
	for i, want := range opening {
		if filter[i] != want {
			t.Fatalf("instruction %d is %+v, want %+v; the filter has to read the instruction set and refuse another one before it reads a call's number", i, filter[i], want)
		}
	}
	allow, refuse := len(filter)-2, len(filter)-1
	if want := (sockFilter{code: bpfReturn, k: seccompAllow}); filter[allow] != want {
		t.Fatalf("instruction %d is %+v, want %+v, the answer that lets a call through", allow, filter[allow], want)
	}
	if want := (sockFilter{code: bpfReturn, k: seccompRefuse}); filter[refuse] != want {
		t.Fatalf("instruction %d is %+v, want %+v, the refusal", refuse, filter[refuse], want)
	}
	// One comparison a refused call, in the order of the list, each one
	// jumping over the rest of them and over the answer that lets a call
	// through, onto the refusal.
	seen := map[int]string{}
	for i, c := range calls {
		at := 4 + i
		got := filter[at]
		if got.code != bpfJumpIfEqual || got.k != uint32(c.nr) {
			t.Fatalf("instruction %d is %+v, want a comparison with %s, which is call %d", at, got, c.name, c.nr)
		}
		if got.jf != 0 {
			t.Fatalf("a call that is not %s jumps %d instructions on, want the next comparison", c.name, got.jf)
		}
		// A jump is counted from the instruction after the one that jumps.
		if land := at + 1 + int(got.jt); land != refuse {
			t.Fatalf("a call of %s lands on instruction %d, want %d, the refusal", c.name, land, refuse)
		}
		if other, ok := seen[c.nr]; ok {
			t.Errorf("call %d is compared twice, as %s and as %s", c.nr, other, c.name)
		}
		seen[c.nr] = c.name
	}
	if len(seen) != len(calls) {
		t.Errorf("the filter compares %d calls, want the %d of the list", len(seen), len(calls))
	}
	// Every jump of the filter is written in one byte, so the refusal at
	// its end has to be within reach of the first comparison.
	if far := refuse - 5; far > 255 {
		t.Fatalf("the first comparison jumps %d instructions to reach the refusal, and a jump is written in one byte", far)
	}
}

// TestRefusedCallsAreNamedOnceAndNumberedLikeASystemCall holds the list
// against itself. A name that is in it twice is one refusal wasted, and two
// names on one number mean one of the two calls is not refused at all,
// which the filter cannot say and the compiler cannot catch.
func TestRefusedCallsAreNamedOnceAndNumberedLikeASystemCall(t *testing.T) {
	calls := refusedCalls()
	if len(calls) == 0 {
		t.Fatal("the filter refuses no call at all")
	}
	// Linux numbers the calls of amd64 and of arm64 from one table each,
	// and both tables end far below this. A number above it was not read
	// off either of them.
	const highestCall = 1024
	byName := map[string]bool{}
	byNumber := map[int]string{}
	for _, c := range calls {
		if c.name == "" {
			t.Errorf("call %d is refused under no name, so the two instruction sets' lists cannot be held against each other", c.nr)
		}
		if byName[c.name] {
			t.Errorf("%s is in the list of refused calls twice", c.name)
		}
		byName[c.name] = true
		if c.nr <= 0 {
			t.Errorf("%s is refused under number %d, which is no system call of this kernel", c.name, c.nr)
		}
		if c.nr > highestCall {
			t.Errorf("%s is refused under number %d, which is above every call a Linux table for %s holds", c.name, c.nr, runtime.GOARCH)
		}
		if other, ok := byNumber[c.nr]; ok {
			t.Errorf("%s and %s are both refused under number %d, so one of the two is not refused at all", other, c.name, c.nr)
		}
		byNumber[c.nr] = c.name
	}
	// The ones the isolation of this mode rests on, by name: reading
	// another process, mounting, loading a program into the kernel, the way
	// into the kernel that io_uring is, and opening a file by its number in
	// the filesystem, which would go around every path Landlock was given.
	for _, name := range []string{"ptrace", "mount", "bpf", "io_uring_setup", "open_by_handle_at"} {
		if !byName[name] {
			t.Errorf("the filter does not refuse %s", name)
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
		t.Skipf("this kernel has no Landlock, so there is nothing to measure: %v", err)
	}
	const readable = "/proc/self/stat"
	if _, err := os.ReadFile(readable); err != nil {
		t.Skipf("this process cannot read %s even before the measurement: %v", readable, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("this process cannot listen on a port even before the measurement: %v", err)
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
		t.Skipf("this kernel takes no seccomp filter, so a refused call cannot be refused: %v", err)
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
	for _, rule := range []string{"pipes", "uid", "own-folder", "machine-tmp", "ptrace"} {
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
		t.Skipf("the sandbox helper for %s is not built into this test, so the launcher cannot be run: %v", runtime.GOARCH, err)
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
		t.Skipf("this test cannot say where its own binary is, so it has no program to confine: %v", err)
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
		t.Skipf("the launcher gives up the user it starts as, which needs this test to be root; it runs as user %d", uid)
	}
}

// needsEnforcedLandlock skips where this kernel takes a Landlock ruleset
// and holds nothing to it, which is a kernel on which nothing of this can
// be shown.
func needsEnforcedLandlock(t *testing.T) {
	t.Helper()
	if _, err := LandlockABI(); err != nil {
		t.Skipf("this kernel has no Landlock, which is what keeps a sandbox to its own folder: %v", err)
	}
	held, err := Enforces()
	if err != nil {
		t.Skipf("what this kernel's Landlock enforces could not be measured: %v", err)
	}
	if !held.Files {
		t.Skipf("this kernel takes a Landlock ruleset and holds nothing to it (%s), so a write outside a sandbox's folder is not refused here", held.Why)
	}
}

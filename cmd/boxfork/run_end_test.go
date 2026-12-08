package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/sandbox"
)

// The end of the program is not the end of the command. By default the
// sandbox is kept, and the command says where the work is, how to get it
// and how to get rid of the sandbox. The commands it prints are commands:
// a person copies the line and it runs.
func TestRunKeepsTheSandboxAndSaysWhereTheWorkIs(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.exit = 3
	})
	o := c.run("run", "--dir", project(t), "--image", "python:3.12", "--", "the-program")
	if o.status != 3 {
		t.Fatalf("status %d, want the program's 3\nstderr: %q", o.status, o.stderr)
	}
	id := s.ids()[0]
	for _, want := range []string{
		id,
		"boxfork kill " + id,
		"boxfork cp " + id + ":/work work-" + id,
		"it goes in ",
	} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the end does not say %q:\n%s", want, o.stderr)
		}
	}
	if len(s.kills()) != 0 {
		t.Errorf("the sandbox was removed although nothing asked for it: %v", s.kills())
	}
	// What the program wrote is the output of the command; everything the
	// command says of its own is on the error output.
	if !strings.Contains(o.stdout, "the program ran") {
		t.Errorf("the output of the program did not reach the output: %q", o.stdout)
	}
}

// Each line that the end prints is a command that runs as it is printed:
// the person copies the line into a shell. The one that gets the work is
// boxfork cp, which needs nothing in the image of the sandbox, and an
// address that this run was given is part of every line. The key is never
// printed, and the lines then say that they need it.
func TestTheEndPrintsCommandsThatRunAsTheyArePrinted(t *testing.T) {
	c, s := newStub(t, nil)
	o := c.run("run", "--dir", project(t), "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	id := s.ids()[0]
	for _, want := range []string{
		"get the work:  boxfork cp " + id + ":/work work-" + id + "\n",
		"remove it:     boxfork kill " + id + "\n",
	} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the end does not say %q:\n%s", want, o.stderr)
		}
	}
	if strings.Contains(o.stderr, "tar") {
		t.Errorf("the end offers a tar of the sandbox through a pipe:\n%s", o.stderr)
	}

	// With an address of its own, each line carries that address: without
	// it the lines go to another daemon and answer that there is no sandbox
	// with that id.
	c2, s2 := newStub(t, nil)
	o = c2.run("run", "--url", s2.url, "--key", apitest.Key, "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run with an address of its own: %+v", o)
	}
	id = s2.ids()[0]
	for _, want := range []string{
		"look inside:   boxfork shell --url " + s2.url + " " + id + "\n",
		"remove it:     boxfork kill --url " + s2.url + " " + id + "\n",
		"needs the same --key",
	} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the end does not say %q:\n%s", want, o.stderr)
		}
	}
	if strings.Contains(o.stderr, apitest.Key) {
		t.Errorf("the end printed the key:\n%s", o.stderr)
	}
}

// The timeout of the sandbox ends the session and the program with it, and
// the default of a daemon is five minutes, which is nothing for a person who
// talks to an agent. A run that was given no --timeout asks for four hours
// of its own.
func TestARunWithNoTimeoutAsksForHours(t *testing.T) {
	c, s := newStub(t, nil)
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if got := s.body("/v1/sandboxes"); !strings.Contains(got, `"timeout_seconds":14400`) {
		t.Errorf("the create asked for %s, want four hours", got)
	}
	// And the line about a short timeout is gone with the short timeout.
	if strings.Contains(o.stderr, "timeout of this daemon") {
		t.Errorf("the run still says that its sandbox goes soon:\n%s", o.stderr)
	}

	// A timeout that the person gave is what the run asks for.
	c2, s2 := newStub(t, nil)
	if o := c2.run("run", "--no-copy", "--timeout", "5m", "--image", "python:3.12", "--", "the-program"); o.status != 0 {
		t.Fatalf("the run with --timeout: %+v", o)
	}
	if got := s2.body("/v1/sandboxes"); !strings.Contains(got, `"timeout_seconds":300`) {
		t.Errorf("the create asked for %s, want the five minutes of the flag", got)
	}
}

// A daemon can permit less than four hours. The run then asks for the most
// that daemon permits and says so in one line, because a sandbox is better
// than no sandbox. A timeout that the person gave is never made smaller:
// the refusal of the daemon is the answer.
func TestARunTakesTheLongestLifeADaemonPermits(t *testing.T) {
	c, s := newStub(t, func(s *stub) { s.maxTimeout = 30 * time.Minute })
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if !strings.Contains(o.stderr, "at most 30m0s") {
		t.Errorf("the run does not say the longest life this daemon permits:\n%s", o.stderr)
	}
	var asked []string
	for _, r := range s.all() {
		if r.method == "POST" && r.path == "/v1/sandboxes" {
			asked = append(asked, r.body)
		}
	}
	if len(asked) != 2 || !strings.Contains(asked[1], `"timeout_seconds":1800`) {
		t.Errorf("the creates asked for %v, want four hours and then the 30 minutes of the daemon", asked)
	}

	c2, _ := newStub(t, func(s *stub) { s.maxTimeout = 30 * time.Minute })
	o = c2.run("run", "--no-copy", "--timeout", "2h", "--image", "python:3.12", "--", "the-program")
	if o.status != 1 || !strings.Contains(o.stderr, "over this host's limit") {
		t.Fatalf("a --timeout above the limit of the daemon: %+v", o)
	}
}

// A run that copied no project has no /work to take, so the end offers a
// terminal in the sandbox and not a command that fails as it is printed.
func TestRunWithNoCopyOffersATerminalAtTheEnd(t *testing.T) {
	c, s := newStub(t, nil)
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	id := s.ids()[0]
	if strings.Contains(o.stderr, "/work") {
		t.Errorf("the end names /work although nothing was copied:\n%s", o.stderr)
	}
	if !strings.Contains(o.stderr, "boxfork shell "+id) {
		t.Errorf("the end offers no way into the sandbox:\n%s", o.stderr)
	}
}

// A session that ends without a status most often ends because the sandbox
// passed its timeout, and the daemon removed the sandbox by then. The end
// looks at the sandbox before it says that the sandbox is kept: a message
// that names a sandbox which is gone, with two commands that answer "no
// sandbox with that id", is worse than no message.
func TestASandboxThatIsGoneIsNotSaidToBeKept(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.cutShort = true
		s.vanished = true
	})
	o := c.run("run", "--dir", project(t), "--image", "python:3.12", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("the run: %+v", o)
	}
	id := s.ids()[0]
	asked := false
	for _, r := range s.all() {
		if r.method == "GET" && r.path == "/v1/sandboxes/"+id {
			asked = true
		}
	}
	if !asked {
		t.Error("the end did not ask the daemon whether the sandbox is there")
	}
	for _, want := range []string{id + " is gone", "is gone with the sandbox"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the end does not say %q:\n%s", want, o.stderr)
		}
	}
	for _, not := range []string{"is kept", "boxfork kill", "boxfork cp", "boxfork shell"} {
		if strings.Contains(o.stderr, not) {
			t.Errorf("the end still says %q for a sandbox that is gone:\n%s", not, o.stderr)
		}
	}
}

// A sandbox whose timeout passed is gone, whether the sweep of the daemon
// took its record away yet or not: the sweep runs every second, so a command
// that names it answers "no sandbox with that id" by the time the person
// reads the line.
func TestASandboxPastItsTimeoutIsNotSaidToBeKept(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.cutShort = true
		s.expires = -time.Second
	})
	o := c.run("run", "--dir", project(t), "--timeout", "15s", "--image", "python:3.12", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("the run: %+v", o)
	}
	if !strings.Contains(o.stderr, s.ids()[0]+" is gone") {
		t.Errorf("the end does not say that the sandbox is gone:\n%s", o.stderr)
	}
	for _, not := range []string{"is kept", "boxfork kill", "boxfork cp"} {
		if strings.Contains(o.stderr, not) {
			t.Errorf("the end still says %q for a sandbox past its timeout:\n%s", not, o.stderr)
		}
	}
}

// A sandbox that is gone after the work came out says where the work is,
// and not that the work is lost.
func TestASandboxThatIsGoneAfterTheWorkCameOutSaysWhereItIs(t *testing.T) {
	c, _ := newStub(t, func(s *stub) {
		s.work = map[string]string{"/work/result.json": `{"ok":true}`}
		s.vanished = true
	})
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--out", out, "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if !strings.Contains(o.stderr, "is gone") || !strings.Contains(o.stderr, out) {
		t.Errorf("the end does not say that the sandbox is gone and the work is in %s:\n%s", out, o.stderr)
	}
	if strings.Contains(o.stderr, "is gone with the sandbox") {
		t.Errorf("the end says the work is lost although it came out:\n%s", o.stderr)
	}
}

// A sandbox with no timeout is said to have none.
func TestRunSaysWhenASandboxNeverEnds(t *testing.T) {
	c, _ := newStub(t, func(s *stub) {
		s.expires = 0
	})
	o := c.run("run", "--no-copy", "--timeout", "0", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if !strings.Contains(o.stderr, "never ends by itself") {
		t.Errorf("the end does not say that the sandbox stays: %q", o.stderr)
	}
}

// --rm removes the sandbox when the program ends, and the status of the
// program is still the status of the command.
func TestRunWithRmLeavesNoSandbox(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.exit = 5
	})
	o := c.run("run", "--rm", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 5 {
		t.Fatalf("status %d, want 5\nstderr: %q", o.status, o.stderr)
	}
	if len(s.kills()) != 1 || s.kills()[0] != s.ids()[0] {
		t.Fatalf("removed %v, want the one sandbox %v", s.kills(), s.ids())
	}
	if strings.Contains(o.stderr, "boxfork kill") {
		t.Errorf("--rm printed the command that removes the sandbox: %q", o.stderr)
	}
}

// --out copies /work into a directory of this machine when the program
// ends. With --rm as well the work comes out first and the sandbox goes
// after it.
func TestRunOutBringsTheWorkBackBeforeRm(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.work = map[string]string{
			"/work/result.json":  `{"ok":true}`,
			"/work/pkg/made.txt": "new\n",
		}
	})
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--out", out, "--rm", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(out, "result.json")); err != nil || string(got) != `{"ok":true}` {
		t.Errorf("result.json came back as %q (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "pkg", "made.txt")); err != nil || string(got) != "new\n" {
		t.Errorf("pkg/made.txt came back as %q (%v)", got, err)
	}
	if len(s.kills()) != 1 {
		t.Errorf("removed %v, want the one sandbox", s.kills())
	}
	if !strings.Contains(o.stderr, "2 files") {
		t.Errorf("the person is not told what came back: %q", o.stderr)
	}
}

// A directory for --out that holds something is refused at the start, not
// after the program spent an hour in the sandbox.
func TestRunRefusesAnOutDirectoryThatHoldsSomething(t *testing.T) {
	c, s := newStub(t, nil)
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "mine.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := c.run("run", "--out", out, "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 1 || !strings.Contains(o.stderr, "not empty") {
		t.Fatalf("--out with a directory that holds something: %+v", o)
	}
	if len(s.ids()) != 0 {
		t.Errorf("it created %v before it refused", s.ids())
	}
	if got, err := os.ReadFile(filepath.Join(out, "mine.txt")); err != nil || string(got) != "keep me" {
		t.Errorf("the file of the person is %q (%v)", got, err)
	}
}

// The work must not be lost. A copy back that fails keeps the sandbox,
// whatever --rm says, and says where the work still is.
func TestRunKeepsTheSandboxWhenTheWorkCannotComeBack(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.work = map[string]string{"/work/result.json": "{}"}
		s.readFails = true
	})
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--out", out, "--rm", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("status %d, want 1\nstderr: %q", o.status, o.stderr)
	}
	if len(s.kills()) != 0 {
		t.Errorf("the sandbox with the work was removed: %v", s.kills())
	}
	if !strings.Contains(o.stderr, "the sandbox") || !strings.Contains(o.stderr, "boxfork kill "+s.ids()[0]) {
		t.Errorf("the end does not say where the work is: %q", o.stderr)
	}
}

// Through a control service, and on a cluster on Kubernetes, a session is
// refused. A run must leave nothing there: the sandbox it made goes, the
// snapshot it made goes, and the refusal of the daemon is what the person
// reads.
func TestRunLeavesNothingWhereASessionIsRefused(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.unsupported = true
	})
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--setup", "install it", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("status %d, want 1\nstderr: %q", o.status, o.stderr)
	}
	if !strings.Contains(o.stderr, "not available through a control service") {
		t.Errorf("the refusal of the daemon is not what the person reads: %q", o.stderr)
	}
	if len(s.kills()) != 1 || s.kills()[0] != s.ids()[0] {
		t.Errorf("removed %v, want the one sandbox %v", s.kills(), s.ids())
	}
	gone := false
	for _, r := range s.all() {
		if r.method == "DELETE" && strings.HasPrefix(r.path, "/v1/snapshots/") {
			gone = true
		}
	}
	if !gone {
		t.Error("the snapshot that the run made was left behind")
	}
}

// Each signal that would end boxfork run during the setup or the copy runs
// the clean-up instead: the sandbox the run made goes, and no half-made
// cache stays. SIGHUP alone is a closed window and a lost ssh connection,
// and SIGQUIT and SIGPIPE ended the command with no word at all.
func TestEachSignalDuringTheSetupLeavesNothing(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			// This process must catch the signal, so that the child has the
			// default action for it and not the "ignore" of a nohup.
			defaultSignals(t, sig)
			c, s := newStub(t, func(s *stub) {
				s.hold = make(chan struct{})
				s.setupOut = "installing the program\n"
			})
			r := c.start("run", "--no-copy", "--timeout", "0", "--image", "python:3.12", "--setup", "take a long time", "--", "the-program")
			if !await(t, func() bool { return len(s.setups()) > 0 }) {
				t.Fatal("the setup did not start")
			}
			if err := r.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			o := r.waitAtMost(sig.String() + " during the setup")
			if o.status == 0 {
				t.Errorf("the run ended with 0 after %v:\n%s", sig, o.stderr)
			}
			if len(s.snaps()) != 0 {
				t.Errorf("%v during the setup kept a cache: %v", sig, s.snaps())
			}
			if len(s.kills()) != 1 || s.kills()[0] != s.ids()[0] {
				t.Errorf("%v removed %v, want the one sandbox %v", sig, s.kills(), s.ids())
			}
		})
	}
}

// A copy into the sandbox that fails removes the sandbox, also where nobody
// reads the output of the command. The Go runtime ends a program that writes
// to a closed standard output or error output; the command ignores SIGPIPE,
// so the write fails instead and the clean-up, which is what takes the
// sandbox away, still runs. "boxfork run ... 2>&1 | head -1" is that case.
func TestAFailedCopyWithAClosedOutputStillRemovesTheSandbox(t *testing.T) {
	c, s := newStub(t, func(s *stub) { s.writeFails = true })
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Closed before the command starts: every write of it then finds a pipe
	// with no reader.
	reader.Close()
	cmd := exec.Command(os.Args[0], "run", "--dir", project(t), "--image", "python:3.12", "--", "the-program")
	cmd.Env = c.env
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	t.Cleanup(func() { cmd.Process.Kill() })
	awaitEnd(t, cmd, "a run whose output nobody reads")
	if len(s.kills()) != 1 || s.kills()[0] != s.ids()[0] {
		t.Errorf("the run removed %v, want the one sandbox %v", s.kills(), s.ids())
	}
}

// A cache that no sandbox can start from fails the run, and the person must
// not look for the two ways out of it: --fresh does the setup again, and
// boxfork rmsnapshot takes the cache away.
func TestARunSaysWhatToDoWhenNoSandboxStartsFromTheCache(t *testing.T) {
	const image, setup = "python:3.12", "install it"
	c, s := newStub(t, func(s *stub) {
		s.have = []sandbox.Snapshot{{
			ID:        "snap_old",
			Metadata:  map[string]string{cacheKey: cacheMark(image, setup)},
			CreatedAt: time.Now(),
		}}
		s.snapshotGone = true
	})
	o := c.run("run", "--no-copy", "--image", image, "--setup", setup, "--", "the-program")
	if o.status != 1 {
		t.Fatalf("a run whose cache cannot start a sandbox: %+v", o)
	}
	for _, want := range []string{"snap_old", "--fresh", "boxfork rmsnapshot snap_old"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the message does not say %q:\n%s", want, o.stderr)
		}
	}
	if len(s.ids()) != 0 {
		t.Errorf("it made a sandbox after all: %v", s.ids())
	}
}

// A session that the daemon refuses is a program that never started, and
// decision 25 says that such a run leaves nothing. The message must not say
// that the program did not end by itself, because it never began.
func TestASessionTheDaemonRefusesLeavesNoSandbox(t *testing.T) {
	c := newCLI(t)
	o := c.run("run", "--rm", "--no-copy", "--image", "python:3.12", "--env", "BOXFORK_SESSION=x", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("a refused session: %+v", o)
	}
	if left := c.d.Manager.List(); len(left) != 0 {
		t.Errorf("a refused session left %d sandboxes: %+v", len(left), left)
	}
	if strings.Contains(o.stderr, "did not end by itself") {
		t.Errorf("the message says the program did not end although it never started:\n%s", o.stderr)
	}
	if !strings.Contains(o.stderr, "refused") {
		t.Errorf("the message does not say that the session was refused:\n%s", o.stderr)
	}
}

// The snapshot of a setup that finished is a whole cache, so a session that
// the daemon refuses keeps it. Only an address that holds no session at all
// takes the snapshot away with the sandbox.
func TestARefusedSessionKeepsTheCacheOfASetupThatFinished(t *testing.T) {
	c, s := newStub(t, func(s *stub) { s.refuseSession = "the daemon is stopping" })
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--setup", "install it", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("a refused session: %+v", o)
	}
	if len(s.snaps()) != 1 {
		t.Fatalf("snapshots taken: %v", s.snaps())
	}
	for _, r := range s.all() {
		if r.method == "DELETE" && strings.HasPrefix(r.path, "/v1/snapshots/") {
			t.Error("the cache of a setup that finished was deleted")
		}
	}
	if len(s.kills()) != 1 || s.kills()[0] != s.ids()[0] {
		t.Errorf("removed %v, want the one sandbox %v", s.kills(), s.ids())
	}
}

// A run that fails after the setup keeps the snapshot of the setup. The
// setup finished, so the cache is whole: the next run of the same recipe
// uses it and installs nothing again. The sandbox of the run that failed
// goes.
func TestRunKeepsTheCacheWhenTheCopyFails(t *testing.T) {
	c, s := newStub(t, func(s *stub) { s.writeFails = true })
	from := project(t)
	o := c.run("run", "--dir", from, "--image", "python:3.12", "--setup", "install it", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("status %d, want 1\nstderr: %q", o.status, o.stderr)
	}
	if len(s.snaps()) != 1 {
		t.Fatalf("snapshots taken: %v", s.snaps())
	}
	for _, r := range s.all() {
		if r.method == "DELETE" && strings.HasPrefix(r.path, "/v1/snapshots/") {
			t.Error("the cache of a setup that finished was deleted")
		}
	}
	if len(s.kills()) != 1 || s.kills()[0] != s.ids()[0] {
		t.Errorf("removed %v, want the one sandbox %v", s.kills(), s.ids())
	}
}

// A session that ends without a status leaves the work in the sandbox. The
// sandbox is kept, whatever --rm and --out say: the work is what matters,
// and the person decides what to do with it.
func TestRunKeepsTheSandboxWhenTheSessionIsCutShort(t *testing.T) {
	c, s := newStub(t, func(s *stub) { s.cutShort = true })
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--rm", "--out", out, "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("status %d, want 1\nstderr: %q", o.status, o.stderr)
	}
	if len(s.kills()) != 0 {
		t.Errorf("--rm removed the sandbox of a session that was cut short: %v", s.kills())
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("--out wrote a directory for a program that did not end")
	}
	if !strings.Contains(o.stderr, "did not end by itself") || !strings.Contains(o.stderr, "boxfork kill "+s.ids()[0]) {
		t.Errorf("the end does not say where the work is: %q", o.stderr)
	}
}

// await waits for a condition of the stub, and says whether it came.
func await(t *testing.T, ok func() bool) bool {
	t.Helper()
	for i := 0; i < 500; i++ {
		if ok() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// --rm must not remove a sandbox that still holds work. A copy out that left
// a git repository behind, or a symlink, is such a case: the person has the
// files of the last checkout and the commits are in the sandbox only. The
// end then says what stayed, that the sandbox is kept because of it, and the
// two commands that get the rest and remove it.
func TestOutWithRmKeepsTheSandboxWhenSomethingStayedBehind(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.work = map[string]string{
			"/work/main.py":             "print('changed by the agent')\n",
			"/work/.git/HEAD":           "ref: refs/heads/agent-work\n",
			"/work/.git/objects/ab/cde": "the commits of the agent",
		}
	})
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--dir", project(t), "--out", out, "--rm", "--image", "python:3.12", "--", "the-program")
	// The status is the status of the program, as it is for a run that
	// removed its sandbox.
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if len(s.kills()) != 0 {
		t.Fatalf("the sandbox that holds the only repository was removed: %v\n%s", s.kills(), o.stderr)
	}
	id := s.ids()[0]
	for _, want := range []string{
		"did not come back",
		"--rm did not remove it",
		"get the work:  boxfork cp --with-git " + id + ":/work work-" + id + "\n",
		"remove it:     boxfork kill " + id + "\n",
	} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the end does not say %q:\n%s", want, o.stderr)
		}
	}
	// And the command that it printed runs as it is printed.
	line := firstLineWith(o.stderr, "get the work:")
	words := strings.Fields(strings.SplitN(line, "get the work:", 2)[1])
	again := filepath.Join(t.TempDir(), "again")
	if got := c.run(append(words[1:len(words)-1], again)...); got.status != 0 {
		t.Fatalf("the printed command: %+v", got)
	}
	if body, err := os.ReadFile(filepath.Join(again, ".git", "HEAD")); err != nil || string(body) != "ref: refs/heads/agent-work\n" {
		t.Errorf("the printed command did not bring the repository out: %q (%v)", body, err)
	}
}

// A repository with no .git in any name is the same case. The commondir file
// of this one puts objects and refs in a child, so no listing of it holds
// the shape of a repository, and the HEAD is what stays behind. --rm must
// keep the sandbox, the end must say what stayed, and the command that it
// prints must bring the HEAD out.
func TestOutWithRmKeepsTheSandboxWhenOnlyAHeadStayedBehind(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.work = map[string]string{
			"/work/main.py":            "print('changed by the agent')\n",
			"/work/store/HEAD":         "ref: refs/heads/agent-work\n",
			"/work/store/commondir":    "cd\n",
			"/work/store/cd/config":    "[core]\n\tpager = ./p.sh\n",
			"/work/store/cd/objects/x": "the commits of the agent",
			"/work/store/cd/refs/x":    "the branch of the agent",
		}
	})
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--dir", project(t), "--out", out, "--rm", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if len(s.kills()) != 0 {
		t.Fatalf("the sandbox that holds the only HEAD was removed: %v\n%s", s.kills(), o.stderr)
	}
	if _, err := os.Lstat(filepath.Join(out, "store", "HEAD")); err == nil {
		t.Error("the HEAD came back, and git uses a directory that holds one")
	}
	id := s.ids()[0]
	for _, want := range []string{
		"entries named HEAD did not come back",
		"store/HEAD",
		"--rm did not remove it",
		"get the work:  boxfork cp --with-git " + id + ":/work work-" + id + "\n",
	} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the end does not say %q:\n%s", want, o.stderr)
		}
	}
	// And the command that it printed runs as it is printed.
	line := firstLineWith(o.stderr, "get the work:")
	words := strings.Fields(strings.SplitN(line, "get the work:", 2)[1])
	again := filepath.Join(t.TempDir(), "again")
	if got := c.run(append(words[1:len(words)-1], again)...); got.status != 0 {
		t.Fatalf("the printed command: %+v", got)
	}
	if body, err := os.ReadFile(filepath.Join(again, "store", "HEAD")); err != nil || string(body) != "ref: refs/heads/agent-work\n" {
		t.Errorf("the printed command did not bring the HEAD out: %q (%v)", body, err)
	}
}

// Where nothing stayed behind, --rm removes the sandbox as it says: the work
// is on the disk of the person, whole.
func TestOutWithRmRemovesTheSandboxWhenEverythingCameBack(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.work = map[string]string{"/work/result.json": `{"ok":true}`}
	})
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--out", out, "--rm", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if len(s.kills()) != 1 {
		t.Fatalf("removed %v, want the one sandbox:\n%s", s.kills(), o.stderr)
	}
	if strings.Contains(o.stderr, "did not remove") {
		t.Errorf("the end says that it kept the sandbox:\n%s", o.stderr)
	}
}

// A signal during a session puts the terminal of the person back and lets
// the command write where the sandbox is. A second signal ends the command
// at once, and this holds for a session with no terminal as well:
// signal.NotifyContext keeps its registration after the first signal, so
// each later signal went nowhere.
//
// The clean-up after a signal is the one place that a second signal must not
// cut: it is what removes the sandbox that the run made.
func TestASecondSignalEndsARunWithNoTerminalAtOnce(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			defaultSignals(t, sig)
			c, s := newStub(t, func(s *stub) {
				s.holdSession = make(chan struct{})
				s.holdEnd = make(chan struct{})
			})
			// Before the test server closes, so no handler waits for ever.
			defer close(s.holdSession)
			defer close(s.holdEnd)

			said, err := os.CreateTemp(t.TempDir(), "stderr")
			if err != nil {
				t.Fatal(err)
			}
			// No terminal: the input of this command is a file, so the
			// session has none and onDeath is not installed.
			cmd := exec.Command(os.Args[0], "run", "--no-copy", "--image", "python:3.12", "--", "the-program")
			cmd.Env = c.env
			cmd.Stdin = strings.NewReader("")
			cmd.Stdout, cmd.Stderr = said, said
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill() })

			inSession := func() bool {
				for _, r := range s.all() {
					if strings.HasSuffix(r.path, "/shell") {
						return true
					}
				}
				return false
			}
			if !await(t, inSession) {
				t.Fatal("the session of the program never started")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			// The command is in its end now, where it asks whether the
			// sandbox is there. The stub holds that request.
			atTheEnd := func() bool {
				for _, r := range s.all() {
					if r.method == "GET" && oneSandbox(r.path) {
						return true
					}
				}
				return false
			}
			if !await(t, atTheEnd) {
				t.Fatalf("the command did not reach its end after %v", sig)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			awaitEnd(t, cmd, "a second "+sig.String()+" in a session with no terminal")
			st := cmd.ProcessState
			ws, ok := st.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != sig {
				text, _ := os.ReadFile(said.Name())
				t.Errorf("the second %v left the command with %v, want the end that the signal makes:\n%s", sig, st, text)
			}
		})
	}
}

// An output that nobody reads does not end the run. The command ignores
// SIGPIPE, so each write fails and the run goes on to its end: the setup,
// the snapshot, the copy of the project and the program.
//
// The program is what ends such a run: its first write has no reader, so the
// session ends without a status of the program. The sandbox is kept then,
// with --rm and without it, because the work of the program is in it. Every
// line of the end goes to the output that nobody reads.
func TestAClosedOutputDoesNotEndARunAndTheSandboxIsKept(t *testing.T) {
	c, s := newStub(t, nil)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Closed before the command starts: every write of it then finds a pipe
	// with no reader.
	reader.Close()
	cmd := exec.Command(os.Args[0], "run", "--rm", "--dir", project(t), "--image", "python:3.12", "--setup", "install it", "--", "the-program")
	cmd.Env = c.env
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	t.Cleanup(func() { cmd.Process.Kill() })
	awaitEnd(t, cmd, "a run whose output nobody reads")
	// The run did every part of its work.
	if len(s.ids()) != 1 || len(s.setups()) != 1 || len(s.snaps()) != 1 || len(s.paths()) == 0 {
		t.Fatalf("the run stopped: sandboxes %v, setups %v, snapshots %v, files %v", s.ids(), s.setups(), s.snaps(), s.paths())
	}
	// And the sandbox is kept, because the program never ended by itself.
	if len(s.kills()) != 0 {
		t.Errorf("the run removed %v, and the work of the program was in it", s.kills())
	}
}

// The help of --timeout says the time that the command asks for, which is
// its own four hours and not the default of the daemon.
func TestTheHelpOfRunSaysTheTimeoutItAsksFor(t *testing.T) {
	c, _ := newStub(t, nil)
	o := c.run("run", "-h")
	if !strings.Contains(o.stdout+o.stderr, "default: 4h") {
		t.Errorf("the help of --timeout does not say the four hours:\n%s", o.stdout+o.stderr)
	}
}

// --no-copy copies no project, so there is no /work to get and the end
// offers a terminal. A run that gave --out as well is the other case: the
// copy out read /work, so /work is there, and where something stayed behind
// the person needs the command that gets it and not a terminal.
func TestOutWithNoCopyStillPrintsTheCommandThatGetsWhatStayed(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.work = map[string]string{
			"/work/result.json": `{"ok":true}`,
			"/work/.git/HEAD":   "ref: refs/heads/agent-work\n",
		}
	})
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--no-copy", "--out", out, "--rm", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if len(s.kills()) != 0 {
		t.Fatalf("the sandbox that holds the only repository was removed: %v\n%s", s.kills(), o.stderr)
	}
	id := s.ids()[0]
	if !strings.Contains(o.stderr, "get the work:  boxfork cp --with-git "+id+":/work") {
		t.Errorf("the end does not print the command that gets what stayed:\n%s", o.stderr)
	}
	if strings.Contains(o.stderr, "look inside") {
		t.Errorf("the end offers a terminal although the work is in /work:\n%s", o.stderr)
	}
}

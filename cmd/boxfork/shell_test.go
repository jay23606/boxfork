package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/internal/engine"
)

// running is a boxfork command that is still going, with its input open.
type running struct {
	t     *testing.T
	cmd   *exec.Cmd
	in    io.WriteCloser
	out   *bytes.Buffer
	errs  *bytes.Buffer
	mu    sync.Mutex
	ended bool
}

// start runs a command in the background and keeps its input open, so that a
// session does not end the moment the input does.
func (c *cli) start(args ...string) *running {
	c.t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = c.env
	in, err := cmd.StdinPipe()
	if err != nil {
		c.t.Fatal(err)
	}
	r := &running{t: c.t, cmd: cmd, in: in, out: &bytes.Buffer{}, errs: &bytes.Buffer{}}
	cmd.Stdout, cmd.Stderr = &lockedBuf{buf: r.out, mu: &r.mu}, &lockedBuf{buf: r.errs, mu: &r.mu}
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() {
		in.Close()
		if !r.ended {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	return r
}

// wait waits for the command to end and gives what it did.
func (r *running) wait() outcome {
	r.t.Helper()
	err := r.cmd.Wait()
	r.ended = true
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return outcome{r.out.String(), r.errs.String(), r.cmd.ProcessState.ExitCode()}
}

// waitAtMost waits for the command to end, and gives up after the time a
// command of a test may take. A command that waits for something which
// never comes must fail its own test, by name, and not time the whole
// package out.
func (r *running) waitAtMost(what string) outcome {
	r.t.Helper()
	done := make(chan outcome, 1)
	go func() { done <- r.wait() }()
	select {
	case o := <-done:
		return o
	case <-time.After(commandWait):
		r.cmd.Process.Kill()
		r.t.Fatalf("%s: boxfork still runs %v later", what, commandWait)
		return outcome{}
	}
}

// lockedBuf lets the test read what the command printed while it still runs.
type lockedBuf struct {
	buf *bytes.Buffer
	mu  *sync.Mutex
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// awaitTTY waits until the engine has started a terminal, as a test waits
// for any real process.
func awaitTTY(t *testing.T, eng interface{ TTYs() int }) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if eng.TTYs() > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no terminal was opened in the engine")
}

// With a pipe for its input, boxfork shell sends every byte to the terminal,
// says that nothing more will be typed, and exits with the code of the
// program. The test engine's terminal echoes what is typed and ends on
// "exit <code>".
func TestShellThroughAPipe(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	o := c.runWith("hello there\nexit 7\n", "shell", id)
	if o.status != 7 {
		t.Fatalf("status %d, want 7\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	if !strings.Contains(o.stdout, "hello there") {
		t.Fatalf("stdout = %q; it must hold what the terminal showed", o.stdout)
	}
}

// Input that reaches its end with nothing typed ends the shell, and the
// status is the shell's own: zero.
func TestShellThroughAPipeThatHoldsNothing(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	o := c.runWith("", "shell", id)
	if o.status != 0 {
		t.Fatalf("status %d, want 0\nstderr: %q", o.status, o.stderr)
	}
}

// The size of the terminal can be given, and it reaches the sandbox. A size
// is the size of a terminal, so the session asks for one although the input
// of this program is a pipe.
func TestShellSizeFromTheFlags(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	o := c.runWith("size\nexit 0\n", "shell", "--tty", "--cols", "133", "--rows", "51", id)
	if o.status != 0 {
		t.Fatalf("status %d, want 0\nstderr: %q", o.status, o.stderr)
	}
	if !strings.Contains(o.stdout, "133x51") {
		t.Fatalf("stdout = %q; the terminal must be 133x51", o.stdout)
	}
}

// A command after "--" goes to the sandbox as it is, with its own flags, and
// so do the working directory and the environment.
func TestShellRunsACommandOfItsOwn(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	var mu sync.Mutex
	var argv, env []string
	var cwd string
	c.d.Engine.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		mu.Lock()
		argv, env, cwd = spec.Argv, spec.Env, spec.WorkingDir
		mu.Unlock()
		return nil // the scripted terminal takes it from here
	}
	o := c.runWith("exit 0\n", "shell", "--cwd", "/tmp", "--env", "K=V", id, "--", "/bin/sh", "-i")
	if o.status != 0 {
		t.Fatalf("status %d, want 0\nstderr: %q", o.status, o.stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(argv, " ") != "/bin/sh -i" {
		t.Fatalf("the sandbox ran %v, want [/bin/sh -i]", argv)
	}
	if cwd != "/tmp" {
		t.Fatalf("the working directory is %q, want /tmp", cwd)
	}
	if !strings.Contains(strings.Join(env, " "), "K=V") {
		t.Fatalf("the environment is %v; it must hold K=V", env)
	}
}

// A sandbox that does not exist is the error of the API, with its message,
// and a status that is not zero.
func TestShellOfASandboxThatDoesNotExist(t *testing.T) {
	c := newCLI(t)
	o := c.run("shell", "sbx_nope")
	if o.status == 0 {
		t.Fatalf("status 0 for a sandbox that does not exist\nstdout: %q", o.stdout)
	}
	if !strings.Contains(o.stderr, "no sandbox with that id") {
		t.Fatalf("stderr = %q", o.stderr)
	}
}

// A sandbox that is killed under an open session ends it: boxfork says the
// session was cut short and exits with a status that is not zero.
func TestShellWhenTheSandboxIsKilled(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	r := c.start("shell", id)
	io.WriteString(r.in, "alive\n")
	awaitTTY(t, c.d.Engine)

	c.ok("kill", id)
	o := r.wait()
	if o.status == 0 {
		t.Fatalf("status 0 after the sandbox was killed\nstdout: %q\nstderr: %q", o.stdout, o.stderr)
	}
	if !strings.Contains(o.stderr, "ended before the program did") {
		t.Fatalf("stderr = %q; it must say the session was cut short", o.stderr)
	}
}

// shell takes one sandbox id, and a usage error is status 2 as every other
// usage error is.
func TestShellUsage(t *testing.T) {
	c := newCLI(t)
	if o := c.run("shell"); o.status == 0 || !strings.Contains(o.stderr, "missing") {
		t.Fatalf("shell with no sandbox: status %d, stderr %q", o.status, o.stderr)
	}
	if o := c.run("shell", "--nope", "x"); o.status != 2 {
		t.Fatalf("shell with a flag that does not exist: status %d, stderr %q", o.status, o.stderr)
	}
}

// Input from a pipe ends the program with an end of file, and not with a
// character that only a terminal reads as one. The end-of-file character
// was sent again and again before, for a shell that was still starting, and
// a command that ran longer than that never saw the end of its input.
func TestShellThroughAPipeEndsTheInputWithAnEndOfFile(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	var mu sync.Mutex
	var sizes [][2]uint16
	c.d.Engine.TTYHook = func(_ string, _ engine.ExecSpec, cols, rows uint16) *engine.ExecStream {
		mu.Lock()
		sizes = append(sizes, [2]uint16{cols, rows})
		mu.Unlock()
		return nil
	}
	// The input holds the end-of-file character and nothing else: without a
	// terminal it is a byte, so it ends nothing, and the end of the input
	// is what ends the program.
	o := c.runWith("\x04\x04", "shell", id)
	if o.status != 0 {
		t.Fatalf("status %d, want 0\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	if o.stdout != "\x04\x04" {
		t.Fatalf("stdout = %q; the two bytes must come back as they are", o.stdout)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sizes) != 1 || sizes[0] != [2]uint16{0, 0} {
		t.Fatalf("the engine was asked for %v; a session from a pipe has no terminal and no size", sizes)
	}
}

// --tty with a pipe: the end of the pipe says that nothing more will be
// typed, once, and the daemon turns that into one end-of-file character.
// The character is not sent again: one that arrives after the session
// ended is a reset of the connection, and the client then loses the exit
// status of the program.
func TestShellWithATerminalEndsTheInputOfAPipeOnce(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	o := c.runWith("size\n", "shell", "--tty", id)
	if o.status != 0 {
		t.Fatalf("status %d, want 0\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	if !strings.Contains(o.stdout, "80x24") {
		t.Fatalf("stdout = %q; the terminal must have answered its size", o.stdout)
	}
}

// A script that a pipe carries into a session with a terminal arrives
// whole, however large it is, and the command in it ends the session.
func TestShellWithATerminalCarriesAWholeScriptFromAPipe(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	const n = 300_000
	o := c.runWith(strings.Repeat("a", n)+"\nexit 3\n", "shell", "--tty", id)
	if got := strings.Count(o.stdout, "a"); got != n || o.status != 3 {
		t.Fatalf("%d bytes were typed and %d came back, status %d, want %d and 3\nstderr: %.200q",
			n, got, o.status, n, o.stderr)
	}
}

// Without a terminal the two outputs of the program stay apart: what it
// writes to its error output is this program's error output.
func TestShellThroughAPipeKeepsTheTwoOutputsApart(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	o := c.runWith("to the output\nerr to the error output\nexit 0\n", "shell", id)
	if o.status != 0 {
		t.Fatalf("status %d, want 0\nstderr: %q", o.status, o.stderr)
	}
	if !strings.Contains(o.stdout, "to the output") {
		t.Fatalf("stdout = %q; it must hold what the program wrote", o.stdout)
	}
	if strings.Contains(o.stdout, "error:") {
		t.Fatalf("stdout = %q; it must not hold what went to the error output", o.stdout)
	}
	if !strings.Contains(o.stderr, "error: to the error output") {
		t.Fatalf("stderr = %q; it must hold what the program wrote there", o.stderr)
	}
}

// Every byte of a pipe reaches the program, and comes back as it is: a
// session without a terminal carries bytes and not text, so nothing
// translates a carriage return or an end-of-file character.
func TestShellThroughAPipeCarriesEveryByte(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	// Each byte of a byte, and no newline: the program echoes what it gets.
	var raw []byte
	for i := 0; i < 256; i++ {
		if byte(i) == '\n' || byte(i) == '\r' {
			continue
		}
		raw = append(raw, byte(i))
	}
	o := c.runWith(string(raw), "shell", id)
	if o.status != 0 {
		t.Fatalf("status %d, want 0\nstderr: %q", o.status, o.stderr)
	}
	if o.stdout != string(raw) {
		t.Fatalf("the program got %d bytes back and %d went in; the first difference is at %d",
			len(o.stdout), len(raw), firstDiff([]byte(o.stdout), raw))
	}
}

// firstDiff is where two runs of bytes first differ, or -1.
func firstDiff(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i
		}
	}
	if len(a) != len(b) {
		return min(len(a), len(b))
	}
	return -1
}

// --tty and --no-tty say which kind of session to open, whatever this
// program's own input is. Both at once is a usage error.
func TestShellTakesTheChoiceOfATerminal(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	// With a terminal in the sandbox, although this program's input is a
	// pipe: the terminal answers its size and ends on the character.
	o := c.runWith("size\n\x04", "shell", "--tty", id)
	if o.status != 0 || !strings.Contains(o.stdout, "80x24") {
		t.Fatalf("with --tty: status %d, stdout %q; want 0 and the usual size", o.status, o.stdout)
	}
	// And with none, where this program's input is a pipe anyway.
	o = c.runWith("exit 4\n", "shell", "--no-tty", id)
	if o.status != 4 {
		t.Fatalf("with --no-tty: status %d, want 4\nstderr: %q", o.status, o.stderr)
	}
	if o := c.run("shell", "--tty", "--no-tty", id); o.status == 0 || !strings.Contains(o.stderr, "one of them") {
		t.Fatalf("both flags: status %d, stderr %q", o.status, o.stderr)
	}
	// The refusal is this program's own, which says what to do about it.
	// The daemon refuses such a request as well, in other words.
	if o := c.run("shell", "--no-tty", "--cols", "100", id); o.status == 0 || !strings.Contains(o.stderr, "leave them out, or add --tty") {
		t.Fatalf("a size without a terminal: status %d, stderr %q", o.status, o.stderr)
	}
}

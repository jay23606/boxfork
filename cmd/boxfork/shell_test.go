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

// The size of the terminal can be given, and it reaches the sandbox.
func TestShellSizeFromTheFlags(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	o := c.runWith("size\nexit 0\n", "shell", "--cols", "133", "--rows", "51", id)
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

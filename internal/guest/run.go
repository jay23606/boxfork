package guest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// drainGrace is how long output is still collected after the command exits.
// A command that leaves a background child holding its stdout would otherwise
// keep the run open for as long as that child lives.
const drainGrace = 300 * time.Millisecond

var signals = map[string]syscall.Signal{
	"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "QUIT": syscall.SIGQUIT,
	"KILL": syscall.SIGKILL, "TERM": syscall.SIGTERM,
	"USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2,
	"STOP": syscall.SIGSTOP, "CONT": syscall.SIGCONT,
}

// ParseSignal accepts "TERM", "SIGTERM", "term" or "15".
func ParseSignal(s string) (syscall.Signal, error) {
	s = strings.TrimSpace(s)
	if n, err := strconv.Atoi(s); err == nil {
		if n <= 0 || n > 64 {
			return 0, fmt.Errorf("signal out of range: %d", n)
		}
		return syscall.Signal(n), nil
	}
	name := strings.TrimPrefix(strings.ToUpper(s), "SIG")
	if sig, ok := signals[name]; ok {
		return sig, nil
	}
	return 0, fmt.Errorf("unknown signal %q", s)
}

func signalName(sig syscall.Signal) string {
	for name, s := range signals {
		if s == sig {
			return "SIG" + name
		}
	}
	return "SIG" + strconv.Itoa(int(sig))
}

func shell() string {
	if _, err := os.Stat("/bin/bash"); err == nil {
		return "/bin/bash"
	}
	return "/bin/sh"
}

func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, replaced := extra[k]; !replaced {
			out = append(out, kv)
		}
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+extra[k])
	}
	return out
}

// command is a command the helper started.
type command struct {
	cmd  *exec.Cmd
	pid  int
	emit func(typ byte, p []byte) error

	outR, errR *os.File
	pumps      sync.WaitGroup

	// keepsStdin says the command reads what arrives on stdinQ. A nil chunk
	// ends its stdin. Whoever feeds the queue closes it when the command is
	// done with, which lets the goroutine that writes stdin end.
	keepsStdin bool
	stdinQ     chan []byte

	exited   chan struct{}
	lost     chan struct{} // closed when nobody is left to report to
	loseOnce sync.Once
	timedOut atomic.Bool
	timer    *time.Timer
}

// start starts the command a spec describes. emit sends one frame about it to
// the daemon. A command that cannot be started is reported with an Exit frame,
// and nil is returned.
func start(spec RunSpec, emit func(typ byte, p []byte) error) *command {
	fail := func(msg string) *command {
		b, _ := json.Marshal(Exit{ExitCode: 127, Error: msg})
		emit(FrameExit, b)
		return nil
	}

	var cmd *exec.Cmd
	switch {
	case len(spec.Argv) > 0:
		cmd = exec.Command(spec.Argv[0], spec.Argv[1:]...)
	case spec.Cmd != "":
		cmd = exec.Command(shell(), "-c", spec.Cmd)
	default:
		return fail("run spec has neither cmd nor argv")
	}
	cmd.Dir = spec.Cwd
	cmd.Env = mergeEnv(os.Environ(), spec.Env)
	// A new session gives the command its own process group, so a signal to
	// the group reaches everything it started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	outR, outW, err := os.Pipe()
	if err != nil {
		return fail(err.Error())
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return fail(err.Error())
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	// The helper that serves many commands lives on: what a command that
	// did not start would have used is given back.
	giveBack := func() {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
	}

	var stdin io.WriteCloser
	if spec.Stdin {
		if stdin, err = cmd.StdinPipe(); err != nil {
			giveBack()
			return fail(err.Error())
		}
	}

	if err := cmd.Start(); err != nil {
		giveBack()
		if stdin != nil {
			stdin.Close()
		}
		return fail(err.Error())
	}
	outW.Close()
	errW.Close()
	c := &command{
		cmd: cmd, pid: cmd.Process.Pid, emit: emit, outR: outR, errR: errR,
		keepsStdin: stdin != nil, stdinQ: make(chan []byte, 1024),
		exited: make(chan struct{}), lost: make(chan struct{}),
	}

	b, _ := json.Marshal(Started{PID: c.pid})
	emit(FrameStarted, b)

	pump := func(r *os.File, typ byte) {
		defer c.pumps.Done()
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if emit(typ, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	c.pumps.Add(2)
	go pump(outR, FrameStdout)
	go pump(errR, FrameStderr)

	// Stdin is written from its own goroutine: a command that does not read
	// must not stop the control loop from seeing a later signal frame.
	if stdin != nil {
		go func() {
			for chunk := range c.stdinQ {
				if chunk == nil {
					break
				}
				if _, err := stdin.Write(chunk); err != nil {
					break
				}
			}
			stdin.Close()
			for range c.stdinQ {
			}
		}()
	}

	if spec.TimeoutMS > 0 {
		c.timer = time.AfterFunc(time.Duration(spec.TimeoutMS)*time.Millisecond, func() {
			c.timedOut.Store(true)
			c.signal(syscall.SIGKILL)
		})
	}
	return c
}

// signal sends a signal to the command and everything it started.
func (c *command) signal(sig syscall.Signal) { syscall.Kill(-c.pid, sig) }

// lose is for a command nobody is left to report to: the daemon went away,
// or asked for it to be stopped. The whole group is taken down, and no Exit
// frame is sent for it.
func (c *command) lose() {
	select {
	case <-c.exited:
	default:
		c.loseOnce.Do(func() { close(c.lost) })
		c.signal(syscall.SIGKILL)
	}
}

// wait returns when the command has ended and its output has been sent. The
// Exit frame goes last, and reported says whether it was sent: it is not for
// a command that was lost.
func (c *command) wait() (reported bool) {
	waitErr := c.cmd.Wait()
	close(c.exited)
	if c.timer != nil {
		c.timer.Stop()
	}

	done := make(chan struct{})
	go func() { c.pumps.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(drainGrace):
	}
	c.outR.Close()
	c.errR.Close()
	<-done

	select {
	case <-c.lost:
		return false
	default:
	}

	exit := Exit{TimedOut: c.timedOut.Load()}
	var ee *exec.ExitError
	switch {
	case waitErr == nil:
	case errors.As(waitErr, &ee):
		ws := ee.Sys().(syscall.WaitStatus)
		if ws.Signaled() {
			exit.ExitCode = 128 + int(ws.Signal())
			exit.Signal = signalName(ws.Signal())
		} else {
			exit.ExitCode = ws.ExitStatus()
		}
	default:
		exit.ExitCode = 1
		exit.Error = waitErr.Error()
	}
	b, _ := json.Marshal(exit)
	c.emit(FrameExit, b)
	return true
}

// runCmd implements `guest run`. It returns the helper's own exit status, not
// the command's: the command's status travels in the Exit frame.
func runCmd(in io.Reader, out io.Writer) int {
	fw := NewFrameWriter(out)
	fail := func(msg string) int {
		b, _ := json.Marshal(Exit{ExitCode: 127, Error: msg})
		fw.Write(FrameExit, b)
		return 0
	}

	typ, payload, err := ReadFrame(in)
	if err != nil {
		return fail("reading run spec: " + err.Error())
	}
	if typ != FrameSpec {
		return fail(fmt.Sprintf("expected a spec frame first, got type 0x%02x", typ))
	}
	var spec RunSpec
	if err := json.Unmarshal(payload, &spec); err != nil {
		return fail("decoding run spec: " + err.Error())
	}
	c := start(spec, fw.Write)
	if c == nil {
		return 0
	}

	go func() {
		defer close(c.stdinQ)
		for {
			typ, p, err := ReadFrame(in)
			if err != nil {
				// The daemon went away or asked for a hard stop. Nothing is
				// left to report to, so take the whole group down.
				c.lose()
				return
			}
			switch typ {
			case FrameStdin:
				if c.keepsStdin {
					c.stdinQ <- p
				}
			case FrameStdinEOF:
				if c.keepsStdin {
					c.stdinQ <- nil
				}
			case FrameSignal:
				if sig, err := ParseSignal(string(p)); err == nil {
					c.signal(sig)
				}
			}
		}
	}()

	if !c.wait() {
		return 1
	}
	return 0
}

// runServe implements `guest serve`: many commands over one connection, so a
// command costs the daemon one frame and not a new process started by the
// engine. Every frame carries the number the daemon gave the command. It
// returns when the connection ends, after stopping whatever still runs.
func runServe(in io.Reader, out io.Writer) int {
	dir, _ := os.Getwd()
	return serve(in, out, dir)
}

// serve is runServe with the directory it was started in. A process the
// engine starts for each command finds the image's working directory by its
// path each time; so does a command here that names none, even after the
// directory was removed and made again.
func serve(in io.Reader, out io.Writer, dir string) int {
	w := NewMuxWriter(out)
	b, _ := json.Marshal(Hello{Version: Version})
	if w.Write(FrameHello, 0, b) != nil {
		return 1
	}

	var (
		mu      sync.Mutex
		running = map[uint32]*command{}
		all     sync.WaitGroup
	)
	// with does something to a command that still runs. The queue of a
	// command is only touched here and closed under the same lock, so
	// nothing is ever sent to one that was closed.
	with := func(id uint32, f func(c *command)) {
		mu.Lock()
		defer mu.Unlock()
		if c := running[id]; c != nil {
			f(c)
		}
	}
	// feed hands a command a piece of its stdin without waiting for room.
	// The daemon sends a command no more than fits; one that is sent more
	// is stopped, since waiting here would hold up every other command.
	feed := func(c *command, chunk []byte) {
		if !c.keepsStdin {
			return
		}
		select {
		case c.stdinQ <- chunk:
		default:
			c.signal(syscall.SIGKILL)
		}
	}

	for {
		typ, id, p, err := ReadMux(in)
		if err != nil {
			break
		}
		switch typ {
		case FrameSpec:
			emit := func(typ byte, p []byte) error { return w.Write(typ, id, p) }
			var spec RunSpec
			if err := json.Unmarshal(p, &spec); err != nil {
				b, _ := json.Marshal(Exit{ExitCode: 127, Error: "decoding run spec: " + err.Error()})
				emit(FrameExit, b)
				continue
			}
			if spec.Cwd == "" {
				spec.Cwd = dir
			}
			mu.Lock()
			_, taken := running[id]
			mu.Unlock()
			if taken {
				continue
			}
			c := start(spec, emit)
			if c == nil {
				continue
			}
			mu.Lock()
			running[id] = c
			mu.Unlock()
			all.Add(1)
			go func() {
				defer all.Done()
				c.wait()
				mu.Lock()
				delete(running, id)
				close(c.stdinQ)
				mu.Unlock()
			}()
		case FrameStdin:
			with(id, func(c *command) { feed(c, p) })
		case FrameStdinEOF:
			with(id, func(c *command) { feed(c, nil) })
		case FrameSignal:
			if sig, err := ParseSignal(string(p)); err == nil {
				with(id, func(c *command) { c.signal(sig) })
			}
		case FrameClose:
			with(id, (*command).lose)
		}
	}

	// The daemon went away. Nothing is left to report to.
	mu.Lock()
	for _, c := range running {
		c.lose()
	}
	mu.Unlock()
	all.Wait()
	return 0
}

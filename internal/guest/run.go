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
		return fail(err.Error())
	}
	cmd.Stdout, cmd.Stderr = outW, errW

	var stdin io.WriteCloser
	if spec.Stdin {
		if stdin, err = cmd.StdinPipe(); err != nil {
			return fail(err.Error())
		}
	}

	if err := cmd.Start(); err != nil {
		outW.Close()
		errW.Close()
		return fail(err.Error())
	}
	outW.Close()
	errW.Close()
	pid := cmd.Process.Pid
	killGroup := func(sig syscall.Signal) { syscall.Kill(-pid, sig) }

	b, _ := json.Marshal(Started{PID: pid})
	fw.Write(FrameStarted, b)

	var pumps sync.WaitGroup
	pump := func(r *os.File, typ byte) {
		defer pumps.Done()
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if fw.Write(typ, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	pumps.Add(2)
	go pump(outR, FrameStdout)
	go pump(errR, FrameStderr)

	// Stdin is written from its own goroutine: a command that does not read
	// must not stop the control loop from seeing a later signal frame.
	stdinQ := make(chan []byte, 1024)
	if stdin != nil {
		go func() {
			for chunk := range stdinQ {
				if chunk == nil {
					break
				}
				if _, err := stdin.Write(chunk); err != nil {
					break
				}
			}
			stdin.Close()
			for range stdinQ {
			}
		}()
	}

	exited := make(chan struct{})
	controlLost := make(chan struct{})
	go func() {
		defer close(stdinQ)
		for {
			typ, p, err := ReadFrame(in)
			if err != nil {
				// The daemon went away or asked for a hard stop. Nothing is
				// left to report to, so take the whole group down.
				select {
				case <-exited:
				default:
					close(controlLost)
					killGroup(syscall.SIGKILL)
				}
				return
			}
			switch typ {
			case FrameStdin:
				if stdin != nil {
					stdinQ <- p
				}
			case FrameStdinEOF:
				if stdin != nil {
					stdinQ <- nil
				}
			case FrameSignal:
				if sig, err := ParseSignal(string(p)); err == nil {
					killGroup(sig)
				}
			}
		}
	}()

	var timedOut atomic.Bool
	var timer *time.Timer
	if spec.TimeoutMS > 0 {
		timer = time.AfterFunc(time.Duration(spec.TimeoutMS)*time.Millisecond, func() {
			timedOut.Store(true)
			killGroup(syscall.SIGKILL)
		})
	}

	waitErr := cmd.Wait()
	close(exited)
	if timer != nil {
		timer.Stop()
	}

	done := make(chan struct{})
	go func() { pumps.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(drainGrace):
		outR.Close()
		errR.Close()
		<-done
	}

	select {
	case <-controlLost:
		return 1
	default:
	}

	exit := Exit{TimedOut: timedOut.Load()}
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
	b, _ = json.Marshal(exit)
	fw.Write(FrameExit, b)
	return 0
}

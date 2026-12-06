package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// Event is one thing a running command reported.
type Event struct {
	// Type is "started", "stdout", "stderr" or "exit".
	Type string
	PID  int
	Data []byte
	Exit *guest.Exit
}

// Process is a command running in a sandbox.
type Process struct {
	stream *engine.ExecStream
	in     *guest.FrameWriter
	out    *bufio.Reader
	exited bool

	closeOnce sync.Once
	closeErr  error
}

// Exec starts a command in a sandbox. The caller reads events with Next until
// the exit event, and must Close the process when done with it.
func (m *Manager) Exec(ctx context.Context, id string, spec guest.RunSpec) (*Process, error) {
	if (spec.Cmd == "") == (len(spec.Argv) == 0) {
		return nil, invalid("give exactly one of cmd and argv")
	}
	if spec.TimeoutMS < 0 {
		return nil, invalid("timeout cannot be negative")
	}
	l, err := m.use(ctx, id)
	if err != nil {
		return nil, err
	}
	stream, err := m.cfg.Engine.Exec(ctx, l.containerID, engine.ExecSpec{Argv: []string{guest.Path, "run"}})
	if err != nil {
		l.done()
		return nil, m.leaseErr(l, err)
	}
	l.attach(stream)
	p := &Process{stream: stream, in: guest.NewFrameWriter(stream.Stdin), out: bufio.NewReaderSize(stream.Stdout, 64<<10)}
	b, _ := json.Marshal(spec)
	if err := p.in.Write(guest.FrameSpec, b); err != nil {
		p.Close()
		return nil, p.lost(err)
	}
	return p, nil
}

// lost explains a control stream that ended before the command's exit status
// arrived: the sandbox was killed, or the helper could not run.
func (p *Process) lost(err error) error {
	if errors.Is(err, ErrReset) {
		return ErrReset
	}
	msg := "the command's connection to the sandbox was lost"
	if detail := p.stream.Stderr(); detail != "" {
		msg += ": " + detail
	} else if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		msg += ": " + err.Error()
	}
	return errors.New(msg)
}

// Next returns the next event. After the exit event it returns io.EOF.
func (p *Process) Next() (Event, error) {
	for {
		if p.exited {
			return Event{}, io.EOF
		}
		typ, payload, err := guest.ReadFrame(p.out)
		if err != nil {
			return Event{}, p.lost(err)
		}
		switch typ {
		case guest.FrameStarted:
			var s guest.Started
			if err := json.Unmarshal(payload, &s); err != nil {
				return Event{}, fmt.Errorf("bad frame from the sandbox helper: %w", err)
			}
			return Event{Type: "started", PID: s.PID}, nil
		case guest.FrameStdout:
			return Event{Type: "stdout", Data: payload}, nil
		case guest.FrameStderr:
			return Event{Type: "stderr", Data: payload}, nil
		case guest.FrameExit:
			var e guest.Exit
			if err := json.Unmarshal(payload, &e); err != nil {
				return Event{}, fmt.Errorf("bad frame from the sandbox helper: %w", err)
			}
			p.exited = true
			return Event{Type: "exit", Exit: &e}, nil
		}
		// An unknown frame type is from a newer helper: skip it.
	}
}

// Write sends bytes to the command's stdin. The command must have been
// started with Stdin set.
func (p *Process) Write(data []byte) error {
	for len(data) > 0 {
		n := min(len(data), 256<<10)
		if err := p.in.Write(guest.FrameStdin, data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// CloseStdin ends the command's stdin.
func (p *Process) CloseStdin() error { return p.in.Write(guest.FrameStdinEOF, nil) }

// Signal sends a signal, such as "TERM" or "KILL", to the command and
// everything it started.
func (p *Process) Signal(sig string) error {
	if _, err := guest.ParseSignal(sig); err != nil {
		return invalid("%v", err)
	}
	return p.in.Write(guest.FrameSignal, []byte(sig))
}

// Close ends the control connection. A command still running is killed along
// with everything it started.
func (p *Process) Close() error {
	p.closeOnce.Do(func() { p.closeErr = p.stream.Close() })
	return p.closeErr
}

// Result is a finished command with its output collected.
type Result struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
	Signal   string `json:"signal,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	// Error is set when the command could not be started at all.
	Error string `json:"error,omitempty"`
	// Truncated is true when the output was longer than the limit and its end
	// was dropped.
	Truncated bool `json:"truncated,omitempty"`
}

// capped keeps the first limit bytes written to it.
type capped struct {
	b         strings.Builder
	limit     int
	truncated bool
}

func (c *capped) add(p []byte) {
	room := c.limit - c.b.Len()
	if len(p) > room {
		c.truncated = true
		p = p[:max(room, 0)]
	}
	c.b.Write(p)
}

func (c *capped) text() string { return strings.ToValidUTF8(c.b.String(), string(utf8.RuneError)) }

// cutOff is the answer for a command whose connection ended before its exit
// status came. If that is because the sandbox was killed or timed out
// meanwhile, the answer is that there is no such sandbox.
func (m *Manager) cutOff(id string, err error) error {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	gone := !ok || rec.dying
	m.mu.Unlock()
	if gone {
		return ErrNotFound
	}
	return err
}

// Run runs a command to completion and collects up to limit bytes of each of
// its outputs. stdin, when not nil, is sent and then closed.
//
// The command goes down the connection the sandbox keeps for commands (see
// kept.go) where it can, and gets a connection of its own where it cannot.
func (m *Manager) Run(ctx context.Context, id string, spec guest.RunSpec, stdin []byte, limit int) (Result, error) {
	if res, handled, err := m.runKept(ctx, id, spec, stdin, limit); handled {
		return res, err
	}
	spec.Stdin = stdin != nil
	p, err := m.Exec(ctx, id, spec)
	if err != nil {
		return Result{}, err
	}
	defer p.Close()
	// Closing the connection is how a cancelled request stops the command.
	stop := context.AfterFunc(ctx, func() { p.Close() })
	defer stop()

	if stdin != nil {
		go func() {
			if p.Write(stdin) == nil {
				p.CloseStdin()
			}
		}()
	}
	out, errOut := &capped{limit: limit}, &capped{limit: limit}
	for {
		ev, err := p.Next()
		if err != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			return Result{}, m.cutOff(id, err)
		}
		switch ev.Type {
		case "stdout":
			out.add(ev.Data)
		case "stderr":
			errOut.add(ev.Data)
		case "exit":
			return Result{
				Stdout: out.text(), Stderr: errOut.text(),
				ExitCode: ev.Exit.ExitCode, Signal: ev.Exit.Signal,
				TimedOut: ev.Exit.TimedOut, Error: ev.Exit.Error,
				Truncated: out.truncated || errOut.truncated,
			}, nil
		}
	}
}

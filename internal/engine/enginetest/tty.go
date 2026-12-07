package enginetest

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// A terminal in the test engine is a small scripted program, not a shell:
// there is no pseudo-terminal here and no process of its own. It echoes what
// is typed, as a terminal does, and it answers two lines so that a test can
// see what a real terminal would show:
//
//	size         it writes the size of the terminal, as "<cols>x<rows>"
//	exit <code>  it ends the session with that exit code
//
// A resize writes one line, "resized <cols>x<rows>", which stands for the
// SIGWINCH that a real program gets. The end-of-file character, Ctrl-D, ends
// the session with exit code 0, as a shell ends when its input ends. So does
// a container that goes.
//
// Closing the stream does NOT end the program, because a real engine keeps
// the terminal of an exec open after the daemon closes its connection to
// it: nothing in the sandbox sees that the terminal is gone. The program of
// a closed stream stays, and TTYsOpen still counts it, until the hangup of
// the daemon reaches it. That is why the hangup has a test that can fail.

// ExecTTY starts a scripted terminal in a container.
func (f *Fake) ExecTTY(_ context.Context, id string, spec engine.ExecSpec, cols, rows uint16) (*engine.ExecStream, error) {
	f.execs.Add(1)
	if err := f.fail("ExecTTY"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	hook := f.TTYHook
	c, err := f.get(id)
	if err == nil && !c.Running {
		err = errNotRunning(id)
	}
	if err == nil && c.Paused {
		err = errPaused(id)
	}
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if hook != nil {
		if stream := hook(id, spec, cols, rows); stream != nil {
			return stream, nil
		}
	}
	t := &fakeTTY{container: id, cols: cols, rows: rows, env: slices.Clone(spec.Env), gone: make(chan struct{})}
	t.shown.cond = sync.NewCond(&t.shown.mu)
	f.mu.Lock()
	if f.streams == nil {
		f.streams = map[string][]func(){}
	}
	// A container that goes takes its terminal with it, as a real engine
	// does, and with it the exit status of the process: the engine keeps an
	// exec of a container it no longer has.
	f.streams[id] = append(f.streams[id], t.lose)
	f.ttys = append(f.ttys, t)
	f.mu.Unlock()
	return &engine.ExecStream{
		Stdin:  t,
		Stdout: &t.shown,
		Stderr: func() string { return "" },
		Resize: func(_ context.Context, cols, rows uint16) error { return t.resize(cols, rows) },
		Wait:   t.wait,
		// The daemon's end of the stream only. The program stays, as it
		// stays on a real engine, until the hangup reaches it.
		Closer: closer(func() error { t.detach(); return nil }),
	}, nil
}

// TTYs is how many terminals the engine was asked to start.
func (f *Fake) TTYs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ttys)
}

// HangUp ends each terminal of a container whose session the mark names, as
// the hangup of the daemon does in a real sandbox, and reports how many it
// ended. The match is the helper's own (guest.MarkedBy), so the test engine
// and the helper agree on what one hangup ends. One hangup reaches one
// container, because it is one command in one sandbox.
func (f *Fake) HangUp(container, mark string) int {
	f.mu.Lock()
	ttys := append([]*fakeTTY(nil), f.ttys...)
	f.mu.Unlock()
	n := 0
	for _, t := range ttys {
		if t.container != container || t.ended() || !guest.MarkedBy(t.env, mark) {
			continue
		}
		t.hangUp()
		n++
	}
	return n
}

// TTYsOpen is how many of those terminals have not ended.
func (f *Fake) TTYsOpen() int {
	f.mu.Lock()
	ttys := append([]*fakeTTY(nil), f.ttys...)
	f.mu.Unlock()
	open := 0
	for _, t := range ttys {
		if !t.ended() {
			open++
		}
	}
	return open
}

// shown is what a terminal has written and nobody has read yet. A write to
// it never waits, because a real terminal does not stop while the person
// reads.
type shown struct {
	mu   sync.Mutex
	cond *sync.Cond
	buf  []byte
	done bool
}

func (s *shown) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return 0, io.ErrClosedPipe
	}
	s.buf = append(s.buf, p...)
	s.cond.Broadcast()
	return len(p), nil
}

func (s *shown) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.buf) == 0 && !s.done {
		s.cond.Wait()
	}
	if len(s.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *shown) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	s.cond.Broadcast()
}

// eof is the end-of-file character, Ctrl-D.
const eof = 0x04

// fakeTTY is one scripted terminal.
type fakeTTY struct {
	shown shown
	// container is the container the session runs in, and env is the
	// environment it started with: the hangup reads the session's mark from
	// that environment.
	container string
	env       []string

	mu         sync.Mutex
	cols, rows uint16
	line       []byte
	// detached is set when the daemon closed its end of the stream. The
	// program is still there: only the hangup ends it.
	detached bool
	done     bool

	// code is the exit code, or nil for a session that ended with none. It
	// is set before gone is closed.
	code *int
	// gone is closed when the session ends, with or without a code.
	gone chan struct{}
}

// Write takes what was typed. It echoes it and acts on each whole line.
func (t *fakeTTY) Write(p []byte) (int, error) {
	t.mu.Lock()
	if t.done || t.detached {
		t.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	var say []string
	code, ending := 0, false
	for _, b := range p {
		if b == eof {
			ending = true
			continue
		}
		if b != '\n' && b != '\r' {
			t.line = append(t.line, b)
			continue
		}
		line := strings.TrimSpace(string(t.line))
		t.line = t.line[:0]
		switch {
		case line == "size":
			say = append(say, strconv.Itoa(int(t.cols))+"x"+strconv.Itoa(int(t.rows))+"\n")
		case strings.HasPrefix(line, "exit"):
			code, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "exit")))
			ending = true
		}
	}
	t.mu.Unlock()
	// The echo of a terminal: what is typed comes back.
	if _, err := t.shown.Write(p); err != nil {
		return 0, err
	}
	for _, s := range say {
		if _, err := io.WriteString(&t.shown, s); err != nil {
			return 0, err
		}
	}
	if ending {
		t.end(code)
	}
	return len(p), nil
}

func (t *fakeTTY) resize(cols, rows uint16) error {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return io.ErrClosedPipe
	}
	t.cols, t.rows = cols, rows
	t.mu.Unlock()
	_, err := io.WriteString(&t.shown, "resized "+strconv.Itoa(int(cols))+"x"+strconv.Itoa(int(rows))+"\n")
	return err
}

// end ends the session with an exit code, once.
func (t *fakeTTY) end(code int) { t.stop(&code) }

// hangUp ends the program as the hangup of a terminal does: the code of a
// program that SIGHUP ended, which a shell reports as 128 and the number of
// the signal.
func (t *fakeTTY) hangUp() { t.end(129) }

// detach closes the daemon's end of the stream. What the terminal shows
// reaches nobody from now on, and the daemon can type nothing more, but the
// program itself stays: that is what a real engine does.
func (t *fakeTTY) detach() {
	t.mu.Lock()
	if t.done || t.detached {
		t.mu.Unlock()
		return
	}
	t.detached = true
	t.mu.Unlock()
	t.shown.close()
}

// lose ends the session with no exit status, as a container that goes takes
// the exec of its terminal with it.
func (t *fakeTTY) lose() { t.stop(nil) }

func (t *fakeTTY) stop(code *int) {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	t.done, t.code = true, code
	t.mu.Unlock()
	close(t.gone)
	t.shown.close()
}

func (t *fakeTTY) ended() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.done
}

func (t *fakeTTY) wait(ctx context.Context) (int, error) {
	select {
	case <-t.gone:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	t.mu.Lock()
	code := t.code
	t.mu.Unlock()
	if code == nil {
		return 0, fmt.Errorf("no such exec: %w", engine.ErrNotFound)
	}
	return *code, nil
}

// NoTerminals says why this engine can hold no session at all, which is
// nothing unless a test set it.
func (f *Fake) NoTerminals() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.NoTerminalsWhy
}

// HangUpCall is one hangup the daemon sent to a container.
type HangUpCall struct {
	Container string
	Mark      string
}

// HangUps are the hangups the daemon sent, oldest first.
func (f *Fake) HangUps() []HangUpCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.hangUps)
}

// oneLine is a stream that answers one line, as a helper command does.
func oneLine(line string) *engine.ExecStream {
	return &engine.ExecStream{
		Stdin: io.Discard, Stdout: strings.NewReader(line + "\n"),
		Stderr: func() string { return "" },
		Closer: closer(func() error { return nil }),
	}
}

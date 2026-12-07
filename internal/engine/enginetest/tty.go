package enginetest

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"boxfork/internal/engine"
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
	t := &fakeTTY{cols: cols, rows: rows, gone: make(chan struct{})}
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
		Closer: closer(func() error { t.end(0); return nil }),
	}, nil
}

// TTYs is how many terminals the engine was asked to start.
func (f *Fake) TTYs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ttys)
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

	mu         sync.Mutex
	cols, rows uint16
	line       []byte
	done       bool

	// code is the exit code, or nil for a session that ended with none. It
	// is set before gone is closed.
	code *int
	// gone is closed when the session ends, with or without a code.
	gone chan struct{}
}

// Write takes what was typed. It echoes it and acts on each whole line.
func (t *fakeTTY) Write(p []byte) (int, error) {
	t.mu.Lock()
	if t.done {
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

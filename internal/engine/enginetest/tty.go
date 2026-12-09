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
func (f *Fake) ExecTTY(ctx context.Context, id string, spec engine.ExecSpec, cols, rows uint16) (*engine.ExecStream, error) {
	return f.execSession(ctx, id, spec, true, cols, rows)
}

// ExecPipes starts the same scripted program without a terminal: it echoes
// what it is given to its output as it comes, byte for byte, a line that
// starts with "err " also puts "error: " and the rest of that line on its
// error output, and the end of its input ends it with exit code 0. The end-of-file character is an
// ordinary byte here, because there is no terminal to read it as the end of
// an input.
//
// The helper's bridge command is the exception: this engine runs that one
// for real, as Exec runs the helper. See bridge.go.
func (f *Fake) ExecPipes(ctx context.Context, id string, spec engine.ExecSpec) (*engine.ExecStream, error) {
	if IsBridge(spec.Argv) {
		return f.execBridge(id, spec)
	}
	return f.execSession(ctx, id, spec, false, 0, 0)
}

func (f *Fake) execSession(_ context.Context, id string, spec engine.ExecSpec, tty bool, cols, rows uint16) (*engine.ExecStream, error) {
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
			// A container that goes takes the exec of the session with it,
			// as a real engine does, whoever gave the stream.
			f.mu.Lock()
			if f.streams == nil {
				f.streams = map[string][]func(){}
			}
			f.streams[id] = append(f.streams[id], func() { stream.Close() })
			f.mu.Unlock()
			return stream, nil
		}
	}
	t := &fakeTTY{container: id, tty: tty, cols: cols, rows: rows, env: slices.Clone(spec.Env), gone: make(chan struct{})}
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
	stream := &engine.ExecStream{
		Stdin:  t,
		Stderr: func() string { return "" },
		Wait:   t.wait,
		// The daemon's end of the stream only. The program stays, as it
		// stays on a real engine, until the hangup reaches it.
		Closer: closer(func() error { t.detach(); return nil }),
	}
	if tty {
		stream.Stdout = &t.shown
		stream.Resize = func(_ context.Context, cols, rows uint16) error { return t.resize(cols, rows) }
	} else {
		// One stream, as the engine's own is: each chunk says which output
		// of the program it came from, in the order the program wrote them.
		stream.Next = t.shown.next
		stream.EndInput = func() error { t.endInput(); return nil }
	}
	return stream, nil
}

// TTYs is how many terminals the engine was asked to start.
func (f *Fake) TTYs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ttys)
}

// HangUp ends each terminal and each port bridge of a container whose
// session the mark names, as the hangup of the daemon does in a real
// sandbox, and reports how many it ended. The match is the helper's own
// (guest.MarkedBy), so the test engine and the helper agree on what one
// hangup ends. One hangup reaches one container, because it is one command
// in one sandbox.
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
	return n + f.hangUpBridges(container, mark)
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

// shown is what a program has written and nobody has read yet, in the
// order it wrote it: each chunk says whether it went to the error output.
// A write to it never waits, because a real terminal does not stop while
// the person reads.
type shown struct {
	mu     sync.Mutex
	cond   *sync.Cond
	chunks []chunk
	done   bool
}

// chunk is one piece of what the program wrote, and the output it came
// from.
type chunk struct {
	b      []byte
	stderr bool
}

func (s *shown) Write(p []byte) (int, error) { return s.write(p, false) }

// writeErr is a write to the error output of the program.
func (s *shown) writeErr(p []byte) (int, error) { return s.write(p, true) }

func (s *shown) write(p []byte, stderr bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return 0, io.ErrClosedPipe
	}
	s.chunks = append(s.chunks, chunk{b: append([]byte(nil), p...), stderr: stderr})
	s.cond.Broadcast()
	return len(p), nil
}

// take gives the next piece and the output it came from.
func (s *shown) take(p []byte) (int, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.chunks) == 0 && !s.done {
		s.cond.Wait()
	}
	if len(s.chunks) == 0 {
		return 0, false, io.EOF
	}
	c := &s.chunks[0]
	n := copy(p, c.b)
	if c.b = c.b[n:]; len(c.b) == 0 {
		s.chunks = s.chunks[1:]
	}
	return n, c.stderr, nil
}

// Read gives what the terminal of a session shows: one output, because a
// terminal joins the two of a program.
func (s *shown) Read(p []byte) (int, error) {
	n, _, err := s.take(p)
	return n, err
}

// next is the one stream of a session without a terminal.
func (s *shown) next(p []byte) (int, bool, error) { return s.take(p) }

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
	// tty says whether the program runs on a terminal.
	tty bool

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
	var say, complain []string
	code, ending := 0, false
	for _, b := range p {
		// The end-of-file character ends an input only where a terminal
		// reads it as the end of one. Without a terminal it is a byte.
		if b == eof && t.tty {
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
		case line == "size" && t.tty:
			say = append(say, strconv.Itoa(int(t.cols))+"x"+strconv.Itoa(int(t.rows))+"\n")
		case strings.HasPrefix(line, "err ") && !t.tty:
			complain = append(complain, "error: "+strings.TrimPrefix(line, "err ")+"\n")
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
	for _, s := range complain {
		if _, err := t.shown.writeErr([]byte(s)); err != nil {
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

// endInput ends the program as the end of its input does: a program whose
// input is a pipe reads an end of file and leaves.
func (t *fakeTTY) endInput() { t.end(0) }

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

// NoSessions says why this engine can hold no session at all, which is
// nothing unless a test set it.
func (f *Fake) NoSessions() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.NoSessionsWhy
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

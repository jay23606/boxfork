package enginetest

import (
	"context"
	"io"
	"slices"
	"sync"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// A port bridge in the test engine runs the real helper, as Exec does: the
// helper's bridge command then dials a port of the machine the tests run
// on, and a test can put a listener there. So a test of the bridge goes
// through the true protocol of the helper, the real answer line, the real
// half-close and the real copying of bytes.
//
// The daemon's end of the stream is what Close ends. The helper stays, as
// it stays on a real engine: a signal is what ends it there, and the
// hangup of the daemon is what sends one. This engine has no process to
// signal, so HangUp here ends the streams of the helper and counts the
// bridge as ended. The copy of the helper that waits for the port to send
// something stays in this process until that port closes. What a real
// sandbox is left with is proven by scripts/proof/ports.sh.

// IsBridge reports whether a process to run is the helper's bridge
// command. The engine runs that one for real.
func IsBridge(argv []string) bool {
	return len(argv) == 3 && argv[0] == guest.Path && argv[1] == "bridge"
}

// bridge is one run of the helper's bridge command.
type bridge struct {
	// container is the container it runs in, and env is the environment it
	// started with: the hangup reads the bridge's mark from that
	// environment, as it reads the mark of a terminal session.
	container string
	env       []string
	// out is what the helper wrote, in the order it wrote it, each piece
	// with the output it came from.
	out shown
	// in is the helper's input.
	in *io.PipeWriter

	mu   sync.Mutex
	done bool
	// code is the status the helper ended with, and ended is closed then.
	code  int
	ended chan struct{}
}

// execBridge starts the helper's bridge command and gives the stream of a
// session without a terminal, as ExecPipes does.
func (f *Fake) execBridge(id string, spec engine.ExecSpec) (*engine.ExecStream, error) {
	f.execs.Add(1)
	if err := f.fail("ExecPipes"); err != nil {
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
		if stream := hook(id, spec, 0, 0); stream != nil {
			// A container that goes takes the exec with it, as a real engine
			// does, whoever gave the stream.
			f.mu.Lock()
			if f.streams == nil {
				f.streams = map[string][]func(){}
			}
			f.streams[id] = append(f.streams[id], func() { stream.Close() })
			f.mu.Unlock()
			return stream, nil
		}
	}
	inR, inW := io.Pipe()
	b := &bridge{container: id, env: slices.Clone(spec.Env), in: inW, ended: make(chan struct{})}
	b.out.cond = sync.NewCond(&b.out.mu)
	go func() {
		code := guest.Main(spec.Argv[1:], inR, &b.out, errOutput{&b.out})
		inR.Close()
		b.stop(code)
	}()
	f.mu.Lock()
	if f.streams == nil {
		f.streams = map[string][]func(){}
	}
	// A container that goes takes the helper with it, as a real engine
	// does: the helper is killed, so its exit status is the status of a
	// process that a signal ended and never 0.
	f.streams[id] = append(f.streams[id], func() { b.stop(137) })
	f.bridges = append(f.bridges, b)
	f.mu.Unlock()
	return &engine.ExecStream{
		Stdin: inW,
		// One stream, as the engine's own is: each piece says which output
		// of the helper it came from.
		Next: b.out.next,
		// Nothing is kept aside: what the helper writes to its error output
		// comes down the one stream.
		Stderr:   func() string { return "" },
		EndInput: func() error { return inW.Close() },
		Wait:     b.wait,
		// The daemon's end of the stream only. The helper stays, as it
		// stays on a real engine.
		Closer: closer(func() error { b.detach(); return nil }),
	}, nil
}

// errOutput is the helper's error output: what it writes there goes down
// the one stream, marked as the error output.
type errOutput struct{ s *shown }

func (e errOutput) Write(p []byte) (int, error) { return e.s.writeErr(p) }

// detach closes the daemon's end of the stream. The helper reads the end of
// its input, as it does when the engine drops the connection of the exec,
// and what it writes from now on reaches nobody.
func (b *bridge) detach() {
	b.in.Close()
	b.out.close()
}

// stop ends the bridge: the helper left, or the container went.
func (b *bridge) stop(code int) {
	b.mu.Lock()
	if b.done {
		b.mu.Unlock()
		return
	}
	b.done, b.code = true, code
	b.mu.Unlock()
	close(b.ended)
	b.in.Close()
	b.out.close()
}

func (b *bridge) wait(ctx context.Context) (int, error) {
	select {
	case <-b.ended:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.code, nil
}

func (b *bridge) over() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.done
}

// Bridges is how many port bridges the engine was asked to start.
func (f *Fake) Bridges() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bridges)
}

// BridgesOpen is how many of those have not ended.
func (f *Fake) BridgesOpen() int {
	f.mu.Lock()
	bridges := slices.Clone(f.bridges)
	f.mu.Unlock()
	open := 0
	for _, b := range bridges {
		if !b.over() {
			open++
		}
	}
	return open
}

// hangUpBridges ends each bridge of a container whose mark matches, as the
// hangup of the daemon ends the helper in a real sandbox, and reports how
// many it ended.
func (f *Fake) hangUpBridges(container, mark string) int {
	f.mu.Lock()
	bridges := slices.Clone(f.bridges)
	f.mu.Unlock()
	n := 0
	for _, b := range bridges {
		if b.container != container || b.over() || !guest.MarkedBy(b.env, mark) {
			continue
		}
		b.stop(129)
		n++
	}
	return n
}

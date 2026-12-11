package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// A command that is run to its end and answered in one piece (Run) does not
// have the engine start a process for it. The first such command in a sandbox
// has the engine start the helper once, as `guest serve`, and that connection
// is kept: each command after it is a frame sent down it, which the helper
// answers by starting the command itself. Under gVisor that is about a
// millisecond where a process started by the engine takes ten or more.
//
// The connection is closed once no command has used it for a while, so a
// sandbox nobody uses goes back to running nothing but its init. Commands
// that are streamed (Exec) and file operations each still get a connection
// of their own.

const (
	// DefaultConnectionIdle is how long a sandbox's connection for commands
	// is kept after the last command that used it.
	DefaultConnectionIdle = time.Minute
	// keptStdin is the most stdin a command may have and still go down the
	// kept connection. The helper holds a command's stdin until the command
	// reads it, and must never wait for room: every other command of the
	// sandbox is behind the same reader.
	keptStdin = 1 << 20
	// keptHello is how long a helper has to say hello.
	keptHello = 15 * time.Second
	// keptStall is how long the helper may leave a frame untaken, or a
	// command it was sent unanswered. Whatever runs in the sandbox can stop
	// the helper; that must cost the sandbox one command and its
	// connection, and nothing else. Time the sandbox spends frozen by the
	// engine, and keptStall after it, does not count.
	keptStall = 10 * time.Second
	// keptRetry is how long after a failed attempt to open a sandbox's
	// connection its commands each get a connection of their own, before
	// the helper is asked again. Something in the sandbox that stops each
	// new helper then costs one command a wait, not every command.
	keptRetry = 30 * time.Second
)

// errKeptOver says a command was not started because the connection it was
// to go down has ended. Nothing ran, so it can be sent another way.
var errKeptOver = errors.New("the sandbox's connection for commands has ended")

// cmdConn is a sandbox's connection for commands.
type cmdConn struct {
	container string
	stream    *engine.ExecStream
	w         *guest.MuxWriter
	stall     time.Duration
	now       func() time.Time
	// held reports whether the sandbox is frozen, or was until a moment
	// ago: its helper cannot answer then, through no fault of its own.
	held func() bool

	mu   sync.Mutex
	runs map[uint32]*keptRun
	next uint32
	// idleAt is since when no command has been running over it.
	idleAt time.Time
	// ended is closed, under mu, when the connection is over. No command is
	// started over it after that.
	ended chan struct{}
	why   error
	// retired is set on a connection whose helper left a command
	// unanswered. The commands that run over it are left to end, no new one
	// is sent down it, and it is closed when the last of them is gone.
	retired bool
}

// keptRun is a command sent down a kept connection that has not ended.
type keptRun struct {
	out, errOut capped
	exit        *guest.Exit
	// heard is closed when the helper first says anything about the
	// command, and done when it has said how the command ended.
	heard chan struct{}
	done  chan struct{}
}

// openKept has the engine start the helper that serves commands. old reports
// a helper from before there was such a thing: asking that sandbox again is
// pointless.
func openKept(ctx context.Context, eng engine.Engine, containerID string, hello, stall time.Duration, now func() time.Time, held func() bool) (k *cmdConn, old bool, err error) {
	// ctx bounds the start only (see engine.Engine): the connection
	// outlives the request that happens to open it.
	stream, err := eng.Exec(ctx, containerID, engine.ExecSpec{Argv: []string{guest.Path, "serve"}})
	if err != nil {
		return nil, false, err
	}
	r := bufio.NewReaderSize(stream.Stdout, 64<<10)
	type first struct {
		typ byte
		p   []byte
		err error
	}
	got := make(chan first, 1)
	go func() {
		typ, _, p, err := guest.ReadMux(r)
		got <- first{typ, p, err}
	}()
	select {
	case f := <-got:
		var said guest.Hello
		switch {
		case f.err != nil:
			detail := stream.Stderr()
			stream.Close()
			if detail == "" {
				detail = f.err.Error()
			}
			return nil, errors.Is(f.err, io.EOF) && strings.Contains(detail, "unknown command"), errors.New(detail)
		case f.typ != guest.FrameHello || json.Unmarshal(f.p, &said) != nil:
			stream.Close()
			return nil, false, errors.New("the helper did not say hello")
		}
	case <-ctx.Done():
		stream.Close()
		return nil, false, ctx.Err()
	case <-time.After(hello):
		stream.Close()
		return nil, false, errors.New("the helper did not say hello in time")
	}
	k = &cmdConn{
		container: containerID, stream: stream, w: guest.NewMuxWriter(stream.Stdin), stall: stall, now: now, held: held,
		runs: map[uint32]*keptRun{}, idleAt: now(), ended: make(chan struct{}),
	}
	go k.read(r)
	return k, false, nil
}

// read takes what the helper says and gives it to the command it is about.
// Everything that arrives was written inside the sandbox: a frame about no
// command is dropped, each command keeps no more output than its limit, and
// a frame that makes no sense ends the connection.
func (k *cmdConn) read(r *bufio.Reader) {
	for {
		typ, id, p, err := guest.ReadMux(r)
		if err != nil {
			k.end(err)
			return
		}
		bad := false
		k.mu.Lock()
		if run := k.runs[id]; run != nil {
			select {
			case <-run.heard:
			default:
				close(run.heard)
			}
			switch typ {
			case guest.FrameStdout:
				run.out.add(p)
			case guest.FrameStderr:
				run.errOut.add(p)
			case guest.FrameExit:
				var e guest.Exit
				if json.Unmarshal(p, &e) != nil {
					bad = true
					break
				}
				run.exit = &e
				k.forgetLocked(id)
				close(run.done)
			}
		}
		k.mu.Unlock()
		if bad {
			k.end(errors.New("bad frame from the sandbox helper"))
			return
		}
	}
}

// forgetLocked takes a command off the connection. The caller holds k.mu.
func (k *cmdConn) forgetLocked(id uint32) {
	delete(k.runs, id)
	if len(k.runs) == 0 {
		k.idleAt = k.now()
		if k.retired {
			go k.close()
		}
	}
}

// retireLocked stops new commands from being sent down the connection, and
// closes it at once when nothing runs over it. The caller holds k.mu.
func (k *cmdConn) retireLocked() {
	k.retired = true
	if len(k.runs) == 0 {
		go k.close()
	}
}

// frozen reports whether the sandbox is, or just was, frozen by the engine.
func (k *cmdConn) frozen() bool { return k.held != nil && k.held() }

// watch calls f once the stall time has passed outside a freeze of the
// sandbox, unless stop is called first. stop waits for an f under way.
//
// Whether the sandbox is frozen is asked before the watch's own lock is
// taken. The manager answers under its lock, which it holds while it writes
// its state file, and that can take longer than the stall time. A write
// that ends meanwhile was taken by the helper, and stop must be able to say
// so before the answer comes.
func (k *cmdConn) watch(f func()) (stop func()) {
	var mu sync.Mutex
	var t *time.Timer
	stopped := false
	fire := func() {
		frozen := k.frozen()
		mu.Lock()
		defer mu.Unlock()
		switch {
		case stopped:
		case frozen:
			t.Reset(k.stall)
		default:
			f()
		}
	}
	mu.Lock()
	t = time.AfterFunc(k.stall, fire)
	mu.Unlock()
	return func() {
		mu.Lock()
		stopped = true
		mu.Unlock()
		t.Stop()
	}
}

// usable reports whether a new command can be sent down the connection.
func (k *cmdConn) usable() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return !k.retired && !k.over()
}

// end is the end of the connection, for whatever reason. Commands still
// running over it are stopped by the helper when it sees the connection go.
func (k *cmdConn) end(why error) {
	k.mu.Lock()
	select {
	case <-k.ended:
		k.mu.Unlock()
		return
	default:
	}
	k.why = why
	close(k.ended)
	k.mu.Unlock()
	k.stream.Close()
}

func (k *cmdConn) close() { k.end(errKeptOver) }

// over reports whether the connection has ended.
func (k *cmdConn) over() bool {
	select {
	case <-k.ended:
		return true
	default:
		return false
	}
}

// closeIfIdle closes a connection no command has used for d, and reports
// whether it is closed now. A command is either started before this looks or
// is not started over this connection at all.
func (k *cmdConn) closeIfIdle(d time.Duration) bool {
	k.mu.Lock()
	select {
	case <-k.ended:
		k.mu.Unlock()
		return true
	default:
	}
	if len(k.runs) > 0 || k.now().Sub(k.idleAt) < d {
		k.mu.Unlock()
		return false
	}
	k.why = errKeptOver
	close(k.ended)
	k.mu.Unlock()
	k.stream.Close()
	return true
}

// send writes one frame. A helper that does not take it in time has been
// stopped or is stuck, and the connection is ended: a writer waiting on it
// would otherwise hold up every command of the sandbox for good.
func (k *cmdConn) send(typ byte, id uint32, p []byte) error {
	stop := k.watch(func() {
		k.end(errors.New("the sandbox's helper stopped taking what it was sent"))
	})
	defer stop()
	return k.w.Write(typ, id, p)
}

// lost explains a command whose connection ended before its exit status came.
func (k *cmdConn) lost() error {
	msg := "the command's connection to the sandbox was lost"
	k.mu.Lock()
	why := k.why
	k.mu.Unlock()
	if detail := k.stream.Stderr(); detail != "" {
		msg += ": " + detail
	} else if why != nil && !errors.Is(why, io.EOF) && !errors.Is(why, io.ErrUnexpectedEOF) && !errors.Is(why, errKeptOver) {
		msg += ": " + why.Error()
	}
	return errors.New(msg)
}

// run runs a command to its end over the connection. started is false when
// the command was never sent, which leaves the caller free to send it
// another way; once it is true the command may have run.
func (k *cmdConn) run(ctx context.Context, spec guest.RunSpec, stdin []byte, limit int) (res Result, started bool, err error) {
	spec.Stdin = stdin != nil
	b, _ := json.Marshal(spec)
	run := &keptRun{heard: make(chan struct{}), done: make(chan struct{})}
	run.out.limit, run.errOut.limit = limit, limit

	k.mu.Lock()
	if k.over() || k.retired {
		k.mu.Unlock()
		return Result{}, false, errKeptOver
	}
	// A number is free again once its command has ended. Zero is the
	// helper's own.
	for {
		k.next++
		if _, used := k.runs[k.next]; !used && k.next != 0 {
			break
		}
	}
	id := k.next
	k.runs[id] = run
	k.mu.Unlock()
	drop := func() {
		k.mu.Lock()
		if k.runs[id] == run {
			k.forgetLocked(id)
		}
		k.mu.Unlock()
	}

	// A frame goes out in one write, and the helper acts on whole frames
	// only: a spec whose write failed was not started.
	if err := k.send(guest.FrameSpec, id, b); err != nil {
		drop()
		return Result{}, false, errKeptOver
	}
	if stdin != nil {
		for rest := stdin; len(rest) > 0; {
			n := min(len(rest), 256<<10)
			if k.send(guest.FrameStdin, id, rest[:n]) != nil {
				break // the connection is ending, which is found out below
			}
			rest = rest[n:]
		}
		k.send(guest.FrameStdinEOF, id, nil)
	}
	// The helper answers a command at once, by saying that it started or
	// why it did not. One that says nothing has been stopped by something
	// in the sandbox, and would leave this command and every later one
	// waiting for good. The wait starts once all of the command is sent:
	// the time stdin takes to go is the time the helper takes to read it.
	unheard := time.NewTimer(k.stall)
	defer unheard.Stop()

	finished := func() Result {
		return Result{
			Stdout: run.out.text(), Stderr: run.errOut.text(),
			ExitCode: run.exit.ExitCode, Signal: run.exit.Signal,
			TimedOut: run.exit.TimedOut, Error: run.exit.Error,
			Truncated: run.out.truncated || run.errOut.truncated,
		}
	}
	heard, late := run.heard, unheard.C
	for {
		select {
		case <-run.done:
			return finished(), true, nil
		case <-heard:
			heard, late = nil, nil
		case <-late:
			if k.frozen() {
				// The engine froze the sandbox, and the helper with it.
				unheard.Reset(k.stall)
				continue
			}
			// What the helper said about the command, and the end of the
			// wait, can come at the same moment. What it said wins.
			k.mu.Lock()
			select {
			case <-run.done:
				k.mu.Unlock()
				return finished(), true, nil
			case <-run.heard:
				k.mu.Unlock()
				heard, late = nil, nil
				continue
			default:
			}
			// It may yet be started, so it is not sent again. It is asked
			// to be stopped, the commands already running are left alone,
			// and the next command gets a new connection and a new helper.
			k.forgetLocked(id)
			k.retireLocked()
			k.mu.Unlock()
			go k.send(guest.FrameClose, id, nil)
			return Result{}, true, errors.New("the sandbox's helper did not answer for the command; whatever runs in the sandbox may have stopped it")
		case <-ctx.Done():
			drop()
			// Whoever gave up is not kept waiting for the helper to take this.
			go k.send(guest.FrameClose, id, nil)
			return Result{}, true, ctx.Err()
		case <-k.ended:
			select {
			case <-run.done:
				return finished(), true, nil
			default:
			}
			return Result{}, true, k.lost()
		}
	}
}

// keptFor returns the sandbox's connection for commands, opening one when
// there is none that still works. It returns nil for a sandbox that has to
// do without: the command then gets a connection of its own.
func (m *Manager) keptFor(ctx context.Context, id, containerID string) *cmdConn {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	if ok && rec.connGate == nil {
		rec.connGate = make(chan struct{}, 1)
	}
	m.mu.Unlock()
	if !ok {
		return nil
	}
	// One request opens the connection and the others wait for it, each
	// for no longer than it is willing to wait at all.
	select {
	case rec.connGate <- struct{}{}:
	case <-ctx.Done():
		return nil
	}
	defer func() { <-rec.connGate }()
	m.mu.Lock()
	if rec.ContainerID != containerID {
		// The command had its turn in a container the sandbox no longer
		// has. The connection is the new container's, and stays so.
		m.mu.Unlock()
		return nil
	}
	if rec.frozen > 0 {
		// A frozen sandbox's helper cannot answer. The command gets a
		// connection of its own, which the engine refuses as it always has.
		m.mu.Unlock()
		return nil
	}
	k := rec.conn
	// Not to be opened: the helper cannot keep a connection, or failed to
	// open one a moment ago.
	without := rec.noConnIn == containerID ||
		(!rec.openFailed.IsZero() && time.Since(rec.openFailed) < m.openRetry)
	switch {
	case k == nil:
	case k.container != containerID:
		// It belongs to a container the sandbox had before.
		rec.conn = nil
		defer k.close()
		k = nil
	case !k.usable():
		// It ended, or is only left to finish what runs over it.
		rec.conn = nil
		k = nil
	}
	m.mu.Unlock()
	if without || k != nil {
		return k
	}
	held := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return rec.heldLocked(m.stall)
	}
	k, old, err := openKept(ctx, m.cfg.Engine, containerID, m.helloWait, m.stall, m.cfg.Now, held)
	if err != nil {
		switch {
		case old:
			// A suspended sandbox comes back in a new container, with the
			// helper of this build.
			m.mu.Lock()
			rec.noConnIn = containerID
			m.mu.Unlock()
			m.cfg.Log.Info("the sandbox was started by an earlier build, whose helper cannot keep a connection for commands; each of its commands gets its own", "id", id)
		case ctx.Err() != nil:
			// The caller gave up; that says nothing about the helper.
		default:
			m.mu.Lock()
			rec.openFailed = time.Now()
			m.mu.Unlock()
			// The command is sent the other way, and that says what is wrong.
			m.cfg.Log.Debug("could not open a sandbox's connection for commands", "id", id, "error", err)
		}
		return nil
	}
	m.mu.Lock()
	if cur, ok := m.boxes[id]; !ok || cur != rec || rec.dying || rec.ContainerID != containerID {
		m.mu.Unlock()
		k.close()
		return nil
	}
	rec.openFailed = time.Time{}
	rec.conn = k
	m.mu.Unlock()
	return k
}

// runKept runs a command over the sandbox's kept connection. handled is
// false when the command was not sent that way and nothing has happened yet.
func (m *Manager) runKept(ctx context.Context, id string, spec guest.RunSpec, stdin []byte, limit int) (res Result, handled bool, err error) {
	if m.cfg.ConnectionIdle < 0 || len(stdin) > keptStdin {
		return Result{}, false, nil
	}
	if (spec.Cmd == "") == (len(spec.Argv) == 0) || spec.TimeoutMS < 0 {
		return Result{}, false, nil // refused, with the reason, by the other way
	}
	l, err := m.use(ctx, id)
	if err != nil {
		return Result{}, true, err
	}
	defer l.done()
	// A connection that ended between two commands is found out by the
	// command that follows: that one gets a new connection.
	for range 2 {
		if l.wasCut() {
			return Result{}, true, ErrReset
		}
		k := m.keptFor(ctx, id, l.containerID)
		if k == nil {
			if err := ctx.Err(); err != nil {
				return Result{}, true, err
			}
			if l.wasCut() {
				return Result{}, true, ErrReset
			}
			return Result{}, false, nil
		}
		res, started, err := k.run(ctx, spec, stdin, limit)
		if started {
			if err != nil && ctx.Err() == nil {
				err = m.cutOff(id, err)
				if l.wasCut() {
					err = ErrReset
				}
			}
			return res, true, err
		}
		if err := ctx.Err(); err != nil {
			return Result{}, true, err
		}
		if l.wasCut() {
			return Result{}, true, ErrReset
		}
	}
	return Result{}, false, nil
}

// closeIdleConns closes the connections no command has used for a while, and
// lets go of those that have ended.
func (m *Manager) closeIdleConns() {
	m.mu.Lock()
	var open []*record
	for _, rec := range m.boxes {
		if rec.conn != nil {
			open = append(open, rec)
		}
	}
	m.mu.Unlock()
	for _, rec := range open {
		m.mu.Lock()
		k := rec.conn
		m.mu.Unlock()
		if k == nil || (k.usable() && !k.closeIfIdle(m.cfg.ConnectionIdle)) {
			continue
		}
		m.mu.Lock()
		if rec.conn == k {
			rec.conn = nil
		}
		m.mu.Unlock()
	}
}

// dropConn closes a sandbox's connection for commands, if it has one. The
// caller holds m.mu.
func (m *Manager) dropConn(rec *record) {
	if k := rec.conn; k != nil {
		rec.conn = nil
		go k.close()
	}
}

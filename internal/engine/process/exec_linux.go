//go:build linux && (amd64 || arm64)

package process

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// Every process of a sandbox is started here, and every one of them is
// started through the launcher (guest confine) as the sandbox's own user.
// There is no other way into a sandbox, so nothing of a sandbox runs
// without the user, the limits, no new privileges, Landlock and the
// seccomp filter that the launcher applies.

// started are the processes this daemon started itself, whichever engine
// started them. Only a process that is not one of these is collected when
// the strays are (reapStrays): one that is waits where it was started, and
// collecting it here would take its exit status away from that caller.
//
// It belongs to the program and not to an engine, because the kernel gives
// the processes to the program. Two engines in one program would otherwise
// collect each other's children.
var started = &pids{live: map[int]bool{}}

type pids struct {
	mu   sync.Mutex
	live map[int]bool
	// starting is held while a process is started and put in the list, and
	// while collect looks a process up in the list and waits for it. A
	// process that had started and was not yet in the list would be a
	// stray to whatever collects, and a process that dies in that moment is
	// exactly what a reset makes: it ends the sandbox's processes while new
	// ones are being started.
	starting sync.Mutex
}

// collect waits for a process that has ended and only waits to be
// collected, unless this program started it itself: that one is waited for
// where it was started, and a wait here would take its exit status away
// from there. The look-up and the wait are one step under started.starting,
// so that no process can be started and become this program's own between
// them. Every wait for a process this program did not start goes through
// here: the collector of strays and the killing of a sandbox's user.
func collect(pid int) {
	started.starting.Lock()
	defer started.starting.Unlock()
	if started.has(pid) {
		return
	}
	syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
}

func (p *pids) add(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live[pid] = true
}

func (p *pids) drop(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.live, pid)
}

func (p *pids) has(pid int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live[pid]
}

// run is one process of a sandbox that this daemon started.
type run struct {
	e    *Engine
	cmd  *exec.Cmd
	done chan struct{}
	// closed is closed by Close: whatever still reads the process's output
	// for a client that went away stops then.
	closed chan struct{}
	// once guards the end of the process, which both a reader that is
	// finished and a caller that closes the stream ask for.
	once sync.Once
	mu   sync.Mutex
	code int
	err  error
	// closers are the ends of the pipes this daemon holds.
	closers []io.Closer
}

// wait returns the process's exit status, waiting for it to end.
func (r *run) wait(ctx context.Context) (int, error) {
	select {
	case <-r.done:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.code, r.err
}

// close ends the process and lets go of the pipes. The sandbox carries on:
// only this one process of it ends.
func (r *run) Close() error {
	r.once.Do(func() {
		close(r.closed)
		// The input first: the helper ends of its own accord when its input
		// ends, and a helper that is in the middle of answering then
		// finishes its answer.
		for _, c := range r.closers {
			c.Close()
		}
		if r.cmd.Process != nil {
			r.cmd.Process.Kill()
		}
	})
	return nil
}

// launcher is the command that runs argv in a sandbox: the launcher, with
// the target on its command line and nothing else. The spec goes to it on
// a pipe (see guest.ConfineSpecFD): the command line of every process is
// there for every sandbox to read, and the spec holds the environment the
// sandbox's creator gave it.
//
// The caller starts the command, closes the read end it gets back once the
// command has started, and writes the spec to the write end.
func launcher(argv []string) (cmd *exec.Cmd, specR, specW *os.File, err error) {
	full := guest.ConfineArgv(guest.Path, argv)
	cmd = exec.Command(full[0], full[1:]...)
	// The launcher takes everything from its spec, so that what a sandbox
	// gets is what the daemon wrote and nothing of the daemon's own.
	cmd.Env = []string{}
	cmd.Dir = "/"
	if specR, specW, err = os.Pipe(); err != nil {
		return nil, nil, nil, fmt.Errorf("making the pipe the launcher reads its spec from: %w", err)
	}
	// The first of the extra descriptors is descriptor 3.
	cmd.ExtraFiles = []*os.File{specR}
	return cmd, specR, specW, nil
}

// errSaving is the refusal of a command while the sandbox's files are
// being saved.
func errSaving(b *Box) error {
	return fmt.Errorf("sandbox %s takes no command while its files are being saved; try again when the snapshot is done", b.Name)
}

// spawn starts one process of a sandbox under the launcher.
//
// The check that the sandbox's files are not being saved, the start and
// the entry in the box's own list are one step under the box's lock, so
// that a snapshot either sees the process in that list or refuses it
// before it starts; see Commit.
func (e *Engine) spawn(b *Box, argv []string, spec guest.ConfineSpec, stdin io.Reader, stdout, stderr *os.File, tty *os.File) (*run, error) {
	cmd, specR, specW, err := launcher(argv)
	if err != nil {
		return nil, err
	}
	defer specW.Close()
	cmd.SysProcAttr = &syscall.SysProcAttr{
		// A session of its own, so that a signal to the daemon's own
		// session does not reach the sandbox's processes. There is no tie
		// to the life of the daemon either: a daemon that is killed leaves
		// the sandbox running.
		Setsid: true,
	}
	if tty != nil {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr.Setctty, cmd.SysProcAttr.Ctty = true, 0
	} else {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	}
	// The start and the entry in the list of this program's own processes
	// are one step. Between them the process would be a stray to the
	// collector, which would wait for it and take its exit status from the
	// wait below; see started.
	b.mu.Lock()
	if b.frozen {
		b.mu.Unlock()
		specR.Close()
		return nil, errSaving(b)
	}
	started.starting.Lock()
	err = cmd.Start()
	if err == nil {
		started.add(cmd.Process.Pid)
	}
	started.starting.Unlock()
	if err == nil {
		if b.procs == nil {
			b.procs = map[int]*os.Process{}
		}
		b.procs[cmd.Process.Pid] = cmd.Process
	}
	b.mu.Unlock()
	specR.Close()
	if err != nil {
		return nil, fmt.Errorf("starting a process of sandbox %s: %w", b.Name, err)
	}
	// The launcher reads the spec to its end before it does anything else.
	// A write that fails is a launcher that ended first, and its own exit
	// status, which the wait below reports, says why.
	specW.Write(guest.EncodeConfineSpec(spec))
	specW.Close()
	r := &run{e: e, cmd: cmd, done: make(chan struct{}), closed: make(chan struct{})}
	pid := cmd.Process.Pid
	go func() {
		err := cmd.Wait()
		code, err := exitStatus(cmd.ProcessState, err, argv[0])
		r.mu.Lock()
		r.code, r.err = code, err
		r.mu.Unlock()
		started.drop(pid)
		b.mu.Lock()
		delete(b.procs, pid)
		b.mu.Unlock()
		close(r.done)
	}()
	return r, nil
}

// startInit starts a sandbox's first process: the helper's init, which
// collects the sandbox's processes that lose their parent.
func (e *Engine) startInit(b *Box) (proc, error) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return proc{}, err
	}
	defer null.Close()
	// What the launcher says when it refuses is the whole reason a sandbox
	// did not start, so it is read and not thrown away.
	said := &safeBuffer{}
	errR, errW, err := os.Pipe()
	if err != nil {
		return proc{}, err
	}
	go func() {
		io.Copy(said, errR)
		errR.Close()
	}()
	r, err := e.spawn(b, []string{guest.Path, "init"}, b.confine(nil, true), null, null, errW, nil)
	errW.Close()
	if err != nil {
		return proc{}, err
	}
	p, err := waitConfined(b, r.cmd.Process.Pid, confineWait)
	if err != nil {
		r.Close()
		code, _ := r.wait(context.Background())
		if said := said.text(); said != "" {
			return proc{}, fmt.Errorf("%w: %s", err, said)
		}
		return proc{}, fmt.Errorf("%w; the launcher ended with status %d", err, code)
	}
	return p, nil
}

// confineWait is how long the launcher has to apply the confinement and
// give up the daemon's own user.
const confineWait = 10 * time.Second

// waitConfined watches the sandbox's first process until the kernel says
// it runs as the sandbox's user, which is the launcher's doing. The
// launcher starts as this daemon does, as root, and gives that up within
// the moment; until it has, the kernel still says root.
//
// The launcher execs nothing when a step of the confinement fails, so a
// process that is still root when it ends was never confined, and the
// sandbox is not handed over. The wait is bounded: a launcher that neither
// drops the user nor ends is a failure like any other.
func waitConfined(b *Box, pid int, wait time.Duration) (proc, error) {
	deadline := time.Now().Add(wait)
	for {
		p, err := readProc(pid)
		switch {
		case err != nil:
			return proc{}, fmt.Errorf("the sandbox's first process ended before it was confined, so the sandbox was not started")
		case p.zombie:
			return proc{}, fmt.Errorf("the sandbox's first process ended before it was confined, so the sandbox was not started")
		case p.uid == b.UID:
			return p, nil
		case p.uid != 0:
			return proc{}, fmt.Errorf("the sandbox's first process runs as user %d and not as the sandbox's own user %d", p.uid, b.UID)
		case time.Now().After(deadline):
			return proc{}, fmt.Errorf("the sandbox's first process still runs as root after %s, so its confinement was not applied", wait)
		}
		<-tick()
	}
}

// execCheck refuses what this engine will not start, and answers the
// helper's questions about the machine itself.
func (e *Engine) execCheck(b *Box, spec engine.ExecSpec) (*engine.ExecStream, error) {
	n := b.now()
	if !n.alive(b.UID) {
		return nil, fmt.Errorf("sandbox %s is not running", b.Name)
	}
	if n.paused {
		return nil, fmt.Errorf("sandbox %s is paused", b.Name)
	}
	if n.frozen {
		return nil, errSaving(b)
	}
	if spec.WorkingDir != "" && spec.WorkingDir != b.Dir {
		return nil, fmt.Errorf("%w: in the process isolation mode the working directory of a sandbox is its folder, %s, and not %s", engine.ErrUnsupported, b.Dir, spec.WorkingDir)
	}
	// Whatever is asked for runs through the launcher as the sandbox's own
	// user, so the program itself is not this engine's business. It has to
	// be named by a path: the launcher execs it and looks in no search
	// path of its own.
	argv := spec.Argv
	if len(argv) == 0 || !strings.HasPrefix(argv[0], "/") {
		return nil, fmt.Errorf("%w: a process of a sandbox is started by its path, and %v is not one", engine.ErrUnsupported, argv)
	}
	if argv[0] == guest.Path && len(argv) > 1 {
		switch argv[1] {
		case "procs":
			// The helper would count the processes of the whole container,
			// which in this mode are not the sandbox's. The engine knows
			// whose they are: the sandbox's user.
			n, err := e.countProcs(b)
			if err != nil {
				return answer("", "guest: counting processes: "+err.Error()), nil
			}
			return answer(strconv.Itoa(n), ""), nil
		case "own":
			// A volume of this mode is a folder of the machine that every
			// sandbox mounting it may write, so there is nothing to hand
			// over inside the sandbox.
			return answer(guest.OwnKept, ""), nil
		case "dns":
			return nil, fmt.Errorf("%w: the sandboxes of the process isolation mode use the name servers of the container the daemon runs in, which is one file for all of them and not a sandbox's to write", engine.ErrUnsupported)
		case "fs":
			if len(argv) == 3 {
				if refused := b.outsideFolder(argv[2]); refused != "" {
					return answer(refused, ""), nil
				}
			}
		}
	}
	// Only the sandbox's own user, and only through the launcher. The two
	// questions above are the only ones the daemon asks as root, and they
	// are answered without a process.
	if spec.User != "" {
		return nil, fmt.Errorf("%w: every process of a sandbox of the process isolation mode runs as the sandbox's own user, and user %q cannot be asked for", engine.ErrUnsupported, spec.User)
	}
	if port, ok := bridgePort(argv); ok {
		if err := b.checkBridge(port); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// countProcs is how many processes the sandbox has besides its first one
// and besides the helper the daemon keeps open for commands. It is the
// same count the helper makes in a container, taken over the sandbox's
// user instead of over the whole process table.
func (e *Engine) countProcs(b *Box) (int, error) {
	ps, err := procsOf(b.UID)
	if err != nil {
		return 0, err
	}
	first := b.now().pid
	n := 0
	for _, p := range ps {
		if p.pid == first || p.zombie {
			continue
		}
		if cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(p.pid) + "/cmdline"); err == nil && string(cmdline) == guest.Path+"\x00serve\x00" {
			continue
		}
		n++
	}
	return n, nil
}

// answer is a stream that holds one line, for a question the engine
// answers itself.
func answer(line, errLine string) *engine.ExecStream {
	if line != "" {
		line += "\n"
	}
	return &engine.ExecStream{
		Stdin:  io.Discard,
		Stdout: strings.NewReader(line),
		Stderr: func() string { return errLine },
		Closer: closerFunc(func() error { return nil }),
	}
}

type closerFunc func() error

func (c closerFunc) Close() error { return c() }

// safeBuffer collects what a process wrote to its error output, which the
// caller reads while the process may still be writing.
type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// keptOutput is how much of a process's error output is kept. What is over
// it is read and dropped: the output of a sandbox is the sandbox's to
// choose, and this daemon's memory is not.
const keptOutput = 64 << 10

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if room := keptOutput - s.b.Len(); room > 0 {
		if len(p) > room {
			s.b.Write(p[:room])
			return len(p), nil
		}
		return s.b.Write(p)
	}
	return len(p), nil
}

func (s *safeBuffer) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(s.b.String())
}

func (e *Engine) Exec(_ context.Context, id string, spec engine.ExecSpec) (*engine.ExecStream, error) {
	b, err := e.box(id)
	if err != nil {
		return nil, err
	}
	if stream, err := e.execCheck(b, spec); stream != nil || err != nil {
		return stream, err
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	// The error output is kept aside: the daemon reads it only to explain a
	// failure, as it does of a container's exec.
	errBuf := &safeBuffer{}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	go func() {
		io.Copy(errBuf, errR)
		errR.Close()
	}()
	r, err := e.spawn(b, spec.Argv, b.confineFor(spec.Argv, spec.Env), inR, outW, errW, nil)
	// The ends the process holds are the process's own from here on.
	inR.Close()
	outW.Close()
	errW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, err
	}
	r.closers = []io.Closer{inW, outR}
	return &engine.ExecStream{Stdin: inW, Stdout: outR, Stderr: errBuf.text, Closer: r}, nil
}

// ExecPipes starts a process whose two outputs stay apart, for a session
// whose client has no terminal. Both come back through Next, each piece
// with the output it came from.
func (e *Engine) ExecPipes(_ context.Context, id string, spec engine.ExecSpec) (*engine.ExecStream, error) {
	b, err := e.box(id)
	if err != nil {
		return nil, err
	}
	if stream, err := e.execCheck(b, spec); stream != nil || err != nil {
		return stream, err
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	r, err := e.spawn(b, spec.Argv, b.confineFor(spec.Argv, spec.Env), inR, outW, errW, nil)
	inR.Close()
	outW.Close()
	errW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		errR.Close()
		return nil, err
	}
	r.closers = []io.Closer{inW, outR, errR}
	mix := newMixer(outR, errR, r.closed)
	return &engine.ExecStream{
		Stdin: inW,
		Next:  mix.next,
		// Nothing is kept aside: the error output of a session goes to its
		// client as it comes.
		Stderr: func() string { return "" },
		EndInput: func() error {
			// The input alone, so that a program sees its input end and can
			// still answer.
			return inW.Close()
		},
		Wait:   r.wait,
		Closer: r,
	}, nil
}

// ExecTTY starts a process on a terminal of its own, for a person who
// types to it. The two outputs of the program become one, as they do on a
// real terminal.
func (e *Engine) ExecTTY(_ context.Context, id string, spec engine.ExecSpec, cols, rows uint16) (*engine.ExecStream, error) {
	b, err := e.box(id)
	if err != nil {
		return nil, err
	}
	if stream, err := e.execCheck(b, spec); stream != nil || err != nil {
		return stream, err
	}
	master, slave, err := openPTY()
	if err != nil {
		return nil, err
	}
	if err := setWinsize(master.Fd(), cols, rows); err != nil {
		master.Close()
		slave.Close()
		return nil, fmt.Errorf("setting the size of the sandbox's terminal: %w", err)
	}
	r, err := e.spawn(b, spec.Argv, b.confineFor(spec.Argv, spec.Env), nil, nil, nil, slave)
	// The terminal belongs to the program from here on. This daemon holds
	// only the other end of it.
	slave.Close()
	if err != nil {
		master.Close()
		return nil, err
	}
	r.closers = []io.Closer{master}
	return &engine.ExecStream{
		Stdin: master, Stdout: master,
		// A terminal joins the two outputs, so there is no stderr to keep.
		Stderr: func() string { return "" },
		Resize: func(_ context.Context, cols, rows uint16) error {
			return setWinsize(master.Fd(), cols, rows)
		},
		Wait:   r.wait,
		Closer: r,
	}, nil
}

// openPTY makes a terminal and returns the end the daemon holds and the
// end the program gets.
func openPTY() (master, slave *os.File, err error) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("opening a terminal for the sandbox: %w", err)
	}
	// Unlock the other end, and ask which one it is.
	var unlock int32
	if err := ioctl(m.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); err != nil {
		m.Close()
		return nil, nil, fmt.Errorf("unlocking the sandbox's terminal: %w", err)
	}
	var n uint32
	if err := ioctl(m.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); err != nil {
		m.Close()
		return nil, nil, fmt.Errorf("asking which terminal was made: %w", err)
	}
	s, err := os.OpenFile("/dev/pts/"+strconv.Itoa(int(n)), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		return nil, nil, fmt.Errorf("opening the sandbox's end of the terminal: %w", err)
	}
	return m, s, nil
}

// setWinsize tells a terminal how many characters it shows.
func setWinsize(fd uintptr, cols, rows uint16) error {
	size := struct{ rows, cols, x, y uint16 }{rows, cols, 0, 0}
	return ioctl(fd, syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&size)))
}

func ioctl(fd, request, arg uintptr) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, request, arg); errno != 0 {
		return errno
	}
	return nil
}

// mixer reads two outputs of one process and gives them back in the order
// they arrived, each piece with the output it came from. One reader
// carries both, so neither can hold the other up.
type mixer struct {
	pieces chan piece
	// gone is closed once both readers have returned.
	gone chan struct{}
	// held is what is left of a piece a short read did not take.
	held piece
	err  error
}

type piece struct {
	data   []byte
	stderr bool
	err    error
}

// newMixer starts the two readers of a process's outputs. closed ends both
// readers when the session is closed. A client that went
// away without reading leaves a reader waiting to hand over a piece; the
// pipes being closed would not reach it there, and it would wait, with its
// buffer, for as long as the daemon runs.
func newMixer(out, errOut io.Reader, closed <-chan struct{}) *mixer {
	m := &mixer{pieces: make(chan piece, 8), gone: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(2)
	read := func(r io.Reader, stderr bool) {
		defer wg.Done()
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				select {
				case m.pieces <- piece{data: append([]byte(nil), buf[:n]...), stderr: stderr}:
				case <-closed:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go read(out, false)
	go read(errOut, true)
	go func() {
		wg.Wait()
		close(m.pieces)
		close(m.gone)
	}()
	return m
}

// next gives the next piece of what the process wrote.
func (m *mixer) next(p []byte) (int, bool, error) {
	if len(m.held.data) == 0 {
		if m.err != nil {
			return 0, false, m.err
		}
		got, ok := <-m.pieces
		if !ok {
			m.err = io.EOF
			return 0, false, io.EOF
		}
		m.held = got
	}
	n := copy(p, m.held.data)
	stderr := m.held.stderr
	m.held.data = m.held.data[n:]
	return n, stderr, nil
}

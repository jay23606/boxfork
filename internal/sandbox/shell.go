package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// A shell session is an open terminal in a sandbox: one process with a
// terminal of its own, which a person types to and reads from. It is not a
// command (run.go): a command is started, collected and reported, while a
// session is a stream in both directions that lasts until the person leaves
// or the process ends.
//
// A session does not go through the helper. The helper runs a command and
// frames its two outputs (decision 5), and a terminal has neither: it joins
// the outputs into one stream, and it carries the signals a person types.
// So the daemon asks the engine for an exec on a terminal and the process in
// the sandbox is the person's own program.
//
// A session follows the rules of a command. It brings a suspended sandbox
// back, and it is use of the sandbox for as long as it is open: the sandbox
// is not suspended under the person at its terminal, and the idle time
// starts again when the session ends. The timeout of the sandbox still ends
// it, a kill or a reset ends it, and a person who goes away ends the process
// in the sandbox.

// DefaultCols and DefaultRows are the size of a terminal for a client that
// gives none, as a terminal of 80 by 24 characters is the old default.
const (
	DefaultCols uint16 = 80
	DefaultRows uint16 = 24
)

// SessionEnv names the terminal session that a process belongs to. The
// daemon sets it for the program of each session, so a process the session
// started carries it too.
//
// It is there because a client that goes away does not end the program by
// itself. The engine keeps the terminal of an exec open after the daemon
// closes its connection to it, so nothing in the sandbox sees a hangup. The
// daemon thus sends the hangup itself, to the processes that carry this
// variable. HangUp does that.
const SessionEnv = "BOXFORK_SESSION"

// hangUpShell ends what a session left running in a sandbox whose helper
// does not have the hangup command: one of an earlier build.
//
// It reads the environment of each process and sends the hangup to those
// that carry the mark. It needs tr and grep, which an image does not have
// to have, so it says when they are missing: a hangup that could not be
// sent must not be reported as done. A directory with no process in it is
// not a process table, and it says that as well.
//
// The redirection of the error output comes before the one of the input, so
// that a process that ends while the loop runs prints nothing.
const hangUpShell = `for p in tr grep; do command -v $p >/dev/null 2>&1 || ` +
	`{ echo "this image has no $p, so the hangup of an older helper could not be sent" >&2; exit 1; }; done; ` +
	`found=0; for d in /proc/[0-9]*; do [ -d "$d" ] || continue; found=1; ` +
	`tr '\0' '\n' 2>/dev/null < "$d/environ" | grep -qxF "$BOXFORK_HANGUP" && kill -HUP "${d#/proc/}" 2>/dev/null; ` +
	`done; [ "$found" = 1 ] || ` +
	`{ echo "this sandbox lists no processes, so the hangup of an older helper could not be sent" >&2; exit 1; }; exit 0`

// hangUpEnv names the variable that carries the mark to the line of shell.
// It is not SessionEnv: a process of that line must not match itself.
const hangUpEnv = "BOXFORK_HANGUP"

// hangUpWait bounds the hangup. It is a command of the daemon's own, and
// nobody waits for its answer.
const hangUpWait = 30 * time.Second

// errHangUpPaused is what a hangup for a paused sandbox gives. No command
// runs in a paused sandbox, so the hangup is not done; the daemon records it
// and the resume of the sandbox sends it. The caller tells it from the other
// failures to know that another attempt is to come.
var errHangUpPaused = errors.New("the sandbox is paused, so what the terminal session left is not ended yet; the daemon ends it when the sandbox resumes")

// shellArgv starts the sandbox's own shell. Which shells an image has is not
// known to the daemon, and asking the sandbox first would cost a second exec
// for every session, so the sandbox answers the question itself: /bin/sh is
// in every image this runs on, and it hands the terminal to bash where the
// image has bash.
var shellArgv = []string{"/bin/sh", "-c", "if [ -x /bin/bash ]; then exec /bin/bash; fi; exec /bin/sh"}

// ShellRequest describes a session to open.
type ShellRequest struct {
	// Argv is the program to run. Empty starts the sandbox's own shell.
	Argv []string
	// Env are environment variables for the program, on top of the
	// sandbox's own.
	Env map[string]string
	// Cwd is the directory to start in; empty is the image's.
	Cwd string
	// Terminal gives the program a terminal. Without one the two outputs
	// of the program stay apart, a key is not turned into a signal, and the
	// end of the input is an end of file and not a character.
	Terminal bool
	// Cols and Rows are the size of the terminal in characters, for a
	// session with one. Zero takes DefaultCols and DefaultRows.
	Cols, Rows uint16
}

// Shell is an open session in a sandbox.
type Shell struct {
	m  *Manager
	id string
	// container is the container the session runs in. A sandbox that is
	// there under another container was reset under the session.
	container string
	stream    *engine.ExecStream
	// mark is the value of SessionEnv for this session: what HangUp looks
	// for in the sandbox.
	mark string

	closeOnce sync.Once
	closeErr  error
}

// Shell opens a session in a sandbox and starts a program in it. The caller
// reads what the program writes, writes what the person types, and must
// Close the session when it is done with it.
//
// With a terminal the program draws on one, and the keys that end or stop a
// program work. Without one the program reads a stream, which is what a
// client whose own input is a pipe or a file gives it.
func (m *Manager) Shell(ctx context.Context, id string, req ShellRequest) (*Shell, error) {
	// Before the sandbox is touched: an engine that holds no session at all
	// must not wake a suspended sandbox, and start its files again, only to
	// refuse.
	if err := m.sessionsOpen(); err != nil {
		return nil, err
	}
	if err := checkEnv(req.Env); err != nil {
		return nil, err
	}
	if _, ok := req.Env[SessionEnv]; ok {
		// A client that chose it could hide a session from the hangup, or
		// end the session of somebody else.
		return nil, invalid("%s is set by boxfork and names the terminal session", SessionEnv)
	}
	argv := req.Argv
	if len(argv) == 0 {
		argv = shellArgv
	}
	cols, rows := req.Cols, req.Rows
	if cols == 0 {
		cols = DefaultCols
	}
	if rows == 0 {
		rows = DefaultRows
	}
	// The name of this session, which HangUp looks for later.
	mark := randID("term_")
	env := make([]string, 0, len(req.Env)+2)
	env = append(env, SessionEnv+"="+mark)
	// A program on a terminal draws with the sequences of a terminal type,
	// and without TERM it draws none at all.
	if _, ok := req.Env["TERM"]; !ok && req.Terminal {
		env = append(env, "TERM=xterm-256color")
	}
	for k, v := range req.Env {
		env = append(env, k+"="+v)
	}

	spec := engine.ExecSpec{Argv: argv, Env: env, WorkingDir: req.Cwd}
	sh, err := m.openSession(ctx, id, mark, func(ctx context.Context, containerID string) (*engine.ExecStream, error) {
		if req.Terminal {
			return m.cfg.Engine.ExecTTY(ctx, containerID, spec, cols, rows)
		}
		return m.cfg.Engine.ExecPipes(ctx, containerID, spec)
	})
	if err != nil {
		return nil, err
	}
	m.cfg.Log.Info("a session was opened in a sandbox", "id", id, "terminal", req.Terminal, "cols", cols, "rows", rows)
	return sh, nil
}

// sessionsOpen says whether the daemon opens a session at all. The caller
// asks before it touches the sandbox: a daemon that stops ends the sessions
// it has, and a suspended sandbox must not be woken, and its files started
// again, only to be refused.
func (m *Manager) sessionsOpen() error {
	m.mu.Lock()
	stopping := m.stopping
	m.mu.Unlock()
	if stopping {
		return ErrStopping
	}
	if no, ok := m.cfg.Engine.(engine.NoSessions); ok {
		if why := no.NoSessions(); why != "" {
			return fmt.Errorf("%w: %s", engine.ErrUnsupported, why)
		}
	}
	return nil
}

// openSession starts the one process of a session in a sandbox and makes
// the session of it: the lease that holds the sandbox, and the record that
// the stop of the daemon reads.
//
// start gets the container to run in. The process it starts must carry mark
// in SessionEnv, so that one hangup ends what the session left and nothing
// else. The caller asked sessionsOpen first.
//
// A terminal session and a port bridge are the two kinds of session. They
// differ in the process that start begins; every rule below holds for both.
func (m *Manager) openSession(ctx context.Context, id, mark string,
	start func(ctx context.Context, containerID string) (*engine.ExecStream, error)) (*Shell, error) {
	l, err := m.use(ctx, id)
	if err != nil {
		return nil, err
	}
	stream, err := start(ctx, l.containerID)
	if err != nil {
		l.done()
		if errors.Is(err, engine.ErrSessionStarted) {
			// The program of the session runs in the sandbox and the engine
			// handed back no stream for it, so nobody can reach it. It is
			// ended here: it would otherwise keep the sandbox from being
			// suspended until the sandbox timed out.
			hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hangUpWait)
			herr := m.HangUp(hctx, id, SessionEnv+"="+mark)
			cancel()
			if herr != nil {
				m.cfg.Log.Warn("a session that could not be opened left a program running", "sandbox", id, "error", herr)
			}
		}
		return nil, m.leaseErr(l, err)
	}
	// From here the session is use of the sandbox: the lease ends when the
	// stream is closed.
	l.attach(stream)
	sh := &Shell{m: m, id: id, container: l.containerID, stream: stream, mark: mark}
	m.mu.Lock()
	if m.stopping {
		// The daemon stopped while the engine started this program, so
		// EndSessions took its list without this session in it and nothing
		// would ever end it. The check of sessionsOpen cannot see this one:
		// the stop came after it. The registration below and the list of
		// EndSessions take the same lock, so a session is either refused
		// here or known there.
		m.mu.Unlock()
		sh.Close()
		hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hangUpWait)
		herr := sh.HangUp(hctx)
		cancel()
		if herr != nil {
			m.cfg.Log.Warn("a session that opened while the daemon stopped left a program running", "sandbox", id, "error", herr)
		}
		return nil, ErrStopping
	}
	if m.shells == nil {
		m.shells = map[*Shell]struct{}{}
	}
	m.shells[sh] = struct{}{}
	m.mu.Unlock()
	return sh, nil
}

// EndSessions ends each session the daemon has open: it closes the session
// and sends the hangup. A daemon that stops calls it, and the daemon opens
// no session from then on.
//
// The connection of a session is the client's connection with this daemon,
// and it goes when the daemon does. The engine keeps the terminal of the
// exec open all the same, so nothing in the sandbox would see a hangup, and
// a process of the session would keep its sandbox from being suspended
// until the sandbox timed out.
//
// A client that is connected sees the session cut short, with no exit
// status: the program did not end by itself, the daemon ended it.
func (m *Manager) EndSessions(ctx context.Context) {
	m.mu.Lock()
	m.stopping = true
	open := make([]*Shell, 0, len(m.shells))
	for sh := range m.shells {
		open = append(open, sh)
	}
	m.mu.Unlock()
	if len(open) == 0 {
		return
	}
	m.cfg.Log.Info("ending the terminal sessions that are open", "sessions", len(open))
	var wg sync.WaitGroup
	for _, sh := range open {
		wg.Add(1)
		go func(sh *Shell) {
			defer wg.Done()
			sh.Close()
			if err := sh.HangUp(ctx); err != nil {
				m.cfg.Log.Warn("what a terminal session left running could not be ended", "sandbox", sh.id, "error", err)
			}
		}(sh)
	}
	wg.Wait()
}

// HangUp ends what the session left running in the sandbox. The caller calls
// it when the session ended and the program did not: the person went away.
//
// It is best effort. A program that ignores the hangup stays, as it stays on
// a real terminal that is closed, and the timeout of the sandbox is what
// ends it then.
func (s *Shell) HangUp(ctx context.Context) error {
	return s.m.HangUp(ctx, s.id, SessionEnv+"="+s.mark)
}

// HangUp ends the processes that carry mark in a sandbox. mark names one
// session, such as "BOXFORK_SESSION=term_abc".
//
// It is best effort for a program that ignores the hangup, as it is on a
// real terminal that is closed, and the timeout of the sandbox is what ends
// it then. It is not best effort about the sending: a hangup that could not
// be sent is an error, never an answer that it was done.
func (m *Manager) HangUp(ctx context.Context, id, mark string) error {
	containerID, err := m.hangUpTarget(ctx, id, mark)
	if containerID == "" {
		return err
	}
	// The helper does the work; it needs nothing of the image.
	hctx, cancel := context.WithTimeout(ctx, hangUpWait)
	defer cancel()
	line, err := m.askAs(hctx, containerID, "", hangUpWait, "hangup", mark)
	if err != nil {
		if hctx.Err() != nil || errors.Is(err, errAskTimedOut) {
			// The helper did not answer in time, or the caller gave up.
			// That says nothing about which build the sandbox has. The two
			// bounds of this call are the same length, so the answer says
			// which of them ended the wait, and not the deadline.
			return fmt.Errorf("the sandbox could not end what the terminal session left: %w", err)
		}
		// No answer line at all. A helper that knows the command answers
		// one, OK or ERR; a helper of an earlier build writes its usage to
		// the error output and answers nothing. So the answer of the
		// protocol says which build this sandbox has, and the words of the
		// message are not read. A line of shell is what the daemon of that
		// build used, and it is still what this sandbox understands.
		return m.hangUpWithShell(ctx, id, mark)
	}
	if word, detail, _ := strings.Cut(line, " "); word != guest.HangUpOK {
		return fmt.Errorf("the sandbox could not end what the terminal session left: %s", detail)
	}
	return nil
}

// addHangUp records a hangup to send once the sandbox can take one.
//
// The caller holds the manager's lock.
func (rec *record) addHangUp(mark string) {
	if slices.Contains(rec.hangUps, mark) {
		return
	}
	rec.hangUps = append(rec.hangUps, mark)
}

// takeHangUps gives the hangups a sandbox still waits for, and forgets
// them. A hangup that then fails is recorded again.
//
// The caller holds the manager's lock.
func (rec *record) takeHangUps() []string {
	marks := rec.hangUps
	rec.hangUps = nil
	return marks
}

// sendPendingHangUps ends what the sessions of a sandbox left running, for
// each hangup that waited for the sandbox to be able to take one. A resume
// calls it: no command runs in a paused sandbox.
func (m *Manager) sendPendingHangUps(ctx context.Context, id string) {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	marks := rec.takeHangUps()
	m.mu.Unlock()
	for _, mark := range marks {
		err := m.HangUp(ctx, id, mark)
		switch {
		case err == nil:
		case errors.Is(err, errHangUpPaused):
			// The sandbox is paused again. HangUp recorded the mark itself,
			// and the next resume sends it.
			m.cfg.Log.Info("a hangup of a terminal session waits for the next resume of the sandbox", "sandbox", id)
		default:
			m.cfg.Log.Warn("what a terminal session left running could not be ended", "sandbox", id, "error", err)
			// Not done, so it is not forgotten. Only a resume sends it, and
			// a sandbox that runs is not resumed, so a later pause and
			// resume of this sandbox is the one thing that tries again.
			m.mu.Lock()
			if cur, ok := m.boxes[id]; ok {
				cur.addHangUp(mark)
			}
			m.mu.Unlock()
		}
	}
}

// hangUpTarget gives the container to send a hangup to. An empty container
// and no error means that there is nothing left to end.
func (m *Manager) hangUpTarget(ctx context.Context, id, mark string) (string, error) {
	for {
		m.mu.Lock()
		rec, ok := m.boxes[id]
		switch {
		case !ok || rec.hidden():
			// The sandbox is gone, and what the session ran went with it.
			m.mu.Unlock()
			return "", nil
		case rec.resetDone != nil:
			// A reset that works gives the sandbox another container, and
			// the processes of the session go with the container they ran
			// in. A reset that fails leaves them where they are. So this
			// waits for the reset and looks again, as a command does.
			wait := rec.resetDone
			m.mu.Unlock()
			select {
			case <-wait:
			case <-ctx.Done():
				return "", fmt.Errorf("what the terminal session left is not ended: %w", ctx.Err())
			}
		case rec.State == StateSuspended || rec.ContainerID == "":
			// A suspended sandbox has no container, so the processes of the
			// session went with the one it had.
			m.mu.Unlock()
			return "", nil
		case rec.State == StatePaused:
			// Every process of a paused sandbox is frozen and no command
			// runs in it. So the hangup waits for the resume, and it is not
			// done.
			rec.addHangUp(mark)
			m.mu.Unlock()
			return "", errHangUpPaused
		default:
			containerID := rec.ContainerID
			m.mu.Unlock()
			return containerID, nil
		}
	}
}

// hangUpWithShell sends the hangup to a sandbox whose helper does not have
// the command.
func (m *Manager) hangUpWithShell(ctx context.Context, id, mark string) error {
	spec := guest.RunSpec{
		Cmd:       hangUpShell,
		Env:       map[string]string{hangUpEnv: mark},
		TimeoutMS: hangUpWait.Milliseconds(),
	}
	res, err := m.Run(ctx, id, spec, nil, 4<<10)
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrReset):
		// The sandbox is gone or in another container, and what the session
		// ran went with it.
		return nil
	case errors.Is(err, ErrPaused):
		// The sandbox was paused between the two attempts of this hangup,
		// so neither could run. It waits for the resume, as it does for a
		// sandbox that was paused before the first attempt.
		m.mu.Lock()
		if rec, ok := m.boxes[id]; ok && !rec.hidden() {
			rec.addHangUp(mark)
		}
		m.mu.Unlock()
		return errHangUpPaused
	case err != nil:
		return fmt.Errorf("the sandbox could not end what the terminal session left: %w", err)
	case res.ExitCode != 0:
		return fmt.Errorf("the sandbox could not end what the terminal session left: %s", res.Stderr)
	}
	return nil
}

// Next reads the next piece of what the program wrote into p, and says
// whether the program wrote it to its error output. A session with a
// terminal has one output, because a terminal joins the two of a program;
// one without a terminal keeps them apart and gives the pieces in the
// order the program wrote them.
//
// It is one stream with one reader, so no part of the output can hold the
// rest of it up, and a session that is closed frees the reader. It ends
// when the program ends or the session is closed.
func (s *Shell) Next(p []byte) (n int, stderr bool, err error) {
	if s.stream.Next == nil {
		n, err = s.stream.Stdout.Read(p)
		return n, false, err
	}
	return s.stream.Next(p)
}

// EndInput says that the program gets no more input, so that one that reads
// its input sees an end of file.
//
// A session with a terminal has no second stream to close: the end of an
// input is a character there. So this writes that character, once, as a
// person presses it. A program on a terminal need not take it as the end,
// as with "ssh -tt", and it is not sent again: a character that arrives
// after the session ended is a reset of the connection.
func (s *Shell) EndInput() error {
	if s.stream.EndInput == nil {
		_, err := s.Write([]byte{eof})
		return err
	}
	return s.stream.EndInput()
}

// eof is the end-of-file character, Ctrl-D, which a terminal reads as the
// end of an input.
const eof = 0x04

// Write sends what the person typed to the terminal. The bytes of a key that
// ends a program, such as Ctrl-C, are among them: the terminal in the
// sandbox turns them into the signal.
func (s *Shell) Write(p []byte) (int, error) { return s.stream.Stdin.Write(p) }

// Resize tells the terminal its new size in characters. The program in the
// sandbox gets SIGWINCH.
func (s *Shell) Resize(ctx context.Context, cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return invalid("the size of a terminal is more than zero columns and rows")
	}
	if s.stream.Resize == nil {
		return invalid("this engine cannot change the size of a terminal")
	}
	return s.stream.Resize(ctx, cols, rows)
}

// Ended says whether the sandbox is what ended the session, and gives the
// reason where it is. rerr is the error that ended the reading of the
// terminal.
//
// It is ErrReset for a sandbox that is in another container now, and
// ErrNotFound for one that is gone: a kill, or the timeout of the sandbox.
// It is ErrStopping when the daemon ended the session itself. None of the
// three has an exit status of the program to give, so the caller must not
// ask the engine for one: the exec went with its container, or the hangup
// of the daemon is what ended the program, and a status the engine still
// answers with is the status of that and not of the program.
//
// Nil means the program on the terminal is what ended, and then it has an
// exit status of its own.
func (s *Shell) Ended(rerr error) error {
	if errors.Is(rerr, ErrReset) {
		return ErrReset
	}
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	rec, ok := s.m.boxes[s.id]
	switch {
	case s.m.stopping:
		// The daemon ended this session, and the hangup is what ended its
		// program. A status of that is the status of the hangup, not the
		// status the program chose.
		return ErrStopping
	case !ok || rec.hidden():
		return ErrNotFound
	case rec.ContainerID != s.container:
		// The sandbox is there under another container: a reset that the
		// read did not see.
		return ErrReset
	}
	return nil
}

// Wait returns the exit code of the program on the terminal. The caller
// calls it once the terminal has ended, because the stream of a terminal
// carries no exit status of its own.
func (s *Shell) Wait(ctx context.Context) (int, error) {
	if s.stream.Wait == nil {
		return 0, invalid("this engine keeps no exit status for a terminal")
	}
	return s.stream.Wait(ctx)
}

// Close ends the daemon's end of the session, and with it the lease on the
// sandbox. The program in the sandbox does not end with it: the engine
// keeps the terminal of the exec open, so nothing in the sandbox sees that
// the terminal is gone. HangUp is what ends the program.
func (s *Shell) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.stream.Close()
		s.m.mu.Lock()
		delete(s.m.shells, s)
		s.m.mu.Unlock()
	})
	return s.closeErr
}

var _ io.WriteCloser = (*Shell)(nil)

package sandbox

import (
	"context"
	"io"
	"sync"

	"boxfork/internal/engine"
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

// shellArgv starts the sandbox's own shell. Which shells an image has is not
// known to the daemon, and asking the sandbox first would cost a second exec
// for every session, so the sandbox answers the question itself: /bin/sh is
// in every image this runs on, and it hands the terminal to bash where the
// image has bash.
var shellArgv = []string{"/bin/sh", "-c", "if [ -x /bin/bash ]; then exec /bin/bash; fi; exec /bin/sh"}

// ShellRequest describes a terminal session to open.
type ShellRequest struct {
	// Argv is the program to run on the terminal. Empty starts the
	// sandbox's own shell.
	Argv []string
	// Env are environment variables for the program, on top of the
	// sandbox's own.
	Env map[string]string
	// Cwd is the directory to start in; empty is the image's.
	Cwd string
	// Cols and Rows are the size of the terminal in characters. Zero takes
	// DefaultCols and DefaultRows.
	Cols, Rows uint16
}

// Shell is an open terminal in a sandbox.
type Shell struct {
	stream *engine.ExecStream

	closeOnce sync.Once
	closeErr  error
}

// Shell opens a terminal in a sandbox and starts a program on it. The caller
// reads what the terminal shows, writes what the person types, and must
// Close the session when it is done with it.
func (m *Manager) Shell(ctx context.Context, id string, req ShellRequest) (*Shell, error) {
	if err := checkEnv(req.Env); err != nil {
		return nil, err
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
	// A program on a terminal draws with the sequences of a terminal type,
	// and without TERM it draws none at all.
	env := make([]string, 0, len(req.Env)+1)
	if _, ok := req.Env["TERM"]; !ok {
		env = append(env, "TERM=xterm-256color")
	}
	for k, v := range req.Env {
		env = append(env, k+"="+v)
	}

	l, err := m.use(ctx, id)
	if err != nil {
		return nil, err
	}
	spec := engine.ExecSpec{Argv: argv, Env: env, WorkingDir: req.Cwd}
	stream, err := m.cfg.Engine.ExecTTY(ctx, l.containerID, spec, cols, rows)
	if err != nil {
		l.done()
		return nil, m.leaseErr(l, err)
	}
	// From here the session is use of the sandbox: the lease ends when the
	// stream is closed.
	l.attach(stream)
	m.cfg.Log.Info("a terminal was opened in a sandbox", "id", id, "cols", cols, "rows", rows)
	return &Shell{stream: stream}, nil
}

// Read gives what the terminal shows. It ends when the program ends or the
// session is closed.
func (s *Shell) Read(p []byte) (int, error) { return s.stream.Stdout.Read(p) }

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

// Wait returns the exit code of the program on the terminal. The caller
// calls it once the terminal has ended, because the stream of a terminal
// carries no exit status of its own.
func (s *Shell) Wait(ctx context.Context) (int, error) {
	if s.stream.Wait == nil {
		return 0, invalid("this engine keeps no exit status for a terminal")
	}
	return s.stream.Wait(ctx)
}

// Close ends the session. The program on the terminal ends with it, as a
// program ends when the terminal it runs on goes.
func (s *Shell) Close() error {
	s.closeOnce.Do(func() { s.closeErr = s.stream.Close() })
	return s.closeErr
}

var _ io.ReadWriteCloser = (*Shell)(nil)

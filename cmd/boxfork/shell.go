package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"boxfork/internal/client"
)

// boxfork shell opens a terminal in a sandbox and puts this program between
// that terminal and the person's own. It carries bytes both ways, nothing
// more: the keys that end or stop a program are bytes too, and the terminal
// in the sandbox is what turns them into signals.
//
// Two ways of running it, as "ssh" has with and without -t. Which one it
// is follows this program's own input, and --tty or --no-tty says it
// outright:
//
//   - A terminal in the sandbox, for a person at a terminal. This program's
//     terminal goes into raw mode, its size goes to the sandbox at the
//     start and at each change, and the old settings go back on every way
//     out: the end of the program, an error, a lost connection, a closed
//     output, and each signal that can be caught. The terminal in the
//     sandbox joins the two outputs of the program, and the keys that end
//     or stop a program reach it as the signals they are.
//   - No terminal, for input that is a pipe or a file. Every byte goes to
//     the sandbox as it is, and the end of this program's input is the end
//     of the program's input: it reads an end of file and ends by itself.
//     The two outputs stay apart, and each goes to the matching output of
//     this program. At a keyboard, which --no-tty asks for, the terminal of
//     the person stays as it is: it echoes, Enter sends a newline, Ctrl-D
//     ends the input and Ctrl-C ends this program.
//
// Either way the status of boxfork is the status of the program in the
// sandbox.
//
// boxfork run opens its sessions the same way, through session below: the
// program of a run is a program a person talks to, so every rule above is a
// rule of a run as well.

func runShell(ctx context.Context, c *client.Client, args []string, _ bool) error {
	if err := need(args, 1, "a sandbox id"); err != nil {
		return err
	}
	opts := client.ShellOptions{Argv: args[1:], Cwd: opt.cwd, Env: opt.env.vars}
	own, err := askedTerminal(&opts)
	if err != nil {
		return err
	}
	return session(ctx, c, args[0], opts, attach{
		in:   os.Stdin,
		raw:  own && *opts.TTY,
		cols: opt.cols, rows: opt.rows,
	})
}

// askedTerminal fills in the kind of session that this program asks for and
// the size of its terminal, and reports whether this program's own input is
// a terminal.
//
// Whether this program's own input is a terminal says which kind of session
// to ask for, and where the size comes from. The program in the sandbox gets
// a terminal exactly then, unless --tty or --no-tty says otherwise.
func askedTerminal(opts *client.ShellOptions) (own bool, err error) {
	own = isTerminal(os.Stdin)
	tty := own
	switch {
	case opt.tty && opt.noTTY:
		return own, errors.New("--tty and --no-tty are two answers to one question; give one of them")
	case opt.tty:
		tty = true
	case opt.noTTY:
		tty = false
	}
	if !tty && (opt.cols != 0 || opt.rows != 0) {
		return own, errors.New("--cols and --rows are the size of a terminal, and this session has none; leave them out, or add --tty")
	}
	opts.TTY, opts.Cols, opts.Rows = &tty, opt.cols, opt.rows
	if tty && own {
		// Each size the flags did not give comes from this terminal. A size
		// this terminal cannot give stays zero, and the daemon then uses
		// the usual size of a terminal.
		cols, rows, err := termSize(os.Stdin)
		if err == nil && opts.Cols == 0 {
			opts.Cols = int(cols)
		}
		if err == nil && opts.Rows == 0 {
			opts.Rows = int(rows)
		}
	}
	return own, nil
}

// notOpened is a session that the daemon never opened. The program of it
// did not start, whatever the reason for the refusal was.
type notOpened struct{ err error }

func (n notOpened) Error() string { return n.err.Error() }
func (n notOpened) Unwrap() error { return n.err }

// attach says how this program joins a session.
type attach struct {
	// in is what the person types. Nil types nothing and says at once that
	// nothing more will be typed, which is what a step of boxfork run that
	// the person does not talk to asks for: the program of such a step reads
	// an end of file and never waits for a key.
	in *os.File
	// raw puts in into raw mode for as long as the session lasts, and sends
	// each change of its size. It holds only where in is a terminal and the
	// session has one of its own.
	raw bool
	// report says that a signal must not end this program while the session
	// runs: the caller has the last word. boxfork run asks for it, because
	// the person must learn where the sandbox of the run is.
	report bool
	// cols and rows are sizes that a flag gave. A change of this terminal
	// does not send a value in their place.
	cols, rows int
}

// session opens a session in a sandbox, carries bytes between the program in
// it and this program, and gives the status of that program: nil for zero,
// exitError for any other code. An error of a different kind is a session
// that ended before the program did, or one that could not be opened.
func session(ctx context.Context, c *client.Client, id string, opts client.ShellOptions, at attach) error {
	sh, err := c.Shell(ctx, id, opts)
	if err != nil {
		// The daemon refused the session, so the program of it never
		// started. boxfork run tells the two apart: a program that never
		// started left nothing in the sandbox, and a session that ended
		// without a status left the work of the program in it.
		return notOpened{err}
	}
	defer sh.Close()
	// A signal, or anything else that ends the wait, closes the session, so
	// the copy below ends and the terminal is put back.
	stop := context.AfterFunc(ctx, func() { sh.Close() })
	defer stop()

	// This program's own terminal goes into raw mode exactly when the
	// program in the sandbox has a terminal of its own: that terminal does
	// the echo, the line editing and the signals, and this program is only
	// a pipe between the two. With --no-tty at a keyboard the line
	// discipline stays, as "ssh -T" leaves it: it echoes, Enter sends a
	// newline, Ctrl-D ends the input and Ctrl-C ends this program, which
	// ends the session.
	if at.raw {
		restore, err := makeRaw(at.in)
		if err != nil {
			return err
		}
		// On every way out: the end of the program, a signal, a lost
		// connection, or an error of this program's own.
		defer restore()
		stopSignals := onDeath(restore, at.report)
		defer stopSignals()
		// A size that a flag gave is the size of the session, and a change
		// of this terminal does not take it away. With both given there is
		// nothing left to follow.
		if at.cols == 0 || at.rows == 0 {
			stopResize := onResize(func() {
				cols, rows, err := termSize(at.in)
				if err != nil {
					return
				}
				if at.cols != 0 {
					cols = uint16(at.cols)
				}
				if at.rows != 0 {
					rows = uint16(at.rows)
				}
				sh.Resize(cols, rows)
			})
			defer stopResize()
		}
	} else {
		// No terminal to put back, and a second signal must end this
		// program at once here as well.
		stopSignals := onStop()
		defer stopSignals()
	}

	// What the person types. It is left to run: a read of a terminal waits
	// for a key that may never come, and the session is what ends the wait.
	go func() {
		if at.in != nil {
			io.Copy(sh, at.in)
		}
		// This program's input ended, and nothing more will be typed. A
		// session without a terminal gives the program a real end of file;
		// in one with a terminal the daemon turns this into the character
		// that a terminal reads as the end of an input. A terminal in raw
		// mode has no end of its own, so this is for input that is a pipe
		// or a file.
		sh.EndInput()
	}()

	// What the program wrote, in the order it wrote it. One stream carries
	// both outputs, and each piece says which one it came from, so the last
	// words of a program are out before this program says anything of its
	// own.
	//
	// The writing is this program's own work, and a write that fails is the
	// end of it: there is nowhere left to put what the program writes. It
	// must not wait for anything then, so that the terminal goes back at
	// once. "boxfork shell sbx | head -1" is that way out.
	var writeErr, readErr error
	for {
		p, stderr, err := sh.Next()
		if len(p) > 0 {
			to := os.Stdout
			if stderr {
				to = os.Stderr
			}
			if _, err := to.Write(p); err != nil {
				writeErr = err
				break
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}
	if code, ok := sh.ExitCode(); ok {
		if code != 0 {
			return exitError(code)
		}
		return nil
	}
	if at.raw {
		// The program left the cursor where it pleased, and the line below
		// belongs at the start of a line.
		fmt.Fprint(os.Stderr, "\r\n")
	}
	// No exit code: the daemon never said how the program ended. main prints
	// the error with the name of the program in front of it.
	if ctx.Err() != nil {
		// This program is what ended, and it closed the session on its way.
		// The sandbox is not what went, so the message must not say it was.
		return errors.New("this program was asked to stop, so the session is closed; the daemon ends the program of the session in the sandbox")
	}
	if writeErr != nil {
		return fmt.Errorf("what the program wrote could not be given to the output of this program: %w", writeErr)
	}
	return readErr
}

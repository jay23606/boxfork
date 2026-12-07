package main

import (
	"context"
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
// Two ways of running it:
//
//   - This program's input is a terminal. The terminal goes into raw mode,
//     its size goes to the sandbox at the start and at each change, and the
//     old settings go back on every way out.
//   - This program's input is a pipe or a file. Nothing is done to any
//     terminal. Every byte goes to the sandbox, and the end of the input
//     says that nothing more will be typed.
//
// Either way the status of boxfork is the status of the program in the
// sandbox.

func runShell(ctx context.Context, c *client.Client, args []string, _ bool) error {
	if err := need(args, 1, "a sandbox id"); err != nil {
		return err
	}
	id := args[0]
	opts := client.ShellOptions{Cmd: args[1:], Cwd: opt.cwd, Env: opt.env, Cols: opt.cols, Rows: opt.rows}
	tty := isTerminal(os.Stdin)
	if tty && opts.Cols == 0 && opts.Rows == 0 {
		cols, rows, err := termSize(os.Stdin)
		if err != nil {
			return fmt.Errorf("the size of this terminal could not be read: %w", err)
		}
		opts.Cols, opts.Rows = int(cols), int(rows)
	}

	sh, err := c.Shell(ctx, id, opts)
	if err != nil {
		return err
	}
	defer sh.Close()
	// A signal, or anything else that ends the wait, closes the session, so
	// the copy below ends and the terminal is put back.
	stop := context.AfterFunc(ctx, func() { sh.Close() })
	defer stop()

	if tty {
		restore, err := makeRaw(os.Stdin)
		if err != nil {
			return err
		}
		// On every way out: the end of the program, a signal, a lost
		// connection, or an error of this program's own.
		defer restore()
		stopResize := onResize(func() {
			if cols, rows, err := termSize(os.Stdin); err == nil {
				sh.Resize(cols, rows)
			}
		})
		defer stopResize()
	}

	// What the person types. It is left to run: a read of a terminal waits
	// for a key that may never come, and the session is what ends the wait.
	go func() {
		io.Copy(sh, os.Stdin)
		if !tty {
			// A terminal has no second stream to close, so the end of a pipe
			// is sent as the end-of-file character. A shell then ends.
			sh.EndInput()
		}
	}()

	// What the terminal shows, until the program ends or the session does.
	_, copyErr := io.Copy(os.Stdout, sh)
	if tty {
		// The program left the terminal as it pleased, and the line this
		// program may print next belongs at the start of a line.
		fmt.Fprint(os.Stdout, "\r\n")
	}
	if code, ok := sh.ExitCode(); ok {
		if code != 0 {
			return exitError(code)
		}
		return nil
	}
	// No exit code: the daemon never said how the program ended. main prints
	// the error with the name of the program in front of it.
	if copyErr == nil {
		return client.ErrShellCutShort
	}
	return copyErr
}

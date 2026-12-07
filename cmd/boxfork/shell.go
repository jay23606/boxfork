package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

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
//     old settings go back on every way out: the end of the program, an
//     error, a lost connection, a closed output, and each signal that can
//     be caught.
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
	opts := client.ShellOptions{Argv: args[1:], Cwd: opt.cwd, Env: opt.env, Cols: opt.cols, Rows: opt.rows}
	tty := isTerminal(os.Stdin)
	if tty {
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
		stopSignals := onDeath(restore)
		defer stopSignals()
		stopResize := onResize(func() {
			if cols, rows, err := termSize(os.Stdin); err == nil {
				sh.Resize(cols, rows)
			}
		})
		defer stopResize()
	}

	// What the person types. It is left to run: a read of a terminal waits
	// for a key that may never come, and the session is what ends the wait.
	ended := make(chan struct{})
	go func() {
		io.Copy(sh, os.Stdin)
		if !tty {
			endInput(sh, ended)
		}
	}()

	// What the terminal shows, until the program ends or the session does.
	_, copyErr := io.Copy(os.Stdout, sh)
	close(ended)
	if code, ok := sh.ExitCode(); ok {
		if code != 0 {
			return exitError(code)
		}
		return nil
	}
	if tty {
		// The program left the cursor where it pleased, and the line below
		// belongs at the start of a line.
		fmt.Fprint(os.Stderr, "\r\n")
	}
	// No exit code: the daemon never said how the program ended. main prints
	// the error with the name of the program in front of it.
	if copyErr == nil {
		return client.ErrShellCutShort
	}
	return copyErr
}

// How often, and how many times, the end of the input is sent again. Five
// seconds is enough for a shell to start on each machine this ran on.
const (
	endInputEvery = 500 * time.Millisecond
	endInputTries = 10
)

// endInput says that nothing more will be typed, and says it again while the
// program runs.
//
// A terminal has no second stream to close, so the end of a pipe goes as the
// end-of-file character: a shell that waits for input then ends. A shell
// that is still starting misses that character. Its terminal is in its line
// mode, where the character is the end of a read and not a byte, and the
// shell turns that mode off before it reads. So it is sent again, until the
// session ends or the tries run out. The extra characters reach only a
// program that asks for more input, which has already been told there is
// none.
func endInput(sh *client.Shell, ended <-chan struct{}) {
	for i := 0; i < endInputTries; i++ {
		if sh.EndInput() != nil {
			return
		}
		select {
		case <-ended:
			return
		case <-time.After(endInputEvery):
		}
	}
}

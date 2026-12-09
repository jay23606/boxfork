//go:build linux || darwin

package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// settings reads the settings of a terminal.
func settings(t *testing.T, f *os.File) syscall.Termios {
	t.Helper()
	var got syscall.Termios
	if err := ioctl(f.Fd(), ioctlGetTermios, unsafe.Pointer(&got)); err != nil {
		t.Fatalf("reading the settings of the terminal: %v", err)
	}
	return got
}

// awaitRaw waits until a terminal is in raw mode: no echo and no line
// editing. The settings are made by another process, so the test waits for
// them as it waits for any work of another process.
func awaitRaw(t *testing.T, f *os.File) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if got := settings(t, f); got.Lflag&syscall.ECHO == 0 && got.Lflag&syscall.ICANON == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("boxfork shell did not put its terminal in raw mode")
}

// startOnPTY starts boxfork shell with a pseudo-terminal for its input, and
// gives the controlling end of that terminal, the file the settings are read
// from, and the command.
func startOnPTY(t *testing.T, c *cli, id string, stdout *os.File, args ...string) (*os.File, *os.File, *exec.Cmd) {
	t.Helper()
	master, name := openPTY(t)
	slave, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening %s: %v", name, err)
	}
	t.Cleanup(func() { slave.Close() })
	cmd := exec.Command(os.Args[0], append(append([]string{"shell"}, args...), id)...)
	cmd.Env = c.env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, stdout, stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	return master, slave, cmd
}

// resizePTY gives a pseudo-terminal a new size and tells the program that
// reads it, as the kernel tells the foreground process group of a terminal
// that changed size.
func resizePTY(t *testing.T, f *os.File, cmd *exec.Cmd, cols, rows uint16) {
	t.Helper()
	ws := struct{ rows, cols, xpixel, ypixel uint16 }{rows: rows, cols: cols}
	if err := ioctl(f.Fd(), syscall.TIOCSWINSZ, unsafe.Pointer(&ws)); err != nil {
		t.Fatalf("setting the size of the pseudo-terminal: %v", err)
	}
	if err := cmd.Process.Signal(syscall.SIGWINCH); err != nil {
		t.Fatalf("telling the program that its terminal changed size: %v", err)
	}
}

// awaitWritten reads from a file until what it has read holds want times
// times, with a deadline, and gives everything it read.
func awaitWritten(t *testing.T, f *os.File, want string, times int, whose string) string {
	t.Helper()
	type piece struct {
		p   []byte
		err error
	}
	got := make(chan piece)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			p := make([]byte, 4096)
			n, err := f.Read(p)
			select {
			case got <- piece{p[:n], err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var seen []byte
	for strings.Count(string(seen), want) < times {
		select {
		case g := <-got:
			seen = append(seen, g.p...)
			if g.err != nil {
				t.Fatalf("%s ended before it held %q %d times; it held %q: %v", whose, want, times, seen, g.err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s did not hold %q %d times in 20s; it held %q", whose, want, times, seen)
		}
	}
	return string(seen)
}

// awaitEnd waits for boxfork shell to end and gives the error that ended
// it. A command that does not end must fail the test that waits for it,
// with the name of that test, and not time the whole package out.
func awaitEnd(t *testing.T, cmd *exec.Cmd, what string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: boxfork shell still runs 20s later", what)
		return nil
	}
}

// defaultSignals makes this process catch the named signals, so that a
// child it starts has the default action for each of them.
//
// A process that was started with a signal ignored passes that on to every
// child, and "nohup go test" is such a process. The client under test does
// not catch a signal it was started to ignore, as nohup asks, so a test
// that sends it one must say that the signal is not ignored. A signal that
// this process catches is set to its default action in a child, which is
// what exec does with every signal that the parent catches.
func defaultSignals(t *testing.T, sigs ...os.Signal) {
	t.Helper()
	ch := make(chan os.Signal, len(sigs))
	signal.Notify(ch, sigs...)
	t.Cleanup(func() { signal.Stop(ch) })
}

// The settings of the terminal go back on each way out that boxfork shell
// can catch: a signal that would end it, and a closed output.
func TestTheSettingsOfTheTerminalGoBackOnEachWayOut(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	defaultSignals(t, syscall.SIGHUP)

	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGINT, syscall.SIGTERM} {
		out, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		master, slave, cmd := startOnPTY(t, c, id, out)
		was := settings(t, slave)
		awaitTTY(t, c.d.Engine)
		awaitRaw(t, slave)

		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		awaitEnd(t, cmd, sig.String())
		out.Close()
		if got := settings(t, slave); got != was {
			t.Fatalf("%v: the settings of the terminal are %+v, want %+v", sig, got, was)
		}
		master.Close()
	}
}

// A closed output is the other way out: the reader of this program's output
// goes away, as in "boxfork shell sbx | head -1". The write then fails, and
// the settings of the terminal must go back all the same.
func TestTheSettingsOfTheTerminalGoBackWhenTheOutputIsClosed(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	master, slave, cmd := startOnPTY(t, c, id, writer)
	writer.Close()
	was := settings(t, slave)
	awaitTTY(t, c.d.Engine)
	awaitRaw(t, slave)

	// The reader of the output goes away, and then the program writes: the
	// terminal of the sandbox echoes what is typed.
	reader.Close()
	if _, err := io.WriteString(master, "hello\r"); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(t, cmd, "the output was closed"); err == nil {
		t.Fatal("boxfork shell ended with 0 although its output was closed")
	}
	if got := settings(t, slave); got != was {
		t.Fatalf("the settings of the terminal are %+v, want %+v", got, was)
	}
}

// With --no-tty at a keyboard the terminal of the person stays as it is.
// The program in the sandbox has no terminal, so this program must not take
// the line discipline away: it echoes what is typed, Enter sends a newline,
// and Ctrl-D ends the input. "ssh -T" leaves it alone for the same reason.
func TestTheLocalTerminalStaysAsItIsWithoutATerminalInTheSandbox(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	out, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	master, slave, cmd := startOnPTY(t, c, id, out, "--no-tty")
	was := settings(t, slave)
	awaitTTY(t, c.d.Engine)

	// The line discipline is still there, so it echoes what is typed.
	if _, err := io.WriteString(master, "hello\n"); err != nil {
		t.Fatal(err)
	}
	awaitWritten(t, master, "hello", 1, "the terminal of the person")
	if got := settings(t, slave); got != was {
		t.Fatalf("the settings of the terminal are %+v, want %+v", got, was)
	}

	// And Ctrl-D ends the input, which ends the program in the sandbox.
	if _, err := io.WriteString(master, "\x04"); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(t, cmd, "Ctrl-D was typed"); err != nil {
		t.Fatalf("boxfork shell --no-tty ended with %v, want 0", err)
	}
}

// A size that a flag fixed stays fixed. A person who says how large the
// terminal in the sandbox is does not want the size of their own terminal
// sent in its place when that one changes.
func TestASizeFromAFlagIsNotChangedByTheLocalTerminal(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	for _, tc := range []struct {
		what string
		args []string
		want string
	}{
		// The control: with no size of its own, this program follows the
		// terminal of the person.
		{"no flag", nil, "resized 120x48"},
		// One flag keeps one value: the columns are the flag's and the rows
		// follow the terminal of the person.
		{"--cols only", []string{"--cols", "133"}, "resized 133x48"},
		{"--rows only", []string{"--rows", "51"}, "resized 120x51"},
		{"--cols and --rows", []string{"--cols", "133", "--rows", "51"}, "133x51"},
	} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		master, slave, cmd := startOnPTY(t, c, id, writer, tc.args...)
		writer.Close()
		awaitTTY(t, c.d.Engine)
		awaitRaw(t, slave)

		resizePTY(t, master, cmd, 120, 48)
		if strings.HasPrefix(tc.want, "resized ") {
			awaitWritten(t, reader, tc.want, 1, tc.what)
			reader.Close()
			continue
		}
		// The size of the terminal in the sandbox is the one the flags
		// gave, and the local change sent nothing. It is asked twice: a
		// resize that was sent changes the size of that terminal for good,
		// so at most the first answer could still be the one the flags
		// gave.
		if _, err := io.WriteString(master, "size\rsize\r"); err != nil {
			t.Fatal(err)
		}
		shown := awaitWritten(t, reader, tc.want, 2, tc.what)
		if strings.Contains(shown, "resized") {
			t.Fatalf("%s: the session was resized although the size was given: %q", tc.what, shown)
		}
		reader.Close()
	}
}

// The same way out while the program keeps writing: "boxfork shell sbx |
// head -1" on a program that draws all the time. The CLI must end there as
// well, so it must not wait for a write of its own that can never finish.
func TestTheSettingsOfTheTerminalGoBackWhenTheOutputIsClosedUnderAProgramThatWrites(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	master, slave, cmd := startOnPTY(t, c, id, writer)
	writer.Close()
	was := settings(t, slave)
	awaitTTY(t, c.d.Engine)
	awaitRaw(t, slave)

	// The program writes all the while: the terminal of the sandbox echoes
	// what is typed.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := io.WriteString(master, "hello\r"); err != nil {
				return
			}
		}
	}()

	// "head -1": read a little, then go away.
	if _, err := reader.Read(make([]byte, 64)); err != nil {
		t.Fatalf("reading what the session showed: %v", err)
	}
	reader.Close()

	if err := awaitEnd(t, cmd, "the output was closed under a program that writes"); err == nil {
		t.Fatal("boxfork shell ended with 0 although its output was closed")
	}
	if got := settings(t, slave); got != was {
		t.Fatalf("the settings of the terminal are %+v, want %+v", got, was)
	}
}

// fillPipe writes to a pipe until it holds all that it can. Every write to
// it from then on waits for a reader, which is what a reader that is there
// and reads nothing gives: "boxfork shell sbx | less" before a key is
// pressed is that pipe.
//
// A write with a deadline that runs out is a pipe that is full.
func fillPipe(t *testing.T, w *os.File) {
	t.Helper()
	block := make([]byte, 64<<10)
	for i := 0; i < 64; i++ {
		if err := w.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatalf("a deadline on the pipe: %v", err)
		}
		_, err := w.Write(block)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			if err := w.SetWriteDeadline(time.Time{}); err != nil {
				t.Fatalf("taking the deadline off the pipe: %v", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("filling the pipe: %v", err)
		}
	}
	t.Fatal("the pipe took 4 MB with nobody reading it")
}

// A signal ends boxfork shell and puts the settings of the terminal back
// also when the reader of its output is stuck. The way out that closes the
// session runs in the loop that writes what the program drew, and a reader
// that is there and reads nothing holds that loop for as long as it
// pleases: "boxfork shell sbx | less" is such a reader.
//
// The pipe here is full before the client starts, so no write of the client
// can go through: not the output of the program, and not the message of a
// way out of its own.
func TestTheSettingsOfTheTerminalGoBackOnASignalWhileTheOutputIsStuck(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		fillPipe(t, writer)
		master, slave, cmd := startOnPTY(t, c, id, writer)
		writer.Close()
		was := settings(t, slave)
		awaitTTY(t, c.d.Engine)
		awaitRaw(t, slave)
		// The program draws: the terminal of the sandbox echoes what is
		// typed, and the client has nowhere to put it.
		if _, err := io.WriteString(master, "hello\r"); err != nil {
			t.Fatal(err)
		}

		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		awaitEnd(t, cmd, sig.String()+" while the reader of the output is stuck")
		if got := settings(t, slave); got != was {
			t.Fatalf("%v: the settings of the terminal are %+v, want %+v", sig, got, was)
		}
		reader.Close()
		master.Close()
	}
}

// The message after a signal does not blame the sandbox. The person stopped
// boxfork shell themselves, and the sandbox is still there: what ended is
// the session, and the daemon ends the program of it with the hangup.
//
// With --no-tty at a keyboard the line discipline stays, so Ctrl-C ends
// boxfork shell, as "ssh -T" has it. That is this way out.
func TestTheMessageAfterASignalDoesNotBlameTheSandbox(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	master, _, cmd := startOnPTY(t, c, id, writer, "--no-tty")
	writer.Close()
	defer master.Close()
	awaitTTY(t, c.d.Engine)

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(t, cmd, "Ctrl-C was typed"); err == nil {
		t.Fatal("boxfork shell ended with 0 after Ctrl-C")
	}
	said, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(said), "may have been killed") {
		t.Errorf("after the person's own Ctrl-C boxfork shell blamed the sandbox: %q", said)
	}
	if !strings.Contains(string(said), "asked to stop") {
		t.Errorf("after Ctrl-C boxfork shell said %q; it does not say that it was asked to stop", said)
	}
}

// The size of the terminal of the person goes to the sandbox when the
// session starts, and not only when that terminal changes size. A program
// that draws a screen must fit the terminal from its first line.
func TestTheSizeOfTheLocalTerminalGoesToTheSandboxAtTheStart(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	master, name := openPTY(t)
	slave, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening %s: %v", name, err)
	}
	defer slave.Close()
	// The terminal has its size before the client starts, as the terminal
	// of a person has.
	ws := struct{ rows, cols, xpixel, ypixel uint16 }{rows: 30, cols: 90}
	if err := ioctl(slave.Fd(), syscall.TIOCSWINSZ, unsafe.Pointer(&ws)); err != nil {
		t.Fatalf("setting the size of the pseudo-terminal: %v", err)
	}
	cmd := exec.Command(os.Args[0], "shell", id)
	cmd.Env = c.env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	awaitTTY(t, c.d.Engine)
	awaitRaw(t, slave)

	// No resize was sent, so the size in the sandbox can only be the one
	// the session started with.
	if _, err := io.WriteString(master, "size\r"); err != nil {
		t.Fatal(err)
	}
	awaitWritten(t, master, "90x30", 1, "the size of the terminal in the sandbox")
	if _, err := io.WriteString(master, "exit 0\r"); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(t, cmd, "exit was typed"); err != nil {
		t.Fatalf("the session ended with %v, want 0", err)
	}
}

// "nohup boxfork shell" asks for a session that a hangup does not end. The
// command does not catch a hangup that it was started to ignore: the session
// goes on, the terminal stays raw, and the session ends in its own way.
func TestAHangUpTheProcessIgnoresLeavesTheSessionAsItIs(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	master, name := openPTY(t)
	slave, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening %s: %v", name, err)
	}
	defer slave.Close()
	// `trap "" HUP` sets the hangup to ignored and exec passes that on to
	// the program, which is what nohup does.
	cmd := exec.Command("/bin/sh", "-c", `trap "" HUP; exec "$0" shell "$1"`, os.Args[0], id)
	cmd.Env = c.env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	awaitTTY(t, c.d.Engine)
	awaitRaw(t, slave)

	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	// The session still carries what is typed, so the client is still there
	// after the hangup it was started to ignore.
	if _, err := io.WriteString(master, "size\r"); err != nil {
		t.Fatal(err)
	}
	awaitWritten(t, master, "80x24", 1, "the session after a hangup that is ignored")
	if got := settings(t, slave); got.Lflag&syscall.ECHO != 0 || got.Lflag&syscall.ICANON != 0 {
		t.Fatalf("the hangup put the terminal back although the process ignores it: %+v", got)
	}

	// And the session ends in its own way, with the status of the program.
	if _, err := io.WriteString(master, "exit 0\r"); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(t, cmd, "exit was typed"); err != nil {
		t.Fatalf("the session ended with %v, want 0", err)
	}
}

// A signal that ends boxfork run while the program has the terminal must
// still leave the person with the one thing they need: where the sandbox is.
//
// The session code was written for boxfork shell, which owns nothing: there
// a signal puts the terminal back and then ends the program with the action
// the signal would have had. In a run that ended the process inside the
// session, so the three lines of the end were never written and the person
// was left with a sandbox they could not name.
func TestASignalInASessionOfARunStillSaysWhereTheSandboxIs(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			defaultSignals(t, sig)
			c := newCLI(t)
			master, name := openPTY(t)
			defer master.Close()
			slave, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer slave.Close()
			said, err := os.CreateTemp(t.TempDir(), "stderr")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "run", "--no-copy", "--timeout", "0", "--image", "python:3.12", "--", "/bin/sh")
			cmd.Env = c.env
			cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, said, said
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill() })
			was := settings(t, slave)
			awaitTTY(t, c.d.Engine)
			awaitRaw(t, slave)

			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			awaitEnd(t, cmd, sig.String()+" during a session of a run")
			left := c.d.Manager.List()
			if len(left) != 1 {
				t.Fatalf("%d sandboxes are left, want the one with the work", len(left))
			}
			text, err := os.ReadFile(said.Name())
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{left[0].ID, "the sandbox is kept", "boxfork kill " + left[0].ID} {
				if !strings.Contains(string(text), want) {
					t.Errorf("after %v the end does not say %q:\n%s", sig, want, text)
				}
			}
			// And the terminal of the person goes back, as it does for
			// boxfork shell.
			if got := settings(t, slave); got != was {
				t.Errorf("after %v the settings of the terminal are %+v, want %+v", sig, got, was)
			}
		})
	}
}

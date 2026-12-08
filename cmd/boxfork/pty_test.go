//go:build linux || darwin

package main

import (
	"io"
	"os"
	"os/exec"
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

// The settings of the terminal go back on each way out that boxfork shell
// can catch: a signal that would end it, and a closed output.
func TestTheSettingsOfTheTerminalGoBackOnEachWayOut(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")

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
		if tc.want == "resized 120x48" {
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

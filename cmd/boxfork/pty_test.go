//go:build linux || darwin

package main

import (
	"io"
	"os"
	"os/exec"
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
func startOnPTY(t *testing.T, c *cli, id string, stdout *os.File) (*os.File, *os.File, *exec.Cmd) {
	t.Helper()
	master, name := openPTY(t)
	slave, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening %s: %v", name, err)
	}
	t.Cleanup(func() { slave.Close() })
	cmd := exec.Command(os.Args[0], "shell", id)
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
		cmd.Wait()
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
	if err := cmd.Wait(); err == nil {
		t.Fatal("boxfork shell ended with 0 although its output was closed")
	}
	if got := settings(t, slave); got != was {
		t.Fatalf("the settings of the terminal are %+v, want %+v", got, was)
	}
}

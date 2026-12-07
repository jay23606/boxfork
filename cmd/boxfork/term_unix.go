//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

// A terminal session needs this program's own terminal out of the way. In
// its usual mode the terminal keeps the line until Enter, echoes what is
// typed, and turns Ctrl-C into a signal for this program. None of that
// belongs here: the terminal of the sandbox does all three, and this
// program is only a pipe. So the terminal goes into raw mode, which sends
// each byte on as it is typed, and the old settings go back on every way
// out.
//
// It is done with ioctl through the syscall package, because boxfork has no
// dependency outside the standard library (decision 3). The request numbers
// are the one thing that differs between Linux and macOS; they are in
// term_linux.go and term_darwin.go.

func ioctl(fd uintptr, request uintptr, arg unsafe.Pointer) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, request, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}

// isTerminal reports whether the file is a terminal.
func isTerminal(f *os.File) bool {
	var t syscall.Termios
	return ioctl(f.Fd(), ioctlGetTermios, unsafe.Pointer(&t)) == nil
}

// termSize is the size of a terminal in characters.
func termSize(f *os.File) (cols, rows uint16, err error) {
	var ws struct {
		rows, cols, xpixel, ypixel uint16
	}
	if err := ioctl(f.Fd(), syscall.TIOCGWINSZ, unsafe.Pointer(&ws)); err != nil {
		return 0, 0, err
	}
	return ws.cols, ws.rows, nil
}

// makeRaw puts a terminal in raw mode and returns the call that puts it
// back. The caller must make that call on every way out of the program.
func makeRaw(f *os.File) (restore func(), err error) {
	var was syscall.Termios
	if err := ioctl(f.Fd(), ioctlGetTermios, unsafe.Pointer(&was)); err != nil {
		return nil, errors.New("this program's terminal could not be read: " + err.Error())
	}
	raw := was
	// The settings of cfmakeraw: no translation of the bytes in either
	// direction, no echo, no line editing, and no signal from a key. The
	// constants are untyped, so the same lines work where the fields are
	// 32 bits wide and where they are 64.
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
		syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	// A read gives what there is, and waits for one byte at least.
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if err := ioctl(f.Fd(), ioctlSetTermios, unsafe.Pointer(&raw)); err != nil {
		return nil, errors.New("this program's terminal could not be set: " + err.Error())
	}
	return func() { ioctl(f.Fd(), ioctlSetTermios, unsafe.Pointer(&was)) }, nil
}

// onResize calls back each time this program's terminal changes size, until
// stop is called.
func onResize(back func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				back()
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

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

// onDeath catches each signal that would end this program while its
// terminal is in raw mode, puts the settings of the terminal back, and then
// lets the signal end the program as it would have. It stops when stop is
// called.
//
// report changes the last part: the signal does not end the program. The
// terminal goes back and the program carries on, because the caller has the
// last word and the person needs it. boxfork run is that caller: it says
// where the sandbox of the run is, and a signal that ended the process
// inside the session took that line away. The signal goes back to its
// default action at once, so a second one ends the program as the first one
// would have.
//
// A deferred call is not enough: a signal this program does not catch ends
// it at once, and the terminal then keeps the settings of the session. The
// person is left with a terminal that does not echo what they type.
//
// SIGINT and SIGTERM are here as well, although the program also catches
// them to close the session. That way out runs in the loop that writes what
// the program drew, and a reader of that output which is alive and reads
// nothing holds the loop for as long as it pleases: "boxfork shell sbx |
// less" is such a reader. The signal must end the program all the same, and
// put the terminal back first.
//
// A signal that the process was started to ignore stays ignored. "nohup
// boxfork shell" asks for a program that a hangup does not end. Catching it
// would also leave this program with no way out of its own: the signal it
// sends itself is ignored too, so the session would go on with a terminal
// that is no longer raw and with no handler left.
//
// SIGPIPE is caught and dropped. The Go runtime ends a program that writes
// to a closed standard output, which is what "boxfork shell sbx | head -1"
// does; caught, the write fails with an error instead and the way out of
// the program runs.
func onDeath(restore func(), report bool) (stop func()) {
	catch := catchable(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE)
	if len(catch) == 0 {
		// Notify with no signal at all asks for every signal, which is not
		// what an empty list means here.
		return func() {}
	}
	ch := make(chan os.Signal, len(catch))
	signal.Notify(ch, catch...)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case got := <-ch:
				sig, ok := got.(syscall.Signal)
				if !ok || sig == syscall.SIGPIPE {
					continue
				}
				restore()
				signal.Stop(ch)
				signal.Reset(sig)
				if report {
					// The caller has the last word. A second signal now
					// finds the default action and ends the program.
					return
				}
				// And now the end the signal would have made, with the
				// status that belongs to it.
				syscall.Kill(syscall.Getpid(), sig)
				return
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

// onStop gives the default action of each signal back once the first one
// arrives, so that a second signal ends this program at once.
//
// signal.NotifyContext keeps its registration after the first signal, and
// each later signal is then dropped: a person who presses Ctrl-C a second
// time would wait for the command to finish what it does. A session with a
// terminal has this already, through onDeath, which also puts the terminal
// back. This is the same for a session that has none.
//
// The signal is given back and nothing else is done: the context of the
// command is what ends the session, and the caller then writes where the
// sandbox is. The clean-up that removes what a run made is not inside this,
// so a second signal cannot cut that.
func onStop() (stop func()) {
	catch := catchable(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	if len(catch) == 0 {
		// Notify with no signal at all asks for every signal, which is not
		// what an empty list means here.
		return func() {}
	}
	ch := make(chan os.Signal, len(catch))
	signal.Notify(ch, catch...)
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-ch:
			// The runtime sends one signal to every channel that asked for
			// it under one lock, so the context of the command has it by
			// now, or Reset came first and the signal ended this program.
			signal.Stop(ch)
			signal.Reset(catch...)
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

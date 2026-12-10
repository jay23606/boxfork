//go:build linux && (amd64 || arm64)

package main

import (
	"net"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// tracing asks the kernel to let this process be traced. Nothing stops a
// process of its own user from doing it, so a refusal is the seccomp
// filter's and nothing else's: it is the one call of the filter's list
// that a sandbox could otherwise make.
func tracing() error {
	const ptraceTraceMe = 0
	if _, _, errno := syscall.Syscall(syscall.SYS_PTRACE, ptraceTraceMe, 0, 0); errno != 0 {
		return errno
	}
	// Undone at once, so that nothing of the sandbox waits on a tracer
	// that will never come.
	syscall.Syscall(syscall.SYS_PTRACE, 17 /* PTRACE_DETACH */, 0, 0)
	return nil
}

// ioURing asks the kernel for a ring of its own, which is a wide way into
// the kernel that nothing a sandbox is for needs.
func ioURing() error {
	// The number is the same on amd64 and on arm64.
	const sysIOUringSetup = 425
	// struct io_uring_params, which the kernel fills in. It is given
	// empty; what matters is whether the call is answered at all.
	var params [120]byte
	if _, _, errno := syscall.Syscall(sysIOUringSetup, 1, uintptr(unsafe.Pointer(&params[0])), 0); errno != 0 {
		return errno
	}
	return nil
}

// bindPort listens on a TCP port of the loopback. Landlock governs which
// ports a sandbox may take, from ABI 4.
func bindPort(port int) error {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return ln.Close()
}

// connectPort connects to a TCP port of the loopback. A refusal by
// Landlock is told from a port that nothing listens on: the first is
// "permission denied" and the second "connection refused".
func connectPort(port int) error {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		return err
	}
	return conn.Close()
}

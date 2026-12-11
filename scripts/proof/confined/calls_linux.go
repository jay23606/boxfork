//go:build linux && (amd64 || arm64)

package main

import (
	"fmt"
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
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

// socketOf makes a socket of a family, a type and a protocol, and closes it
// again. The seccomp filter reads the three and refuses every socket that
// is not on its list, each with the answer the kernel itself gives for
// such a socket.
func socketOf(family, typ, proto int) error {
	fd, err := syscall.Socket(family, typ, proto)
	if err != nil {
		return err
	}
	return syscall.Close(fd)
}

// socketPair makes a pair of sockets of a family.
func socketPair(family int) error {
	fds, err := syscall.Socketpair(family, syscall.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	syscall.Close(fds[0])
	return syscall.Close(fds[1])
}

// rawBind listens on a TCP port of the loopback with the bind call itself,
// on a socket of plain TCP. net.Listen, which bindPort uses, asks for
// multipath TCP first; this one asks for nothing else.
func rawBind(port int) error {
	return bindSocket(syscall.SOCK_STREAM, port)
}

// udpBind takes a UDP port of the loopback.
func udpBind(port int) error {
	return bindSocket(syscall.SOCK_DGRAM, port)
}

func bindSocket(typ, port int) error {
	s, err := syscall.Socket(syscall.AF_INET, typ|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(s)
	return syscall.Bind(s, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}})
}

// rawConnect connects to a TCP port of the loopback with the connect call
// itself. A refusal by Landlock is "permission denied"; a port nothing
// listens on is "connection refused".
func rawConnect(port int) error {
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(s)
	return syscall.Connect(s, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}})
}

// fastOpen connects to a TCP port with TCP Fast Open: a sendto that carries
// MSG_FASTOPEN connects and sends in one call, with no connect call at all.
func fastOpen(port int) error {
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(s)
	const msgFastOpen = 0x20000000
	return syscall.Sendto(s, []byte("x"), msgFastOpen, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}})
}

// cloneWith makes a child with clone and these flags, the way fork does,
// and waits for it. The child ends at once, before it runs any of this
// program's code.
func cloneWith(flags uintptr) error {
	pid, _, errno := syscall.RawSyscall6(syscall.SYS_CLONE, flags|uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if errno != 0 {
		return errno
	}
	if pid == 0 {
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
	}
	var ws syscall.WaitStatus
	_, err := syscall.Wait4(int(pid), &ws, 0, nil)
	return err
}

// clone3 makes a child with clone3, whose flags are behind a pointer that a
// seccomp filter cannot read. The filter answers it "no such call", which
// is the answer a C library falls back to clone on.
func clone3() error {
	// struct clone_args: flags, pidfd, child_tid, parent_tid, exit_signal,
	// stack, stack_size, tls; the version of 64 bytes.
	var args [8]uint64
	args[4] = uint64(syscall.SIGCHLD)
	const sysClone3 = 435
	pid, _, errno := syscall.RawSyscall(sysClone3, uintptr(unsafe.Pointer(&args[0])), unsafe.Sizeof(args), 0)
	if errno != 0 {
		return errno
	}
	if pid == 0 {
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
	}
	var ws syscall.WaitStatus
	_, err := syscall.Wait4(int(pid), &ws, 0, nil)
	return err
}

// spawn starts a program and threads of its own, the way a Go program does:
// os/exec forks and execs, and the runtime makes a thread for each
// goroutine that holds one.
func spawn() error {
	if err := exec.Command("/bin/sh", "-c", "exit 0").Run(); err != nil {
		return fmt.Errorf("starting a program: %w", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each goroutine that holds its thread makes the runtime start
			// another one for the rest.
			runtime.LockOSThread()
			time.Sleep(20 * time.Millisecond)
		}()
	}
	wg.Wait()
	return nil
}

// anyPort binds a socket of plain TCP to port 0 of the loopback, which asks
// the kernel to pick a free port, and gives the port it picked.
func anyPort() (int, error) {
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer syscall.Close(s)
	if err := syscall.Bind(s, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		return 0, err
	}
	sa, err := syscall.Getsockname(s)
	if err != nil {
		return 0, err
	}
	return sa.(*syscall.SockaddrInet4).Port, nil
}

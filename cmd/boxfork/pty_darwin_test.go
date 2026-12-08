package main

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

// The ioctl requests that open a pseudo-terminal on macOS: the first two
// give the other end to this process and unlock it, and the third gives its
// name. There is no cgo here, so they are the numbers.
const (
	ioctlPTYGrant  = 0x20007454
	ioctlPTYUnlock = 0x20007452
	ioctlPTYName   = 0x40807453
)

// openPTY opens a pseudo-terminal and gives the controlling end and the name
// of the other end, which a program uses as its terminal.
func openPTY(t *testing.T) (*os.File, string) {
	t.Helper()
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("opening /dev/ptmx: %v", err)
	}
	master := os.NewFile(uintptr(fd), "/dev/ptmx")
	t.Cleanup(func() { master.Close() })
	if err := ioctl(master.Fd(), ioctlPTYGrant, nil); err != nil {
		t.Fatalf("granting the pseudo-terminal: %v", err)
	}
	if err := ioctl(master.Fd(), ioctlPTYUnlock, nil); err != nil {
		t.Fatalf("unlocking the pseudo-terminal: %v", err)
	}
	var name [128]byte
	if err := ioctl(master.Fd(), ioctlPTYName, unsafe.Pointer(&name[0])); err != nil {
		t.Fatalf("reading the name of the pseudo-terminal: %v", err)
	}
	return master, string(name[:bytes.IndexByte(name[:], 0)])
}

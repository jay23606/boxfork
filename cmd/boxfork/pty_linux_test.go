package main

import (
	"os"
	"strconv"
	"syscall"
	"testing"
	"unsafe"
)

// The ioctl requests that open a pseudo-terminal on Linux: the first
// unlocks the other end and the second gives its number. There is no cgo
// here, so they are the numbers.
const (
	ioctlPTYUnlock = 0x40045431
	ioctlPTYNumber = 0x80045430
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
	var unlock int32
	if err := ioctl(master.Fd(), ioctlPTYUnlock, unsafe.Pointer(&unlock)); err != nil {
		t.Fatalf("unlocking the pseudo-terminal: %v", err)
	}
	var n int32
	if err := ioctl(master.Fd(), ioctlPTYNumber, unsafe.Pointer(&n)); err != nil {
		t.Fatalf("reading the number of the pseudo-terminal: %v", err)
	}
	return master, "/dev/pts/" + strconv.Itoa(int(n))
}

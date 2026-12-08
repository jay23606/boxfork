package main

import "syscall"

// The ioctl requests that read and write the settings of a terminal on
// macOS.
const (
	ioctlGetTermios = syscall.TIOCGETA
	ioctlSetTermios = syscall.TIOCSETA
)

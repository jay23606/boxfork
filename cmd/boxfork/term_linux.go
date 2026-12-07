package main

import "syscall"

// The ioctl requests that read and write the settings of a terminal on
// Linux.
const (
	ioctlGetTermios = syscall.TCGETS
	ioctlSetTermios = syscall.TCSETS
)

//go:build !(linux && (amd64 || arm64))

package main

import "errors"

// errNeedsLinux is what every check answers on a machine that runs no
// sandbox of the process isolation mode. The program is built for the
// container the proof runs in; this build is here so that the module
// still builds and is vetted on any machine.
var errNeedsLinux = errors.New("this check needs Linux on amd64 or arm64")

func tracing() error        { return errNeedsLinux }
func ioURing() error        { return errNeedsLinux }
func bindPort(int) error    { return errNeedsLinux }
func connectPort(int) error { return errNeedsLinux }

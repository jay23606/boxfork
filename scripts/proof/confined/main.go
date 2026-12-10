// Command confined reports what the kernel refuses a process that runs in
// a sandbox of the process isolation mode. It makes the system calls
// itself, so the proof script reads the kernel's own answer and not a
// program's opinion of it: a shell cannot make most of these calls, and
// the ones it can were already refused by the rights of the container,
// which proves nothing about the seccomp filter.
//
// It is a reporter and not a check: each line is a fact, and
// scripts/proof/process.sh says which facts it wants. It always ends with
// status 0, so a check reads the lines and not the status.
//
// Usage:
//
//	confined ptrace            tracing another process
//	confined iouring           io_uring, a wide way into the kernel
//	confined write <path>      writing a file
//	confined bind <port>       listening on a TCP port
//	confined connect <port>    connecting to a TCP port
//	confined ports             the first port of its own range it can take
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: confined ptrace | iouring | write <path> | bind <port> | connect <port> | ports")
		os.Exit(2)
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "ptrace":
		say("ptrace", tracing())
	case "iouring":
		say("iouring", ioURing())
	case "write":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "usage: confined write <path>")
			os.Exit(2)
		}
		say("write "+args[0], write(args[0]))
	case "bind":
		say("bind "+args[0], bindPort(port(args)))
	case "connect":
		say("connect "+args[0], connectPort(port(args)))
	case "ports":
		ownPorts()
	default:
		fmt.Fprintf(os.Stderr, "confined: no such check %q\n", os.Args[1])
		os.Exit(2)
	}
}

func port(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: confined bind|connect <port>")
		os.Exit(2)
	}
	n, err := strconv.Atoi(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "confined:", err)
		os.Exit(2)
	}
	return n
}

// say writes one fact: what was tried, and what the kernel answered.
func say(what string, err error) {
	if err == nil {
		fmt.Printf("%s: allowed\n", what)
		return
	}
	fmt.Printf("%s: refused (%s)\n", what, oneLine(err))
}

func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

// write makes a file, which is how the proof shows where a sandbox may
// write and where it may not.
func write(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString("confined\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// ownPorts says the first port of the sandbox's own range it can listen
// on. No test may depend on a port staying free, so the whole range is
// tried and the one that answers is the one the proof uses.
func ownPorts() {
	lo, hi := os.Getenv("BOXFORK_PORT_MIN"), os.Getenv("BOXFORK_PORT_MAX")
	from, err := strconv.Atoi(lo)
	to, err2 := strconv.Atoi(hi)
	if err != nil || err2 != nil {
		fmt.Printf("ports: no range (BOXFORK_PORT_MIN=%q BOXFORK_PORT_MAX=%q)\n", lo, hi)
		return
	}
	for p := from; p <= to; p++ {
		if err := bindPort(p); err == nil {
			fmt.Printf("ports: %d of %d to %d\n", p, from, to)
			return
		}
	}
	fmt.Printf("ports: none of %d to %d\n", from, to)
}

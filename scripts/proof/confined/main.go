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
//	confined open <path> <read|write>
//	                           opening a file that is there, to read or to
//	                           read and write, and closing it again
//	confined bind <port>       listening on a TCP port, as net.Listen does
//	confined connect <port>    connecting to a TCP port, as net.Dial does
//	confined rawbind <port>    the bind call itself, on a socket of plain TCP
//	confined rawconnect <port> the connect call itself
//	confined fastopen <port>   connecting with TCP Fast Open, with no connect call
//	confined udp <port>        taking a UDP port
//	confined socket <family> <type> <protocol>
//	                           making a socket: family unix, inet, inet6,
//	                           netlink, packet or alg; type stream, dgram, raw
//	                           or seqpacket; the protocol by its number
//	confined socketpair <family>
//	                           making a pair of sockets
//	confined clone <flag>      clone with one flag that makes a namespace:
//	                           newuser, newns, newnet, newpid, newipc, newuts
//	                           or newcgroup; or none, which is a plain fork
//	confined clone3            clone3, with no flag
//	confined spawn             starting a program and threads, as Go does
//	confined anyport           port 0, which asks the kernel to pick a port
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
		fmt.Fprintln(os.Stderr, "usage: confined ptrace | iouring | write <path> | open <path> <read|write> | bind|connect|rawbind|rawconnect|fastopen|udp <port> | socket <family> <type> <protocol> | socketpair <family> | clone <flag> | clone3 | spawn | anyport | ports")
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
	case "open":
		if len(args) != 2 || (args[1] != "read" && args[1] != "write") {
			fmt.Fprintln(os.Stderr, "usage: confined open <path> <read|write>")
			os.Exit(2)
		}
		say("open "+args[0]+" "+args[1], open(args[0], args[1] == "write"))
	case "bind":
		say("bind "+args[0], bindPort(port(args)))
	case "connect":
		say("connect "+args[0], connectPort(port(args)))
	case "rawbind":
		say("rawbind "+args[0], rawBind(port(args)))
	case "rawconnect":
		say("rawconnect "+args[0], rawConnect(port(args)))
	case "fastopen":
		say("fastopen "+args[0], fastOpen(port(args)))
	case "udp":
		say("udp "+args[0], udpBind(port(args)))
	case "socket":
		if len(args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: confined socket <family> <type> <protocol>")
			os.Exit(2)
		}
		proto, err := strconv.Atoi(args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, "confined:", err)
			os.Exit(2)
		}
		say("socket "+strings.Join(args, " "), socketOf(named(families, args[0]), named(types, args[1]), proto))
	case "socketpair":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "usage: confined socketpair <family>")
			os.Exit(2)
		}
		say("socketpair "+args[0], socketPair(named(families, args[0])))
	case "clone":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "usage: confined clone <flag>")
			os.Exit(2)
		}
		say("clone "+args[0], cloneWith(uintptr(named(cloneFlags, args[0]))))
	case "clone3":
		say("clone3", clone3())
	case "spawn":
		say("spawn", spawn())
	case "anyport":
		if p, err := anyPort(); err != nil {
			say("anyport", err)
		} else {
			fmt.Printf("anyport: allowed %d\n", p)
		}
	case "ports":
		ownPorts()
	default:
		fmt.Fprintf(os.Stderr, "confined: no such check %q\n", os.Args[1])
		os.Exit(2)
	}
}

// The names the checks take, with the numbers Linux gives them. They are
// the same on amd64 and on arm64.
var (
	families = map[string]int{"unix": 1, "inet": 2, "inet6": 10, "netlink": 16, "packet": 17, "alg": 38}
	types    = map[string]int{"stream": 1, "dgram": 2, "raw": 3, "seqpacket": 5}
	// The flags of clone that make a namespace.
	cloneFlags = map[string]int{
		"none": 0, "newns": 0x00020000, "newcgroup": 0x02000000, "newuts": 0x04000000,
		"newipc": 0x08000000, "newuser": 0x10000000, "newpid": 0x20000000, "newnet": 0x40000000,
	}
)

func named(names map[string]int, name string) int {
	n, ok := names[name]
	if !ok {
		fmt.Fprintf(os.Stderr, "confined: no such name %q\n", name)
		os.Exit(2)
	}
	return n
}

func port(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: confined <check> <port>")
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

// open opens a file that is there and closes it, and writes nothing to it:
// a device file answers what it was asked, and the proof asks a GPU's
// whether a sandbox may open it at all.
func open(path string, write bool) error {
	flag := os.O_RDONLY
	if write {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return err
	}
	return f.Close()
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

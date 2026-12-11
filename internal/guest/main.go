package guest

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Version is stamped into the helper so the daemon can tell which one a
// sandbox carries.
//
// 3 added the hangup command. A sandbox of an earlier build carries a
// helper without it, and the daemon then sends the hangup with a line of
// shell instead.
//
// 4 added the bridge command, which carries a connection to a port of the
// sandbox. A sandbox of an earlier build carries a helper without it, and
// the daemon then refuses the bridge and says that the sandbox must be made
// again: nothing of the image can do this work.
//
// 5 added the confine command, the launcher of the process isolation mode.
//
// 6 has the launcher read its spec from a descriptor and not from its
// command line, which every sandbox can read. That mode keeps one copy of
// the helper for the whole machine, and a daemon puts its own copy there
// when it starts (see the process engine's New), before it starts a
// process in any sandbox. A sandbox that an earlier build made and this one
// found again keeps its first process, which runs the earlier helper's
// init; every process started after the restart goes through this
// launcher.
const Version = "6"

// Main runs the helper. args excludes the program name.
func Main(args []string, in io.Reader, out, errOut io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(errOut, "usage: guest init | run | serve | fs <spec> | dial <port> | listen <port> | bridge <port> | hangup <NAME>=<value> | procs | gpus | dns [server...] | own [path...] | confine -- <command> [argument...] | version")
		return 2
	}
	switch args[0] {
	case "init":
		return runInit()
	case "confine":
		return runConfine(args[1:], errOut)
	case "run":
		return runCmd(in, out)
	case "serve":
		return runServe(in, out)
	case "fs":
		if len(args) != 2 {
			fmt.Fprintln(errOut, "usage: guest fs <spec>")
			return 2
		}
		return runFS(args[1], in, out)
	case "dial":
		if len(args) != 2 {
			fmt.Fprintln(errOut, "usage: guest dial <port>")
			return 2
		}
		return runDial(args[1], in, out)
	case "listen":
		if len(args) != 2 {
			fmt.Fprintln(errOut, "usage: guest listen <port>")
			return 2
		}
		return runListen(args[1], in, out)
	case "bridge":
		if len(args) != 2 {
			fmt.Fprintln(errOut, "usage: guest bridge <port>")
			return 2
		}
		return runBridge(args[1], in, out)
	case "hangup":
		return runHangUp(args[1:], out, errOut)
	case "procs":
		return runProcs(out, errOut)
	case "gpus":
		return runGPUs(out)
	case "dns":
		return runDNS(args[1:], out)
	case "own":
		return runOwn(args[1:], out)
	case "version":
		fmt.Fprintln(out, Version)
		return 0
	}
	fmt.Fprintf(errOut, "guest: %s %q\n", UnknownCommand, args[0])
	return 2
}

// UnknownCommand is what the helper writes to its error output for a command
// it does not know.
//
// The daemon reads it to tell a sandbox of an earlier build, whose helper
// does not know the bridge command, from a helper that could not run at all:
// the first is a sandbox to make again, and the second is a failure to
// report as it is. The words are part of what the daemon reads, so a helper
// of an earlier build says them too.
const UnknownCommand = "unknown command"

// runInit is PID 1 of a sandbox. It does nothing but collect the exit status
// of orphaned processes, so a sandbox that ran a thousand commands does not
// carry a thousand zombies, and leave on SIGTERM.
func runInit() int {
	sigs := make(chan os.Signal, 32)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGCHLD)
	for s := range sigs {
		if s != syscall.SIGCHLD {
			return 0
		}
		for {
			var ws syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
			if pid <= 0 || err != nil {
				break
			}
		}
	}
	return 0
}

// runListen takes TCP connections on a port of the sandbox, on all its
// addresses, and closes each at once, until its input ends: the network check
// of Kubernetes uses it to see whether another sandbox reaches this one. It
// answers one line first, "OK" once it listens or "ERR <reason>".
func runListen(arg string, in io.Reader, out io.Writer) int {
	if port, err := strconv.Atoi(arg); err != nil || port < 1 || port > 65535 {
		fmt.Fprintf(out, "ERR invalid port %q\n", arg)
		return 1
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("", arg))
	if err != nil {
		fmt.Fprintf(out, "ERR %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
		return 1
	}
	defer ln.Close()
	if _, err := io.WriteString(out, "OK\n"); err != nil {
		return 1
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	io.Copy(io.Discard, in)
	return 0
}

// runDial connects to a TCP port inside the sandbox and pipes it to stdio. It
// answers one line first, "OK" or "ERR <reason>", so the daemon can tell a
// refused connection from an empty response.
func runDial(arg string, in io.Reader, out io.Writer) int {
	addr := arg
	if !strings.Contains(arg, ":") {
		port, err := strconv.Atoi(arg)
		if err != nil || port < 1 || port > 65535 {
			fmt.Fprintf(out, "ERR invalid port %q\n", arg)
			return 1
		}
		addr = net.JoinHostPort("127.0.0.1", arg)
	}
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		fmt.Fprintf(out, "ERR %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
		return 1
	}
	defer conn.Close()
	if _, err := io.WriteString(out, "OK\n"); err != nil {
		return 1
	}
	done := make(chan struct{}, 2)
	go func() { io.Copy(conn, in); done <- struct{}{} }()
	go func() { io.Copy(out, conn); done <- struct{}{} }()
	// Either side ending ends the tunnel: the daemon only ever closes its end
	// when it is finished with the connection.
	<-done
	return 0
}

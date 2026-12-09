package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"boxfork/internal/client"
)

// boxfork port-forward listens on a port of this machine and gives each
// connection it takes to a port inside a sandbox. The daemon carries the
// bytes through the helper of that sandbox (decision 5), so the program in
// the sandbox needs no network and this machine needs no route to it.
//
// It is what a program that speaks to a sandbox over HTTP or a WebSocket
// needs: an environment of OpenEnv serves its moves on a port, and a
// trainer must reach that port.
//
// The local address is 127.0.0.1 unless the person gives another one. Any
// other address hands the port of the sandbox to everybody who reaches that
// address, without the API key, so this program says so in one line.

// forwardLinger is how long this program reads away what a local client
// still sends, once the program in the sandbox has closed its side. A close
// while input is unread is a reset on the other side, and a reset drops the
// last bytes of the answer.
const forwardLinger = 10 * time.Second

// forward is the spec of a port to forward: where to listen, and which port
// of the sandbox to reach.
type forward struct {
	// host is the local address to listen on.
	host string
	// local is the local port; zero asks for a free one.
	local int
	// port is the port inside the sandbox.
	port int
}

// address is the local address to listen on.
func (f forward) address() string { return net.JoinHostPort(f.host, strconv.Itoa(f.local)) }

// parseForward reads "[LOCAL_ADDR:]LOCAL_PORT:SANDBOX_PORT", and
// "SANDBOX_PORT" alone for a free local port on the loopback.
//
// The two ports are the last two fields, so an address of IPv6, which holds
// colons of its own, is given in brackets: "[::1]:8080:8000".
func parseForward(spec string) (forward, error) {
	f := forward{host: "127.0.0.1"}
	fields := strings.Split(spec, ":")
	n := len(fields)
	var err error
	if f.port, err = forwardPort(fields[n-1], "the port of the sandbox", 1); err != nil {
		return f, err
	}
	if n == 1 {
		return f, nil
	}
	if f.local, err = forwardPort(fields[n-2], "the local port", 0); err != nil {
		return f, err
	}
	if n > 2 {
		f.host = strings.Trim(strings.Join(fields[:n-2], ":"), "[]")
		if f.host == "" {
			return f, fmt.Errorf("%q gives no local address before the two ports; write LOCAL_PORT:SANDBOX_PORT to listen on 127.0.0.1", spec)
		}
	}
	return f, nil
}

// forwardPort reads one port of the spec. least is 1 for a port that must
// exist and 0 for a local port, where zero asks for a free one.
func forwardPort(raw, what string, least int) (int, error) {
	port, err := strconv.Atoi(raw)
	if err != nil || port < least || port > 65535 || strconv.Itoa(port) != raw {
		if least == 0 {
			return 0, fmt.Errorf("%s is %q; it is a whole number from 1 to 65535, or 0 for a free port", what, raw)
		}
		return 0, fmt.Errorf("%s is %q; it is a whole number from 1 to 65535", what, raw)
	}
	return port, nil
}

// ownAddress reports whether an address reaches this machine alone.
func ownAddress(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func runPortForward(ctx context.Context, c *client.Client, args []string, _ bool) error {
	if err := need(args, 2, "a sandbox id and the port to forward"); err != nil {
		return err
	}
	f, err := parseForward(args[1])
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", f.address())
	if err != nil {
		return fmt.Errorf("listening on %s: %w", f.address(), err)
	}
	defer ln.Close()
	if !ownAddress(f.host) {
		fmt.Fprintf(os.Stderr, "boxfork: %s is not an address of this machine alone, so everybody who reaches %s reaches port %d of %s, and without the API key\n",
			f.host, ln.Addr(), f.port, args[0])
	}
	// One line, and the address is the whole of it: a script reads it to
	// learn where the port of the sandbox is.
	fmt.Println(ln.Addr())

	// A signal ends this program, and the context of the command is what
	// says so: closing the listener ends the accept below, and each
	// connection that is open closes itself.
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	var open sync.WaitGroup
	for {
		local, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				// This program was asked to stop. The connections that are
				// open close with the context, and this waits for them.
				break
			}
			return fmt.Errorf("taking a connection on %s: %w", ln.Addr(), err)
		}
		open.Add(1)
		go func() {
			defer open.Done()
			carry(ctx, c, args[0], f.port, local)
		}()
	}
	open.Wait()
	return nil
}

// carry gives one local connection to a port of a sandbox and copies bytes
// in both directions until one side ends.
func carry(ctx context.Context, c *client.Client, id string, port int, local net.Conn) {
	defer local.Close()
	b, err := c.Bridge(ctx, id, port)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "boxfork: a connection to port %d of %s: %s\n", port, id, fromSandbox(err))
		}
		return
	}
	defer b.Close()
	// A signal ends this connection as well: the copies below end when the
	// bridge and the local connection close.
	stop := context.AfterFunc(ctx, func() { b.Close(); local.Close() })
	defer stop()

	reader := make(chan struct{})
	go func() {
		defer close(reader)
		// What the local client sends, to the port in the sandbox.
		if _, err := io.Copy(b, local); err == nil {
			// Its input ended, which is the end of the input of the program
			// in the sandbox: that program can still answer.
			b.EndInput()
			return
		}
		// The bridge no longer takes what the client sends. The reading
		// goes on and the bytes are dropped, because a close while input is
		// unread is a reset on the other side, which drops the last of the
		// answer; and a reader that stopped would fill the connection up
		// and leave the client waiting in its write.
		io.Copy(io.Discard, local)
	}()
	// What the port sent, to the local client.
	_, rerr := io.Copy(local, b)
	cut := errors.Is(rerr, client.ErrBridgeCut)
	if cut {
		// The bridge did not end on its own, so what the local client has
		// is not a whole answer. It gets a reset, which is the one thing
		// this connection can say that an end of the stream does not, and
		// the reason goes on the error output.
		if ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "boxfork: the connection to port %d of %s: %s\n", port, id, fromSandbox(rerr))
		}
		if linger, ok := local.(interface{ SetLinger(int) error }); ok {
			linger.SetLinger(0)
		}
	} else if cw, ok := local.(interface{ CloseWrite() error }); ok {
		// The program in the sandbox closed its side, so this connection
		// ends. The write side goes first, so the local client reads the
		// last bytes and then the end of the stream; a close while input is
		// unread would be a reset that drops them. Then what the client
		// still sends is read away until it closes as well.
		cw.CloseWrite()
	}
	// The bridge is closed first: a reader that waits in a write to it is
	// freed by that, and the read deadline alone would not free it.
	b.Close()
	if cut {
		// Nothing is read away: the reset is what the client is to get, and
		// it is to get it now.
		local.SetReadDeadline(time.Now())
	} else {
		local.SetReadDeadline(time.Now().Add(forwardLinger))
	}
	<-reader
}

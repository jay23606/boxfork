package client_test

import (
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"testing"

	"boxfork/internal/client"
)

// servePort puts a program on a port of this machine. The helper of a
// sandbox of the test daemon reaches it: the engine of that daemon runs the
// helper in this process.
func servePort(t *testing.T, serve func(net.Conn)) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// A bridge of the client is the two directions of a connection to a port of
// the sandbox, and nothing of the bridge itself is in the bytes.
func TestTheClientCarriesBytesToAPortOfASandbox(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	port := servePort(t, func(conn net.Conn) { io.Copy(conn, conn); conn.Close() })

	b, err := c.Bridge(ctx, sb.ID, port)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := io.WriteString(b, "hello"); err != nil {
		t.Fatal(err)
	}
	got := within(t, "the port answering", func() string {
		p := make([]byte, 5)
		if _, err := io.ReadFull(b, p); err != nil {
			t.Errorf("reading the port: %v", err)
			return ""
		}
		return string(p)
	})
	if got != "hello" {
		t.Fatalf("the port answered %q, want \"hello\"", got)
	}
}

// EndInput says that nothing more follows, and the program in the sandbox
// can still answer.
func TestTheClientSaysWhenItsInputEnded(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	port := servePort(t, func(conn net.Conn) {
		got, _ := io.ReadAll(conn)
		fmt.Fprintf(conn, "read %d bytes", len(got))
		conn.Close()
	})

	b, err := c.Bridge(ctx, sb.ID, port)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := io.WriteString(b, "0123456789"); err != nil {
		t.Fatal(err)
	}
	if err := b.EndInput(); err != nil {
		t.Fatalf("saying that the input ended: %v", err)
	}
	got := within(t, "the answer of the port", func() string {
		p, err := io.ReadAll(b)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Errorf("reading the answer: %v", err)
		}
		return string(p)
	})
	if got != "read 10 bytes" {
		t.Fatalf("the port answered %q, want \"read 10 bytes\"", got)
	}
}

// A bridge that the sandbox ended is an error that says so, and not the
// io.EOF of a program that closed its side. The two ends look the same in a
// stream of raw bytes unless the daemon resets the connection, and a client
// that read an answer to the end of a stream would otherwise take a part of
// it for the whole of it.
// Each way a sandbox can go is tested against the daemon itself, in
// internal/api; here it is the one kind of end that matters to a caller.
func TestABridgeThatTheSandboxEndedIsAnErrorAndNotIoEOF(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A port that holds its connection open and sends nothing, so that the
	// kill is the only end of the bridge.
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	port := servePort(t, func(conn net.Conn) {
		conn.Write([]byte("hi"))
		<-held
		conn.Close()
	})
	b, err := c.Bridge(ctx, sb.ID, port)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	p := make([]byte, 2)
	if _, err := io.ReadFull(b, p); err != nil {
		t.Fatal(err)
	}
	if err := c.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	rerr := within(t, "the end of the bridge", func() error {
		_, err := io.ReadAll(b)
		return err
	})
	if rerr == nil || errors.Is(rerr, io.EOF) {
		t.Fatalf("after a kill the client read a clean end of stream (%v), the same as a program that closed its side", rerr)
	}
	if !errors.Is(rerr, client.ErrBridgeCut) {
		t.Fatalf("the bridge ended with %v, want an error that wraps ErrBridgeCut", rerr)
	}
}

// A program in the sandbox that closes its side is the one end that is
// io.EOF, so a client knows that it read a whole answer.
func TestAPortThatClosesItsSideEndsTheBridgeWithIoEOF(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	port := servePort(t, func(conn net.Conn) { conn.Write([]byte("hello")); conn.Close() })
	b, err := c.Bridge(ctx, sb.ID, port)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	got := within(t, "the answer of the port", func() string {
		out, err := io.ReadAll(b)
		if err != nil {
			t.Errorf("the bridge of a port that closed its side ended with %v, want io.EOF", err)
		}
		return string(out)
	})
	if got != "hello" {
		t.Fatalf("the port answered %q, want \"hello\"", got)
	}
}

// closedPort is a port that nothing listens on in practice: a port under
// 1024 needs the privileges of root on Linux, nothing of this project asks
// for one, and no usual service uses port 1. A machine where a program does
// listen there makes these tests fail, not pass.
//
// A port that the kernel hands out instead is free at the moment a test asks
// for it, and whatever runs beside the test can be listening there a moment
// later. A test of a port with nothing on it then reads the answer of that
// other program.
const closedPort = 1

// A port that nothing listens on is an error with the code of the API, and
// not a connection that answers nothing.
func TestAPortWithNothingOnItIsAnErrorOfTheClient(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	port := closedPort

	_, err = c.Bridge(ctx, sb.ID, port)
	var apiErr *client.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "port_closed" {
		t.Fatalf("a bridge to a port with nothing on it gave %v, want the code port_closed", err)
	}
	if !namesPort(apiErr.Message, port) {
		t.Fatalf("the message %q does not name the port", apiErr.Message)
	}
}

// A sandbox that is gone, and a port that no port can be, are errors of the
// client as well.
func TestABridgeToSomethingThatIsNotThereSaysSo(t *testing.T) {
	c, _ := start(t, 0)
	var apiErr *client.Error
	if _, err := c.Bridge(ctx, "sbx_nothing", 8000); !errors.As(err, &apiErr) || apiErr.Code != "sandbox_not_found" {
		t.Fatalf("a bridge in a sandbox that is gone gave %v, want the code sandbox_not_found", err)
	}
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, port := range []int{0, -1, 65536} {
		if _, err := c.Bridge(ctx, sb.ID, port); err == nil {
			t.Fatalf("the client opened a bridge to port %d", port)
		}
	}
}

// namesPort reports whether a message names the port, as a whole number: a
// message about port 12345 does not name port 1.
func namesPort(message string, port int) bool {
	return regexp.MustCompile(`\bport ` + strconv.Itoa(port) + `\b`).MatchString(message)
}

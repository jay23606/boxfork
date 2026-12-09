package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The spec of a port names the port of the sandbox, and the local address
// and port where the person wants it. The two ports are the last two
// fields, so an address of IPv6 is given in brackets.
func TestTheSpecOfAPortToForward(t *testing.T) {
	for _, tc := range []struct {
		spec string
		want forward
	}{
		{"8000", forward{host: "127.0.0.1", local: 0, port: 8000}},
		{"8080:8000", forward{host: "127.0.0.1", local: 8080, port: 8000}},
		{"0:8000", forward{host: "127.0.0.1", local: 0, port: 8000}},
		{"127.0.0.1:8080:8000", forward{host: "127.0.0.1", local: 8080, port: 8000}},
		{"0.0.0.0:8080:8000", forward{host: "0.0.0.0", local: 8080, port: 8000}},
		{"localhost:8080:8000", forward{host: "localhost", local: 8080, port: 8000}},
		{"[::1]:8080:8000", forward{host: "::1", local: 8080, port: 8000}},
		{"65535:1", forward{host: "127.0.0.1", local: 65535, port: 1}},
	} {
		got, err := parseForward(tc.spec)
		if err != nil || got != tc.want {
			t.Fatalf("%q gave %+v, %v; want %+v", tc.spec, got, err, tc.want)
		}
	}
	for _, spec := range []string{"", "0", "65536", "-1", "notaport", "8080:0", "8080:65536", "8080:notaport", ":8080:8000", "8000.0", "+80:80"} {
		if got, err := parseForward(spec); err == nil {
			t.Fatalf("%q was read as %+v; it is not a spec of a port", spec, got)
		}
	}
}

// The message about a spec that is not a spec says which part is wrong and
// what a part is.
func TestTheMessageAboutASpecSaysWhatAPortIs(t *testing.T) {
	for _, tc := range []struct{ spec, holds string }{
		{"notaport", "the port of the sandbox"},
		{"notaport:8000", "the local port"},
		{":8080:8000", "no local address"},
	} {
		_, err := parseForward(tc.spec)
		if err == nil || !strings.Contains(err.Error(), tc.holds) {
			t.Fatalf("%q gave %v; the message must hold %q", tc.spec, err, tc.holds)
		}
	}
}

// awaitAddress reads the one line that the command prints when it listens,
// and gives the address in it.
func awaitAddress(t *testing.T, r *running) string {
	t.Helper()
	for i := 0; i < 500; i++ {
		r.mu.Lock()
		out := r.out.String()
		r.mu.Unlock()
		if line, _, found := strings.Cut(out, "\n"); found {
			addr := strings.TrimSpace(line)
			if _, _, err := net.SplitHostPort(addr); err != nil {
				t.Fatalf("the command printed %q, which is not an address", line)
			}
			return addr
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("the command printed no address\nstdout: %q\nstderr: %q", r.out.String(), r.errs.String())
	return ""
}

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

// A forwarded port is a port of this machine that reaches a port in the
// sandbox. The address is one line of the output, so a script reads it.
func TestPortForwardGivesALocalPortToAPortInTheSandbox(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "10m")
	// An HTTP server in the sandbox, which is what a client of a port
	// usually finds there.
	port := servePort(t, func(conn net.Conn) {
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				conn.Close()
				return
			}
			if line == "\r\n" {
				break
			}
		}
		body := "hello from the sandbox"
		fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		conn.Close()
	})

	r := c.start("port-forward", id, strconv.Itoa(port))
	addr := awaitAddress(t, r)
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("the command listens on %q; without an address of its own it listens on the loopback", addr)
	}

	res, err := (&http.Client{Timeout: commandWait}).Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("a request to the forwarded port: %v", err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK || string(body) != "hello from the sandbox" {
		t.Fatalf("the port in the sandbox answered %d %q, %v", res.StatusCode, body, err)
	}

	// A second request works as well: each connection of the local port
	// opens a bridge of its own.
	res, err = (&http.Client{Timeout: commandWait}).Get("http://" + addr + "/again")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "hello from the sandbox" {
		t.Fatalf("the second request got %q", body)
	}

	// A signal ends the command, and the local port is gone with it.
	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if o := r.waitAtMost("the command after SIGTERM"); o.status != 0 {
		t.Fatalf("the command ended with %d after SIGTERM: %s", o.status, o.stderr)
	}
	if conn, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
		conn.Close()
		t.Fatal("the local port still takes connections after the command ended")
	}
}

// A local address and port that the person gives are used as they are.
func TestPortForwardTakesTheLocalAddressAndPortOfThePerson(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "10m")
	port := servePort(t, func(conn net.Conn) { io.Copy(conn, conn); conn.Close() })
	// A free local port, taken and given back, so the command can have it.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	local := free.Addr().(*net.TCPAddr).Port
	free.Close()

	r := c.start("port-forward", id, fmt.Sprintf("127.0.0.1:%d:%d", local, port))
	if addr := awaitAddress(t, r); addr != fmt.Sprintf("127.0.0.1:%d", local) {
		t.Fatalf("the command listens on %q, want the port it was given", addr)
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", local), commandWait)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	conn.SetReadDeadline(time.Now().Add(commandWait))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ping" {
		t.Fatalf("the port answered %q, %v", got, err)
	}
	r.mu.Lock()
	errs := r.errs.String()
	r.mu.Unlock()
	if errs != "" {
		t.Fatalf("the command said %q about an address of this machine alone", errs)
	}
}

// An address that is not this machine alone gets one warning line: anybody
// who reaches that address reaches the port in the sandbox, and without the
// API key.
func TestPortForwardOnAnAddressOfOthersWarnsOnce(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "10m")
	port := servePort(t, func(conn net.Conn) { io.Copy(conn, conn); conn.Close() })

	r := c.start("port-forward", id, "0.0.0.0:0:"+strconv.Itoa(port))
	awaitAddress(t, r)
	for i := 0; i < 500; i++ {
		r.mu.Lock()
		errs := r.errs.String()
		r.mu.Unlock()
		if errs == "" {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if lines := strings.Count(strings.TrimSpace(errs), "\n"); lines != 0 {
			t.Fatalf("the command printed %d warning lines:\n%s", lines+1, errs)
		}
		for _, want := range []string{"0.0.0.0", "without the API key", id} {
			if !strings.Contains(errs, want) {
				t.Fatalf("the warning %q does not hold %q", errs, want)
			}
		}
		return
	}
	t.Fatal("the command gave no warning for an address that is not this machine alone")
}

// A port with nothing on it is said once, by the connection that found it,
// and the command keeps listening: the program in the sandbox can start
// later.
func TestPortForwardSaysWhenNothingListensOnThePort(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "10m")
	port := closedPort

	r := c.start("port-forward", id, strconv.Itoa(port))
	addr := awaitAddress(t, r)
	conn, err := net.DialTimeout("tcp", addr, commandWait)
	if err != nil {
		t.Fatal(err)
	}
	// The daemon refuses the bridge, so this connection ends with nothing.
	conn.SetReadDeadline(time.Now().Add(commandWait))
	if n, err := conn.Read(make([]byte, 16)); err == nil {
		t.Fatalf("the connection carried %d bytes from a port with nothing on it", n)
	}
	conn.Close()
	for i := 0; i < 500; i++ {
		r.mu.Lock()
		errs := r.errs.String()
		r.mu.Unlock()
		if strings.Contains(errs, "port") && strings.Contains(errs, strconv.Itoa(port)) {
			if !strings.Contains(errs, "start the program that serves that port") {
				t.Fatalf("the message %q does not say what to do", errs)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("the command said nothing about a port with nothing on it: %q", r.errs.String())
}

// A local client that ends its own input leaves the answer of the program
// in the sandbox: the end of the input is carried to that program, and the
// bridge is not closed with it.
func TestPortForwardCarriesTheEndOfALocalClientsInput(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "10m")
	// A program that answers only once its input has ended, as a client of
	// HTTP/1.0 without a length makes one do.
	port := servePort(t, func(conn net.Conn) {
		got, _ := io.ReadAll(conn)
		fmt.Fprintf(conn, "read %d bytes", len(got))
		conn.Close()
	})

	r := c.start("port-forward", id, strconv.Itoa(port))
	addr := awaitAddress(t, r)
	conn, err := net.DialTimeout("tcp", addr, commandWait)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "0123456789"); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(commandWait))
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("reading the answer of the port: %v", err)
	}
	if string(got) != "read 10 bytes" {
		t.Fatalf("the port answered %q, want \"read 10 bytes\"", got)
	}
}

// A local client that keeps sending after the program in the sandbox
// closed its side gets the whole answer, and its write does not stop.
//
// The command reads what it can no longer carry and drops it. Two reasons:
// a close while input is unread is a reset on the other side, which drops
// the last of the answer; and a reader that stopped would fill the
// connection up and leave the local client waiting in its write.
func TestPortForwardReadsAwayWhatAClientSendsAfterTheAnswer(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "10m")
	const answer = "the whole answer of the port"
	// The program closes its side at once, so what the client sends after
	// that has nowhere to go.
	port := servePort(t, func(conn net.Conn) { io.WriteString(conn, answer); conn.Close() })

	r := c.start("port-forward", id, strconv.Itoa(port))
	addr := awaitAddress(t, r)
	conn, err := net.DialTimeout("tcp", addr, commandWait)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// More than the connection holds, so a command that stops reading
	// leaves this write waiting.
	sent := make(chan error, 1)
	go func() {
		conn.SetWriteDeadline(time.Now().Add(commandWait))
		_, err := conn.Write(make([]byte, 8<<20))
		sent <- err
	}()
	conn.SetReadDeadline(time.Now().Add(commandWait))
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("reading the answer of the port: %v", err)
	}
	if string(got) != answer {
		t.Fatalf("the client read %q of the %d bytes the port sent", got, len(answer))
	}
	select {
	case err := <-sent:
		if err != nil {
			t.Fatalf("what the client sent after the program closed its side: %v", err)
		}
	case <-time.After(commandWait):
		t.Fatalf("the client could not send for %v after the program closed its side: the command stopped reading", commandWait)
	}
}

// A bridge that the sandbox ended reaches the local client as a reset, and
// not as the end of the stream that a program closing its side gives: a
// local client that reads an answer to the end of a stream must not take a
// part of it for the whole of it. The command says why on its error output.
func TestPortForwardPassesOnABridgeThatTheSandboxEnded(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "10m")
	// A port that sends a part of an answer and then holds its connection
	// open, so that the kill is the only end of the bridge.
	const part = "part of an answer"
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	port := servePort(t, func(conn net.Conn) {
		io.WriteString(conn, part)
		<-held
		conn.Close()
	})

	r := c.start("port-forward", id, strconv.Itoa(port))
	addr := awaitAddress(t, r)
	conn, err := net.DialTimeout("tcp", addr, commandWait)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(commandWait))
	if _, err := io.ReadFull(conn, make([]byte, len(part))); err != nil {
		t.Fatalf("reading the part of the answer: %v", err)
	}
	c.ok("kill", id)

	var rerr error
	for rerr == nil {
		_, rerr = conn.Read(make([]byte, 64))
	}
	if errors.Is(rerr, io.EOF) {
		t.Fatal("the local connection ended with the end of its stream, which is what a program that closed its side gives")
	}
	if !errors.Is(rerr, syscall.ECONNRESET) {
		t.Fatalf("the local connection ended with %v, want a reset", rerr)
	}
	for i := 0; i < 500; i++ {
		r.mu.Lock()
		errs := r.errs.String()
		r.mu.Unlock()
		if strings.Contains(errs, "not a whole answer") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("the command said nothing about the bridge that the sandbox ended: %q", r.errs.String())
}

// A local port that is taken is a failure of the command, with the reason.
func TestPortForwardOnALocalPortThatIsTakenSaysSo(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "10m")
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	local := taken.Addr().(*net.TCPAddr).Port

	o := c.run("port-forward", id, fmt.Sprintf("127.0.0.1:%d:8000", local))
	if o.status == 0 {
		t.Fatalf("the command ended with 0 on a port that is taken: %q", o.stdout)
	}
	if !strings.Contains(o.stderr, "listening on 127.0.0.1:"+strconv.Itoa(local)) {
		t.Fatalf("the command said %q; it must name the address it could not listen on", o.stderr)
	}
}

// The command needs a sandbox and a spec.
func TestPortForwardNeedsASandboxAndASpec(t *testing.T) {
	c := newCLI(t)
	for _, args := range [][]string{{"port-forward"}, {"port-forward", "sbx_x"}} {
		o := c.run(args...)
		if o.status == 0 || !strings.Contains(o.stderr, "missing") {
			t.Fatalf("boxfork %v: status %d, stderr %q", args, o.status, o.stderr)
		}
	}
}

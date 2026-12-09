package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
	"boxfork/internal/sandbox"
)

// servePort puts a program on a port of this machine. The helper of a
// sandbox of the test engine reaches it, because that engine runs the
// helper in this process. serve gets one connection and owns it.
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

// echoPort answers each connection with what it was sent, and closes it
// when the input of the connection ends.
func echoPort(t *testing.T) int {
	t.Helper()
	return servePort(t, func(c net.Conn) { io.Copy(c, c); c.Close() })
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

// bridge is an open connection to a port of a sandbox, over the connection
// the daemon handed over. It is a plain socket, so a test says outright
// whether it closes the write side of it, closes it, or breaks it.
type bridge struct {
	t    *testing.T
	conn net.Conn
	// br reads what the daemon sends. It can already hold bytes that
	// arrived with the answer of the upgrade.
	br *bufio.Reader
}

// portPath is the route of a port of a sandbox.
func portPath(id string, port int) string {
	return "/v1/sandboxes/" + id + "/ports/" + strconv.Itoa(port)
}

// openPort asks for a connection to a port. It fails the test if the daemon
// did not hand the connection over.
func (c *client) openPort(id string, port int) *bridge {
	c.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(c.base, "http://"))
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { conn.Close() })
	_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: boxfork\r\nAuthorization: Bearer %s\r\n"+
		"Connection: Upgrade\r\nUpgrade: %s\r\nContent-Length: 0\r\n\r\n", portPath(id, port), c.key, PortUpgrade)
	if err != nil {
		c.t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
	if err != nil {
		c.t.Fatalf("a bridge to port %d of %s: %v", port, id, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		c.t.Fatalf("a bridge to port %d of %s: status %d: %s", port, id, resp.StatusCode, out)
	}
	if got := resp.Header.Get("Upgrade"); got != PortUpgrade {
		c.t.Fatalf("the daemon upgraded to %q, want %q", got, PortUpgrade)
	}
	return &bridge{t: c.t, conn: conn, br: br}
}

// askPort asks for a connection with the headers of the upgrade and gives
// the status and the body of the answer. An answer that hands the
// connection over is closed at once: the caller wanted a refusal.
func (c *client) askPort(id, port string, body any) (int, []byte) {
	c.t.Helper()
	var r io.Reader
	if body != nil {
		r = strings.NewReader(body.(string))
	}
	req, err := http.NewRequest("POST", c.base+"/v1/sandboxes/"+id+"/ports/"+port, r)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", PortUpgrade)
	resp, err := (&http.Client{Timeout: answerWait}).Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return resp.StatusCode, nil
	}
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (b *bridge) send(text string) {
	b.t.Helper()
	if _, err := io.WriteString(b.conn, text); err != nil {
		b.t.Fatalf("sending %q to the port: %v", text, err)
	}
}

// endInput closes the write side of the connection of the client, which the
// daemon passes on as the end of the input of the program in the sandbox.
func (b *bridge) endInput() {
	b.t.Helper()
	if err := b.conn.(*net.TCPConn).CloseWrite(); err != nil {
		b.t.Fatal(err)
	}
}

// breaks ends the connection as a client that is gone ends it: with a reset
// and not with a close that the daemon can read as the end of an input.
func (b *bridge) breaks() {
	b.t.Helper()
	if err := b.conn.(*net.TCPConn).SetLinger(0); err != nil {
		b.t.Fatal(err)
	}
	b.conn.Close()
}

// read reads n bytes of what the port sent, with a deadline: bytes that
// never come must fail the test that waits for them by name, and not time
// the package out.
func (b *bridge) read(n int, what string) string {
	b.t.Helper()
	type done struct {
		got []byte
		err error
	}
	ch := make(chan done, 1)
	go func() {
		got := make([]byte, n)
		_, err := io.ReadFull(b.br, got)
		ch <- done{got, err}
	}()
	select {
	case d := <-ch:
		if d.err != nil {
			b.t.Fatalf("reading %s: %v", what, d.err)
		}
		return string(d.got)
	case <-time.After(frameWait):
		b.t.Fatalf("no bytes in %v while waiting for %s", frameWait, what)
		return ""
	}
}

// rest reads what the port sent until the connection ends, with a deadline.
func (b *bridge) rest(what string) string {
	b.t.Helper()
	type done struct {
		got []byte
		err error
	}
	ch := make(chan done, 1)
	go func() {
		got, err := io.ReadAll(b.br)
		ch <- done{got, err}
	}()
	select {
	case d := <-ch:
		if d.err != nil && !errors.Is(d.err, io.EOF) {
			b.t.Fatalf("reading %s: %v", what, d.err)
		}
		return string(d.got)
	case <-time.After(frameWait):
		b.t.Fatalf("the connection did not end in %v while waiting for %s", frameWait, what)
		return ""
	}
}

// ended reads what the port sent until the connection ends, with a
// deadline, and gives that end: nil for an ordinary end of the stream and
// the failure otherwise. A bridge carries raw bytes, so the kind of end is
// all a client has to tell a whole answer from one that was cut short.
func (b *bridge) ended(what string) error {
	b.t.Helper()
	ch := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, b.br)
		ch <- err
	}()
	select {
	case err := <-ch:
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	case <-time.After(frameWait):
		b.t.Fatalf("the connection did not end in %v while waiting for %s", frameWait, what)
		return nil
	}
}

// A bridge is an upgraded connection that carries the bytes of the port in
// both directions, with nothing of its own in them.
func TestAPortBridgeIsAnUpgradedConnectionThatCarriesTheBytesOfThePort(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	b := c.openPort(sb.ID, echoPort(t))

	b.send("GET / HTTP/1.1\r\n")
	if got := b.read(16, "what the port sent back"); got != "GET / HTTP/1.1\r\n" {
		t.Fatalf("the port answered %q", got)
	}
	// Every byte as it is: a byte that a terminal would read as a signal or
	// as the end of an input is a byte here.
	raw := make([]byte, 256)
	for i := range raw {
		raw[i] = byte(i)
	}
	if _, err := b.conn.Write(raw); err != nil {
		t.Fatal(err)
	}
	if got := b.read(len(raw), "the bytes of the port"); got != string(raw) {
		t.Fatal("the bridge changed the bytes it carried")
	}
}

// A request without the headers of the upgrade is refused, and the daemon
// starts nothing in the sandbox: a client that cannot read the bytes must
// not be left with a helper it cannot reach.
func TestARequestForAPortWithoutTheUpgradeIsRefused(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	execs := c.eng.Execs()
	status, body := c.do("POST", portPath(sb.ID, 8000), nil)
	if status != http.StatusBadRequest || errCode(t, body) != "upgrade_required" {
		t.Fatalf("a request without the upgrade: status %d (%s)", status, body)
	}
	if !strings.Contains(string(body), PortUpgrade) {
		t.Fatalf("the message %s does not name the upgrade", body)
	}
	if got := c.eng.Execs(); got != execs {
		t.Fatalf("the daemon ran %d processes for a request it refused, want 0", got-execs)
	}
}

// A value that no port can be is refused with 400, and the daemon starts
// nothing. The port in the path is a whole decimal number from 1 to 65535.
func TestAPortThatIsNotAPortIsRefused(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	execs := c.eng.Execs()
	for _, port := range []string{"0", "65536", "-1", "99999999999999999999", "notaport", "+80", "080", "8000.0", ""} {
		status, body := c.askPort(sb.ID, port, nil)
		if port == "" {
			// The path has no port at all, so there is no such route.
			if status != http.StatusNotFound {
				t.Fatalf("a path with no port: status %d (%s)", status, body)
			}
			continue
		}
		if status != http.StatusBadRequest || errCode(t, body) != "invalid_request" {
			t.Fatalf("the port %q: status %d (%s)", port, status, body)
		}
	}
	if got := c.eng.Execs(); got != execs {
		t.Fatalf("the daemon ran %d processes for a port that is not a port, want 0", got-execs)
	}
}

// The route needs the API key, as every route does.
func TestAPortBridgeNeedsTheAPIKey(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	req, err := http.NewRequest("POST", c.base+portPath(sb.ID, 8000), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", PortUpgrade)
	resp, err := (&http.Client{Timeout: answerWait}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized || errCode(t, out) != "unauthorized" {
		t.Fatalf("a request without the key: status %d (%s)", resp.StatusCode, out)
	}
}

// The route takes no options, so a body with a field in it is refused: a
// client that sent one means something the daemon does not do.
func TestAPortBridgeTakesNoOptions(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	status, body := c.askPort(sb.ID, "8000", `{"tty":true}`)
	if status != http.StatusBadRequest || errCode(t, body) != "invalid_request" {
		t.Fatalf("a body with a field in it: status %d (%s)", status, body)
	}
}

// A port that nothing listens on is an error with a code, before the
// upgrade. The client thus reads an answer it understands, and not a
// connection that is handed over and closed without a word.
func TestAPortWithNothingOnItIsAnErrorBeforeTheUpgrade(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	port := closedPort
	status, body := c.askPort(sb.ID, strconv.Itoa(port), nil)
	if status != http.StatusBadGateway || errCode(t, body) != "port_closed" {
		t.Fatalf("a port with nothing on it: status %d (%s)", status, body)
	}
	if !namesPort(string(body), port) {
		t.Fatalf("the message %s does not name the port", body)
	}
	if open := c.eng.BridgesOpen(); open != 0 {
		t.Fatalf("%d bridges are open after the refusal, want 0", open)
	}
}

// A sandbox whose helper is of a build before the bridge says so, and says
// that the sandbox must be made again.
func TestAPortBridgeInASandboxWithAnOlderHelperSaysToMakeItAgain(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	c.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		if !strings.Contains(strings.Join(spec.Argv, " "), "bridge") {
			return nil
		}
		ended := false
		return &engine.ExecStream{
			Stdin: io.Discard,
			Next: func(p []byte) (int, bool, error) {
				if ended {
					return 0, false, io.EOF
				}
				ended = true
				return copy(p, "guest: unknown command \"bridge\"\n"), true, nil
			},
			Stderr:   func() string { return "" },
			EndInput: func() error { return nil },
			Closer:   closerOf(func() error { return nil }),
		}
	}
	status, body := c.askPort(sb.ID, "8000", nil)
	if status != http.StatusConflict || errCode(t, body) != "helper_too_old" {
		t.Fatalf("a sandbox with an older helper: status %d (%s)", status, body)
	}
}

// A helper that answers nothing and does not say that the command is
// unknown could not run: a sandbox at its limit of processes, a helper file
// that is gone, an exec the engine could not start. Such a sandbox is not
// one to make again, so the caller is told what the sandbox said.
func TestAPortBridgeWhoseHelperCouldNotRunSaysWhatHappened(t *testing.T) {
	const why = "fork/exec /.boxfork/guest: resource temporarily unavailable"
	c := newServer(t, nil)
	sb := c.create(nil)
	c.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		if !strings.Contains(strings.Join(spec.Argv, " "), "bridge") {
			return nil
		}
		ended := false
		return &engine.ExecStream{
			Stdin: io.Discard,
			Next: func(p []byte) (int, bool, error) {
				if ended {
					return 0, false, io.EOF
				}
				ended = true
				return copy(p, why+"\n"), true, nil
			},
			Stderr:   func() string { return "" },
			EndInput: func() error { return nil },
			Closer:   closerOf(func() error { return nil }),
		}
	}
	status, body := c.askPort(sb.ID, "8000", nil)
	if status != http.StatusInternalServerError || errCode(t, body) == "helper_too_old" {
		t.Fatalf("a helper that could not run: status %d (%s)", status, body)
	}
	if !strings.Contains(string(body), "resource temporarily unavailable") {
		t.Fatalf("the message %s does not say what the sandbox said", body)
	}
}

// closerOf makes an io.Closer of a function.
type closerOf func() error

func (c closerOf) Close() error { return c() }

// The end of what the client sends is the end of the input of the program
// in the sandbox, and that program can still answer. A client that sends a
// request and then says that nothing more follows thus gets its answer.
func TestTheEndOfWhatTheClientSendsLeavesTheAnswerOfThePort(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	port := servePort(t, func(conn net.Conn) {
		got, _ := io.ReadAll(conn)
		fmt.Fprintf(conn, "read %d bytes", len(got))
		conn.Close()
	})
	b := c.openPort(sb.ID, port)

	b.send("0123456789")
	// The client says that nothing more follows, and the daemon passes that
	// on as the end of the input of the program.
	b.endInput()
	if got := b.rest("the answer of the port"); got != "read 10 bytes" {
		t.Fatalf("the port answered %q, want \"read 10 bytes\"", got)
	}
}

// A port that closes its side ends the connection of the client, so the
// client learns that the program is done with it. Nothing of the port is
// lost: the daemon closes its write side first, and a close while input is
// unread would be a reset that drops the last bytes.
func TestAPortThatClosesItsSideEndsTheConnectionOfTheClient(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	// An answer longer than one piece of the daemon, so a reset would be
	// seen.
	answer := strings.Repeat("abcdefgh", 200000)
	port := servePort(t, func(conn net.Conn) { io.WriteString(conn, answer); conn.Close() })
	b := c.openPort(sb.ID, port)

	if got := b.rest("everything the port sent"); got != answer {
		t.Fatalf("the client read %d bytes of the %d the port sent", len(got), len(answer))
	}
}

// What a client sends after the program in the sandbox closed its side is
// read away and dropped. A close while input is unread is a reset on the
// other side, and a reset drops the last of an answer that the client has
// not read yet; and a daemon that stopped reading would fill the connection
// up and leave the client waiting in its write.
func TestWhatAClientSendsAfterThePortClosedItsSideIsReadAway(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	answer := strings.Repeat("abcdefgh", 2000)
	// The program answers and closes its side at once, so what the client
	// sends has nowhere to go from then on.
	port := servePort(t, func(conn net.Conn) { io.WriteString(conn, answer); conn.Close() })
	b := c.openPort(sb.ID, port)

	// More than the connection of the client holds, so a daemon that stops
	// reading leaves this write waiting.
	sent := make(chan error, 1)
	go func() {
		b.conn.SetWriteDeadline(time.Now().Add(frameWait))
		_, err := b.conn.Write(make([]byte, 8<<20))
		sent <- err
	}()
	if got := b.rest("everything the port sent"); got != answer {
		t.Fatalf("the client read %d bytes of the %d the port sent", len(got), len(answer))
	}
	select {
	case err := <-sent:
		if err != nil {
			t.Fatalf("what the client sent after the port closed its side: %v", err)
		}
	case <-time.After(frameWait):
		t.Fatalf("the client could not send for %v after the port closed its side: the daemon stopped reading", frameWait)
	}
}

// A program in the sandbox that resets its connection did not close its
// side, so the bridge is not an ordinary end of the stream. The record of
// the sandbox says nothing about such an end: the daemon killed nothing,
// and the container is the one it was. The exit status of the helper is
// what says it, because the helper copies the bytes of the port out and
// ends with 0 for nothing but the end of the port's own stream.
func TestAProgramThatResetsItsConnectionIsAResetOfTheBridge(t *testing.T) {
	const part = "part of an answer"
	c := newServer(t, nil)
	sb := c.create(nil)
	// The reset comes after the client has the part: a reset drops what
	// the other side did not read yet, and the part is what this test
	// reads to know that the bridge carries the program's bytes.
	reset := make(chan struct{})
	port := servePort(t, func(conn net.Conn) {
		io.WriteString(conn, part)
		<-reset
		conn.(*net.TCPConn).SetLinger(0)
		conn.Close()
	})
	b := c.openPort(sb.ID, port)
	b.read(len(part), "the part that the program sent")

	close(reset)
	err := b.ended("the end of the bridge")
	if err == nil {
		t.Fatal("the client read an ordinary end of the stream, which says that the whole answer arrived")
	}
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("the bridge ended with %v, want a reset of the connection", err)
	}
}

// The exit status of the helper decides between the two ends of a bridge.
// A helper that was killed inside the sandbox, by the memory killer or by
// a signal, and a container that died by itself, end the output of the
// helper without the port closing its side. The daemon ended neither of
// them, so the record of the sandbox is of a sandbox that runs.
func TestTheEndOfABridgeFollowsTheExitStatusOfTheHelper(t *testing.T) {
	for _, tc := range []struct {
		what   string
		status int
		err    error
		// reset says whether the client must get a reset of its connection.
		reset bool
	}{
		{what: "the port closed its side and the helper ended with 0"},
		{what: "the helper was killed in the sandbox", status: 137, reset: true},
		{what: "the helper ended with a failure of its own", status: 1, reset: true},
		{what: "the engine keeps no exit status", err: errors.New("the engine lost the exec"), reset: true},
	} {
		t.Run(tc.what, func(t *testing.T) {
			c := newServer(t, nil)
			sb := c.create(nil)
			const part = "part of an answer"
			c.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
				if !enginetest.IsBridge(spec.Argv) {
					return nil
				}
				said := []string{"OK\n", part}
				return &engine.ExecStream{
					Stdin: io.Discard,
					Next: func(p []byte) (int, bool, error) {
						if len(said) == 0 {
							return 0, false, io.EOF
						}
						n := copy(p, said[0])
						if said[0] = said[0][n:]; said[0] == "" {
							said = said[1:]
						}
						return n, false, nil
					},
					Stderr:   func() string { return "" },
					EndInput: func() error { return nil },
					Wait:     func(context.Context) (int, error) { return tc.status, tc.err },
					Closer:   closerOf(func() error { return nil }),
				}
			}
			b := c.openPort(sb.ID, 8000)
			b.read(len(part), "the part that the helper carried")

			err := b.ended("the end of the bridge")
			if tc.reset {
				if err == nil {
					t.Fatal("the client read an ordinary end of the stream, which says that the whole answer arrived")
				}
				if !errors.Is(err, syscall.ECONNRESET) {
					t.Fatalf("the bridge ended with %v, want a reset of the connection", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the bridge ended with %v, want an ordinary end of the stream", err)
			}
		})
	}
}

// A kill under a bridge ends the connection of the client, and the daemon
// leaves nothing of the bridge in the engine.
func TestKillingASandboxEndsItsPortBridge(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	b := c.openPort(sb.ID, echoPort(t))
	b.send("alive")
	b.read(5, "the port to answer")

	c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
	if err := b.ended("the end of the connection"); err == nil {
		t.Fatal("the kill ended the bridge with an ordinary end of the stream, not with a reset")
	}
	if open := c.eng.BridgesOpen(); open != 0 {
		t.Fatalf("%d bridges are open after the kill, want 0", open)
	}
}

// A bridge that the sandbox ended is a reset of the client's connection,
// and a bridge whose program closed its side is an ordinary end of the
// stream. The two must not look the same: a client that reads a raw stream
// to its end would otherwise read a part of an answer as the whole of it.
func TestABridgeThatTheSandboxEndedIsAResetAndNotAnEndOfTheStream(t *testing.T) {
	for _, tc := range []struct {
		what string
		// end ends the bridge in a way that is not the port's own end.
		end func(c *client, sb sandbox.Sandbox)
	}{
		{"the sandbox is killed", func(c *client, sb sandbox.Sandbox) {
			c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
		}},
		{"the sandbox is reset", func(c *client, sb sandbox.Sandbox) {
			var made sandbox.Snapshot
			if err := json.Unmarshal(c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/snapshot", nil), &made); err != nil {
				t.Fatal(err)
			}
			c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/reset", map[string]any{"snapshot": made.ID})
		}},
		{"the sandbox reaches its timeout", func(c *client, sb sandbox.Sandbox) {
			c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/timeout", map[string]any{"timeout_seconds": 0.01})
			time.Sleep(20 * time.Millisecond)
			if gone := c.srv.Manager.Sweep(context.Background()); len(gone) != 1 {
				t.Fatalf("the sweep removed %v, want the one sandbox past its timeout", gone)
			}
		}},
		{"the daemon stops", func(c *client, _ sandbox.Sandbox) {
			c.srv.Manager.EndSessions(context.Background())
		}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			c := newServer(t, nil)
			sb := c.create(nil)
			// A port that holds its connection open and sends nothing, so
			// that the way out of this test is the only end of the bridge.
			held := make(chan struct{})
			t.Cleanup(func() { close(held) })
			port := servePort(t, func(conn net.Conn) {
				io.WriteString(conn, "alive")
				<-held
				conn.Close()
			})
			b := c.openPort(sb.ID, port)
			b.read(5, "the port to answer")

			tc.end(c, sb)
			err := b.ended("the end of the bridge")
			if err == nil {
				t.Fatalf("the client read an ordinary end of the stream, which is what the end of the program's own stream is")
			}
			if !errors.Is(err, syscall.ECONNRESET) {
				t.Fatalf("the bridge ended with %v, want a reset of the connection", err)
			}
		})
	}
}

// A port that closes its side is the one end that is not a reset: the
// client reads every byte and then an ordinary end of the stream.
func TestAPortThatClosesItsSideEndsTheBridgeWithoutAReset(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	port := servePort(t, func(conn net.Conn) { io.WriteString(conn, "hello"); conn.Close() })
	b := c.openPort(sb.ID, port)

	b.read(5, "what the port sent")
	if err := b.ended("the end of the bridge"); err != nil {
		t.Fatalf("the bridge of a port that closed its side ended with %v, want an ordinary end of the stream", err)
	}
}

// Many bridges to one sandbox work at once, each with its own connection to
// the port: a trainer for reinforcement learning opens one for each
// environment it drives.
func TestManyPortBridgesOfOneSandboxWorkAtOnce(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	port := echoPort(t)
	const many = 32

	bridges := make([]*bridge, many)
	for i := range bridges {
		bridges[i] = c.openPort(sb.ID, port)
	}
	var wg sync.WaitGroup
	fails := make([]string, many)
	for i, b := range bridges {
		wg.Add(1)
		go func(i int, b *bridge) {
			defer wg.Done()
			want := fmt.Sprintf("bridge-%02d", i)
			if _, err := io.WriteString(b.conn, want); err != nil {
				fails[i] = err.Error()
				return
			}
			got := make([]byte, len(want))
			if _, err := io.ReadFull(b.br, got); err != nil {
				fails[i] = err.Error()
				return
			}
			if string(got) != want {
				fails[i] = fmt.Sprintf("answered %q, want %q", got, want)
			}
		}(i, b)
	}
	wg.Wait()
	for i, why := range fails {
		if why != "" {
			t.Fatalf("bridge %d of %d: %s", i, many, why)
		}
	}
	if open := c.eng.BridgesOpen(); open != many {
		t.Fatalf("%d bridges are open, want %d", open, many)
	}
}

// An engine that holds no session at all refuses the route with 501, as it
// refuses a terminal session. A cluster on Kubernetes is such an engine.
func TestAPortBridgeOnAnEngineThatHoldsNoSessionIsRefused(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	c.eng.NoSessionsWhy = "a connection that lasts into a sandbox is not available on Kubernetes yet"
	status, body := c.askPort(sb.ID, "8000", nil)
	if status != http.StatusNotImplemented || errCode(t, body) != "unsupported" {
		t.Fatalf("an engine that holds no session: status %d (%s)", status, body)
	}
	if !strings.Contains(string(body), "not available on Kubernetes yet") {
		t.Fatalf("the message %s does not say why the engine cannot", body)
	}
}

// A bridge that ends leaves no goroutine of its own behind, whichever way
// it ends, and the daemon ends the helper of a client whose connection
// broke.
func TestAPortBridgeLeavesNoGoroutineBehind(t *testing.T) {
	for _, tc := range []struct {
		what string
		// hold keeps the port open and silent, so that only the way out of
		// the test ends the bridge.
		hold bool
		end  func(c *client, sb sandbox.Sandbox, b *bridge)
	}{
		{"the port closes its side", false, func(_ *client, _ sandbox.Sandbox, b *bridge) {
			b.endInput()
			b.rest("the end of the connection")
		}},
		{"the client closes, and the program ends its side with its input", false,
			func(c *client, _ sandbox.Sandbox, b *bridge) {
				b.conn.Close()
				awaitNoBridge(c, "the client closed and the program ended its side")
			}},
		{"the connection of the client breaks", true, func(c *client, _ sandbox.Sandbox, b *bridge) {
			b.breaks()
			awaitHangUp(c, "the connection of the client broke while the port held it")
		}},
		{"the sandbox is killed", true, func(c *client, sb sandbox.Sandbox, b *bridge) {
			c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
			b.ended("the end of the connection")
		}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			c := newServer(t, nil)
			sb := c.create(nil)
			held := make(chan struct{})
			t.Cleanup(func() { close(held) })
			port := echoPort(t)
			if tc.hold {
				port = servePort(t, func(conn net.Conn) { <-held; conn.Close() })
			}
			before := runtime.NumGoroutine()
			b := c.openPort(sb.ID, port)
			if !tc.hold {
				b.send("ready")
				b.read(5, "the first bytes of the port")
			}

			tc.end(c, sb, b)
			awaitNoExtraGoroutine(t, before, tc.what)
			if open := c.eng.BridgesOpen(); open != 0 {
				t.Fatalf("%d bridges are open in the engine after %s, want 0", open, tc.what)
			}
		})
	}
}

// awaitNoBridge waits until the engine holds no open bridge. A bridge that
// ends unwinds on the side of the daemon, so the test waits for it.
func awaitNoBridge(c *client, what string) {
	c.t.Helper()
	for i := 0; i < 500; i++ {
		if c.eng.BridgesOpen() == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.t.Fatalf("%s: %d bridges are still open, so the helper is still in the sandbox", what, c.eng.BridgesOpen())
}

// The error output of the helper goes to the log of the daemon and never to
// the client.
func TestWhatTheHelperOfABridgeWritesToItsErrorOutputGoesToTheLog(t *testing.T) {
	var log logged
	c := newServer(t, func(s *Server) { s.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	sb := c.create(nil)
	c.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		if !strings.Contains(strings.Join(spec.Argv, " "), "bridge") {
			return nil
		}
		pieces := []struct {
			text   string
			stderr bool
		}{
			{"OK\n", false},
			{"the bytes of the port", false},
			{"a word of the helper itself", true},
		}
		return &engine.ExecStream{
			Stdin: io.Discard,
			Next: func(p []byte) (int, bool, error) {
				if len(pieces) == 0 {
					return 0, false, io.EOF
				}
				piece := &pieces[0]
				n := copy(p, piece.text)
				if piece.text = piece.text[n:]; piece.text == "" {
					pieces = pieces[1:]
				}
				return n, piece.stderr, nil
			},
			Stderr:   func() string { return "" },
			EndInput: func() error { return nil },
			// The helper of a bridge that ended well ends with 0, and the
			// end of the bridge follows that status. Every engine that
			// gives a bridge at all keeps the status.
			Wait:   func(context.Context) (int, error) { return 0, nil },
			Closer: closerOf(func() error { return nil }),
		}
	}

	b := c.openPort(sb.ID, 8000)
	if got := b.rest("the bytes of the port"); got != "the bytes of the port" {
		t.Fatalf("the client read %q; the error output of the helper is in it", got)
	}
	for i := 0; !strings.Contains(log.String(), "a word of the helper itself"); i++ {
		if i > 500 {
			t.Fatalf("the log does not hold what the helper wrote to its error output: %s", log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// namesPort reports whether a message names the port, as a whole number: a
// message about port 12345 does not name port 1.
func namesPort(message string, port int) bool {
	return regexp.MustCompile(`\bport ` + strconv.Itoa(port) + `\b`).MatchString(message)
}

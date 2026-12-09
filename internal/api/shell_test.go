package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
	"boxfork/internal/sandbox"
)

// term is a terminal session over the connection the daemon handed over.
type term struct {
	t  *testing.T
	rw io.ReadWriteCloser
	br *bufio.Reader
	// left and errs are what each output of the program has carried and the
	// test has not read yet.
	left []byte
	errs []byte
}

// openTerm asks for a terminal session. It fails the test if the daemon did
// not hand the connection over.
func (c *client) openTerm(id string, body any) *term {
	c.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	req, err := http.NewRequest("POST", c.base+"/v1/sandboxes/"+id+"/shell", strings.NewReader(string(raw)))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", ShellUpgrade)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		c.t.Fatalf("shell in %s: status %d: %s", id, resp.StatusCode, out)
	}
	if got := resp.Header.Get("Upgrade"); got != ShellUpgrade {
		c.t.Fatalf("the daemon upgraded to %q, want %q", got, ShellUpgrade)
	}
	rw, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		c.t.Fatalf("the answer is not a connection in both directions: %T", resp.Body)
	}
	c.t.Cleanup(func() { rw.Close() })
	return &term{t: c.t, rw: rw, br: bufio.NewReader(rw)}
}

// askTerm asks for a session with the headers of the upgrade and gives the
// status and the body of the answer. An answer that hands the connection
// over is closed at once: the caller wanted a refusal.
func (c *client) askTerm(id string, body any) (int, []byte) {
	c.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	req, err := http.NewRequest("POST", c.base+"/v1/sandboxes/"+id+"/shell", strings.NewReader(string(raw)))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", ShellUpgrade)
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

// typeIn sends what the person typed.
func (s *term) typeIn(text string) {
	s.t.Helper()
	if err := WriteShellFrame(s.rw, ShellData, []byte(text)); err != nil {
		s.t.Fatalf("typing %q: %v", text, err)
	}
}

// resize sends the new size of the terminal.
func (s *term) resize(cols, rows uint16) {
	s.t.Helper()
	var p [4]byte
	binary.BigEndian.PutUint16(p[0:2], cols)
	binary.BigEndian.PutUint16(p[2:4], rows)
	if err := WriteShellFrame(s.rw, ShellResize, p[:]); err != nil {
		s.t.Fatalf("resize: %v", err)
	}
}

// refuseWait is how long a test waits for a refusal that the daemon
// answers before it starts anything. It is short, because such an answer
// takes no work at all.
const refuseWait = 5 * time.Second

// frameWait is how long a test waits for one frame. A frame that never
// comes, because the daemon sent another kind or none at all, must fail the
// test that waits for it and not time the whole package out.
const frameWait = 20 * time.Second

// next reads one frame, with a deadline.
func (s *term) next(what string) (byte, []byte, error) {
	s.t.Helper()
	type frame struct {
		typ     byte
		payload []byte
		err     error
	}
	got := make(chan frame, 1)
	go func() {
		typ, payload, err := ReadShellFrame(s.br)
		got <- frame{typ, payload, err}
	}()
	select {
	case f := <-got:
		return f.typ, f.payload, f.err
	case <-time.After(frameWait):
		s.t.Fatalf("no frame in %v while waiting for %s", frameWait, what)
		return 0, nil, nil
	}
}

// awaitShown reads frames until the terminal has shown want, and returns
// everything it showed up to there.
func (s *term) awaitShown(want string) string {
	s.t.Helper()
	for !strings.Contains(string(s.left), want) {
		typ, payload, err := s.next("the terminal to show " + want)
		if err != nil {
			s.t.Fatalf("the terminal ended before it showed %q; it showed %q: %v", want, s.left, err)
		}
		if typ != ShellData {
			s.t.Fatalf("frame of type %d before the terminal showed %q", typ, want)
		}
		s.left = append(s.left, payload...)
	}
	shown := string(s.left)
	s.left = nil
	return shown
}

// awaitExit reads frames until the exit frame and returns the exit code.
func (s *term) awaitExit() int {
	s.t.Helper()
	for {
		typ, payload, err := s.next("the exit frame")
		if err != nil {
			s.t.Fatalf("the session ended with no exit frame: %v", err)
		}
		if typ != ShellExit {
			continue
		}
		if len(payload) != 4 {
			s.t.Fatalf("the exit frame has %d bytes, want 4", len(payload))
		}
		return int(int32(binary.BigEndian.Uint32(payload)))
	}
}

// A session is an upgraded connection: typing goes in, what the terminal
// shows comes out, and the exit code of the program is the last frame.
func TestAShellSessionIsAnUpgradedConnectionThatEndsWithAnExitCode(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, map[string]any{"cols": 100, "rows": 40})

	s.typeIn("hello there\n")
	s.awaitShown("hello there")
	s.typeIn("exit 7\n")
	if got := s.awaitExit(); got != 7 {
		t.Fatalf("the session ended with %d, want 7", got)
	}
	// The daemon closes once it has said how the program ended.
	if _, _, err := s.next("the end of the session"); err == nil {
		t.Fatal("the daemon sent a frame after the exit frame")
	}
}

// The size of the terminal reaches the sandbox, at the start and on a resize.
func TestAShellSessionCarriesTheSizeOfTheTerminal(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, map[string]any{"cols": 100, "rows": 40})

	s.typeIn("size\n")
	if got := s.awaitShown("x40"); !strings.Contains(got, "100x40") {
		t.Fatalf("the terminal is %q, want 100x40", got)
	}
	s.resize(132, 50)
	s.awaitShown("resized 132x50")
	s.typeIn("size\n")
	if got := s.awaitShown("x50"); !strings.Contains(got, "132x50") {
		t.Fatalf("after the resize the terminal is %q, want 132x50", got)
	}
}

// The program of a session comes from argv. The exec route has both names
// already: cmd is a line for a shell there, and argv is the program with its
// arguments, which is what this route takes.
func TestAShellSessionTakesItsProgramFromArgv(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	var mu sync.Mutex
	var ran []string
	c.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		mu.Lock()
		ran = spec.Argv
		mu.Unlock()
		// The scripted terminal of the test engine takes it from here.
		return nil
	}
	s := c.openTerm(sb.ID, map[string]any{"argv": []string{"/bin/sh", "-i"}})
	s.typeIn("exit 0\n")
	s.awaitExit()
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(ran, " ") != "/bin/sh -i" {
		t.Fatalf("the sandbox ran %v, want [/bin/sh -i]", ran)
	}
}

// A request with no size gets a terminal of the usual size.
func TestAShellSessionWithoutASizeGetsTheUsualOne(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, map[string]any{})
	s.typeIn("size\n")
	want := "80x24"
	if got := s.awaitShown("x24"); !strings.Contains(got, want) {
		t.Fatalf("the terminal is %q, want %s", got, want)
	}
}

// A request the daemon refuses is refused before the upgrade, as a normal
// error with a code for a program.
func TestAShellSessionIsRefusedWithTheNormalErrorsBeforeTheUpgrade(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	paused := c.create(nil)
	c.want(http.StatusOK, "POST", "/v1/sandboxes/"+paused.ID+"/pause", nil)

	cases := []struct {
		what   string
		id     string
		body   any
		status int
		code   string
	}{
		{"no such sandbox", "sbx_nope", nil, http.StatusNotFound, "sandbox_not_found"},
		{"a paused sandbox", paused.ID, nil, http.StatusConflict, "sandbox_paused"},
		{"a size that is not a size", sb.ID, map[string]any{"cols": -1}, http.StatusBadRequest, "invalid_request"},
		{"a size above a terminal's", sb.ID, map[string]any{"rows": 70000}, http.StatusBadRequest, "invalid_request"},
		{"a field the daemon does not know", sb.ID, map[string]any{"colls": 80}, http.StatusBadRequest, "invalid_request"},
		{"the field cmd, which this route does not have", sb.ID, map[string]any{"cmd": []string{"/bin/sh"}}, http.StatusBadRequest, "invalid_request"},
		{"a size for a session that asks for no terminal", sb.ID, map[string]any{"tty": false, "cols": 100}, http.StatusBadRequest, "invalid_request"},
		{"a variable the daemon sets itself", sb.ID, map[string]any{"env": map[string]string{"NVIDIA_VISIBLE_DEVICES": "all"}}, http.StatusBadRequest, "invalid_request"},
	}
	for _, tc := range cases {
		status, body := c.askTerm(tc.id, tc.body)
		if status != tc.status || errCode(t, body) != tc.code {
			t.Errorf("%s: status %d (%s), want %d (%s)", tc.what, status, body, tc.status, tc.code)
		}
	}
}

// Without the headers of the upgrade the route refuses the request and
// starts nothing. The connection of a session becomes a stream of frames, so
// a client that did not ask for that cannot read what the daemon sends, and
// a program it cannot reach must not be left in the sandbox.
func TestAShellSessionWithoutTheUpgradeHeadersIsRefused(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	cases := []struct {
		what                string
		connection, upgrade string
	}{
		{"neither header", "", ""},
		{"no Upgrade", "Upgrade", ""},
		{"no Connection", "", ShellUpgrade},
		{"another protocol", "Upgrade", "websocket"},
	}
	for _, tc := range cases {
		req, err := http.NewRequest("POST", c.base+"/v1/sandboxes/"+sb.ID+"/shell", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+c.key)
		if tc.connection != "" {
			req.Header.Set("Connection", tc.connection)
		}
		if tc.upgrade != "" {
			req.Header.Set("Upgrade", tc.upgrade)
		}
		// With a short deadline: this refusal comes before anything
		// starts, so a request that is answered slowly, or that gets the
		// connection of a session, must fail this test by name and not
		// time the whole package out.
		resp, err := (&http.Client{Timeout: refuseWait}).Do(req)
		if err != nil {
			t.Fatalf("%s: the daemon did not refuse the request in %v: %v", tc.what, refuseWait, err)
		}
		// The status first, and the body after: the body of an answer
		// that handed the connection over is that connection, and a read
		// of it waits for frames that nobody sends.
		if resp.StatusCode != http.StatusBadRequest {
			resp.Body.Close()
			t.Fatalf("%s: status %d, want 400 (upgrade_required); the daemon answered the request instead of refusing it", tc.what, resp.StatusCode)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if errCode(t, body) != "upgrade_required" {
			t.Errorf("%s: the refusal is %s, want the code upgrade_required", tc.what, body)
		}
	}
	if got := c.eng.TTYs(); got != 0 {
		t.Fatalf("the engine started %d terminals for requests that asked for no upgrade, want 0", got)
	}
}

// A list in Connection, as a proxy writes it, still asks for the upgrade.
func TestAShellSessionTakesTheUpgradeHeadersOfAProxy(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	req, err := http.NewRequest("POST", c.base+"/v1/sandboxes/"+sb.ID+"/shell", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Connection", "keep-alive, Upgrade")
	req.Header.Set("Upgrade", strings.ToUpper(ShellUpgrade))
	resp, err := (&http.Client{Timeout: answerWait}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d (%s), want 101", resp.StatusCode, body)
	}
}

// An engine that cannot give a process a terminal answers "unsupported",
// not a failure of the daemon. This is the answer on Kubernetes.
func TestAShellSessionOnAnEngineWithoutTerminalsIsUnsupported(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	c.eng.SetFail("ExecTTY", fmt.Errorf("%w: an interactive terminal in a sandbox is not available on Kubernetes yet", engine.ErrUnsupported))
	status, body := c.askTerm(sb.ID, nil)
	if status != http.StatusNotImplemented || errCode(t, body) != "unsupported" {
		t.Fatalf("status %d (%s), want 501 (unsupported)", status, body)
	}
	if !strings.Contains(string(body), "Kubernetes") {
		t.Fatalf("the answer does not say why: %s", body)
	}
}

// A frame larger than the cap is refused: the daemon ends the session
// instead of holding what was sent.
func TestAShellFrameAboveTheCapEndsTheSession(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	s.typeIn("alive\n")
	s.awaitShown("alive")

	// The header says more than the cap; the daemon must not wait for it.
	var hdr [5]byte
	hdr[0] = ShellData
	binary.BigEndian.PutUint32(hdr[1:5], uint32(MaxShellFrame)+1)
	if _, err := s.rw.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(s.br)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reading after an oversized frame: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon kept the session open after an oversized frame")
	}
}

// A frame of a type the daemon does not know ends the session: a client that
// speaks a protocol the daemon does not is not guessed at.
func TestAShellFrameOfAnUnknownTypeEndsTheSession(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	s.typeIn("alive\n")
	s.awaitShown("alive")

	if err := WriteShellFrame(s.rw, 99, []byte("what is this")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(s.br)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reading after an unknown frame: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon kept the session open after a frame of an unknown type")
	}
}

// A session needs the API key, as every route does.
func TestAShellSessionNeedsTheAPIKey(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	bad := &client{t: t, base: c.base, key: "abx_wrong"}
	status, body := bad.do("POST", "/v1/sandboxes/"+sb.ID+"/shell", nil)
	if status != http.StatusUnauthorized || errCode(t, body) != "unauthorized" {
		t.Fatalf("status %d (%s), want 401 (unauthorized)", status, body)
	}
}

// A client that goes away ends the program in the sandbox.
func TestAClientThatGoesAwayEndsTheProgramInTheSandbox(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	s.typeIn("alive\n")
	s.awaitShown("alive")
	if open := c.eng.TTYsOpen(); open != 1 {
		t.Fatalf("%d terminals are open in the engine, want 1", open)
	}
	if err := s.rw.Close(); err != nil {
		t.Fatal(err)
	}
	// The engine's terminal goes with the connection. It happens on the
	// daemon's side, so the test waits for it.
	for i := 0; i < 500; i++ {
		if c.eng.TTYsOpen() == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the terminal in the sandbox is still open after the client went away")
}

// noHijack is a connection the server cannot hand over.
type noHijack struct{ http.ResponseWriter }

func (noHijack) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, errors.New("this connection cannot be handed over")
}

// badFlush hands the connection over with a writer that fails, as a
// connection that broke between the request and the answer does.
type badFlush struct{ http.ResponseWriter }

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("the connection is gone") }

func (b badFlush) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, _, err := b.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(brokenWriter{}))
	return conn, rw, nil
}

// A session whose connection the daemon cannot take, or cannot answer the
// upgrade on, leaves no program in the sandbox. The client never learns
// that the session started, so it never closes it, and the engine keeps the
// terminal of the exec open: the daemon sends the hangup.
func TestAShellSessionWhoseConnectionFailsLeavesNoProgram(t *testing.T) {
	for _, tc := range []struct {
		what string
		wrap func(http.ResponseWriter) http.ResponseWriter
	}{
		{"the connection cannot be handed over", func(w http.ResponseWriter) http.ResponseWriter { return noHijack{w} }},
		{"the upgrade cannot be sent", func(w http.ResponseWriter) http.ResponseWriter { return badFlush{w} }},
	} {
		c := newServer(t, nil)
		sb := c.create(nil)
		// The same daemon, served so that the connection fails.
		api := c.srv.Handler()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			api.ServeHTTP(tc.wrap(w), r)
		}))
		t.Cleanup(ts.Close)

		req, err := http.NewRequest("POST", ts.URL+"/v1/sandboxes/"+sb.ID+"/shell", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+c.key)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", ShellUpgrade)
		resp, err := (&http.Client{Timeout: answerWait}).Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		awaitNoTTY(t, c.eng, tc.what)
	}
}

// awaitNoTTY waits until no terminal is left open in the engine. The hangup
// happens on the daemon's side, after the request, so the test waits for it.
func awaitNoTTY(t *testing.T, eng *enginetest.Fake, what string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if eng.TTYsOpen() == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s: a program of the session is still in the sandbox", what)
}

// scripted is a terminal a test drives itself: it shows what the test
// gives it, and the test says when.
type scripted struct {
	shows  chan []byte
	closed chan struct{}
	// once guards the first write, and shut the close of the stream: a
	// reset closes the stream of its lease, and the handler closes the
	// session, so the engine's own Close is called more than once.
	once sync.Once
	shut sync.Once
	// typed is closed when the daemon writes to the terminal.
	typed chan struct{}
	// write, when set, is what a write to the terminal gives back.
	write error
	// code is the exit code the engine keeps for the exec.
	code int
	left []byte
}

func newScripted(code int, write error) *scripted {
	return &scripted{shows: make(chan []byte, 8), closed: make(chan struct{}), typed: make(chan struct{}), write: write, code: code}
}

// show gives the terminal something to draw.
func (p *scripted) show(text string) { p.shows <- []byte(text) }

// endProgram ends the program: what it showed is read first, and then the
// stream ends.
func (p *scripted) endProgram() { close(p.shows) }

func (p *scripted) Read(b []byte) (int, error) {
	for len(p.left) == 0 {
		// A stream the daemon closed loses what was not read yet: the
		// engine's connection for the exec is gone. It comes first, so a
		// test of what reaches the client does not depend on a race.
		select {
		case <-p.closed:
			return 0, io.ErrClosedPipe
		default:
		}
		select {
		case <-p.closed:
			return 0, io.ErrClosedPipe
		case text, ok := <-p.shows:
			if !ok {
				return 0, io.EOF
			}
			p.left = text
		}
	}
	n := copy(b, p.left)
	p.left = p.left[n:]
	return n, nil
}

func (p *scripted) Write(b []byte) (int, error) {
	p.once.Do(func() { close(p.typed) })
	if p.write != nil {
		return 0, p.write
	}
	return len(b), nil
}

func (p *scripted) stream() *engine.ExecStream {
	return &engine.ExecStream{
		Stdin: p, Stdout: p, Stderr: func() string { return "" },
		Resize: func(context.Context, uint16, uint16) error { return nil },
		Wait:   func(context.Context) (int, error) { return p.code, nil },
		Closer: closerFunc(func() error { p.shut.Do(func() { close(p.closed) }); return nil }),
	}
}

type closerFunc func() error

func (c closerFunc) Close() error { return c() }

// Everything the program wrote reaches the client before the exit frame,
// whatever the client sends meanwhile. A frame that arrives after the
// program ended cannot be written to the terminal, and that must not close
// the daemon's end of the stream while output is still unread in it.
func TestAShellSessionShowsEverythingBeforeTheExitFrame(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	// The program writes to a terminal that has ended, so a write gives an
	// error, as a closed engine connection does.
	p := newScripted(5, io.ErrClosedPipe)
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return p.stream() }
	s := c.openTerm(sb.ID, nil)

	p.show("HEAD")
	s.awaitShown("HEAD")
	// The client types, and the terminal will not take it.
	s.typeIn("x")
	<-p.typed
	// Only then does the program end, with TAIL still unread in the stream.
	p.show("TAIL")
	p.endProgram()

	if got := s.awaitShown("TAIL"); !strings.Contains(got, "TAIL") {
		t.Fatalf("the terminal showed %q, want TAIL", got)
	}
	if code := s.awaitExit(); code != 5 {
		t.Fatalf("the session ended with %d, want 5", code)
	}
}

// After the exit frame the daemon ends the stream in an order that is not a
// reset: it closes its write side, so the client reads the exit frame and
// then the end of the stream, and it reads away what the client still sends
// until the client closes. A close while input is unread is a reset on the
// other side, and a reset drops what the client has not read yet.
func TestAShellSessionEndsTheStreamWithoutAReset(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	s.typeIn("alive\n")
	s.awaitShown("alive")

	// The program ends, and the client keeps sending without reading: a
	// person who pastes while a command ends does this.
	s.typeIn("exit 3\n")
	blob := make([]byte, 64<<10)
	for i := 0; i < 8; i++ {
		if err := WriteShellFrame(s.rw, ShellData, blob); err != nil {
			break
		}
	}
	if code := s.awaitExit(); code != 3 {
		t.Fatalf("the session ended with %d, want 3", code)
	}
	// And then the end of the stream, not a reset.
	if _, _, err := s.next("the end of the stream"); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("after the exit frame the connection gave %v, want the end of the stream", err)
	}
}

// A paste loses nothing. The input of a session is a stream, so every byte
// that is typed reaches the program however fast the frames arrive. The
// program echoes what it is given, as a terminal does, so what comes back
// says what arrived.
func TestAShellSessionLosesNoneOfALargePaste(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	// One mebibyte, in the frames of a paste on a terminal.
	const frames, size = 16, 64 << 10
	go func() {
		chunk := bytes.Repeat([]byte("a"), size)
		for i := 0; i < frames; i++ {
			if err := WriteShellFrame(s.rw, ShellData, chunk); err != nil {
				return
			}
		}
	}()

	got := 0
	for got < frames*size {
		typ, payload, err := s.next("the echo of the paste")
		if err != nil {
			t.Fatalf("the session ended with %d of %d bytes echoed: %v", got, frames*size, err)
		}
		if typ == ShellExit {
			t.Fatalf("the program ended with %d of %d bytes echoed", got, frames*size)
		}
		got += bytes.Count(payload, []byte("a"))
	}
	if got != frames*size {
		t.Fatalf("the program echoed %d bytes of the %d that were typed", got, frames*size)
	}
	s.typeIn("\nexit 0\n")
	if code := s.awaitExit(); code != 0 {
		t.Fatalf("the session ended with %d, want 0", code)
	}
}

// A program that does not take its input holds the input up; it does not
// lose it. The daemon stops reading the client, so the client waits, and
// everything arrives in the order it was sent once the program takes it
// again. A resize waits behind the unread input, which is the cost of an
// input that loses nothing.
func TestAShellSessionHoldsUpTheInputOfAProgramThatDoesNotTakeIt(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	held := &heldWriter{taken: make(chan struct{}), let: make(chan struct{})}
	p := newScripted(0, nil)
	st := p.stream()
	st.Stdin = held
	st.Resize = func(_ context.Context, cols, rows uint16) error {
		held.log("resized " + strconv.Itoa(int(cols)) + "x" + strconv.Itoa(int(rows)))
		return nil
	}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return st }
	s := c.openTerm(sb.ID, nil)
	p.show("ready")
	s.awaitShown("ready")

	// The first write waits in the program, so the daemon stops reading.
	s.typeIn("one")
	select {
	case <-held.taken:
	case <-time.After(frameWait):
		t.Fatalf("the program was given nothing in %v", frameWait)
	}
	s.typeIn("two")
	s.resize(132, 50)
	close(held.let)

	want := []string{"one", "two", "resized 132x50"}
	// One deadline, made once. Two timers in one select would let the short
	// one win every time, and the long one could never fire: the loop would
	// then time the whole package out in place of failing by name.
	deadline := time.After(frameWait)
	for {
		if got := held.seen(); len(got) >= len(want) {
			if !slices.Equal(got, want) {
				t.Fatalf("the program was given %q, want %q", got, want)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatalf("the program was given %q, want %q", held.seen(), want)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// heldWriter is an input that holds the first write until it is let go, as
// the full input buffer of a program that reads nothing does. It keeps what
// it was given, in order.
type heldWriter struct {
	taken chan struct{}
	let   chan struct{}
	once  sync.Once

	mu   sync.Mutex
	logs []string
}

func (h *heldWriter) Write(p []byte) (int, error) {
	h.once.Do(func() {
		close(h.taken)
		<-h.let
	})
	h.log(string(p))
	return len(p), nil
}

func (h *heldWriter) log(s string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logs = append(h.logs, s)
}

func (h *heldWriter) seen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.logs)
}

// miniDocker is the least of a container engine that a session without a
// terminal needs. Its exec writes chunks of one output, as the engine's
// multiplexed stream carries them: type 1 is the output of the program and
// type 2 is its error output. chunks is how many it writes; zero is for as
// long as the connection takes them.
func miniDocker(t *testing.T, typ byte, chunks int) *engine.Docker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec") && r.Method == "POST":
			io.WriteString(w, `{"Id":"e1"}`)
		case strings.HasSuffix(r.URL.Path, "/start"):
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			rw.WriteString("HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			rw.Flush()
			frame := make([]byte, 8, 8+1024)
			frame[0] = typ
			binary.BigEndian.PutUint32(frame[4:], 1024)
			frame = append(frame, bytes.Repeat([]byte("x"), 1024)...)
			for i := 0; chunks == 0 || i < chunks; i++ {
				if _, err := conn.Write(frame); err != nil {
					return
				}
			}
		case strings.HasSuffix(r.URL.Path, "/json"):
			io.WriteString(w, `{"Running":false,"ExitCode":0}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	d, err := engine.NewDocker("tcp://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A session that ends leaves no goroutine of its own behind, whichever way
// it ends. Its output is one stream with one reader, so no reader and no
// writer of it can be left waiting for another.
func TestAShellSessionLeavesNoGoroutineBehind(t *testing.T) {
	for _, tc := range []struct {
		what   string
		out    byte
		chunks int
		// end does the way out, after the first chunk arrived.
		end func(c *client, sb sandbox.Sandbox, s *term)
	}{
		{"the program ends", 1, 2, func(c *client, _ sandbox.Sandbox, s *term) {
			if code := s.awaitExit(); code != 0 {
				s.t.Fatalf("the session ended with %d, want 0", code)
			}
		}},
		{"the client leaves while the program writes to its output", 1, 0, func(c *client, _ sandbox.Sandbox, s *term) {
			s.rw.Close()
			awaitHangUp(c, "the client left while the program wrote to its output")
		}},
		{"the client leaves while the program writes to its error output", 2, 0, func(c *client, _ sandbox.Sandbox, s *term) {
			s.rw.Close()
			awaitHangUp(c, "the client left while the program wrote to its error output")
		}},
		{"the sandbox is killed", 1, 0, func(c *client, sb sandbox.Sandbox, s *term) {
			c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
			for {
				if _, _, err := s.next("the end of the session"); err != nil {
					return
				}
			}
		}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			c := newServer(t, nil)
			sb := c.create(nil)
			d := miniDocker(t, tc.out, tc.chunks)
			c.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
				s, err := d.ExecPipes(context.Background(), "c1", spec)
				if err != nil {
					t.Error(err)
					return nil
				}
				return s
			}
			before := runtime.NumGoroutine()
			s := c.openTerm(sb.ID, map[string]any{"tty": false})
			want := ShellData
			if tc.out == 2 {
				want = ShellErr
			}
			if typ, _, err := s.next("the first chunk of the output"); err != nil || typ != want {
				t.Fatalf("the first frame is of type %d, %v; want type %d", typ, err, want)
			}

			tc.end(c, sb, s)
			awaitNoExtraGoroutine(t, before, tc.what)
		})
	}
}

// awaitHangUp waits until the daemon sent a hangup, which it does on the
// side of the daemon and after the client is gone.
func awaitHangUp(c *client, what string) {
	c.t.Helper()
	for i := 0; i < 500; i++ {
		if len(c.eng.HangUps()) > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.t.Fatalf("%s: the daemon sent no hangup, so the program is still in the sandbox", what)
}

// awaitNoExtraGoroutine waits until no goroutine of the session is left. A
// session that ends unwinds on the side of the daemon, so the test waits
// for it.
//
// The count of all goroutines is not the measure: a client that makes
// another request leaves a connection of its own in the pool. What must be
// gone is every goroutine that the session itself runs in, and every
// goroutine it started.
func awaitNoExtraGoroutine(t *testing.T, before int, what string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if ofSession() == "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s: a goroutine of the session is still there. %d goroutines now, and %d before the session:\n%s",
		what, runtime.NumGoroutine(), before, ofSession())
}

// ofSession gives the stacks of the goroutines that a session of the daemon
// runs in, and of the goroutines a session started. A port bridge is a
// session as well, so its goroutines are here too.
func ofSession() string {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	var left []string
	for _, g := range strings.Split(string(buf[:n]), "\n\n") {
		for _, frame := range []string{
			"boxfork/internal/api.(*Server).shell",
			"boxfork/internal/api.(*Server).readShell",
			"boxfork/internal/api.relay",
			"boxfork/internal/api.(*Server).port",
			"boxfork/internal/api.(*Server).readPort",
			"boxfork/internal/api.pump",
			"boxfork/internal/sandbox.(*Bridge).opened",
			"boxfork/internal/engine.(*chunks).next",
			// The driver of the engine starts no goroutine of its own for a
			// session, so one that it started and that is still there is a
			// goroutine of this session that nothing ends.
			"created by boxfork/internal/engine.",
		} {
			if strings.Contains(g, frame) {
				left = append(left, g)
				break
			}
		}
	}
	return strings.Join(left, "\n\n")
}

// blockingWriter is an input that takes nothing until the stream of the
// session is closed, as the full input buffer of a program that reads
// nothing is.
type blockingWriter struct{ closed chan struct{} }

func (b blockingWriter) Write(p []byte) (int, error) {
	<-b.closed
	return 0, io.ErrClosedPipe
}

// The end of a session is never held by input that the program did not
// take. The daemon closes the session first, which frees its reader, and
// then reads away what the client still sent: a connection that is closed
// while input on it is unread is a reset on the other side.
func TestAShellSessionThatEndsIsNotHeldByUnreadInput(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	p := newScripted(9, nil)
	st := p.stream()
	st.Stdin = blockingWriter{p.closed}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return st }
	before := runtime.NumGoroutine()
	s := c.openTerm(sb.ID, nil)
	p.show("ready")
	s.awaitShown("ready")

	// Typing that the program never takes, so the reader of the daemon
	// waits in the write of it.
	s.typeIn("nobody reads this")
	// And then the program ends with a status of its own.
	p.endProgram()

	if code := s.awaitExit(); code != 9 {
		t.Fatalf("the session ended with %d, want 9", code)
	}
	if _, _, err := s.next("the end of the stream"); err == nil {
		t.Fatal("the daemon sent a frame after the exit frame")
	}
	awaitNoExtraGoroutine(t, before, "the program ended while input of the client was unread")
}

// A client that is connected when the daemon stops sees the session cut
// short, and no exit status: the program did not end by itself, the daemon
// ended it. A session asked for while the daemon stops is refused.
func TestAShellSessionIsCutShortWhenTheDaemonStops(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	var waits atomic.Int32
	p := newScripted(129, nil)
	st := p.stream()
	st.Wait = func(context.Context) (int, error) {
		waits.Add(1)
		return 129, nil
	}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return st }
	s := c.openTerm(sb.ID, nil)
	p.show("alive")
	s.awaitShown("alive")

	c.srv.Manager.EndSessions(context.Background())
	if typ, _, err := s.next("the end of the session"); err == nil {
		t.Fatalf("the daemon sent a frame of type %d when it stopped; the session is cut short", typ)
	}
	if n := waits.Load(); n != 0 {
		t.Fatalf("the daemon asked the engine for an exit status %d times, want 0", n)
	}
	status, body := c.askTerm(sb.ID, nil)
	if status != http.StatusServiceUnavailable || errCode(t, body) != "daemon_stopping" {
		t.Fatalf("a session asked for while the daemon stops: status %d (%s)", status, body)
	}
}

// broken is a connection whose writes fail once a test breaks it, while its
// read side stays open: the client is still there and the daemon can no
// longer write to it.
type broken struct {
	net.Conn
	gone atomic.Bool
}

func (c *broken) Write(p []byte) (int, error) {
	if c.gone.Load() {
		return 0, errors.New("the connection is gone")
	}
	return c.Conn.Write(p)
}

// breaking hands the connection of a session over as a broken one, and
// gives it to the test.
type breaking struct {
	http.ResponseWriter
	conns chan<- *broken
}

func (b breaking) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, _, err := b.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	c := &broken{Conn: conn}
	b.conns <- c
	return c, bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), nil
}

// A session the daemon can no longer write to ends the program in the
// sandbox, although the client never closed its side. The person is what
// ended when the terminal they read went away: the program must not be
// left running, and the engine is not asked for a status that there is
// nobody to tell.
func TestAShellSessionTheDaemonCannotWriteToEndsTheProgram(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	p := newScripted(5, nil)
	st := p.stream()
	var waits atomic.Int32
	st.Wait = func(context.Context) (int, error) {
		waits.Add(1)
		return 5, nil
	}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return st }
	conns := make(chan *broken, 1)
	api := c.srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(breaking{w, conns}, r)
	}))
	t.Cleanup(ts.Close)
	cl := &client{t: t, base: ts.URL, key: c.key, eng: c.eng, srv: c.srv}

	s := cl.openTerm(sb.ID, nil)
	conn := <-conns
	p.show("alive")
	s.awaitShown("alive")

	// From here the daemon cannot write, and the client sends nothing and
	// does not close its side either.
	conn.gone.Store(true)
	p.show("more")
	awaitHangUp(cl, "the daemon could no longer write to the client")
	if n := waits.Load(); n != 0 {
		t.Fatalf("the daemon asked the engine for an exit status %d times, want 0", n)
	}
}

// strict is a connection that fails every write once a deadline is put on
// it. It stands for a client that is alive and reads slowly, such as
// "boxfork shell sbx | less", whose socket stays full for longer than any
// deadline the daemon could set.
type strict struct {
	net.Conn
	deadlined atomic.Bool
}

func (c *strict) SetWriteDeadline(time.Time) error {
	c.deadlined.Store(true)
	return nil
}

func (c *strict) Write(p []byte) (int, error) {
	if c.deadlined.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	return c.Conn.Write(p)
}

// deadlined hands the connection of a session over as a strict one.
type deadlined struct{ http.ResponseWriter }

func (d deadlined) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, _, err := d.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	c := &strict{Conn: conn}
	return c, bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), nil
}

// A client that reads slowly gets all the output and the exit status. The
// daemon puts no deadline on what it writes to a client: a reader that is
// slow is not a reader that is gone, and TCP keep-alive is what finds a
// peer that is really gone.
func TestAShellSessionGivesASlowReaderItsExitStatus(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	// The same daemon, served on a connection whose writes fail once a
	// deadline is put on it.
	api := c.srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(deadlined{w}, r)
	}))
	t.Cleanup(ts.Close)
	slow := &client{t: t, base: ts.URL, key: c.key, eng: c.eng, srv: c.srv}

	s := slow.openTerm(sb.ID, nil)
	s.typeIn("exit 7\n")
	if code := s.awaitExit(); code != 7 {
		t.Fatalf("the session of a slow reader ended with %d, want 7", code)
	}
}

// A program whose exit status the engine does not give soon holds the
// session for a bounded time only, and what it left is ended. The stream
// ended, so the program is gone as far as the client is concerned; it can
// still be running, because a program that closes its outputs keeps its
// terminal.
func TestAShellSessionEndsWhenNoExitStatusComes(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	p := newScripted(0, nil)
	st := p.stream()
	// An engine that keeps saying that the process still runs.
	st.Wait = func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return st }
	s := c.openTerm(sb.ID, nil)
	p.show("alive")
	s.awaitShown("alive")

	// The program ends, and the engine has no status for it.
	p.endProgram()
	ended := make(chan error, 1)
	go func() {
		_, _, err := ReadShellFrame(s.br)
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the daemon sent a frame although the engine gave no exit status")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the session is still open 15s after the program ended with no exit status")
	}
	awaitHangUp(c, "the program ended and the engine gave no exit status")
}

// A sandbox that is killed or reset under a session gives the client the
// end of the stream and no exit frame, and the daemon does not ask the
// engine for a status that cannot exist.
func TestAShellSessionOfAKilledSandboxAsksForNoExitStatus(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	// A terminal whose exec would answer with an exit code, as a real
	// engine does for a container that is being removed.
	var waits atomic.Int32
	p := newScripted(137, nil)
	st := p.stream()
	st.Wait = func(context.Context) (int, error) {
		waits.Add(1)
		return 137, nil
	}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return st }
	s := c.openTerm(sb.ID, nil)
	p.show("alive")
	s.awaitShown("alive")

	c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
	p.endProgram()
	if _, _, err := s.next("the end of the session"); err == nil {
		t.Fatal("the daemon sent a frame after the sandbox was killed")
	}
	if n := waits.Load(); n != 0 {
		t.Fatalf("the daemon asked the engine for an exit status %d times, want 0", n)
	}
}

// kept is what one output of the program has carried and the test has not
// read yet.
func (s *term) kept(typ byte) *[]byte {
	if typ == ShellErr {
		return &s.errs
	}
	return &s.left
}

// awaitOf reads frames until the output of type typ holds want, and gives
// what that output carried up to there. What the other output carried
// meanwhile is kept for the next call: the order between the two is the
// order in which the program wrote them, and a test must not depend on it.
//
// The exit frame ends the session, so it is a failure here.
func (s *term) awaitOf(typ byte, want string) string {
	s.t.Helper()
	for !strings.Contains(string(*s.kept(typ)), want) {
		got, payload, err := s.next("a frame of type " + strconv.Itoa(int(typ)) + " that holds " + want)
		if err != nil {
			s.t.Fatalf("the session ended before the output of type %d held %q; it held %q: %v", typ, want, *s.kept(typ), err)
		}
		if got == ShellExit {
			s.t.Fatalf("the program ended before the output of type %d held %q; it held %q", typ, want, *s.kept(typ))
		}
		if got == ShellData || got == ShellErr {
			b := s.kept(got)
			*b = append(*b, payload...)
		}
	}
	out := string(*s.kept(typ))
	*s.kept(typ) = nil
	return out
}

// endInput says that nothing more will be typed.
func (s *term) endInput() {
	s.t.Helper()
	if err := WriteShellFrame(s.rw, ShellEndInput, nil); err != nil {
		s.t.Fatalf("ending the input: %v", err)
	}
}

// A session without a terminal keeps the two outputs of the program apart,
// each in frames of its own, and the end of its input is a frame and not a
// character. It is what a client whose own input is a pipe asks for.
func TestAShellSessionWithoutATerminal(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, map[string]any{"tty": false})

	s.typeIn("to the output\nerr to the error output\n")
	if got := s.awaitOf(ShellErr, "error:"); !strings.Contains(got, "error: to the error output") {
		t.Fatalf("the error output holds %q", got)
	}
	if got := s.awaitOf(ShellData, "to the output"); strings.Contains(got, "error:") {
		t.Fatalf("the output holds what the error output should: %q", got)
	}

	// The end-of-file character is a byte here: only a terminal reads it as
	// the end of an input.
	s.typeIn("\x04")
	s.awaitOf(ShellData, "\x04")
	// The frame is what ends the input, and the program ends with it.
	s.endInput()
	if code := s.awaitExit(); code != 0 {
		t.Fatalf("the session ended with %d, want 0", code)
	}
}

// A session with a terminal has no input to close: the end of an input is
// a character there. So the daemon turns the end-of-input frame into one
// end-of-file character, which is what a person presses, and it sends that
// character once. A client whose input is a pipe and whose program is on a
// terminal ends the session that way, as "ssh -tt" does.
func TestAnEndOfInputFrameInASessionWithATerminalIsAnEndOfFileCharacter(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	s.typeIn("alive\n")
	s.awaitShown("alive")

	s.endInput()
	if code := s.awaitExit(); code != 0 {
		t.Fatalf("the session ended with %d, want 0", code)
	}
}

// A sandbox that is reset under a session ends it with no exit frame, and
// the daemon asks the engine for no status. The program went with the
// container the sandbox had, and a status the engine still answers with is
// not the status of the program.
func TestAShellSessionOfAResetSandboxAsksForNoExitStatus(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	var waits atomic.Int32
	p := newScripted(137, nil)
	st := p.stream()
	st.Wait = func(context.Context) (int, error) {
		waits.Add(1)
		return 137, nil
	}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return st }
	s := c.openTerm(sb.ID, nil)
	p.show("alive")
	s.awaitShown("alive")

	snap := c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/snapshot", nil)
	var made sandbox.Snapshot
	if err := json.Unmarshal(snap, &made); err != nil {
		t.Fatal(err)
	}
	c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/reset", map[string]any{"snapshot": made.ID})

	if _, _, err := s.next("the end of the session"); err == nil {
		t.Fatal("the daemon sent a frame after the sandbox was reset")
	}
	if n := waits.Load(); n != 0 {
		t.Fatalf("the daemon asked the engine for an exit status %d times, want 0", n)
	}
}

// cutStream is the one stream of a session that gives a piece of what the
// program wrote and then breaks, as the connection to the engine does when
// it ends in the middle of a chunk. The engine still answers an exit status
// for the exec.
type cutStream struct{ gave bool }

func (s *cutStream) next(p []byte) (int, bool, error) {
	if !s.gave {
		s.gave = true
		return copy(p, "half a line"), false, nil
	}
	return 0, false, io.ErrUnexpectedEOF
}

// A stream of the engine that was cut ends the session as one that was cut
// short. The daemon does not know how the program ended, so it sends no exit
// frame, and it ends what the session left in the sandbox.
//
// The engine can still answer an exit status for such an exec. That status
// is the status of a program the engine lost sight of, and not the status
// that the program chose.
func TestAShellSessionWhoseStreamIsCutSendsNoExitFrame(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	cut := &cutStream{}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream {
		return &engine.ExecStream{
			Stdin: io.Discard, Next: cut.next,
			Stderr:   func() string { return "" },
			EndInput: func() error { return nil },
			Wait:     func(context.Context) (int, error) { return 0, nil },
			Closer:   closerFunc(func() error { return nil }),
		}
	}
	s := c.openTerm(sb.ID, map[string]any{"tty": false})

	if got := s.awaitShown("half a line"); !strings.Contains(got, "half a line") {
		t.Fatalf("the session showed %q, want the piece that arrived", got)
	}
	typ, p, err := s.next("the end of a session whose stream was cut")
	if err == nil {
		t.Fatalf("the daemon sent a frame of type %d with %d bytes; want the end of the stream", typ, len(p))
	}
	awaitHangUp(c, "a session whose stream was cut")
}

// aliveTTY is the terminal of a program that keeps running: its stream ends
// only when the daemon closes the session, and the engine answers no exit
// status for it, because the program has not ended. It records whether the
// daemon asked for one.
type aliveTTY struct {
	closed chan struct{}
	asked  atomic.Bool
}

func (a *aliveTTY) Read(p []byte) (int, error) {
	<-a.closed
	return 0, io.EOF
}

func (a *aliveTTY) Write(p []byte) (int, error) { return len(p), nil }

func (a *aliveTTY) stream() *engine.ExecStream {
	var once sync.Once
	return &engine.ExecStream{
		Stdin: a, Stdout: a, Stderr: func() string { return "" },
		Resize: func(context.Context, uint16, uint16) error { return nil },
		Wait: func(ctx context.Context) (int, error) {
			a.asked.Store(true)
			<-ctx.Done()
			return 0, ctx.Err()
		},
		Closer: closerFunc(func() error { once.Do(func() { close(a.closed) }); return nil }),
	}
}

// A client that closed its connection is what ended the session, and the
// daemon does not ask the engine how the program ended: the program is
// still in the sandbox, so there is no status of it to get. The daemon sends
// the hangup at once instead of waiting five seconds for a status that
// cannot come.
func TestAShellSessionWhoseClientLeftAsksForNoExitStatus(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	alive := &aliveTTY{closed: make(chan struct{})}
	c.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream { return alive.stream() }
	s := c.openTerm(sb.ID, nil)

	// The person goes away while the program runs, and the program draws
	// nothing: such a session is seen by the end of the connection alone.
	s.rw.Close()
	awaitHangUp(c, "a client that closed its connection")
	if alive.asked.Load() {
		t.Fatal("the daemon asked the engine for the exit status of a program that is still running")
	}
}

// A size of the wrong length is a client that lost the protocol, and the
// daemon closes the session: what follows on that connection cannot be
// trusted to be frames. The program of the session gets the hangup.
func TestAShellSessionEndsOnASizeOfTheWrongLength(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	s.typeIn("alive\n")
	s.awaitShown("alive")

	// Three bytes where a size has four.
	if err := WriteShellFrame(s.rw, ShellResize, []byte{0, 80, 0}); err != nil {
		t.Fatal(err)
	}
	for {
		typ, payload, err := s.next("the end of the session")
		if err != nil {
			break
		}
		if typ == ShellExit {
			t.Fatalf("the session went on and ended with an exit frame of %d bytes", len(payload))
		}
	}
	awaitHangUp(c, "a session that sent a size of the wrong length")
}

// The daemon closes its write half as soon as it has said how the program
// ended, so a client reads the exit frame and then the end of the stream. A
// client that sends nothing more and does not close would otherwise wait for
// the linger of the daemon, which is ten seconds.
func TestAShellSessionEndsTheStreamAsSoonAsTheExitFrameIsSent(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	s.typeIn("exit 4\n")
	if code := s.awaitExit(); code != 4 {
		t.Fatalf("the session ended with %d, want 4", code)
	}

	// Half of the linger: an end of the stream within it can only come from
	// the half-close of the daemon.
	ended := make(chan error, 1)
	go func() {
		_, _, err := ReadShellFrame(s.br)
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the daemon sent a frame after the exit frame")
		}
	case <-time.After(shellLinger / 2):
		t.Fatalf("the stream did not end within %v of the exit frame, so the daemon did not close its write half", shellLinger/2)
	}
}

// logged is a log of the daemon that a test can read.
type logged struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A session that ends in the usual way adds no line to the log. The log has
// a line about the end of a session only where something is wrong, as
// docs/security.md says.
//
// A script into a session with a terminal ends the program itself, with
// "exit", and the client then says that its input ended. That frame reaches
// a program which has already gone, and the daemon must not write that
// down: the program is gone, which is what the script wanted.
func TestASessionThatEndsInTheUsualWayAddsNoLineToTheLog(t *testing.T) {
	var log logged
	c := newServer(t, func(s *Server) { s.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	sb := c.create(nil)
	s := c.openTerm(sb.ID, nil)
	s.typeIn("exit 3\n")
	if code := s.awaitExit(); code != 3 {
		t.Fatalf("the session ended with %d, want 3", code)
	}
	// The end of the input, after the program has gone: the client reached
	// the end of the script it was sending.
	if err := WriteShellFrame(s.rw, ShellEndInput, nil); err != nil {
		t.Fatal(err)
	}
	s.rw.Close()

	for i := 0; i < 500 && !strings.Contains(log.String(), "could not be sent"); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
		if strings.Contains(line, "a session was opened in a sandbox") || line == "" {
			continue
		}
		t.Fatalf("a session that ended in the usual way added this line to the log:\n%s", line)
	}
}

// A client that closes the half it writes on is a client that left, and not
// a client whose input ended. The daemon ends the program of the session and
// sends no exit frame.
//
// The end of the input is a frame of its own, in both kinds of session, so a
// client that has more to read must not close a half of its connection.
// http-api.md says so.
func TestAShellSessionTakesAHalfCloseForAClientThatLeft(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	s := c.openTerm(sb.ID, map[string]any{"tty": false})
	s.typeIn("alive\n")
	s.awaitShown("alive")

	cw, ok := s.rw.(interface{ CloseWrite() error })
	if !ok {
		t.Fatalf("the connection of the test client cannot be half-closed: %T", s.rw)
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	for {
		typ, payload, err := s.next("the end of the session")
		if err != nil {
			break
		}
		if typ == ShellExit {
			t.Fatalf("a half-close ended the session with an exit frame of %d bytes", len(payload))
		}
	}
	awaitHangUp(c, "a client that closed the half it writes on")
}

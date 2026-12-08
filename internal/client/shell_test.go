package client_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"boxfork/internal/api"
	"boxfork/internal/client"
)

// readWait is how long a test waits for what a terminal must show, or for
// the end of a session. A session that shows something else, or nothing,
// must fail the test that waits for it and not time the whole package out.
const readWait = 20 * time.Second

// within runs a read with a deadline and gives what it read.
func within[T any](t *testing.T, what string, read func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- read() }()
	select {
	case v := <-done:
		return v
	case <-time.After(readWait):
		t.Fatalf("%s did not happen in %v", what, readWait)
		var none T
		return none
	}
}

// session reads the one stream of a session and keeps the two outputs of
// the program apart, as a client does.
type session struct {
	sh *client.Shell
	// kept is what each output carried and the test has not read yet.
	kept [2][]byte
}

func (s *session) at(stderr bool) *[]byte {
	if stderr {
		return &s.kept[1]
	}
	return &s.kept[0]
}

// await reads until one output of the program holds want, and gives what
// that output carried up to there. stderr picks the error output. What the
// other output carried meanwhile is kept for the next call.
func (s *session) await(t *testing.T, stderr bool, want string) string {
	t.Helper()
	return within(t, "the program writing "+want, func() string {
		for !strings.Contains(string(*s.at(stderr)), want) {
			p, isErr, err := s.sh.Next()
			*s.at(isErr) = append(*s.at(isErr), p...)
			if err != nil {
				t.Errorf("the session ended before the output held %q; it held %q and %q: %v", want, s.kept[0], s.kept[1], err)
				return ""
			}
		}
		got := string(*s.at(stderr))
		*s.at(stderr) = nil
		return got
	})
}

// end reads a session to its end and gives the error that ended it. A
// session that ended with the exit frame ends with no error.
func (s *session) end(t *testing.T) error {
	t.Helper()
	return within(t, "the end of the session", func() error {
		for {
			p, isErr, err := s.sh.Next()
			*s.at(isErr) = append(*s.at(isErr), p...)
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		}
	})
}

// A session carries typing and the size of the terminal, and ends with the
// exit code of the program.
func TestShellSession(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sh, err := c.Shell(ctx, sb.ID, client.ShellOptions{Cols: 100, Rows: 40})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	s := &session{sh: sh}

	if _, err := io.WriteString(sh, "size\n"); err != nil {
		t.Fatal(err)
	}
	if got := s.await(t, false, "x40"); !strings.Contains(got, "100x40") {
		t.Fatalf("the terminal is %q, want 100x40", got)
	}
	if err := sh.Resize(132, 50); err != nil {
		t.Fatal(err)
	}
	s.await(t, false, "resized 132x50")

	if _, err := io.WriteString(sh, "exit 7\n"); err != nil {
		t.Fatal(err)
	}
	if err := s.end(t); err != nil {
		t.Fatalf("reading to the end of the session: %v", err)
	}
	code, ok := sh.ExitCode()
	if !ok || code != 7 {
		t.Fatalf("the session ended with %d (given: %v), want 7", code, ok)
	}
}

// EndInput says that nothing more will be typed, so a shell that reads its
// input ends. It is what a client does when its own input is a pipe that
// reached its end.
func TestShellSessionEndInput(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sh, err := c.Shell(ctx, sb.ID, client.ShellOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	if err := sh.EndInput(); err != nil {
		t.Fatal(err)
	}
	if err := (&session{sh: sh}).end(t); err != nil {
		t.Fatalf("reading to the end of the session: %v", err)
	}
	if code, ok := sh.ExitCode(); !ok || code != 0 {
		t.Fatalf("the session ended with %d (given: %v), want 0", code, ok)
	}
}

// A sandbox that is killed under an open session ends it, and the client is
// told that the program's own end is not known.
func TestShellSessionCutShortByAKill(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sh, err := c.Shell(ctx, sb.ID, client.ShellOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	s := &session{sh: sh}
	if _, err := io.WriteString(sh, "alive\n"); err != nil {
		t.Fatal(err)
	}
	s.await(t, false, "alive")

	if err := c.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.end(t); !errors.Is(err, client.ErrShellCutShort) {
		t.Fatalf("reading the terminal of a killed sandbox: %v, want ErrShellCutShort", err)
	}
	if code, ok := sh.ExitCode(); ok {
		t.Fatalf("a cut session gave the exit code %d; there is none", code)
	}
}

// A session the daemon refuses is an error with the API's code, as every
// other call is.
func TestShellSessionRefused(t *testing.T) {
	c, _ := start(t, 0)
	var apiErr *client.Error
	_, err := c.Shell(ctx, "sbx_nope", client.ShellOptions{})
	if !errors.As(err, &apiErr) || apiErr.Code != "sandbox_not_found" {
		t.Fatalf("a session in a sandbox that does not exist: %v", err)
	}
	if !client.IsNotFound(err) {
		t.Fatalf("IsNotFound said no for %v", err)
	}
}

// A session without a terminal: the two outputs come apart, every byte of
// the input arrives as it is, and EndInput gives the program an end of file.
func TestShellSessionWithoutATerminal(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	no := false
	sh, err := c.Shell(ctx, sb.ID, client.ShellOptions{TTY: &no})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	s := &session{sh: sh}

	// One stream carries both outputs, and each piece says which one it
	// came from.
	if _, err := io.WriteString(sh, "to the output\nerr to the error output\n"); err != nil {
		t.Fatal(err)
	}
	if got := s.await(t, true, "error: to the error output"); strings.Contains(got, "to the output\n") {
		t.Fatalf("the error output holds what the output should: %q", got)
	}
	if got := s.await(t, false, "to the output"); strings.Contains(got, "error:") {
		t.Fatalf("the output holds what the error output should: %q", got)
	}

	// The end of the input ends the program, with no character for it.
	if err := sh.EndInput(); err != nil {
		t.Fatal(err)
	}
	if err := s.end(t); err != nil {
		t.Fatalf("reading to the end of the session: %v", err)
	}
	if code, ok := sh.ExitCode(); !ok || code != 0 {
		t.Fatalf("the session ended with %d (given: %v), want 0", code, ok)
	}
}

// A client ignores a frame of a type that it does not know. A later daemon
// can add one, and an old client must not read that frame as the end of its
// session or as an error.
func TestAShellSessionIgnoresAFrameTheClientDoesNotKnow(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + api.ShellUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
		// A frame of a type this build does not know, then what the program
		// wrote, then how it ended.
		api.WriteShellFrame(buf, 9, []byte("from a later daemon"))
		api.WriteShellFrame(buf, api.ShellData, []byte("hello"))
		var code [4]byte
		binary.BigEndian.PutUint32(code[:], 7)
		api.WriteShellFrame(buf, api.ShellExit, code[:])
		buf.Flush()
	}))
	defer ts.Close()
	c, err := client.New(ts.URL, "abx_key")
	if err != nil {
		t.Fatal(err)
	}
	sh, err := c.Shell(ctx, "sbx_one", client.ShellOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()

	p, stderr, err := sh.Next()
	if err != nil || stderr || string(p) != "hello" {
		t.Fatalf("the first piece of the output is %q from the error output %v (%v); want %q", p, stderr, err, "hello")
	}
	if err := (&session{sh: sh}).end(t); err != nil {
		t.Fatalf("reading to the end of the session: %v", err)
	}
	if code, ok := sh.ExitCode(); !ok || code != 7 {
		t.Fatalf("the session ended with %d (given: %v), want 7", code, ok)
	}
}

// A write that is larger than one frame goes as several frames. The daemon
// closes the connection on a frame above the limit, so a client that sent
// one would lose the session: a paste of some megabytes is one write.
func TestAShellSessionSplitsAWriteThatIsLargerThanOneFrame(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	no := false
	sh, err := c.Shell(ctx, sb.ID, client.ShellOptions{TTY: &no})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()

	big := bytes.Repeat([]byte("a"), api.MaxShellFrame+1000)
	if _, err := sh.Write(big); err != nil {
		t.Fatalf("writing %d bytes, which is more than one frame: %v", len(big), err)
	}
	// The program echoes what it is given, so what comes back says what
	// arrived.
	got := within(t, "the echo of a write of more than one frame", func() int {
		got := 0
		for got < len(big) {
			p, _, err := sh.Next()
			got += bytes.Count(p, []byte("a"))
			if err != nil {
				t.Errorf("the session ended with %d of %d bytes echoed: %v", got, len(big), err)
				return got
			}
		}
		return got
	})
	if got != len(big) {
		t.Fatalf("the program echoed %d bytes of the %d that were written", got, len(big))
	}
}

package client_test

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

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

// awaitShown reads from a terminal until it has shown want.
func awaitShown(t *testing.T, r *bufio.Reader, want string) string {
	t.Helper()
	var seen []byte
	for !strings.Contains(string(seen), want) {
		b := within(t, "the terminal showing "+want, func() byteRead {
			b, err := r.ReadByte()
			return byteRead{b, err}
		})
		if b.err != nil {
			t.Fatalf("the terminal ended before it showed %q; it showed %q: %v", want, seen, b.err)
		}
		seen = append(seen, b.b)
	}
	return string(seen)
}

// byteRead is one byte of a terminal, or the error that ended it.
type byteRead struct {
	b   byte
	err error
}

// awaitEnd reads a session to its end and gives the error that ended it.
func awaitEnd(t *testing.T, r io.Reader) error {
	t.Helper()
	return within(t, "the end of the session", func() error {
		_, err := io.ReadAll(r)
		return err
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
	r := bufio.NewReader(sh)

	if _, err := io.WriteString(sh, "size\n"); err != nil {
		t.Fatal(err)
	}
	if got := awaitShown(t, r, "x40"); !strings.Contains(got, "100x40") {
		t.Fatalf("the terminal is %q, want 100x40", got)
	}
	if err := sh.Resize(132, 50); err != nil {
		t.Fatal(err)
	}
	awaitShown(t, r, "resized 132x50")

	if _, err := io.WriteString(sh, "exit 7\n"); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(t, r); err != nil {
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
	if err := awaitEnd(t, sh); err != nil {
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
	r := bufio.NewReader(sh)
	if _, err := io.WriteString(sh, "alive\n"); err != nil {
		t.Fatal(err)
	}
	awaitShown(t, r, "alive")

	if err := c.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(t, r); !errors.Is(err, client.ErrShellCutShort) {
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

	// The error output is read beside the output: one connection carries
	// both, so a caller that reads one of them must read the other.
	errs := make(chan string, 1)
	go func() {
		got, _ := io.ReadAll(sh.Errs())
		errs <- string(got)
	}()

	if _, err := io.WriteString(sh, "to the output\nerr to the error output\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(sh)
	awaitShown(t, r, "to the output")

	// The end of the input ends the program, with no character for it.
	if err := sh.EndInput(); err != nil {
		t.Fatal(err)
	}
	if err := awaitEnd(t, r); err != nil {
		t.Fatalf("reading to the end of the session: %v", err)
	}
	if code, ok := sh.ExitCode(); !ok || code != 0 {
		t.Fatalf("the session ended with %d (given: %v), want 0", code, ok)
	}
	got := within(t, "the error output of the program", func() string { return <-errs })
	if !strings.Contains(got, "error: to the error output") {
		t.Fatalf("the error output holds %q", got)
	}
	if strings.Contains(got, "to the output\n") {
		t.Fatalf("the error output holds what the output should: %q", got)
	}
}

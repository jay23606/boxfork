package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// A port bridge is an open connection to a port of a sandbox: a client of
// the API gets the two directions of a TCP connection to 127.0.0.1 inside
// one. It is what a trainer for reinforcement learning needs, because an
// environment of OpenEnv serves its moves on a port.
//
// It is a session, as a terminal is (shell.go): one exec of the engine, a
// lease that holds the sandbox while it is open, and a mark that one hangup
// ends it by. The daemon opens no network connection into a sandbox
// (decision 5): the process of the exec is the helper's bridge command, and
// the bytes pass through the input and the output of that process.
//
// The exec has no terminal. A terminal joins the two outputs of a program
// and turns keys into signals, and a bridge needs neither: it needs the
// bytes as they are, the end of the input of the program, and the two
// outputs apart, because what the helper writes to its error output is for
// the log of the daemon and never for the client's stream.
//
// The helper answers one line before anything else, and the daemon reads it
// before it tells its own client that the bridge is open. So a port that
// nothing listens on is an error with a code, and never a connection that
// is handed over and then closed without a word.

// BridgeError is a port bridge that the sandbox did not open, with the code
// that the API answers with.
type BridgeError struct {
	Code    string
	Message string
}

func (e *BridgeError) Error() string { return e.Message }

// The codes of BridgeError.
const (
	// CodePortClosed says that nothing in the sandbox listens on the port.
	CodePortClosed = "port_closed"
	// CodeHelperTooOld says that the sandbox carries a helper of a build
	// before the bridge. Such a sandbox must be made again.
	CodeHelperTooOld = "helper_too_old"
)

// bridgeOpen bounds the answer of the helper. The helper waits a maximum of
// five seconds for the port, so this is longer: it is the bound for a
// sandbox that does not answer at all. Manager.bridgeWait holds it, so that
// a test can shorten it.
const bridgeOpen = 30 * time.Second

// maxBridgeAnswer bounds the answer line of the helper. What sends it runs
// inside the sandbox, where the code under test can replace it, so the
// daemon reads no more than this on its word.
const maxBridgeAnswer = 4 << 10

// maxBridgeStderr bounds what the daemon keeps of the error output of the
// helper, for the log. The helper writes there only to explain a failure.
const maxBridgeStderr = 4 << 10

// Bridge is an open connection to a port of a sandbox. Read gives what the
// port sent, Write sends to the port, and EndInput says that nothing more
// follows. The caller must Close it.
//
// One caller reads it: Read is not for two goroutines.
type Bridge struct {
	sh   *Shell
	port int
	// rest is what the port sent in the same piece as the answer line of
	// the helper. Read gives it first.
	rest []byte

	mu sync.Mutex
	// errs is what the helper wrote to its error output, up to
	// maxBridgeStderr. It is for the log of the daemon and it never goes to
	// the client.
	errs []byte
}

// Bridge opens a connection to a port of a sandbox. The port is a port of
// the sandbox's own loopback: the bridge reaches what the sandbox serves,
// and it is not a way into the networks that the sandbox can reach.
//
// It follows the rules of a terminal session. It wakes a suspended sandbox,
// it keeps the sandbox from a suspension while it is open, the timeout of
// the sandbox still ends it, and a kill or a reset ends it.
func (m *Manager) Bridge(ctx context.Context, id string, port int) (*Bridge, error) {
	if port < 1 || port > 65535 {
		return nil, invalid("the port is %d; a port of a sandbox is from 1 to 65535", port)
	}
	// Before the sandbox is touched, as a terminal session asks.
	if err := m.sessionsOpen(); err != nil {
		return nil, err
	}
	// The name of this bridge, which HangUp ends it by.
	mark := randID("port_")
	spec := engine.ExecSpec{
		Argv: []string{guest.Path, "bridge", strconv.Itoa(port)},
		Env:  []string{SessionEnv + "=" + mark},
	}
	sh, err := m.openSession(ctx, id, mark, func(ctx context.Context, containerID string) (*engine.ExecStream, error) {
		return m.cfg.Engine.ExecPipes(ctx, containerID, spec)
	})
	if err != nil {
		return nil, err
	}
	b := &Bridge{sh: sh, port: port}
	if err := b.opened(ctx, m.bridgeWait); err != nil {
		// Nothing was handed over, so nothing will close this bridge: it is
		// closed here, and what the helper left in the sandbox is ended.
		b.Close()
		hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hangUpWait)
		herr := b.HangUp(hctx)
		cancel()
		if herr != nil {
			m.cfg.Log.Warn("a port bridge that could not be opened left a program running", "sandbox", id, "port", port, "error", herr)
		}
		return nil, err
	}
	m.cfg.Log.Info("a port bridge was opened in a sandbox", "id", id, "port", port)
	return b, nil
}

// opened reads the one line that the helper answers with and reports what
// it says. The bytes that came after the line, which the port sent, are
// kept for the first Read.
func (b *Bridge) opened(ctx context.Context, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	type answer struct {
		line string
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		line, err := b.answerLine()
		done <- answer{line, err}
	}()
	select {
	case a := <-done:
		return b.says(a.line, a.err)
	case <-ctx.Done():
		// The goroutine waits in the read of the stream, and the Close of
		// the caller frees it.
		return fmt.Errorf("the sandbox did not say whether port %d is open: %w", b.port, ctx.Err())
	}
}

// answerLine reads up to and including the newline of the helper's answer.
func (b *Bridge) answerLine() (string, error) {
	var line []byte
	buf := make([]byte, 512)
	for {
		n, err := b.read(buf)
		if i := bytes.IndexByte(buf[:n], '\n'); i >= 0 {
			b.rest = append(b.rest, buf[i+1:n]...)
			return string(line) + string(buf[:i]), nil
		}
		line = append(line, buf[:n]...)
		if err != nil {
			return string(line), err
		}
		if len(line) > maxBridgeAnswer {
			return "", fmt.Errorf("the sandbox answered more than %d bytes and no line", maxBridgeAnswer)
		}
	}
}

// says turns the helper's answer into the error that the API gives, or nil
// for a bridge that is open.
func (b *Bridge) says(line string, rerr error) error {
	word, detail, _ := strings.Cut(strings.TrimSpace(line), " ")
	switch {
	case word == guest.BridgeOK:
		return nil
	case word == guest.BridgeErr:
		return &BridgeError{Code: CodePortClosed, Message: fmt.Sprintf(
			"the sandbox could not reach port %d of its own loopback (%s); start the program that serves that port, and then open the bridge again", b.port, detail)}
	case line == "":
		// No answer line at all. A helper that knows the command answers
		// one, OK or ERR; a helper of a build before the bridge does not
		// know the command, writes that to its error output and answers
		// nothing. Anything else that answers nothing is a helper that
		// could not run: a sandbox at its limit of processes, a helper file
		// that is gone, an engine that could not start the exec. Such a
		// sandbox is not one to make again, so its own failure is what the
		// caller is told.
		if why := b.Ended(rerr); why != nil {
			return why
		}
		said := b.Stderr()
		if strings.Contains(said, guest.UnknownCommand) {
			return &BridgeError{Code: CodeHelperTooOld, Message: fmt.Sprintf(
				"the helper of this sandbox cannot reach a port of it: the sandbox was made by a daemon of an earlier build. Create the sandbox again, or make it again from a snapshot of it, and the daemon puts the helper of this build in it")}
		}
		detail := ""
		if said != "" {
			detail = fmt.Sprintf("; its helper wrote %q", said)
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			// The read of the answer is what went wrong, and it says what:
			// an answer longer than the bound of it, among others.
			return fmt.Errorf("the sandbox did not say whether port %d is open: %w%s", b.port, rerr, detail)
		}
		return fmt.Errorf("the sandbox did not say whether port %d is open: its helper answered nothing%s", b.port, detail)
	default:
		return fmt.Errorf("the sandbox answered %q, which is neither %s nor %s", line, guest.BridgeOK, guest.BridgeErr)
	}
}

// Read gives what the port sent. What the helper wrote to its error output
// is kept for the log and never given here: the client of a bridge gets the
// bytes of the port and nothing else.
//
// It ends with io.EOF once the port closed its side, and with ErrReset or
// ErrNotFound for a sandbox that was reset, killed or past its timeout.
func (b *Bridge) Read(p []byte) (int, error) {
	if len(b.rest) > 0 {
		n := copy(p, b.rest)
		b.rest = b.rest[n:]
		return n, nil
	}
	return b.read(p)
}

// read gives the next piece of the output of the helper, and keeps what the
// helper wrote to its error output for the log.
func (b *Bridge) read(p []byte) (int, error) {
	for {
		n, stderr, err := b.sh.Next(p)
		if stderr {
			b.keepErr(p[:n])
			n = 0
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
}

func (b *Bridge) keepErr(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := maxBridgeStderr - len(b.errs); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		b.errs = append(b.errs, p...)
	}
}

// Stderr is what the helper wrote to its error output, for the log of the
// daemon.
func (b *Bridge) Stderr() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.errs))
}

// Write sends bytes to the port.
func (b *Bridge) Write(p []byte) (int, error) { return b.sh.Write(p) }

// EndInput says that the client sends nothing more. The helper then closes
// the write side of its connection to the port, so the program in the
// sandbox reads the end of its input and can still answer.
func (b *Bridge) EndInput() error { return b.sh.EndInput() }

// Ended says whether the sandbox is what ended the bridge, and gives the
// reason where it is: ErrReset, ErrNotFound or ErrStopping. Nil means that
// the port, or the client, is what ended it. rerr is the error that ended
// the reading.
func (b *Bridge) Ended(rerr error) error { return b.sh.Ended(rerr) }

// Status gives the exit status of the helper. The caller asks for it once
// the output of the helper ended, which is when its process is ending.
//
// 0 is the one status that says that the program in the sandbox closed its
// side and that every byte of its answer is out: the helper ends with 0 for
// nothing else. Any other status is an end that the program did not make.
// The program reset its connection, the helper was killed inside the
// sandbox, or the container went: in each of those the record of the
// sandbox says nothing, because the daemon ended none of them.
func (b *Bridge) Status(ctx context.Context) (int, error) { return b.sh.Wait(ctx) }

// HangUp ends what the bridge left running in the sandbox. The caller calls
// it when the bridge ended and the helper in the sandbox did not: the
// client went away.
//
// The helper ends by itself where the program in the sandbox closes its
// side, or where the helper next writes to an output that is gone. It stays
// where neither happens, which is a program that holds the connection open
// and sends nothing, so the hangup is what ends it then.
func (b *Bridge) HangUp(ctx context.Context) error { return b.sh.HangUp(ctx) }

// Close ends the daemon's end of the bridge, and with it the lease on the
// sandbox. HangUp is what ends the helper in the sandbox.
func (b *Bridge) Close() error { return b.sh.Close() }

var _ io.ReadWriteCloser = (*Bridge)(nil)

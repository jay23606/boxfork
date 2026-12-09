package api

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"boxfork/internal/sandbox"
)

// A terminal session is the one route that is not a request and an answer.
// A terminal is two streams that last: the person types, and the program
// draws. So the daemon answers 101 and the connection becomes a stream of
// frames in both directions.
//
// A session runs with a terminal or without one, as "ssh" does with and
// without -t. A person at a terminal asks for one. A client whose own input
// is a pipe or a file asks for a session without one: the end of its input
// is then the end of the program's input, and not a character that only a
// terminal reads as one.
//
// One frame is a type byte, then the length of the payload as four bytes,
// biggest first, then the payload. Frames, and not the raw bytes, because
// the connection carries more than the terminal: the size of the terminal
// goes up it, and the exit code of the program comes down it.
//
// Errors before the upgrade are the normal errors of the API, with a status
// and a code. After the upgrade there is no status line left to send, so a
// client that breaks the protocol gets its connection closed and the daemon
// writes down why.

// ShellUpgrade is what the connection of a terminal session becomes.
const ShellUpgrade = "boxfork-shell"

// The types of frame of a terminal session.
const (
	// ShellData carries the bytes of the terminal: what the person typed on
	// the way up, what the terminal shows on the way down.
	ShellData byte = 0
	// ShellResize gives the new size of the terminal: the columns and then
	// the rows, each as two bytes, biggest first. It goes up only.
	ShellResize byte = 1
	// ShellExit gives the exit code of the program as four bytes, biggest
	// first. It goes down only, and it is the last frame of the session.
	ShellExit byte = 2
	// ShellErr carries what the program wrote to its error output. It goes
	// down only, and only in a session without a terminal: a terminal joins
	// the two outputs of a program into one stream.
	ShellErr byte = 3
	// ShellEndInput says that nothing more will be typed, so that a program
	// that reads its input sees an end of file. It goes up only, and it is
	// valid in both kinds of session. Without a terminal the daemon closes
	// the write half of its connection to the program. With a terminal
	// there is no input to close, so the daemon writes the character that a
	// terminal reads as the end of an input, once. Its payload is empty.
	ShellEndInput byte = 4
)

// shellHeader is the type byte and the four bytes of the length.
const shellHeader = 5

// MaxShellFrame bounds the payload of one frame. A terminal carries what a
// person types and what a program draws, so a frame is small; a larger one
// is a client that lost the protocol, and the daemon does not hold it in
// memory to find out.
const MaxShellFrame = 1 << 20

// WriteShellFrame writes one frame with a single Write call.
func WriteShellFrame(w io.Writer, typ byte, p []byte) error {
	if len(p) > MaxShellFrame {
		return fmt.Errorf("frame too large: %d bytes", len(p))
	}
	buf := make([]byte, shellHeader+len(p))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:shellHeader], uint32(len(p)))
	copy(buf[shellHeader:], p)
	_, err := w.Write(buf)
	return err
}

// ReadShellFrame reads one frame. A payload above MaxShellFrame is an error
// and nothing of it is read.
func ReadShellFrame(r io.Reader) (byte, []byte, error) {
	var hdr [shellHeader]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:shellHeader])
	if n > MaxShellFrame {
		return 0, nil, fmt.Errorf("frame too large: %d bytes, and the limit is %d", n, MaxShellFrame)
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return hdr[0], p, nil
}

type shellBody struct {
	// Argv is the program and its arguments. Empty starts the sandbox's own
	// shell. It is argv, and not cmd, because the exec route gives those two
	// names a meaning already: cmd is a line for a shell there, and argv is
	// the program with its arguments.
	Argv []string          `json:"argv"`
	Env  map[string]string `json:"env"`
	Cwd  string            `json:"cwd"`
	// TTY gives the program a terminal. Absent is a terminal, which is what
	// a person at one asks for; false is a session without one, for a
	// client whose own input is a pipe or a file.
	TTY  *bool `json:"tty"`
	Cols int   `json:"cols"`
	Rows int   `json:"rows"`
}

// terminal reports whether the session gets a terminal.
func (b shellBody) terminal() bool { return b.TTY == nil || *b.TTY }

// size turns the size of the request into the size of a terminal. Zero takes
// the usual size; anything a terminal cannot be is refused.
func (b shellBody) size() (cols, rows uint16, err error) {
	for name, v := range map[string]int{"cols": b.Cols, "rows": b.Rows} {
		if v < 0 || v > 0xffff {
			return 0, 0, &sandbox.InvalidError{Msg: fmt.Sprintf("%s is %d; the size of a terminal is from 1 to 65535", name, v)}
		}
	}
	return uint16(b.Cols), uint16(b.Rows), nil
}

// shellWait bounds the hangup that the daemon sends for a session whose
// client is gone.
const shellWait = 30 * time.Second

// shellStatus is how long the daemon waits for the engine to report the
// exit code once the stream of the session has ended. The engine can still
// report the process as running for a moment after that, and it is asked
// again every 20 ms, so this is short: the program is gone as far as the
// client is concerned, and the lease on the sandbox must not stay open for
// a status that does not come.
const shellStatus = 5 * time.Second

// shellLinger is how long the daemon reads away what a client sends after
// the exit frame, before it closes. See endStream.
const shellLinger = 10 * time.Second

// upgraded reports whether a request asks for the connection of a session
// of the kind that token names. The HTTP rules have it that Connection
// carries a list of tokens and that the case of neither header matters, so
// a proxy that adds its own token is still a request for the upgrade.
func upgraded(r *http.Request, token string) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), token) {
		return false
	}
	for _, token := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "Upgrade") {
			return true
		}
	}
	return false
}

func (s *Server) shell(w http.ResponseWriter, r *http.Request) error {
	// First of all, and before anything starts in the sandbox: the answer of
	// this route is the upgrade, and a client that did not ask for it cannot
	// read the frames that follow. Such a client must not be left with a
	// program in the sandbox that it cannot reach.
	if !upgraded(r, ShellUpgrade) {
		WriteError(w, http.StatusBadRequest, "upgrade_required",
			"a terminal session needs the headers \"Connection: Upgrade\" and \"Upgrade: "+ShellUpgrade+
				"\": the daemon answers 101 and the connection then carries the frames of the session in both directions")
		return nil
	}
	var body shellBody
	if err := decode(w, r, &body); err != nil {
		return err
	}
	cols, rows, err := body.size()
	if err != nil {
		return err
	}
	if !body.terminal() && (body.Cols != 0 || body.Rows != 0) {
		return &sandbox.InvalidError{Msg: "cols and rows are the size of a terminal, and this session asks for none (tty is false)"}
	}
	// Checked before the session starts: a program in the sandbox must not be
	// started for a connection that cannot be handed over.
	hj, ok := w.(http.Hijacker)
	if !ok {
		return errors.New("this server cannot hand over a connection, so it cannot open a terminal")
	}
	id := r.PathValue("id")
	sh, err := s.Manager.Shell(r.Context(), id, sandbox.ShellRequest{
		Argv: body.Argv, Env: body.Env, Cwd: body.Cwd,
		Terminal: body.terminal(), Cols: cols, Rows: rows,
	})
	if err != nil {
		return err
	}
	defer sh.Close()

	conn, buf, err := hj.Hijack()
	if err != nil {
		// Nothing was sent yet, but the connection is no longer the server's
		// to write an answer on either. The program is already in the
		// sandbox and nobody can reach it now, so it is ended.
		s.Log.Error("a terminal session could not take its connection", "id", id, "error", err)
		s.endSession(r, id, sh)
		return nil
	}
	defer conn.Close()
	// From here the connection is ours, so every failure is a closed
	// connection and a line in the log, never an answer.
	buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + ShellUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
	if err := buf.Flush(); err != nil {
		// The client never learned that the session started, so it will
		// never close it. The program in the sandbox is ended here.
		s.Log.Info("a terminal session could not answer the upgrade", "id", id, "error", err)
		s.endSession(r, id, sh)
		return nil
	}

	// What the person types, and the size of their terminal. The reader
	// keeps reading until the client's own side ends, also once the terminal
	// no longer takes what it sends: a connection the daemon stops reading
	// fills up, and a close while input is unread is a reset on the other
	// side. A reset drops what the client has not read, which is the end of
	// the output and the exit frame.
	reader := make(chan struct{})
	var clientLeft atomic.Bool
	go func() {
		defer close(reader)
		s.readShell(r, id, sh, buf)
		clientLeft.Store(true)
		// The person is gone, so the terminal has nobody left to draw to.
		sh.Close()
	}()

	// One goroutine sends the frames of the daemon: relay while the program
	// writes, and this one for the exit frame once relay has ended.
	send := func(typ byte, p []byte) error {
		if err := WriteShellFrame(buf, typ, p); err != nil {
			return err
		}
		return buf.Flush()
	}

	// What the program writes, in the order it wrote it. A terminal joins
	// its two outputs into one; a session without a terminal keeps them
	// apart, so each piece gets a frame of its own kind. One reader
	// carries both, so the last words of a program are out before anything
	// says how the program ended, and neither output can hold the other up.
	//
	// It ends when the program ends, when the sandbox goes, or when the
	// connection does.
	rerr, broke := relay(sh, send)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), shellWait)
	defer cancel()

	// The person is what ended when the connection broke under what the
	// terminal showed, or when their side of it ended.
	if broke || clientLeft.Load() {
		// There is nobody to tell how the program ended, and the program is
		// still in the sandbox. The engine keeps the terminal of the exec
		// open after this connection closes, so nothing in the sandbox sees
		// a hangup: the daemon sends it.
		if err := sh.HangUp(ctx); err != nil {
			s.Log.Warn("what a terminal session left running could not be ended", "id", id, "error", err)
		}
		return nil
	}
	if why := sh.Ended(rerr); why != nil {
		// The program is not what ended the session: the sandbox went with a
		// kill, a reset or its timeout, or the daemon is stopping and hung
		// the program up itself. Either way the engine has no exit status of
		// the program to give. The client learns from the end of the stream,
		// with no exit frame, that the session did not end on its own.
		s.Log.Info("a terminal session ended without the program", "id", id, "reason", why)
		return nil
	}
	if errors.Is(rerr, io.ErrUnexpectedEOF) {
		// The stream of the program did not end: it stopped in the middle of
		// a chunk. The daemon thus does not know how the program ended, and
		// it sends no exit frame: a status the engine still answers with is
		// the status of a program it lost sight of. The client learns from
		// the end of the stream that the session was cut short, and the
		// program that can still be in the sandbox is ended.
		//
		// Any other error is not a cut. An engine that closes its connection
		// when the program ends, with input of the client still unread,
		// gives a reset here, and that program has an exit status: the
		// engine is asked for it below, as after an end of the stream.
		s.Log.Info("a terminal session ended with its stream cut short", "id", id, "error", rerr)
		if err := sh.HangUp(ctx); err != nil {
			s.Log.Warn("what a terminal session left running could not be ended", "id", id, "error", err)
		}
		return nil
	}

	// The stream of a terminal carries no exit status, so the engine is asked
	// for it.
	status, cancelStatus := context.WithTimeout(ctx, shellStatus)
	code, err := sh.Wait(status)
	cancelStatus()
	if err != nil {
		// The program may still be running: it closed its outputs, or the
		// engine could not be asked. There is no status to send, and what
		// the session left is ended as it is for a client that went away.
		s.Log.Info("a terminal session ended without an exit status", "id", id, "error", err)
		if err := sh.HangUp(ctx); err != nil {
			s.Log.Warn("what a terminal session left running could not be ended", "id", id, "error", err)
		}
		return nil
	}
	// Without a deadline, as every other write to the client: a reader that
	// is slow is not a reader that is gone, and it must not lose the exit
	// status of its program. TCP keep-alive on the connection is what finds
	// a peer that is really gone.
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], uint32(int32(code)))
	if send(ShellExit, p[:]) != nil {
		return nil
	}
	s.endStream(conn, sh, reader)
	return nil
}

// relay reads what the program writes and sends it on as frames, each of
// the kind of the output it came from. It gives the error that ended the
// reading, and whether the sending is what broke.
func relay(sh *sandbox.Shell, send func(byte, []byte) error) (rerr error, broke bool) {
	out := make([]byte, 32<<10)
	for {
		n, stderr, err := sh.Next(out)
		if n > 0 {
			typ := ShellData
			if stderr {
				typ = ShellErr
			}
			if send(typ, out[:n]) != nil {
				return err, true
			}
		}
		if err != nil {
			return err, false
		}
	}
}

// endStream ends the connection of a session in an order that is not a
// reset. The write side is closed first, so the client reads the last of
// what the session carried and then the end of the stream. Then what the
// client still sends is read away until the client closes as well, because
// a close while input is unread is a reset on the other side, and a reset
// drops what the client has not read yet.
//
// session is the session itself: a terminal session or a port bridge.
func (s *Server) endStream(conn net.Conn, session io.Closer, reader <-chan struct{}) {
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		if err := cw.CloseWrite(); err != nil {
			// Over TLS this write is the goodbye of TLS, and a client that
			// does not get it reads the end of the stream as a reset: it
			// cannot tell this end from a daemon that was killed. The write
			// has 5 seconds in crypto/tls, so a client that reads nothing
			// for longer at the very end can miss it.
			s.Log.Info("the end of a stream could not be written", "error", err)
		}
	}
	// The program has ended and the last of what it sent is out, so nothing
	// waits for what the client still sends. The session is closed first: a
	// reader that waits in a write to a program that does not take its
	// input is freed by that, and the read deadline alone would not free
	// it.
	session.Close()
	// The reader is what reads the rest away. The deadline ends it for a
	// client that neither sends nor closes.
	conn.SetReadDeadline(time.Now().Add(shellLinger))
	<-reader
}

// endSession ends what a session left running in the sandbox. It is for a
// session whose client cannot be told anything: closing the daemon's end of
// the stream does not end the program, because the engine keeps the
// terminal of the exec open.
func (s *Server) endSession(r *http.Request, id string, sh *sandbox.Shell) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), shellWait)
	defer cancel()
	if err := sh.HangUp(ctx); err != nil {
		s.Log.Warn("what a terminal session left running could not be ended", "id", id, "error", err)
	}
}

// readShell carries the client's frames to the program until the client's
// own side of the connection ends: it closes, it breaks, or it sends
// something the daemon does not understand.
//
// The input of the program is a stream and nothing of it is dropped. One
// goroutine reads the frames and writes them, so a program that does not
// take its input stops the reading of the connection, the connection fills
// up, and the client waits, as it does with "ssh". The cost is that a
// resize waits behind unread input, and that a client which goes away is
// seen only when the program reads, writes or ends, or at the timeout of
// the sandbox.
//
// It reads on once the program is gone, because a close while input is
// unread is a reset on the other side, which drops what the client has not
// read yet.
func (s *Server) readShell(r *http.Request, id string, sh *sandbox.Shell, buf io.Reader) {
	// gone is set once the program no longer takes what is sent.
	gone := false
	for {
		typ, payload, err := ReadShellFrame(buf)
		if err != nil {
			// A client that closed, and a client that sent nothing more
			// before the linger of endStream ran out, are ordinary ends of
			// a session. The log says what is wrong, and not that.
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrDeadlineExceeded) && !errors.Is(err, net.ErrClosed) {
				s.Log.Info("the connection of a terminal session ended", "id", id, "error", err)
			}
			return
		}
		if gone {
			// Read and dropped: the connection must not fill up, and there
			// is no program left to carry this to.
			continue
		}
		switch typ {
		case ShellData:
			if _, err := sh.Write(payload); err != nil {
				// The program is gone, not the person.
				gone = true
			}
		case ShellEndInput:
			// After what came before it, so that a program reads every byte
			// of its input before the end of it.
			if err := sh.EndInput(); err != nil {
				// The program is gone, not the person, as it is for a data
				// frame. A script that ends with "exit" is gone before the
				// end of its input arrives, which is the usual end of such
				// a session and nothing to write down.
				gone = true
			}
		case ShellResize:
			if len(payload) != 4 {
				s.Log.Warn("a terminal session sent a size of the wrong length; the session is closed", "id", id, "bytes", len(payload))
				return
			}
			cols := binary.BigEndian.Uint16(payload[0:2])
			rows := binary.BigEndian.Uint16(payload[2:4])
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
			err := sh.Resize(ctx, cols, rows)
			cancel()
			if err != nil {
				s.Log.Info("the size of a terminal could not be set", "id", id, "error", err)
			}
		default:
			s.Log.Warn("a terminal session sent a frame of a type that is not known; the session is closed", "id", id, "type", typ)
			return
		}
	}
}

package api

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"boxfork/internal/sandbox"
)

// A terminal session is the one route that is not a request and an answer.
// A terminal is two streams that last: the person types, and the program
// draws. So the daemon answers 101 and the connection becomes a stream of
// frames in both directions.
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
	Cols int               `json:"cols"`
	Rows int               `json:"rows"`
}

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

// shellWait is how long the daemon waits for the engine to report the exit
// code once the terminal has ended.
const shellWait = 30 * time.Second

// upgraded reports whether a request asks for the connection of a session.
// The HTTP rules have it that Connection carries a list of tokens and that
// the case of neither header matters, so a proxy that adds its own token is
// still a request for the upgrade.
func upgraded(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), ShellUpgrade) {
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
	if !upgraded(r) {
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
	// Checked before the session starts: a program in the sandbox must not be
	// started for a connection that cannot be handed over.
	hj, ok := w.(http.Hijacker)
	if !ok {
		return errors.New("this server cannot hand over a connection, so it cannot open a terminal")
	}
	id := r.PathValue("id")
	sh, err := s.Manager.Shell(r.Context(), id, sandbox.ShellRequest{
		Argv: body.Argv, Env: body.Env, Cwd: body.Cwd, Cols: cols, Rows: rows,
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

	// What the person types, and the size of their terminal. The answer goes
	// to gone before the session closes, so that the end below can tell a
	// person who went away from a program that ended.
	gone := make(chan bool, 1)
	go func() {
		gone <- s.readShell(r, id, sh, buf)
		sh.Close()
	}()

	// What the terminal shows. It ends when the program ends, when the
	// sandbox goes, or when the connection does.
	broke := false
	out := make([]byte, 32<<10)
	for {
		n, rerr := sh.Read(out)
		if n > 0 {
			if WriteShellFrame(buf, ShellData, out[:n]) != nil || buf.Flush() != nil {
				broke = true
				break
			}
		}
		if rerr != nil {
			break
		}
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), shellWait)
	defer cancel()

	// left is true when the person is what ended: the connection broke
	// under what the terminal showed, or the reader of their frames stopped.
	left := broke
	select {
	case gave := <-gone:
		left = left || gave
	default:
		// The reader is still there, so the terminal is what ended.
	}
	if left {
		// The person is gone, so there is nobody to tell how the program
		// ended, and the program is still in the sandbox. The engine keeps
		// the terminal of the exec open after this connection closes, so
		// nothing in the sandbox sees a hangup: the daemon sends it.
		if err := sh.HangUp(ctx); err != nil {
			s.Log.Warn("what a terminal session left running could not be ended", "id", id, "error", err)
		}
		return nil
	}

	// The stream of a terminal carries no exit status, so the engine is asked
	// for it. A sandbox that was killed or reset has none to give: the client
	// then gets no exit frame, which is how it learns the session did not end
	// on its own.
	code, err := sh.Wait(ctx)
	if err != nil {
		s.Log.Info("a terminal session ended without an exit status", "id", id, "error", err)
		return nil
	}
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], uint32(int32(code)))
	if WriteShellFrame(buf, ShellExit, p[:]) == nil {
		buf.Flush()
	}
	return nil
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

// readShell carries the client's frames to the terminal until the client
// goes away or sends something the daemon does not understand.
//
// It reports whether the client is what ended. False means the terminal
// ended first, and then the program has its own end to report.
func (s *Server) readShell(r *http.Request, id string, sh *sandbox.Shell, buf io.Reader) bool {
	for {
		typ, payload, err := ReadShellFrame(buf)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				s.Log.Info("the connection of a terminal session ended", "id", id, "error", err)
			}
			return true
		}
		switch typ {
		case ShellData:
			if _, err := sh.Write(payload); err != nil {
				// The terminal is gone, not the person.
				return false
			}
		case ShellResize:
			if len(payload) != 4 {
				s.Log.Warn("a terminal session sent a size of the wrong length; the session is closed", "id", id, "bytes", len(payload))
				return true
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
			return true
		}
	}
}

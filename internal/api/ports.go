package api

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"boxfork/internal/sandbox"
)

// A port bridge is the second route that is not a request and an answer. A
// client asks for a port of a sandbox, the daemon answers 101, and the
// connection then carries the bytes of a TCP connection to that port, in
// both directions and with nothing of its own in them.
//
// Raw bytes, and not frames as a terminal session has (shell.go). A bridge
// carries one thing, which is the connection: there is no size of a
// terminal to send up it and no exit status to send down it. A client is a
// program that speaks whatever the port speaks, HTTP or a WebSocket or
// anything else, so each byte of its connection must arrive as it is.
//
// The daemon answers 101 only after the sandbox says that the port is open.
// So a client that asked for a port with nothing on it gets the ordinary
// JSON error of the API, with a status and a code, and never a connection
// that is handed over and then closed without a word.
//
// Errors before the upgrade are the normal errors of the API. After the
// upgrade there is no status line left to send, so a connection that ends
// is all the client gets, and the daemon writes down why. The one thing it
// can say in a stream of raw bytes is how the connection ends: a bridge
// that the program in the sandbox ended is an ordinary end of the stream,
// and a bridge that anything else ended is a reset. See resetStream.

// PortUpgrade is what the connection of a port bridge becomes.
const PortUpgrade = "boxfork-port"

// portPiece is how much of the bytes of the port the daemon carries at one
// time. It is the size that a session reads with as well.
const portPiece = 32 << 10

// portExitWait bounds the read of the helper's exit status. The output of
// the helper ended, so its process is ending and the engine answers at
// once; this is the bound for an engine that does not answer at all.
const portExitWait = 5 * time.Second

// portOf reads the port from the path. It is the port of a TCP connection
// and nothing else: the daemon starts nothing for a value that no port can
// be, so the client learns of its mistake and the sandbox is not touched.
func portOf(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != raw {
		return 0, &sandbox.InvalidError{Msg: fmt.Sprintf(
			"%q is not a port of a sandbox; a port is a whole number from 1 to 65535", raw)}
	}
	return n, nil
}

func (s *Server) port(w http.ResponseWriter, r *http.Request) error {
	// First of all, and before anything starts in the sandbox: the answer
	// of this route is the upgrade, and a client that did not ask for it
	// cannot read the bytes that follow.
	if !upgraded(r, PortUpgrade) {
		WriteError(w, http.StatusBadRequest, "upgrade_required",
			"a connection to a port of a sandbox needs the headers \"Connection: Upgrade\" and \"Upgrade: "+PortUpgrade+
				"\": the daemon answers 101 and the connection then carries the bytes of that port in both directions")
		return nil
	}
	// The route has no options at all, so a body with a field in it is a
	// client that means something the daemon does not do.
	var body struct{}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	port, err := portOf(r.PathValue("port"))
	if err != nil {
		return err
	}
	// Checked before the bridge opens: a helper in the sandbox must not be
	// started for a connection that cannot be handed over.
	hj, ok := w.(http.Hijacker)
	if !ok {
		return errors.New("this server cannot hand over a connection, so it cannot reach a port of a sandbox")
	}
	id := r.PathValue("id")
	b, err := s.Manager.Bridge(r.Context(), id, port)
	if err != nil {
		return err
	}
	defer b.Close()

	conn, buf, err := hj.Hijack()
	if err != nil {
		// Nothing was sent yet, but the connection is no longer the
		// server's to write an answer on either. The helper is already in
		// the sandbox and nobody can reach it now, so it is ended.
		s.Log.Error("a port bridge could not take its connection", "id", id, "port", port, "error", err)
		s.endBridge(r.Context(), id, port, b)
		return nil
	}
	defer conn.Close()
	// From here the connection is ours, so every failure is a closed
	// connection and a line in the log, never an answer.
	buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + PortUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
	if err := buf.Flush(); err != nil {
		// The client never learned that the bridge was open, so it will
		// never close it. The helper in the sandbox is ended here.
		s.Log.Info("a port bridge could not answer the upgrade", "id", id, "port", port, "error", err)
		s.endBridge(r.Context(), id, port, b)
		return nil
	}

	// What the client sends, on its way to the port. One goroutine reads
	// the connection and writes it, so a program that does not take what it
	// is sent stops the reading, the connection fills up, and the client
	// waits, as it does for a terminal session.
	reader := make(chan struct{})
	var clientLeft atomic.Bool
	go func() {
		defer close(reader)
		// The reader of the hijacked connection, and not the connection
		// itself: it can already hold bytes that the client sent with its
		// request.
		if s.readPort(id, port, b, buf) {
			clientLeft.Store(true)
			// There is nobody left to give the bytes of the port to.
			b.Close()
		}
	}()

	// What the port sent, on its way to the client.
	rerr, broke := pump(b, buf)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), shellWait)
	defer cancel()
	switch why := b.Ended(rerr); {
	case broke || clientLeft.Load():
		// The client is gone and the helper can still be in the sandbox: it
		// waits in its read of the port, and only a signal ends it then.
		s.endBridge(ctx, id, port, b)
	case why != nil:
		// The port is not what ended the bridge: the sandbox went with a
		// kill, a reset or its timeout, or the daemon is stopping and ended
		// the helper itself. The client gets a reset, so that it does not
		// read what it has as a whole answer.
		s.Log.Info("a port bridge ended without the port", "id", id, "port", port, "reason", why)
		s.resetStream(conn, id, port)
	case errors.Is(rerr, io.EOF) && s.portEndedWell(ctx, id, port, b):
		// The program in the sandbox closed its side, and the helper left
		// with it. The client gets the end of the connection in an order
		// that is not a reset, so the last bytes of the port reach it.
		s.endStream(conn, b, reader)
	case errors.Is(rerr, io.EOF):
		// The output of the helper ended, but not because the program
		// closed its side: it reset its connection, the helper was killed
		// inside the sandbox, or the container went. What the client has is
		// not a whole answer.
		s.resetStream(conn, id, port)
	default:
		// The stream of the helper did not end: it stopped in the middle,
		// so what the client has is not a whole answer either. The helper
		// can still be in the sandbox.
		s.Log.Info("a port bridge ended with its stream cut short", "id", id, "port", port, "error", rerr)
		s.resetStream(conn, id, port)
		s.endBridge(ctx, id, port, b)
	}
	if msg := b.Stderr(); msg != "" {
		// The error output of the helper is for this log and never for the
		// client: the client of a bridge gets the bytes of the port.
		s.Log.Info("the helper of a port bridge wrote to its error output", "id", id, "port", port, "message", msg)
	}
	return nil
}

// portEndedWell says whether the end of the helper's output is the end of
// the stream of the program in the sandbox.
//
// The exit status of the helper is what says it. The record of the sandbox
// says nothing about these ends, because the daemon made none of them: a
// program that reset its connection, a helper that was killed inside the
// sandbox by the memory killer or by a signal, and a container that died by
// itself all end the output of the helper while the sandbox is a sandbox
// that runs. The helper ends with 0 for one thing only, which is the end of
// the port's own stream, so a status of 0 is the signal and every other
// status is a bridge that did not end on its own.
//
// A status that cannot be read is not an ordinary end either: the daemon
// cannot say that the answer is whole, so it says the other thing.
func (s *Server) portEndedWell(ctx context.Context, id string, port int, b *sandbox.Bridge) bool {
	wctx, cancel := context.WithTimeout(ctx, portExitWait)
	defer cancel()
	status, err := b.Status(wctx)
	switch {
	case err != nil:
		s.Log.Info("the exit status of the helper of a port bridge could not be read",
			"id", id, "port", port, "error", err)
		return false
	case status != 0:
		s.Log.Info("the helper of a port bridge ended with a status of its own",
			"id", id, "port", port, "status", status)
		return false
	}
	return true
}

// pump gives the bytes of the port to the client. It gives the error that
// ended the reading, and whether the sending is what broke.
func pump(b *sandbox.Bridge, to interface {
	io.Writer
	Flush() error
}) (rerr error, broke bool) {
	out := make([]byte, portPiece)
	for {
		n, err := b.Read(out)
		if n > 0 {
			if _, werr := to.Write(out[:n]); werr != nil {
				return err, true
			}
			if ferr := to.Flush(); ferr != nil {
				return err, true
			}
		}
		if err != nil {
			return err, false
		}
	}
}

// readPort carries what the client sends to the port in the sandbox. It
// reports whether the client is what ended.
//
// The end of what the client sends is the end of the input of the program
// in the sandbox, and not the end of the bridge: the helper closes the
// write side of its connection to the port and the program can still
// answer. A client that is really gone is thus found when the daemon next
// writes to it, or at the timeout of the sandbox, as it is for a terminal
// session.
//
// It reads on once the program is gone, as readShell does, because a close
// while input is unread is a reset on the other side, which drops what the
// client has not read yet; and a daemon that stopped reading would fill the
// connection up and leave the client waiting in its write.
func (s *Server) readPort(id string, port int, b *sandbox.Bridge, from io.Reader) (left bool) {
	// gone is set once the program no longer takes what is sent.
	gone := false
	in := make([]byte, portPiece)
	for {
		n, rerr := from.Read(in)
		if n > 0 && !gone {
			if _, werr := b.Write(in[:n]); werr != nil {
				// The helper is gone, not the client. What the client sends
				// now is read and dropped, and the other direction is what
				// ends the bridge.
				gone = true
			}
		}
		if rerr == nil {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if !gone {
				// The helper that is gone is the usual end of a bridge whose
				// program closed its side first, and nothing to write down.
				b.EndInput()
			}
			return false
		}
		if gone || errors.Is(rerr, os.ErrDeadlineExceeded) || errors.Is(rerr, net.ErrClosed) {
			// The bridge is ending: a client that sent nothing more before
			// the linger of endStream ran out, and a connection that this
			// daemon closed, are ordinary ends of a bridge.
			return false
		}
		// The connection of the client broke.
		s.Log.Info("the connection of a port bridge ended", "id", id, "port", port, "error", rerr)
		return true
	}
}

// resetStream ends the connection of a bridge with a reset.
//
// A bridge carries the bytes of the port and nothing of its own, so the end
// of the connection is the whole of what the daemon can still say. An
// ordinary close says what the end of the program's own stream says, and a
// client that reads to the end of a stream would read a part of an answer
// as the whole of it. A reset says the other thing: this bridge did not end
// on its own. The cost is that bytes the client has not read yet go with
// the reset, and those are the end of an answer that is cut short anyway.
func (s *Server) resetStream(conn net.Conn, id string, port int) {
	under := conn
	if tc, ok := conn.(*tls.Conn); ok {
		// The close of a connection of TLS writes the goodbye of TLS first,
		// and a client reads that as an ordinary end of its stream. The
		// connection under TLS is what closes here, so the reset is what
		// arrives.
		under = tc.NetConn()
	}
	if linger, ok := under.(interface{ SetLinger(int) error }); ok {
		if err := linger.SetLinger(0); err != nil {
			s.Log.Warn("a port bridge could not be ended with a reset", "id", id, "port", port, "error", err)
		}
	}
	under.Close()
}

// endBridge ends what a bridge left running in the sandbox. It is for a
// bridge whose client cannot be told anything: closing the daemon's end of
// the stream does not always end the helper, because the helper waits in
// its read of the port.
func (s *Server) endBridge(ctx context.Context, id string, port int, b *sandbox.Bridge) {
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shellWait)
	defer cancel()
	if err := b.HangUp(hctx); err != nil {
		s.Log.Warn("what a port bridge left running could not be ended", "id", id, "port", port, "error", err)
	}
}

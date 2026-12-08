package api

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"boxfork/internal/engine"
)

// endingEngine is the least of an engine for a session without a terminal.
// Its program writes one chunk, waits until input of the client is at the
// engine, reads only one byte of it, and ends with code 3.
//
// halfClose says how the engine ends the stream of the exec:
//   - true: it closes only the half it writes on and keeps the connection,
//     as Docker does;
//   - false: it closes the connection, as Podman does. The input that the
//     engine did not read then makes the close a reset on the daemon's side.
func endingEngine(t *testing.T, halfClose bool) *engine.Docker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	keep := make(chan struct{})
	t.Cleanup(func() { close(keep) })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec") && r.Method == http.MethodPost:
			io.WriteString(w, `{"Id":"e1"}`)
		case strings.HasSuffix(r.URL.Path, "/start"):
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			rw.WriteString("HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			rw.Flush()
			frame := make([]byte, 8, 8+5)
			frame[0] = 1
			binary.BigEndian.PutUint32(frame[4:], 5)
			conn.Write(append(frame, "ready"...))
			// The program ends when input is at the engine, and it leaves
			// all but one byte of that input unread. The read is from the
			// connection itself: a buffered reader would take all the input
			// out of the socket, and the close would then be no reset.
			if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
				conn.Close()
				return
			}
			if halfClose {
				conn.(*net.TCPConn).CloseWrite()
				<-keep
			}
			conn.Close()
		case strings.HasSuffix(r.URL.Path, "/json"):
			io.WriteString(w, `{"Running":false,"ExitCode":3}`)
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

// A program that ends before it has read all of its input, as in
// "yes | boxfork shell sbx -- head -1", has an exit status. The client gets
// that status whichever way the engine closes the stream of the exec, and
// the daemon sends no hangup for a program that ended on its own.
func TestAProgramThatEndsWithInputUnreadKeepsItsExitStatus(t *testing.T) {
	for _, tc := range []struct {
		what      string
		halfClose bool
	}{
		{"the engine closes the half it writes on", true},
		{"the engine closes the connection", false},
	} {
		t.Run(tc.what, func(t *testing.T) {
			c := newServer(t, nil)
			sb := c.create(nil)
			d := endingEngine(t, tc.halfClose)
			c.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
				s, err := d.ExecPipes(context.Background(), "c1", spec)
				if err != nil {
					t.Error(err)
					return nil
				}
				return s
			}
			s := c.openTerm(sb.ID, map[string]any{"tty": false})
			if got := s.awaitShown("ready"); got != "ready" {
				t.Fatalf("the program showed %q", got)
			}
			s.typeIn("one line that the program does not read\n")
			for {
				typ, p, err := s.next("the exit frame")
				if err != nil {
					t.Fatalf("the session ended with no exit frame: %v; hangups sent: %d", err, len(c.eng.HangUps()))
				}
				if typ != ShellExit {
					continue
				}
				if code := int32(binary.BigEndian.Uint32(p)); code != 3 {
					t.Fatalf("exit %d, want 3", code)
				}
				if n := len(c.eng.HangUps()); n != 0 {
					t.Fatalf("%d hangups for a program that ended on its own, want 0", n)
				}
				return
			}
		})
	}
}

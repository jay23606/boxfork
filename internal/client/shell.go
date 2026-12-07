package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"boxfork/internal/api"
)

// ShellOptions describes a session to open. The zero value starts the
// sandbox's own shell on a terminal of the usual size.
type ShellOptions struct {
	// Argv is the program and its arguments. Empty starts the sandbox's own
	// shell.
	Argv []string `json:"argv,omitempty"`
	// Env are environment variables on top of the sandbox's own.
	Env map[string]string `json:"env,omitempty"`
	Cwd string            `json:"cwd,omitempty"`
	// TTY gives the program a terminal. Nil, the daemon's default, is a
	// terminal. False is a session without one: the two outputs of the
	// program then stay apart, and the end of the input is an end of file
	// and not a character. A client whose own input is a pipe or a file
	// asks for that.
	TTY *bool `json:"tty,omitempty"`
	// Cols and Rows are the size of the terminal in characters. Zero takes
	// the daemon's usual size. A session without a terminal has no size.
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
}

// ErrShellCutShort means a session ended before the daemon said how the
// program ended. The sandbox was killed, reset or past its timeout, or the
// connection broke.
var ErrShellCutShort = errors.New("the terminal session ended before the program did; the sandbox may have been killed, reset or past its timeout")

// Shell is an open session in a sandbox. Read gives what the program wrote
// to its output, Errs what it wrote to its error output, and Write sends
// what the person types. The caller closes it.
//
// Read and Errs come from one connection, so a caller that reads only one
// of them stops the other. A caller that wants both reads each in a
// goroutine of its own.
type Shell struct {
	conn io.ReadWriteCloser

	// write guards the connection: typing, a resize and the end of the
	// input come from different places at the same time.
	write sync.Mutex

	// out and errs are what the program wrote, and what it wrote to its
	// error output. One goroutine fills both from the frames.
	out  *io.PipeReader
	errs *io.PipeReader

	// terminal says whether the program of the session runs on a terminal:
	// what this client asked the daemon for.
	terminal bool

	mu sync.Mutex
	// exit is the program's exit code once the exit frame arrived.
	exit *int
}

// Shell opens a session in a sandbox and starts a program in it. The daemon
// hands the connection over, so ctx bounds only the opening: the session
// then lasts until it is closed.
func (c *Client) Shell(ctx context.Context, id string, opts ShellOptions) (*Shell, error) {
	raw, err := json.Marshal(opts)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.URL+sb(id)+"/shell", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", api.ShellUpgrade)
	res, err := c.upgrading().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the boxfork daemon at %s could not be reached (%w); is \"boxfork serve\" running?", c.URL, unwrapURL(err))
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		defer res.Body.Close()
		return nil, answerErr(res)
	}
	conn, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		res.Body.Close()
		return nil, errors.New("the daemon answered 101 but did not hand the connection over")
	}
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	s := &Shell{conn: conn, out: outR, errs: errR, terminal: opts.TTY == nil || *opts.TTY}
	go s.read(bufio.NewReaderSize(conn, 64<<10), outW, errW)
	return s, nil
}

// read carries the daemon's frames to the two outputs, until the exit frame
// or the end of the connection. The pipes have no buffer of their own, so a
// program that writes faster than the caller reads is slowed down, as it is
// by a terminal nobody reads.
func (s *Shell) read(br *bufio.Reader, out, errs *io.PipeWriter) {
	for {
		typ, payload, err := api.ReadShellFrame(br)
		if err != nil {
			out.CloseWithError(ErrShellCutShort)
			errs.CloseWithError(ErrShellCutShort)
			return
		}
		switch typ {
		case api.ShellData:
			if _, err := out.Write(payload); err != nil {
				errs.CloseWithError(err)
				return
			}
		case api.ShellErr:
			if _, err := errs.Write(payload); err != nil {
				out.CloseWithError(err)
				return
			}
		case api.ShellExit:
			if len(payload) != 4 {
				err := fmt.Errorf("the daemon sent an exit code of %d bytes, not 4", len(payload))
				out.CloseWithError(err)
				errs.CloseWithError(err)
				return
			}
			code := int(int32(binary.BigEndian.Uint32(payload)))
			s.mu.Lock()
			s.exit = &code
			s.mu.Unlock()
			// The exit frame is the last one, so both outputs end here.
			out.Close()
			errs.Close()
			return
		}
		// A frame of a type this build does not know is from a newer daemon.
	}
}

// Read gives what the program wrote to its output, and what the terminal
// shows in a session that has one. It ends with io.EOF once the program has
// ended and the daemon has said with which code, and with ErrShellCutShort
// when the session ended before that.
func (s *Shell) Read(p []byte) (int, error) { return s.out.Read(p) }

// Errs gives what the program wrote to its error output. It ends as Read
// does. In a session with a terminal it holds nothing: a terminal joins the
// two outputs of a program into Read.
func (s *Shell) Errs() io.Reader { return s.errs }

// Write sends what the person typed. The bytes of a key that ends a program,
// such as Ctrl-C, are among them: the terminal in the sandbox turns them
// into the signal.
func (s *Shell) Write(p []byte) (int, error) {
	if err := s.frame(api.ShellData, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// eof is the end-of-file character, Ctrl-D.
const eof = 0x04

// EndInput says that nothing more will be typed.
//
// In a session without a terminal the program then reads an end of file, as
// a program whose input is a pipe does when the pipe reaches its end. In a
// session with a terminal there is no input to close, so this sends the
// end-of-file character, which is what a person presses to end a shell: the
// terminal in the sandbox is what reads it as the end of an input.
func (s *Shell) EndInput() error {
	if s.terminal {
		return s.frame(api.ShellData, []byte{eof})
	}
	return s.frame(api.ShellEndInput, nil)
}

// Resize tells the daemon the new size of the terminal in characters. The
// program in the sandbox gets SIGWINCH.
func (s *Shell) Resize(cols, rows uint16) error {
	var p [4]byte
	binary.BigEndian.PutUint16(p[0:2], cols)
	binary.BigEndian.PutUint16(p[2:4], rows)
	return s.frame(api.ShellResize, p[:])
}

func (s *Shell) frame(typ byte, p []byte) error {
	s.write.Lock()
	defer s.write.Unlock()
	// A frame of the protocol must arrive whole, so a payload larger than
	// one frame goes as several.
	for {
		part := p
		if len(part) > api.MaxShellFrame {
			part = part[:api.MaxShellFrame]
		}
		if err := api.WriteShellFrame(s.conn, typ, part); err != nil {
			return err
		}
		if p = p[len(part):]; len(p) == 0 {
			return nil
		}
	}
}

// ExitCode is the exit code of the program, and whether the daemon gave one.
// It gives none for a session that was cut short. The caller reads it once
// Read has ended.
func (s *Shell) ExitCode() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exit == nil {
		return 0, false
	}
	return *s.exit, true
}

// Close ends the session. The program in the sandbox ends with it.
func (s *Shell) Close() error { return s.conn.Close() }

var _ io.ReadWriteCloser = (*Shell)(nil)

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

// ShellOptions describes a terminal session to open. The zero value starts
// the sandbox's own shell on a terminal of the usual size.
type ShellOptions struct {
	// Argv is the program and its arguments. Empty starts the sandbox's own
	// shell.
	Argv []string `json:"argv,omitempty"`
	// Env are environment variables on top of the sandbox's own.
	Env map[string]string `json:"env,omitempty"`
	Cwd string            `json:"cwd,omitempty"`
	// Cols and Rows are the size of the terminal in characters. Zero takes
	// the daemon's usual size.
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
}

// ErrShellCutShort means a session ended before the daemon said how the
// program ended. The sandbox was killed, reset or past its timeout, or the
// connection broke.
var ErrShellCutShort = errors.New("the terminal session ended before the program did; the sandbox may have been killed, reset or past its timeout")

// Shell is an open terminal in a sandbox. Read gives what the terminal
// shows and Write sends what the person types. The caller closes it.
type Shell struct {
	conn io.ReadWriteCloser
	br   *bufio.Reader

	// write guards the connection: typing, a resize and the end of the input
	// come from different places at the same time.
	write sync.Mutex

	// left is what a data frame held and the caller has not read yet.
	left []byte
	// exit is the program's exit code once the exit frame arrived.
	exit *int
	// ended is the error every later read gives.
	ended error
}

// Shell opens a terminal in a sandbox and starts a program on it. The daemon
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
	return &Shell{conn: conn, br: bufio.NewReaderSize(conn, 64<<10)}, nil
}

// Read gives what the terminal shows. It ends with io.EOF once the program
// has ended and the daemon has said with which code, and with
// ErrShellCutShort when the session ended before that.
func (s *Shell) Read(p []byte) (int, error) {
	for len(s.left) == 0 {
		if s.ended != nil {
			return 0, s.ended
		}
		typ, payload, err := api.ReadShellFrame(s.br)
		if err != nil {
			s.ended = ErrShellCutShort
			return 0, s.ended
		}
		switch typ {
		case api.ShellData:
			s.left = payload
		case api.ShellExit:
			if len(payload) != 4 {
				s.ended = fmt.Errorf("the daemon sent an exit code of %d bytes, not 4", len(payload))
				return 0, s.ended
			}
			code := int(int32(binary.BigEndian.Uint32(payload)))
			s.exit, s.ended = &code, io.EOF
			return 0, io.EOF
		}
		// A frame of a type this build does not know is from a newer daemon.
	}
	n := copy(p, s.left)
	s.left = s.left[n:]
	return n, nil
}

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

// EndInput says that nothing more will be typed. A terminal has no second
// stream to close, so this sends the end-of-file character, which is what a
// person presses to end a shell. A client whose own input is a pipe calls it
// when the pipe reaches its end.
func (s *Shell) EndInput() error { return s.frame(api.ShellData, []byte{eof}) }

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
// It gives none for a session that was cut short.
func (s *Shell) ExitCode() (int, bool) {
	if s.exit == nil {
		return 0, false
	}
	return *s.exit, true
}

// Close ends the session. The program in the sandbox ends with it.
func (s *Shell) Close() error { return s.conn.Close() }

var _ io.ReadWriteCloser = (*Shell)(nil)

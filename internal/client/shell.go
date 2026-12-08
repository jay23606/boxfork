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

// Shell is an open session in a sandbox. Next gives what the program
// wrote, and Write sends what the person types. The caller closes it.
//
// One connection carries both outputs of the program, so Next gives them
// as the program wrote them, each piece with the output it came from. One
// caller reads them: Next and ExitCode are not for two goroutines.
type Shell struct {
	conn io.ReadWriteCloser
	// br reads the frames of the daemon. The caller of Next is the only
	// reader of it.
	br *bufio.Reader

	// write guards the connection: typing, a resize and the end of the
	// input come from different places at the same time.
	write sync.Mutex

	// terminal says whether the program of the session runs on a terminal:
	// what this client asked the daemon for.
	terminal bool

	// exit is the program's exit code once the exit frame arrived, which is
	// the last frame of a session.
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
	return &Shell{conn: conn, br: bufio.NewReaderSize(conn, 64<<10), terminal: opts.TTY == nil || *opts.TTY}, nil
}

// Next gives the next piece of what the program wrote, and whether the
// program wrote it to its error output. In a session with a terminal there
// is one output: a terminal joins the two of a program.
//
// It ends with io.EOF once the program has ended and the daemon has said
// with which code, and with ErrShellCutShort when the session ended before
// that. The caller does the writing of each piece, so a write of its own
// that fails ends nothing but its own work.
func (s *Shell) Next() (p []byte, stderr bool, err error) {
	if s.exit != nil {
		// The exit frame is the last frame of a session.
		return nil, false, io.EOF
	}
	for {
		typ, payload, err := api.ReadShellFrame(s.br)
		if err != nil {
			return nil, false, ErrShellCutShort
		}
		switch typ {
		case api.ShellData:
			return payload, false, nil
		case api.ShellErr:
			return payload, true, nil
		case api.ShellExit:
			if len(payload) != 4 {
				return nil, false, fmt.Errorf("the daemon sent an exit code of %d bytes, not 4", len(payload))
			}
			code := int(int32(binary.BigEndian.Uint32(payload)))
			s.exit = &code
			return nil, false, io.EOF
		}
		// A frame of a type this build does not know is from a newer daemon.
	}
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
// Next has ended.
func (s *Shell) ExitCode() (int, bool) {
	if s.exit == nil {
		return 0, false
	}
	return *s.exit, true
}

// Close ends the session. The program in the sandbox ends with it.
func (s *Shell) Close() error { return s.conn.Close() }

var _ io.WriteCloser = (*Shell)(nil)

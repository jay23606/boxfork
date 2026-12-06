package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// FSError is a file operation the sandbox refused, with one of the guest
// package's error codes.
type FSError struct {
	Code    string
	Message string
}

func (e *FSError) Error() string { return e.Message }

// fsOp starts one file operation and returns its stream with the answer line
// not yet read.
func (m *Manager) fsOp(ctx context.Context, id string, spec guest.FSSpec) (*engine.ExecStream, *bufio.Reader, error) {
	if spec.Path == "" {
		return nil, nil, invalid("path is required")
	}
	l, err := m.use(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	stream, err := m.cfg.Engine.Exec(ctx, l.containerID, engine.ExecSpec{Argv: []string{guest.Path, "fs", guest.EncodeFSSpec(spec)}})
	if err != nil {
		l.done()
		return nil, nil, m.leaseErr(l, err)
	}
	l.attach(stream)
	return stream, bufio.NewReaderSize(stream.Stdout, 64<<10), nil
}

// CodeTooLarge is the FSError code for an answer over maxAnswer.
const CodeTooLarge = "too_large"

// maxAnswer bounds the helper's answer line. What sends it runs inside the
// sandbox, where the code under test can replace it, so the daemon reads no
// more than this on its word. A directory listing is the one long answer.
const maxAnswer = 32 << 20

var errAnswerTooLarge = errors.New("answer too large")

// readLine reads up to and including a newline, giving up past limit bytes.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(chunk) > limit {
			return nil, errAnswerTooLarge
		}
		line = append(line, chunk...)
		if err == nil {
			return line, nil
		}
		if err != bufio.ErrBufferFull {
			return nil, err
		}
	}
}

// answer reads the helper's answer line.
func answer(stream *engine.ExecStream, r *bufio.Reader) (guest.FSHeader, error) {
	line, err := readLine(r, maxAnswer)
	if err == errAnswerTooLarge {
		return guest.FSHeader{}, &FSError{Code: CodeTooLarge, Message: fmt.Sprintf("the sandbox's answer is over %d MiB; a directory with that many entries cannot be listed in one call", maxAnswer>>20)}
	}
	if errors.Is(err, ErrReset) {
		return guest.FSHeader{}, ErrReset
	}
	if err != nil {
		msg := "the file operation's connection to the sandbox was lost"
		if detail := stream.Stderr(); detail != "" {
			msg += ": " + detail
		}
		return guest.FSHeader{}, errors.New(msg)
	}
	var h guest.FSHeader
	if err := json.Unmarshal(line, &h); err != nil {
		return guest.FSHeader{}, fmt.Errorf("bad answer from the sandbox helper: %w", err)
	}
	if !h.OK {
		return h, &FSError{Code: h.Code, Message: h.Message}
	}
	if h.Size < 0 {
		return guest.FSHeader{}, errors.New("bad answer from the sandbox helper: negative size")
	}
	return h, nil
}

// simple runs a file operation that has no body in either direction.
func (m *Manager) simple(ctx context.Context, id string, spec guest.FSSpec) (guest.FSHeader, error) {
	stream, r, err := m.fsOp(ctx, id, spec)
	if err != nil {
		return guest.FSHeader{}, err
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()
	return answer(stream, r)
}

// FileReader is an open file of a sandbox.
type FileReader struct {
	io.Reader
	// Mode is the file's permission bits.
	Mode   uint32
	stream *engine.ExecStream
	stop   func() bool
}

func (f *FileReader) Close() error {
	f.stop()
	return f.stream.Close()
}

// ReadFile opens a file in a sandbox. The caller must close the reader.
func (m *Manager) ReadFile(ctx context.Context, id, path string) (*FileReader, int64, error) {
	stream, r, err := m.fsOp(ctx, id, guest.FSSpec{Op: "read", Path: path})
	if err != nil {
		return nil, 0, err
	}
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	h, err := answer(stream, r)
	if err != nil {
		stop()
		stream.Close()
		return nil, 0, err
	}
	return &FileReader{Reader: io.LimitReader(r, h.Size), Mode: h.Mode, stream: stream, stop: stop}, h.Size, nil
}

// WriteFile replaces a file in a sandbox with the contents of body, creating
// its directories. A mode of zero keeps the file's mode, or gives a new file
// 0644. The file appears whole or not at all.
func (m *Manager) WriteFile(ctx context.Context, id, path string, mode uint32, body io.Reader) (int64, error) {
	stream, r, err := m.fsOp(ctx, id, guest.FSSpec{Op: "write", Path: path, Mode: mode})
	if err != nil {
		return 0, err
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()

	buf := make([]byte, 256<<10)
	for {
		// Plain Read, not ReadFull: an upload cut short must stay an error,
		// and ReadFull would report it the same way as a clean short read.
		n, rerr := body.Read(buf)
		if n > 0 {
			if werr := guest.WriteFrame(stream.Stdin, guest.FrameStdin, buf[:n]); werr != nil {
				// The helper has gone; its answer, if any, says why.
				if _, aerr := answer(stream, r); aerr != nil {
					return 0, aerr
				}
				return 0, werr
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			// Closing without the end marker makes the helper discard the
			// partial file.
			return 0, fmt.Errorf("reading the upload: %w", rerr)
		}
	}
	if err := guest.WriteFrame(stream.Stdin, guest.FrameStdinEOF, nil); err != nil {
		if _, aerr := answer(stream, r); aerr != nil {
			return 0, aerr
		}
		return 0, err
	}
	h, err := answer(stream, r)
	if err != nil {
		return 0, err
	}
	return h.Size, nil
}

// Stat describes one path, without following a final symlink.
func (m *Manager) Stat(ctx context.Context, id, path string) (guest.Entry, error) {
	h, err := m.simple(ctx, id, guest.FSSpec{Op: "stat", Path: path})
	if err != nil {
		return guest.Entry{}, err
	}
	if h.Entry == nil {
		return guest.Entry{}, errors.New("bad answer from the sandbox helper: no entry")
	}
	return *h.Entry, nil
}

// ListDir lists a directory.
func (m *Manager) ListDir(ctx context.Context, id, path string) ([]guest.Entry, error) {
	h, err := m.simple(ctx, id, guest.FSSpec{Op: "list", Path: path})
	if err != nil {
		return nil, err
	}
	if h.Entries == nil {
		h.Entries = []guest.Entry{}
	}
	return h.Entries, nil
}

// Mkdir creates a directory and any missing parents.
func (m *Manager) Mkdir(ctx context.Context, id, path string) error {
	_, err := m.simple(ctx, id, guest.FSSpec{Op: "mkdir", Path: path})
	return err
}

// Remove deletes a file, or a directory and everything in it.
func (m *Manager) Remove(ctx context.Context, id, path string) error {
	_, err := m.simple(ctx, id, guest.FSSpec{Op: "remove", Path: path})
	return err
}

// Rename moves a file or directory, creating the target's directories.
func (m *Manager) Rename(ctx context.Context, id, from, to string) error {
	if to == "" {
		return invalid("a rename needs a target path")
	}
	_, err := m.simple(ctx, id, guest.FSSpec{Op: "rename", Path: from, To: to})
	return err
}

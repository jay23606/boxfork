// Package guest is the helper that runs inside every sandbox.
//
// The daemon never opens a network connection to a sandbox. Each operation is
// one exec of this helper, and the two sides talk over that exec's stdio:
//
//	guest init          PID 1: reap zombies, exit on SIGTERM
//	guest run           run a command; framed stdio both ways
//	guest serve         run many commands over one connection
//	guest fs  <spec>    one filesystem operation
//	guest dial <port>   pipe stdio to a TCP port inside the sandbox
//	guest listen <port> take connections on a port until stdin ends
//	guest bridge <port> carry one connection to a loopback port of the sandbox
//	guest hangup <mark>  end a terminal session that a client left
//
// That keeps a sandbox controllable with networking disabled, and means an
// idle sandbox runs nothing but a sleeping PID 1. The one exception is `guest
// serve`, which the daemon keeps open while commands follow one another and
// closes when they stop.
package guest

import (
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"time"
)

// Path is where the daemon installs the helper inside a sandbox.
const Path = "/.boxfork/guest"

// Frame types. Daemon to guest frames are below 0x10, guest to daemon above.
const (
	FrameSpec     byte = 0x01 // JSON RunSpec; must be the first frame of `run`
	FrameStdin    byte = 0x02 // bytes for the process's stdin (or a file body)
	FrameStdinEOF byte = 0x03 // close stdin (or end of file body)
	FrameSignal   byte = 0x04 // signal name or number, as text
	// FrameClose stops a command of `serve` and everything it started.
	// Nothing more is reported for it.
	FrameClose byte = 0x05

	// FrameHello is the first frame of `serve`: JSON Hello.
	FrameHello   byte = 0x10
	FrameStarted byte = 0x11 // JSON Started
	FrameStdout  byte = 0x12
	FrameStderr  byte = 0x13
	FrameExit    byte = 0x14 // JSON Exit; always the last frame of `run`
)

// MaxFrame bounds one frame's payload.
const MaxFrame = 4 << 20

// WriteFrame writes one frame with a single Write call.
func WriteFrame(w io.Writer, typ byte, p []byte) error {
	if len(p) > MaxFrame {
		return fmt.Errorf("frame too large: %d bytes", len(p))
	}
	buf := make([]byte, 5+len(p))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(p)))
	copy(buf[5:], p)
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one frame. It returns io.EOF only on a clean end between
// frames; a stream cut inside a frame is io.ErrUnexpectedEOF.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > MaxFrame {
		return 0, nil, fmt.Errorf("frame too large: %d bytes", n)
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

// A frame of `serve` also says which command it is about: the type, the
// command's number and the payload's length, then the payload.
const muxHeader = 9

// WriteMux writes one frame of `serve` with a single Write call.
func WriteMux(w io.Writer, typ byte, id uint32, p []byte) error {
	if len(p) > MaxFrame {
		return fmt.Errorf("frame too large: %d bytes", len(p))
	}
	buf := make([]byte, muxHeader+len(p))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], id)
	binary.BigEndian.PutUint32(buf[5:9], uint32(len(p)))
	copy(buf[muxHeader:], p)
	_, err := w.Write(buf)
	return err
}

// ReadMux reads one frame of `serve`. Like ReadFrame it returns io.EOF only
// on a clean end between frames.
func ReadMux(r io.Reader) (typ byte, id uint32, p []byte, err error) {
	var hdr [muxHeader]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[5:9])
	if n > MaxFrame {
		return 0, 0, nil, fmt.Errorf("frame too large: %d bytes", n)
	}
	p = make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, 0, nil, err
	}
	return hdr[0], binary.BigEndian.Uint32(hdr[1:5]), p, nil
}

// MuxWriter serialises frames of `serve` from several goroutines onto one
// stream.
type MuxWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func NewMuxWriter(w io.Writer) *MuxWriter { return &MuxWriter{w: w} }

func (m *MuxWriter) Write(typ byte, id uint32, p []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return WriteMux(m.w, typ, id, p)
}

// FrameWriter serialises frames from several goroutines onto one stream.
type FrameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func NewFrameWriter(w io.Writer) *FrameWriter { return &FrameWriter{w: w} }

func (f *FrameWriter) Write(typ byte, p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return WriteFrame(f.w, typ, p)
}

// RunSpec describes a command to run. Exactly one of Cmd and Argv is set: Cmd
// goes through a shell, Argv is executed directly.
type RunSpec struct {
	Cmd       string            `json:"cmd,omitempty"`
	Argv      []string          `json:"argv,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMS int64             `json:"timeout_ms,omitempty"`
	// Stdin keeps the process's stdin open for FrameStdin frames. Without it
	// the process reads from /dev/null, so a command that reads stdin ends
	// instead of hanging.
	Stdin bool `json:"stdin,omitempty"`
}

// Hello is what `serve` says first.
type Hello struct {
	Version string `json:"version"`
}

// Started is sent once the process exists.
type Started struct {
	PID int `json:"pid"`
}

// Exit is the last frame of a run.
type Exit struct {
	ExitCode int    `json:"exit_code"`
	Signal   string `json:"signal,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	// Error is set when the command could not be started at all.
	Error string `json:"error,omitempty"`
}

// FSSpec is one filesystem operation.
type FSSpec struct {
	Op   string `json:"op"` // read, write, list, stat, mkdir, remove, rename
	Path string `json:"path"`
	To   string `json:"to,omitempty"`   // rename target
	Mode uint32 `json:"mode,omitempty"` // write: permission bits; 0 keeps or defaults
}

// FSHeader is the first line the helper prints for an fs operation. For a
// read, Size bytes of file content follow it.
type FSHeader struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Size    int64  `json:"size,omitempty"`
	// Mode is the permission bits of a file that is read.
	Mode    uint32  `json:"mode,omitempty"`
	Entry   *Entry  `json:"entry,omitempty"`
	Entries []Entry `json:"entries,omitempty"`
}

// Entry describes a file or directory.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Type    string    `json:"type"` // file, dir, symlink, other
	Size    int64     `json:"size"`
	Mode    uint32    `json:"mode"`
	ModTime time.Time `json:"mtime"`
}

// Error codes in FSHeader.Code.
const (
	CodeNotFound   = "not_found"
	CodePermission = "permission_denied"
	CodeIsDir      = "is_directory"
	CodeNotDir     = "not_directory"
	CodeInvalid    = "invalid_argument"
	CodeIO         = "io_error"
)

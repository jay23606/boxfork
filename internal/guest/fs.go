package guest

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func fsFail(out io.Writer, err error) int {
	h := FSHeader{Code: CodeIO, Message: err.Error()}
	var pe *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		h.Code = CodeNotFound
	case errors.Is(err, fs.ErrPermission):
		h.Code = CodePermission
	case errors.Is(err, syscall.EISDIR):
		h.Code = CodeIsDir
	case errors.Is(err, syscall.ENOTDIR):
		h.Code = CodeNotDir
	case errors.Is(err, errInvalid):
		h.Code = CodeInvalid
	}
	if errors.As(err, &pe) {
		h.Message = pe.Path + ": " + pe.Err.Error()
	}
	writeHeader(out, h)
	return 1
}

var errInvalid = errors.New("invalid argument")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errInvalid, fmt.Sprintf(format, a...))
}

func writeHeader(out io.Writer, h FSHeader) error {
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	_, err = out.Write(append(b, '\n'))
	return err
}

func entryFor(path string, info fs.FileInfo) Entry {
	e := Entry{
		Name:    info.Name(),
		Path:    path,
		Size:    info.Size(),
		Mode:    uint32(info.Mode().Perm()),
		ModTime: info.ModTime().UTC(),
	}
	switch m := info.Mode(); {
	case m.IsRegular():
		e.Type = "file"
	case m.IsDir():
		e.Type = "dir"
	case m&fs.ModeSymlink != 0:
		e.Type = "symlink"
	default:
		e.Type = "other"
	}
	return e
}

// EncodeFSSpec packs a spec into the single argument `guest fs` takes.
func EncodeFSSpec(spec FSSpec) string {
	b, _ := json.Marshal(spec)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeFSSpec unpacks what EncodeFSSpec wrote.
func DecodeFSSpec(arg string) (FSSpec, error) {
	raw, err := base64.RawURLEncoding.DecodeString(arg)
	if err != nil {
		return FSSpec{}, invalid("bad spec encoding")
	}
	var spec FSSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return FSSpec{}, invalid("bad spec: %v", err)
	}
	return spec, nil
}

// FSWrites reports whether an operation of `guest fs` changes what is on
// disk, as opposed to reading it.
func FSWrites(op string) bool {
	switch op {
	case "write", "mkdir", "remove", "rename":
		return true
	}
	return false
}

// runFS implements `guest fs <spec>`.
func runFS(arg string, in io.Reader, out io.Writer) int {
	spec, err := DecodeFSSpec(arg)
	if err != nil {
		return fsFail(out, err)
	}
	if spec.Path == "" {
		// A write has a body on stdin that the daemon is already sending.
		if spec.Op == "write" {
			drainFrames(in)
		}
		return fsFail(out, invalid("path is required"))
	}
	path, err := filepath.Abs(spec.Path)
	if err != nil {
		return fsFail(out, err)
	}

	switch spec.Op {
	case "read":
		return fsRead(path, out)
	case "write":
		return fsWrite(path, spec.Mode, in, out)
	case "stat":
		info, err := os.Lstat(path)
		if err != nil {
			return fsFail(out, err)
		}
		e := entryFor(path, info)
		writeHeader(out, FSHeader{OK: true, Entry: &e})
	case "list":
		des, err := os.ReadDir(path)
		if err != nil {
			return fsFail(out, err)
		}
		entries := make([]Entry, 0, len(des))
		for _, de := range des {
			info, err := de.Info()
			if err != nil {
				continue // removed while listing
			}
			entries = append(entries, entryFor(filepath.Join(path, de.Name()), info))
		}
		writeHeader(out, FSHeader{OK: true, Entries: entries})
	case "mkdir":
		if err := os.MkdirAll(path, 0o755); err != nil {
			return fsFail(out, err)
		}
		writeHeader(out, FSHeader{OK: true})
	case "remove":
		if path == "/" {
			return fsFail(out, invalid("refusing to remove /"))
		}
		if _, err := os.Lstat(path); err != nil {
			return fsFail(out, err)
		}
		if err := os.RemoveAll(path); err != nil {
			return fsFail(out, err)
		}
		writeHeader(out, FSHeader{OK: true})
	case "rename":
		if spec.To == "" {
			return fsFail(out, invalid("rename needs a target"))
		}
		to, err := filepath.Abs(spec.To)
		if err != nil {
			return fsFail(out, err)
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return fsFail(out, err)
		}
		if err := os.Rename(path, to); err != nil {
			return fsFail(out, err)
		}
		writeHeader(out, FSHeader{OK: true})
	default:
		return fsFail(out, invalid("unknown op %q", spec.Op))
	}
	return 0
}

// maxSizeless is the most that is read from a file that reports no size.
const maxSizeless = 16 << 20

func fsRead(path string, out io.Writer) int {
	// Looked at before it is opened: opening a pipe would wait for a writer.
	info, err := os.Stat(path)
	if err != nil {
		return fsFail(out, err)
	}
	if info.IsDir() {
		return fsFail(out, &fs.PathError{Op: "read", Path: path, Err: syscall.EISDIR})
	}
	if !info.Mode().IsRegular() {
		return fsFail(out, invalid("%s is not a regular file", path))
	}
	// Non-blocking, in case it became a pipe since.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fsFail(out, err)
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil {
		return fsFail(out, err)
	}
	if !info.Mode().IsRegular() {
		return fsFail(out, invalid("%s is not a regular file", path))
	}
	bw := bufio.NewWriterSize(out, 64<<10)
	if info.Size() == 0 {
		// Files in /proc and /sys say they are empty and are not. Their
		// length is only known once they have been read.
		data, err := io.ReadAll(io.LimitReader(f, maxSizeless+1))
		if err != nil {
			return fsFail(out, err)
		}
		if len(data) > maxSizeless {
			return fsFail(out, invalid("%s reports no size and holds more than %d MiB", path, maxSizeless>>20))
		}
		if err := writeHeader(bw, FSHeader{OK: true, Size: int64(len(data)), Mode: uint32(info.Mode().Perm())}); err != nil {
			return 1
		}
		if _, err := bw.Write(data); err != nil {
			return 1
		}
		if bw.Flush() != nil {
			return 1
		}
		return 0
	}
	if err := writeHeader(bw, FSHeader{OK: true, Size: info.Size(), Mode: uint32(info.Mode().Perm())}); err != nil {
		return 1
	}
	// Exactly Size bytes follow the header, even if the file grows meanwhile.
	if _, err := io.CopyN(bw, f, info.Size()); err != nil {
		return 1
	}
	if bw.Flush() != nil {
		return 1
	}
	return 0
}

// drainFrames consumes a write body up to its end marker. The daemon is
// already sending the body when a write fails early, and it must be able to
// finish sending before it can read the error.
func drainFrames(in io.Reader) {
	for {
		typ, _, err := ReadFrame(in)
		if err != nil || typ == FrameStdinEOF {
			return
		}
	}
}

func fsWrite(path string, mode uint32, in io.Reader, out io.Writer) int {
	fail := func(err error) int {
		drainFrames(in)
		return fsFail(out, err)
	}
	perm := fs.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return fail(&fs.PathError{Op: "write", Path: path, Err: syscall.EISDIR})
		}
		perm = info.Mode().Perm()
	}
	if mode != 0 {
		perm = fs.FileMode(mode).Perm()
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(err)
	}
	// Write beside the target and rename, so a reader never sees half a file.
	tmp, err := os.CreateTemp(dir, ".boxfork-write-*")
	if err != nil {
		return fail(err)
	}
	tmpName := tmp.Name()
	cleanup := func() { tmp.Close(); os.Remove(tmpName) }

	var size int64
	for {
		typ, p, err := ReadFrame(in)
		if err != nil {
			cleanup()
			return fsFail(out, fmt.Errorf("upload interrupted: %w", err))
		}
		if typ == FrameStdinEOF {
			break
		}
		if typ != FrameStdin {
			continue
		}
		if _, err := tmp.Write(p); err != nil {
			cleanup()
			return fail(err)
		}
		size += int64(len(p))
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return fsFail(out, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fsFail(out, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fsFail(out, err)
	}
	writeHeader(out, FSHeader{OK: true, Size: size})
	return 0
}

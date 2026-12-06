package guest

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, FrameStdout, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameStdinEOF, nil); err != nil {
		t.Fatal(err)
	}
	typ, p, err := ReadFrame(&buf)
	if err != nil || typ != FrameStdout || string(p) != "hello" {
		t.Fatalf("got %x %q %v", typ, p, err)
	}
	typ, p, err = ReadFrame(&buf)
	if err != nil || typ != FrameStdinEOF || len(p) != 0 {
		t.Fatalf("got %x %q %v", typ, p, err)
	}
	if _, _, err := ReadFrame(&buf); err != io.EOF {
		t.Fatalf("want io.EOF at a clean end, got %v", err)
	}
}

func TestFrameRejectsTruncatedAndOversized(t *testing.T) {
	var buf bytes.Buffer
	WriteFrame(&buf, FrameStdout, []byte("hello"))
	cut := bytes.NewReader(buf.Bytes()[:7])
	if _, _, err := ReadFrame(cut); err != io.ErrUnexpectedEOF {
		t.Fatalf("want ErrUnexpectedEOF for a cut frame, got %v", err)
	}
	if err := WriteFrame(io.Discard, FrameStdout, make([]byte, MaxFrame+1)); err == nil {
		t.Fatal("oversized write accepted")
	}
	huge := []byte{FrameStdout, 0xff, 0xff, 0xff, 0xff}
	if _, _, err := ReadFrame(bytes.NewReader(huge)); err == nil {
		t.Fatal("oversized read accepted")
	}
}

// run drives `guest run` in-process and returns its frames as they arrive.
type run struct {
	t      *testing.T
	in     *io.PipeWriter
	frames chan frame
	// code receives what runCmd returned, once.
	code chan int
}

type frame struct {
	typ byte
	p   []byte
}

func startRun(t *testing.T, spec RunSpec) *run {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r := &run{t: t, in: inW, frames: make(chan frame, 1024), code: make(chan int, 1)}
	go func() {
		r.code <- runCmd(inR, outW)
		outW.Close()
	}()
	go func() {
		defer close(r.frames)
		for {
			typ, p, err := ReadFrame(outR)
			if err != nil {
				return
			}
			r.frames <- frame{typ, p}
		}
	}()
	b, _ := json.Marshal(spec)
	if err := WriteFrame(inW, FrameSpec, b); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inW.Close() })
	return r
}

type result struct {
	pid            int
	stdout, stderr string
	exit           *Exit
}

// wait collects frames until the stream ends.
func (r *run) wait(timeout time.Duration) result {
	r.t.Helper()
	var res result
	deadline := time.After(timeout)
	for {
		select {
		case f, ok := <-r.frames:
			if !ok {
				return res
			}
			switch f.typ {
			case FrameStarted:
				var s Started
				json.Unmarshal(f.p, &s)
				res.pid = s.PID
			case FrameStdout:
				res.stdout += string(f.p)
			case FrameStderr:
				res.stderr += string(f.p)
			case FrameExit:
				res.exit = new(Exit)
				json.Unmarshal(f.p, res.exit)
			}
		case <-deadline:
			r.t.Fatalf("run did not finish within %v (so far: %+v)", timeout, res)
		}
	}
}

func (r *run) started() int {
	r.t.Helper()
	select {
	case f := <-r.frames:
		if f.typ != FrameStarted {
			r.t.Fatalf("first frame is 0x%02x %s, want started", f.typ, f.p)
		}
		var s Started
		json.Unmarshal(f.p, &s)
		return s.PID
	case <-time.After(5 * time.Second):
		r.t.Fatal("no started frame")
	}
	return 0
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestRunCapturesOutputAndExitCode(t *testing.T) {
	res := startRun(t, RunSpec{Cmd: "echo out; echo err >&2; exit 3"}).wait(10 * time.Second)
	if res.exit == nil {
		t.Fatal("no exit frame")
	}
	if res.stdout != "out\n" || res.stderr != "err\n" || res.exit.ExitCode != 3 {
		t.Fatalf("stdout=%q stderr=%q exit=%+v", res.stdout, res.stderr, res.exit)
	}
	if res.pid <= 0 {
		t.Fatalf("pid = %d", res.pid)
	}
}

func TestRunArgvIsNotShellInterpreted(t *testing.T) {
	res := startRun(t, RunSpec{Argv: []string{"echo", "$HOME; ls"}}).wait(10 * time.Second)
	if res.stdout != "$HOME; ls\n" || res.exit.ExitCode != 0 {
		t.Fatalf("stdout=%q exit=%+v", res.stdout, res.exit)
	}
}

func TestRunAppliesCwdAndEnv(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("BOXFORK_BASE", "base")
	res := startRun(t, RunSpec{
		Cmd: `pwd; echo "$GREETING $BOXFORK_BASE"`,
		Cwd: dir,
		Env: map[string]string{"GREETING": "hi", "BOXFORK_BASE": "override"},
	}).wait(10 * time.Second)
	if want := dir + "\nhi override\n"; res.stdout != want {
		t.Fatalf("stdout=%q want %q", res.stdout, want)
	}
}

func TestRunWithoutStdinDoesNotHang(t *testing.T) {
	res := startRun(t, RunSpec{Cmd: "cat; echo done"}).wait(10 * time.Second)
	if res.stdout != "done\n" || res.exit.ExitCode != 0 {
		t.Fatalf("stdout=%q exit=%+v", res.stdout, res.exit)
	}
}

func TestRunForwardsStdin(t *testing.T) {
	r := startRun(t, RunSpec{Cmd: "cat", Stdin: true})
	r.started()
	WriteFrame(r.in, FrameStdin, []byte("one\n"))
	WriteFrame(r.in, FrameStdin, []byte("two\n"))
	WriteFrame(r.in, FrameStdinEOF, nil)
	res := r.wait(10 * time.Second)
	if res.stdout != "one\ntwo\n" || res.exit == nil || res.exit.ExitCode != 0 {
		t.Fatalf("stdout=%q exit=%+v", res.stdout, res.exit)
	}
}

func TestRunTimeoutKillsTheCommand(t *testing.T) {
	start := time.Now()
	res := startRun(t, RunSpec{Cmd: "sleep 30", TimeoutMS: 200}).wait(10 * time.Second)
	if res.exit == nil || !res.exit.TimedOut || res.exit.Signal != "SIGKILL" || res.exit.ExitCode != 137 {
		t.Fatalf("exit=%+v", res.exit)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestRunSignalFrameReachesTheWholeGroup(t *testing.T) {
	// The shell starts a child and waits; TERM to the group must end both.
	r := startRun(t, RunSpec{Cmd: "sleep 30 & echo $!; wait"})
	r.started()
	var child int
	select {
	case f := <-r.frames:
		child, _ = strconv.Atoi(strings.TrimSpace(string(f.p)))
	case <-time.After(5 * time.Second):
		t.Fatal("no child pid")
	}
	if child <= 0 || !alive(child) {
		t.Fatalf("child %d not running", child)
	}
	WriteFrame(r.in, FrameSignal, []byte("TERM"))
	res := r.wait(10 * time.Second)
	if res.exit == nil || res.exit.Signal != "SIGTERM" || res.exit.ExitCode != 143 {
		t.Fatalf("exit=%+v", res.exit)
	}
	waitGone(t, child)
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	for range 100 {
		if !alive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d still running", pid)
}

func TestRunLosingTheControlStreamKillsTheCommand(t *testing.T) {
	r := startRun(t, RunSpec{Cmd: "sleep 30"})
	pid := r.started()
	if !alive(pid) {
		t.Fatal("command not running")
	}
	r.in.Close()
	res := r.wait(10 * time.Second)
	if res.exit != nil {
		t.Fatalf("got an exit frame after the daemon went away: %+v", res.exit)
	}
	waitGone(t, pid)
	// The engine records how the helper ended: a command nobody was told the
	// end of is not a helper that ended well.
	if code := <-r.code; code != 1 {
		t.Fatalf("the helper ended with %d after it lost its stream", code)
	}
}

func TestRunReportsACommandThatCannotStart(t *testing.T) {
	res := startRun(t, RunSpec{Argv: []string{"/no/such/binary"}}).wait(10 * time.Second)
	if res.exit == nil || res.exit.ExitCode != 127 || res.exit.Error == "" {
		t.Fatalf("exit=%+v", res.exit)
	}
}

func TestRunDoesNotWaitForBackgroundChildren(t *testing.T) {
	start := time.Now()
	res := startRun(t, RunSpec{Cmd: "sleep 20 & echo started"}).wait(10 * time.Second)
	if res.stdout != "started\n" || res.exit == nil || res.exit.ExitCode != 0 {
		t.Fatalf("stdout=%q exit=%+v", res.stdout, res.exit)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("run stayed open for %v behind a background child", d)
	}
}

func TestRunStreamsLargeOutput(t *testing.T) {
	res := startRun(t, RunSpec{Cmd: "head -c 3000000 /dev/zero | tr '\\0' 'x'"}).wait(20 * time.Second)
	if len(res.stdout) != 3000000 || res.exit.ExitCode != 0 {
		t.Fatalf("got %d bytes, exit=%+v", len(res.stdout), res.exit)
	}
}

// fsOp drives `guest fs` in-process with an optional body.
func fsOp(t *testing.T, spec FSSpec, body []byte) (FSHeader, []byte) {
	t.Helper()
	var in bytes.Buffer
	if spec.Op == "write" {
		for len(body) > 0 {
			n := min(len(body), 64<<10)
			WriteFrame(&in, FrameStdin, body[:n])
			body = body[n:]
		}
		WriteFrame(&in, FrameStdinEOF, nil)
	}
	var out bytes.Buffer
	runFS(EncodeFSSpec(spec), &in, &out)
	br := bufio.NewReader(&out)
	line, err := br.ReadBytes('\n')
	if err != nil {
		t.Fatalf("no header: %v (%q)", err, line)
	}
	var h FSHeader
	if err := json.Unmarshal(line, &h); err != nil {
		t.Fatalf("bad header %q: %v", line, err)
	}
	rest, _ := io.ReadAll(br)
	return h, rest
}

func TestFSWriteThenReadRoundTripsBinary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "data.bin")
	data := make([]byte, 300<<10)
	rand.Read(data)

	h, _ := fsOp(t, FSSpec{Op: "write", Path: path}, data)
	if !h.OK || h.Size != int64(len(data)) {
		t.Fatalf("write: %+v", h)
	}
	h, got := fsOp(t, FSSpec{Op: "read", Path: path}, nil)
	if !h.OK || h.Size != int64(len(data)) || !bytes.Equal(got, data) {
		t.Fatalf("read: %+v, %d bytes, equal=%v", h, len(got), bytes.Equal(got, data))
	}
	des, _ := os.ReadDir(filepath.Dir(path))
	if len(des) != 1 {
		t.Fatalf("temp file left behind: %v", des)
	}
}

func TestFSWriteModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	fsOp(t, FSSpec{Op: "write", Path: path}, []byte("x"))
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o644 {
		t.Fatalf("default mode %o", info.Mode().Perm())
	}
	fsOp(t, FSSpec{Op: "write", Path: path, Mode: 0o755}, []byte("y"))
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o755 {
		t.Fatalf("explicit mode %o", info.Mode().Perm())
	}
	fsOp(t, FSSpec{Op: "write", Path: path}, []byte("z"))
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o755 {
		t.Fatalf("overwrite changed mode to %o", info.Mode().Perm())
	}
}

func TestFSErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	os.WriteFile(file, []byte("x"), 0o644)

	cases := []struct {
		name string
		spec FSSpec
		code string
	}{
		{"read missing", FSSpec{Op: "read", Path: filepath.Join(dir, "nope")}, CodeNotFound},
		{"read a directory", FSSpec{Op: "read", Path: dir}, CodeIsDir},
		{"list missing", FSSpec{Op: "list", Path: filepath.Join(dir, "nope")}, CodeNotFound},
		{"list a file", FSSpec{Op: "list", Path: file}, CodeNotDir},
		{"stat missing", FSSpec{Op: "stat", Path: filepath.Join(dir, "nope")}, CodeNotFound},
		{"remove missing", FSSpec{Op: "remove", Path: filepath.Join(dir, "nope")}, CodeNotFound},
		{"remove root", FSSpec{Op: "remove", Path: "/"}, CodeInvalid},
		{"rename without target", FSSpec{Op: "rename", Path: file}, CodeInvalid},
		{"unknown op", FSSpec{Op: "chown", Path: file}, CodeInvalid},
		{"empty path", FSSpec{Op: "stat"}, CodeInvalid},
		{"write over a directory", FSSpec{Op: "write", Path: dir}, CodeIsDir},
		{"write below a file", FSSpec{Op: "write", Path: filepath.Join(file, "child")}, CodeNotDir},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// A megabyte body: a failing write must still consume it.
			h, _ := fsOp(t, c.spec, make([]byte, 1<<20))
			if h.OK || h.Code != c.code {
				t.Fatalf("got %+v, want code %s", h, c.code)
			}
		})
	}
}

func TestFSListStatMkdirRenameRemove(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	if h, _ := fsOp(t, FSSpec{Op: "mkdir", Path: filepath.Join(dir, "x", "y")}, nil); !h.OK {
		t.Fatalf("mkdir: %+v", h)
	}
	os.WriteFile(filepath.Join(dir, "x", "b.txt"), []byte("12345"), 0o600)
	os.Symlink("b.txt", filepath.Join(dir, "x", "link"))

	h, _ := fsOp(t, FSSpec{Op: "list", Path: filepath.Join(dir, "x")}, nil)
	if !h.OK || len(h.Entries) != 3 {
		t.Fatalf("list: %+v", h)
	}
	got := map[string]Entry{}
	for _, e := range h.Entries {
		got[e.Name] = e
	}
	if e := got["b.txt"]; e.Type != "file" || e.Size != 5 || e.Mode != 0o600 || e.Path != filepath.Join(dir, "x", "b.txt") {
		t.Fatalf("b.txt: %+v", e)
	}
	if got["y"].Type != "dir" || got["link"].Type != "symlink" {
		t.Fatalf("types: %+v", got)
	}

	h, _ = fsOp(t, FSSpec{Op: "stat", Path: filepath.Join(dir, "x")}, nil)
	if !h.OK || h.Entry == nil || h.Entry.Type != "dir" {
		t.Fatalf("stat: %+v", h)
	}

	to := filepath.Join(dir, "moved", "deep", "c.txt")
	if h, _ := fsOp(t, FSSpec{Op: "rename", Path: filepath.Join(dir, "x", "b.txt"), To: to}, nil); !h.OK {
		t.Fatalf("rename: %+v", h)
	}
	if b, _ := os.ReadFile(to); string(b) != "12345" {
		t.Fatalf("renamed content %q", b)
	}

	if h, _ := fsOp(t, FSSpec{Op: "remove", Path: filepath.Join(dir, "x")}, nil); !h.OK {
		t.Fatalf("remove: %+v", h)
	}
	if _, err := os.Stat(filepath.Join(dir, "x")); !os.IsNotExist(err) {
		t.Fatalf("directory still there: %v", err)
	}
}

func TestDialPipesToAPortAndReportsRefusal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() { done <- runDial(port, inR, outW); outW.Close() }()
	br := bufio.NewReader(outR)
	if line, _ := br.ReadString('\n'); line != "OK\n" {
		t.Fatalf("status line %q", line)
	}
	io.WriteString(inW, "ping")
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo %q %v", buf, err)
	}
	inW.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dial did not end when the daemon closed its side")
	}

	ln.Close()
	var out bytes.Buffer
	if code := runDial(port, strings.NewReader(""), &out); code == 0 || !strings.HasPrefix(out.String(), "ERR ") {
		t.Fatalf("refused connection: code=%d out=%q", code, out.String())
	}
	out.Reset()
	if runDial("notaport", strings.NewReader(""), &out); !strings.HasPrefix(out.String(), "ERR invalid port") {
		t.Fatalf("bad port: %q", out.String())
	}
}

// listen takes connections on a port until its input ends, so another party
// can show that it reaches the port.
func TestListenTakesConnectionsUntilItsInputEnds(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(free.Addr().(*net.TCPAddr).Port)
	free.Close()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() { done <- Main([]string{"listen", port}, inR, outW, io.Discard); outW.Close() }()
	if line, _ := bufio.NewReader(outR).ReadString('\n'); line != "OK\n" {
		t.Fatalf("status line %q", line)
	}
	for range 2 {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 5*time.Second)
		if err != nil {
			t.Fatalf("the port does not take a connection: %v", err)
		}
		c.Close()
	}
	inW.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listen did not end when its input ended")
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second); err == nil {
		c.Close()
		t.Fatal("the port still takes connections after listen ended")
	}

	var out bytes.Buffer
	if code := Main([]string{"listen", "notaport"}, strings.NewReader(""), &out, io.Discard); code == 0 || !strings.HasPrefix(out.String(), "ERR invalid port") {
		t.Fatalf("bad port: code=%d out=%q", code, out.String())
	}
	taken, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	out.Reset()
	if code := Main([]string{"listen", strconv.Itoa(taken.Addr().(*net.TCPAddr).Port)}, strings.NewReader(""), &out, io.Discard); code == 0 || !strings.HasPrefix(out.String(), "ERR ") {
		t.Fatalf("a port in use: code=%d out=%q", code, out.String())
	}
}

// Reading something that is not a file must fail at once: opening a pipe
// nobody writes to would wait forever, with the daemon waiting behind it.
func TestFSReadRefusesWhatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("cannot make a pipe here: %v", err)
	}
	for _, path := range []string{fifo, "/dev/null"} {
		done := make(chan FSHeader, 1)
		go func() {
			h, _ := fsOp(t, FSSpec{Op: "read", Path: path}, nil)
			done <- h
		}()
		select {
		case h := <-done:
			if h.OK || h.Code != CodeInvalid {
				t.Errorf("%s: header = %+v", path, h)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("reading %s hangs", path)
		}
	}
}

func TestFSReadOfAnEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h, body := fsOp(t, FSSpec{Op: "read", Path: path}, nil)
	if !h.OK || h.Size != 0 || len(body) != 0 {
		t.Fatalf("header = %+v, body = %q", h, body)
	}
}

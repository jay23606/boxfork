package guest

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMuxFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteMux(&buf, FrameStdout, 7, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := WriteMux(&buf, FrameClose, 1<<31+5, nil); err != nil {
		t.Fatal(err)
	}
	typ, id, p, err := ReadMux(&buf)
	if err != nil || typ != FrameStdout || id != 7 || string(p) != "hello" {
		t.Fatalf("got %x %d %q %v", typ, id, p, err)
	}
	typ, id, p, err = ReadMux(&buf)
	if err != nil || typ != FrameClose || id != 1<<31+5 || len(p) != 0 {
		t.Fatalf("got %x %d %q %v", typ, id, p, err)
	}
	if _, _, _, err := ReadMux(&buf); err != io.EOF {
		t.Fatalf("want io.EOF at a clean end, got %v", err)
	}
}

func TestMuxFrameRejectsTruncatedAndOversized(t *testing.T) {
	var buf bytes.Buffer
	WriteMux(&buf, FrameStdout, 1, []byte("hello"))
	for _, n := range []int{4, 9, 11} {
		_, _, _, err := ReadMux(bytes.NewReader(buf.Bytes()[:n]))
		if err != io.ErrUnexpectedEOF {
			t.Fatalf("a frame cut after %d bytes: %v, want ErrUnexpectedEOF", n, err)
		}
	}
	if err := WriteMux(io.Discard, FrameStdout, 1, make([]byte, MaxFrame+1)); err == nil {
		t.Fatal("oversized write accepted")
	}
	if err := WriteMux(io.Discard, FrameStdout, 1, make([]byte, MaxFrame)); err != nil {
		t.Fatalf("a frame of the largest size: %v", err)
	}
	// One byte more than the largest frame is refused before anything is
	// made room for.
	over := []byte{FrameStdout, 0, 0, 0, 1, 0x00, 0x40, 0x00, 0x01}
	if _, _, _, err := ReadMux(bytes.NewReader(over)); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("a frame said to be one byte too large: %v", err)
	}
	most := append([]byte{FrameStdout, 0, 0, 0, 1, 0x00, 0x40, 0x00, 0x00}, make([]byte, MaxFrame)...)
	if _, _, p, err := ReadMux(bytes.NewReader(most)); err != nil || len(p) != MaxFrame {
		t.Fatalf("a frame of the largest size read back as %d bytes, %v", len(p), err)
	}
}

// served drives `guest serve` in-process.
type served struct {
	t      *testing.T
	in     *io.PipeWriter
	ended  chan int // the helper's own exit status
	mu     sync.Mutex
	got    map[uint32][]frame
	closed bool
	wake   chan struct{}
}

func startServe(t *testing.T) *served {
	t.Helper()
	dir, _ := os.Getwd()
	return startServeIn(t, dir)
}

func startServeIn(t *testing.T, dir string) *served {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &served{t: t, in: inW, ended: make(chan int, 1), got: map[uint32][]frame{}, wake: make(chan struct{}, 1)}
	go func() {
		s.ended <- serve(inR, outW, dir)
		outW.Close()
	}()
	typ, id, p, err := ReadMux(outR)
	var hello Hello
	if err != nil || typ != FrameHello || id != 0 || json.Unmarshal(p, &hello) != nil || hello.Version != Version {
		t.Fatalf("the first frame is 0x%02x for %d, %q, %v; want a hello with version %s", typ, id, p, err, Version)
	}
	go func() {
		for {
			typ, id, p, err := ReadMux(outR)
			s.mu.Lock()
			if err != nil {
				s.closed = true
			} else {
				s.got[id] = append(s.got[id], frame{typ, p})
			}
			s.mu.Unlock()
			select {
			case s.wake <- struct{}{}:
			default:
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { inW.Close() })
	return s
}

func (s *served) send(typ byte, id uint32, p []byte) {
	s.t.Helper()
	if err := WriteMux(s.in, typ, id, p); err != nil {
		s.t.Fatalf("sending frame 0x%02x for %d: %v", typ, id, err)
	}
}

func (s *served) start(id uint32, spec RunSpec) {
	s.t.Helper()
	b, _ := json.Marshal(spec)
	s.send(FrameSpec, id, b)
}

// until waits for what the frames of one command so far have to show.
func (s *served) until(id uint32, timeout time.Duration, enough func(result) bool) result {
	s.t.Helper()
	deadline := time.After(timeout)
	for {
		s.mu.Lock()
		var res result
		for _, f := range s.got[id] {
			switch f.typ {
			case FrameStarted:
				var st Started
				json.Unmarshal(f.p, &st)
				res.pid = st.PID
			case FrameStdout:
				res.stdout += string(f.p)
			case FrameStderr:
				res.stderr += string(f.p)
			case FrameExit:
				res.exit = new(Exit)
				json.Unmarshal(f.p, res.exit)
			}
		}
		closed := s.closed
		s.mu.Unlock()
		if enough(res) {
			return res
		}
		if closed {
			s.t.Fatalf("the helper's output ended; command %d so far: %+v", id, res)
		}
		select {
		case <-s.wake:
		case <-deadline:
			s.t.Fatalf("command %d did not get there within %v (so far: %+v)", id, timeout, res)
		}
	}
}

func (s *served) exit(id uint32) result {
	s.t.Helper()
	return s.until(id, 15*time.Second, func(r result) bool { return r.exit != nil })
}

func (s *served) frames(id uint32) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.got[id])
}

func TestServeRunsCommandsOneAfterAnother(t *testing.T) {
	s := startServe(t)
	s.start(1, RunSpec{Cmd: "echo out; echo err >&2; exit 3"})
	res := s.exit(1)
	if res.stdout != "out\n" || res.stderr != "err\n" || res.exit.ExitCode != 3 || res.pid <= 0 {
		t.Fatalf("first: %+v exit=%+v", res, res.exit)
	}
	dir := t.TempDir()
	s.start(2, RunSpec{Argv: []string{"sh", "-c", "pwd; echo $WORD $1", "sh", "a b"}, Cwd: dir, Env: map[string]string{"WORD": "hi"}})
	res = s.exit(2)
	real, _ := os.Readlink(dir)
	if got := strings.Split(res.stdout, "\n"); len(got) != 3 || (got[0] != dir && got[0] != real && !strings.HasSuffix(got[0], dir)) || got[1] != "hi a b" || res.exit.ExitCode != 0 {
		t.Fatalf("second: %q exit=%+v", res.stdout, res.exit)
	}
	// The exit is the last thing said about a command.
	n := s.frames(1)
	time.Sleep(50 * time.Millisecond)
	if s.frames(1) != n {
		t.Fatal("frames arrived for a command after its exit")
	}
}

func TestServeKeepsCommandsApart(t *testing.T) {
	s := startServe(t)
	const n = 12
	for i := 1; i <= n; i++ {
		s.start(uint32(i), RunSpec{Cmd: "sleep 0.2; echo number " + strconv.Itoa(i) + "; echo e" + strconv.Itoa(i) + " >&2; exit " + strconv.Itoa(i)})
	}
	start := time.Now()
	for i := 1; i <= n; i++ {
		res := s.exit(uint32(i))
		if res.stdout != "number "+strconv.Itoa(i)+"\n" || res.stderr != "e"+strconv.Itoa(i)+"\n" || res.exit.ExitCode != i {
			t.Fatalf("command %d: %+v exit=%+v", i, res, res.exit)
		}
	}
	// They ran at the same time: one after another would take 2.4 seconds.
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("twelve commands of 0.2 s took %v", d)
	}
}

func TestServeForwardsStdinToTheRightCommand(t *testing.T) {
	s := startServe(t)
	s.start(1, RunSpec{Cmd: "cat", Stdin: true})
	s.start(2, RunSpec{Cmd: "tr a-z A-Z", Stdin: true})
	s.start(3, RunSpec{Cmd: "cat; echo end"})
	s.send(FrameStdin, 2, []byte("two"))
	s.send(FrameStdin, 1, []byte("one "))
	s.send(FrameStdin, 1, []byte("more"))
	// A command that was not started to read stdin has none, and ends.
	s.send(FrameStdin, 3, []byte("ignored"))
	s.send(FrameStdinEOF, 1, nil)
	s.send(FrameStdinEOF, 2, nil)
	if res := s.exit(1); res.stdout != "one more" || res.exit.ExitCode != 0 {
		t.Fatalf("first: %q exit=%+v", res.stdout, res.exit)
	}
	if res := s.exit(2); res.stdout != "TWO" {
		t.Fatalf("second: %q", res.stdout)
	}
	if res := s.exit(3); res.stdout != "end\n" {
		t.Fatalf("third: %q", res.stdout)
	}
	// Stdin for a command that has ended, or that never was, is dropped.
	s.send(FrameStdin, 1, []byte("late"))
	s.send(FrameStdinEOF, 99, nil)
	s.start(4, RunSpec{Cmd: "echo still here"})
	if res := s.exit(4); res.stdout != "still here\n" {
		t.Fatalf("after frames for no command: %q", res.stdout)
	}
}

func TestServeSignalsAndTimeoutsReachOneCommandOnly(t *testing.T) {
	s := startServe(t)
	s.start(1, RunSpec{Cmd: "sleep 30 & echo $!; wait"})
	s.start(2, RunSpec{Cmd: "sleep 30", TimeoutMS: 200})
	s.start(3, RunSpec{Cmd: "sleep 1; echo done"})
	child := 0
	s.until(1, 5*time.Second, func(r result) bool {
		child, _ = strconv.Atoi(strings.TrimSpace(r.stdout))
		return child > 0
	})
	if !alive(child) {
		t.Fatalf("child %d not running", child)
	}
	s.send(FrameSignal, 1, []byte("TERM"))
	if res := s.exit(1); res.exit.Signal != "SIGTERM" || res.exit.ExitCode != 143 {
		t.Fatalf("signalled: exit=%+v", res.exit)
	}
	waitGone(t, child)
	if res := s.exit(2); !res.exit.TimedOut || res.exit.Signal != "SIGKILL" || res.exit.ExitCode != 137 {
		t.Fatalf("timed out: exit=%+v", res.exit)
	}
	if res := s.exit(3); res.stdout != "done\n" || res.exit.ExitCode != 0 || res.exit.TimedOut || res.exit.Signal != "" {
		t.Fatalf("the command left alone: %q exit=%+v", res.stdout, res.exit)
	}
	// A signal that is not one changes nothing.
	s.start(4, RunSpec{Cmd: "sleep 0.3; echo ok"})
	s.until(4, 5*time.Second, func(r result) bool { return r.pid > 0 })
	s.send(FrameSignal, 4, []byte("NOSUCH"))
	if res := s.exit(4); res.stdout != "ok\n" || res.exit.ExitCode != 0 {
		t.Fatalf("after a bad signal: %q exit=%+v", res.stdout, res.exit)
	}
}

func TestServeStopsACommandThatIsClosedAndSaysNoMoreAboutIt(t *testing.T) {
	s := startServe(t)
	s.start(1, RunSpec{Cmd: "sleep 30 & echo $!; wait"})
	s.start(2, RunSpec{Cmd: "sleep 0.5; echo untouched"})
	child := 0
	res := s.until(1, 5*time.Second, func(r result) bool {
		child, _ = strconv.Atoi(strings.TrimSpace(r.stdout))
		return child > 0
	})
	s.send(FrameClose, 1, nil)
	waitGone(t, res.pid)
	waitGone(t, child)
	if res := s.exit(2); res.stdout != "untouched\n" || res.exit.ExitCode != 0 {
		t.Fatalf("the other command: %q exit=%+v", res.stdout, res.exit)
	}
	s.mu.Lock()
	for _, f := range s.got[1] {
		if f.typ == FrameExit {
			t.Errorf("an exit was reported for a command that was closed: %s", f.p)
		}
	}
	s.mu.Unlock()
	// Closing what has ended, or never was, is nothing.
	s.send(FrameClose, 2, nil)
	s.send(FrameClose, 77, nil)
	s.start(3, RunSpec{Cmd: "echo after"})
	if res := s.exit(3); res.stdout != "after\n" {
		t.Fatalf("after closing: %q", res.stdout)
	}
}

func TestServeLosingTheConnectionStopsEverything(t *testing.T) {
	s := startServe(t)
	s.start(1, RunSpec{Cmd: "sleep 30"})
	s.start(2, RunSpec{Cmd: "sleep 30 & echo $!; wait"})
	one := s.until(1, 5*time.Second, func(r result) bool { return r.pid > 0 }).pid
	child := 0
	two := s.until(2, 5*time.Second, func(r result) bool {
		child, _ = strconv.Atoi(strings.TrimSpace(r.stdout))
		return child > 0
	}).pid
	s.in.Close()
	select {
	case code := <-s.ended:
		if code != 0 {
			t.Fatalf("the helper ended with status %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the helper did not end when its connection did")
	}
	for _, pid := range []int{one, two, child} {
		waitGone(t, pid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, fs := range s.got {
		for _, f := range fs {
			if f.typ == FrameExit {
				t.Errorf("an exit was reported for command %d after the daemon went away: %s", id, f.p)
			}
		}
	}
}

func TestServeReportsWhatCannotStartAndGoesOn(t *testing.T) {
	s := startServe(t)
	s.start(1, RunSpec{Argv: []string{"/no/such/binary"}})
	if res := s.exit(1); res.exit.ExitCode != 127 || res.exit.Error == "" || res.pid != 0 {
		t.Fatalf("no such binary: %+v exit=%+v", res, res.exit)
	}
	s.start(2, RunSpec{})
	if res := s.exit(2); res.exit.ExitCode != 127 || !strings.Contains(res.exit.Error, "neither cmd nor argv") {
		t.Fatalf("an empty spec: exit=%+v", res.exit)
	}
	s.send(FrameSpec, 3, []byte("{not json"))
	if res := s.exit(3); res.exit.ExitCode != 127 || !strings.Contains(res.exit.Error, "decoding run spec") {
		t.Fatalf("a spec that is not JSON: exit=%+v", res.exit)
	}
	s.start(4, RunSpec{Cmd: "true", Cwd: "/no/such/dir"})
	if res := s.exit(4); res.exit.ExitCode != 127 || res.exit.Error == "" {
		t.Fatalf("no such directory: exit=%+v", res.exit)
	}
	// A frame of a kind this helper does not know is passed over.
	s.send(0x0f, 5, []byte("from a newer daemon"))
	s.start(6, RunSpec{Cmd: "echo fine"})
	if res := s.exit(6); res.stdout != "fine\n" || res.exit.ExitCode != 0 {
		t.Fatalf("after all that: %q exit=%+v", res.stdout, res.exit)
	}
}

func TestServeDoesNotStartASecondCommandUnderANumberInUse(t *testing.T) {
	s := startServe(t)
	s.start(1, RunSpec{Cmd: "sleep 0.4; echo first"})
	s.until(1, 5*time.Second, func(r result) bool { return r.pid > 0 })
	s.start(1, RunSpec{Cmd: "echo second"})
	if res := s.exit(1); res.stdout != "first\n" {
		t.Fatalf("got %q", res.stdout)
	}
}

func TestServeStopsACommandSentMoreStdinThanItHolds(t *testing.T) {
	s := startServe(t)
	// It never reads, so what it is sent queues up.
	s.start(1, RunSpec{Cmd: "sleep 30", Stdin: true})
	s.start(2, RunSpec{Cmd: "sleep 1; echo unharmed"})
	s.until(1, 5*time.Second, func(r result) bool { return r.pid > 0 })
	chunk := bytes.Repeat([]byte("x"), 128<<10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1100 {
			if WriteMux(s.in, FrameStdin, 1, chunk) != nil {
				return
			}
		}
	}()
	if res := s.exit(1); res.exit.Signal != "SIGKILL" {
		t.Fatalf("exit=%+v", res.exit)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the helper stopped reading while one command's stdin was full")
	}
	if res := s.exit(2); res.stdout != "unharmed\n" {
		t.Fatalf("the other command: %q exit=%+v", res.stdout, res.exit)
	}
}

func TestServeGivesBackWhatEachCommandUsed(t *testing.T) {
	// A file nobody closed is closed when the collector finds it, which would
	// hide a command that does not give its own back.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	open := func() int {
		n := 0
		for fd := 0; fd < 4096; fd++ {
			if _, err := os.Stat("/dev/fd/" + strconv.Itoa(fd)); err == nil {
				n++
			}
		}
		return n
	}
	s := startServe(t)
	s.start(1, RunSpec{Cmd: "true"})
	s.exit(1)
	before := open()
	id := uint32(2)
	for range 60 {
		s.start(id, RunSpec{Cmd: "echo x", Stdin: true})
		s.start(id+1, RunSpec{Argv: []string{"/no/such/binary"}, Stdin: true})
		s.start(id+2, RunSpec{Cmd: "true", Cwd: "/no/such/dir", Stdin: true})
		for i := range uint32(3) {
			s.exit(id + i)
		}
		id += 3
	}
	// What a command held is given back just after its exit is reported.
	var after int
	for range 100 {
		if after = open(); after <= before+3 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%d files open after 180 commands, %d before", after, before)
}

func TestMainServesAndNamesItInItsUsage(t *testing.T) {
	var errOut bytes.Buffer
	if code := Main(nil, strings.NewReader(""), io.Discard, &errOut); code != 2 || !strings.Contains(errOut.String(), "| serve |") {
		t.Fatalf("usage: %d %q", code, errOut.String())
	}
	// With nothing to read it says hello and ends.
	var out bytes.Buffer
	if code := Main([]string{"serve"}, strings.NewReader(""), &out, io.Discard); code != 0 {
		t.Fatalf("serve ended with %d", code)
	}
	typ, id, p, err := ReadMux(&out)
	if err != nil || typ != FrameHello || id != 0 || !strings.Contains(string(p), `"version":"`+Version+`"`) {
		t.Fatalf("got %x %d %q %v", typ, id, p, err)
	}
	// With nobody to say it to, it ends with a failure.
	inR, _ := io.Pipe()
	outR, outW := io.Pipe()
	outR.Close()
	if code := Main([]string{"serve"}, inR, outW, io.Discard); code != 1 {
		t.Fatalf("serve with its output closed ended with %d", code)
	}
}

func TestServeFindsItsDirectoryByPathForEachCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// pwd prints the path with no symbolic links in it.
	dir, _ = filepath.EvalSymlinks(dir)
	s := startServeIn(t, dir)
	s.start(1, RunSpec{Cmd: "pwd"})
	if r := s.exit(1); r.stdout != dir+"\n" {
		t.Fatalf("the first command ran in %q", r.stdout)
	}
	// A command removes the directory and makes it again, as a clone of a
	// repository over itself does.
	s.start(2, RunSpec{Argv: []string{"sh", "-c", "cd / && rm -r " + dir + " && mkdir " + dir + " && echo new > " + dir + "/file"}})
	if r := s.exit(2); r.exit.ExitCode != 0 {
		t.Fatalf("remaking the directory: %+v %q", r.exit, r.stderr)
	}
	s.start(3, RunSpec{Cmd: "cat file"})
	if r := s.exit(3); r.stdout != "new\n" || r.exit.ExitCode != 0 {
		t.Fatalf("the next command did not run in the new directory: %q %q %+v", r.stdout, r.stderr, r.exit)
	}
	// One that names a directory is run there.
	s.start(4, RunSpec{Cmd: "pwd", Cwd: "/"})
	if r := s.exit(4); r.stdout != "/\n" {
		t.Fatalf("a command with a directory of its own ran in %q", r.stdout)
	}
}

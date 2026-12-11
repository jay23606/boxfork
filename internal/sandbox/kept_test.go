package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

func isServe(spec engine.ExecSpec) bool {
	return len(spec.Argv) == 2 && spec.Argv[0] == guest.Path && spec.Argv[1] == "serve"
}

// execs runs f and returns how many processes the engine started meanwhile.
func execs(e *env, f func()) int {
	before := e.eng.Execs()
	f()
	return e.eng.Execs() - before
}

func connOf(e *env, id string) *cmdConn {
	e.m.mu.Lock()
	defer e.m.mu.Unlock()
	return e.m.boxes[id].conn
}

func procAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func procGone(t *testing.T, pid int) {
	t.Helper()
	for range 200 {
		if !procAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d still runs", pid)
}

// pidIn waits for a command to have written its process id to a file.
func pidIn(t *testing.T, path string) int {
	t.Helper()
	for range 250 {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no process id in %s", path)
	return 0
}

func TestCommandsAfterTheFirstStartNoProcessInTheEngine(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	ctx := context.Background()
	var res Result
	var err error
	if n := execs(e, func() { res, err = e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo one"}, nil, 1<<20) }); n != 1 || err != nil || res.Stdout != "one\n" {
		t.Fatalf("the first command: %d processes started by the engine, %+v, %v", n, res, err)
	}
	if n := execs(e, func() {
		for i := range 30 {
			res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo number " + strconv.Itoa(i) + "; exit " + strconv.Itoa(i)}, nil, 1<<20)
			if err != nil || res.Stdout != "number "+strconv.Itoa(i)+"\n" || res.ExitCode != i {
				t.Fatalf("command %d: %+v, %v", i, res, err)
			}
		}
	}); n != 0 {
		t.Fatalf("the engine started %d processes for 30 commands after the first", n)
	}
	// Another sandbox has a connection of its own.
	other := mustCreate(t, e.m, CreateRequest{})
	if n := execs(e, func() { say(t, e.m, other.ID, "true") }); n != 1 {
		t.Fatalf("the first command of another sandbox: %d", n)
	}
	if connOf(e, sb.ID) == connOf(e, other.ID) || connOf(e, sb.ID) == nil {
		t.Fatal("two sandboxes share a connection, or have none")
	}
}

func TestACommandIsAnsweredTheSameEitherWay(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("0123456789abcdef", 8<<10) // 128 KiB
	// The command makes big itself: as text in the command line it would be
	// longer than Linux takes for one argument (128 KiB), and sh -c would
	// not start.
	printBig := "yes 0123456789abcdef | head -n 8192 | tr -d '\\n'"
	for _, tc := range []struct {
		name  string
		spec  guest.RunSpec
		stdin []byte
		limit int
	}{
		{"output and status", guest.RunSpec{Cmd: "echo out; echo err >&2; exit 3"}, nil, 1 << 20},
		{"argv, not through a shell", guest.RunSpec{Argv: []string{"echo", "$HOME", "a b"}}, nil, 1 << 20},
		{"directory and environment", guest.RunSpec{Cmd: "pwd; echo $WORD", Cwd: dir, Env: map[string]string{"WORD": "hi"}}, nil, 1 << 20},
		{"stdin", guest.RunSpec{Cmd: "tr a-z A-Z"}, []byte("shout"), 1 << 20},
		{"empty stdin", guest.RunSpec{Cmd: "cat; echo end"}, []byte{}, 1 << 20},
		{"no stdin at all", guest.RunSpec{Cmd: "cat; echo end"}, nil, 1 << 20},
		{"stdin of several frames", guest.RunSpec{Cmd: "wc -c | tr -d ' '"}, bytes.Repeat([]byte("x"), 700<<10), 1 << 20},
		{"timeout", guest.RunSpec{Cmd: "sleep 30", TimeoutMS: 200}, nil, 1 << 20},
		{"killed by a signal", guest.RunSpec{Cmd: "kill -TERM $$"}, nil, 1 << 20},
		{"cannot start", guest.RunSpec{Argv: []string{"/no/such/binary"}}, nil, 1 << 20},
		{"no such directory", guest.RunSpec{Cmd: "true", Cwd: "/no/such/dir"}, nil, 1 << 20},
		{"output cut at the limit", guest.RunSpec{Cmd: printBig + "; " + printBig + " >&2"}, nil, 1000},
		{"output of exactly the limit", guest.RunSpec{Cmd: "printf 1234567890"}, nil, 10},
		{"output that is not text", guest.RunSpec{Cmd: `printf 'a\377b'`}, nil, 1 << 20},
		{"a limit of nothing", guest.RunSpec{Cmd: "echo x"}, nil, 0},
	} {
		var got [2]Result
		for i, idle := range []time.Duration{0, -1} {
			e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
			sb := mustCreate(t, e.m, CreateRequest{})
			res, err := e.m.Run(context.Background(), sb.ID, tc.spec, tc.stdin, tc.limit)
			if err != nil {
				t.Fatalf("%s (connection kept: %v): %v", tc.name, idle == 0, err)
			}
			if (connOf(e, sb.ID) != nil) != (idle == 0) {
				t.Fatalf("%s: connection kept = %v with ConnectionIdle %v", tc.name, connOf(e, sb.ID) != nil, idle)
			}
			got[i] = res
		}
		if !reflect.DeepEqual(got[0], got[1]) {
			t.Errorf("%s:\n  down the kept connection: %.300s\n  on a connection of its own: %.300s", tc.name, fmt.Sprintf("%+v", got[0]), fmt.Sprintf("%+v", got[1]))
		}
	}
	// And what they agree on is right.
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	run := func(spec guest.RunSpec, stdin []byte, limit int) Result {
		t.Helper()
		res, err := e.m.Run(context.Background(), sb.ID, spec, stdin, limit)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run(guest.RunSpec{Cmd: "echo out; echo err >&2; exit 3"}, nil, 1<<20); res != (Result{Stdout: "out\n", Stderr: "err\n", ExitCode: 3}) {
		t.Errorf("output and status: %+v", res)
	}
	if res := run(guest.RunSpec{Cmd: "sleep 30", TimeoutMS: 200}, nil, 1<<20); !res.TimedOut || res.Signal != "SIGKILL" || res.ExitCode != 137 {
		t.Errorf("timeout: %+v", res)
	}
	if res := run(guest.RunSpec{Argv: []string{"/no/such/binary"}}, nil, 1<<20); res.ExitCode != 127 || res.Error == "" {
		t.Errorf("cannot start: %+v", res)
	}
	if res := run(guest.RunSpec{Cmd: printBig + "; " + printBig + " >&2"}, nil, 1000); !res.Truncated || res.Stdout != big[:1000] || res.Stderr != big[:1000] {
		t.Errorf("cut at the limit: %d and %d bytes, truncated %v", len(res.Stdout), len(res.Stderr), res.Truncated)
	}
	if res := run(guest.RunSpec{Cmd: "printf 1234567890"}, nil, 10); res.Truncated || res.Stdout != "1234567890" {
		t.Errorf("exactly the limit: %+v", res)
	}
	if res := run(guest.RunSpec{Cmd: "wc -c | tr -d ' '"}, bytes.Repeat([]byte("x"), 700<<10), 1<<20); res.Stdout != "716800\n" {
		t.Errorf("stdin of several frames: %+v", res)
	}
}

func TestCommandsAtOnceShareOneConnectionAndStayApart(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	const n = 24
	var wg sync.WaitGroup
	results := make([]Result, n)
	errs := make([]error, n)
	start := time.Now()
	started := execs(e, func() {
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = e.m.Run(context.Background(), sb.ID,
					guest.RunSpec{Cmd: "cat; sleep 0.3; echo out " + strconv.Itoa(i) + "; echo err " + strconv.Itoa(i) + " >&2; exit " + strconv.Itoa(i)},
					[]byte("in "+strconv.Itoa(i)+"\n"), 1<<20)
			}()
		}
		wg.Wait()
	})
	for i := range n {
		want := Result{Stdout: "in " + strconv.Itoa(i) + "\nout " + strconv.Itoa(i) + "\n", Stderr: "err " + strconv.Itoa(i) + "\n", ExitCode: i}
		if errs[i] != nil || results[i] != want {
			t.Errorf("command %d: %+v, %v", i, results[i], errs[i])
		}
	}
	// The first commands arrive together and still open one connection.
	if started != 1 {
		t.Errorf("the engine started %d processes for %d commands at once", started, n)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("%d commands of 0.3 s at once took %v", n, d)
	}
}

func TestAConnectionNobodyUsesIsClosed(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = 40 * time.Second })
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Hour)})
	say(t, e.m, sb.ID, "true")
	first := connOf(e, sb.ID)

	e.clock.Advance(39 * time.Second)
	e.m.Sweep(ctx)
	if connOf(e, sb.ID) != first || first.over() {
		t.Fatal("closed after 39 of 40 seconds")
	}
	// A command is a use: the time starts again when it ends.
	say(t, e.m, sb.ID, "true")
	e.clock.Advance(39 * time.Second)
	e.m.Sweep(ctx)
	if connOf(e, sb.ID) != first || first.over() {
		t.Fatal("closed 39 seconds after a command")
	}
	e.clock.Advance(time.Second)
	e.m.Sweep(ctx)
	if connOf(e, sb.ID) != nil || !first.over() {
		t.Fatal("still open after 40 seconds without a command")
	}
	// The next command opens another, and is none the worse for it.
	if n := execs(e, func() {
		if got := say(t, e.m, sb.ID, "echo back"); got != "back" {
			t.Fatalf("after the connection was closed: %q", got)
		}
	}); n != 1 {
		t.Fatalf("the engine started %d processes for the command after", n)
	}
	if k := connOf(e, sb.ID); k == nil || k == first {
		t.Fatal("no new connection")
	}
}

func TestAConnectionWithACommandRunningIsNotClosedHoweverLongItTakes(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Hour)})
	say(t, e.m, sb.ID, "true")
	k := connOf(e, sb.ID)
	pidFile := filepath.Join(t.TempDir(), "pid")
	done := make(chan Result, 1)
	go func() {
		res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo $$ > " + pidFile + "; sleep 0.6; echo finished"}, nil, 1<<20)
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	pidIn(t, pidFile)
	e.clock.Advance(10 * DefaultConnectionIdle)
	e.m.Sweep(ctx)
	if k.over() {
		t.Fatal("closed with a command running")
	}
	if res := <-done; res.Stdout != "finished\n" {
		t.Fatalf("the command: %+v", res)
	}
	// Idle is counted from when the command ended, not from when it began.
	e.m.Sweep(ctx)
	if k.over() {
		t.Fatal("closed the moment its command ended")
	}
	e.clock.Advance(DefaultConnectionIdle)
	e.m.Sweep(ctx)
	if !k.over() {
		t.Fatal("not closed a full idle time after its command ended")
	}
}

func TestACommandWhoseCallerGivesUpIsStoppedAndTheConnectionGoesOn(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	say(t, e.m, sb.ID, "true")
	k := connOf(e, sb.ID)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo $$ > pid; sleep 30 & echo $! > child; wait", Cwd: dir}, nil, 1<<20)
		got <- err
	}()
	pid, child := pidIn(t, filepath.Join(dir, "pid")), pidIn(t, filepath.Join(dir, "child"))
	cancel()
	select {
	case err := <-got:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the caller that gave up was kept waiting")
	}
	procGone(t, pid)
	procGone(t, child)
	// Only that command was stopped.
	if n := execs(e, func() {
		if got := say(t, e.m, sb.ID, "echo next"); got != "next" {
			t.Fatalf("the command after: %q", got)
		}
	}); n != 0 || connOf(e, sb.ID) != k || k.over() {
		t.Fatalf("the connection did not survive a caller giving up (%d processes started)", n)
	}
	k.mu.Lock()
	left := len(k.runs)
	k.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d commands still counted on the connection", left)
	}
	// A caller that had given up before it asked gets that for an answer.
	if _, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("a caller that had already given up: %v", err)
	}
}

func TestACommandCutOffByItsSandboxBeingKilledIsToldThereIsNoSuchSandbox(t *testing.T) {
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		ctx := context.Background()
		sb := mustCreate(t, e.m, CreateRequest{})
		dir := t.TempDir()
		got := make(chan error, 1)
		go func() {
			_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo $$ > pid; sleep 30", Cwd: dir}, nil, 1<<20)
			got <- err
		}()
		pid := pidIn(t, filepath.Join(dir, "pid"))
		k := connOf(e, sb.ID)
		if err := e.m.Kill(ctx, sb.ID); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-got:
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("connection kept %v: got %v", idle == 0, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the command of a sandbox that was killed never answered")
		}
		procGone(t, pid)
		if k != nil && !k.over() {
			t.Fatal("the connection of a sandbox that is gone is still open")
		}
	}
}

// The answer is decided while the sandbox is half gone: marked dying, its
// container on its way out, its record not yet dropped.
func TestACommandCutOffWhileItsSandboxIsKilledIsToldThereIsNoSuchSandbox(t *testing.T) {
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		ctx := context.Background()
		sb := mustCreate(t, e.m, CreateRequest{})
		dir := t.TempDir()
		got := make(chan error, 1)
		go func() {
			_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo $$ > pid; sleep 30", Cwd: dir}, nil, 1<<20)
			got <- err
		}()
		pidIn(t, filepath.Join(dir, "pid"))
		var answer error
		e.eng.OnRemove = func(id string) {
			// The container stops before the engine lets go of it, and the
			// command learns of it now, not after the removal.
			e.eng.Stop(id)
			select {
			case answer = <-got:
			case <-time.After(5 * time.Second):
				t.Error("the command of a sandbox being killed never answered")
			}
		}
		if err := e.m.Kill(ctx, sb.ID); err != nil {
			t.Fatal(err)
		}
		e.eng.OnRemove = nil
		if !errors.Is(answer, ErrNotFound) {
			t.Fatalf("connection kept %v: got %v", idle == 0, answer)
		}
	}
}

func TestACommandCutOffWhileItsSandboxLivesSaysItsConnectionWasLost(t *testing.T) {
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		ctx := context.Background()
		sb := mustCreate(t, e.m, CreateRequest{})
		dir := t.TempDir()
		got := make(chan error, 1)
		go func() {
			_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo $$ > pid; sleep 30", Cwd: dir}, nil, 1<<20)
			got <- err
		}()
		pid := pidIn(t, filepath.Join(dir, "pid"))
		// Its container dies behind the daemon's back.
		e.eng.Stop(containerOf(t, e, sb.ID))
		select {
		case err := <-got:
			if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "connection to the sandbox was lost") {
				t.Fatalf("connection kept %v: got %v", idle == 0, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the command of a sandbox whose container died never answered")
		}
		procGone(t, pid)
	}
}

func TestAConnectionThatEndedBetweenCommandsIsOpenedAgain(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	say(t, e.m, sb.ID, "true")
	first := connOf(e, sb.ID)
	// The helper went away behind the daemon's back.
	first.stream.Close()
	for range 100 {
		if first.over() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !first.over() {
		t.Fatal("the end of the connection went unnoticed")
	}
	if n := execs(e, func() {
		if got := say(t, e.m, sb.ID, "echo again"); got != "again" {
			t.Fatalf("got %q", got)
		}
	}); n != 1 {
		t.Fatalf("the engine started %d processes", n)
	}
	if k := connOf(e, sb.ID); k == nil || k == first || k.over() {
		t.Fatal("no new connection")
	}
}

// standIn plays the helper at the other end of a connection.
type standIn struct {
	fromDaemon *io.PipeReader
	toDaemon   *io.PipeWriter
	stream     *engine.ExecStream
}

func newStandIn(stderr string) *standIn {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	return &standIn{fromDaemon: inR, toDaemon: outW, stream: &engine.ExecStream{
		Stdin: inW, Stdout: outR, Stderr: func() string { return stderr },
		Closer: closerFunc(func() error {
			inW.Close()
			outR.Close()
			return nil
		}),
	}}
}

func (s *standIn) hello() {
	b, _ := json.Marshal(guest.Hello{Version: guest.Version})
	guest.WriteMux(s.toDaemon, guest.FrameHello, 0, b)
}

// spec reads frames until the next command and returns its number.
func (s *standIn) spec() (uint32, bool) {
	for {
		typ, id, _, err := guest.ReadMux(s.fromDaemon)
		if err != nil {
			return 0, false
		}
		if typ == guest.FrameSpec {
			return id, true
		}
	}
}

func TestASandboxOfAnEarlierBuildRunsCommandsTheOldWay(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var asked atomic.Int32
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) {
			return nil
		}
		asked.Add(1)
		// What the helper of the build before says, and how it ends.
		s := newStandIn(`guest: unknown command "serve"`)
		s.toDaemon.Close()
		return s.stream
	}
	for i := range 3 {
		if n := execs(e, func() {
			if got := say(t, e.m, sb.ID, "echo old way"); got != "old way" {
				t.Fatalf("got %q", got)
			}
		}); (i == 0 && n != 2) || (i > 0 && n != 1) {
			t.Fatalf("command %d: the engine started %d processes", i, n)
		}
	}
	if asked.Load() != 1 {
		t.Fatalf("a helper that cannot keep a connection was asked %d times", asked.Load())
	}
	if connOf(e, sb.ID) != nil {
		t.Fatal("a connection is recorded")
	}
	// It is that sandbox's helper, not the host's: the next one is asked.
	e.eng.ExecHook = nil
	other := mustCreate(t, e.m, CreateRequest{})
	say(t, e.m, other.ID, "true")
	if connOf(e, other.ID) == nil {
		t.Fatal("no connection for a sandbox of this build")
	}
}

func TestAHelperThatCannotBeAskedNowIsAskedAgainLater(t *testing.T) {
	for name, answer := range map[string]func() *engine.ExecStream{
		"ends without a word": func() *engine.ExecStream {
			s := newStandIn("")
			s.toDaemon.Close()
			return s.stream
		},
		"ends with another complaint": func() *engine.ExecStream {
			s := newStandIn("guest: out of memory")
			s.toDaemon.Close()
			return s.stream
		},
		"says something that is not hello": func() *engine.ExecStream {
			s := newStandIn("")
			go guest.WriteMux(s.toDaemon, guest.FrameStdout, 0, []byte(`{"version":"2"}`))
			return s.stream
		},
		"says a hello that is not one": func() *engine.ExecStream {
			s := newStandIn("")
			go guest.WriteMux(s.toDaemon, guest.FrameHello, 0, []byte("{not json"))
			return s.stream
		},
		"says nothing": func() *engine.ExecStream { return newStandIn("").stream },
	} {
		e := setup(t, 0, nil)
		e.m.helloWait = 150 * time.Millisecond
		e.m.openRetry = 400 * time.Millisecond
		sb := mustCreate(t, e.m, CreateRequest{})
		var asked atomic.Int32
		e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
			if !isServe(spec) {
				return nil
			}
			asked.Add(1)
			return answer()
		}
		start := time.Now()
		for range 3 {
			if got := say(t, e.m, sb.ID, "echo own connection"); got != "own connection" {
				t.Fatalf("%s: got %q", name, got)
			}
		}
		// Asked once: the commands right after it are not made to wait for
		// a helper that just failed.
		if asked.Load() != 1 {
			t.Errorf("%s: asked %d times in three commands at once, want once", name, asked.Load())
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: three commands took %v", name, d)
		}
		// Later it is asked again, and a helper that answers now is kept.
		e.eng.ExecHook = nil
		time.Sleep(e.m.openRetry)
		say(t, e.m, sb.ID, "true")
		if connOf(e, sb.ID) == nil {
			t.Errorf("%s: no connection once the helper answers", name)
		}
	}
	// The engine refusing to start it is the same.
	e := setup(t, 0, nil)
	e.m.openRetry = 200 * time.Millisecond
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.SetFail("Exec", errors.New("engine is busy"))
	if _, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); err == nil || !strings.Contains(err.Error(), "engine is busy") {
		t.Fatalf("with an engine that starts nothing: %v", err)
	}
	e.eng.SetFail("Exec", nil)
	time.Sleep(e.m.openRetry)
	if got := say(t, e.m, sb.ID, "echo fine"); got != "fine" || connOf(e, sb.ID) == nil {
		t.Fatalf("afterwards: %q, connection %v", got, connOf(e, sb.ID))
	}
}

func TestACallerThatGivesUpWhileTheConnectionIsOpenedIsNotKeptWaiting(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	closed := make(chan struct{})
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) {
			return nil
		}
		s := newStandIn("")
		inner := s.stream.Closer
		s.stream.Closer = closerFunc(func() error { close(closed); return inner.Close() })
		return s.stream
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("got %v after %v", err, time.Since(start))
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the half-opened connection was left open")
	}
}

func TestAHelperThatStopsTakingInputCostsTheSandboxItsConnectionOnly(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.stall = 150 * time.Millisecond
	sb := mustCreate(t, e.m, CreateRequest{})
	var opened atomic.Int32
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) || opened.Add(1) > 1 {
			return nil
		}
		// It says hello and then reads nothing: whatever runs in a sandbox
		// can stop the helper.
		s := newStandIn("")
		go s.hello()
		return s.stream
	}
	start := time.Now()
	// The command was never taken, so it is sent down a new connection.
	if got := say(t, e.m, sb.ID, "echo through"); got != "through" {
		t.Fatalf("got %q", got)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 5*time.Second {
		t.Fatalf("took %v with a stall time of 150 ms", d)
	}
	if opened.Load() != 2 {
		t.Fatalf("%d connections opened", opened.Load())
	}
	if k := connOf(e, sb.ID); k == nil || k.over() {
		t.Fatal("no working connection afterwards")
	}
}

func TestWhatTheHelperSaysIsNotTakenOnTrust(t *testing.T) {
	// Each case is a helper that has been taken over by what runs in the
	// sandbox. The command it was sent is lost; the daemon is unharmed.
	for name, misbehave := range map[string]func(s *standIn, id uint32){
		"a frame too large to be one": func(s *standIn, id uint32) {
			s.toDaemon.Write([]byte{guest.FrameStdout, 0, 0, 0, byte(id), 0xff, 0xff, 0xff, 0xff})
		},
		"an exit that is not one": func(s *standIn, id uint32) {
			guest.WriteMux(s.toDaemon, guest.FrameExit, id, []byte("{not json"))
		},
		"a frame cut short": func(s *standIn, id uint32) {
			s.toDaemon.Write([]byte{guest.FrameStdout, 0, 0, 0, byte(id), 0, 0, 0, 9, 'x'})
			s.toDaemon.Close()
		},
		"the end, with no exit": func(s *standIn, id uint32) { s.toDaemon.Close() },
	} {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{})
		var opened atomic.Int32
		e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
			if !isServe(spec) || opened.Add(1) > 1 {
				return nil
			}
			s := newStandIn("")
			go func() {
				s.hello()
				if id, ok := s.spec(); ok {
					misbehave(s, id)
				}
			}()
			return s.stream
		}
		_, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
		if err == nil || !strings.Contains(err.Error(), "connection to the sandbox was lost") {
			t.Errorf("%s: got %v", name, err)
		}
		// The command may have run, so it is not sent a second time.
		if opened.Load() != 1 {
			t.Errorf("%s: %d connections opened for one command", name, opened.Load())
		}
		if got := say(t, e.m, sb.ID, "echo after"); got != "after" {
			t.Errorf("%s: the command after: %q", name, got)
		}
	}

	// Frames about commands that are not running change nothing, and output
	// past the limit is not kept, however much of it there is.
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) {
			return nil
		}
		s := newStandIn("")
		go func() {
			s.hello()
			for {
				id, ok := s.spec()
				if !ok {
					return
				}
				guest.WriteMux(s.toDaemon, guest.FrameStdout, id+1000, []byte("for nobody"))
				guest.WriteMux(s.toDaemon, guest.FrameExit, id+1000, []byte(`{"exit_code":9}`))
				guest.WriteMux(s.toDaemon, 0x7f, id, []byte("of a kind not known"))
				chunk := bytes.Repeat([]byte("y"), 1<<20)
				for range 64 {
					guest.WriteMux(s.toDaemon, guest.FrameStdout, id, chunk)
					guest.WriteMux(s.toDaemon, guest.FrameStderr, id, chunk)
				}
				guest.WriteMux(s.toDaemon, guest.FrameStarted, id, []byte(`{"pid":1}`))
				guest.WriteMux(s.toDaemon, guest.FrameExit, id, []byte(`{"exit_code":4}`))
				// And once more for a command that has ended.
				guest.WriteMux(s.toDaemon, guest.FrameStdout, id, []byte("late"))
				guest.WriteMux(s.toDaemon, guest.FrameExit, id, []byte(`{"exit_code":5}`))
			}
		}()
		return s.stream
	}
	for range 2 {
		res, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 100)
		if err != nil || res.ExitCode != 4 || !res.Truncated || res.Stdout != strings.Repeat("y", 100) || res.Stderr != strings.Repeat("y", 100) {
			t.Fatalf("got exit %d, %d and %d bytes, truncated %v, %v", res.ExitCode, len(res.Stdout), len(res.Stderr), res.Truncated, err)
		}
	}
	k := connOf(e, sb.ID)
	k.mu.Lock()
	left := len(k.runs)
	k.mu.Unlock()
	if left != 0 || k.over() {
		t.Fatalf("%d commands still counted, connection over: %v", left, k.over())
	}
}

func TestWithNoConnectionKeptEveryCommandGetsItsOwn(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	sb := mustCreate(t, e.m, CreateRequest{})
	var served atomic.Int32
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if isServe(spec) {
			served.Add(1)
		}
		return nil
	}
	for i := range 3 {
		if n := execs(e, func() { say(t, e.m, sb.ID, "true") }); n != 1 {
			t.Fatalf("command %d: the engine started %d processes", i, n)
		}
	}
	if served.Load() != 0 || connOf(e, sb.ID) != nil {
		t.Fatalf("a connection was opened %d times", served.Load())
	}
}

func TestTheDefaultIdleTimeAndWhatDoesNotGoDownTheConnection(t *testing.T) {
	e := setup(t, 0, nil)
	if e.m.cfg.ConnectionIdle != DefaultConnectionIdle || DefaultConnectionIdle != time.Minute {
		t.Fatalf("idle time %v", e.m.cfg.ConnectionIdle)
	}
	if e.m.helloWait != keptHello || e.m.stall != keptStall || keptStall < 5*time.Second || keptHello < 5*time.Second {
		t.Fatalf("waits: %v and %v", e.m.helloWait, e.m.stall)
	}
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	var served atomic.Int32
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if isServe(spec) {
			served.Add(1)
		}
		return nil
	}
	// Stdin of more than the helper would hold for a command.
	for _, size := range []int{keptStdin + 1, 3 << 20} {
		res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "wc -c | tr -d ' '"}, bytes.Repeat([]byte("x"), size), 1<<20)
		if err != nil || res.Stdout != strconv.Itoa(size)+"\n" {
			t.Fatalf("%d bytes of stdin: %+v, %v", size, res, err)
		}
	}
	// A request that is refused opens nothing.
	for _, spec := range []guest.RunSpec{{}, {Cmd: "true", Argv: []string{"true"}}, {Cmd: "true", TimeoutMS: -1}} {
		var inv *InvalidError
		if _, err := e.m.Run(ctx, sb.ID, spec, nil, 1<<20); !errors.As(err, &inv) {
			t.Fatalf("%+v: %v", spec, err)
		}
	}
	if _, err := e.m.Run(ctx, "sbx_none", guest.RunSpec{Cmd: "true"}, nil, 1<<20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such sandbox: %v", err)
	}
	if served.Load() != 0 {
		t.Fatalf("a connection was opened %d times", served.Load())
	}
	// Stdin of exactly as much does go down it.
	res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "wc -c | tr -d ' '"}, bytes.Repeat([]byte("x"), keptStdin), 1<<20)
	if err != nil || res.Stdout != strconv.Itoa(keptStdin)+"\n" || served.Load() != 1 {
		t.Fatalf("%d bytes of stdin: %+v, %v, opened %d", keptStdin, res, err, served.Load())
	}
	// A streamed command has a connection of its own, as before.
	if n := execs(e, func() {
		p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Cmd: "echo streamed"})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		for {
			ev, err := p.Next()
			if err != nil || ev.Type == "exit" {
				break
			}
		}
	}); n != 1 || served.Load() != 1 {
		t.Fatalf("a streamed command: %d processes, %d connections", n, served.Load())
	}
}

func TestAPausedSandboxKeepsItsConnection(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	say(t, e.m, sb.ID, "true")
	k := connOf(e, sb.ID)
	if _, err := e.m.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if n := execs(e, func() {
		if _, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); !errors.Is(err, ErrPaused) {
			t.Fatalf("a command for a paused sandbox: %v", err)
		}
	}); n != 0 {
		t.Fatalf("the engine started %d processes in a paused sandbox", n)
	}
	if _, err := e.m.Resume(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if n := execs(e, func() { say(t, e.m, sb.ID, "true") }); n != 0 || connOf(e, sb.ID) != k {
		t.Fatalf("after resuming: %d processes started, same connection %v", n, connOf(e, sb.ID) == k)
	}
}

func TestASuspendedSandboxComesBackWithANewConnection(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(30 * time.Second), Timeout: dur(time.Hour)})
	say(t, e.m, sb.ID, "true")
	first := connOf(e, sb.ID)
	// Idle for the sandbox, while its connection would be kept a minute.
	e.clock.Advance(30 * time.Second)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	for range 100 {
		if first.over() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !first.over() {
		t.Fatal("the connection outlived the container it led to")
	}
	if got := say(t, e.m, sb.ID, "echo back"); got != "back" {
		t.Fatalf("the command that brings it back: %q", got)
	}
	if k := connOf(e, sb.ID); k == nil || k == first || k.over() {
		t.Fatal("no new connection")
	} else if k.container == first.container {
		t.Fatal("the new connection leads to the container that is gone")
	}
}

func TestAConnectionToAnotherContainerIsNotUsed(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	say(t, e.m, sb.ID, "true")
	first := connOf(e, sb.ID)
	// As after a suspension whose end the connection has not seen yet.
	first.container = "another"
	if n := execs(e, func() { say(t, e.m, sb.ID, "true") }); n != 1 {
		t.Fatalf("the engine started %d processes", n)
	}
	if k := connOf(e, sb.ID); k == first || k.container == "another" {
		t.Fatal("the connection to another container is still the sandbox's")
	}
	if !first.over() {
		t.Fatal("the connection that was replaced is still open")
	}
}

func TestASandboxThatGoesWhileItsConnectionIsOpenedIsNotGivenOne(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	closed := make(chan struct{})
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) {
			return nil
		}
		// The sandbox is marked as going between the request for a
		// connection and the helper's answer.
		e.m.mu.Lock()
		e.m.boxes[sb.ID].dying = true
		e.m.mu.Unlock()
		s := newStandIn("")
		inner := s.stream.Closer
		s.stream.Closer = closerFunc(func() error { close(closed); return inner.Close() })
		go s.hello()
		return s.stream
	}
	k := e.m.keptFor(ctx, sb.ID, containerOf(t, e, sb.ID))
	if k != nil {
		t.Fatal("a sandbox that is going was given a connection")
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the connection nobody will use was left open")
	}
	if connOf(e, sb.ID) != nil {
		t.Fatal("a connection is recorded")
	}
	if e.m.keptFor(ctx, "sbx_none", "c") != nil {
		t.Fatal("a connection for no sandbox")
	}
}

func TestAHelperThatLeavesACommandUnansweredCostsThatCommandAndTheConnection(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.stall = 150 * time.Millisecond
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	var opened atomic.Int32
	let := make(chan struct{})
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) || opened.Add(1) > 1 {
			return nil
		}
		// It takes what it is sent and says nothing: stopped, by something
		// in the sandbox, after the daemon's frames reached it.
		s := newStandIn("")
		go func() {
			s.hello()
			io.Copy(io.Discard, s.fromDaemon)
			close(let)
		}()
		return s.stream
	}
	start := time.Now()
	_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
	if err == nil || !strings.Contains(err.Error(), "did not answer for the command") {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 5*time.Second {
		t.Fatalf("took %v with a wait of 150 ms", d)
	}
	// It may be started yet, so it is not sent again. Nothing else runs
	// over the connection, so the connection is closed, which has the
	// helper stop whatever it started.
	select {
	case <-let:
	case <-time.After(2 * time.Second):
		t.Fatal("the helper that left a command unanswered was not let go of")
	}
	if opened.Load() != 1 {
		t.Fatalf("%d connections opened for the command", opened.Load())
	}
	first := connOf(e, sb.ID)
	// The next command has a new connection, and a helper that answers.
	if got := say(t, e.m, sb.ID, "echo next"); got != "next" || opened.Load() != 2 {
		t.Fatalf("the next command: %q, %d connections opened", got, opened.Load())
	}
	if k := connOf(e, sb.ID); k == nil || k == first || k.over() {
		t.Fatal("no new connection")
	}
	// With nothing left running over it, the old one is closed.
	for range 100 {
		if first == nil || first.over() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if first != nil && !first.over() {
		t.Fatal("the connection that was given up is still open")
	}
}

func TestCommandsRunningOverAConnectionThatIsGivenUpAreLeftToEnd(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.stall = 150 * time.Millisecond
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	var opened atomic.Int32
	finish := make(chan struct{})
	stopped := make(chan uint32, 8)
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) || opened.Add(1) > 1 {
			return nil
		}
		s := newStandIn("")
		go func() {
			s.hello()
			// The first command is started and runs on. The second is taken
			// and never answered.
			one, ok := s.spec()
			if !ok {
				return
			}
			guest.WriteMux(s.toDaemon, guest.FrameStarted, one, []byte(`{"pid":7}`))
			go func() {
				for {
					typ, id, _, err := guest.ReadMux(s.fromDaemon)
					if err != nil {
						return
					}
					if typ == guest.FrameClose && id != one {
						stopped <- id
					}
				}
			}()
			<-finish
			guest.WriteMux(s.toDaemon, guest.FrameStdout, one, []byte("ran to its end"))
			guest.WriteMux(s.toDaemon, guest.FrameExit, one, []byte(`{"exit_code":0}`))
		}()
		return s.stream
	}
	long := make(chan Result, 1)
	go func() {
		res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "long"}, nil, 1<<20)
		if err != nil {
			t.Error(err)
		}
		long <- res
	}()
	for range 200 {
		if k := connOf(e, sb.ID); k != nil {
			k.mu.Lock()
			n := len(k.runs)
			k.mu.Unlock()
			if n == 1 {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	first := connOf(e, sb.ID)
	// Longer than the wait: a command that was answered may take any time.
	time.Sleep(300 * time.Millisecond)
	if first == nil || !first.usable() {
		t.Fatal("a connection whose command runs on was given up")
	}
	if _, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); err == nil || !strings.Contains(err.Error(), "did not answer for the command") {
		t.Fatalf("the unanswered command: %v", err)
	}
	if first.over() || first.usable() {
		t.Fatalf("the connection is over: %v, usable: %v; want it left open for its running command only", first.over(), first.usable())
	}
	// The helper may start it yet, and is asked to stop it if it does.
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the command that went unanswered was not asked to be stopped")
	}
	// A sweep lets go of it without closing it.
	e.m.Sweep(ctx)
	if connOf(e, sb.ID) == first || first.over() {
		t.Fatalf("after a sweep: still the sandbox's %v, over %v", connOf(e, sb.ID) == first, first.over())
	}
	if got := say(t, e.m, sb.ID, "echo elsewhere"); got != "elsewhere" || opened.Load() != 2 {
		t.Fatalf("a command meanwhile: %q, %d connections opened", got, opened.Load())
	}
	close(finish)
	select {
	case res := <-long:
		if res.Stdout != "ran to its end" || res.ExitCode != 0 {
			t.Fatalf("the command that was running: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command that was running never ended")
	}
	for range 100 {
		if first.over() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !first.over() {
		t.Fatal("the connection outlived its last command")
	}
}

// A helper that never says hello costs the first command the wait, and the
// commands at the same moment nothing more than a connection of their own.
func TestAHelperThatDoesNotSayHelloIsNotWaitedForByEveryCommand(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.helloWait = 300 * time.Millisecond
	sb := mustCreate(t, e.m, CreateRequest{})
	var asked atomic.Int32
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) {
			return nil
		}
		asked.Add(1)
		return newStandIn("").stream
	}
	start := time.Now()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "echo own"}, nil, 1<<20); err != nil || res.Stdout != "own\n" {
				t.Errorf("got %+v, %v", res, err)
			}
		}()
	}
	wg.Wait()
	if d := time.Since(start); d > 3*e.m.helloWait {
		t.Fatalf("eight commands took %v with a hello wait of %v", d, e.m.helloWait)
	}
	if asked.Load() != 1 {
		t.Fatalf("the helper was asked %d times", asked.Load())
	}
}

// A command that waits while another request opens the connection gives up
// when its caller does.
func TestACommandWaitingForTheConnectionGivesUpWithItsCaller(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.helloWait = 3 * time.Second
	sb := mustCreate(t, e.m, CreateRequest{})
	opening := make(chan struct{})
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) {
			return nil
		}
		close(opening)
		return newStandIn("").stream
	}
	go e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
	<-opening
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	dir := t.TempDir()
	var err error
	// Nor is it sent another way: the engine starts nothing for it.
	if n := execs(e, func() {
		_, err = e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "touch ran", Cwd: dir}, nil, 1<<20)
	}); n != 0 {
		t.Fatalf("the engine started %d processes for a caller that gave up", n)
	}
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("got %v after %v", err, time.Since(start))
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("the command of a caller that gave up ran")
	}
}

// An engine that hangs while it starts the helper holds the caller no longer
// than the caller is willing to wait.
func TestAnEngineThatHangsWhileTheConnectionIsOpenedDoesNotHoldTheCaller(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.BeforeExec = func(ctx context.Context, spec engine.ExecSpec) error {
		if !isServe(spec) {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("got %v after %v", err, time.Since(start))
	}
	e.m.mu.Lock()
	busy := len(e.m.boxes[sb.ID].leases)
	e.m.mu.Unlock()
	if busy != 0 {
		t.Fatalf("the sandbox counts %d commands under way after the caller gave up", busy)
	}
	// A caller that gave up says nothing about the helper: the next command
	// opens a connection.
	e.eng.BeforeExec = nil
	say(t, e.m, sb.ID, "true")
	if connOf(e, sb.ID) == nil {
		t.Fatal("no connection after a caller gave up while it was opened")
	}
}

// answerLater stands in for a helper that says hello once frozen is closed,
// takes a command and then nothing more, neither its stdin nor anything
// else, until let is closed. It then answers for it with an exit status of
// zero.
func answerLater(frozen, let <-chan struct{}, got chan<- uint32) *engine.ExecStream {
	s := newStandIn("")
	go func() {
		<-frozen
		s.hello()
		for {
			id, ok := s.spec()
			if !ok {
				return
			}
			got <- id
			<-let
			b, _ := json.Marshal(guest.Exit{})
			guest.WriteMux(s.toDaemon, guest.FrameExit, id, b)
		}
	}()
	return s.stream
}

// freezeOnOpen gives the engine's stand-in for the helper of a sandbox's next
// connection for commands. When the daemon opens that connection, the engine
// freezes the sandbox for hold, for a snapshot or as a pause, and then thaws
// it. done is closed once the sandbox runs again.
//
// helper makes the stand-in. frozen is closed once the sandbox is frozen, and
// thawing when the freeze ends, a moment before the engine thaws the sandbox.
// A stand-in that says hello once frozen is closed, and takes up again once
// thawing is closed, is quiet only while the sandbox is frozen. A helper that
// is quiet while its sandbox runs has stopped, and the daemon writes its
// state file before a snapshot freezes the sandbox and after a thaw, for as
// long as the disk takes.
func freezeOnOpen(t *testing.T, e *env, id, freeze string, hold time.Duration,
	helper func(frozen, thawing <-chan struct{}) *engine.ExecStream) (hook func(engine.ExecSpec) *engine.ExecStream, done <-chan struct{}) {
	ctx := context.Background()
	frozen, thawing, over := make(chan struct{}), make(chan struct{}), make(chan struct{})
	held := func() {
		close(frozen)
		time.Sleep(hold)
		close(thawing)
	}
	if freeze == "snapshot" {
		e.eng.OnCommit = func(string) { held() }
	}
	return func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) {
			return nil
		}
		go func() {
			defer close(over)
			switch freeze {
			case "snapshot":
				if _, err := e.m.Snapshot(ctx, id, nil); err != nil {
					t.Error(err)
				}
			case "pause":
				if _, err := e.m.Pause(ctx, id); err != nil {
					t.Error(err)
					return
				}
				held()
				if _, err := e.m.Resume(ctx, id); err != nil {
					t.Error(err)
				}
			}
		}()
		return helper(frozen, thawing)
	}, over
}

// The engine freezes a sandbox while it saves a snapshot of it, and while it
// is paused. Its helper cannot answer then; that is not a helper something in
// the sandbox stopped.
func TestACommandUnderWayWhileTheSandboxIsFrozenIsNotGivenUp(t *testing.T) {
	for _, tc := range []struct {
		freeze string
		stdin  []byte
	}{
		// Without stdin, the wait is for the helper's first answer; with
		// stdin still on its way, it is for the helper to take a frame.
		{"snapshot", nil}, {"pause", nil},
		{"snapshot", bytes.Repeat([]byte("x"), 300<<10)}, {"pause", bytes.Repeat([]byte("x"), 300<<10)},
	} {
		freeze := tc.freeze
		e := setup(t, 0, nil)
		e.m.stall = 300 * time.Millisecond
		ctx := context.Background()
		sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Hour)})
		got := make(chan uint32, 4)
		// Frozen for four times the wait, then the helper answers.
		hook, thawed := freezeOnOpen(t, e, sb.ID, freeze, 4*e.m.stall, func(frozen, thawing <-chan struct{}) *engine.ExecStream {
			return answerLater(frozen, thawing, got)
		})
		e.eng.ExecHook = hook
		answer := make(chan error, 1)
		go func() {
			_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "cat"}, tc.stdin, 1<<20)
			answer <- err
		}()
		<-got
		k := connOf(e, sb.ID)
		select {
		case err := <-answer:
			if err != nil {
				t.Fatalf("%s, %d bytes of stdin: %v", freeze, len(tc.stdin), err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s, %d bytes of stdin: no answer", freeze, len(tc.stdin))
		}
		<-thawed
		if connOf(e, sb.ID) != k || k.over() || !k.usable() {
			t.Fatalf("%s, %d bytes of stdin: the connection was given up", freeze, len(tc.stdin))
		}
	}
}

// A freeze puts off the wait for an answer; it does not end it. A helper that
// says nothing once the sandbox runs again is given up as before.
func TestAHelperThatSaysNothingAfterAFreezeIsStillGivenUp(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.stall = 150 * time.Millisecond
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	never := make(chan struct{})
	defer close(never)
	got := make(chan uint32, 4)
	hook, thawed := freezeOnOpen(t, e, sb.ID, "snapshot", 2*e.m.stall, func(frozen, _ <-chan struct{}) *engine.ExecStream {
		return answerLater(frozen, never, got)
	})
	e.eng.ExecHook = hook
	answer := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
		answer <- err
	}()
	<-got
	<-thawed
	select {
	case err := <-answer:
		if err == nil || !strings.Contains(err.Error(), "did not answer for the command") {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a helper that says nothing after a freeze of 300 ms was waited for more than 5 s")
	}
	if d := time.Since(start); d < 2*e.m.stall {
		t.Fatalf("given up after %v, during the freeze", d)
	}
}

// A command for a sandbox that is frozen for a snapshot is refused the same
// way whichever way it would go, and nothing is sent to the helper.
func TestANewCommandWhileTheSandboxIsSnapshottedIsAnsweredAsBefore(t *testing.T) {
	var answers [2]string
	for i, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		ctx := context.Background()
		sb := mustCreate(t, e.m, CreateRequest{})
		say(t, e.m, sb.ID, "true")
		dir := t.TempDir()
		e.eng.OnCommit = func(string) {
			_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "touch ran", Cwd: dir}, nil, 1<<20)
			answers[i] = fmt.Sprint(err)
		}
		if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
			t.Fatalf("connection kept %v: the command ran in a frozen sandbox", idle == 0)
		}
		if k := connOf(e, sb.ID); idle == 0 && (k == nil || !k.usable()) {
			t.Fatal("the connection did not outlast the snapshot")
		}
	}
	if answers[0] == "<nil>" || answers[0] != answers[1] {
		t.Fatalf("kept: %s; own connection: %s", answers[0], answers[1])
	}
}

// stdin that takes longer to go than the wait for an answer, a little at a
// time, is a helper at work, not one that was stopped.
func TestStdinThatTakesLongToGoIsNotTakenForAHelperThatDoesNotAnswer(t *testing.T) {
	// "at once" answers when it gets the command, "after its input" once it
	// took all of the input, and "early" ends the command without reading
	// its input. A helper that takes what it is sent is at work.
	for _, mode := range []string{"at once", "after its input", "early"} {
		early := mode == "early"
		e := setup(t, 0, nil)
		e.m.stall = 150 * time.Millisecond
		sb := mustCreate(t, e.m, CreateRequest{})
		e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
			if !isServe(spec) {
				return nil
			}
			s := newStandIn("")
			go func() {
				s.hello()
				for {
					typ, id, _, err := guest.ReadMux(s.fromDaemon)
					if err != nil {
						return
					}
					exit, _ := json.Marshal(guest.Exit{})
					started, _ := json.Marshal(guest.Started{PID: 1})
					switch {
					case typ == guest.FrameSpec:
						if mode != "after its input" {
							guest.WriteMux(s.toDaemon, guest.FrameStarted, id, started)
						}
						if early {
							// The command ends without reading its input.
							guest.WriteMux(s.toDaemon, guest.FrameExit, id, exit)
						}
					case typ == guest.FrameStdin:
						time.Sleep(e.m.stall * 2 / 3)
					case typ == guest.FrameStdinEOF && !early:
						if mode == "after its input" {
							// Well inside the wait, counted from the end
							// of the input.
							time.Sleep(e.m.stall / 3)
							guest.WriteMux(s.toDaemon, guest.FrameStarted, id, started)
						}
						guest.WriteMux(s.toDaemon, guest.FrameExit, id, exit)
					}
				}
			}()
			return s.stream
		}
		for i := range 6 {
			// Three frames of stdin, each taken in two thirds of the wait.
			_, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "cat"}, bytes.Repeat([]byte("x"), 700<<10), 1<<20)
			if err != nil {
				t.Fatalf("answered %s, command %d: %v", mode, i, err)
			}
		}
		if k := connOf(e, sb.ID); k == nil || !k.usable() {
			t.Fatalf("answered %s: the connection was given up", mode)
		}
	}
}

// A connection given up with nothing left over it is closed, not kept open
// for the life of the container.
func TestAConnectionGivenUpWithNothingOverItIsClosed(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.stall = 100 * time.Millisecond
	sb := mustCreate(t, e.m, CreateRequest{})
	var opened atomic.Int32
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) || opened.Add(1) > 1 {
			return nil
		}
		s := newStandIn("")
		go func() {
			s.hello()
			io.Copy(io.Discard, s.fromDaemon)
		}()
		return s.stream
	}
	if _, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); err == nil {
		t.Fatal("a helper that says nothing answered")
	}
	first := connOf(e, sb.ID)
	for range 100 {
		if first == nil || first.over() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the connection given up is still open with nothing over it")
}

// A sandbox started by an earlier build comes back from being suspended in a
// new container, with the helper of this build, which can keep a connection.
func TestASandboxOfAnEarlierBuildKeepsAConnectionOnceItComesBack(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(30 * time.Second), Timeout: dur(time.Hour)})
	old := containerOf(t, e, sb.ID)
	e.eng.ExecIn = func(id string, spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) || id != old {
			return nil
		}
		s := newStandIn(`guest: unknown command "serve"`)
		s.toDaemon.Close()
		return s.stream
	}
	say(t, e.m, sb.ID, "true")
	if connOf(e, sb.ID) != nil {
		t.Fatal("a connection to the helper of an earlier build")
	}
	e.clock.Advance(30 * time.Second)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	say(t, e.m, sb.ID, "true")
	if k := connOf(e, sb.ID); k == nil || k.container == old {
		t.Fatal("the sandbox that came back keeps no connection")
	}
}

// The helper's answer and the end of the wait for it can come at the same
// moment. The test holds the daemon at that moment, has the answer come in,
// and then lets the daemon go on: the answer wins.
func TestAnAnswerThatComesWithTheEndOfTheWaitIsKept(t *testing.T) {
	for _, answer := range []string{"started", "ended"} {
		e := setup(t, 0, nil)
		e.m.stall = 150 * time.Millisecond
		sb := mustCreate(t, e.m, CreateRequest{})
		got := make(chan uint32, 1)
		now, said, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
		e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
			if !isServe(spec) {
				return nil
			}
			s := newStandIn("")
			go func() {
				s.hello()
				exit, _ := json.Marshal(guest.Exit{})
				started, _ := json.Marshal(guest.Started{PID: 1})
				// The first command, which opens the connection, is
				// answered at once.
				id, ok := s.spec()
				if !ok {
					return
				}
				guest.WriteMux(s.toDaemon, guest.FrameExit, id, exit)
				if id, ok = s.spec(); !ok {
					return
				}
				got <- id
				<-now
				guest.WriteMux(s.toDaemon, guest.FrameStarted, id, started)
				if answer == "ended" {
					guest.WriteMux(s.toDaemon, guest.FrameExit, id, exit)
				}
				close(said)
				<-finish
				guest.WriteMux(s.toDaemon, guest.FrameExit, id, exit)
				io.Copy(io.Discard, s.fromDaemon)
			}()
			return s.stream
		}
		say(t, e.m, sb.ID, "true")
		k := connOf(e, sb.ID)
		// Nothing runs over the connection now, so nothing reads held.
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		k.held = func() bool {
			once.Do(func() { close(entered) })
			<-release
			return false
		}
		done := make(chan error, 1)
		go func() {
			_, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
			done <- err
		}()
		<-got
		// The wait ended, and the daemon is about to act on that.
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the wait for the answer never ended")
		}
		close(now)
		<-said
		// The answer is read in once the stand-in wrote it.
		time.Sleep(50 * time.Millisecond)
		close(release)
		if answer == "started" {
			time.Sleep(2 * e.m.stall)
			close(finish)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("answer %s: %v", answer, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("answer %s: no result", answer)
		}
		if answer == "ended" {
			close(finish)
		}
		if !k.usable() {
			t.Fatalf("answer %s: the connection was given up", answer)
		}
	}
}

// Before the daemon gives up a helper that does not take a frame, it asks
// whether the sandbox was frozen. The manager answers under its lock, and it
// holds that lock while it writes its state file, which on a slow disk takes
// longer than the wait itself. A helper that takes the frame while the daemon
// waits for that answer has taken it: the command is answered, and the
// connection stays.
func TestAFrameTakenWhileTheDaemonAsksAboutAFreezeKeepsTheConnection(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.stall = 150 * time.Millisecond
	sb := mustCreate(t, e.m, CreateRequest{})
	got, take, sent := make(chan uint32, 1), make(chan struct{}), make(chan struct{})
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if !isServe(spec) {
			return nil
		}
		s := newStandIn("")
		go func() {
			s.hello()
			exit, _ := json.Marshal(guest.Exit{})
			// The first command, which opens the connection, is answered at
			// once.
			id, ok := s.spec()
			if !ok {
				return
			}
			guest.WriteMux(s.toDaemon, guest.FrameExit, id, exit)
			if id, ok = s.spec(); !ok {
				return
			}
			got <- id
			<-take
			// Each frame of the second command, up to the end of its stdin.
			for {
				typ, _, _, err := guest.ReadMux(s.fromDaemon)
				if err != nil {
					return
				}
				if typ == guest.FrameStdinEOF {
					break
				}
			}
			close(sent)
			guest.WriteMux(s.toDaemon, guest.FrameExit, id, exit)
			io.Copy(io.Discard, s.fromDaemon)
		}()
		return s.stream
	}
	say(t, e.m, sb.ID, "true")
	k := connOf(e, sb.ID)
	// The manager is slow to answer whether the sandbox was frozen.
	asked, answer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	k.held = func() bool {
		once.Do(func() { close(asked) })
		<-answer
		return false
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "cat"}, bytes.Repeat([]byte("x"), 100<<10), 1<<20)
		done <- err
	}()
	<-got
	// The helper took nothing of the stdin for the whole wait, and the daemon
	// asks. The helper takes the stdin now.
	<-asked
	close(take)
	// The rest of the command goes once the daemon knows that the frame was
	// taken. A daemon that waits for the answer first sends nothing more,
	// and the answer comes after 5 s here.
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
	}
	close(answer)
	if err := <-done; err != nil {
		t.Fatalf("a command whose stdin the helper took: %v", err)
	}
	if connOf(e, sb.ID) != k || k.over() || !k.usable() {
		t.Fatal("the connection of a helper that took its frame was given up")
	}
}

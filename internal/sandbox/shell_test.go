package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// session opens a terminal in a sandbox and gives back the shell with a
// reader of what the terminal shows.
func session(t *testing.T, m *Manager, id string, req ShellRequest) (*Shell, *bufio.Reader) {
	t.Helper()
	sh, err := m.Shell(context.Background(), id, req)
	if err != nil {
		t.Fatalf("shell in %s: %v", id, err)
	}
	t.Cleanup(func() { sh.Close() })
	return sh, bufio.NewReader(shows{sh})
}

// shows is what the terminal of a session shows, as one stream: a terminal
// joins the two outputs of a program into one.
type shows struct{ sh *Shell }

func (s shows) Read(p []byte) (int, error) {
	n, _, err := s.sh.Next(p)
	return n, err
}

// twoOutputs reads the one stream of a session and keeps the two outputs
// of the program apart, as a client does.
type twoOutputs struct {
	sh *Shell
	// kept is what each output carried and the test has not read yet.
	kept [2][]byte
}

func (o *twoOutputs) at(stderr bool) *[]byte {
	if stderr {
		return &o.kept[1]
	}
	return &o.kept[0]
}

// await reads until one output holds want, and gives what that output
// carried up to there. stderr picks the error output of the program. What
// the other output carried meanwhile is kept for the next call.
func (o *twoOutputs) await(t *testing.T, stderr bool, want string) string {
	t.Helper()
	for !strings.Contains(string(*o.at(stderr)), want) {
		p := make([]byte, 4096)
		n, isErr, err := o.sh.Next(p)
		if n > 0 {
			*o.at(isErr) = append(*o.at(isErr), p[:n]...)
		}
		if err != nil {
			t.Fatalf("the session ended before the output held %q; it held %q and %q: %v", want, o.kept[0], o.kept[1], err)
		}
	}
	got := string(*o.at(stderr))
	*o.at(stderr) = nil
	return got
}

// typeLine types a line into a terminal.
func typeLine(t *testing.T, sh *Shell, line string) {
	t.Helper()
	if _, err := sh.Write([]byte(line + "\n")); err != nil {
		t.Fatalf("typing %q: %v", line, err)
	}
}

// awaitLine reads lines from a terminal until one holds want.
func awaitLine(t *testing.T, r *bufio.Reader, want string) string {
	t.Helper()
	for {
		line, err := r.ReadString('\n')
		if strings.Contains(line, want) {
			return strings.TrimRight(line, "\r\n")
		}
		if err != nil {
			t.Fatalf("the terminal ended before it showed %q: %v", want, err)
		}
	}
}

// A session carries what is typed and ends with the exit code of its
// command, which is the exit code of a terminal session.
func TestAShellSessionCarriesTypingAndEndsWithTheCommandsExitCode(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, r := session(t, e.m, sb.ID, ShellRequest{Terminal: true, Cols: 100, Rows: 40})

	typeLine(t, sh, "hello there")
	awaitLine(t, r, "hello there")
	typeLine(t, sh, "exit 7")
	code, err := sh.Wait(context.Background())
	if err != nil || code != 7 {
		t.Fatalf("the session ended with %d, %v; want 7", code, err)
	}
}

// Without a command of its own a session starts the sandbox's own shell:
// bash where the image has it, and sh where it does not.
func TestAShellSessionWithoutACommandStartsTheSandboxsOwnShell(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var argv []string
	var env []string
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		argv, env = spec.Argv, spec.Env
		return nil
	}
	session(t, e.m, sb.ID, ShellRequest{Terminal: true})

	line := strings.Join(argv, " ")
	for _, want := range []string{"/bin/sh", "/bin/bash", "exec"} {
		if !strings.Contains(line, want) {
			t.Fatalf("the session ran %v; it must look for %q", argv, want)
		}
	}
	if !strings.Contains(strings.Join(env, " "), "TERM=") {
		t.Fatalf("the session ran with %v; a terminal needs TERM", env)
	}
}

// The program of a session carries the name of its session, so the daemon
// can end what the session left when the person goes away.
func TestTheProgramOfAShellSessionCarriesTheNameOfItsSession(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var env []string
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		env = spec.Env
		return nil
	}
	session(t, e.m, sb.ID, ShellRequest{Terminal: true, Env: map[string]string{"K": "V"}})

	var mark string
	for _, kv := range env {
		if name, value, _ := strings.Cut(kv, "="); name == SessionEnv {
			mark = value
		}
	}
	if mark == "" {
		t.Fatalf("the session ran with %v; it must carry %s", env, SessionEnv)
	}
	if !strings.Contains(strings.Join(env, " "), "K=V") {
		t.Fatalf("the session ran with %v; it must keep the client's own variables", env)
	}
	// Two sessions are two names, so one hangup ends one session.
	var second string
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		for _, kv := range spec.Env {
			if name, value, _ := strings.Cut(kv, "="); name == SessionEnv {
				second = value
			}
		}
		return nil
	}
	session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	if second == "" || second == mark {
		t.Fatalf("the second session is named %q and the first %q; each needs its own", second, mark)
	}
}

// A client cannot name the session itself. With that it could hide a
// session from the hangup, or end the session of somebody else.
func TestAShellSessionCannotSetTheNameOfItsSession(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var inv *InvalidError
	_, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Terminal: true, Env: map[string]string{SessionEnv: "term_other"}})
	if !errors.As(err, &inv) {
		t.Fatalf("a session that set %s: %v, want InvalidError", SessionEnv, err)
	}
}

// A hangup for a sandbox that is gone is not a failure: there is nothing
// left to end.
func TestAHangUpForASandboxThatIsGoneIsNotAFailure(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	if err := e.m.Kill(context.Background(), sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := sh.HangUp(context.Background()); err != nil {
		t.Fatalf("a hangup for a sandbox that is gone: %v", err)
	}
}

// A hangup for a suspended sandbox is not a failure either, and it must not
// wake the sandbox: a suspended sandbox has no container, so the processes
// of the session went with the container it had.
func TestAHangUpForASuspendedSandboxWakesNothing(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	sh.Close()
	e.clock.Advance(2 * time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v, want the one sandbox", got)
	}

	if err := sh.HangUp(ctx); err != nil {
		t.Fatalf("a hangup for a suspended sandbox: %v", err)
	}
	if got, _ := e.m.Get(sb.ID); got.State != StateSuspended {
		t.Fatalf("the sandbox is %s after a hangup, want suspended: the hangup woke it", got.State)
	}
	if calls := e.eng.HangUps(); len(calls) != 0 {
		t.Fatalf("the daemon sent %+v to a suspended sandbox, want none", calls)
	}
}

// A sandbox that goes while its hangup is under way is not a failure. The
// line of shell of an older helper then runs in a sandbox that is no longer
// there, and what the session left went with the container.
func TestAHangUpForASandboxThatGoesUnderItIsNotAFailure(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	killed := false
	e.eng.BeforeExec = func(_ context.Context, spec engine.ExecSpec) error {
		if len(spec.Argv) == 3 && spec.Argv[1] == "hangup" && !killed {
			killed = true
			if err := e.m.Kill(ctx, sb.ID); err != nil {
				t.Errorf("killing the sandbox under the hangup: %v", err)
			}
		}
		return nil
	}
	if err := sh.HangUp(ctx); err != nil {
		t.Fatalf("a hangup for a sandbox that went under it: %v", err)
	}
}

// A hangup that the sandbox could not run at all is a failure. A hangup that
// could not be sent is never reported as done, whichever of the two attempts
// could not be made.
func TestAHangUpTheSandboxCouldNotRunIsAFailure(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	// Neither the helper's command nor the line of shell for an older
	// helper can start.
	e.eng.Fail = map[string]error{"Exec": errors.New("the engine cannot start a process")}

	if err := sh.HangUp(context.Background()); err == nil {
		t.Fatal("a hangup the sandbox could not run was reported as done")
	}
	if open := e.eng.TTYsOpen(); open != 1 {
		t.Fatalf("%d terminals are open, want 1: nothing was sent", open)
	}
}

// A question that the sandbox does not answer in time is a sandbox that is
// slow, and the daemon says so. The hangup reads that answer: a helper of an
// earlier build is one that answered, and not one that said nothing yet.
//
// The two bounds of the hangup are the same length, so which of them ends
// the wait is not fixed. The answer says which happened, and not the bound.
func TestAQuestionTheSandboxDoesNotAnswerInTimeSaysSo(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	// The command starts and the helper answers nothing at all.
	e.eng.ExecIn = func(_ string, spec engine.ExecSpec) *engine.ExecStream {
		if len(spec.Argv) == 3 && spec.Argv[1] == "hangup" {
			silent := newStandIn("")
			t.Cleanup(func() { silent.toDaemon.Close() })
			return silent.stream
		}
		return nil
	}

	_, err := e.m.askAs(context.Background(), containerOf(t, e, sb.ID), "", 50*time.Millisecond, "hangup", "term_x")
	if !errors.Is(err, errAskTimedOut) {
		t.Fatalf("a question the sandbox left unanswered gave %v, want errAskTimedOut", err)
	}
}

// A helper that does not answer in time is not a helper of an earlier build.
// The daemon says that it could not end what the session left, and it does
// not run the line of shell in a sandbox whose helper is there.
func TestAHelperThatDoesNotAnswerInTimeIsNotTakenForAnOlderOne(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	var mu sync.Mutex
	var execs []string
	e.eng.BeforeExec = func(ctx context.Context, spec engine.ExecSpec) error {
		mu.Lock()
		execs = append(execs, strings.Join(spec.Argv, " "))
		mu.Unlock()
		if len(spec.Argv) == 3 && spec.Argv[1] == "hangup" {
			// The helper is asked and never answers, so the deadline of the
			// caller is what ends the hangup.
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	err := sh.HangUp(ctx)
	if err == nil {
		t.Fatal("a hangup whose helper never answered was reported as done")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, argv := range execs {
		if strings.Contains(argv, "serve") || strings.Contains(argv, "/proc") {
			t.Fatalf("the daemon ran the line of shell of an older helper: %q (all: %q)", argv, execs)
		}
	}
}

// The size of the terminal goes to the sandbox when the session starts and
// each time the terminal changes size.
func TestAShellSessionPassesOnTheSizeOfTheTerminal(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, r := session(t, e.m, sb.ID, ShellRequest{Terminal: true, Cols: 100, Rows: 40})

	typeLine(t, sh, "size")
	if got := awaitLine(t, r, "x"); !strings.Contains(got, "100x40") {
		t.Fatalf("the terminal is %q, want 100x40", got)
	}
	if err := sh.Resize(context.Background(), 132, 50); err != nil {
		t.Fatal(err)
	}
	awaitLine(t, r, "resized 132x50")
	typeLine(t, sh, "size")
	if got := awaitLine(t, r, "x5"); !strings.Contains(got, "132x50") {
		t.Fatalf("after the resize the terminal is %q, want 132x50", got)
	}
}

// A session that is open is use of the sandbox: nothing suspends a sandbox
// under the person at its terminal. The idle time starts again when the
// session ends.
func TestAnOpenShellSessionKeepsItsSandboxFromBeingSuspended(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})

	e.clock.Advance(10 * time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 0 {
		t.Fatalf("suspended %v while a terminal was open in it", got)
	}
	if err := sh.Close(); err != nil {
		t.Fatal(err)
	}
	if got := e.m.Reclaim(context.Background()); len(got) != 0 {
		t.Fatalf("suspended %v the moment its terminal closed; the idle time starts again", got)
	}
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("suspended %v after the idle time, want [%s]", got, sb.ID)
	}
}

// A session brings a suspended sandbox back, as a command does.
func TestAShellSessionWakesASuspendedSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	e.clock.Advance(2 * time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 1 {
		t.Fatalf("suspended %v, want the one sandbox", got)
	}
	if got, _ := e.m.Get(sb.ID); got.State != StateSuspended {
		t.Fatalf("state is %s, want suspended", got.State)
	}

	sh, r := session(t, e.m, sb.ID, ShellRequest{Terminal: true, Cols: 80, Rows: 24})
	typeLine(t, sh, "awake")
	awaitLine(t, r, "awake")
	if got, _ := e.m.Get(sb.ID); got.State != StateRunning {
		t.Fatalf("state is %s after a terminal was opened, want running", got.State)
	}
}

// A kill ends an open session: the terminal stops and says so.
func TestKillingASandboxEndsItsShellSession(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, r := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	typeLine(t, sh, "alive")
	awaitLine(t, r, "alive")

	if err := e.m.Kill(context.Background(), sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading the terminal of a killed sandbox: %v", err)
	}
	if _, err := sh.Write([]byte("gone\n")); err == nil {
		t.Fatal("the terminal of a killed sandbox still took typing")
	}
	if e.eng.TTYsOpen() != 0 {
		t.Fatalf("%d terminals are still open in the engine", e.eng.TTYsOpen())
	}
}

// The timeout of a sandbox ends an open session: an open terminal does not
// make a sandbox live longer than it was given.
func TestTheTimeoutOfASandboxEndsItsShellSession(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Minute)})
	sh, r := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	typeLine(t, sh, "alive")
	awaitLine(t, r, "alive")

	e.clock.Advance(2 * time.Minute)
	if got := e.m.Sweep(context.Background()); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("swept %v, want [%s]", got, sb.ID)
	}
	if _, err := io.ReadAll(r); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading the terminal of a sandbox past its timeout: %v", err)
	}
	if _, err := sh.Write([]byte("gone\n")); err == nil {
		t.Fatal("the terminal of a sandbox past its timeout still took typing")
	}
}

// A reset gives the sandbox another container, and what ran in the old one
// stops: a session there ends with ErrReset.
func TestAResetEndsAnOpenShellSession(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	snap, err := e.m.Snapshot(context.Background(), sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	sh, r := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	typeLine(t, sh, "alive")
	awaitLine(t, r, "alive")

	if _, err := e.m.Reset(context.Background(), sb.ID, ResetRequest{Snapshot: snap.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, ErrReset) {
		t.Fatalf("reading the terminal of a sandbox that was reset: %v, want ErrReset", err)
	}
}

// One sandbox takes more than one terminal at a time, each with its own size.
func TestASandboxCanHaveMoreThanOneShellSession(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	one, r1 := session(t, e.m, sb.ID, ShellRequest{Terminal: true, Cols: 80, Rows: 24})
	two, r2 := session(t, e.m, sb.ID, ShellRequest{Terminal: true, Cols: 132, Rows: 50})

	typeLine(t, one, "size")
	typeLine(t, two, "size")
	if got := awaitLine(t, r1, "x2"); !strings.Contains(got, "80x24") {
		t.Fatalf("the first terminal is %q, want 80x24", got)
	}
	if got := awaitLine(t, r2, "x5"); !strings.Contains(got, "132x50") {
		t.Fatalf("the second terminal is %q, want 132x50", got)
	}
	// One that ends leaves the other as it was.
	typeLine(t, one, "exit 3")
	if code, err := one.Wait(context.Background()); err != nil || code != 3 {
		t.Fatalf("the first session ended with %d, %v; want 3", code, err)
	}
	typeLine(t, two, "still here")
	awaitLine(t, r2, "still here")
}

// A paused sandbox has nothing that can run; a sandbox that does not exist
// is not found. Both are told apart from a failure of the daemon.
func TestAShellSessionIsRefusedForAPausedOrUnknownSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	if _, err := e.m.Pause(context.Background(), sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Terminal: true}); !errors.Is(err, ErrPaused) {
		t.Fatalf("a terminal in a paused sandbox: %v, want ErrPaused", err)
	}
	if _, err := e.m.Shell(context.Background(), "sbx_nope", ShellRequest{Terminal: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a terminal in a sandbox that does not exist: %v, want ErrNotFound", err)
	}
}

// An engine that cannot give a process a terminal says so, and the answer is
// "not supported", not a failure of the daemon.
func TestAnEngineWithoutTerminalsSaysSo(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.SetFail("ExecTTY", fmt.Errorf("%w: no terminals here", engine.ErrUnsupported))
	_, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Terminal: true})
	if !errors.Is(err, engine.ErrUnsupported) {
		t.Fatalf("a terminal on an engine that has none: %v, want ErrUnsupported", err)
	}
}

// An engine that can hold no session at all says so before the sandbox is
// touched. A suspended sandbox must not be woken, and its files must not be
// started again, only to be told that this engine has no terminals.
func TestAnEngineWithoutTerminalsRefusesBeforeTheSandboxIsWoken(t *testing.T) {
	e := setup(t, 0, nil)
	e.eng.NoSessionsWhy = "an interactive terminal in a sandbox is not available on Kubernetes yet"
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	e.clock.Advance(2 * time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 1 {
		t.Fatalf("suspended %v, want the one sandbox", got)
	}

	_, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Terminal: true})
	if !errors.Is(err, engine.ErrUnsupported) {
		t.Fatalf("a session on an engine that holds none: %v, want ErrUnsupported", err)
	}
	if !strings.Contains(err.Error(), "Kubernetes") {
		t.Fatalf("the reason %q does not say why", err)
	}
	if got, _ := e.m.Get(sb.ID); got.State != StateSuspended {
		t.Fatalf("the sandbox is %s after the session was refused, want suspended", got.State)
	}
}

// The daemon sets NVIDIA_VISIBLE_DEVICES itself, in a session as everywhere.
func TestAShellSessionCannotSetTheGPUVariable(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var inv *InvalidError
	_, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Terminal: true, Env: map[string]string{gpuEnv: "all"}})
	if !errors.As(err, &inv) {
		t.Fatalf("a session that set %s: %v, want InvalidError", gpuEnv, err)
	}
}

// markOf gives the mark of the session a terminal was started with.
func markOf(t *testing.T, env []string) string {
	t.Helper()
	for _, kv := range env {
		if name, value, _ := strings.Cut(kv, "="); name == SessionEnv {
			return value
		}
	}
	t.Fatalf("no %s in %v", SessionEnv, env)
	return ""
}

// The hangup goes to the helper, which needs nothing of the image, and it
// names one session: a second session in the same sandbox stays.
func TestAHangUpAsksTheHelperAndEndsOneSession(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var envs [][]string
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		envs = append(envs, spec.Env)
		return nil
	}
	first, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	if open := e.eng.TTYsOpen(); open != 2 {
		t.Fatalf("%d terminals are open, want 2", open)
	}

	if err := first.HangUp(context.Background()); err != nil {
		t.Fatalf("the hangup: %v", err)
	}
	calls := e.eng.HangUps()
	want := SessionEnv + "=" + markOf(t, envs[0])
	if len(calls) != 1 || calls[0].Container != containerOf(t, e, sb.ID) || calls[0].Mark != want {
		t.Fatalf("the daemon sent %+v, want one hangup of %s in %s", calls, want, sb.ID)
	}
	if open := e.eng.TTYsOpen(); open != 1 {
		t.Fatalf("%d terminals are open after one hangup, want 1", open)
	}
}

// A sandbox whose helper does not know the command gets the hangup the old
// way: a line of shell that the daemon of that build used, with the mark of
// the session in it.
//
// A helper that knows the command answers one line, OK or ERR. One of an
// earlier build writes its usage to the error output and answers nothing,
// so the answer of the protocol says which build the sandbox has and the
// words of the message are not read. The exit status of the line of shell
// is read as well: a hangup that failed must not be reported as done.
func TestAHangUpInASandboxOfAnEarlierBuildUsesAShell(t *testing.T) {
	for _, tc := range []struct {
		what    string
		says    string
		exit    int
		stderr  string
		wantErr string
	}{
		{what: "the usage of the old helper", says: `guest: unknown command "hangup"`},
		{what: "a message in other words", says: "guest: no such thing"},
		{what: "nothing at all", says: ""},
		{
			what: "an image without tr", says: `guest: unknown command "hangup"`,
			exit: 1, stderr: "this image has no tr", wantErr: "this image has no tr",
		},
	} {
		t.Run(tc.what, func(t *testing.T) {
			e := setup(t, 0, nil)
			sb := mustCreate(t, e.m, CreateRequest{})
			var envs [][]string
			e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
				envs = append(envs, spec.Env)
				return nil
			}
			sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})

			var mu sync.Mutex
			var asked int
			var ran []guest.RunSpec
			e.eng.ExecIn = func(_ string, spec engine.ExecSpec) *engine.ExecStream {
				switch {
				case len(spec.Argv) >= 2 && spec.Argv[1] == "hangup":
					// What a helper of the build before answers: its usage
					// on the error output, and no answer at all.
					mu.Lock()
					asked++
					mu.Unlock()
					s := newStandIn(tc.says)
					s.toDaemon.Close()
					return s.stream
				case isServe(spec):
					s := newStandIn("")
					go func() {
						s.hello()
						for {
							typ, id, p, err := guest.ReadMux(s.fromDaemon)
							if err != nil {
								return
							}
							if typ != guest.FrameSpec {
								continue
							}
							var got guest.RunSpec
							json.Unmarshal(p, &got)
							mu.Lock()
							ran = append(ran, got)
							mu.Unlock()
							started, _ := json.Marshal(guest.Started{PID: 7})
							exit, _ := json.Marshal(guest.Exit{ExitCode: tc.exit})
							guest.WriteMux(s.toDaemon, guest.FrameStarted, id, started)
							if tc.stderr != "" {
								guest.WriteMux(s.toDaemon, guest.FrameStderr, id, []byte(tc.stderr))
							}
							guest.WriteMux(s.toDaemon, guest.FrameExit, id, exit)
						}
					}()
					return s.stream
				}
				return nil
			}

			err := sh.HangUp(context.Background())
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("the hangup in a sandbox of an earlier build: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("the hangup gave %v, want an error that says %q", err, tc.wantErr)
			}
			mu.Lock()
			defer mu.Unlock()
			if asked != 1 {
				t.Fatalf("the daemon asked the helper's command %d times, want 1", asked)
			}
			if len(ran) != 1 {
				t.Fatalf("the daemon ran %d commands the old way, want 1: %+v", len(ran), ran)
			}
			mark := SessionEnv + "=" + markOf(t, envs[0])
			if ran[0].Env[hangUpEnv] != mark {
				t.Fatalf("the line of shell was given %q, want %q", ran[0].Env[hangUpEnv], mark)
			}
			for _, want := range []string{"/proc/", "kill -HUP", "command -v"} {
				if !strings.Contains(ran[0].Cmd, want) {
					t.Fatalf("the line of shell %q does not hold %q", ran[0].Cmd, want)
				}
			}
		})
	}
}

// A helper that answers ERR could not do the hangup, and the daemon must
// not report it as done: what the session left is still running.
func TestAHangUpTheHelperCouldNotDoIsAFailure(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	e.eng.HangUpAnswer = func(string, string) string { return guest.HangUpErr + " /proc lists no processes" }

	err := sh.HangUp(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no processes") {
		t.Fatalf("the hangup gave %v, want an error that says what the helper said", err)
	}
	if open := e.eng.TTYsOpen(); open != 1 {
		t.Fatalf("%d terminals are open, want 1: the helper did nothing", open)
	}
}

// A hangup while a reset is under way waits for that reset. A reset gives
// the sandbox another container, and the processes of the session go with
// the container they ran in; a reset that fails leaves them where they
// are, and the hangup must reach them there.
func TestAHangUpDuringAResetWaitsForIt(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})

	// The boot of the new container waits, and then it fails: the sandbox
	// keeps the container it has, and the program of the session with it.
	held, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	e.eng.BeforeExec = func(_ context.Context, spec engine.ExecSpec) error {
		if len(spec.Argv) == 2 && spec.Argv[1] == "version" && armed.CompareAndSwap(true, false) {
			close(held)
			<-release
			return errors.New("the new container does not answer")
		}
		return nil
	}
	reset := make(chan error, 1)
	go func() {
		_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
		reset <- err
	}()
	<-held

	hangUp := make(chan error, 1)
	go func() { hangUp <- sh.HangUp(ctx) }()
	select {
	case err := <-hangUp:
		t.Fatalf("the hangup was answered while the reset was under way: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	if err := <-reset; err == nil {
		t.Fatal("the reset of a container that does not answer was reported as done")
	}
	if err := <-hangUp; err != nil {
		t.Fatalf("the hangup after a reset that failed: %v", err)
	}
	if open := e.eng.TTYsOpen(); open != 0 {
		t.Fatalf("%d terminals are open after the hangup, want 0", open)
	}
}

// A paused sandbox takes no command, so the hangup is not done, and the
// daemon says so instead of reporting it as done. The resume sends it.
func TestAHangUpForAPausedSandboxWaitsForTheResume(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	if _, err := e.m.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}

	if err := sh.HangUp(ctx); err == nil {
		t.Fatal("the hangup for a paused sandbox was reported as done")
	}
	if calls := e.eng.HangUps(); len(calls) != 0 {
		t.Fatalf("the daemon sent %+v to a paused sandbox, want none", calls)
	}
	if open := e.eng.TTYsOpen(); open != 1 {
		t.Fatalf("%d terminals are open, want 1", open)
	}

	if _, err := e.m.Resume(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if calls := e.eng.HangUps(); len(calls) != 1 || calls[0].Container != containerOf(t, e, sb.ID) {
		t.Fatalf("after the resume the daemon sent %+v, want one hangup in %s", calls, sb.ID)
	}
	if open := e.eng.TTYsOpen(); open != 0 {
		t.Fatalf("%d terminals are open after the resume, want 0", open)
	}
}

// A hangup that failed at a resume is not forgotten: a later pause and
// resume of that sandbox sends it again.
//
// It is the one thing that tries again. A sandbox that runs is not resumed,
// so a hangup that keeps failing stays unsent until the sandbox goes. That
// limit is in docs/security.md.
func TestAHangUpThatFailedAtAResumeIsSentAtTheNextOne(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	if _, err := e.m.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := sh.HangUp(ctx); err == nil {
		t.Fatal("the hangup for a paused sandbox was reported as done")
	}
	// The first resume cannot send it: the helper says it could not do it.
	e.eng.HangUpAnswer = func(string, string) string { return guest.HangUpErr + " this sandbox lists no processes" }
	if _, err := e.m.Resume(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if open := e.eng.TTYsOpen(); open != 1 {
		t.Fatalf("%d terminals are open after a hangup that failed, want 1", open)
	}

	// The sandbox is paused and resumed again, and the hangup goes with it.
	e.eng.HangUpAnswer = nil
	if _, err := e.m.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Resume(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if open := e.eng.TTYsOpen(); open != 0 {
		t.Fatalf("%d terminals are open after the second resume, want 0; the daemon sent %d hangups", open, len(e.eng.HangUps()))
	}
}

// A sandbox that is paused between the two attempts of one hangup waits for
// the resume as well. The helper's command fails because the sandbox is
// frozen, and the line of shell for an older helper cannot run either, so
// the hangup is not done and the daemon keeps it for the resume.
func TestAPauseBetweenTheTwoAttemptsOfAHangUpWaitsForTheResume(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	paused := false
	e.eng.BeforeExec = func(_ context.Context, spec engine.ExecSpec) error {
		if len(spec.Argv) == 3 && spec.Argv[1] == "hangup" && !paused {
			paused = true
			if _, err := e.m.Pause(ctx, sb.ID); err != nil {
				t.Errorf("pausing the sandbox under the hangup: %v", err)
			}
		}
		return nil
	}
	if err := sh.HangUp(ctx); err == nil {
		t.Fatal("the hangup of a sandbox that was paused under it was reported as done")
	}
	e.eng.BeforeExec = nil

	if _, err := e.m.Resume(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if open := e.eng.TTYsOpen(); open != 0 {
		t.Fatalf("%d terminals are open after the resume, want 0; the daemon sent %d hangups", open, len(e.eng.HangUps()))
	}
}

// A daemon that starts sends no hangup, and neither does the resume of a
// sandbox that no hangup waits for. A job that a session left in the
// background carries the mark of that session for as long as it runs, so a
// hangup at the start would end work that a user meant to leave running.
func TestADaemonThatStartsSendsNoHangUp(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	runs := mustCreate(t, e.m, CreateRequest{})
	paused := mustCreate(t, e.m, CreateRequest{})
	session(t, e.m, runs.ID, ShellRequest{Terminal: true})
	session(t, e.m, paused.ID, ShellRequest{Terminal: true})
	if _, err := e.m.Pause(ctx, paused.ID); err != nil {
		t.Fatal(err)
	}
	if open := e.eng.TTYsOpen(); open != 2 {
		t.Fatalf("%d terminals are open, want 2", open)
	}

	// The daemon stops and another starts on the same state file.
	m2, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if calls := e.eng.HangUps(); len(calls) != 0 {
		t.Fatalf("a daemon that started sent %+v, want none", calls)
	}
	if open := e.eng.TTYsOpen(); open != 2 {
		t.Fatalf("%d terminals are open after the daemon started, want 2", open)
	}

	// And a resume sends none: no session of these sandboxes lost its
	// client while the sandbox was paused.
	for _, id := range []string{paused.ID, runs.ID} {
		if _, err := m2.Resume(ctx, id); err != nil {
			t.Fatalf("resuming %s: %v", id, err)
		}
	}
	if calls := e.eng.HangUps(); len(calls) != 0 {
		t.Fatalf("a resume sent %+v, want none", calls)
	}
	if open := e.eng.TTYsOpen(); open != 2 {
		t.Fatalf("%d terminals are open after the resumes, want 2", open)
	}
}

// A daemon that starts makes no call to the engine for each sandbox it
// finds. One sandbox whose exec the engine does not start must not hold the
// whole API down, and a cluster on Kubernetes must not pay one exec a pod.
func TestADaemonThatStartsMakesNoCallInEachSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	mustCreate(t, e.m, CreateRequest{})
	execs := e.eng.Execs()
	// An exec that the engine never starts, as a container with a hung
	// shim gives.
	e.eng.BeforeExec = func(ctx context.Context, _ engine.ExecSpec) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	go func() {
		New(ctx, e.cfg)
		close(started)
	}()
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("the daemon has not started 20s after one sandbox's exec hung")
	}
	if got := e.eng.Execs(); got != execs {
		t.Fatalf("a daemon that started made %d execs, want none", got-execs)
	}
}

// An engine that started the program of a session and could not hand back
// its stream leaves nothing running: the daemon ends what started. The
// engine has no call that ends an exec, and closing the connection to it
// does not end it either.
func TestASessionTheEngineCouldNotHandOverLeavesNoProgram(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.SetFail("ExecTTY", fmt.Errorf("%w: setting the size of the terminal: the engine refused", engine.ErrSessionStarted))

	if _, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Terminal: true}); err == nil {
		t.Fatal("the session opened")
	}
	calls := e.eng.HangUps()
	if len(calls) != 1 || calls[0].Container != containerOf(t, e, sb.ID) || !strings.HasPrefix(calls[0].Mark, SessionEnv+"=term_") {
		t.Fatalf("the daemon sent %+v, want one hangup of the session in %s", calls, sb.ID)
	}
}

// A daemon that stops ends the sessions it knows. Their clients lose the
// connection with the daemon, and the engine keeps the terminal of each
// exec open, so nothing in a sandbox would see a hangup.
func TestADaemonThatStopsEndsTheSessionsItKnows(t *testing.T) {
	e := setup(t, 0, nil)
	one := mustCreate(t, e.m, CreateRequest{})
	two := mustCreate(t, e.m, CreateRequest{})
	session(t, e.m, one.ID, ShellRequest{Terminal: true})
	session(t, e.m, one.ID, ShellRequest{Terminal: true})
	session(t, e.m, two.ID, ShellRequest{Terminal: true})
	if open := e.eng.TTYsOpen(); open != 3 {
		t.Fatalf("%d terminals are open, want 3", open)
	}

	e.m.EndSessions(context.Background())
	if open := e.eng.TTYsOpen(); open != 0 {
		t.Fatalf("%d terminals are open after the daemon stopped, want 0", open)
	}
	// A session the daemon ended is closed for its client too.
	if calls := e.eng.HangUps(); len(calls) != 3 {
		t.Fatalf("the daemon sent %d hangups, want 3: %+v", len(calls), calls)
	}
}

// A session that ended is not one of the sessions that the stop ends. A job
// which such a session left in the background carries the mark of that
// session for as long as it runs, so a hangup at the stop would end work
// that a user meant to leave running.
func TestADaemonThatStopsSendsNoHangUpForASessionThatEnded(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	if err := sh.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}

	e.m.EndSessions(ctx)
	if calls := e.eng.HangUps(); len(calls) != 0 {
		t.Fatalf("the daemon sent %+v for a session that had ended, want none", calls)
	}
}

// A daemon that stops takes no new session. The client of one would get a
// connection that the daemon ends in the same moment.
func TestASessionIsRefusedWhileTheDaemonStops(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	e.m.EndSessions(ctx)

	_, err := e.m.Shell(ctx, sb.ID, ShellRequest{Terminal: true})
	if !errors.Is(err, ErrStopping) {
		t.Fatalf("a session while the daemon stops: %v, want ErrStopping", err)
	}
	if e.eng.TTYs() != 0 {
		t.Fatal("the daemon asked the engine for a terminal while it was stopping")
	}
}

// A session whose request was already past the check at the top of Shell
// when the daemon stopped is ended all the same. EndSessions takes its list
// under the lock that registers a session, so such a session is either
// refused or known, and never a program that nobody ends.
func TestASessionThatOpensWhileTheDaemonStopsIsEndedAtOnce(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	// The engine is starting the program when the stop comes, which is the
	// one moment the check at the top of Shell cannot see.
	starting := make(chan struct{})
	release := make(chan struct{})
	e.eng.TTYHook = func(string, engine.ExecSpec, uint16, uint16) *engine.ExecStream {
		close(starting)
		<-release
		// The scripted terminal of the test engine starts after all.
		return nil
	}
	type opened struct {
		sh  *Shell
		err error
	}
	done := make(chan opened, 1)
	go func() {
		sh, err := e.m.Shell(ctx, sb.ID, ShellRequest{Terminal: true})
		done <- opened{sh, err}
	}()
	<-starting
	e.m.EndSessions(ctx)
	close(release)

	got := <-done
	if got.sh != nil {
		t.Cleanup(func() { got.sh.Close() })
	}
	if !errors.Is(got.err, ErrStopping) {
		t.Fatalf("the session opened while the daemon stopped gave %v, want ErrStopping", got.err)
	}
	if open := e.eng.TTYsOpen(); open != 0 {
		t.Fatalf("%d terminals are open after the stop, want 0; the daemon sent %d hangups", open, len(e.eng.HangUps()))
	}
}

// A session without a terminal keeps the two outputs of the program apart,
// has no size, and ends the program with an end of file and not with a
// character. It is what a client whose own input is a pipe asks for.
func TestASessionWithoutATerminal(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var env []string
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		env = spec.Env
		return nil
	}
	sh, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sh.Close() })
	// No terminal, so nothing draws with the sequences of one.
	if strings.Contains(strings.Join(env, " "), "TERM=") {
		t.Fatalf("the session ran with %v; a program without a terminal needs no TERM", env)
	}
	// And no size.
	if err := sh.Resize(context.Background(), 100, 40); err == nil {
		t.Fatal("a session without a terminal took a size")
	}

	// The two outputs stay apart, in one stream that says which is which.
	if _, err := sh.Write([]byte("to the output\nerr to the error output\n")); err != nil {
		t.Fatal(err)
	}
	two := &twoOutputs{sh: sh}
	if got := two.await(t, true, "error: to the error output"); strings.Contains(got, "to the output\n") {
		t.Fatalf("the error output holds what the output should: %q", got)
	}
	if got := two.await(t, false, "to the output"); strings.Contains(got, "error:") {
		t.Fatalf("the output holds what the error output should: %q", got)
	}

	// The end of the input ends the program, as it ends a program whose
	// input is a pipe.
	if err := sh.EndInput(); err != nil {
		t.Fatal(err)
	}
	code, err := sh.Wait(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("the session ended with %d, %v; want 0", code, err)
	}
}

// The end-of-file character is a byte without a terminal: only a terminal
// reads it as the end of an input. This is why a client whose input is a
// pipe asks for a session without one.
func TestTheEndOfFileCharacterIsAByteWithoutATerminal(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sh.Close() })
	if _, err := sh.Write([]byte{0x04, 0x04, 0x04}); err != nil {
		t.Fatal(err)
	}
	// It came back as the bytes it is, and the program is still there.
	if got := (&twoOutputs{sh: sh}).await(t, false, "\x04\x04\x04"); got != "\x04\x04\x04" {
		t.Fatalf("the program wrote back %q, want three end-of-file characters", got)
	}
	if e.eng.TTYsOpen() != 1 {
		t.Fatal("the end-of-file character ended a session that has no terminal")
	}
}

// A session with a terminal has no input to close, so the end of its input
// is the end-of-file character: the terminal in the sandbox is what reads
// that character as the end of an input.
func TestTheEndOfTheInputOfATerminalIsTheEndOfFileCharacter(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	sh, r := session(t, e.m, sb.ID, ShellRequest{Terminal: true})
	typeLine(t, sh, "alive")
	awaitLine(t, r, "alive")

	if err := sh.EndInput(); err != nil {
		t.Fatalf("ending the input of a session with a terminal: %v", err)
	}
	// With a deadline: a session that does not end must fail this test by
	// name and not time the whole package out.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code, err := sh.Wait(ctx)
	if err != nil || code != 0 {
		t.Fatalf("the session ended with %d, %v; want 0", code, err)
	}
}

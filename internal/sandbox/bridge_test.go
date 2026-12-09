package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// servePort puts a program on a port of this machine, which the helper of a
// sandbox of the test engine reaches: the test engine runs that helper in
// this process. serve gets one connection and owns it.
func servePort(t *testing.T, serve func(net.Conn)) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// echoPort answers each connection with what it was sent.
func echoPort(t *testing.T) int {
	t.Helper()
	return servePort(t, func(c net.Conn) { io.Copy(c, c); c.Close() })
}

// closedPort is a port that nothing listens on in practice: a port under
// 1024 needs the privileges of root on Linux, nothing of this project asks
// for one, and no usual service uses port 1. A machine where a program does
// listen there makes these tests fail, not pass.
//
// A port that the kernel hands out instead is free at the moment a test asks
// for it, and whatever runs beside the test can be listening there a moment
// later. A test of a port with nothing on it then reads the answer of that
// other program.
const closedPort = 1

func openBridge(t *testing.T, m *Manager, id string, port int) *Bridge {
	t.Helper()
	b, err := m.Bridge(context.Background(), id, port)
	if err != nil {
		t.Fatalf("a bridge to port %d of %s: %v", port, id, err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

// bridgeRead bounds a read of a test. Bytes that never come, and an end
// that never comes, must fail the test that waits for them by name, and not
// time the whole package out.
const bridgeRead = 20 * time.Second

// within gives what read gives, or fails the test if it takes too long.
func within[T any](t *testing.T, what string, read func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- read() }()
	select {
	case v := <-done:
		return v
	case <-time.After(bridgeRead):
		t.Fatalf("%s did not happen in %v", what, bridgeRead)
		var none T
		return none
	}
}

// awaitBytes reads until the bridge carried n bytes, or the test fails.
func awaitBytes(t *testing.T, b *Bridge, n int) string {
	t.Helper()
	return within(t, fmt.Sprintf("the bridge carrying %d bytes", n), func() string {
		got := make([]byte, 0, n)
		for len(got) < n {
			buf := make([]byte, n-len(got))
			k, err := b.Read(buf)
			got = append(got, buf[:k]...)
			if err != nil {
				t.Errorf("the bridge carried %q and then ended: %v", got, err)
				return string(got)
			}
		}
		return string(got)
	})
}

// restOf reads what the bridge carries until it ends, or the test fails.
// The error of that end is reported as it is: a caller says which ends it
// accepts.
func restOf(t *testing.T, b *Bridge, what string) (string, error) {
	t.Helper()
	type done struct {
		got []byte
		err error
	}
	d := within(t, what, func() done {
		got, err := io.ReadAll(b)
		return done{got, err}
	})
	return string(d.got), d.err
}

// A bridge is the two directions of a connection to a port of the sandbox.
func TestAPortBridgeCarriesBytesToAPortOfTheSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	b := openBridge(t, e.m, sb.ID, echoPort(t))

	if _, err := b.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if got := awaitBytes(t, b, 5); got != "hello" {
		t.Fatalf("the port answered %q, want \"hello\"", got)
	}
	if open := e.eng.BridgesOpen(); open != 1 {
		t.Fatalf("%d bridges are open in the engine, want 1", open)
	}
}

// The bridge carries the bytes as they are, whatever is in them. A byte
// that a terminal reads as a signal or as the end of an input is a byte
// here: a bridge is not a terminal.
func TestAPortBridgeCarriesEveryByteAsItIs(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	b := openBridge(t, e.m, sb.ID, echoPort(t))

	sent := make([]byte, 256)
	for i := range sent {
		sent[i] = byte(i)
	}
	if _, err := b.Write(sent); err != nil {
		t.Fatal(err)
	}
	if got := awaitBytes(t, b, len(sent)); got != string(sent) {
		t.Fatalf("the port answered %d bytes that are not the ones it was sent", len(got))
	}
}

// The end of the input of the client is the end of the input of the program
// in the sandbox, and that program can still answer.
func TestTheEndOfTheInputOfAPortBridgeLeavesTheAnswerOfThePort(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	port := servePort(t, func(c net.Conn) {
		got, _ := io.ReadAll(c)
		fmt.Fprintf(c, "read %d bytes", len(got))
		c.Close()
	})
	b := openBridge(t, e.m, sb.ID, port)

	if _, err := b.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if err := b.EndInput(); err != nil {
		t.Fatal(err)
	}
	got, err := restOf(t, b, "the answer of the port")
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading the answer of the port: %v", err)
	}
	if string(got) != "read 10 bytes" {
		t.Fatalf("the port answered %q, want \"read 10 bytes\"", got)
	}
}

// A port that closes its side ends the bridge, so the client learns that
// the program is done with the connection.
func TestAPortThatClosesItsSideEndsTheBridge(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	port := servePort(t, func(c net.Conn) { io.WriteString(c, "bye"); c.Close() })
	b := openBridge(t, e.m, sb.ID, port)

	got, err := restOf(t, b, "the end of the port's side")
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading the port: %v", err)
	}
	if string(got) != "bye" {
		t.Fatalf("the bridge carried %q, want \"bye\"", got)
	}
	if why := b.Ended(io.EOF); why != nil {
		t.Fatalf("the end of the port says %v, want nil: the sandbox is not what ended it", why)
	}
}

// A port that nothing listens on is an error with a code, and the client
// learns it before anything is handed over. A bridge that is handed over
// and then closed without a word would leave the client to guess.
func TestAPortBridgeToAPortWithNothingOnItIsRefused(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	port := closedPort

	_, err := e.m.Bridge(context.Background(), sb.ID, port)
	var berr *BridgeError
	if !errors.As(err, &berr) || berr.Code != CodePortClosed {
		t.Fatalf("a bridge to a port with nothing on it gave %v, want the code %s", err, CodePortClosed)
	}
	if !namesPort(berr.Message, port) {
		t.Fatalf("the message %q does not name the port %d", berr.Message, port)
	}
	if open := e.eng.BridgesOpen(); open != 0 {
		t.Fatalf("%d bridges are open in the engine after the refusal, want 0", open)
	}
	// And what the refused bridge left in the sandbox is ended. Nothing
	// will close a bridge that was never handed over, and a helper that
	// could not run at all, or that is stuck, stays until a signal reaches
	// it: the hangup is what sends one.
	calls := e.eng.HangUps()
	if len(calls) != 1 || !strings.HasPrefix(calls[0].Mark, SessionEnv+"=port_") {
		t.Fatalf("the daemon sent %+v after the refusal, want one hangup for the bridge it could not open", calls)
	}
	// And the lease of the refused bridge is gone: a lease that stayed
	// would keep the sandbox from a suspension for ever.
	e.clock.Advance(2 * time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("suspended %v after the refusal, want [%s]: the refused bridge still holds the sandbox", got, sb.ID)
	}
}

// A sandbox whose helper is of a build before the bridge says so, and says
// that the sandbox must be made again. Nothing of the image can do this
// work, so there is no other way.
func TestAPortBridgeNeedsAHelperOfThisBuild(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	// The helper of an earlier build: it writes its usage to the error
	// output and answers no line at all.
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		if !strings.Contains(strings.Join(spec.Argv, " "), "bridge") {
			return nil
		}
		return &engine.ExecStream{
			Stdin:    io.Discard,
			Next:     onceErr("guest: unknown command \"bridge\"\n"),
			Stderr:   func() string { return "" },
			EndInput: func() error { return nil },
			Closer:   closerFunc(func() error { return nil }),
		}
	}

	_, err := e.m.Bridge(context.Background(), sb.ID, 8000)
	var berr *BridgeError
	if !errors.As(err, &berr) || berr.Code != CodeHelperTooOld {
		t.Fatalf("a bridge in a sandbox with an older helper gave %v, want the code %s", err, CodeHelperTooOld)
	}
	if !strings.Contains(berr.Message, "again") {
		t.Fatalf("the message %q does not say that the sandbox must be made again", berr.Message)
	}
}

// onceErr gives one piece on the error output of the program and then the
// end of the stream, as a helper that does not know the command does.
func onceErr(text string) func(p []byte) (int, bool, error) {
	var once bool
	return func(p []byte) (int, bool, error) {
		if once {
			return 0, false, io.EOF
		}
		once = true
		return copy(p, text), true, nil
	}
}

// What the helper writes to its error output is for the log of the daemon.
// It must never reach the client: the client of a bridge gets the bytes of
// the port and nothing else.
func TestWhatTheHelperWritesToItsErrorOutputStaysOutOfTheBridge(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	complained := make(chan struct{})
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		if !strings.Contains(strings.Join(spec.Argv, " "), "bridge") {
			return nil
		}
		pieces := []struct {
			text   string
			stderr bool
		}{
			{guest.BridgeOK + "\n", false},
			{"a word of the port", false},
			{"something went wrong in the sandbox", true},
			{" and more of the port", false},
		}
		return &engine.ExecStream{
			Stdin: io.Discard,
			// One piece at a time, and a read never longer than the piece it
			// is in, as the stream of the engine gives them.
			Next: func(p []byte) (int, bool, error) {
				if len(pieces) == 0 {
					return 0, false, io.EOF
				}
				piece := &pieces[0]
				n := copy(p, piece.text)
				if piece.text = piece.text[n:]; piece.text == "" {
					if piece.stderr {
						close(complained)
					}
					pieces = pieces[1:]
				}
				return n, piece.stderr, nil
			},
			Stderr:   func() string { return "" },
			EndInput: func() error { return nil },
			Closer:   closerFunc(func() error { return nil }),
		}
	}

	b, err := e.m.Bridge(context.Background(), sb.ID, 8000)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	if got := awaitBytes(t, b, len("a word of the port and more of the port")); got != "a word of the port and more of the port" {
		t.Fatalf("the bridge carried %q; the error output of the helper is in it", got)
	}
	<-complained
	if got := b.Stderr(); got != "something went wrong in the sandbox" {
		t.Fatalf("the daemon kept %q of the error output of the helper", got)
	}
}

// A bridge that is open is use of the sandbox: nothing suspends a sandbox
// while something reaches a port of it. The idle time starts again when the
// bridge ends.
func TestAnOpenPortBridgeKeepsItsSandboxFromBeingSuspended(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	b := openBridge(t, e.m, sb.ID, echoPort(t))

	e.clock.Advance(10 * time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 0 {
		t.Fatalf("suspended %v while a bridge to a port of it was open", got)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if got := e.m.Reclaim(context.Background()); len(got) != 0 {
		t.Fatalf("suspended %v the moment its bridge closed; the idle time starts again", got)
	}
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("suspended %v after the idle time, want [%s]", got, sb.ID)
	}
}

// A bridge brings a suspended sandbox back, as a command does.
func TestAPortBridgeWakesASuspendedSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	e.clock.Advance(2 * time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 1 {
		t.Fatalf("suspended %v, want the one sandbox", got)
	}
	if got, _ := e.m.Get(sb.ID); got.State != StateSuspended {
		t.Fatalf("state is %s, want suspended", got.State)
	}

	b := openBridge(t, e.m, sb.ID, echoPort(t))
	if _, err := b.Write([]byte("awake")); err != nil {
		t.Fatal(err)
	}
	if got := awaitBytes(t, b, 5); got != "awake" {
		t.Fatalf("the port of the woken sandbox answered %q", got)
	}
	if got, _ := e.m.Get(sb.ID); got.State != StateRunning {
		t.Fatalf("state is %s after a bridge was opened, want running", got.State)
	}
}

// A kill ends an open bridge, and the reading says that the sandbox is what
// ended it.
func TestKillingASandboxEndsItsPortBridges(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	b := openBridge(t, e.m, sb.ID, echoPort(t))
	if _, err := b.Write([]byte("alive")); err != nil {
		t.Fatal(err)
	}
	awaitBytes(t, b, 5)

	if err := e.m.Kill(context.Background(), sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := restOf(t, b, "the end of the bridge"); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, ErrNotFound) {
		t.Fatalf("reading a bridge of a killed sandbox: %v", err)
	}
	if open := e.eng.BridgesOpen(); open != 0 {
		t.Fatalf("%d bridges are open after the kill, want 0", open)
	}
}

// The timeout of a sandbox ends an open bridge: a connection to a port does
// not make a sandbox live longer than it was given.
func TestTheTimeoutOfASandboxEndsItsPortBridge(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Minute)})
	b := openBridge(t, e.m, sb.ID, echoPort(t))

	e.clock.Advance(2 * time.Minute)
	if got := e.m.Sweep(context.Background()); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("the sweep ended %v, want [%s]", got, sb.ID)
	}
	if _, err := restOf(t, b, "the end of the bridge"); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, ErrNotFound) {
		t.Fatalf("reading a bridge of a sandbox past its timeout: %v", err)
	}
	if open := e.eng.BridgesOpen(); open != 0 {
		t.Fatalf("%d bridges are open after the timeout, want 0", open)
	}
}

// A reset gives the sandbox another container, and a bridge to the old one
// ends with ErrReset: a client is never told that bytes reached a container
// the sandbox no longer has.
func TestAResetEndsThePortBridgesOfASandbox(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	b := openBridge(t, e.m, sb.ID, echoPort(t))

	if _, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	_, err := b.Read(buf)
	if !errors.Is(err, ErrReset) && !errors.Is(err, io.EOF) {
		t.Fatalf("reading a bridge of a sandbox that was reset gave %v", err)
	}
	if why := b.Ended(err); !errors.Is(why, ErrReset) {
		t.Fatalf("the end of the bridge says %v, want ErrReset", why)
	}
	if open := e.eng.BridgesOpen(); open != 0 {
		t.Fatalf("%d bridges are open after the reset, want 0", open)
	}
}

// Many bridges to one sandbox work at once, each with its own connection to
// the port: a trainer opens one for each environment it drives.
func TestManyPortBridgesOfOneSandboxWorkAtOnce(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	port := echoPort(t)
	const many = 32

	bridges := make([]*Bridge, many)
	for i := range bridges {
		bridges[i] = openBridge(t, e.m, sb.ID, port)
	}
	var wg sync.WaitGroup
	fails := make([]string, many)
	for i, b := range bridges {
		wg.Add(1)
		go func(i int, b *Bridge) {
			defer wg.Done()
			want := fmt.Sprintf("bridge-%02d", i)
			if _, err := b.Write([]byte(want)); err != nil {
				fails[i] = err.Error()
				return
			}
			got := make([]byte, len(want))
			if _, err := io.ReadFull(b, got); err != nil {
				fails[i] = err.Error()
				return
			}
			if string(got) != want {
				fails[i] = fmt.Sprintf("answered %q, want %q", got, want)
			}
		}(i, b)
	}
	wg.Wait()
	for i, why := range fails {
		if why != "" {
			t.Fatalf("bridge %d of %d: %s", i, many, why)
		}
	}
	if open := e.eng.BridgesOpen(); open != many {
		t.Fatalf("%d bridges are open, want %d", open, many)
	}
	for _, b := range bridges {
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A port outside the range of a TCP port is refused before the sandbox is
// touched at all.
func TestAPortOutsideTheRangeIsRefusedBeforeTheSandboxIsTouched(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	execs := e.eng.Execs()
	for _, port := range []int{0, -1, 65536, 1 << 20} {
		_, err := e.m.Bridge(context.Background(), sb.ID, port)
		var inv *InvalidError
		if !errors.As(err, &inv) {
			t.Fatalf("a bridge to port %d gave %v, want an invalid request", port, err)
		}
	}
	if got := e.eng.Execs(); got != execs {
		t.Fatalf("the daemon ran %d processes for a port that is not a port, want 0", got-execs)
	}
}

// An engine that holds no session at all refuses a bridge, and it does not
// wake a suspended sandbox to say so.
func TestAnEngineThatHoldsNoSessionRefusesAPortBridge(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	e.clock.Advance(2 * time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 1 {
		t.Fatalf("suspended %v, want the one sandbox", got)
	}
	e.eng.NoSessionsWhy = "this engine holds no connection that lasts"

	_, err := e.m.Bridge(context.Background(), sb.ID, 8000)
	if !errors.Is(err, engine.ErrUnsupported) {
		t.Fatalf("a bridge on an engine that holds no session gave %v, want engine.ErrUnsupported", err)
	}
	if !strings.Contains(err.Error(), "holds no connection that lasts") {
		t.Fatalf("the message %q does not say why the engine cannot", err)
	}
	if got, _ := e.m.Get(sb.ID); got.State != StateSuspended {
		t.Fatalf("state is %s after the refusal, want suspended: the refusal woke the sandbox", got.State)
	}
}

// A daemon that stops ends the bridges it has, as it ends the terminal
// sessions, and it opens no new one.
func TestADaemonThatStopsEndsItsPortBridges(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	b := openBridge(t, e.m, sb.ID, echoPort(t))

	e.m.EndSessions(ctx)
	if _, err := restOf(t, b, "the end of the bridge"); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading a bridge after the daemon stopped: %v", err)
	}
	if open := e.eng.BridgesOpen(); open != 0 {
		t.Fatalf("%d bridges are open after the stop, want 0; the daemon sent %d hangups", open, len(e.eng.HangUps()))
	}
	if _, err := e.m.Bridge(ctx, sb.ID, 8000); !errors.Is(err, ErrStopping) {
		t.Fatalf("a bridge asked for while the daemon stops gave %v, want ErrStopping", err)
	}
}

// A paused sandbox runs no process, so it takes no bridge.
func TestAPausedSandboxTakesNoPortBridge(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	if _, err := e.m.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Bridge(ctx, sb.ID, 8000); !errors.Is(err, ErrPaused) {
		t.Fatalf("a bridge in a paused sandbox gave %v, want ErrPaused", err)
	}
}

// A sandbox that is gone has no port to reach.
func TestABridgeToASandboxThatIsGoneSaysSo(t *testing.T) {
	e := setup(t, 0, nil)
	if _, err := e.m.Bridge(context.Background(), "sbx_nothing", 8000); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a bridge in a sandbox that is gone gave %v, want ErrNotFound", err)
	}
}

// The daemon ends the helper of a bridge whose client went away: it sends
// the hangup, as it does for a terminal session. The helper of a bridge
// waits for the port to send something, and nothing else ends it.
func TestTheDaemonEndsTheHelperOfABridgeWithTheHangUp(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	// A port that takes the connection and then says nothing at all: the
	// helper of the bridge waits in its read of that port.
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	port := servePort(t, func(c net.Conn) { <-held; c.Close() })
	b := openBridge(t, e.m, sb.ID, port)

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.HangUp(context.Background()); err != nil {
		t.Fatalf("the hangup of a bridge: %v", err)
	}
	calls := e.eng.HangUps()
	if len(calls) != 1 || !strings.HasPrefix(calls[0].Mark, SessionEnv+"=port_") {
		t.Fatalf("the daemon sent %+v, want one hangup for a bridge of this sandbox", calls)
	}
	if open := e.eng.BridgesOpen(); open != 0 {
		t.Fatalf("%d bridges are open after the hangup, want 0", open)
	}
}

// The bridge gives each session a mark of its own, so one hangup ends one
// bridge and not every bridge of the sandbox.
func TestEachPortBridgeHasAMarkOfItsOwn(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	port := echoPort(t)
	var marks []string
	var mu sync.Mutex
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		mu.Lock()
		for _, entry := range spec.Env {
			if strings.HasPrefix(entry, SessionEnv+"=") {
				marks = append(marks, entry)
			}
		}
		mu.Unlock()
		return nil
	}
	// The hook records the environment and then lets the engine run the
	// helper, so each bridge is a real one.
	for range 3 {
		openBridge(t, e.m, sb.ID, port)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(marks) != 3 {
		t.Fatalf("the daemon started %d bridges with a mark, want 3: %v", len(marks), marks)
	}
	for i := range marks {
		for j := range marks {
			if i != j && marks[i] == marks[j] {
				t.Fatalf("two bridges carry the mark %q; one hangup would end both", marks[i])
			}
		}
	}
}

// hostileStream is the stream of a helper that the code under test in a
// sandbox replaced: it gives what next gives, and says when it was closed.
func hostileStream(next func(p []byte) (int, bool, error), closed *atomic.Bool) *engine.ExecStream {
	return &engine.ExecStream{
		Stdin:    io.Discard,
		Next:     next,
		Stderr:   func() string { return "" },
		EndInput: func() error { return nil },
		Closer:   closerFunc(func() error { closed.Store(true); return nil }),
	}
}

// bridgeHook makes the exec of a bridge give the stream that give gives,
// and leaves every other exec of the sandbox alone.
func bridgeHook(e *env, give func() *engine.ExecStream) {
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		if !strings.Contains(strings.Join(spec.Argv, " "), "bridge") {
			return nil
		}
		return give()
	}
}

// The answer line of the helper is bounded. What writes it runs inside the
// sandbox, where the code under test can replace it, so a helper that
// writes an endless line must not fill the memory of the daemon.
func TestAnEndlessAnswerLineOfAHelperIsRefused(t *testing.T) {
	e := setup(t, 0, nil)
	// Shorter than the bound of the daemon, so that a daemon which read
	// the line to that bound fails this test in seconds.
	e.m.bridgeWait = 2 * time.Second
	sb := mustCreate(t, e.m, CreateRequest{})
	var handed atomic.Int64
	var closed atomic.Bool
	bridgeHook(e, func() *engine.ExecStream {
		return hostileStream(func(p []byte) (int, bool, error) {
			if closed.Load() {
				return 0, false, io.EOF
			}
			for i := range p {
				p[i] = 'A'
			}
			handed.Add(int64(len(p)))
			return len(p), false, nil
		}, &closed)
	})

	start := time.Now()
	if _, err := e.m.Bridge(context.Background(), sb.ID, 8000); err == nil {
		t.Fatal("an endless answer line opened a bridge")
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the daemon read an endless answer line for %v (%d bytes) before it refused it", took, handed.Load())
	}
	if n := handed.Load(); n > 64<<10 {
		t.Fatalf("the daemon read %d bytes of an answer line, which is more than the bound of it", n)
	}
}

// The answer of the helper is bounded in time as well: a helper that never
// answers must not hold the request of the client for ever.
func TestAHelperThatNeverAnswersWhetherAPortIsOpenIsGivenUp(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.bridgeWait = 200 * time.Millisecond
	sb := mustCreate(t, e.m, CreateRequest{})
	var closed atomic.Bool
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	bridgeHook(e, func() *engine.ExecStream {
		return hostileStream(func(p []byte) (int, bool, error) {
			for !closed.Load() {
				select {
				case <-release:
					return 0, false, io.EOF
				case <-time.After(10 * time.Millisecond):
				}
			}
			return 0, false, io.EOF
		}, &closed)
	})

	done := make(chan error, 1)
	go func() {
		_, err := e.m.Bridge(context.Background(), sb.ID, 8000)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a helper that never answers opened a bridge")
		}
		if !closed.Load() {
			t.Fatal("the stream of a helper that never answered was not closed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a helper that never answers held the request past the bound of the answer")
	}
}

// namesPort reports whether a message names the port, as a whole number: a
// message about port 12345 does not name port 1.
func namesPort(message string, port int) bool {
	return regexp.MustCompile(`\bport ` + strconv.Itoa(port) + `\b`).MatchString(message)
}

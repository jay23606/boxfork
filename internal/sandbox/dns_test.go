package sandbox

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentbox/internal/engine/enginetest"
	"agentbox/internal/guest"
)

// gvisor is a host whose sandboxes run under gVisor.
func gvisor(t *testing.T, change func(*Config)) (*env, *bytes.Buffer) {
	t.Helper()
	var logged bytes.Buffer
	e := setup(t, 0, func(c *Config) {
		c.Runtime, c.Isolation = RuntimeGVisor, IsolationGVisor
		c.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		if change != nil {
			change(c)
		}
	})
	e.eng.Runtimes = []string{"runc", RuntimeGVisor}
	return e, &logged
}

// Under gVisor the engine's own name server cannot be reached, so every
// sandbox with a network has its helper put that right before anyone is
// told the sandbox exists.
func TestNameServersAreSetUnderGVisor(t *testing.T) {
	ctx := context.Background()
	e, logged := gvisor(t, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	container := e.eng.Containers()[0].ID
	// As root, whoever the image runs as, and with no servers named: the
	// helper finds the engine's.
	want := []enginetest.DNSCall{{ID: container, User: "0", Servers: []string{}}}
	if got := e.eng.DNSCalls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("asked to set name servers: %+v", got)
	}
	// A sandbox without a network has no names to resolve.
	off := false
	mustCreate(t, e.m, CreateRequest{Network: &off})
	if got := e.eng.DNSCalls(); len(got) != 1 {
		t.Fatalf("a sandbox with no network was asked too: %+v", got)
	}
	// Every container a sandbox comes to run in is a new one: a copy's, and
	// the one a suspended sandbox wakes up in.
	fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2})
	if err != nil {
		t.Fatal(err)
	}
	asked := map[string]bool{}
	for _, c := range e.eng.DNSCalls() {
		asked[c.ID] = true
	}
	for _, c := range fork.Sandboxes {
		for _, held := range e.eng.Containers() {
			if held.Spec.Labels[LabelID] == c.ID && !asked[held.ID] {
				t.Fatalf("copy %s was not asked to set its name servers", c.ID)
			}
		}
	}
	if len(asked) != 3 {
		t.Fatalf("after a fork of two, asked in %d containers", len(asked))
	}
	idle := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(time.Hour)})
	before := len(e.eng.DNSCalls())
	e.clock.Advance(2 * time.Minute)
	suspended := e.m.Reclaim(ctx)
	if !reflect.DeepEqual(suspended, []string{idle.ID}) {
		t.Fatalf("suspended: %v", suspended)
	}
	say(t, e.m, idle.ID, "true")
	calls := e.eng.DNSCalls()
	if len(calls) != before+1 {
		t.Fatalf("after waking: %d calls, %d before", len(calls), before)
	}
	if last := calls[len(calls)-1]; asked[last.ID] || last.User != "0" {
		t.Fatalf("the call after waking was not in a new container: %+v", last)
	}
	if logged.Len() != 0 {
		t.Fatalf("logged: %s", logged.String())
	}
}

// Without gVisor the engine's name server works and the file is left to it,
// unless the daemon was given name servers of its own.
func TestNameServersOutsideGVisor(t *testing.T) {
	e := setup(t, 0, nil)
	mustCreate(t, e.m, CreateRequest{})
	if got := e.eng.DNSCalls(); len(got) != 0 {
		t.Fatalf("a plain container was asked to set name servers: %+v", got)
	}
	given := []string{"10.0.0.2", "1.1.1.1"}
	e = setup(t, 0, func(c *Config) { c.DNS = given })
	mustCreate(t, e.m, CreateRequest{})
	got := e.eng.DNSCalls()
	if len(got) != 1 || got[0].User != "0" || !reflect.DeepEqual(got[0].Servers, given) {
		t.Fatalf("with name servers given: %+v", got)
	}
	off := false
	mustCreate(t, e.m, CreateRequest{Network: &off})
	if got := e.eng.DNSCalls(); len(got) != 1 {
		t.Fatalf("a sandbox with no network was asked: %+v", got)
	}
	// Under gVisor they are passed on the same way.
	e, _ = gvisor(t, func(c *Config) { c.DNS = given })
	mustCreate(t, e.m, CreateRequest{})
	if got := e.eng.DNSCalls(); len(got) != 1 || !reflect.DeepEqual(got[0].Servers, given) {
		t.Fatalf("under gVisor with name servers given: %+v", got)
	}
}

// A sandbox whose name servers could not be set is still handed over: it
// reaches the network by address, and the log says what is wrong.
func TestNameServersThatCannotBeSet(t *testing.T) {
	e, logged := gvisor(t, nil)

	// The helper's file is left alone where it already works.
	e.eng.DNSAnswer = func(string) string { return guest.DNSKept }
	mustCreate(t, e.m, CreateRequest{})
	if logged.Len() != 0 {
		t.Fatalf("logged for a file that was fine: %s", logged.String())
	}

	// No server to use: said once, with what to do, however many sandboxes.
	e.eng.DNSAnswer = func(string) string { return guest.DNSNone }
	for i := 0; i < 3; i++ {
		mustCreate(t, e.m, CreateRequest{})
	}
	if n := strings.Count(logged.String(), "names will not resolve in sandboxes"); n != 1 || !strings.Contains(logged.String(), "--dns") {
		t.Fatalf("with no server to use, logged %d times: %s", n, logged.String())
	}
	logged.Reset()

	// The helper could not write the file: said for that sandbox, with why.
	e.eng.DNSAnswer = func(string) string { return guest.DNSErr + " read-only file system" }
	sb := mustCreate(t, e.m, CreateRequest{})
	if !strings.Contains(logged.String(), "read-only file system") || !strings.Contains(logged.String(), sb.ID) {
		t.Fatalf("with a file that cannot be written: %s", logged.String())
	}
	logged.Reset()

	// No answer at all.
	e.eng.DNSAnswer = func(string) string { return "" }
	sb = mustCreate(t, e.m, CreateRequest{})
	if !strings.Contains(logged.String(), "could not set a sandbox's name servers") || !strings.Contains(logged.String(), sb.ID) || !strings.Contains(logged.String(), "no answer") {
		t.Fatalf("with no answer: %s", logged.String())
	}
	if got := state(t, e.m, sb.ID); got.State != StateRunning {
		t.Fatalf("the sandbox: %+v", got)
	}
}

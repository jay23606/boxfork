package sandbox

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
	"boxfork/internal/guest"
)

// foreign makes a container the daemon did not make, as kubectl makes a
// Sandbox: none of the daemon's labels, the helper in it, running.
func foreign(t *testing.T, e *env, helper bool) Found {
	t.Helper()
	ctx := context.Background()
	id, err := e.eng.Create(ctx, engine.CreateSpec{Name: "demo", Image: "python:3.12", Entrypoint: []string{guest.Path, "init"}})
	if err != nil {
		t.Fatal(err)
	}
	if helper {
		if err := e.eng.CopyIn(ctx, id, []engine.File{{Path: guest.Path, Mode: 0o755, Data: []byte("helper")}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.eng.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	return Found{ContainerID: id, Image: "python:3.12", CPUs: 1, MemoryMB: 512, Network: true, Isolation: IsolationGVisor,
		CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
}

func hasContainer(e *env, id string) bool {
	return slices.ContainsFunc(e.eng.Containers(), func(c enginetest.Container) bool { return c.ID == id })
}

func TestAdoptTakesInASandboxMadeOutsideTheDaemon(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	f := foreign(t, e, true)

	added, dropped := e.m.Adopt(ctx, []Found{f})
	if !slices.Equal(added, []string{f.ContainerID}) || len(dropped) != 0 {
		t.Fatalf("added %v dropped %v", added, dropped)
	}
	sb, err := e.m.Get(f.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	if sb.State != StateRunning || sb.Image != "python:3.12" || sb.CPUs != 1 || sb.MemoryMB != 512 || !sb.Network ||
		sb.Isolation != IsolationGVisor || !sb.CreatedAt.Equal(f.CreatedAt) || sb.ExpiresAt != nil {
		t.Fatalf("sandbox: %+v", sb)
	}
	res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo adopted"}, nil, 1<<10)
	if err != nil || res.Stdout != "adopted\n" {
		t.Fatalf("run: %+v %v", res, err)
	}

	// Again with the same list: nothing changes.
	if added, dropped := e.m.Adopt(ctx, []Found{f}); len(added)+len(dropped) != 0 {
		t.Fatalf("second pass: added %v dropped %v", added, dropped)
	}
	// Its owner gave it no timeout, and the daemon gives it none.
	e.clock.Advance(365 * 24 * time.Hour)
	e.m.Sweep(ctx)
	if _, err := e.m.Get(f.ContainerID); err != nil {
		t.Fatalf("an adopted sandbox timed out: %v", err)
	}
}

func TestAdoptLetsGoOfWhatIsGoneAndRemovesNothing(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	f := foreign(t, e, true)
	e.m.Adopt(ctx, []Found{f})

	// It stopped running: the engine's own list of the daemon's containers
	// never had it, and Reconcile leaves it to Adopt.
	e.eng.Stop(f.ContainerID)
	e.m.Reconcile(ctx)
	if !hasContainer(e, f.ContainerID) {
		t.Fatal("Reconcile removed a container the daemon did not make")
	}

	added, dropped := e.m.Adopt(ctx, nil)
	if len(added) != 0 || !slices.Equal(dropped, []string{f.ContainerID}) {
		t.Fatalf("added %v dropped %v", added, dropped)
	}
	if _, err := e.m.Get(f.ContainerID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("still listed: %v", err)
	}
	if !hasContainer(e, f.ContainerID) {
		t.Fatal("letting go of a sandbox removed its container")
	}
}

func TestStartupCleanupLeavesSandboxesMadeOutsideTheDaemonAlone(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	f := foreign(t, e, true)
	e.m.Adopt(ctx, []Found{f})
	own := mustCreate(t, e.m, CreateRequest{})

	// The daemon starts again on the same state file.
	m, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !hasContainer(e, f.ContainerID) {
		t.Fatal("the startup cleanup removed a container the daemon did not make")
	}
	if _, err := m.Get(own.ID); err != nil {
		t.Fatalf("the daemon's own sandbox: %v", err)
	}
	// Taken in again by the next pass, under the same id.
	if added, _ := m.Adopt(ctx, []Found{f}); !slices.Equal(added, []string{f.ContainerID}) {
		t.Fatalf("added %v", added)
	}
}

func TestAdoptWaitsForAHelperThatAnswers(t *testing.T) {
	e := setup(t, 0, nil)
	f := foreign(t, e, false)
	if added, _ := e.m.Adopt(context.Background(), []Found{f}); len(added) != 0 {
		t.Fatalf("took in a sandbox whose helper does not answer: %v", added)
	}
	if _, err := e.m.Get(f.ContainerID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("listed: %v", err)
	}
}

func TestKillOfAnAdoptedSandboxRemovesIt(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	f := foreign(t, e, true)
	e.m.Adopt(ctx, []Found{f})
	if err := e.m.Kill(ctx, f.ContainerID); err != nil {
		t.Fatal(err)
	}
	if hasContainer(e, f.ContainerID) {
		t.Fatal("a kill asked for through the API left the container")
	}
	if _, err := e.m.Get(f.ContainerID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("still listed: %v", err)
	}
}

func TestAdoptNeverTakesTheIDOfTheDaemonsOwnSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	own := mustCreate(t, e.m, CreateRequest{})
	clash := foreign(t, e, true)
	clash.ContainerID = own.ID
	if added, dropped := e.m.Adopt(context.Background(), []Found{clash}); len(added)+len(dropped) != 0 {
		t.Fatalf("added %v dropped %v", added, dropped)
	}
	if sb, err := e.m.Get(own.ID); err != nil || sb.Image != "ubuntu:24.04" {
		t.Fatalf("the daemon's own sandbox changed: %+v %v", sb, err)
	}
}

// A daemon whose sandboxes run under gVisor takes in no sandbox that does
// not: it would list one with less isolation than the rest.
func TestAdoptUnderGVisorTakesInOnlySandboxesUnderGVisor(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.Isolation, c.Runtime = IsolationGVisor, RuntimeGVisor })
	ctx := context.Background()
	f := foreign(t, e, true)
	f.Isolation = IsolationContainer
	if added, _ := e.m.Adopt(ctx, []Found{f}); len(added) != 0 {
		t.Fatalf("took in a sandbox without gVisor: %v", added)
	}
	if _, err := e.m.Get(f.ContainerID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("it is listed: %v", err)
	}
	f.Isolation = IsolationGVisor
	if added, _ := e.m.Adopt(ctx, []Found{f}); !slices.Equal(added, []string{f.ContainerID}) {
		t.Fatalf("a sandbox under gVisor: %v", added)
	}

	// A daemon without gVisor takes in either.
	e = setup(t, 0, nil)
	f = foreign(t, e, true)
	f.Isolation = IsolationContainer
	if added, _ := e.m.Adopt(ctx, []Found{f}); len(added) != 1 {
		t.Fatalf("container isolation: %v", added)
	}
}

// A sandbox made outside the daemon and taken in does not count against
// MaxSandboxes: the limit is on what the daemon makes, and someone with
// kubectl would otherwise use up the API's sandboxes.
func TestAdoptedSandboxesDoNotCountAgainstTheLimit(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.MaxSandboxes = 1 })
	ctx := context.Background()
	f := foreign(t, e, true)
	if added, _ := e.m.Adopt(ctx, []Found{f}); len(added) != 1 {
		t.Fatalf("adopt: %v", added)
	}
	mustCreate(t, e.m, CreateRequest{})
	var lim *LimitError
	if _, err := e.m.Create(ctx, CreateRequest{}); !errors.As(err, &lim) {
		t.Errorf("a second create: %v, want the limit", err)
	}
}

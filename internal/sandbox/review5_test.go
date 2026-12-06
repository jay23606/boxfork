package sandbox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/internal/engine/enginetest"
	"boxfork/internal/guest"
)

// logging is a host whose warnings a test can read.
func logging(t *testing.T, change func(*Config)) (*env, *bytes.Buffer) {
	t.Helper()
	var logged bytes.Buffer
	e := setup(t, 0, func(c *Config) {
		c.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		if change != nil {
			change(c)
		}
	})
	return e, &logged
}

// A new volume belongs to root. An image whose commands run as another
// user could not write to it, so each new sandbox's helper is told, as
// root, to hand over the volumes mounted for writing.
func TestANewVolumeIsHandedToTheSandbox(t *testing.T) {
	ctx := context.Background()
	e, logged := logging(t, nil)
	for _, name := range []string{"data", "cache", "models"} {
		mustVolume(t, e.m, name)
	}
	// Nothing to hand over: no volume, or none that can be written.
	mustCreate(t, e.m, CreateRequest{})
	mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "models", Path: "/models", ReadOnly: true}}})
	if calls := e.eng.OwnCalls(); len(calls) != 0 {
		t.Fatalf("asked with nothing to hand over: %+v", calls)
	}
	sb := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{
		{Name: "data", Path: "/work/data"}, {Name: "models", Path: "/models", ReadOnly: true}, {Name: "cache", Path: "/cache"},
	}, SuspendAfter: dur(time.Minute), Timeout: dur(0)})
	calls := e.eng.OwnCalls()
	if len(calls) != 1 || calls[0].User != "0" || !slices.Equal(calls[0].Paths, []string{"/cache", "/work/data"}) {
		t.Fatalf("asked: %+v", calls)
	}
	if c := containerOf(t, e, sb.ID); calls[0].ID != c {
		t.Fatalf("asked in %s, the sandbox is %s", calls[0].ID, c)
	}
	// A sandbox that comes back, and a copy of one, are new containers.
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	say(t, e.m, sb.ID, "true")
	if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2}); err != nil {
		t.Fatal(err)
	}
	if calls := e.eng.OwnCalls(); len(calls) != 4 {
		t.Fatalf("after a wake and two copies: %d calls", len(calls))
	}
	if logged.Len() != 0 {
		t.Fatalf("logged: %s", logged)
	}

	// Where it cannot be done the sandbox is handed over all the same, and
	// the log says for which sandbox and why.
	for answer, why := range map[string]string{
		guest.OwnErr + " /cache: operation not permitted": "operation not permitted",
		"":                   "no answer",
		"WHAT is this":       "is this",
		guest.OwnDone + " 2": "",
		guest.OwnKept:        "",
	} {
		logged.Reset()
		e.eng.OwnAnswer = func(string) string { return answer }
		sb := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "cache", Path: "/cache"}}})
		if got := state(t, e.m, sb.ID); got.State != StateRunning {
			t.Fatalf("answer %q: the sandbox is %+v", answer, got)
		}
		out := logged.String()
		if why == "" && out != "" {
			t.Errorf("answer %q: logged %s", answer, out)
		}
		if why != "" && (!strings.Contains(out, "could not hand a sandbox its new volumes") || !strings.Contains(out, sb.ID) || !strings.Contains(out, why)) {
			t.Errorf("answer %q: logged %s", answer, out)
		}
	}
}

func containerOf(t *testing.T, e *env, id string) string {
	t.Helper()
	for _, c := range e.eng.Containers() {
		if c.Spec.Labels[LabelID] == id {
			return c.ID
		}
	}
	t.Fatalf("no container for %s", id)
	return ""
}

// The host is asked before each sandbox is put on the sandbox network, when
// the network is known to be there and the sandbox's container is not.
func TestTheHostIsAskedBeforeASandboxJoinsTheNetwork(t *testing.T) {
	ctx := context.Background()
	var eng *enginetest.Fake
	var asked []int // how many containers there were, each time
	var mu sync.Mutex // the copies of a fork are made at once
	var refuse error
	e := setup(t, 0, func(c *Config) {
		eng = c.Engine.(*enginetest.Fake)
		c.NetworkReady = func(context.Context) error {
			if !slices.Contains(eng.Networks(), NetworkName) {
				t.Error("asked before the network was there")
			}
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, len(eng.Containers()))
			return refuse
		}
	})
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(0)})
	if !slices.Equal(asked, []int{0}) {
		t.Fatalf("asked with this many containers there: %v", asked)
	}
	// Not for a sandbox that is on no network.
	off := false
	mustCreate(t, e.m, CreateRequest{Network: &off})
	if len(asked) != 1 {
		t.Fatalf("asked for a sandbox with the network off: %v", asked)
	}
	// Again when the sandbox comes back, and for each copy.
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	say(t, e.m, sb.ID, "true")
	if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 4 {
		t.Fatalf("after a wake and two copies, asked %d times", len(asked))
	}
	// A host that says no gets no sandbox, and no container is left.
	before := len(eng.Containers())
	refuse = errors.New("the rules for this network cannot be set")
	_, err := e.m.Create(ctx, CreateRequest{})
	if err == nil || !strings.Contains(err.Error(), "the rules for this network cannot be set") {
		t.Fatalf("create: %v", err)
	}
	if n := len(eng.Containers()); n != before {
		t.Fatalf("containers after the refusal: %d, before it %d", n, before)
	}
	if n := len(e.m.List()); n != 4 {
		t.Fatalf("sandboxes after the refusal: %d", n)
	}
	// One with the network off is no concern of the host's rules.
	mustCreate(t, e.m, CreateRequest{Network: &off})
}

// A copy mounts what its original mounts: not also a volume the host was
// told since to mount in every new sandbox, which would cover what the
// original has at that path.
func TestACopyDoesNotTakeUpTheHostsNewerDefaults(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	mustVolume(t, e.m, "cache")
	orig := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	// The daemon is started again with a default it did not have.
	e.m.cfg.DefaultVolumes = []Mount{{Name: "cache", Path: "/cache"}}
	fork, err := e.m.Fork(ctx, orig.ID, ForkRequest{Count: 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range fork.Sandboxes {
		if !reflect.DeepEqual(c.Volumes, orig.Volumes) || len(mountsOf(t, e, c.ID)) != 1 {
			t.Fatalf("a copy's volumes: %+v, mounted %+v", c.Volumes, mountsOf(t, e, c.ID))
		}
	}
	// A new sandbox does get it.
	if sb := mustCreate(t, e.m, CreateRequest{}); len(sb.Volumes) != 1 || sb.Volumes[0].Path != "/cache" {
		t.Fatalf("a new sandbox's volumes: %+v", sb.Volumes)
	}
	// An original with as many volumes as a sandbox may have can still be
	// copied.
	var full []Mount
	for i := 0; i < MaxMounts; i++ {
		full = append(full, Mount{Name: "data", Path: "/m/" + string(rune('a'+i))})
	}
	e.m.cfg.DefaultVolumes = nil
	big := mustCreate(t, e.m, CreateRequest{Volumes: full})
	e.m.cfg.DefaultVolumes = []Mount{{Name: "cache", Path: "/cache"}}
	if _, err := e.m.Fork(ctx, big.ID, ForkRequest{Count: 1}); err != nil {
		t.Fatalf("copying a sandbox with %d volumes: %v", MaxMounts, err)
	}
	// A new sandbox that asks for as many is told what leaves it short.
	_, err = e.m.Create(ctx, CreateRequest{Volumes: full})
	var inv *InvalidError
	if !errors.As(err, &inv) || !strings.Contains(inv.Msg, "this host mounts 1 of its own") || !strings.Contains(inv.Msg, "room for 15") {
		t.Fatalf("a new sandbox with %d volumes and a default: %v", MaxMounts, err)
	}
	// One that asks for too many by itself is told only that.
	_, err = e.m.Create(ctx, CreateRequest{Volumes: append(slices.Clone(full), Mount{Name: "data", Path: "/m/z"})})
	if !errors.As(err, &inv) || strings.Contains(inv.Msg, "of its own") {
		t.Fatalf("a new sandbox with %d volumes: %v", MaxMounts+1, err)
	}
}

// A volume held only by a sandbox nobody can see, or kill, is not said to
// be held by a sandbox to kill.
func TestAVolumeHeldByASandboxNobodyCanSee(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	seen := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	going := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	e.m.mu.Lock()
	e.m.boxes[going.ID].dying = true
	e.m.mu.Unlock()
	var inUse *InUseError
	err := e.m.DeleteVolume(ctx, "data")
	if !errors.As(err, &inUse) || !strings.Contains(inUse.Msg, seen.ID) || strings.Contains(inUse.Msg, going.ID) || !strings.Contains(inUse.Msg, "kill that sandbox first") {
		t.Fatalf("with one user seen and one going: %v", err)
	}
	if err := e.m.Kill(ctx, seen.ID); err != nil {
		t.Fatal(err)
	}
	err = e.m.DeleteVolume(ctx, "data")
	if !errors.As(err, &inUse) || strings.Contains(inUse.Msg, "sbx_") || strings.Contains(inUse.Msg, "kill") || !strings.Contains(inUse.Msg, "being made or removed") {
		t.Fatalf("with only a sandbox that is going: %v", err)
	}
}

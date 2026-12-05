package sandbox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentbox/internal/engine"
	"agentbox/internal/engine/enginetest"
	"agentbox/internal/gpu"
	"agentbox/internal/guest"
)

// What an engine and a GPU can do wrong around a suspension, and what must
// still hold then: a sandbox's files are never in fewer than one place, and
// a GPU is never two containers'.

// faultyRemove is an engine whose Remove can go wrong in the ways a real
// one does.
type faultyRemove struct {
	*enginetest.Fake
	// kills: the container is stopped, and then cannot be deleted. Docker
	// answers so when the container's files are busy.
	kills atomic.Bool
	// late: the container is deleted, but the answer is an error, as when
	// the time allowed runs out while the engine carries on.
	late atomic.Bool
}

func (f *faultyRemove) Remove(ctx context.Context, id string) error {
	switch {
	case f.kills.Load():
		f.Fake.Stop(id)
		return errors.New("driver failed to remove root filesystem: device or resource busy")
	case f.late.Load():
		f.Fake.Remove(ctx, id)
		return context.DeadlineExceeded
	}
	return f.Fake.Remove(ctx, id)
}

func faulty(t *testing.T, gpus int) (*env, *faultyRemove) {
	t.Helper()
	var eng *faultyRemove
	e := setup(t, gpus, func(c *Config) {
		eng = &faultyRemove{Fake: c.Engine.(*enginetest.Fake)}
		c.Engine = eng
	})
	return e, eng
}

func suspendOne(t *testing.T, e *env, id string) {
	t.Helper()
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(context.Background()); len(got) != 1 || got[0] != id {
		t.Fatalf("suspended %v, want %s", got, id)
	}
}

func TestAContainerKilledButNotRemovedBySuspending(t *testing.T) {
	ctx := context.Background()
	e, eng := faulty(t, 1)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	container := e.eng.Containers()[0].ID

	eng.kills.Store(true)
	suspendOne(t, e, sb.ID)
	// The container is dead. The saved files are all there is of the
	// sandbox now, and they are kept.
	if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(snapshotImages(e)) != 1 {
		t.Fatalf("after the removal failed: %+v, images %v", got, snapshotImages(e))
	}
	// Reconcile sees a dead container. The sandbox is not that container.
	if gone := e.m.Reconcile(ctx); len(gone) != 0 {
		t.Fatalf("reconcile forgot %v", gone)
	}
	if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(snapshotImages(e)) != 1 {
		t.Fatalf("after a reconcile: %+v, images %v", got, snapshotImages(e))
	}
	// The container may still be on the GPU: it is not handed out, and the
	// sandbox, whose name the container has, waits.
	if held(e)["GPU-a"] != sb.ID {
		t.Fatalf("the GPU of a container that is still there was freed: %v", held(e))
	}
	var noGPU *gpu.ErrUnavailable
	if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); !errors.As(err, &noGPU) {
		t.Fatalf("a second sandbox on the same GPU: %v", err)
	}
	if _, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1024); err == nil || !strings.Contains(err.Error(), "its earlier container is still being removed") || !strings.Contains(err.Error(), "Its files are saved") {
		t.Fatalf("a command meanwhile: %v", err)
	}

	// The engine recovers: the container goes, the GPU is free, and the
	// sandbox comes back from its files.
	eng.kills.Store(false)
	e.m.Reconcile(ctx)
	if len(e.eng.Containers()) != 0 || len(held(e)) != 0 {
		t.Fatalf("after the engine recovered: %d containers, held %v", len(e.eng.Containers()), held(e))
	}
	if out := say(t, e.m, sb.ID, "echo back"); out != "back" {
		t.Fatalf("said %q", out)
	}
	cs := e.eng.Containers()
	if len(cs) != 1 || cs[0].ID == container || !strings.HasPrefix(cs[0].Spec.Image, snapshotRepo+":") || held(e)["GPU-a"] != sb.ID {
		t.Fatalf("back: containers %+v, held %v", cs, held(e))
	}
}

func TestARemovalThatReportsFailureButHappened(t *testing.T) {
	e, eng := faulty(t, 1)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	eng.late.Store(true)
	suspendOne(t, e, sb.ID)
	eng.late.Store(false)
	// The container is gone, so nothing holds the GPU or the name.
	if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(snapshotImages(e)) != 1 || len(held(e)) != 0 || len(e.eng.Containers()) != 0 {
		t.Fatalf("%+v, images %v, held %v, containers %d", got, snapshotImages(e), held(e), len(e.eng.Containers()))
	}
	if out := say(t, e.m, sb.ID, "echo back"); out != "back" {
		t.Fatalf("said %q", out)
	}
}

// A sandbox that could not come back leaves a container that cannot be
// removed, on the GPU. Killing the sandbox, or its timing out, must not free
// that GPU.
func TestAGPUOutlivesItsSandboxWhileAContainerIsStillOnIt(t *testing.T) {
	for _, how := range []string{"kill", "expiry"} {
		ctx := context.Background()
		e := setup(t, 1, nil)
		sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute), Timeout: dur(time.Hour)})
		suspendOne(t, e, sb.ID)
		e.eng.GPUsSeen = func(string) string { return "OK GPU-other" }
		e.eng.SetFail("Remove", errors.New("engine busy"))
		if _, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1024); err == nil {
			t.Fatal("came back seeing another GPU")
		}
		if cs := e.eng.Containers(); len(cs) != 1 || !cs[0].Running || held(e)["GPU-a"] != sb.ID {
			t.Fatalf("%s: before: containers %+v, held %v", how, cs, held(e))
		}
		switch how {
		case "kill":
			if err := e.m.Kill(ctx, sb.ID); err != nil {
				t.Fatal(err)
			}
		case "expiry":
			e.clock.Advance(time.Hour)
			if got := e.m.Sweep(ctx); len(got) != 1 {
				t.Fatalf("swept %v", got)
			}
		}
		if _, err := e.m.Get(sb.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: the sandbox is still there: %v", how, err)
		}
		if len(held(e)) != 1 {
			t.Fatalf("%s: the GPU of a container that still runs was freed", how)
		}
		e.eng.GPUsSeen = nil
		var noGPU *gpu.ErrUnavailable
		if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); !errors.As(err, &noGPU) {
			t.Fatalf("%s: a new sandbox on a GPU a container still runs on: %v", how, err)
		}
		// Once that container is gone the GPU is free.
		e.eng.SetFail("Remove", nil)
		e.m.Reconcile(ctx)
		if len(held(e)) != 0 || len(e.eng.Containers()) != 0 {
			t.Fatalf("%s: after the container went: held %v, %d containers", how, held(e), len(e.eng.Containers()))
		}
		mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	}
}

func TestAGPUThatFailsItsSandboxIsNotTheNextOneHandedOut(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 2, nil)
	// GPU-a fails inside containers, though the host still lists it.
	e.eng.GPUsSeen = func(id string) string {
		for _, c := range e.eng.Containers() {
			if c.ID == id && c.Spec.GPU != nil {
				if slices.Contains(c.Spec.GPU.DeviceIDs, "GPU-a") {
					return "ERR Unable to determine the device handle for GPU0000:01:00.0: Unknown Error"
				}
				return "OK " + strings.Join(c.Spec.GPU.DeviceIDs, ",")
			}
		}
		return "UNKNOWN"
	}
	if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); err == nil || !strings.Contains(err.Error(), "the GPU driver fails inside it") {
		t.Fatalf("on the failing GPU: %v", err)
	}
	// The next one gets the GPU that works, not the same one again.
	b := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	if b.GPUs[0].UUID != "GPU-b" || !b.GPUVerified {
		t.Fatalf("the next sandbox: %+v", b)
	}
	for _, s := range e.gpus.Status(ctx) {
		if s.Suspect != (s.UUID == "GPU-a") {
			t.Errorf("status of %s: suspect=%v", s.UUID, s.Suspect)
		}
	}
	// And a suspended sandbox comes back on it.
	suspendOne(t, e, b.ID)
	if out := say(t, e.m, b.ID, "echo back"); out != "back" || state(t, e.m, b.ID).GPUs[0].UUID != "GPU-b" {
		t.Fatalf("back: %q on %+v", out, state(t, e.m, b.ID).GPUs)
	}
	// A request that needs both still gets the doubted one, and says why
	// it fails.
	if err := e.m.Kill(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 2}}); err == nil || !strings.Contains(err.Error(), "the GPU driver fails inside it") {
		t.Fatalf("both GPUs: %v", err)
	}
	// Once a sandbox has seen it from inside, it is as good as any.
	e.eng.GPUsSeen = nil
	both := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 2}})
	if !both.GPUVerified {
		t.Fatalf("%+v", both)
	}
	for _, s := range e.gpus.Status(ctx) {
		if s.Suspect {
			t.Errorf("%s is still doubted after a sandbox saw it", s.UUID)
		}
	}
}

func TestASandboxWithoutNvidiaSMIIsCountedByItsDeviceFiles(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		answer, mode string
		gpus         int
		say          string // "" means it is created, unverified
	}{
		{"COUNT 1", GPUCheckAuto, 1, ""},
		{"COUNT 2", GPUCheckAuto, 2, ""},
		{"COUNT 0", GPUCheckAuto, 1, "was given 1 GPU(s) (GPU-a) but has 0"},
		{"COUNT 2", GPUCheckAuto, 1, "was given 1 GPU(s) (GPU-a) but has 2"},
		{"COUNT 1", GPUCheckAuto, 2, "was given 2 GPU(s) (GPU-a, GPU-b) but has 1"},
		{"COUNT many", GPUCheckAuto, 1, "an answer that is not understood"},
		{"COUNT 1", GPUCheckRequire, 1, "which GPUs it has cannot be read"},
	} {
		e := setup(t, 2, func(c *Config) { c.GPUCheck = tc.mode })
		e.eng.GPUsSeen = func(string) string { return tc.answer }
		sb, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: tc.gpus}})
		if tc.say == "" {
			if err != nil || sb.GPUVerified || len(sb.GPUs) != tc.gpus {
				t.Errorf("%q with %d GPU(s): %+v, %v", tc.answer, tc.gpus, sb, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.say) {
			t.Errorf("%q with %d GPU(s), %s: %v, want %q", tc.answer, tc.gpus, tc.mode, err, tc.say)
		}
		if len(e.eng.Containers()) != 0 || len(held(e)) != 0 {
			t.Errorf("%q: left %d containers, held %v", tc.answer, len(e.eng.Containers()), held(e))
		}
	}
}

func TestACopyGivenGPUsGetsTheHostsIdleTime(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 2, func(c *Config) { c.GPUIdleSuspend = 5 * time.Minute })
	// copyOf makes one copy, hands it to check, and removes it.
	copyOf := func(orig Sandbox, req ForkRequest, check func(c Sandbox)) {
		t.Helper()
		f, err := e.m.Fork(ctx, orig.ID, req)
		if err != nil {
			t.Fatal(err)
		}
		check(f.Sandboxes[0])
		if err := e.m.Kill(ctx, f.Sandboxes[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	plain := mustCreate(t, e.m, CreateRequest{})
	// Its original had no GPUs, so nothing was ever said about idle GPUs.
	copyOf(plain, ForkRequest{GPU: &gpu.Request{Count: 1}}, func(c Sandbox) {
		if len(c.GPUs) != 1 || c.SuspendAfterSeconds != 300 {
			t.Fatalf("a GPU copy of a sandbox without GPUs: %d GPU(s), suspended after %d s", len(c.GPUs), c.SuspendAfterSeconds)
		}
		e.clock.Advance(5 * time.Minute)
		if got := e.m.Reclaim(ctx); len(got) != 1 || got[0] != c.ID {
			t.Errorf("after five idle minutes: suspended %v", got)
		}
	})
	copyOf(plain, ForkRequest{}, func(c Sandbox) {
		if c.SuspendAfterSeconds != 0 {
			t.Errorf("a copy without GPUs: suspended after %d s", c.SuspendAfterSeconds)
		}
	})
	// What an original was told holds for its copies.
	own := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	copyOf(own, ForkRequest{GPU: &gpu.Request{Count: 1}}, func(c Sandbox) {
		if len(c.GPUs) != 1 || c.SuspendAfterSeconds != 60 {
			t.Errorf("a GPU copy of a sandbox with its own idle time: %d GPU(s), %d s", len(c.GPUs), c.SuspendAfterSeconds)
		}
	})
	never := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(0)})
	copyOf(never, ForkRequest{}, func(c Sandbox) {
		if len(c.GPUs) != 1 || c.SuspendAfterSeconds != 0 {
			t.Errorf("a copy of a GPU sandbox that is never suspended: %d GPU(s), %d s", len(c.GPUs), c.SuspendAfterSeconds)
		}
	})
}

func TestAContainerThatDiesWhileItsFilesAreSaved(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 1, nil)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	var forgot []string
	e.eng.OnCommit = func(id string) {
		e.eng.Stop(id)
		// The round that would notice comes in the middle of the saving.
		forgot = e.m.Reconcile(ctx)
	}
	suspendOne(t, e, sb.ID)
	e.eng.OnCommit = nil
	if len(forgot) != 0 {
		t.Fatalf("forgotten while it was being suspended: %v", forgot)
	}
	// It is suspended like any other: one copy of its files, no container,
	// no GPU, and it comes back.
	if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(snapshotImages(e)) != 1 || len(e.eng.Containers()) != 0 || len(held(e)) != 0 {
		t.Fatalf("%+v, images %v, %d containers, held %v", got, snapshotImages(e), len(e.eng.Containers()), held(e))
	}
	say(t, e.m, sb.ID, "true")
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	e.m.Reconcile(ctx)
	if imgs := snapshotImages(e); len(imgs) != 0 {
		t.Fatalf("left after the kill: %v", imgs)
	}
}

// racingEngine lets a test act between the steps of a Reconcile.
type racingEngine struct {
	*enginetest.Fake
	armed     atomic.Bool
	onList    func()
	onInspect func(id string)
}

func (r *racingEngine) List(ctx context.Context, label string) ([]engine.Container, error) {
	out, err := r.Fake.List(ctx, label)
	if r.armed.Load() && r.onList != nil {
		f := r.onList
		r.onList = nil
		f()
	}
	return out, err
}

func (r *racingEngine) Inspect(ctx context.Context, id string) (engine.Container, error) {
	if r.armed.Load() && r.onInspect != nil {
		r.onInspect(id)
	}
	return r.Fake.Inspect(ctx, id)
}

// Reconcile works from a list that is old by the time it acts. A sandbox
// that came back after the list was taken, and was suspended again while
// Reconcile was busy elsewhere, has no dead container: it has none.
func TestReconcileLooksAgainBeforeItForgets(t *testing.T) {
	ctx := context.Background()
	// Which of the two Reconcile turns to first is not fixed, and only one
	// order shows the fault: tried often enough to meet it.
	for try := range 30 {
		var eng *racingEngine
		e := setup(t, 0, func(c *Config) {
			eng = &racingEngine{Fake: c.Engine.(*enginetest.Fake)}
			c.Engine = eng
		})
		x := mustCreate(t, e.m, CreateRequest{})
		xc := e.eng.Containers()[0].ID
		a := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
		suspendOne(t, e, a.ID)
		e.eng.Stop(xc) // x's container really ended
		eng.onList = func() {
			if _, err := e.m.Resume(ctx, a.ID); err != nil {
				t.Errorf("bringing a back: %v", err)
			}
		}
		var once sync.Once
		eng.onInspect = func(id string) {
			if id == xc {
				once.Do(func() {
					e.clock.Advance(time.Minute)
					e.m.Reclaim(ctx)
				})
			}
		}
		eng.armed.Store(true)
		forgot := e.m.Reconcile(ctx)
		eng.armed.Store(false)
		if len(forgot) != 1 || forgot[0] != x.ID {
			t.Fatalf("try %d: forgot %v, want only %s", try, forgot, x.ID)
		}
		if got := state(t, e.m, a.ID); got.State != StateSuspended || len(snapshotImages(e)) != 1 {
			t.Fatalf("try %d: the suspended sandbox: %+v, images %v", try, got, snapshotImages(e))
		}
		if out := say(t, e.m, a.ID, "echo back"); out != "back" {
			t.Fatalf("try %d: said %q", try, out)
		}
	}
}

func TestAnImageThatKeepsFilesInAVolume(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 1, func(c *Config) { c.GPUIdleSuspend = 5 * time.Minute })
	data := "/var/lib/postgresql/data"
	e.eng.SetImage("postgres:17", engine.Image{Volumes: []string{data}, Layers: 14})

	// Asked for by name, suspending is refused: it would lose those files.
	var bad *InvalidError
	_, err := e.m.Create(ctx, CreateRequest{Image: "postgres:17", SuspendAfter: dur(time.Minute)})
	if !errors.As(err, &bad) || !strings.Contains(err.Error(), data) || !strings.Contains(err.Error(), "cannot be suspended") {
		t.Fatalf("asked to be suspended: %v", err)
	}
	if len(e.eng.Containers()) != 0 || len(e.m.List()) != 0 {
		t.Fatalf("left %d containers, %d sandboxes", len(e.eng.Containers()), len(e.m.List()))
	}
	// The host's own idle time is just not applied, and the sandbox says
	// which files are the ones.
	sb := mustCreate(t, e.m, CreateRequest{Image: "postgres:17", GPU: &gpu.Request{Count: 1}})
	if sb.SuspendAfterSeconds != 0 || len(sb.UnsavedPaths) != 1 || sb.UnsavedPaths[0] != data {
		t.Fatalf("created: suspended after %d s, unsaved %v", sb.SuspendAfterSeconds, sb.UnsavedPaths)
	}
	e.clock.Advance(time.Hour)
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v", got)
	}
	// Even a record that says otherwise is not acted on.
	e.m.mu.Lock()
	e.m.boxes[sb.ID].SuspendAfterSeconds = 60
	e.m.mu.Unlock()
	e.clock.Advance(time.Hour)
	if got := e.m.Reclaim(ctx); len(got) != 0 || len(e.eng.Containers()) != 1 {
		t.Fatalf("suspended %v; %d containers", got, len(e.eng.Containers()))
	}
	// A snapshot is taken, and says what it leaves out; so does a sandbox
	// started from it.
	snap, err := e.m.Snapshot(ctx, sb.ID, nil)
	if err != nil || len(snap.ExcludedPaths) != 1 || snap.ExcludedPaths[0] != data {
		t.Fatalf("snapshot: %+v, %v", snap, err)
	}
	from := mustCreate(t, e.m, CreateRequest{Snapshot: snap.ID})
	if len(from.UnsavedPaths) != 1 || from.UnsavedPaths[0] != data {
		t.Fatalf("from the snapshot: %v", from.UnsavedPaths)
	}
	// An ordinary image has none of this.
	plain := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	if plain.UnsavedPaths != nil || plain.SuspendAfterSeconds != 60 {
		t.Fatalf("an ordinary image: %+v", plain)
	}
	if s, err := e.m.Snapshot(ctx, plain.ID, nil); err != nil || s.ExcludedPaths != nil {
		t.Fatalf("its snapshot: %+v, %v", s, err)
	}
}

func TestASandboxSuspendedTooOftenKeepsRunning(t *testing.T) {
	ctx := context.Background()
	var logged bytes.Buffer
	e := setup(t, 1, func(c *Config) {
		c.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	})
	// One suspension short of the most an engine can be asked to build on.
	e.eng.SetImage("ubuntu:24.04", engine.Image{Layers: MaxLayers - 1})
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	suspendOne(t, e, sb.ID)
	say(t, e.m, sb.ID, "true")

	// The next one would not be saved. The sandbox stays, GPU and all, and
	// that is said once, not every time it is looked at.
	for range 3 {
		e.clock.Advance(time.Minute)
		if got := e.m.Reclaim(ctx); len(got) != 0 {
			t.Fatalf("suspended %v beyond the limit", got)
		}
	}
	if got := state(t, e.m, sb.ID); got.State != StateRunning || held(e)["GPU-a"] != sb.ID || len(snapshotImages(e)) != 1 {
		t.Fatalf("%+v, held %v, images %v", got, held(e), snapshotImages(e))
	}
	if n := strings.Count(logged.String(), "so often that its files cannot be saved once more"); n != 1 {
		t.Errorf("said %d times:\n%s", n, logged.String())
	}
	// It still works, and can still be snapshotted and forked.
	if out := say(t, e.m, sb.ID, "echo ok"); out != "ok" {
		t.Fatalf("said %q", out)
	}
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
		t.Fatalf("snapshot at the limit: %v", err)
	}
	if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{GPU: &gpu.Request{}}); err != nil {
		t.Fatalf("fork at the limit: %v", err)
	}
	// The count survives a restart of the daemon.
	again, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Hour)
	if got := again.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("after a restart: suspended %v", got)
	}
}

func TestSavingThatOutlastsTheIdleTimeIsNotIdleness(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	e.eng.OnCommit = func(string) { e.clock.Advance(5 * time.Minute) }
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
		t.Fatal(err)
	}
	e.eng.OnCommit = nil
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v the moment its snapshot was done", got)
	}
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("a minute later: %v", got)
	}
}

func TestNobodyIsBroughtBackForACallerWhoLeft(t *testing.T) {
	e := setup(t, 1, nil)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	suspendOne(t, e, sb.ID)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.m.Run(gone, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1024); !errors.Is(err, context.Canceled) {
		t.Fatalf("a command from a caller who left: %v", err)
	}
	if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(e.eng.Containers()) != 0 || len(held(e)) != 0 {
		t.Fatalf("%+v, %d containers, held %v", got, len(e.eng.Containers()), held(e))
	}
	say(t, e.m, sb.ID, "true")
}

func TestARestartWhileASandboxsGPUIsGone(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 2, nil)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	other := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	if sb.GPUs[0].UUID != "GPU-a" || other.GPUs[0].UUID != "GPU-b" {
		t.Fatalf("%v %v", sb.GPUs, other.GPUs)
	}
	// The driver has lost GPU-a by the time the daemon starts again.
	alloc, err := gpu.NewAllocator(ctx, prober{{Index: 1, UUID: "GPU-b", Name: "NVIDIA A100", MemoryMB: 40960}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.cfg
	cfg.GPUs = alloc
	again, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The sandbox still runs, and its files are in it: it is kept.
	if got, err := again.Get(sb.ID); err != nil || got.State != StateRunning {
		t.Fatalf("the sandbox whose GPU is gone: %+v, %v", got, err)
	}
	if len(e.eng.Containers()) != 2 {
		t.Fatalf("%d containers", len(e.eng.Containers()))
	}
	if out := say(t, again, sb.ID, "echo ok"); out != "ok" {
		t.Fatalf("said %q", out)
	}
	// The other one's GPU is still its own.
	st := alloc.Status(ctx)
	if len(st) != 1 || st[0].SandboxID != other.ID {
		t.Fatalf("status: %+v", st)
	}
}

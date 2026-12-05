package sandbox

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agentbox/internal/engine"
	"agentbox/internal/engine/enginetest"
	"agentbox/internal/gpu"
	"agentbox/internal/guest"
)

func mustPool(t *testing.T, e *env, req PoolRequest) Pool {
	t.Helper()
	p, _, err := e.m.SetPool(context.Background(), req)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	e.m.FillPools(context.Background())
	got, err := e.m.GetPool(p.ID)
	if err != nil {
		t.Fatalf("pool after filling: %v", err)
	}
	return got
}

// waitingIDs are the sandboxes of a pool that can be handed out, oldest first.
func waitingIDs(e *env, pool string) []string {
	e.m.mu.Lock()
	defer e.m.mu.Unlock()
	var ids []string
	for _, rec := range e.m.waiting(pool) {
		ids = append(ids, rec.ID)
	}
	return ids
}

func running(e *env) int {
	n := 0
	for _, c := range e.eng.Containers() {
		if c.Running {
			n++
		}
	}
	return n
}

func TestAPoolHandsOutASandboxThatIsAlreadyRunning(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 3})
	if pool.Ready != 3 || pool.Image != "ubuntu:24.04" || pool.CPUs != 2 || pool.MemoryMB != 1024 || !pool.Network {
		t.Fatalf("pool: %+v", pool)
	}
	if n := running(e); n != 3 {
		t.Fatalf("%d containers run, want 3", n)
	}
	// Nobody's yet: not listed, not found, not to be killed by an id guessed.
	if got := e.m.List(); len(got) != 0 {
		t.Fatalf("waiting sandboxes are listed: %+v", got)
	}
	ids := waitingIDs(e, pool.ID)
	if _, err := e.m.Get(ids[0]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get of a waiting sandbox: %v", err)
	}
	if err := e.m.Kill(ctx, ids[0]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("kill of a waiting sandbox: %v", err)
	}
	if _, err := e.m.Run(ctx, ids[0], guest.RunSpec{Cmd: "true"}, nil, 1<<20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("command in a waiting sandbox: %v", err)
	}
	if _, err := e.m.Snapshot(ctx, ids[0], nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("snapshot of a waiting sandbox: %v", err)
	}

	e.clock.Advance(10 * time.Minute)
	now := e.clock.Now()
	sb := mustCreate(t, e.m, CreateRequest{Metadata: map[string]string{"task": "7"}, Timeout: dur(time.Hour)})
	// The one that waited longest, and no container was started for it.
	if sb.ID != ids[0] {
		t.Fatalf("handed out %s, want the oldest, %s", sb.ID, ids[0])
	}
	if n := len(e.eng.Containers()); n != 3 {
		t.Fatalf("%d containers exist after the hand-out, want the same 3", n)
	}
	if sb.Metadata["task"] != "7" || !sb.CreatedAt.Equal(now) || sb.ExpiresAt == nil || !sb.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("handed out as %+v at %s", sb, now)
	}
	// From here on it is a sandbox like any other.
	if got, err := e.m.Get(sb.ID); err != nil || got.ID != sb.ID {
		t.Fatalf("get: %+v, %v", got, err)
	}
	if got := e.m.List(); len(got) != 1 || got[0].ID != sb.ID {
		t.Fatalf("list: %+v", got)
	}
	if res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); err != nil || res.ExitCode != 0 {
		t.Fatalf("command: %+v, %v", res, err)
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 2 {
		t.Fatalf("ready after a hand-out: %d", got.Ready)
	}

	// The next pass replaces it.
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 3 {
		t.Fatalf("ready after refilling: %d", got.Ready)
	}
	if n := running(e); n != 4 {
		t.Fatalf("%d containers run, want 4", n)
	}
	// It expires like any other, and the ones still waiting do not.
	e.clock.Advance(2 * time.Hour)
	if gone := e.m.Sweep(ctx); !slices.Equal(gone, []string{sb.ID}) {
		t.Fatalf("swept %v, want only %s", gone, sb.ID)
	}
	e.clock.Advance(1000 * time.Hour)
	if gone := e.m.Sweep(ctx); len(gone) != 0 {
		t.Fatalf("waiting sandboxes were swept: %v", gone)
	}
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("waiting sandboxes were suspended: %v", got)
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 3 {
		t.Fatalf("ready after a long wait: %d", got.Ready)
	}
}

func TestOnlyARequestForExactlyThePoolsSandboxIsServedFromIt(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	if _, err := e.m.CreateVolume(ctx, "data"); err != nil {
		t.Fatal(err)
	}
	pool := mustPool(t, e, PoolRequest{Size: 2})
	off := false
	for name, req := range map[string]CreateRequest{
		"another image":         {Image: "python:3.12"},
		"more CPUs":             {CPUs: 4},
		"more memory":           {MemoryMB: 2048},
		"no network":            {Network: &off},
		"an environment":        {Env: map[string]string{"A": "1"}},
		"a volume":              {Volumes: []Mount{{Name: "data", Path: "/data"}}},
		"a GPU":                 {GPU: &gpu.Request{Count: 1}, MemoryMB: 1024},
		"its own mounts, fixed": {volumesFinal: true},
	} {
		before := len(e.eng.Containers())
		sb, err := e.m.Create(ctx, req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n := len(e.eng.Containers()); n != before+1 {
			t.Errorf("%s: served from the pool (%d containers, was %d)", name, n, before)
		}
		if got, _ := e.m.GetPool(pool.ID); got.Ready != 2 {
			t.Errorf("%s: the pool has %d ready, want its 2", name, got.Ready)
		}
		if err := e.m.Kill(ctx, sb.ID); err != nil {
			t.Fatal(err)
		}
	}
	// The same shape spelled out is the pool's shape.
	on := true
	before := len(e.eng.Containers())
	mustCreate(t, e.m, CreateRequest{Image: "ubuntu:24.04", CPUs: 2, MemoryMB: 1024, Network: &on})
	if n := len(e.eng.Containers()); n != before {
		t.Fatalf("a request that spells out the pool's shape was not served from it")
	}
}

func TestAPoolOfAnotherShape(t *testing.T) {
	e := setup(t, 0, nil)
	off := false
	pool := mustPool(t, e, PoolRequest{Image: "python:3.12", Size: 1, CPUs: 1, MemoryMB: 512, Network: &off})
	if pool.Network || pool.CPUs != 1 || pool.MemoryMB != 512 || pool.Image != "python:3.12" {
		t.Fatalf("pool: %+v", pool)
	}
	c := e.eng.Containers()[0]
	if c.Spec.Image != "python:3.12" || c.Spec.MemoryMB != 512 || c.Spec.CPUs != 1 || c.Spec.Network != "none" {
		t.Fatalf("its sandbox was started as %+v", c.Spec)
	}
	// The default shape is not this pool's.
	mustCreate(t, e.m, CreateRequest{Image: "python:3.12"})
	if n := len(e.eng.Containers()); n != 2 {
		t.Fatalf("a request of another shape was served from the pool")
	}
	sb := mustCreate(t, e.m, CreateRequest{Image: "python:3.12", CPUs: 1, MemoryMB: 512, Network: &off})
	if n := len(e.eng.Containers()); n != 2 || sb.Network || sb.MemoryMB != 512 {
		t.Fatalf("the pool's own shape was not served from it: %+v, %d containers", sb, n)
	}
}

func TestPoolValidation(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.MaxPooled = 5 })
	ctx := context.Background()
	for name, req := range map[string]PoolRequest{
		"no size":            {},
		"negative size":      {Size: -1},
		"negative CPUs":      {Size: 1, CPUs: -1},
		"negative memory":    {Size: 1, MemoryMB: -1},
		"image and snapshot": {Size: 1, Image: "ubuntu:24.04", Snapshot: "snap_x"},
		"not an image":       {Size: 1, Image: "a b"},
		"a snapshot's image": {Size: 1, Image: "agentbox-snapshot:abc"},
	} {
		var inv *InvalidError
		if _, _, err := e.m.SetPool(ctx, req); !errors.As(err, &inv) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 1, Snapshot: "snap_none"}); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("a snapshot that does not exist: %v", err)
	}
	if got := e.m.ListPools(); len(got) != 0 {
		t.Fatalf("refused pools were kept: %+v", got)
	}
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 5}); err != nil {
		t.Fatalf("a pool at the limit: %v", err)
	}
	if _, err := e.m.GetPool("pool_none"); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("get of no pool: %v", err)
	}
	if err := e.m.DeletePool(ctx, "pool_none"); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("delete of no pool: %v", err)
	}
}

func TestAskingAgainForAPoolChangesItsSize(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	first, created, err := e.m.SetPool(ctx, PoolRequest{Size: 4})
	if err != nil || !created {
		t.Fatalf("first: %v, created %v", err, created)
	}
	e.m.FillPools(ctx)
	ids := waitingIDs(e, first.ID)

	// Spelled out or left to the defaults, it is the same pool.
	second, created, err := e.m.SetPool(ctx, PoolRequest{Image: "ubuntu:24.04", CPUs: 2, MemoryMB: 1024, Size: 2})
	if err != nil || created || second.ID != first.ID || second.Size != 2 {
		t.Fatalf("second: %+v, created %v, %v", second, created, err)
	}
	if got := e.m.ListPools(); len(got) != 1 {
		t.Fatalf("pools: %+v", got)
	}
	// Before the next pass no more than its size are handed out as waiting.
	e.m.FillPools(ctx)
	if got := waitingIDs(e, first.ID); !slices.Equal(got, ids[:2]) {
		t.Fatalf("after shrinking: %v, want the two oldest, %v", got, ids[:2])
	}
	if n := running(e); n != 2 {
		t.Fatalf("%d containers run after shrinking, want 2", n)
	}
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 3}); err != nil {
		t.Fatal(err)
	}
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(first.ID); got.Ready != 3 || running(e) != 3 {
		t.Fatalf("after growing: %d ready, %d containers", got.Ready, running(e))
	}
	// A pool of another shape is another pool.
	other, created, err := e.m.SetPool(ctx, PoolRequest{Size: 1, CPUs: 1})
	if err != nil || !created || other.ID == first.ID {
		t.Fatalf("another shape: %+v, created %v, %v", other, created, err)
	}
}

func TestDeletingAPoolRemovesWhatWaitsAndKeepsWhatWasHandedOut(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 3})
	mine := mustCreate(t, e.m, CreateRequest{})
	if err := e.m.DeletePool(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.m.ListPools(); len(got) != 0 {
		t.Fatalf("pools: %+v", got)
	}
	if n := running(e); n != 1 {
		t.Fatalf("%d containers run, want only the one handed out", n)
	}
	if _, err := e.m.Get(mine.ID); err != nil {
		t.Fatalf("the sandbox handed out: %v", err)
	}
	// And nothing is started for it any more.
	e.m.FillPools(ctx)
	before := len(e.eng.Containers())
	mustCreate(t, e.m, CreateRequest{})
	if n := len(e.eng.Containers()); n != before+1 {
		t.Fatalf("a request was served from a pool that is gone")
	}
}

func TestAPoolOfASnapshot(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	src := mustCreate(t, e.m, CreateRequest{Image: "python:3.12"})
	snap, err := e.m.Snapshot(ctx, src.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.m.Kill(ctx, src.ID); err != nil {
		t.Fatal(err)
	}
	pool := mustPool(t, e, PoolRequest{Snapshot: snap.ID, Size: 2})
	if pool.Ready != 2 || pool.Snapshot != snap.ID || pool.Image != "" {
		t.Fatalf("pool: %+v", pool)
	}
	for _, c := range e.eng.Containers() {
		if c.Running && c.Spec.Image != snapshotRef(snap.ID) {
			t.Fatalf("a sandbox of the pool was started from %s", c.Spec.Image)
		}
	}
	before := len(e.eng.Containers())
	sb := mustCreate(t, e.m, CreateRequest{Snapshot: snap.ID})
	if n := len(e.eng.Containers()); n != before {
		t.Fatalf("a request for the snapshot was not served from its pool")
	}
	if sb.Snapshot != snap.ID || sb.Image != "python:3.12" {
		t.Fatalf("handed out as %+v", sb)
	}
	// A request for the snapshot's image is not a request for the snapshot.
	mustCreate(t, e.m, CreateRequest{Image: "python:3.12"})
	if n := len(e.eng.Containers()); n != before+1 {
		t.Fatalf("a request for the image was served from the snapshot's pool")
	}

	// A pool of another snapshot is another pool.
	second, err := e.m.Snapshot(ctx, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, created, err := e.m.SetPool(ctx, PoolRequest{Snapshot: second.ID, Size: 1})
	if err != nil || !created || other.ID == pool.ID {
		t.Fatalf("a pool of a second snapshot: %+v, created %v, %v", other, created, err)
	}
	if err := e.m.DeletePool(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteSnapshot(ctx, second.ID); err != nil {
		t.Fatal(err)
	}

	// The snapshot stays while a pool is kept from it, even an empty one.
	var inUse *InUseError
	if err := e.m.DeleteSnapshot(ctx, snap.ID); !errors.As(err, &inUse) || !strings.Contains(err.Error(), pool.ID) {
		t.Fatalf("deleting the snapshot under its pool: %v", err)
	}
	if err := e.m.DeletePool(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
	// Now only the sandbox handed out holds it.
	if err := e.m.DeleteSnapshot(ctx, snap.ID); !errors.As(err, &inUse) || strings.Contains(err.Error(), "pool") {
		t.Fatalf("deleting the snapshot under a sandbox: %v", err)
	}
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatalf("deleting the snapshot once nothing uses it: %v", err)
	}
}

func TestNoPoolOfASnapshotThatGoesByItself(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	src := mustCreate(t, e.m, CreateRequest{})
	fork, err := e.m.Fork(ctx, src.ID, ForkRequest{Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	var inv *InvalidError
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Snapshot: fork.SnapshotID, Size: 1}); !errors.As(err, &inv) {
		t.Fatalf("a pool of a fork's own snapshot: %v", err)
	}
}

func TestWaitingSandboxesAreNotCountedAgainstTheLimit(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.MaxSandboxes = 2 })
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 3})
	if pool.Ready != 3 {
		t.Fatalf("a pool larger than the limit was not filled: %+v", pool)
	}
	a := mustCreate(t, e.m, CreateRequest{})
	mustCreate(t, e.m, CreateRequest{Image: "python:3.12"})
	var limit *LimitError
	// At the limit a waiting sandbox is not a way around it.
	if _, err := e.m.Create(ctx, CreateRequest{}); !errors.As(err, &limit) {
		t.Fatalf("third sandbox: %v", err)
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 2 {
		t.Fatalf("a refused request took a sandbox from the pool: %d ready", got.Ready)
	}
	// The pool is refilled all the same.
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 3 {
		t.Fatalf("at the limit the pool was not refilled: %d ready", got.Ready)
	}
	if err := e.m.Kill(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, e.m, CreateRequest{})
}

func TestAPoolOnAHostThatLimitsTimeouts(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.MaxTimeout = time.Hour; c.DefaultTimeout = 10 * time.Minute })
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 2})
	if pool.Ready != 2 || pool.LastError != "" {
		t.Fatalf("pool: %+v", pool)
	}
	now := e.clock.Now()
	sb := mustCreate(t, e.m, CreateRequest{})
	if sb.ExpiresAt == nil || !sb.ExpiresAt.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("handed out with %v, want the host's default", sb.ExpiresAt)
	}
	// What is refused of a fresh sandbox is refused of one from the pool.
	var inv *InvalidError
	if _, err := e.m.Create(ctx, CreateRequest{Timeout: dur(2 * time.Hour)}); !errors.As(err, &inv) {
		t.Fatalf("over the limit: %v", err)
	}
	if _, err := e.m.Create(ctx, CreateRequest{Timeout: dur(0)}); !errors.As(err, &inv) {
		t.Fatalf("no timeout: %v", err)
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 1 {
		t.Fatalf("refused requests took from the pool: %d ready", got.Ready)
	}
}

func TestASandboxHandedOutIsSuspendedOnlyIfAsked(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	mustPool(t, e, PoolRequest{Size: 2})
	// They wait for longer than the idle time asked for below.
	e.clock.Advance(10 * time.Minute)
	plain := mustCreate(t, e.m, CreateRequest{})
	if plain.SuspendAfterSeconds != 0 {
		t.Fatalf("suspend_after of a plain request: %d", plain.SuspendAfterSeconds)
	}
	asked := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(2 * time.Minute)})
	if asked.SuspendAfterSeconds != 120 {
		t.Fatalf("suspend_after: %d", asked.SuspendAfterSeconds)
	}
	if n := len(e.eng.Containers()); n != 2 {
		t.Fatalf("not served from the pool: %d containers", n)
	}
	// Its idle time starts when it is handed out, not when it started waiting.
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended early: %v", got)
	}
	e.clock.Advance(2 * time.Minute)
	if got := e.m.Reclaim(ctx); !slices.Equal(got, []string{asked.ID}) {
		t.Fatalf("suspended %v, want %s", got, asked.ID)
	}
}

func TestARequestToBeSuspendedIsNotGivenASandboxThatCannotBe(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	data := "/var/lib/postgresql/data"
	e.eng.SetImage("postgres:17", engine.Image{Volumes: []string{data}, Layers: 14})
	pool := mustPool(t, e, PoolRequest{Image: "postgres:17", Size: 1})
	if pool.Ready != 1 {
		t.Fatalf("pool: %+v", pool)
	}
	// Refused exactly as without a pool: what the image keeps in a volume of
	// its own would be lost.
	var bad *InvalidError
	_, err := e.m.Create(ctx, CreateRequest{Image: "postgres:17", SuspendAfter: dur(time.Minute)})
	if !errors.As(err, &bad) || !strings.Contains(err.Error(), "cannot be suspended") {
		t.Fatalf("asked to be suspended: %v", err)
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 1 || len(e.m.List()) != 0 {
		t.Fatalf("the refused request took from the pool: %d ready, %d listed", got.Ready, len(e.m.List()))
	}
	// A request that does not ask for it is served, and says which files.
	sb := mustCreate(t, e.m, CreateRequest{Image: "postgres:17"})
	if len(e.eng.Containers()) != 1 || len(sb.UnsavedPaths) != 1 || sb.UnsavedPaths[0] != data || sb.SuspendAfterSeconds != 0 {
		t.Fatalf("served as %+v with %d containers", sb, len(e.eng.Containers()))
	}
}

// hooked is an engine that calls back just before a container is started.
type hooked struct {
	*enginetest.Fake
	onStart func()
}

func (h *hooked) Start(ctx context.Context, id string) error {
	if h.onStart != nil {
		h.onStart()
	}
	// As a real engine: a request that was given up is not carried out.
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.Fake.Start(ctx, id)
}

func TestAPoolDeletedWhileASandboxForItStarts(t *testing.T) {
	var eng *hooked
	e := setup(t, 0, func(c *Config) {
		eng = &hooked{Fake: c.Engine.(*enginetest.Fake)}
		c.Engine = eng
	})
	ctx := context.Background()
	pool, _, err := e.m.SetPool(ctx, PoolRequest{Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	eng.onStart = func() {
		once.Do(func() {
			if err := e.m.DeletePool(ctx, pool.ID); err != nil {
				t.Errorf("deleting the pool: %v", err)
			}
		})
	}
	e.m.FillPools(ctx)
	// The sandbox that was on its way is not left for a later pass to find.
	if n := running(e); n != 0 {
		t.Fatalf("%d containers run for a pool that is gone", n)
	}
	e.m.mu.Lock()
	left := len(e.m.boxes)
	e.m.mu.Unlock()
	if left != 0 || len(e.m.ListPools()) != 0 {
		t.Fatalf("%d sandboxes and %d pools are left", left, len(e.m.ListPools()))
	}
}

func TestWaitingSandboxesWithoutTheHostsSharedVolumesAreReplaced(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 2})
	old := waitingIDs(e, pool.ID)

	// The daemon comes back set to mount a volume in every sandbox.
	cfg := e.cfg
	cfg.DefaultVolumes = []Mount{{Name: "models", Path: "/models", ReadOnly: true}}
	m, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.m = m
	sb := mustCreate(t, m, CreateRequest{})
	if slices.Contains(old, sb.ID) || len(sb.Volumes) != 1 {
		t.Fatalf("handed out a sandbox without the shared volume: %+v", sb)
	}
	m.FillPools(ctx)
	now := waitingIDs(e, pool.ID)
	if len(now) != 2 || slices.Contains(now, old[0]) || slices.Contains(now, old[1]) {
		t.Fatalf("waiting after the change: %v, were %v", now, old)
	}
	for _, c := range e.eng.Containers() {
		if c.Running && len(c.Spec.Mounts) != 1 {
			t.Fatalf("a sandbox without the shared volume still runs: %s", c.ID)
		}
	}
	// And one of the new ones is what a request now gets.
	next := mustCreate(t, m, CreateRequest{})
	if next.ID != now[0] || len(next.Volumes) != 1 {
		t.Fatalf("handed out %+v, want %s", next, now[0])
	}
}

func TestPoolsSurviveARestart(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 3})
	gone := mustPool(t, e, PoolRequest{Image: "python:3.12", Size: 2})
	ids := waitingIDs(e, pool.ID)
	containerOf := map[string]string{}
	for _, c := range e.eng.Containers() {
		containerOf[c.Spec.Labels[LabelID]] = c.ID
	}
	// One waiting sandbox dies while the daemon is down.
	e.eng.Stop(containerOf[ids[1]])

	m, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.m = m
	got, err := m.GetPool(pool.ID)
	if err != nil || got.Size != 3 || got.Ready != 2 {
		t.Fatalf("after a restart: %+v, %v", got, err)
	}
	if w := waitingIDs(e, pool.ID); !slices.Equal(w, []string{ids[0], ids[2]}) {
		t.Fatalf("waiting after a restart: %v", w)
	}
	if list := m.List(); len(list) != 0 {
		t.Fatalf("waiting sandboxes are listed after a restart: %+v", list)
	}
	// A sandbox handed out before the first pass is one that survived.
	before := len(e.eng.Containers())
	sb := mustCreate(t, m, CreateRequest{})
	if sb.ID != ids[0] || len(e.eng.Containers()) != before {
		t.Fatalf("after a restart %s was handed out with %d containers, want %s with %d", sb.ID, len(e.eng.Containers()), ids[0], before)
	}
	m.FillPools(ctx)
	if got, _ := m.GetPool(pool.ID); got.Ready != 3 {
		t.Fatalf("refilled to %d", got.Ready)
	}

	// A pool deleted takes its waiting sandboxes with it, also when the
	// daemon stopped in between.
	m.mu.Lock()
	delete(m.pools, gone.ID)
	if err := m.save(); err != nil {
		t.Fatal(err)
	}
	m.mu.Unlock()
	m2, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.m = m2
	if _, err := m2.GetPool(gone.ID); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("the deleted pool after a restart: %v", err)
	}
	m2.FillPools(ctx)
	for _, c := range e.eng.Containers() {
		if c.Running && c.Spec.Image == "python:3.12" {
			t.Fatalf("a sandbox of the deleted pool still runs: %s", c.ID)
		}
	}
	if n := running(e); n != 4 {
		t.Fatalf("%d containers run, want the pool's 3 and the one handed out", n)
	}
}

func TestAPoolWhoseSnapshotIsGoneIsDroppedAtStartup(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	src := mustCreate(t, e.m, CreateRequest{})
	snap, err := e.m.Snapshot(ctx, src.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool, _, err := e.m.SetPool(ctx, PoolRequest{Snapshot: snap.ID, Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	// The snapshot's files go while the daemon is down.
	e.eng.RemovesImagesInUse = true
	if err := e.eng.RemoveImage(ctx, snapshotRef(snap.ID)); err != nil {
		t.Fatal(err)
	}
	m, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetPool(pool.ID); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("the pool of a lost snapshot: %v", err)
	}
}

func TestWaitingSandboxesStartedUnderOtherSettingsAreReplaced(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 2})
	old := waitingIDs(e, pool.ID)

	// The daemon comes back set to run sandboxes under gVisor.
	cfg := e.cfg
	cfg.Isolation = IsolationGVisor
	cfg.Runtime = RuntimeGVisor
	e.eng.Runtimes = []string{"runc", "runsc"}
	m, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.m = m
	// Before the first pass: a request is not given one started without it.
	sb := mustCreate(t, m, CreateRequest{})
	if slices.Contains(old, sb.ID) || sb.Isolation != IsolationGVisor {
		t.Fatalf("handed out a sandbox started under the old isolation: %+v", sb)
	}
	if got, _ := m.GetPool(pool.ID); got.Ready != 0 {
		t.Fatalf("sandboxes of the old isolation count as ready: %d", got.Ready)
	}
	m.FillPools(ctx)
	now := waitingIDs(e, pool.ID)
	if len(now) != 2 || slices.Contains(now, old[0]) || slices.Contains(now, old[1]) {
		t.Fatalf("waiting after the change: %v, were %v", now, old)
	}
	if n := running(e); n != 3 {
		t.Fatalf("%d containers run, want 3", n)
	}
	for _, c := range e.eng.Containers() {
		if c.Running && c.Spec.Runtime != RuntimeGVisor {
			t.Fatalf("a sandbox without gVisor still runs: %s", c.ID)
		}
	}
}

func TestAPoolThatCannotBeFilledSaysWhyAndWaits(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	e.eng.SetFail("Create", errors.New("no space left on device"))
	pool, _, err := e.m.SetPool(ctx, PoolRequest{Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	e.m.FillPools(ctx)
	got, _ := e.m.GetPool(pool.ID)
	if got.Ready != 0 || !strings.Contains(got.LastError, "no space left on device") {
		t.Fatalf("pool: %+v", got)
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers were left behind", n)
	}
	// It is not tried again at once, whatever the engine would say now.
	e.eng.SetFail("Create", nil)
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 0 {
		t.Fatalf("tried again at once: %+v", got)
	}
	e.clock.Advance(29 * time.Second)
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 0 {
		t.Fatalf("tried again after 29 seconds: %+v", got)
	}
	e.clock.Advance(time.Second)
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 3 || got.LastError != "" {
		t.Fatalf("after half a minute: %+v", got)
	}
	// A request is served the ordinary way meanwhile.
	e.eng.SetFail("Create", errors.New("no space left on device"))
	mustCreate(t, e.m, CreateRequest{})
	mustCreate(t, e.m, CreateRequest{})
	mustCreate(t, e.m, CreateRequest{})
	if _, err := e.m.Create(ctx, CreateRequest{}); err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatalf("a request the empty pool cannot serve: %v", err)
	}
	// Asking for the pool again is a reason to try now.
	e.m.FillPools(ctx)
	e.eng.SetFail("Create", nil)
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 2}); err != nil {
		t.Fatal(err)
	}
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 2 {
		t.Fatalf("after asking again: %+v", got)
	}
}

func TestASandboxOnItsWayOutOfAPoolIsNotHandedOut(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 2})
	ids := waitingIDs(e, pool.ID)
	// The pool shrinks, and the engine will not remove the one too many.
	e.eng.SetFail("Remove", errors.New("device busy"))
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 1}); err != nil {
		t.Fatal(err)
	}
	e.m.FillPools(ctx)
	if got := waitingIDs(e, pool.ID); !slices.Equal(got, ids[:1]) {
		t.Fatalf("waiting: %v, want %v", got, ids[:1])
	}
	first := mustCreate(t, e.m, CreateRequest{})
	second := mustCreate(t, e.m, CreateRequest{})
	if first.ID != ids[0] || second.ID == ids[1] {
		t.Fatalf("handed out %s and %s; %s was on its way out", first.ID, second.ID, ids[1])
	}
	// Once the engine lets go of it, it goes, and the pool is filled.
	e.eng.SetFail("Remove", nil)
	e.m.FillPools(ctx)
	for _, c := range e.eng.Containers() {
		if c.Running && c.Spec.Labels[LabelID] == ids[1] {
			t.Fatalf("the sandbox the pool gave up still runs")
		}
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 1 {
		t.Fatalf("ready: %d", got.Ready)
	}
}

func TestAHandOutThatCannotBeRecordedIsNotOne(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 1})
	ids := waitingIDs(e, pool.ID)
	// The state file cannot be replaced: a folder is in its place.
	if err := os.Remove(e.cfg.StatePath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.cfg.StatePath+"/x", 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Create(ctx, CreateRequest{Metadata: map[string]string{"a": "b"}, Timeout: dur(time.Minute)}); err == nil {
		t.Fatal("a hand-out that could not be recorded succeeded")
	}
	if got := e.m.List(); len(got) != 0 {
		t.Fatalf("listed: %+v", got)
	}
	if got := waitingIDs(e, pool.ID); !slices.Equal(got, ids) {
		t.Fatalf("waiting: %v, want %v", got, ids)
	}
	e.m.mu.Lock()
	rec := e.m.boxes[ids[0]]
	left := rec.Metadata != nil || rec.ExpiresAt != nil || rec.Pool != pool.ID
	e.m.mu.Unlock()
	if left {
		t.Fatalf("the waiting sandbox kept what the request gave it")
	}
	// It does not expire on the timeout of the request that failed.
	e.clock.Advance(time.Hour)
	if gone := e.m.Sweep(ctx); len(gone) != 0 {
		t.Fatalf("swept: %v", gone)
	}
}

func TestManyRequestsAtOnceEachGetTheirOwnSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	pool := mustPool(t, e, PoolRequest{Size: 5})
	waiting := waitingIDs(e, pool.ID)
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		got []string
	)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sb, err := e.m.Create(context.Background(), CreateRequest{})
			if err != nil {
				t.Errorf("create: %v", err)
				return
			}
			mu.Lock()
			got = append(got, sb.ID)
			mu.Unlock()
		}()
	}
	wg.Wait()
	slices.Sort(got)
	if n := len(slices.Compact(slices.Clone(got))); n != 20 {
		t.Fatalf("%d different sandboxes for 20 requests", n)
	}
	for _, id := range waiting {
		if !slices.Contains(got, id) {
			t.Errorf("waiting sandbox %s was not handed out", id)
		}
	}
	if n := len(e.eng.Containers()); n != 20 {
		t.Fatalf("%d containers for 20 requests and a pool of 5, want 20", n)
	}
	if list := e.m.List(); len(list) != 20 {
		t.Fatalf("%d sandboxes listed", len(list))
	}
}

func TestTheBackgroundLoopFillsAPoolWhenAskedAndAfterAHandOut(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.Now = time.Now })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.m.Watch(ctx)
	// The loop's pass at its start is over before the pool is made, so that
	// what fills the pool is the loop being told, not that pass.
	time.Sleep(300 * time.Millisecond)
	pool, _, err := e.m.SetPool(ctx, PoolRequest{Size: 2})
	if err != nil {
		t.Fatal(err)
	}
	ready := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if got, _ := e.m.GetPool(pool.ID); got.Ready == want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		got, _ := e.m.GetPool(pool.ID)
		t.Fatalf("the pool has %d ready, want %d", got.Ready, want)
	}
	// Well within the loop's own ten seconds: it was told.
	ready(2)
	mustCreate(t, e.m, CreateRequest{})
	ready(2)
	if n := running(e); n != 3 {
		t.Fatalf("%d containers run, want 3", n)
	}
	// A new size is a reason for a pass too, however it is given.
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 3}); err != nil {
		t.Fatal(err)
	}
	ready(3)
	if _, err := e.m.ResizePool(ctx, pool.ID, 1); err != nil {
		t.Fatal(err)
	}
	ready(1)
	// And so is a waiting sandbox found dead when it was to be handed out.
	dead := waitingIDs(e, pool.ID)[0]
	e.eng.Stop(containerOf(t, e, dead))
	if sb := mustCreate(t, e.m, CreateRequest{}); sb.ID == dead {
		t.Fatal("handed out a dead sandbox")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		now := waitingIDs(e, pool.ID)
		if len(now) == 1 && now[0] != dead && len(e.eng.Containers()) == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting: %v (the dead one was %s), %d containers; want another one waiting and 3 containers", now, dead, len(e.eng.Containers()))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

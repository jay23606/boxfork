package sandbox

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
	"boxfork/internal/guest"
)

// onLog calls fn the first time a line with msg is logged.
type onLog struct {
	msg  string
	once *sync.Once
	fn   func()
}

func (h onLog) Enabled(context.Context, slog.Level) bool { return true }
func (h onLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.once.Do(h.fn)
	}
	return nil
}
func (h onLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h onLog) WithGroup(string) slog.Handler      { return h }

// brokenState puts a folder where the state file is, so that it cannot be
// written, and returns what puts the file's place back.
func brokenState(t *testing.T, e *env) (mend func()) {
	t.Helper()
	if err := os.Remove(e.cfg.StatePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.cfg.StatePath+"/x", 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(e.cfg.StatePath); err != nil {
			t.Fatal(err)
		}
	}
}

func TestASandboxHandedOutWhileItsPoolIsDeletedIsItsOwners(t *testing.T) {
	var (
		e      *env
		poolID string
		handed Sandbox
	)
	// Right after the pool's sandbox is recorded, and before the pass that
	// started it looks at the pool again, a request takes the sandbox and
	// the pool is deleted.
	between := func() {
		sb, err := e.m.Create(context.Background(), CreateRequest{})
		if err != nil {
			t.Errorf("create: %v", err)
			return
		}
		handed = sb
		if err := e.m.DeletePool(context.Background(), poolID); err != nil {
			t.Errorf("deleting the pool: %v", err)
		}
	}
	e = setup(t, 0, func(c *Config) {
		c.Log = slog.New(onLog{"sandbox started for a pool", new(sync.Once), between})
	})
	p, _, err := e.m.SetPool(context.Background(), PoolRequest{Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	poolID = p.ID
	e.m.FillPools(context.Background())
	if handed.ID == "" {
		t.Fatal("the request between was not made")
	}
	if _, err := e.m.Get(handed.ID); err != nil {
		t.Fatalf("the sandbox handed out was removed with its pool: %v", err)
	}
	if _, err := e.m.Run(context.Background(), handed.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); err != nil {
		t.Fatalf("a command in it: %v", err)
	}
	if n := running(e); n != 1 {
		t.Fatalf("%d containers run, want the one handed out", n)
	}
}

func TestAWaitingSandboxWhoseContainerDiedIsNotHandedOut(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 2})
	ids := waitingIDs(e, pool.ID)
	// The oldest, which would be handed out first, is killed behind the
	// daemon's back, and the daemon has not looked since.
	e.eng.Stop(containerOf(t, e, ids[0]))
	sb := mustCreate(t, e.m, CreateRequest{})
	if sb.ID != ids[1] {
		t.Fatalf("handed out %s, want the one that runs (%s); %s is dead", sb.ID, ids[1], ids[0])
	}
	if _, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); err != nil {
		t.Fatalf("a command in the sandbox handed out: %v", err)
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 0 {
		t.Fatalf("the dead one still counts as ready: %d", got.Ready)
	}
	// The dead one goes and the pool is full again.
	e.m.FillPools(ctx)
	now := waitingIDs(e, pool.ID)
	if len(now) != 2 || slices.Contains(now, ids[0]) {
		t.Fatalf("waiting after a pass: %v", now)
	}
	if n := len(e.eng.Containers()); n != 3 {
		t.Fatalf("%d containers, want the one handed out and two waiting", n)
	}

	// With every waiting one dead, a request is started the ordinary way.
	for _, id := range now {
		e.eng.Stop(containerOf(t, e, id))
	}
	fresh := mustCreate(t, e.m, CreateRequest{})
	if slices.Contains(now, fresh.ID) {
		t.Fatalf("handed out a dead sandbox: %s", fresh.ID)
	}
	if _, err := e.m.Run(ctx, fresh.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20); err != nil {
		t.Fatalf("a command in the sandbox started instead: %v", err)
	}
}

func TestAWaitingSandboxTheEngineCannotBeAskedAboutIsNotHandedOut(t *testing.T) {
	e := setup(t, 0, nil)
	pool := mustPool(t, e, PoolRequest{Size: 1})
	ids := waitingIDs(e, pool.ID)
	e.eng.SetFail("Inspect", errors.New("engine is restarting"))
	sb, err := e.m.Create(context.Background(), CreateRequest{})
	e.eng.SetFail("Inspect", nil)
	if err == nil && sb.ID == ids[0] {
		t.Fatalf("handed out a sandbox nobody could vouch for")
	}
	// A request that was given up while the engine was asked takes nothing.
	pool = mustPool(t, e, PoolRequest{Size: 1})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.m.Create(ctx, CreateRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a request that was given up: %v", err)
	}
	e.m.mu.Lock()
	pending, claimed := e.m.pending, 0
	for _, rec := range e.m.boxes {
		if rec.claimed {
			claimed++
		}
	}
	e.m.mu.Unlock()
	if pending != 0 || claimed != 0 {
		t.Fatalf("left behind: %d being made, %d held for a request", pending, claimed)
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 1 {
		t.Fatalf("ready after a request that was given up: %d", got.Ready)
	}
}

func TestAWaitingSandboxPausedBehindTheDaemonsBackIsReplaced(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 1})
	ids := waitingIDs(e, pool.ID)
	if err := e.eng.Pause(ctx, containerOf(t, e, ids[0])); err != nil {
		t.Fatal(err)
	}
	// Before the daemon has looked: a request is not given it.
	if sb := mustCreate(t, e.m, CreateRequest{Image: "ubuntu:24.04"}); sb.ID == ids[0] {
		t.Fatal("handed out a sandbox that is paused")
	} else if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	e.m.Reconcile(ctx)
	e.m.FillPools(ctx)
	now := waitingIDs(e, pool.ID)
	if len(now) != 1 || now[0] == ids[0] {
		t.Fatalf("waiting: %v, was %v", now, ids)
	}
	if n := len(e.eng.Containers()); n != 1 {
		t.Fatalf("%d containers for a pool of 1", n)
	}
	// The same with no request in between: the daemon's own look is enough.
	if err := e.eng.Pause(ctx, containerOf(t, e, now[0])); err != nil {
		t.Fatal(err)
	}
	e.m.Reconcile(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 0 {
		t.Fatalf("a paused sandbox counts as ready: %d", got.Ready)
	}
	e.m.FillPools(ctx)
	after := waitingIDs(e, pool.ID)
	if len(after) != 1 || after[0] == now[0] {
		t.Fatalf("waiting: %v, was %v", after, now)
	}
	if n := len(e.eng.Containers()); n != 1 {
		t.Fatalf("%d containers for a pool of 1, after the second one was paused", n)
	}
}

func TestTheOldestWaitingSandboxGoesFirstAndTheNewestIsGivenUp(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 1})
	first := waitingIDs(e, pool.ID)[0]
	var later []string
	for size := 2; size <= 4; size++ {
		e.clock.Advance(time.Second)
		if _, err := e.m.ResizePool(ctx, pool.ID, size); err != nil {
			t.Fatal(err)
		}
		e.m.FillPools(ctx)
		for _, id := range waitingIDs(e, pool.ID) {
			if id != first && !slices.Contains(later, id) {
				later = append(later, id)
			}
		}
	}
	if len(later) != 3 {
		t.Fatalf("started after the first: %v", later)
	}
	if sb := mustCreate(t, e.m, CreateRequest{}); sb.ID != first {
		t.Fatalf("handed out %s, want the one that waited longest, %s", sb.ID, first)
	}
	// A smaller pool keeps the ones that waited longest.
	if _, err := e.m.ResizePool(ctx, pool.ID, 2); err != nil {
		t.Fatal(err)
	}
	e.m.FillPools(ctx)
	if got := waitingIDs(e, pool.ID); !slices.Equal(got, later[:2]) {
		t.Fatalf("kept %v, want %v", got, later[:2])
	}
	if sb := mustCreate(t, e.m, CreateRequest{}); sb.ID != later[0] {
		t.Fatalf("handed out %s, want %s", sb.ID, later[0])
	}
}

func TestWaitingSandboxesOfAnotherSetupAreReplaced(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"other name servers":                func(c *Config) { c.DNS = []string{"10.0.0.2"} },
		"other name servers of the machine": func(c *Config) { c.HostDNS = []string{"168.63.129.16"} },
		"another build":                     func(c *Config) { c.Version = "0.2.0" },
		"another helper":                    func(c *Config) { c.Helper = func(string) ([]byte, error) { return []byte("helper 2"), nil } },
		"another pids limit":                func(c *Config) { c.PidsLimit = 512 },
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t, 0, func(c *Config) { c.DNS = []string{"10.0.0.1"}; c.Version = "0.1.0" })
			ctx := context.Background()
			pool := mustPool(t, e, PoolRequest{Size: 1})
			old := waitingIDs(e, pool.ID)
			cfg := e.cfg
			change(&cfg)
			m, err := New(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			e.m = m
			if sb := mustCreate(t, m, CreateRequest{}); sb.ID == old[0] {
				t.Fatalf("handed out a sandbox started under the old setup")
			}
			m.FillPools(ctx)
			if now := waitingIDs(e, pool.ID); len(now) != 1 || now[0] == old[0] {
				t.Fatalf("waiting after a pass: %v, was %v", now, old)
			}
			if n := len(e.eng.Containers()); n != 2 {
				t.Fatalf("%d containers, want the one created and one waiting", n)
			}
		})
	}
	// The same setup again: what waits is kept.
	e := setup(t, 0, func(c *Config) { c.DNS = []string{"10.0.0.1"}; c.Version = "0.1.0" })
	pool := mustPool(t, e, PoolRequest{Size: 1})
	old := waitingIDs(e, pool.ID)
	m, err := New(context.Background(), e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if sb := mustCreate(t, m, CreateRequest{}); sb.ID != old[0] {
		t.Fatalf("a restart with nothing changed threw away what waited: got %s, want %s", sb.ID, old[0])
	}
}

func TestTheHostLimitsWhatAllItsPoolsKeepReady(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.MaxPooled = 5; c.MaxSandboxes = 2 })
	ctx := context.Background()
	var limit *LimitError
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 6}); !errors.As(err, &limit) || !strings.Contains(err.Error(), "at most 5") {
		t.Fatalf("one pool over the limit: %v", err)
	}
	a := mustPool(t, e, PoolRequest{Size: 3})
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 3, MemoryMB: 2048}); !errors.As(err, &limit) || !strings.Contains(err.Error(), "the other pools keep 3") {
		t.Fatalf("a second pool over the limit: %v", err)
	}
	if got := e.m.ListPools(); len(got) != 1 {
		t.Fatalf("a refused pool was kept: %+v", got)
	}
	b := mustPool(t, e, PoolRequest{Size: 2, MemoryMB: 2048})
	// A pool's own size is not counted twice when it is changed.
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 3}); err != nil {
		t.Fatalf("the same size again: %v", err)
	}
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 4}); !errors.As(err, &limit) {
		t.Fatalf("growing a pool over the limit: %v", err)
	}
	if _, err := e.m.ResizePool(ctx, a.ID, 4); !errors.As(err, &limit) {
		t.Fatalf("growing a pool by id over the limit: %v", err)
	}
	if got, _ := e.m.GetPool(a.ID); got.Size != 3 {
		t.Fatalf("a refused size was kept: %+v", got)
	}
	e.m.FillPools(ctx)
	if n := running(e); n != 5 {
		t.Fatalf("%d containers wait, want 5", n)
	}
	// Room that a deleted pool gives back can be used.
	if err := e.m.DeletePool(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.ResizePool(ctx, a.ID, 5); err != nil {
		t.Fatalf("growing into the room a deleted pool left: %v", err)
	}

	// A host can keep none.
	none := setup(t, 0, func(c *Config) { c.MaxPooled = -1 })
	if _, _, err := none.m.SetPool(ctx, PoolRequest{Size: 1}); !errors.As(err, &limit) || !strings.Contains(err.Error(), "keeps no sandboxes ready") {
		t.Fatalf("a pool on a host that keeps none: %v", err)
	}
	// And unless told, it keeps 64.
	std := setup(t, 0, nil)
	if _, _, err := std.m.SetPool(ctx, PoolRequest{Size: 65}); !errors.As(err, &limit) {
		t.Fatalf("65 on a host with the default limit: %v", err)
	}
	if _, _, err := std.m.SetPool(ctx, PoolRequest{Size: 64}); err != nil {
		t.Fatalf("64 on a host with the default limit: %v", err)
	}
}

func TestResizingAPoolByItsID(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 2})
	got, err := e.m.ResizePool(ctx, pool.ID, 1)
	if err != nil || got.ID != pool.ID || got.Size != 1 {
		t.Fatalf("resize: %+v, %v", got, err)
	}
	e.m.FillPools(ctx)
	if n := running(e); n != 1 {
		t.Fatalf("%d containers after shrinking to 1", n)
	}
	var inv *InvalidError
	if _, err := e.m.ResizePool(ctx, pool.ID, 0); !errors.As(err, &inv) {
		t.Fatalf("size 0: %v", err)
	}
	// The size survives a restart.
	m, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := m.GetPool(pool.ID); got.Size != 1 {
		t.Fatalf("after a restart: %+v", got)
	}
	if err := e.m.DeletePool(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
	// A pool that is gone is not made again by resizing it.
	if _, err := e.m.ResizePool(ctx, pool.ID, 3); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("resizing a deleted pool: %v", err)
	}
	if got := e.m.ListPools(); len(got) != 0 {
		t.Fatalf("pools: %+v", got)
	}
}

func TestAskingForAPoolAgainForgetsWhatWentWrong(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	e.eng.SetFail("Create", errors.New("no space left on device"))
	pool, _, err := e.m.SetPool(ctx, PoolRequest{Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.LastError == "" {
		t.Fatal("the failure was not recorded")
	}
	e.eng.SetFail("Create", nil)
	again, _, err := e.m.SetPool(ctx, PoolRequest{Size: 2})
	if err != nil || again.LastError != "" {
		t.Fatalf("asked for again: %+v, %v", again, err)
	}
	e.eng.SetFail("Create", errors.New("no space left on device"))
	e.m.FillPools(ctx)
	e.eng.SetFail("Create", nil)
	resized, err := e.m.ResizePool(ctx, pool.ID, 1)
	if err != nil || resized.LastError != "" {
		t.Fatalf("resized: %+v, %v", resized, err)
	}
	e.m.FillPools(ctx)
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 1 {
		t.Fatalf("not tried at once after a resize: %+v", got)
	}
}

func TestDeletingAPoolWaitsForTheSandboxesBeingStartedForIt(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	src := mustCreate(t, e.m, CreateRequest{})
	snap, err := e.m.Snapshot(ctx, src.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.m.Kill(ctx, src.ID); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}, 8), make(chan struct{})
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		entered <- struct{}{}
		<-release
		return nil
	}
	pool, _, err := e.m.SetPool(ctx, PoolRequest{Snapshot: snap.ID, Size: 2})
	if err != nil {
		t.Fatal(err)
	}
	filled := make(chan struct{})
	go func() { e.m.FillPools(ctx); close(filled) }()
	<-entered
	deleted := make(chan error, 1)
	go func() { deleted <- e.m.DeletePool(ctx, pool.ID) }()
	select {
	case err := <-deleted:
		t.Fatalf("the pool's deletion returned while its sandboxes were still being started: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	// The pool is gone for everyone else meanwhile.
	if _, err := e.m.GetPool(pool.ID); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("the pool while it is being deleted: %v", err)
	}
	close(release)
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	// Whoever deleted the pool to delete its snapshot can, at once.
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatalf("deleting the snapshot right after its pool: %v", err)
	}
	<-filled
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers are left", n)
	}

	// A caller that stops waiting is let go; the sandboxes go all the same.
	e.eng.ExecHook = nil
	again, err := e.m.Snapshot(ctx, mustCreate(t, e.m, CreateRequest{Image: "python:3.12"}).ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, sb := range e.m.List() {
		if err := e.m.Kill(ctx, sb.ID); err != nil {
			t.Fatal(err)
		}
	}
	inside, block := make(chan struct{}, 8), make(chan struct{})
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		inside <- struct{}{}
		<-block
		return nil
	}
	second, _, err := e.m.SetPool(ctx, PoolRequest{Snapshot: again.ID, Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	filled = make(chan struct{})
	go func() { e.m.FillPools(ctx); close(filled) }()
	<-inside
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := e.m.DeletePool(short, second.ID); err != nil {
		t.Fatal(err)
	}
	close(block)
	<-filled
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers are left of a pool whose deletion was not waited for", n)
	}

	// A pool of an image, whose start can be a long pull, is not waited for.
	inside, block = make(chan struct{}, 8), make(chan struct{})
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		inside <- struct{}{}
		<-block
		return nil
	}
	third, _, err := e.m.SetPool(ctx, PoolRequest{Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	filled = make(chan struct{})
	go func() { e.m.FillPools(ctx); close(filled) }()
	<-inside
	if err := e.m.DeletePool(ctx, third.ID); err != nil {
		t.Fatal(err)
	}
	close(block)
	<-filled
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers are left of a pool of an image", n)
	}
}

// counting is an engine that counts what is asked of it.
type counting struct {
	*enginetest.Fake
	mu       sync.Mutex
	creates  int
	starting int
	most     int
	hold     time.Duration
	// started is told the image of each container that is started.
	started func(image string)
}

func (c *counting) Create(ctx context.Context, spec engine.CreateSpec) (string, error) {
	c.mu.Lock()
	c.creates++
	c.mu.Unlock()
	return c.Fake.Create(ctx, spec)
}

func (c *counting) Start(ctx context.Context, id string) error {
	c.mu.Lock()
	c.starting++
	c.most = max(c.most, c.starting)
	c.mu.Unlock()
	time.Sleep(c.hold)
	err := c.Fake.Start(ctx, id)
	c.mu.Lock()
	c.starting--
	c.mu.Unlock()
	return err
}

func TestALargePoolDoesNotHoldUpASmallOne(t *testing.T) {
	var eng *counting
	e := setup(t, 0, func(c *Config) {
		eng = &counting{Fake: c.Engine.(*enginetest.Fake), hold: 5 * time.Millisecond}
		c.Engine = eng
	})
	ctx := context.Background()
	large, _, err := e.m.SetPool(ctx, PoolRequest{Size: 30})
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Second)
	small, _, err := e.m.SetPool(ctx, PoolRequest{Size: 2, Image: "python:3.12"})
	if err != nil {
		t.Fatal(err)
	}
	// One pass starts a batch, shared between the pools in turn.
	if more := e.m.fillPass(ctx); !more {
		t.Fatal("the first pass said nothing was left to start")
	}
	l, _ := e.m.GetPool(large.ID)
	s, _ := e.m.GetPool(small.ID)
	if s.Ready != 2 || l.Ready != poolBatch-2 {
		t.Fatalf("after one pass: %d of the small pool and %d of the large one, want 2 and %d", s.Ready, l.Ready, poolBatch-2)
	}
	e.m.FillPools(ctx)
	if l, _ = e.m.GetPool(large.ID); l.Ready != 30 {
		t.Fatalf("the large pool after all passes: %d", l.Ready)
	}
	if eng.most > 4 || eng.most < 2 {
		t.Fatalf("%d sandboxes were started at once, want at most 4", eng.most)
	}
	if e.m.fillPass(ctx) {
		t.Fatal("a pass over full pools said more was left")
	}
}

func TestPassesAtOnceDoNotOverfillAPool(t *testing.T) {
	var eng *hooked
	e := setup(t, 0, func(c *Config) {
		eng = &hooked{Fake: c.Engine.(*enginetest.Fake)}
		c.Engine = eng
	})
	ctx := context.Background()
	pool, _, err := e.m.SetPool(ctx, PoolRequest{Size: 2})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	entered, release := make(chan struct{}, 2), make(chan struct{})
	eng.onStart = func() {
		// The first pass's two are held; a second pass's would not be.
		if calls.Add(1) <= 2 {
			entered <- struct{}{}
			<-release
		}
	}
	first := make(chan struct{})
	go func() { e.m.FillPools(ctx); close(first) }()
	<-entered
	<-entered
	// While those two are on their way, another pass has nothing to start.
	e.m.FillPools(ctx)
	close(release)
	<-first
	if n := len(e.eng.Containers()); n != 2 {
		t.Fatalf("%d containers for a pool of 2", n)
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 2 {
		t.Fatalf("ready: %d", got.Ready)
	}
	e.m.mu.Lock()
	filling := e.m.pools[pool.ID].filling
	e.m.mu.Unlock()
	if filling != 0 {
		t.Fatalf("%d still counted as being started", filling)
	}
}

func TestSandboxesBeingStartedForAPoolAreNotCountedAgainstTheLimit(t *testing.T) {
	var eng *hooked
	e := setup(t, 0, func(c *Config) {
		eng = &hooked{Fake: c.Engine.(*enginetest.Fake)}
		c.Engine = eng
		c.MaxSandboxes = 1
	})
	ctx := context.Background()
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 2}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	entered, release := make(chan struct{}, 2), make(chan struct{})
	eng.onStart = func() {
		if calls.Add(1) <= 2 {
			entered <- struct{}{}
			<-release
		}
	}
	filled := make(chan struct{})
	go func() { e.m.FillPools(ctx); close(filled) }()
	<-entered
	<-entered
	// A sandbox of another kind, which the pool cannot serve.
	if _, err := e.m.Create(ctx, CreateRequest{Image: "python:3.12"}); err != nil {
		t.Fatalf("a sandbox while two are started for a pool, on a host limited to 1: %v", err)
	}
	close(release)
	<-filled
}

func TestAfterOneFailureTheRestOfAPassIsNotTried(t *testing.T) {
	var eng *counting
	e := setup(t, 0, func(c *Config) {
		eng = &counting{Fake: c.Engine.(*enginetest.Fake)}
		c.Engine = eng
	})
	ctx := context.Background()
	e.eng.SetFail("Create", errors.New("no space left on device"))
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 30}); err != nil {
		t.Fatal(err)
	}
	e.m.FillPools(ctx)
	if eng.creates < 1 || eng.creates > poolParallel {
		t.Fatalf("the engine was asked %d times for a pool it cannot fill, want at most %d", eng.creates, poolParallel)
	}
}

func TestADaemonThatStopsHasNotFoundAnythingWrongWithAPool(t *testing.T) {
	var eng *hooked
	e := setup(t, 0, func(c *Config) {
		eng = &hooked{Fake: c.Engine.(*enginetest.Fake)}
		c.Engine = eng
	})
	pool, _, err := e.m.SetPool(context.Background(), PoolRequest{Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	eng.onStart = cancel
	e.m.FillPools(ctx)
	eng.onStart = nil
	got, _ := e.m.GetPool(pool.ID)
	if got.Ready != 0 || got.LastError != "" {
		t.Fatalf("after a pass that was cut off: %+v", got)
	}
	// And it is not made to wait half a minute.
	e.m.FillPools(context.Background())
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 1 {
		t.Fatalf("after the next pass: %+v", got)
	}
}

func TestASandboxBeingRemovedIsNotHandedOut(t *testing.T) {
	e := setup(t, 0, nil)
	pool := mustPool(t, e, PoolRequest{Size: 1})
	ids := waitingIDs(e, pool.ID)
	e.m.mu.Lock()
	e.m.boxes[ids[0]].dying = true
	e.m.mu.Unlock()
	if sb := mustCreate(t, e.m, CreateRequest{}); sb.ID == ids[0] {
		t.Fatal("handed out a sandbox that is being removed")
	}
	if got, _ := e.m.GetPool(pool.ID); got.Ready != 0 {
		t.Fatalf("a sandbox that is being removed counts as ready")
	}
}

func TestAPoolChangeThatCannotBeRecordedIsNotMade(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	pool := mustPool(t, e, PoolRequest{Size: 2})
	ids := waitingIDs(e, pool.ID)
	mend := brokenState(t, e)
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 1, Image: "python:3.12"}); err == nil {
		t.Fatal("a pool that could not be recorded was made")
	}
	if got := e.m.ListPools(); len(got) != 1 || got[0].ID != pool.ID {
		t.Fatalf("pools: %+v", got)
	}
	if _, _, err := e.m.SetPool(ctx, PoolRequest{Size: 1}); err == nil {
		t.Fatal("a size that could not be recorded was taken")
	}
	if _, err := e.m.ResizePool(ctx, pool.ID, 1); err == nil {
		t.Fatal("a size that could not be recorded was taken, by id")
	}
	if got, _ := e.m.GetPool(pool.ID); got.Size != 2 || got.Ready != 2 {
		t.Fatalf("the pool after sizes that could not be recorded: %+v", got)
	}
	if err := e.m.DeletePool(ctx, pool.ID); err == nil {
		t.Fatal("a deletion that could not be recorded was made")
	}
	e.m.FillPools(ctx)
	if got, err := e.m.GetPool(pool.ID); err != nil || got.Ready != 2 {
		t.Fatalf("the pool after a deletion that could not be recorded: %+v, %v", got, err)
	}
	// It still serves, and can be deleted once the file can be written.
	mend()
	if sb := mustCreate(t, e.m, CreateRequest{}); !slices.Contains(ids, sb.ID) {
		t.Fatalf("after all that the pool did not serve a request: got %s, waiting were %v", sb.ID, ids)
	}
	if err := e.m.DeletePool(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
}

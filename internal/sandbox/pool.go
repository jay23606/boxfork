package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Pool is a set of sandboxes kept started and waiting, all alike, so that a
// sandbox asked for in that shape is handed out at once instead of being
// started. Each one handed out is replaced in the background.
type Pool struct {
	ID string `json:"id"`
	// Image or Snapshot is what the pool's sandboxes start from.
	Image    string `json:"image,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	// Size is how many sandboxes the pool keeps waiting.
	Size      int       `json:"size"`
	CPUs      float64   `json:"cpus"`
	MemoryMB  int       `json:"memory_mb"`
	Network   bool      `json:"network"`
	CreatedAt time.Time `json:"created_at"`
	// Ready is how many are waiting at this moment.
	Ready int `json:"ready"`
	// LastError is why the last sandbox for the pool could not be started.
	// It is empty again once one starts, and when the pool is asked for
	// again.
	LastError string `json:"last_error,omitempty"`
}

// poolRecord is a pool plus what only the daemon needs to know.
type poolRecord struct {
	Pool
	// filling counts the pool's sandboxes being started now. One counts
	// until it waits in the pool or is gone again.
	filling int
	// retryAt is when to try again after one could not be started.
	retryAt time.Time
	// dying is set while the pool is being deleted.
	dying bool
}

// PoolRequest describes a pool. A pool is known by what its sandboxes start
// from and by their shape: asking again for one that exists changes its size.
type PoolRequest struct {
	Image    string
	Snapshot string
	Size     int
	CPUs     float64
	MemoryMB int
	// Network is whether the pool's sandboxes can reach the internet; nil
	// means yes.
	Network *bool
}

// ErrPoolNotFound means no pool has that id.
var ErrPoolNotFound = errors.New("pool not found")

const (
	// DefaultMaxPooled is the most sandboxes all pools together keep
	// waiting unless the host says otherwise.
	DefaultMaxPooled = 64
	// poolParallel is how many sandboxes are started for pools at once,
	// and poolBatch how many in one pass: between passes what nothing
	// keeps any more is removed, and a pool made meanwhile gets its turn.
	poolParallel = 4
	poolBatch    = 8
	// poolRetry is how long a pool waits after a sandbox for it could not
	// be started.
	poolRetry = 30 * time.Second
)

// source is what a pool's sandboxes start from, in one word.
func (p *Pool) source() string {
	if p.Snapshot != "" {
		return p.Snapshot
	}
	return p.Image
}

// setupOf is a mark of everything about this daemon that shapes a sandbox
// besides what a request says: its build, its helper, the isolation, the
// name servers of the flag and of the machine, the volumes every sandbox
// mounts. A sandbox that waits in a pool carries the mark it was started
// under, and is only handed out while the mark is still the daemon's. So a
// restart after a change to the machine's resolver files replaces what
// waits, which still holds the servers of before.
func (m *Manager) setupOf() string {
	h := sha256.New()
	mounts, _ := checkMounts(m.withDefaults(nil))
	fmt.Fprintf(h, "%q %q %q %q %q %v %d ", m.cfg.Version, m.cfg.Isolation, m.cfg.Runtime, m.cfg.DNS, m.cfg.HostDNS, mounts, m.cfg.PidsLimit)
	for _, arch := range []string{"amd64", "arm64"} {
		if b, err := m.cfg.Helper(arch); err == nil {
			h.Write(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// sizeAllowed checks a size for a pool against what the host keeps ready in
// all. except is the pool the size is for, if it exists. The caller holds
// m.mu.
func (m *Manager) sizeAllowed(size int, except *poolRecord) error {
	if size < 1 {
		return invalid("size must be at least 1; to stop keeping sandboxes ready, delete the pool")
	}
	max := m.cfg.MaxPooled
	if max < 0 {
		return &LimitError{"this host keeps no sandboxes ready (it was started with --max-pooled 0)"}
	}
	others := 0
	for _, pool := range m.pools {
		if pool != except && !pool.dying {
			others += pool.Size
		}
	}
	switch {
	case size > max:
		return &LimitError{fmt.Sprintf("this host keeps at most %d sandboxes ready", max)}
	case others+size > max:
		return &LimitError{fmt.Sprintf("this host keeps at most %d sandboxes ready in all its pools, and the other pools keep %d", max, others)}
	}
	return nil
}

// SetPool makes a pool, or changes the size of the one that already exists
// for the same start and shape. It returns at once; the sandboxes are started
// in the background.
func (m *Manager) SetPool(ctx context.Context, req PoolRequest) (pool Pool, created bool, err error) {
	if req.CPUs < 0 || req.MemoryMB < 0 {
		return Pool{}, false, invalid("cpus and memory_mb cannot be negative")
	}
	if req.Image != "" && req.Snapshot != "" {
		return Pool{}, false, invalid("give an image or a snapshot to start from, not both")
	}
	if req.Image != "" && (!imageRef.MatchString(req.Image) || strings.Contains(req.Image, "..")) {
		return Pool{}, false, invalid("%q is not an image reference", req.Image)
	}
	if isSnapshotImage(req.Image) {
		return Pool{}, false, invalid("%q holds a snapshot's files; start from it with the snapshot option", req.Image)
	}
	p := Pool{
		Image:    req.Image,
		Snapshot: req.Snapshot,
		Size:     req.Size,
		CPUs:     req.CPUs,
		MemoryMB: req.MemoryMB,
		Network:  req.Network == nil || *req.Network,
	}
	if p.Image == "" && p.Snapshot == "" {
		p.Image = m.cfg.DefaultImage
	}
	if err := m.limitsHeld(req.CPUs, req.MemoryMB); err != nil {
		return Pool{}, false, err
	}
	if m.cfg.NoLimits == "" {
		if p.CPUs == 0 {
			p.CPUs = m.cfg.DefaultCPUs
		}
		if p.MemoryMB == 0 {
			p.MemoryMB = m.cfg.DefaultMemoryMB
		}
	}

	m.mu.Lock()
	if p.Snapshot != "" {
		snap, ok := m.snaps[p.Snapshot]
		if !ok || snap.dying {
			m.mu.Unlock()
			return Pool{}, false, ErrSnapshotNotFound
		}
		if snap.Temporary {
			// It goes when its last sandbox does; a pool would keep it for
			// good, or lose it from under itself.
			m.mu.Unlock()
			return Pool{}, false, invalid("%s is a snapshot a fork or a suspension made for itself; take a snapshot of your own to keep sandboxes ready from", p.Snapshot)
		}
	}
	rec := m.poolLike(&p)
	if err := m.sizeAllowed(p.Size, rec); err != nil {
		m.mu.Unlock()
		return Pool{}, false, err
	}
	if rec != nil {
		out, err := m.resize(rec, p.Size)
		m.mu.Unlock()
		if err != nil {
			return Pool{}, false, err
		}
		m.cfg.Log.Info("pool resized", "id", out.ID, "size", out.Size)
		m.kickPools()
		return out, false, nil
	}
	p.ID = randID("pool_")
	p.CreatedAt = m.cfg.Now().UTC()
	rec = &poolRecord{Pool: p}
	m.pools[p.ID] = rec
	if err := m.save(); err != nil {
		delete(m.pools, p.ID)
		m.mu.Unlock()
		return Pool{}, false, fmt.Errorf("recording the pool: %w", err)
	}
	out := m.poolView(rec)
	m.mu.Unlock()
	m.cfg.Log.Info("pool created", "id", out.ID, "from", out.source(), "size", out.Size)
	m.kickPools()
	return out, true, nil
}

// ResizePool changes how many sandboxes a pool keeps ready.
func (m *Manager) ResizePool(ctx context.Context, id string, size int) (Pool, error) {
	m.mu.Lock()
	rec, ok := m.pools[id]
	if !ok || rec.dying {
		m.mu.Unlock()
		return Pool{}, ErrPoolNotFound
	}
	if err := m.sizeAllowed(size, rec); err != nil {
		m.mu.Unlock()
		return Pool{}, err
	}
	out, err := m.resize(rec, size)
	m.mu.Unlock()
	if err != nil {
		return Pool{}, err
	}
	m.cfg.Log.Info("pool resized", "id", out.ID, "size", out.Size)
	m.kickPools()
	return out, nil
}

// resize gives a pool a size that was checked. The caller holds m.mu.
func (m *Manager) resize(rec *poolRecord, size int) (Pool, error) {
	was := rec.Size
	rec.Size = size
	if err := m.save(); err != nil {
		rec.Size = was
		return Pool{}, fmt.Errorf("recording the pool: %w", err)
	}
	// Asked for again is a new start: what went wrong before is tried
	// again now, and is no longer what the pool says of itself.
	rec.retryAt, rec.LastError = time.Time{}, ""
	return m.poolView(rec), nil
}

// poolLike returns the pool that keeps the same sandboxes as p, if there is
// one. The caller holds m.mu.
func (m *Manager) poolLike(p *Pool) *poolRecord {
	for _, rec := range m.pools {
		if !rec.dying && rec.Image == p.Image && rec.Snapshot == p.Snapshot && rec.CPUs == p.CPUs && rec.MemoryMB == p.MemoryMB && rec.Network == p.Network {
			return rec
		}
	}
	return nil
}

// poolView is a pool as it is told to a caller. The caller holds m.mu.
func (m *Manager) poolView(rec *poolRecord) Pool {
	out := rec.Pool
	out.Ready = len(m.waiting(rec.ID))
	return out
}

// waiting returns the sandboxes of a pool that can be handed out now, the
// one that has waited longest first. The caller holds m.mu.
func (m *Manager) waiting(poolID string) []*record {
	var out []*record
	for _, rec := range m.boxes {
		if rec.Pool == poolID && !rec.dying && !rec.draining && !rec.claimed && rec.State == StateRunning && rec.Setup == m.setup {
			out = append(out, rec)
		}
	}
	sortOldestFirst(out)
	return out
}

func sortOldestFirst(recs []*record) {
	sort.Slice(recs, func(i, j int) bool {
		if !recs[i].CreatedAt.Equal(recs[j].CreatedAt) {
			return recs[i].CreatedAt.Before(recs[j].CreatedAt)
		}
		return recs[i].ID < recs[j].ID
	})
}

// GetPool returns one pool.
func (m *Manager) GetPool(id string) (Pool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.pools[id]
	if !ok || rec.dying {
		return Pool{}, ErrPoolNotFound
	}
	return m.poolView(rec), nil
}

// sortedPools returns the pools, oldest first. The caller holds m.mu.
func (m *Manager) sortedPools() []*poolRecord {
	out := make([]*poolRecord, 0, len(m.pools))
	for _, rec := range m.pools {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ListPools returns every pool, oldest first.
func (m *Manager) ListPools() []Pool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Pool, 0, len(m.pools))
	for _, rec := range m.sortedPools() {
		if !rec.dying {
			out = append(out, m.poolView(rec))
		}
	}
	return out
}

// DeletePool deletes a pool and the sandboxes waiting in it, those still
// being started for it included. Sandboxes that were handed out from it are
// their owners' and stay.
func (m *Manager) DeletePool(ctx context.Context, id string) error {
	m.mu.Lock()
	rec, ok := m.pools[id]
	if !ok || rec.dying {
		m.mu.Unlock()
		return ErrPoolNotFound
	}
	rec.dying = true
	delete(m.pools, id)
	if err := m.save(); err != nil {
		rec.dying = false
		m.pools[id] = rec
		m.mu.Unlock()
		return fmt.Errorf("recording the pool's deletion: %w", err)
	}
	m.mu.Unlock()
	m.cfg.Log.Info("pool deleted", "id", id)
	// Its sandboxes belong to no pool now, and the next pass removes
	// whichever of them this one cannot.
	m.drainPools(ctx)
	// One that is still being started is removed as soon as it has. Until
	// then it holds the pool's snapshot, and whoever deleted the pool to
	// delete the snapshot would be told of sandboxes nobody can see: for a
	// pool of a snapshot that is waited for. A start from a snapshot pulls
	// nothing and is short; one from an image can be a long pull, and is
	// not waited for.
	if rec.Snapshot == "" {
		return nil
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		m.mu.Lock()
		n := rec.filling
		m.mu.Unlock()
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// take picks a sandbox that is waiting in a pool for exactly what was asked,
// or nil. want is the sandbox as a fresh start would make it. The caller
// holds m.mu.
func (m *Manager) take(req *CreateRequest, want *record) *record {
	if req.GPU != nil || len(req.Env) > 0 || len(req.Volumes) > 0 || req.volumesFinal || req.fork != "" || req.pool != "" {
		return nil
	}
	p := Pool{Image: want.Image, Snapshot: req.Snapshot, CPUs: want.CPUs, MemoryMB: want.MemoryMB, Network: want.Network}
	if p.Snapshot != "" {
		p.Image = ""
	}
	pool := m.poolLike(&p)
	if pool == nil {
		return nil
	}
	for _, rec := range m.waiting(pool.ID) {
		if want.suspendAsked && len(rec.UnsavedPaths) > 0 {
			// A fresh start says why it cannot be suspended.
			return nil
		}
		return rec
	}
	return nil
}

// fromPool hands out a sandbox that waits in a pool for exactly this
// request, if one does and its container still runs. It returns false when
// the request has to be started the ordinary way. The caller holds m.mu and
// has checked the limit on sandboxes; m.mu is let go of while the engine is
// asked, and is held again on return.
func (m *Manager) fromPool(ctx context.Context, req *CreateRequest, want *record, timeout time.Duration) (Sandbox, bool, error) {
	for {
		rec := m.take(req, want)
		if rec == nil {
			return Sandbox{}, false, nil
		}
		// Whether its container still runs is the engine's to say: one that
		// was killed or ran out of memory since it was started is not known
		// here until the next look at all of them. Meanwhile it is this
		// request's, and counts as a sandbox being made.
		rec.claimed = true
		m.pending++
		containerID := rec.ContainerID
		m.mu.Unlock()
		c, err := m.cfg.Engine.Inspect(ctx, containerID)
		m.mu.Lock()
		m.pending--
		rec.claimed = false
		if cerr := ctx.Err(); cerr != nil {
			return Sandbox{}, false, cerr
		}
		if cur, ok := m.boxes[rec.ID]; !ok || cur != rec {
			continue
		}
		if err != nil || !c.Running || c.Paused || rec.State != StateRunning {
			m.cfg.Log.Warn("a sandbox waiting in a pool no longer runs; it is removed", "id", rec.ID, "pool", rec.Pool)
			rec.draining = true
			m.kickPools()
			continue
		}
		from := rec.Pool
		out, err := m.handOut(rec, want, req.Metadata, timeout)
		if err != nil {
			return Sandbox{}, false, err
		}
		m.kickPools()
		m.cfg.Log.Info("sandbox created", "id", out.ID, "image", out.Image, "gpus", 0, "isolation", out.Isolation, "pool", from)
		return out, true, nil
	}
}

// kickPools asks for a pass over the pools soon.
func (m *Manager) kickPools() {
	select {
	case m.poolKick <- struct{}{}:
	default:
	}
}

// drainPools removes the waiting sandboxes that nothing keeps any more:
// those of a pool that is gone, those started under other settings than the
// daemon has now, those that no longer run, and those a pool has beyond its
// size.
func (m *Manager) drainPools(ctx context.Context) {
	m.mu.Lock()
	var extra []string
	count := map[string]int{}
	all := make([]*record, 0, len(m.boxes))
	for _, rec := range m.boxes {
		all = append(all, rec)
	}
	sortOldestFirst(all)
	for _, rec := range all {
		// One that a request is looking at is that request's to decide.
		if rec.Pool == "" || rec.dying || rec.claimed {
			continue
		}
		pool, ok := m.pools[rec.Pool]
		switch {
		case rec.draining, !ok || pool.dying, rec.Setup != m.setup, rec.State != StateRunning:
			rec.draining = true
		default:
			count[rec.Pool]++
			rec.draining = count[rec.Pool] > pool.Size
		}
		// Decided here, under the lock a sandbox is handed out under: one
		// that is on its way out is not given to anyone.
		if rec.draining {
			extra = append(extra, rec.ID)
		}
	}
	m.mu.Unlock()
	for _, id := range extra {
		if _, err := m.remove(ctx, id, false); err != nil && !errors.Is(err, ErrNotFound) {
			m.cfg.Log.Error("could not remove a sandbox a pool no longer keeps; will retry", "id", id, "error", err)
		}
	}
}

// FillPools removes the waiting sandboxes nothing keeps any more and starts
// the ones that are missing, pass after pass until none is. It returns when
// those have started or failed.
func (m *Manager) FillPools(ctx context.Context) {
	for m.fillPass(ctx) && ctx.Err() == nil {
	}
}

type poolJob struct {
	pool *poolRecord
	req  CreateRequest
}

// fillPass makes one pass over the pools and reports whether sandboxes are
// still missing that a further pass would start.
func (m *Manager) fillPass(ctx context.Context) (more bool) {
	m.drainPools(ctx)
	now := m.cfg.Now()
	m.mu.Lock()
	var missing [][]poolJob
	for _, pool := range m.sortedPools() {
		if pool.dying || now.Before(pool.retryAt) {
			continue
		}
		need := pool.Size - len(m.waiting(pool.ID)) - pool.filling
		var jobs []poolJob
		for ; need > 0; need-- {
			// No timeout is given: one that waits in a pool has none.
			network, never := pool.Network, time.Duration(0)
			jobs = append(jobs, poolJob{pool, CreateRequest{
				Image: pool.Image, Snapshot: pool.Snapshot, CPUs: pool.CPUs, MemoryMB: pool.MemoryMB,
				Network: &network, SuspendAfter: &never, pool: pool.ID,
			}})
		}
		if len(jobs) > 0 {
			missing = append(missing, jobs)
		}
	}
	// One for each pool in turn, so that a large pool does not hold up a
	// small one, and no more than a batch.
	var jobs []poolJob
	for progress := true; progress && len(jobs) < poolBatch; {
		progress = false
		for i := range missing {
			if len(missing[i]) > 0 && len(jobs) < poolBatch {
				jobs = append(jobs, missing[i][0])
				missing[i] = missing[i][1:]
				progress = true
			}
		}
	}
	for _, left := range missing {
		more = more || len(left) > 0
	}
	for _, j := range jobs {
		j.pool.filling++
	}
	m.mu.Unlock()
	if len(jobs) == 0 {
		return false
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, poolParallel)
	for _, j := range jobs {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			m.fillOne(ctx, j.pool, j.req)
		}()
	}
	wg.Wait()
	return more
}

// fillOne starts one sandbox for a pool and records how that went.
func (m *Manager) fillOne(ctx context.Context, pool *poolRecord, req CreateRequest) {
	// Counted as being started until it waits in the pool or is gone again.
	defer func() {
		m.mu.Lock()
		pool.filling--
		m.mu.Unlock()
	}()
	m.mu.Lock()
	// After one failure the rest of the pass is not tried: the next one
	// would fail the same way, and the engine has other things to do.
	skip := m.pools[pool.ID] != pool || pool.dying || m.cfg.Now().Before(pool.retryAt)
	m.mu.Unlock()
	if skip {
		return
	}
	sb, err := m.Create(ctx, req)
	m.mu.Lock()
	drop := ""
	switch {
	case err != nil:
		// A daemon that is stopping has not found anything wrong.
		if ctx.Err() == nil {
			said := pool.LastError
			pool.LastError = err.Error()
			pool.retryAt = m.cfg.Now().Add(poolRetry)
			if said != pool.LastError {
				m.cfg.Log.Error("could not start a sandbox for a pool; it is tried again every half minute", "pool", pool.ID, "from", pool.source(), "error", err)
			}
		}
	case m.pools[pool.ID] != pool || pool.dying:
		// The pool went while its sandbox was starting. Only if it still
		// waits: it was up for a moment while the pool was there, and a
		// request may have been given it.
		if rec, ok := m.boxes[sb.ID]; ok && rec.Pool == pool.ID && !rec.claimed {
			rec.draining = true
			drop = sb.ID
		}
	default:
		pool.LastError = ""
	}
	m.mu.Unlock()
	if drop != "" {
		if _, err := m.remove(ctx, drop, false); err != nil && !errors.Is(err, ErrNotFound) {
			m.cfg.Log.Error("could not remove a sandbox started for a pool that is gone; will retry", "id", drop, "error", err)
		}
	}
}

// poolOn returns the id of a pool that keeps sandboxes ready from a
// snapshot, or "". The caller holds m.mu.
func (m *Manager) poolOn(snapshot string) string {
	for _, pool := range m.pools {
		if !pool.dying && pool.Snapshot == snapshot {
			return pool.ID
		}
	}
	return ""
}

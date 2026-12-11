package sandbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/gpu"
)

// A reset puts a sandbox back to the files of a snapshot and keeps its id:
// an episode of reinforcement learning starts from the same state each
// time. The sandbox gets a new container made from the snapshot, as a
// create from it would make one, or one that waits in a pool of the
// snapshot. Only when that container runs does the sandbox move into it;
// then the old container is removed. A reset that fails leaves the sandbox
// as it was.
//
// The sandbox keeps what it is: its id, its timeout, its CPUs, memory and
// network setting, its metadata, its volumes and its GPUs. It loses what
// lived in the old container: the files outside its volumes, its processes,
// and its connection for commands. What was under way there fails with
// ErrReset.

// ErrReset means a command or a file operation was under way in a sandbox
// when a reset gave the sandbox a new container. It was stopped with the old
// container.
var ErrReset = errors.New("the sandbox was reset while this ran, and it was stopped; run it again if it is still wanted")

// ResetRequest describes a reset.
type ResetRequest struct {
	// Snapshot is the snapshot whose files the sandbox gets. It can be a
	// snapshot of any sandbox.
	Snapshot string
	// Env is environment variables for the new container, on top of those
	// the snapshot holds.
	Env map[string]string
}

// checkEnv refuses environment variables a sandbox cannot be given.
func checkEnv(env map[string]string) error {
	for k := range env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return invalid("invalid environment variable name %q", k)
		}
		if k == gpuEnv {
			return invalid("%s is set by boxfork; ask for GPUs with the gpu option", k)
		}
	}
	return nil
}

// Reset gives a sandbox the files of a snapshot, in a new container, under
// the same id. It waits for a pause, a snapshot or a wake under way. A
// command that arrives meanwhile waits for the reset and runs in the new
// container.
func (m *Manager) Reset(ctx context.Context, id string, req ResetRequest) (Sandbox, error) {
	if req.Snapshot == "" {
		return Sandbox{}, invalid("snapshot is required: the id of the snapshot whose files the sandbox gets")
	}
	if err := checkEnv(req.Env); err != nil {
		return Sandbox{}, err
	}
	if no, ok := m.cfg.Engine.(engine.NoReset); ok {
		if why := no.NoReset(); why != "" {
			return Sandbox{}, &UnsupportedError{why}
		}
	}
	m.mu.Lock()
	rec, ok := m.boxes[id]
	if !ok || rec.hidden() {
		m.mu.Unlock()
		return Sandbox{}, ErrNotFound
	}
	m.mu.Unlock()

	// One such change at a time per sandbox: a pause, a snapshot, a
	// suspension, a wake or another reset is over before this starts.
	rec.opMu.Lock()
	defer rec.opMu.Unlock()
	if err := ctx.Err(); err != nil {
		return Sandbox{}, err
	}
	// Not tied to the request: a caller that hangs up half-way must not
	// leave a container that nothing knows of.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()

	m.mu.Lock()
	if cur, ok := m.boxes[id]; !ok || cur != rec || rec.hidden() {
		m.mu.Unlock()
		return Sandbox{}, ErrNotFound
	}
	if rec.State == StatePaused {
		m.mu.Unlock()
		return Sandbox{}, ErrPaused
	}
	suspended := rec.State == StateSuspended
	if suspended && m.hasOrphan(rec.ID) {
		// Its GPUs are held until that container is gone.
		m.mu.Unlock()
		return Sandbox{}, fmt.Errorf("sandbox %s cannot be reset yet: its earlier container is still being removed; try again in a moment", rec.ID)
	}
	snap, err := m.refSnapshot(req.Snapshot)
	if err != nil {
		m.mu.Unlock()
		return Sandbox{}, err
	}
	// From here a command waits, and a kill leaves the GPUs to this.
	rec.resetDone = make(chan struct{})
	m.resetting[rec.ID] = true
	b := bootSpec{
		source: snapshotRef(snap.ID), saved: true, env: req.Env,
		name: "boxfork-" + rec.ID + "-" + randID("")[:6],
	}
	if suspended {
		b.want = rec.Want
	} else {
		b.held = slices.Clone(rec.GPUs)
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		close(rec.resetDone)
		rec.resetDone = nil
		delete(m.resetting, rec.ID)
		// Killed meanwhile: the kill left the GPUs alone, as a container of
		// this reset could have run on them.
		cur, ok := m.boxes[id]
		release := (!ok || cur != rec) && !m.hasOrphan(rec.ID)
		m.mu.Unlock()
		if release && m.cfg.GPUs != nil {
			m.cfg.GPUs.Release(rec.ID)
		}
	}()

	l, pooled, err := m.resetFromPool(ctx, rec, snap.ID, req.Env)
	if err == nil && !pooled {
		l, err = m.boot(ctx, rec, b)
	}
	if err != nil {
		m.unrefSnapshot(snap.ID)
		var noGPU *gpu.ErrUnavailable
		switch {
		case errors.Is(err, errFilesGone):
			m.forgetLostSnapshot(snap.ID)
			return Sandbox{}, fmt.Errorf("%w: the files of %s are no longer on this machine", ErrSnapshotNotFound, snap.ID)
		case errors.As(err, &noGPU) && suspended:
			return Sandbox{}, &gpu.ErrUnavailable{Reason: fmt.Sprintf("sandbox %s was suspended and gets its GPU again only when one is free; it stays suspended, with its files (%s)", rec.ID, noGPU.Reason)}
		case errors.As(err, &noGPU):
			return Sandbox{}, &gpu.ErrUnavailable{Reason: fmt.Sprintf("sandbox %s cannot be reset: its new container cannot have its GPUs (%s). It stays as it was, in its container, on its GPUs", rec.ID, noGPU.Reason)}
		case errors.Is(err, ErrVolumeNotFound):
			return Sandbox{}, &StuckError{fmt.Sprintf("sandbox %s cannot be reset, because a volume it mounts is gone (%v). It stays as it was. Make a volume of that name again, which will be empty, or kill the sandbox", rec.ID, err)}
		}
		return Sandbox{}, fmt.Errorf("resetting sandbox %s; it stays as it was: %w", rec.ID, err)
	}
	return m.moveInto(ctx, rec, snap, l, suspended)
}

// moveInto moves a sandbox into the container a reset made for it, records
// that, cuts what was under way in the old container and removes it. The
// caller holds rec.opMu and a hold on snap, which becomes the sandbox's.
func (m *Manager) moveInto(ctx context.Context, rec *record, snap *snapRecord, l launch, suspended bool) (Sandbox, error) {
	m.mu.Lock()
	if cur, ok := m.boxes[rec.ID]; !ok || cur != rec || rec.dying {
		// Killed while the new container started.
		m.mu.Unlock()
		m.removeOrKeep(ctx, rec.ID, l.containerID)
		m.unrefSnapshot(snap.ID)
		return Sandbox{}, ErrNotFound
	}
	was := rec.Sandbox
	wasContainer, wasDisk, wasLayers := rec.ContainerID, rec.Disk, rec.Layers
	rec.ContainerID, rec.GPUs, rec.GPUVerified, rec.WorkDir = l.containerID, l.gpus, l.verified, l.workDir
	rec.Layers, rec.UnsavedPaths = l.layers, l.unsaved
	rec.Image, rec.Snapshot, rec.Disk = snap.Image, snap.ID, ""
	rec.State = StateRunning
	rec.lastUsed = m.cfg.Now()
	if wasContainer != "" {
		// Known as waste from the moment the record no longer has it. The
		// state file does not keep orphans: a daemon that stops before it is
		// gone finds it at the next start as a container no record has.
		m.orphans[wasContainer] = rec.ID
	}
	if err := m.save(); err != nil {
		rec.Sandbox = was
		rec.ContainerID, rec.Disk, rec.Layers = wasContainer, wasDisk, wasLayers
		delete(m.orphans, wasContainer)
		m.mu.Unlock()
		if suspended {
			m.discard(ctx, rec.ID, l.containerID)
		} else {
			m.removeOrKeep(ctx, rec.ID, l.containerID)
		}
		m.unrefSnapshot(snap.ID)
		return Sandbox{}, fmt.Errorf("recording the reset of sandbox %s; it stays as it was: %w", rec.ID, err)
	}
	cut := rec.cutLocked()
	m.dropConn(rec)
	out := rec.Sandbox
	m.mu.Unlock()

	for _, s := range cut {
		s.Close()
	}
	if was.Snapshot != "" {
		m.unrefSnapshot(was.Snapshot)
	}
	if wasDisk != "" {
		m.unrefSnapshot(wasDisk)
	}
	// Removed before the client is answered: nothing of the old container
	// runs on in the sandbox's volumes or GPUs once the reset is over.
	if wasContainer != "" {
		if err := m.cfg.Engine.Remove(ctx, wasContainer); err == nil {
			m.orphanGone(wasContainer)
		} else if serr := m.stopReplaced(ctx, wasContainer); serr != nil {
			m.cfg.Log.Error("could not remove or stop the container a reset replaced; will retry", "id", rec.ID, "container", wasContainer, "error", err, "stop", serr)
			return Sandbox{}, fmt.Errorf("sandbox %s is reset to snapshot %s and runs in a new container, but its old container could not be removed (%v) or stopped (%v). Processes of the old container may still run on the sandbox's volumes and GPUs until the daemon removes it", rec.ID, snap.ID, err, serr)
		} else {
			m.cfg.Log.Warn("could not remove the container a reset replaced; its processes are stopped, and it is removed later", "id", rec.ID, "container", wasContainer, "error", err)
		}
	}
	m.cfg.Log.Info("sandbox reset", "id", rec.ID, "snapshot", snap.ID, "gpus", len(l.gpus))
	return out, nil
}

// stopReplaced stops every process of a container that a reset replaced and
// that the engine did not remove. It returns an error when it cannot say
// that no process of the container runs.
func (m *Manager) stopReplaced(ctx context.Context, containerID string) error {
	if k, ok := m.cfg.Engine.(engine.Killer); ok {
		if err := k.Kill(ctx, containerID); err != nil {
			// The engine may have stopped it before the removal failed.
			m.cfg.Log.Debug("could not kill a container", "container", containerID, "error", err)
		}
	}
	// The engine says when the processes have stopped, not the kill.
	wait, cancel := context.WithTimeout(ctx, m.stopWait)
	defer cancel()
	for {
		c, err := m.cfg.Engine.Inspect(wait, containerID)
		switch {
		case errors.Is(err, engine.ErrNotFound):
			return nil
		case err == nil && !c.Running:
			return nil
		case err == nil:
			err = errors.New("it still runs")
		}
		select {
		case <-wait.Done():
			return err
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// resetFromPool takes, for a reset, a sandbox that waits in a pool of the
// snapshot in the sandbox's shape, and returns its container. It reports
// false when no such sandbox waits. Only the container is taken: the
// sandbox's settings stay the sandbox's.
func (m *Manager) resetFromPool(ctx context.Context, rec *record, snapID string, env map[string]string) (launch, bool, error) {
	m.mu.Lock()
	// The container of a pool has no environment variables and no GPU of
	// its own.
	if len(env) > 0 || rec.wantsGPUs() > 0 {
		m.mu.Unlock()
		return launch{}, false, nil
	}
	shape := Pool{Snapshot: snapID, CPUs: rec.CPUs, MemoryMB: rec.MemoryMB, Network: rec.Network}
	volumes := slices.Clone(rec.Volumes)
	for {
		pool := m.poolLike(&shape)
		if pool == nil {
			m.mu.Unlock()
			return launch{}, false, nil
		}
		var w *record
		for _, c := range m.waiting(pool.ID) {
			// The volumes are part of the container.
			if slices.Equal(c.Volumes, volumes) {
				w = c
				break
			}
		}
		if w == nil {
			m.mu.Unlock()
			return launch{}, false, nil
		}
		// Whether its container still runs is the engine's to say; see
		// fromPool.
		w.claimed = true
		containerID := w.ContainerID
		m.mu.Unlock()
		c, err := m.cfg.Engine.Inspect(ctx, containerID)
		m.mu.Lock()
		w.claimed = false
		if cerr := ctx.Err(); cerr != nil {
			m.mu.Unlock()
			return launch{}, false, cerr
		}
		if cur, ok := m.boxes[w.ID]; !ok || cur != w {
			continue
		}
		if err != nil || !c.Running || c.Paused || w.State != StateRunning {
			m.cfg.Log.Warn("a sandbox waiting in a pool no longer runs; it is removed", "id", w.ID, "pool", w.Pool)
			w.draining = true
			m.kickPools()
			continue
		}
		// The waiting sandbox is no more; its container is the reset's. The
		// next save records both: until then the state file still has it
		// waiting, in its container.
		delete(m.boxes, w.ID)
		m.dropConn(w)
		m.mu.Unlock()
		m.unrefSnapshot(snapID)
		m.kickPools()
		m.cfg.Log.Debug("a reset takes a sandbox that waited in a pool", "id", rec.ID, "pool", w.Pool, "container", containerID)
		return launch{containerID: containerID, unsaved: slices.Clone(w.UnsavedPaths), layers: w.Layers}, true, nil
	}
}

// leaseErr is the answer for a lease whose process the engine would not
// start. A reset may have taken its container away: the engine then knows
// no such container, and the sandbox is not gone with it.
func (m *Manager) leaseErr(l *lease, err error) error {
	if l.wasCut() {
		return ErrReset
	}
	return m.engineErr(l.rec.ID, err)
}

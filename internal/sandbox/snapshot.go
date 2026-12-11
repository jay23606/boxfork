package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/gpu"
	"boxfork/internal/guest"
)

// Snapshot is the saved files of a sandbox at one moment. Running processes
// and memory are not part of it. New sandboxes can be created from it, each
// with its own copy that shares the unchanged data.
type Snapshot struct {
	ID string `json:"id"`
	// SandboxID is the sandbox it was taken from, which may be gone since.
	SandboxID string `json:"sandbox_id"`
	// Image is the image that sandbox was created from.
	Image     string            `json:"image"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	// Temporary marks a snapshot a fork made for itself. It is deleted when
	// the last sandbox created from it is gone.
	Temporary bool `json:"temporary,omitempty"`
	// ExcludedPaths are the directories of the sandbox that are not in the
	// snapshot: its image keeps them in volumes of their own.
	ExcludedPaths []string `json:"excluded_paths,omitempty"`
}

type snapRecord struct {
	Snapshot
	// refs counts the sandboxes created from the snapshot, those being
	// created from it, and a fork that is still handing it out.
	refs int
	// dying is set while the snapshot's files are being deleted.
	dying bool
}

// ErrSnapshotNotFound means no snapshot has that id.
var ErrSnapshotNotFound = errors.New("snapshot not found")

// InUseError means something cannot be deleted while sandboxes depend on it.
type InUseError struct{ Msg string }

func (e *InUseError) Error() string { return e.Msg }

// StuckError means a suspended sandbox cannot be brought back as things
// are: it is still there, with its files, and Msg says what has to change.
type StuckError struct{ Msg string }

func (e *StuckError) Error() string { return e.Msg }

// UnsupportedError means this host cannot do what was asked.
type UnsupportedError struct{ Msg string }

func (e *UnsupportedError) Error() string { return e.Msg }

const (
	snapshotRepo = "boxfork-snapshot"
	// MaxFork is the most copies one fork call makes.
	MaxFork = 64
	// forkParallel is how many of a fork's sandboxes are created at once.
	forkParallel = 8
	// trashGrace is how long the files of a snapshot that failed keep being
	// deleted. An engine can finish saving after it was given up on.
	trashGrace = time.Hour
)

// snapshotCheckDir is where CheckSnapshots leaves its mark: a directory of the
// container's own filesystem. Not /tmp, which a runtime may keep in memory,
// and not the helper's directory, which on Kubernetes is a volume of the pod.
var snapshotCheckDir = "/.boxfork-check"

// snapshotRef is the name of the local image that holds a snapshot's files.
func snapshotRef(id string) string { return snapshotRepo + ":" + strings.TrimPrefix(id, "snap_") }

// isSnapshotImage reports whether an image reference names a snapshot's
// files, with or without a registry in front.
func isSnapshotImage(ref string) bool {
	name := ref[strings.LastIndex(ref, "/")+1:]
	name, _, _ = strings.Cut(name, "@")
	name, _, _ = strings.Cut(name, ":")
	return name == snapshotRepo
}

// Snapshot saves a sandbox's files. The sandbox is frozen for the moment its
// files are read and then carries on.
func (m *Manager) Snapshot(ctx context.Context, id string, metadata map[string]string) (Snapshot, error) {
	snap, err := m.snapshot(ctx, id, metadata, false, false)
	if err != nil {
		return Snapshot{}, err
	}
	return snap.Snapshot, nil
}

// snapshot saves a sandbox's files. With held, the caller holds the
// sandbox's opMu and vouches that its container is there.
func (m *Manager) snapshot(ctx context.Context, id string, metadata map[string]string, temporary, held bool) (*snapRecord, error) {
	m.mu.Lock()
	if m.noSnapshots != "" {
		why := m.noSnapshots
		m.mu.Unlock()
		return nil, &UnsupportedError{"snapshot and fork are switched off on this host: " + why}
	}
	rec, ok := m.boxes[id]
	if !ok || rec.hidden() {
		m.mu.Unlock()
		return nil, ErrNotFound
	}
	counted := false
	if max := m.cfg.MaxSnapshots; max > 0 && !temporary {
		kept := 0
		for _, s := range m.snaps {
			if !s.Temporary {
				kept++
			}
		}
		if kept+m.snapsPending >= max {
			m.mu.Unlock()
			return nil, &LimitError{fmt.Sprintf("this host is at its limit of %d snapshots; delete one first", max)}
		}
		m.snapsPending++
		counted = true
	}
	rec.lastUsed = m.cfg.Now()
	snap := &snapRecord{Snapshot: Snapshot{
		ID:        randID("snap_"),
		SandboxID: id,
		Metadata:  maps.Clone(metadata),
		Temporary: temporary,
	}}
	// Written down before the engine is asked to save anything. If the
	// daemon stops, the call is cut off or the answer is lost, the files
	// that may exist are known and get deleted.
	m.trash[snap.ID] = time.Time{}
	m.committing[snap.ID] = true
	if err := m.save(); err != nil {
		delete(m.trash, snap.ID)
		delete(m.committing, snap.ID)
		if counted {
			m.snapsPending--
		}
		m.mu.Unlock()
		return nil, fmt.Errorf("recording the snapshot: %w", err)
	}
	m.mu.Unlock()

	// Not tied to the request: the engine may finish although the caller
	// hung up.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
	if !held {
		rec.opMu.Lock()
	}
	// A suspended sandbox comes back first; one being suspended has been
	// waited for. Only under opMu is its container known to stay.
	var commitErr, wakeErr error
	if !held {
		wakeErr = m.wakeLocked(cctx, rec)
		commitErr = wakeErr
	}
	if commitErr == nil {
		m.mu.Lock()
		// Read here, under opMu: a reset that ran meanwhile changed them
		// with the container.
		containerID := rec.ContainerID
		snap.Image = rec.Image
		// Neither what the image keeps in volumes of its own nor what is on
		// the sandbox's mounted volumes is among a container's own files.
		snap.ExcludedPaths = excluded(rec.UnsavedPaths, rec.Volumes)
		// The engine freezes the container while it saves it.
		rec.frozen++
		m.mu.Unlock()
		commitErr = m.cfg.Engine.Commit(cctx, containerID, snapshotRef(snap.ID))
		m.mu.Lock()
		rec.thawLocked()
		m.mu.Unlock()
	}
	if !held {
		rec.opMu.Unlock()
	}
	cancel()

	m.mu.Lock()
	delete(m.committing, snap.ID)
	if cur, ok := m.boxes[id]; ok && cur == rec {
		// Saving can outlast the idle time; the sandbox was in use until now.
		rec.lastUsed = m.cfg.Now()
	}
	if counted {
		// From here it counts as a kept snapshot, or not at all.
		m.snapsPending--
	}
	err := commitErr
	if err == nil {
		snap.CreatedAt = m.cfg.Now().UTC()
		if temporary {
			snap.refs = 1 // the fork's own hold, until it has handed the snapshot out
		}
		delete(m.trash, snap.ID)
		m.snaps[snap.ID] = snap
		if err = m.save(); err != nil {
			delete(m.snaps, snap.ID)
			err = fmt.Errorf("recording the snapshot: %w", err)
		}
	} else if wakeErr == nil && !errors.Is(err, engine.ErrNotFound) {
		err = fmt.Errorf("saving the sandbox's files: %w", err)
	}
	if err != nil {
		m.trash[snap.ID] = m.cfg.Now().UTC()
		if serr := m.save(); serr != nil {
			m.cfg.Log.Error("could not save sandbox state", "error", serr)
		}
	}
	m.mu.Unlock()
	if err != nil {
		// Once now; the background loop keeps at it.
		m.emptyTrash(context.WithoutCancel(ctx))
		if errors.Is(err, engine.ErrNotFound) {
			return nil, m.engineErr(id, err)
		}
		return nil, err
	}
	m.cfg.Log.Info("snapshot taken", "id", snap.ID, "sandbox", id, "temporary", temporary)
	return snap, nil
}

// emptyTrash deletes the files of snapshots that were given up. An entry
// stays for trashGrace, and its files are deleted again on every pass: the
// engine may only finish saving them later.
func (m *Manager) emptyTrash(ctx context.Context) {
	now := m.cfg.Now()
	m.mu.Lock()
	var ids []string
	for id := range m.trash {
		if !m.committing[id] {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	changed := false
	for _, id := range ids {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := m.cfg.Engine.RemoveImage(rctx, snapshotRef(id))
		cancel()
		if err != nil {
			m.cfg.Log.Warn("could not delete the files of a snapshot that failed; will retry", "snapshot", id, "error", err)
			continue
		}
		m.mu.Lock()
		if at, ok := m.trash[id]; ok && !m.committing[id] && now.Sub(at) >= trashGrace {
			delete(m.trash, id)
			changed = true
		}
		m.mu.Unlock()
	}
	if changed {
		m.mu.Lock()
		err := m.save()
		m.mu.Unlock()
		if err != nil {
			m.cfg.Log.Error("could not save sandbox state", "error", err)
		}
	}
}

// GetSnapshot returns one snapshot.
func (m *Manager) GetSnapshot(id string) (Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap, ok := m.snaps[id]
	if !ok || snap.dying {
		return Snapshot{}, ErrSnapshotNotFound
	}
	return snap.Snapshot, nil
}

// ListSnapshots returns every snapshot, oldest first.
func (m *Manager) ListSnapshots() []Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Snapshot, 0, len(m.snaps))
	for _, snap := range m.snaps {
		if !snap.dying {
			out = append(out, snap.Snapshot)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// DeleteSnapshot deletes a snapshot's files. It is refused while sandboxes
// created from the snapshot exist: their disks are built on it.
func (m *Manager) DeleteSnapshot(ctx context.Context, id string) error {
	m.mu.Lock()
	snap, ok := m.snaps[id]
	if !ok || snap.dying {
		m.mu.Unlock()
		return ErrSnapshotNotFound
	}
	if pool := m.poolOn(id); pool != "" {
		m.mu.Unlock()
		return &InUseError{fmt.Sprintf("snapshot %s has a pool of sandboxes kept ready from it (%s); delete the pool first", id, pool)}
	}
	if snap.refs > 0 {
		n := snap.refs
		m.mu.Unlock()
		return &InUseError{fmt.Sprintf("snapshot %s is in use by %d sandbox(es) created from it; kill them first", id, n)}
	}
	snap.dying = true
	m.mu.Unlock()
	return m.dropSnapshot(ctx, snap, 2*time.Minute)
}

// dropSnapshot deletes the files of a snapshot already marked dying, and then
// its record. If the files cannot be deleted the snapshot stays.
func (m *Manager) dropSnapshot(ctx context.Context, snap *snapRecord, limit time.Duration) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	if err := m.cfg.Engine.RemoveImage(cctx, snapshotRef(snap.ID)); err != nil {
		m.mu.Lock()
		snap.dying = false
		m.mu.Unlock()
		if errors.Is(err, engine.ErrInUse) {
			return &InUseError{fmt.Sprintf("snapshot %s is still in use by a container", snap.ID)}
		}
		return fmt.Errorf("deleting the snapshot's files: %w", err)
	}
	m.mu.Lock()
	delete(m.snaps, snap.ID)
	err := m.save()
	m.mu.Unlock()
	if err != nil {
		m.cfg.Log.Error("could not save sandbox state", "error", err)
	}
	m.cfg.Log.Info("snapshot deleted", "id", snap.ID)
	return nil
}

// refSnapshot records one more user of a snapshot. The caller holds m.mu.
func (m *Manager) refSnapshot(id string) (*snapRecord, error) {
	snap, ok := m.snaps[id]
	if !ok || snap.dying {
		return nil, ErrSnapshotNotFound
	}
	snap.refs++
	return snap, nil
}

// unrefSnapshot records one user fewer. A temporary snapshot nobody uses any
// more is deleted.
func (m *Manager) unrefSnapshot(id string) {
	m.mu.Lock()
	snap, ok := m.snaps[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	if snap.refs > 0 {
		snap.refs--
	}
	drop := snap.Temporary && snap.refs == 0 && !snap.dying
	if drop {
		snap.dying = true
	}
	m.mu.Unlock()
	if drop {
		// Briefly: this runs while a sandbox is being killed, and in the
		// loop that expires sandboxes. The background loop tries again.
		if err := m.dropSnapshot(context.Background(), snap, 30*time.Second); err != nil {
			m.cfg.Log.Error("could not delete a temporary snapshot; will retry", "snapshot", id, "error", err)
		}
	}
}

// forgetLostSnapshot drops a snapshot whose files turned out to be gone,
// unless sandboxes are still recorded as built on it.
func (m *Manager) forgetLostSnapshot(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap, ok := m.snaps[id]
	if !ok || snap.refs > 0 || snap.dying {
		return
	}
	delete(m.snaps, id)
	m.cfg.Log.Warn("dropping a snapshot whose files are gone", "id", id)
	if err := m.save(); err != nil {
		m.cfg.Log.Error("could not save sandbox state", "error", err)
	}
}

// sweepSnapshots deletes temporary snapshots that nobody uses and that an
// earlier attempt failed to delete, and the files of snapshots that failed.
func (m *Manager) sweepSnapshots(ctx context.Context) {
	m.mu.Lock()
	var unused []*snapRecord
	for _, snap := range m.snaps {
		if snap.Temporary && snap.refs == 0 && !snap.dying {
			snap.dying = true
			unused = append(unused, snap)
		}
	}
	m.mu.Unlock()
	for _, snap := range unused {
		if err := m.dropSnapshot(ctx, snap, 2*time.Minute); err != nil {
			m.cfg.Log.Error("still could not delete a temporary snapshot", "snapshot", snap.ID, "error", err)
		}
	}
	m.emptyTrash(ctx)
}

// CheckSnapshots finds out whether a snapshot on this host really holds the
// files written inside a sandbox, by taking one of a trial container and
// looking. A runtime can keep a container's file changes to itself, and the
// engine then saves a snapshot without them and reports success. It returns
// why snapshots do not work, or "" if they do; while they do not, Snapshot
// and Fork refuse instead of handing out empty copies.
func (m *Manager) CheckSnapshots(ctx context.Context) string {
	reason := m.checkSnapshots(ctx)
	m.mu.Lock()
	m.noSnapshots = reason
	m.mu.Unlock()
	return reason
}

func (m *Manager) checkSnapshots(ctx context.Context) string {
	eng := m.cfg.Engine
	// An engine that makes the copy itself knows whether the copy holds the
	// sandbox's files, so it is asked instead of being tried: the trial
	// costs two sandboxes at every start of the daemon.
	if known, ok := eng.(engine.SnapshotCheck); ok {
		return known.CheckSnapshots()
	}
	img, err := eng.EnsureImage(ctx, m.cfg.DefaultImage)
	if err != nil {
		return "the check could not get the image " + m.cfg.DefaultImage + ": " + err.Error()
	}
	bin, err := m.cfg.Helper(img.Arch)
	if err != nil {
		return "the check has no sandbox helper for this image: " + err.Error()
	}
	id := randID("snap_")
	ref := snapshotRef(id)
	mark := snapshotCheckDir + "/check-" + strings.TrimPrefix(id, "snap_")

	// Everything the check makes is known as rubbish from the start, so a
	// daemon that stops half-way leaves nothing: the containers carry the
	// sandbox label and name, the image is in the trash.
	m.mu.Lock()
	m.trash[id] = time.Time{}
	m.committing[id] = true
	if err := m.save(); err != nil {
		m.cfg.Log.Error("could not save sandbox state", "error", err)
	}
	m.mu.Unlock()
	var containers []string
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		for _, c := range containers {
			if err := eng.Remove(cctx, c); err != nil {
				m.cfg.Log.Error("could not remove a trial container; will retry", "container", c, "error", err)
				m.mu.Lock()
				m.orphans[c] = "check"
				m.mu.Unlock()
			}
		}
		m.mu.Lock()
		delete(m.committing, id)
		m.trash[id] = m.cfg.Now().UTC()
		if err := m.save(); err != nil {
			m.cfg.Log.Error("could not save sandbox state", "error", err)
		}
		m.mu.Unlock()
		m.emptyTrash(cctx)
	}()

	start := func(image string) (string, error) {
		cid, err := eng.Create(ctx, engine.CreateSpec{
			Name:       "boxfork-check-" + randID(""),
			Image:      image,
			Entrypoint: []string{guest.Path, "init"},
			Env:        map[string]string{gpuEnv: "void"},
			Labels:     map[string]string{LabelManaged: "true", LabelID: "check", LabelGPUs: ""},
			CPUs:       1,
			MemoryMB:   256,
			PidsLimit:  64,
			Runtime:    m.cfg.Runtime,
			Network:    "none",
		})
		if err != nil {
			return "", err
		}
		containers = append(containers, cid)
		if err := eng.CopyIn(ctx, cid, []engine.File{{Path: guest.Path, Mode: 0o755, Data: bin}}); err != nil {
			return "", err
		}
		return cid, eng.Start(ctx, cid)
	}
	first, err := start(m.cfg.DefaultImage)
	if err != nil {
		return "the check could not start a container: " + err.Error()
	}
	if _, err := helperFS(ctx, eng, first, guest.FSSpec{Op: "mkdir", Path: mark}); err != nil {
		return "the check could not write inside a container: " + err.Error()
	}
	if err := eng.Commit(ctx, first, ref); err != nil {
		return "the container engine could not save a container's files: " + err.Error()
	}
	second, err := start(ref)
	if err != nil {
		return "the check could not start a container from saved files: " + err.Error()
	}
	_, err = helperFS(ctx, eng, second, guest.FSSpec{Op: "stat", Path: mark})
	var fsErr *FSError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &fsErr) && fsErr.Code == guest.CodeNotFound:
		why := "what a sandbox writes is missing from a snapshot of it, so every snapshot and copy would come out without the sandbox's work"
		if m.cfg.Runtime == "runsc" {
			why += ". gVisor keeps a sandbox's file changes to itself unless the runsc runtime is given the argument --overlay2=none in the container engine's configuration"
		}
		return why
	default:
		return "the check could not look inside a container made from saved files: " + err.Error()
	}
}

// helperFS runs one file operation of the helper in a container and returns
// its answer.
func helperFS(ctx context.Context, eng engine.Engine, containerID string, spec guest.FSSpec) (guest.FSHeader, error) {
	stream, err := eng.Exec(ctx, containerID, engine.ExecSpec{Argv: []string{guest.Path, "fs", guest.EncodeFSSpec(spec)}})
	if err != nil {
		return guest.FSHeader{}, err
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()
	return answer(stream, bufio.NewReaderSize(stream.Stdout, 4<<10))
}

// ForkRequest describes the copies to make of a sandbox.
type ForkRequest struct {
	// Count is how many copies; zero means one.
	Count int
	// Timeout is how long each copy lives. Nil takes the default.
	Timeout *time.Duration
	// GPU is what each copy gets. Nil means as many GPUs as the original
	// has; a count of zero means none.
	GPU *gpu.Request
	// Metadata replaces the original's metadata on the copies when not nil.
	Metadata map[string]string
}

// Fork is the result of forking a sandbox.
type Fork struct {
	// SnapshotID is the temporary snapshot the copies were created from.
	SnapshotID string    `json:"snapshot_id"`
	Sandboxes  []Sandbox `json:"sandboxes"`
}

// Fork copies a sandbox: it saves the sandbox's files once and creates Count
// new sandboxes from them, with the original's CPU, memory and network
// settings. The copies have the files but none of the processes. Either all
// copies are created or none is left: until the fork is done its copies are
// nobody's, hidden and marked, and whatever cuts the fork short, a failure, a
// removal that does not work or the daemon stopping, they are removed.
func (m *Manager) Fork(ctx context.Context, id string, req ForkRequest) (Fork, error) {
	if req.Count == 0 {
		req.Count = 1
	}
	if req.Count < 0 || req.Count > MaxFork {
		return Fork{}, invalid("a fork makes between 1 and %d copies", MaxFork)
	}
	if _, err := m.timeout(req.Timeout); err != nil {
		return Fork{}, err
	}
	m.mu.Lock()
	rec, ok := m.boxes[id]
	if !ok || rec.hidden() {
		m.mu.Unlock()
		return Fork{}, ErrNotFound
	}
	base := CreateRequest{
		CPUs:     rec.CPUs,
		MemoryMB: rec.MemoryMB,
		Timeout:  req.Timeout,
		Metadata: maps.Clone(rec.Metadata),
		GPU:      req.GPU,
	}
	network := rec.Network
	base.Network = &network
	// A copy mounts the volumes its original does, those and no others:
	// not a default the host was given since the original was made, which
	// would cover what the original has at that path. They are the same
	// volumes, not copies: what one writes there the others see.
	base.Volumes = slices.Clone(rec.Volumes)
	base.volumesFinal = true
	if req.Metadata != nil {
		base.Metadata = maps.Clone(req.Metadata)
	}
	inherited := req.GPU == nil && rec.wantsGPUs() > 0
	if inherited {
		// The model and minimum memory of the original request come with the
		// count. A record without a GPU request keeps only the count.
		g := gpu.Request{Count: rec.wantsGPUs()}
		if rec.Want != nil {
			g = *rec.Want
			g.Count = rec.wantsGPUs()
		}
		base.GPU = &g
	}
	// A copy is suspended when idle as its original is. An original without
	// GPUs had no say in the matter of GPUs, though: a copy that is given
	// some gets the host's idle time for them, as any new GPU sandbox does.
	if rec.SuspendAfterSeconds > 0 || rec.wantsGPUs() > 0 {
		after := time.Duration(rec.SuspendAfterSeconds) * time.Second
		base.SuspendAfter = &after
	}
	m.mu.Unlock()
	if base.GPU != nil && base.GPU.Count > 0 && m.cfg.GPUs == nil {
		return Fork{}, &gpu.ErrUnavailable{Reason: "this host has no GPUs"}
	}

	snap, err := m.snapshot(ctx, id, nil, true, false)
	if err != nil {
		return Fork{}, err
	}
	// The fork's own hold ends here. If no copy was created, that deletes
	// the snapshot; otherwise it lives as long as the copies do.
	defer m.unrefSnapshot(snap.ID)
	base.Snapshot = snap.ID
	base.fork = snap.ID
	m.mu.Lock()
	m.forks[snap.ID] = true
	m.mu.Unlock()

	out := make([]Sandbox, req.Count)
	errs := make([]error, req.Count)
	var wg sync.WaitGroup
	slots := make(chan struct{}, forkParallel)
	for i := range out {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			r := base
			r.Metadata = maps.Clone(base.Metadata)
			out[i], errs[i] = m.Create(ctx, r)
		}()
	}
	wg.Wait()

	var failed error
	for _, err := range errs {
		if err != nil {
			failed = err
			break
		}
	}
	m.mu.Lock()
	delete(m.forks, snap.ID)
	if failed == nil {
		// The moment the copies become real sandboxes, all at once.
		var done []*record
		for _, sb := range out {
			if rec, ok := m.boxes[sb.ID]; ok && rec.Fork == snap.ID {
				rec.Fork = ""
				done = append(done, rec)
			}
		}
		if err := m.save(); err != nil {
			for _, rec := range done {
				rec.Fork = snap.ID
			}
			failed = fmt.Errorf("recording the copies: %w", err)
		}
	}
	m.mu.Unlock()
	if failed == nil {
		m.cfg.Log.Info("sandbox forked", "id", id, "copies", req.Count, "snapshot", snap.ID)
		return Fork{SnapshotID: snap.ID, Sandboxes: out}, nil
	}
	// A caller told "it failed" must not be left with copies it does not
	// know about, least of all ones holding GPUs. The fork is no longer in
	// progress, so any copy this does not manage to remove is removed by the
	// background loop, however long that takes.
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	for i, sb := range out {
		if errs[i] != nil {
			continue
		}
		if _, err := m.remove(kctx, sb.ID, false); err != nil && !errors.Is(err, ErrNotFound) {
			m.cfg.Log.Error("could not remove a copy from a fork that failed; will retry", "id", sb.ID, "error", err)
		}
	}
	var noGPU *gpu.ErrUnavailable
	if inherited && errors.As(failed, &noGPU) {
		return Fork{}, &gpu.ErrUnavailable{Reason: noGPU.Reason + "; copies inherit the model and minimum memory of the original GPU request; set gpu to a count without a model or memory requirement to use any free GPU, or set gpu to 0 for copies without a GPU"}
	}
	return Fork{}, failed
}

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"sync"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/gpu"
)

// A sandbox that sits idle still holds its container's memory and, worse,
// its GPUs. Suspending gives both up and keeps the files: they are saved the
// way a fork saves them, the container is removed, and the GPUs are free for
// someone else. The next command or file operation brings the sandbox back
// under the same id, from those files, with the same kind of GPUs.
//
// Processes are not kept, so a sandbox is only suspended when it has none:
// no command or file operation under way, and nothing left running in it.
// A job in the background keeps its sandbox, and its GPUs, for as long as it
// runs.

// use returns a lease on the container of a sandbox that can run things,
// bringing the sandbox back first if it was suspended, and waiting for a
// reset under way. The caller calls done when what it started there has
// ended; until then the sandbox is not idle.
func (m *Manager) use(ctx context.Context, id string) (*lease, error) {
	for {
		m.mu.Lock()
		rec, ok := m.boxes[id]
		if !ok || rec.hidden() {
			m.mu.Unlock()
			return nil, ErrNotFound
		}
		if wait := rec.resetDone; wait != nil {
			// What it runs is for the sandbox the reset makes.
			m.mu.Unlock()
			select {
			case <-wait:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			continue
		}
		if rec.State == StatePaused {
			m.mu.Unlock()
			return nil, ErrPaused
		}
		if rec.State == StateSuspended {
			m.mu.Unlock()
			if err := m.wake(ctx, rec); err != nil {
				return nil, err
			}
			continue
		}
		l := &lease{m: m, rec: rec, containerID: rec.ContainerID}
		if rec.leases == nil {
			rec.leases = map[*lease]struct{}{}
		}
		rec.leases[l] = struct{}{}
		m.mu.Unlock()
		return l, nil
	}
}

// A lease is one command or file operation under way in a sandbox, from use
// to done. A reset that gives the sandbox a new container cuts each lease on
// the old one: it closes the lease's stream, and what the lease did fails
// with ErrReset. A client is never told that something worked that ran in
// a container the sandbox no longer has.
type lease struct {
	m           *Manager
	rec         *record
	containerID string
	once        sync.Once
	// stream and cut are guarded by m.mu.
	stream *engine.ExecStream
	cut    bool
}

// done ends the lease.
func (l *lease) done() {
	l.once.Do(func() {
		l.m.mu.Lock()
		delete(l.rec.leases, l)
		l.rec.lastUsed = l.m.cfg.Now()
		l.m.mu.Unlock()
	})
}

// wasCut reports whether a reset took the lease's container away.
func (l *lease) wasCut() bool {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	return l.cut
}

// attach ties a stream to the lease: closing the stream ends the lease, a
// reset closes the stream, and the stream then fails with ErrReset.
func (l *lease) attach(stream *engine.ExecStream) {
	inner := stream.Closer
	stream.Closer = closerFunc(func() error {
		defer l.done()
		return inner.Close()
	})
	if stream.Stdout != nil {
		stream.Stdout = cutReader{stream.Stdout, l}
	}
	if next := stream.Next; next != nil {
		// The one stream of a session without a terminal, which gives each
		// chunk with the output it came from.
		stream.Next = func(p []byte) (int, bool, error) {
			n, stderr, err := next(p)
			if err != nil && l.wasCut() {
				err = ErrReset
			}
			return n, stderr, err
		}
	}
	stream.Stdin = cutWriter{stream.Stdin, l}
	l.m.mu.Lock()
	l.stream = stream
	cut := l.cut
	l.m.mu.Unlock()
	if cut {
		stream.Close()
	}
}

// cutLocked cuts every lease of a sandbox and returns the streams to close.
// The caller holds m.mu.
func (rec *record) cutLocked() []*engine.ExecStream {
	var streams []*engine.ExecStream
	for l := range rec.leases {
		l.cut = true
		if l.stream != nil {
			streams = append(streams, l.stream)
		}
	}
	return streams
}

// cutReader is a stream's output that reads as ErrReset once a reset has cut
// the stream short.
type cutReader struct {
	r io.Reader
	l *lease
}

func (c cutReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil && c.l.wasCut() {
		err = ErrReset
	}
	return n, err
}

// cutWriter is cutReader for a stream's input.
type cutWriter struct {
	w io.Writer
	l *lease
}

func (c cutWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if err != nil && c.l.wasCut() {
		err = ErrReset
	}
	return n, err
}

type closerFunc func() error

func (c closerFunc) Close() error { return c() }

var _ io.Closer = closerFunc(nil)

// wake brings a suspended sandbox back. It waits for a suspension that is
// still under way, and does nothing for a sandbox that is not suspended.
func (m *Manager) wake(ctx context.Context, rec *record) error {
	rec.opMu.Lock()
	defer rec.opMu.Unlock()
	// Whoever asked may have given up while a suspension was waited for.
	// Bringing the sandbox back for nobody would take its GPUs again for a
	// whole idle period.
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.wakeLocked(ctx, rec)
}

// wakeLocked is wake for a caller that holds rec.opMu.
func (m *Manager) wakeLocked(ctx context.Context, rec *record) error {
	m.mu.Lock()
	if cur, ok := m.boxes[rec.ID]; !ok || cur != rec || rec.hidden() {
		m.mu.Unlock()
		return ErrNotFound
	}
	if rec.State != StateSuspended {
		m.mu.Unlock()
		return nil
	}
	if m.hasOrphan(rec.ID) {
		// Its name is taken and its GPUs are held until that container is
		// gone.
		m.mu.Unlock()
		return fmt.Errorf("sandbox %s cannot come back yet: its earlier container is still being removed; try again in a moment. Its files are saved", rec.ID)
	}
	disk, want := rec.Disk, rec.Want
	m.mu.Unlock()

	// Not tied to the request: a caller that hangs up half-way must not
	// leave a container that nothing knows of.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	l, err := m.boot(ctx, rec, bootSpec{source: snapshotRef(disk), saved: true, want: want})
	if err != nil {
		var noGPU *gpu.ErrUnavailable
		switch {
		case errors.As(err, &noGPU):
			return &gpu.ErrUnavailable{Reason: fmt.Sprintf("sandbox %s was suspended while it sat idle and cannot carry on until it has a GPU again; its files are kept (%s)", rec.ID, noGPU.Reason)}
		case errors.Is(err, errFilesGone):
			return fmt.Errorf("sandbox %s was suspended and cannot come back: %w", rec.ID, err)
		case errors.Is(err, ErrVolumeNotFound):
			// Not the caller's "no such volume": the sandbox is there, and
			// what it was asked to do was not about a volume.
			return &StuckError{fmt.Sprintf("sandbox %s is suspended and cannot be brought back, because a volume it mounts is gone (%v). It stays suspended, with its files. Make a volume of that name again, which will be empty, or kill the sandbox", rec.ID, err)}
		}
		return fmt.Errorf("sandbox %s is suspended and could not be brought back; it stays suspended, with its files: %w", rec.ID, err)
	}

	m.mu.Lock()
	rec.State = StateRunning
	rec.ContainerID, rec.GPUs, rec.GPUVerified, rec.WorkDir = l.containerID, l.gpus, l.verified, l.workDir
	rec.Layers = l.layers
	rec.lastUsed = m.cfg.Now()
	err = m.save()
	if err != nil {
		// Unrecorded, the container would be removed as a stranger at the
		// next start and what was written in it lost without a word. Better
		// to stay suspended and say so now.
		rec.State = StateSuspended
		rec.ContainerID, rec.GPUs, rec.GPUVerified = "", nil, false
	}
	m.mu.Unlock()
	if err != nil {
		m.discard(ctx, rec.ID, l.containerID)
		return fmt.Errorf("recording that sandbox %s is back: %w", rec.ID, err)
	}
	m.cfg.Log.Info("sandbox back from being suspended", "id", rec.ID, "gpus", len(l.gpus))
	return nil
}

// MaxLayers is how many layers a sandbox's container may be built on and
// still be suspended. A suspension saves the files as one layer more, and the
// engine refuses to build on about 125; the room left is for the snapshots
// and copies taken of the sandbox after its last suspension.
const MaxLayers = 100

// idle reports whether a sandbox has sat unused for as long as it allows.
// The caller holds m.mu.
func (m *Manager) idle(rec *record, now time.Time) bool {
	after := time.Duration(rec.SuspendAfterSeconds) * time.Second
	// A suspension would not save what is in a volume of the image's, and
	// would delete it with the container.
	return after > 0 && len(rec.UnsavedPaths) == 0 && rec.State == StateRunning && !rec.hidden() && len(rec.leases) == 0 && now.Sub(rec.lastUsed) >= after
}

// Reclaim suspends the sandboxes that have sat idle for as long as they
// allow, and returns their ids.
func (m *Manager) Reclaim(ctx context.Context) []string {
	now := m.cfg.Now()
	m.mu.Lock()
	if m.noSnapshots != "" {
		m.mu.Unlock()
		return nil
	}
	var idle []*record
	for _, rec := range m.boxes {
		if m.idle(rec, now) {
			idle = append(idle, rec)
		}
	}
	m.mu.Unlock()
	sort.Slice(idle, func(i, j int) bool { return idle[i].ID < idle[j].ID })
	var done []string
	for _, rec := range idle {
		if ctx.Err() != nil {
			break
		}
		if m.suspend(ctx, rec) {
			done = append(done, rec.ID)
		}
	}
	return done
}

// suspend saves an idle sandbox's files, removes its container and frees its
// GPUs. It reports whether it did; if not, the sandbox is as it was.
func (m *Manager) suspend(ctx context.Context, rec *record) bool {
	// A pause or a snapshot under way is a use too.
	if !rec.opMu.TryLock() {
		return false
	}
	defer rec.opMu.Unlock()

	m.mu.Lock()
	if cur, ok := m.boxes[rec.ID]; !ok || cur != rec || !m.idle(rec, m.cfg.Now()) {
		m.mu.Unlock()
		return false
	}
	containerID, seen := rec.ContainerID, rec.lastUsed
	deep := rec.Layers >= MaxLayers
	told := rec.tooDeep
	rec.tooDeep = deep
	m.mu.Unlock()

	// Looked at again only after another idle period.
	later := func() {
		m.mu.Lock()
		if rec.lastUsed.Equal(seen) {
			rec.lastUsed = m.cfg.Now()
		}
		m.mu.Unlock()
	}
	if deep {
		if !told {
			m.cfg.Log.Warn("a sandbox has been suspended and brought back so often that its files cannot be saved once more; from now on it keeps running, and keeps its GPUs, while idle", "id", rec.ID, "layers", rec.Layers)
		}
		later()
		return false
	}
	// What is left running in a sandbox is nobody's to cut off.
	line, err := m.ask(ctx, containerID, "procs", 30*time.Second)
	if err != nil {
		m.cfg.Log.Warn("could not ask an idle sandbox what is running in it; it stays", "id", rec.ID, "error", err)
		later()
		return false
	}
	if n, err := strconv.Atoi(line); err != nil || n != 0 {
		if err != nil {
			m.cfg.Log.Warn("an idle sandbox gave an answer that is not understood; it stays", "id", rec.ID, "answer", fmt.Sprintf("%.80q", line))
		}
		later()
		return false
	}

	// From here nothing new starts in it: a command that arrives waits for
	// this to end and then brings the sandbox back.
	m.mu.Lock()
	if cur, ok := m.boxes[rec.ID]; !ok || cur != rec || !m.idle(rec, m.cfg.Now()) || !rec.lastUsed.Equal(seen) {
		m.mu.Unlock()
		return false
	}
	rec.State = StateSuspended
	m.mu.Unlock()
	back := func() {
		m.mu.Lock()
		rec.State = StateRunning
		rec.lastUsed = m.cfg.Now()
		m.mu.Unlock()
	}

	snap, err := m.snapshot(ctx, rec.ID, nil, true, true)
	if err != nil {
		back()
		if !errors.Is(err, ErrNotFound) {
			m.cfg.Log.Error("could not save an idle sandbox's files; it stays", "id", rec.ID, "error", err)
		}
		return false
	}

	// Written down before the container goes: if the daemon stops between
	// the two, the files are known and the container is cleared away as a
	// leftover at the next start.
	m.mu.Lock()
	if cur, ok := m.boxes[rec.ID]; !ok || cur != rec {
		// Killed or lost while its files were being saved. Nobody is left
		// to want them.
		m.mu.Unlock()
		m.unrefSnapshot(snap.ID)
		return false
	}
	before := rec.Disk
	rec.Disk, rec.ContainerID = snap.ID, ""
	err = m.save()
	if err != nil {
		rec.Disk, rec.ContainerID = before, containerID
	}
	m.mu.Unlock()
	if err != nil {
		// Nothing has been done to the container yet: the sandbox carries
		// on in it.
		m.cfg.Log.Error("could not record an idle sandbox as suspended; it stays", "id", rec.ID, "error", err)
		back()
		m.unrefSnapshot(snap.ID)
		return false
	}
	// From here there is no way back. An engine that fails to remove a
	// container may have killed it first, or may remove it yet; whichever,
	// the saved files are now the sandbox, and the container is only waste.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	err = m.cfg.Engine.Remove(rctx, containerID)
	cancel()
	leftover := false
	if err != nil {
		// Asked afresh: the time the removal was given may be what ran out.
		ictx, icancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		_, ierr := m.cfg.Engine.Inspect(ictx, containerID)
		icancel()
		if !errors.Is(ierr, engine.ErrNotFound) {
			// It may still be running on the sandbox's GPUs, and it has the
			// sandbox's name: both stay taken until it is gone.
			m.cfg.Log.Error("could not remove a suspended sandbox's container; will retry. The sandbox stays suspended on its saved files", "id", rec.ID, "container", containerID, "error", err)
			m.mu.Lock()
			m.orphans[containerID] = rec.ID
			m.mu.Unlock()
			leftover = true
		}
	}

	// Only with the container gone are its GPUs anyone else's.
	if m.cfg.GPUs != nil && !leftover {
		m.cfg.GPUs.Release(rec.ID)
	}
	m.mu.Lock()
	freed := len(rec.GPUs)
	rec.GPUs, rec.GPUVerified = nil, false
	if err := m.save(); err != nil {
		m.cfg.Log.Error("could not save sandbox state", "error", err)
	}
	m.mu.Unlock()
	// The files it was built on before are part of the new ones.
	if before != "" {
		m.unrefSnapshot(before)
	}
	m.cfg.Log.Info("sandbox suspended after sitting idle", "id", rec.ID, "gpus_freed", freed)
	return true
}

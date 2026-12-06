package sandbox

import (
	"context"
	"sort"
	"time"
)

// Found is a sandbox the daemon did not make and may take into its care,
// such as a Sandbox resource made with kubectl on Kubernetes.
type Found struct {
	// ContainerID is the engine's id of its container, and it becomes the
	// sandbox's id. An engine's ids are never of the daemon's own form
	// ("sbx_…"), so the two kinds of id never meet.
	ContainerID string
	Image       string
	CPUs        float64
	MemoryMB    int
	Network     bool
	// Isolation is what keeps it from the host's kernel; see IsolationGVisor.
	Isolation string
	CreatedAt time.Time
}

// Adopt brings the sandboxes the daemon took in, but did not make, in line
// with found, which is every such sandbox that runs now. Each one in found
// whose helper answers is taken in, with no timeout and no metadata: its
// owner decides when it ends. Each one taken in earlier that is no longer in
// found is let go. A daemon whose sandboxes run under gVisor takes in only
// those that do too. Adopt never removes a container: what the daemon did
// not make is not its to remove, unless a kill is asked for through the API.
// Running it again with the same list changes nothing. It returns the ids it
// took in and the ids it let go.
func (m *Manager) Adopt(ctx context.Context, found []Found) (added, dropped []string) {
	seen := make(map[string]bool, len(found))
	var todo []Found
	m.mu.Lock()
	refused := map[string]bool{}
	for _, f := range found {
		if f.ContainerID == "" {
			continue
		}
		if m.cfg.Isolation == IsolationGVisor && f.Isolation != IsolationGVisor {
			refused[f.ContainerID] = true
			if !m.notGVisor[f.ContainerID] {
				m.cfg.Log.Warn("a sandbox made outside boxfork does not run under gVisor, as every sandbox here does; it is not taken in", "id", f.ContainerID)
			}
			continue
		}
		seen[f.ContainerID] = true
		if _, ok := m.boxes[f.ContainerID]; !ok {
			todo = append(todo, f)
		}
	}
	m.notGVisor = refused
	for id, rec := range m.boxes {
		if rec.Adopted && !rec.dying && !seen[id] {
			dropped = append(dropped, id)
		}
	}
	m.mu.Unlock()

	for _, id := range dropped {
		m.forget(id)
		m.cfg.Log.Info("a sandbox made outside boxfork is gone or no longer runs; let go of it", "id", id)
	}
	for _, f := range todo {
		// A sandbox nobody can run commands in is not one to list.
		if err := m.probe(ctx, f.ContainerID); err != nil {
			m.cfg.Log.Warn("a sandbox made outside boxfork does not answer; it is taken in once it does", "id", f.ContainerID, "error", err)
			continue
		}
		rec := &record{Sandbox: Sandbox{
			ID: f.ContainerID, Image: f.Image, State: StateRunning, Isolation: f.Isolation,
			CPUs: f.CPUs, MemoryMB: f.MemoryMB, Network: f.Network, CreatedAt: f.CreatedAt.UTC(),
		}, ContainerID: f.ContainerID, Adopted: true}
		rec.lastUsed = m.cfg.Now()
		m.mu.Lock()
		if _, ok := m.boxes[rec.ID]; ok {
			m.mu.Unlock()
			continue
		}
		m.boxes[rec.ID] = rec
		if err := m.save(); err != nil {
			m.cfg.Log.Error("could not save sandbox state", "error", err)
		}
		m.mu.Unlock()
		m.cfg.Log.Info("took in a sandbox made outside boxfork", "id", rec.ID, "image", rec.Image)
		added = append(added, rec.ID)
	}
	sort.Strings(added)
	sort.Strings(dropped)
	return added, dropped
}

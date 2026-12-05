package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// stateFile is what is kept on disk. It holds no environment variables or
// other values a sandbox was given: those may be secrets.
type stateFile struct {
	Version   int           `json:"version"`
	Sandboxes []*record     `json:"sandboxes"`
	Snapshots []*snapRecord `json:"snapshots,omitempty"`
	Pools     []*poolRecord `json:"pools,omitempty"`
	// Discarded are snapshot ids whose files must not stay on the engine:
	// snapshots that failed, or were being taken when the daemon stopped
	// (the zero time). They are named here before the engine is asked to
	// save anything, so files can never exist that nothing knows about.
	Discarded map[string]time.Time `json:"discarded,omitempty"`
}

func loadState(path string) (stateFile, error) {
	var st stateFile
	if path == "" {
		return st, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("the state file %s is damaged: %w", path, err)
	}
	return st, nil
}

// save writes the state file. The caller holds m.mu.
func (m *Manager) save() error {
	path := m.cfg.StatePath
	if path == "" {
		return nil
	}
	st := stateFile{Version: 1, Sandboxes: make([]*record, 0, len(m.boxes))}
	for _, rec := range m.boxes {
		st.Sandboxes = append(st.Sandboxes, rec)
	}
	sort.Slice(st.Sandboxes, func(i, j int) bool { return st.Sandboxes[i].ID < st.Sandboxes[j].ID })
	for _, snap := range m.snaps {
		st.Snapshots = append(st.Snapshots, snap)
	}
	sort.Slice(st.Snapshots, func(i, j int) bool { return st.Snapshots[i].ID < st.Snapshots[j].ID })
	for _, pool := range m.pools {
		st.Pools = append(st.Pools, pool)
	}
	sort.Slice(st.Pools, func(i, j int) bool { return st.Pools[i].ID < st.Pools[j].ID })
	st.Discarded = m.trash
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// Write beside the file and rename: a crash leaves the old state or the
	// new one, never half of either.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	// On disk before the rename, or a power cut could leave an empty file
	// under the real name.
	serr := tmp.Sync()
	cerr := tmp.Close()
	if werr != nil || serr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, serr, cerr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

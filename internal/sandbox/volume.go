package sandbox

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"agentbox/internal/engine"
	"agentbox/internal/guest"
)

// A volume is storage that outlives sandboxes: a sandbox mounts it at a
// path, and what is written there is still there for the next sandbox that
// mounts it. The engine keeps the volumes; agentbox keeps no list of its
// own, so a lost state file loses no volume.

// LabelVolume marks an engine volume as an agentbox volume and carries the
// name it goes by.
const LabelVolume = "agentbox.volume"

// volumePrefix is put before a volume's name to make the engine's name for
// it, which keeps agentbox's volumes apart from any others on the machine.
const volumePrefix = "agentbox-vol-"

// MaxMounts is the most volumes one sandbox can mount.
const MaxMounts = 16

var volumeName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// ErrVolumeNotFound reports a volume that does not exist.
var ErrVolumeNotFound = errors.New("volume not found")

// ExistsError reports a name that is taken.
type ExistsError struct{ Msg string }

func (e *ExistsError) Error() string { return e.Msg }

// Mount is a volume at a path in a sandbox.
type Mount struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Volume is a volume as callers see it.
type Volume struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// Sandboxes are the sandboxes that have it mounted.
	Sandboxes []string `json:"sandboxes"`
	// DefaultPath is where every new sandbox gets it mounted, when the
	// daemon was started with it as a default; empty otherwise.
	DefaultPath string `json:"default_path,omitempty"`
}

// noMountUnder are places a volume cannot go: the sandbox's own helper, and
// what the kernel puts there.
var noMountUnder = []string{path.Dir(guest.Path), "/proc", "/sys", "/dev"}

// checkMounts validates the mounts of one sandbox and returns them ordered
// by path, so that a mount inside another comes after it.
func checkMounts(mounts []Mount) ([]Mount, error) {
	if len(mounts) > MaxMounts {
		return nil, invalid("a sandbox mounts at most %d volumes", MaxMounts)
	}
	out := slices.Clone(mounts)
	seen := map[string]bool{}
	for _, mt := range out {
		if !volumeName.MatchString(mt.Name) {
			return nil, invalid("%q is not a volume name: use lower-case letters, digits, '.', '_' and '-', starting with a letter or digit, at most 63 characters", mt.Name)
		}
		p := mt.Path
		if !strings.HasPrefix(p, "/") || path.Clean(p) != p || strings.ContainsAny(p, ":,\x00\n") {
			return nil, invalid("volume %q: %q is not a path to mount at; give an absolute path without \"..\", a trailing slash, ':' or ','", mt.Name, p)
		}
		if p == "/" {
			return nil, invalid("volume %q: a volume cannot be mounted over the whole sandbox", mt.Name)
		}
		for _, no := range noMountUnder {
			if p == no || strings.HasPrefix(p, no+"/") {
				return nil, invalid("volume %q: a volume cannot be mounted at or under %s", mt.Name, no)
			}
		}
		if seen[p] {
			return nil, invalid("two volumes are mounted at %s", p)
		}
		seen[p] = true
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// withDefaults adds the host's default mounts to a sandbox's own. A sandbox
// that mounts something at a default's path gets its own there.
func (m *Manager) withDefaults(mounts []Mount) []Mount {
	out := slices.Clone(mounts)
	for _, d := range m.cfg.DefaultVolumes {
		if !slices.ContainsFunc(mounts, func(mt Mount) bool { return mt.Path == d.Path }) {
			out = append(out, d)
		}
	}
	return out
}

// engineVolume returns the engine's volume of that name if it is one of
// agentbox's, and ErrVolumeNotFound otherwise: a volume somebody else made
// on this machine is not one a sandbox can reach.
func (m *Manager) engineVolume(ctx context.Context, name string) (engine.Volume, error) {
	v, err := m.cfg.Engine.Volume(ctx, volumePrefix+name)
	if errors.Is(err, engine.ErrNotFound) || (err == nil && (v.Labels[LabelManaged] != "true" || v.Labels[LabelVolume] != name)) {
		return engine.Volume{}, fmt.Errorf("%w: %s", ErrVolumeNotFound, name)
	}
	if err != nil {
		return engine.Volume{}, fmt.Errorf("looking up volume %s: %w", name, err)
	}
	return v, nil
}

// ownVolumes returns the engine's volumes that are agentbox's, by the same
// test engineVolume applies: the engine's own filtering is not relied on.
func (m *Manager) ownVolumes(ctx context.Context) ([]engine.Volume, error) {
	all, err := m.cfg.Engine.Volumes(ctx, LabelManaged+"=true")
	if err != nil {
		return nil, err
	}
	out := all[:0:0]
	for _, v := range all {
		name := v.Labels[LabelVolume]
		if v.Labels[LabelManaged] == "true" && volumeName.MatchString(name) && v.Name == volumePrefix+name {
			out = append(out, v)
		}
	}
	return out, nil
}

// holdVolumes counts a sandbox being made as a user of its volumes, so that
// none is deleted from under it, and refuses one that is being deleted.
// Callers hold m.mu.
func (m *Manager) holdVolumes(mounts []Mount) error {
	for _, mt := range mounts {
		if m.volDeleting[mt.Name] {
			return fmt.Errorf("%w: %s is being deleted", ErrVolumeNotFound, mt.Name)
		}
	}
	for _, mt := range mounts {
		m.volPending[mt.Name]++
	}
	return nil
}

// releaseVolumes undoes holdVolumes. Callers hold m.mu.
func (m *Manager) releaseVolumes(mounts []Mount) {
	for _, mt := range mounts {
		if m.volPending[mt.Name]--; m.volPending[mt.Name] <= 0 {
			delete(m.volPending, mt.Name)
		}
	}
}

// volumeUsers returns the sandboxes that mount each volume. Callers hold m.mu.
func (m *Manager) volumeUsers() map[string][]string {
	users := map[string][]string{}
	for id, rec := range m.boxes {
		for _, mt := range rec.Volumes {
			if !slices.Contains(users[mt.Name], id) {
				users[mt.Name] = append(users[mt.Name], id)
			}
		}
	}
	for _, ids := range users {
		sort.Strings(ids)
	}
	return users
}

func (m *Manager) defaultPath(name string) string {
	for _, d := range m.cfg.DefaultVolumes {
		if d.Name == name {
			return d.Path
		}
	}
	return ""
}

// CreateVolume makes an empty volume.
func (m *Manager) CreateVolume(ctx context.Context, name string) (Volume, error) {
	if !volumeName.MatchString(name) {
		return Volume{}, invalid("%q is not a volume name: use lower-case letters, digits, '.', '_' and '-', starting with a letter or digit, at most 63 characters", name)
	}
	// One at a time: the engine answers a second create of a name with the
	// first one's volume, and the limit is counted on the engine.
	m.volMu.Lock()
	defer m.volMu.Unlock()
	return m.createVolume(ctx, name)
}

// createVolume is CreateVolume for callers that hold m.volMu.
func (m *Manager) createVolume(ctx context.Context, name string) (Volume, error) {
	eng := m.cfg.Engine
	if max := m.cfg.MaxVolumes; max > 0 {
		have, err := m.ownVolumes(ctx)
		if err != nil {
			return Volume{}, fmt.Errorf("counting the volumes: %w", err)
		}
		if len(have) >= max {
			return Volume{}, &LimitError{fmt.Sprintf("this host is at its limit of %d volumes", max)}
		}
	}
	v, err := eng.CreateVolume(ctx, volumePrefix+name, map[string]string{LabelManaged: "true", LabelVolume: name})
	if errors.Is(err, engine.ErrExists) {
		if _, mine := m.engineVolume(ctx, name); mine != nil {
			// The engine's name is taken by a volume that is not agentbox's.
			return Volume{}, &ExistsError{fmt.Sprintf("the container engine already has a volume named %s%s that agentbox did not make; choose another name", volumePrefix, name)}
		}
		return Volume{}, &ExistsError{fmt.Sprintf("a volume named %s already exists", name)}
	}
	if err != nil {
		return Volume{}, fmt.Errorf("creating volume %s: %w", name, err)
	}
	m.cfg.Log.Info("volume created", "name", name)
	return Volume{Name: name, CreatedAt: v.CreatedAt.UTC(), Sandboxes: []string{}, DefaultPath: m.defaultPath(name)}, nil
}

// ListVolumes returns the volumes, by name.
func (m *Manager) ListVolumes(ctx context.Context) ([]Volume, error) {
	have, err := m.ownVolumes(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the volumes: %w", err)
	}
	m.mu.Lock()
	users := m.volumeUsers()
	hidden := map[string]bool{}
	for id, rec := range m.boxes {
		hidden[id] = rec.hidden()
	}
	m.mu.Unlock()
	out := make([]Volume, 0, len(have))
	for _, v := range have {
		name := v.Labels[LabelVolume]
		ids := []string{}
		for _, id := range users[name] {
			// A sandbox nobody can see yet, or any more, is not named.
			if !hidden[id] {
				ids = append(ids, id)
			}
		}
		out = append(out, Volume{Name: name, CreatedAt: v.CreatedAt.UTC(), Sandboxes: ids, DefaultPath: m.defaultPath(name)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DeleteVolume deletes a volume and everything in it. It refuses while any
// sandbox has the volume mounted, a suspended one included: that sandbox
// would come back to an empty directory.
func (m *Manager) DeleteVolume(ctx context.Context, name string) error {
	if !volumeName.MatchString(name) {
		return fmt.Errorf("%w: %s", ErrVolumeNotFound, name)
	}
	m.volMu.Lock()
	defer m.volMu.Unlock()
	if _, err := m.engineVolume(ctx, name); err != nil {
		return err
	}
	if p := m.defaultPath(name); p != "" {
		return &InUseError{fmt.Sprintf("volume %s is mounted at %s in every sandbox by the daemon's settings; take it out of them first", name, p)}
	}
	m.mu.Lock()
	users := m.volumeUsers()[name]
	if len(users) > 0 || m.volPending[name] > 0 {
		// Only sandboxes the caller can see and kill are named: a copy
		// still being made, or a sandbox on its way out, is neither.
		var seen []string
		for _, id := range users {
			if rec, ok := m.boxes[id]; ok && !rec.hidden() {
				seen = append(seen, id)
			}
		}
		m.mu.Unlock()
		switch {
		case len(users) == 0:
			return &InUseError{fmt.Sprintf("volume %s is being mounted by a sandbox that is starting", name)}
		case len(seen) == 0:
			return &InUseError{fmt.Sprintf("volume %s is mounted by a sandbox that is being made or removed; try again in a moment", name)}
		}
		return &InUseError{fmt.Sprintf("volume %s is mounted by %s; kill %s first", name, strings.Join(seen, ", "), plural(len(seen), "that sandbox", "those sandboxes"))}
	}
	// No sandbox can take it up from here on.
	m.volDeleting[name] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.volDeleting, name)
		m.mu.Unlock()
	}()

	err := m.cfg.Engine.RemoveVolume(ctx, volumePrefix+name)
	switch {
	case errors.Is(err, engine.ErrNotFound):
		return fmt.Errorf("%w: %s", ErrVolumeNotFound, name)
	case errors.Is(err, engine.ErrInUse):
		// No sandbox has it, so this is a container on its way out.
		return &InUseError{fmt.Sprintf("volume %s is still held by a container that is being removed; try again in a moment", name)}
	case err != nil:
		return fmt.Errorf("deleting volume %s: %w", name, err)
	}
	m.cfg.Log.Info("volume deleted", "name", name)
	return nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// ensureDefaultVolumes makes the volumes the daemon was told to mount into
// every sandbox, where they do not exist yet.
func (m *Manager) ensureDefaultVolumes(ctx context.Context) error {
	checked, err := checkMounts(m.cfg.DefaultVolumes)
	if err != nil {
		return err
	}
	m.cfg.DefaultVolumes = checked
	m.volMu.Lock()
	defer m.volMu.Unlock()
	for _, d := range checked {
		if _, err := m.engineVolume(ctx, d.Name); err == nil {
			continue
		} else if !errors.Is(err, ErrVolumeNotFound) {
			return err
		}
		if _, err := m.createVolume(ctx, d.Name); err != nil {
			return fmt.Errorf("making the default volume %s: %w", d.Name, err)
		}
	}
	return nil
}

// engineMounts checks that every volume a sandbox is to mount is there, and
// returns the mounts as the engine takes them. An engine asked to mount a
// volume it does not have makes an empty one of that name and says nothing,
// which a sandbox would take for its data having vanished.
func (m *Manager) engineMounts(ctx context.Context, mounts []Mount) ([]engine.Mount, error) {
	out := make([]engine.Mount, 0, len(mounts))
	for _, mt := range mounts {
		if _, err := m.engineVolume(ctx, mt.Name); err != nil {
			return nil, err
		}
		out = append(out, engine.Mount{Volume: volumePrefix + mt.Name, Path: mt.Path, ReadOnly: mt.ReadOnly})
	}
	return out, nil
}

// unsaved returns the paths of an image's own volumes that no mount covers:
// what is written there is in no snapshot and goes with the container. A
// path with one of agentbox's volumes mounted on it is kept by that volume.
func unsaved(imageVolumes []string, mounts []Mount) []string {
	var out []string
	for _, p := range imageVolumes {
		if !slices.ContainsFunc(mounts, func(mt Mount) bool { return mt.Path == path.Clean(p) }) {
			out = append(out, p)
		}
	}
	return out
}

// mountPaths returns where a sandbox's volumes are mounted.
func mountPaths(mounts []Mount) []string {
	out := make([]string, len(mounts))
	for i, mt := range mounts {
		out[i] = mt.Path
	}
	return out
}

// excluded returns the paths a snapshot of a sandbox leaves out.
func excluded(unsavedPaths []string, mounts []Mount) []string {
	// No path is in both: an image's volume with a mount on it is not unsaved.
	out := append(slices.Clone(unsavedPaths), mountPaths(mounts)...)
	sort.Strings(out)
	return out
}

// ParseMount reads a mount written as on a command line:
// "name:/path" or "name:/path:ro".
func ParseMount(s string) (Mount, error) {
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return Mount{}, invalid("%q is not a volume to mount: write it as name:/path, or name:/path:ro to mount it read-only", s)
	}
	mt := Mount{Name: parts[0], Path: parts[1]}
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			mt.ReadOnly = true
		case "rw":
		default:
			return Mount{}, invalid("%q is not a volume to mount: after the path comes \"ro\" or \"rw\", not %q", s, parts[2])
		}
	}
	if _, err := checkMounts([]Mount{mt}); err != nil {
		return Mount{}, err
	}
	return mt, nil
}

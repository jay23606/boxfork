package sandbox

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agentbox/internal/engine"
	"agentbox/internal/engine/enginetest"
	"agentbox/internal/guest"
)

func mustVolume(t *testing.T, m *Manager, name string) Volume {
	t.Helper()
	v, err := m.CreateVolume(context.Background(), name)
	if err != nil {
		t.Fatalf("making volume %s: %v", name, err)
	}
	return v
}

func volumes(t *testing.T, m *Manager) []Volume {
	t.Helper()
	list, err := m.ListVolumes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// mountsOf is what the engine was asked to mount into a sandbox's container.
func mountsOf(t *testing.T, e *env, id string) []engine.Mount {
	t.Helper()
	for _, c := range e.eng.Containers() {
		if c.Spec.Labels[LabelID] == id {
			return c.Spec.Mounts
		}
	}
	t.Fatalf("no container for %s", id)
	return nil
}

func TestAVolumeOutlivesItsSandboxes(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	v := mustVolume(t, e.m, "data")
	if v.Name != "data" || v.CreatedAt.IsZero() || v.Sandboxes == nil || len(v.Sandboxes) != 0 || v.DefaultPath != "" {
		t.Fatalf("a new volume: %+v", v)
	}
	// On the engine it has a name of its own and says whose it is.
	if got := e.eng.VolumeNames(); !reflect.DeepEqual(got, []string{"agentbox-vol-data"}) {
		t.Fatalf("engine volumes: %v", got)
	}
	ev, _ := e.eng.Volume(ctx, "agentbox-vol-data")
	if ev.Labels[LabelManaged] != "true" || ev.Labels[LabelVolume] != "data" {
		t.Fatalf("labels: %v", ev.Labels)
	}

	a := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	if !reflect.DeepEqual(a.Volumes, []Mount{{Name: "data", Path: "/data"}}) {
		t.Fatalf("the sandbox's volumes: %+v", a.Volumes)
	}
	want := []engine.Mount{{Volume: "agentbox-vol-data", Path: "/data"}}
	if got := mountsOf(t, e, a.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("mounted: %+v", got)
	}
	if got := volumes(t, e.m); len(got) != 1 || !reflect.DeepEqual(got[0].Sandboxes, []string{a.ID}) {
		t.Fatalf("listed: %+v", got)
	}

	// The sandbox goes; the volume stays, for the next one, read-only if
	// that one asks.
	if err := e.m.Kill(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.eng.VolumeNames(); len(got) != 1 {
		t.Fatalf("after its sandbox was killed: %v", got)
	}
	b := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/mnt/in", ReadOnly: true}}})
	want = []engine.Mount{{Volume: "agentbox-vol-data", Path: "/mnt/in", ReadOnly: true}}
	if got := mountsOf(t, e, b.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("mounted read-only: %+v", got)
	}
	// What a sandbox mounts is remembered across a restart of the daemon.
	m2, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := m2.Get(b.ID); !reflect.DeepEqual(got.Volumes, b.Volumes) {
		t.Fatalf("after a restart: %+v", got.Volumes)
	}
	var inUse *InUseError
	if err := m2.DeleteVolume(ctx, "data"); !errors.As(err, &inUse) {
		t.Fatalf("deleting a mounted volume after a restart: %v", err)
	}
}

func TestVolumeNamesAndMountPathsAreChecked(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	var inv *InvalidError
	for _, name := range []string{"", "Data", "-data", ".data", "a/b", "a:b", "../x", "a b", strings.Repeat("a", 64), "agentbox-vol-x/../y"} {
		if _, err := e.m.CreateVolume(ctx, name); !errors.As(err, &inv) {
			t.Errorf("volume name %q: %v", name, err)
		}
	}
	for _, name := range []string{"a", "0", "data_1.v2-x", strings.Repeat("a", 63)} {
		mustVolume(t, e.m, name)
	}
	if got := len(e.eng.VolumeNames()); got != 4 {
		t.Fatalf("volumes made: %d", got)
	}

	for _, p := range []string{"", "data", "./data", "/", "/data/", "/a/../b", "/a//b", "/a/./b", "/proc", "/proc/x", "/sys/fs", "/dev", "/dev/shm", "/.agentbox", "/.agentbox/guest", "/a:b", "/a,b", "/a\nb", "/a\x00b"} {
		_, err := e.m.Create(ctx, CreateRequest{Volumes: []Mount{{Name: "a", Path: p}}})
		if !errors.As(err, &inv) {
			t.Errorf("mount path %q: %v", p, err)
		}
	}
	// A name is checked on the way in too: it must never reach the engine as
	// anything but one of agentbox's own volumes.
	for _, name := range []string{"", "A", "../a", "/var/run/docker.sock", "a/b"} {
		_, err := e.m.Create(ctx, CreateRequest{Volumes: []Mount{{Name: name, Path: "/x"}}})
		if !errors.As(err, &inv) {
			t.Errorf("mount name %q: %v", name, err)
		}
	}
	_, err := e.m.Create(ctx, CreateRequest{Volumes: []Mount{{Name: "a", Path: "/x"}, {Name: "0", Path: "/x"}}})
	if !errors.As(err, &inv) || !strings.Contains(err.Error(), "two volumes are mounted at /x") {
		t.Errorf("two volumes at one path: %v", err)
	}
	many := make([]Mount, MaxMounts+1)
	for i := range many {
		many[i] = Mount{Name: "a", Path: "/m/" + strings.Repeat("x", i+1)}
	}
	if _, err := e.m.Create(ctx, CreateRequest{Volumes: many}); !errors.As(err, &inv) {
		t.Errorf("too many mounts: %v", err)
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("containers after refused requests: %d", n)
	}
	// Paths that only look like the forbidden ones are fine, and one volume
	// may be mounted twice. Mounts are ordered so that one inside another
	// comes after it.
	sb := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "a", Path: "/work/in"}, {Name: "0", Path: "/work"}, {Name: "a", Path: "/procs"}, {Name: "a", Path: "/devices/x"}}})
	var paths []string
	for _, mt := range mountsOf(t, e, sb.ID) {
		paths = append(paths, mt.Path)
	}
	if !reflect.DeepEqual(paths, []string{"/devices/x", "/procs", "/work", "/work/in"}) {
		t.Fatalf("mount order: %v", paths)
	}
}

func TestOnlyAgentboxsOwnVolumesCanBeMounted(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	// Volumes somebody else keeps on this machine: one that happens to have
	// the name agentbox would use, one labelled as another volume, and one
	// with no relation at all.
	e.eng.AddVolume("agentbox-vol-theirs", nil)
	e.eng.AddVolume("agentbox-vol-mislabelled", map[string]string{LabelManaged: "true", LabelVolume: "other"})
	e.eng.AddVolume("agentbox-vol-half", map[string]string{LabelVolume: "half"})
	e.eng.AddVolume("pgdata", map[string]string{"app": "db"})
	// And two that carry agentbox's mark without being volumes it would
	// have made: one with no name, one whose name is not a volume name.
	e.eng.AddVolume("agentbox-vol-", map[string]string{LabelManaged: "true"})
	e.eng.AddVolume("agentbox-vol-UPPER", map[string]string{LabelManaged: "true", LabelVolume: "UPPER"})
	if err := e.m.DeleteVolume(ctx, "UPPER"); !errors.Is(err, ErrVolumeNotFound) {
		t.Errorf("deleting a volume whose name is no volume name: %v", err)
	}

	for _, name := range []string{"theirs", "mislabelled", "half", "pgdata", "nosuch"} {
		_, err := e.m.Create(ctx, CreateRequest{Volumes: []Mount{{Name: name, Path: "/x"}}})
		if !errors.Is(err, ErrVolumeNotFound) || !strings.Contains(err.Error(), name) {
			t.Errorf("mounting %q: %v", name, err)
		}
		if err := e.m.DeleteVolume(ctx, name); !errors.Is(err, ErrVolumeNotFound) {
			t.Errorf("deleting %q: %v", name, err)
		}
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("containers after refused mounts: %d", n)
	}
	if got := len(e.eng.VolumeNames()); got != 6 {
		t.Fatalf("somebody else's volumes after refused deletes: %d left of 6", got)
	}
	// They are not listed, the unnamed one included, and a name the engine
	// has taken is said to be.
	if got := volumes(t, e.m); len(got) != 0 {
		t.Fatalf("listed: %+v", got)
	}
	var exists *ExistsError
	if _, err := e.m.CreateVolume(ctx, "theirs"); !errors.As(err, &exists) || !strings.Contains(err.Error(), "agentbox did not make") {
		t.Fatalf("a name the engine has taken: %v", err)
	}
	mustVolume(t, e.m, "mine")
	if _, err := e.m.CreateVolume(ctx, "mine"); !errors.As(err, &exists) || !strings.Contains(err.Error(), "a volume named mine already exists") {
		t.Fatalf("a name of our own taken: %v", err)
	}
	// An engine that ignores the label filter does not get its other
	// volumes listed either.
	e.eng.IgnoreFilter = true
	if got := volumes(t, e.m); len(got) != 1 || got[0].Name != "mine" {
		t.Fatalf("listed with the filter ignored: %+v", got)
	}
	// Nor do they count towards the limit on volumes.
	e2 := setup(t, 0, func(c *Config) { c.MaxVolumes = 1 })
	e2.eng.AddVolume("agentbox-vol-", map[string]string{LabelManaged: "true"})
	e2.eng.AddVolume("agentbox-vol-UPPER", map[string]string{LabelManaged: "true", LabelVolume: "UPPER"})
	mustVolume(t, e2.m, "first")
}

func TestAVolumeInUseIsNotDeleted(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	mustVolume(t, e.m, "spare")
	a := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	b := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/d", ReadOnly: true}}})

	var inUse *InUseError
	err := e.m.DeleteVolume(ctx, "data")
	if !errors.As(err, &inUse) || !strings.Contains(err.Error(), a.ID) || !strings.Contains(err.Error(), b.ID) {
		t.Fatalf("deleting a volume two sandboxes mount: %v", err)
	}
	if err := e.m.Kill(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	// A paused sandbox still has it.
	if _, err := e.m.Pause(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteVolume(ctx, "data"); !errors.As(err, &inUse) || strings.Contains(err.Error(), a.ID) {
		t.Fatalf("deleting a volume a paused sandbox mounts: %v", err)
	}
	if got := e.eng.VolumeNames(); len(got) != 2 {
		t.Fatalf("volumes after refused deletes: %v", got)
	}
	// One nobody mounts goes at once, and only that one.
	if err := e.m.DeleteVolume(ctx, "spare"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Kill(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteVolume(ctx, "data"); err != nil {
		t.Fatalf("deleting it once nothing mounts it: %v", err)
	}
	if got := e.eng.VolumeNames(); len(got) != 0 {
		t.Fatalf("volumes left: %v", got)
	}
	if err := e.m.DeleteVolume(ctx, "data"); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("deleting it twice: %v", err)
	}
}

func TestASuspendedSandboxKeepsItsVolume(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	sb := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data", ReadOnly: true}}, SuspendAfter: dur(time.Minute), Timeout: dur(0)})
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("containers while suspended: %d", n)
	}
	// It has no container, so the engine would let the volume go. It is
	// agentbox that remembers the sandbox will want it back.
	var inUse *InUseError
	if err := e.m.DeleteVolume(ctx, "data"); !errors.As(err, &inUse) || !strings.Contains(err.Error(), sb.ID) {
		t.Fatalf("deleting the volume of a suspended sandbox: %v", err)
	}
	if got := say(t, e.m, sb.ID, "echo back"); got != "back" {
		t.Fatalf("woken: %q", got)
	}
	want := []engine.Mount{{Volume: "agentbox-vol-data", Path: "/data", ReadOnly: true}}
	if got := mountsOf(t, e, sb.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("mounted after waking: %+v", got)
	}
}

func TestAVolumeThatVanishedIsNotQuietlyReplaced(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	sb := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}, SuspendAfter: dur(time.Minute), Timeout: dur(0)})
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	// Someone deletes the volume with the engine's own tools. A real engine
	// asked to mount it would make an empty one and say nothing.
	e.eng.DropVolume("agentbox-vol-data")
	_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1024)
	// Said as a sandbox that cannot come back, not as "not found": the
	// sandbox is there, and what was asked of it was not about a volume.
	var stuck *StuckError
	if !errors.As(err, &stuck) || errors.Is(err, ErrVolumeNotFound) || errors.Is(err, ErrNotFound) {
		t.Fatalf("waking without its volume: %v", err)
	}
	for _, word := range []string{sb.ID, "data", "stays suspended", "kill the sandbox"} {
		if !strings.Contains(stuck.Msg, word) {
			t.Errorf("the message lacks %q: %s", word, stuck.Msg)
		}
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("containers after the refused wake: %d", n)
	}
	if got := state(t, e.m, sb.ID); got.State != StateSuspended {
		t.Fatalf("after the refused wake: %+v", got)
	}
	// With the volume back, so is the sandbox.
	mustVolume(t, e.m, "data")
	if got := say(t, e.m, sb.ID, "echo back"); got != "back" {
		t.Fatalf("woken: %q", got)
	}
}

func TestCopiesAndSnapshotsWithVolumes(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	orig := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	fork, err := e.m.Fork(ctx, orig.ID, ForkRequest{Count: 2})
	if err != nil {
		t.Fatal(err)
	}
	want := []engine.Mount{{Volume: "agentbox-vol-data", Path: "/data"}}
	for _, c := range fork.Sandboxes {
		if !reflect.DeepEqual(c.Volumes, orig.Volumes) || !reflect.DeepEqual(mountsOf(t, e, c.ID), want) {
			t.Fatalf("a copy's volumes: %+v, mounted %+v", c.Volumes, mountsOf(t, e, c.ID))
		}
	}
	if got := volumes(t, e.m); len(got[0].Sandboxes) != 3 {
		t.Fatalf("users of the volume: %v", got[0].Sandboxes)
	}
	// A snapshot says that the volume's contents are not in it, and a
	// sandbox made from it mounts only what it is told to.
	snap, err := e.m.Snapshot(ctx, orig.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snap.ExcludedPaths, []string{"/data"}) {
		t.Fatalf("a snapshot's excluded paths: %v", snap.ExcludedPaths)
	}
	plain := mustCreate(t, e.m, CreateRequest{Snapshot: snap.ID})
	if len(plain.Volumes) != 0 || len(mountsOf(t, e, plain.ID)) != 0 {
		t.Fatalf("from a snapshot, no volumes asked for: %+v", plain.Volumes)
	}
}

func TestAnImagesOwnVolumeCoveredByOneOfOurs(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	e.eng.SetImage("postgres:17", engine.Image{Volumes: []string{"/var/lib/postgresql/data", "/extra"}, Layers: 3})
	mustVolume(t, e.m, "pg")
	mustVolume(t, e.m, "more")

	// One of the image's two volumes is covered: the other still is not
	// saved, so the sandbox still cannot be suspended.
	half := []Mount{{Name: "pg", Path: "/var/lib/postgresql/data"}}
	sb := mustCreate(t, e.m, CreateRequest{Image: "postgres:17", Volumes: half})
	if !reflect.DeepEqual(sb.UnsavedPaths, []string{"/extra"}) {
		t.Fatalf("unsaved with one covered: %v", sb.UnsavedPaths)
	}
	var inv *InvalidError
	_, err := e.m.Create(ctx, CreateRequest{Image: "postgres:17", Volumes: half, SuspendAfter: dur(time.Minute)})
	if !errors.As(err, &inv) || !strings.Contains(err.Error(), "/extra") || strings.Contains(err.Error(), "postgresql") {
		t.Fatalf("suspending with one covered: %v", err)
	}
	// A volume mounted above an image's volume does not cover it: the
	// engine still puts a volume of the image's own on top.
	above := mustCreate(t, e.m, CreateRequest{Image: "postgres:17", Volumes: []Mount{{Name: "pg", Path: "/var/lib/postgresql"}, {Name: "more", Path: "/extra"}}})
	if !reflect.DeepEqual(above.UnsavedPaths, []string{"/var/lib/postgresql/data"}) {
		t.Fatalf("unsaved with a mount above: %v", above.UnsavedPaths)
	}
	// Both covered: everything the sandbox writes is kept somewhere, and it
	// can be suspended like any other.
	all := append(half, Mount{Name: "more", Path: "/extra"})
	ok := mustCreate(t, e.m, CreateRequest{Image: "postgres:17", Volumes: all, SuspendAfter: dur(time.Minute), Timeout: dur(0)})
	if len(ok.UnsavedPaths) != 0 || ok.SuspendAfterSeconds != 60 {
		t.Fatalf("with both covered: %+v", ok)
	}
	snap, err := e.m.Snapshot(ctx, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snap.ExcludedPaths, []string{"/extra", "/var/lib/postgresql/data"}) {
		t.Fatalf("excluded: %v", snap.ExcludedPaths)
	}
	// What a snapshot leaves out is listed in order, whichever kind it is.
	if snap, err = e.m.Snapshot(ctx, above.ID, nil); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snap.ExcludedPaths, []string{"/extra", "/var/lib/postgresql", "/var/lib/postgresql/data"}) {
		t.Fatalf("excluded, with a mount above an image's volume: %v", snap.ExcludedPaths)
	}
	// An image may name its volume with a slash at the end; a mount at that
	// directory covers it all the same.
	e.eng.SetImage("slashed:1", engine.Image{Volumes: []string{"/srv/data/"}, Layers: 2})
	slashed := mustCreate(t, e.m, CreateRequest{Image: "slashed:1", Volumes: []Mount{{Name: "pg", Path: "/srv/data"}}})
	if len(slashed.UnsavedPaths) != 0 {
		t.Fatalf("unsaved with a slashed image volume covered: %v", slashed.UnsavedPaths)
	}
}

func TestDefaultVolumes(t *testing.T) {
	ctx := context.Background()
	shared := []Mount{{Name: "models", Path: "/models", ReadOnly: true}, {Name: "cache", Path: "/cache"}}
	e := setup(t, 0, func(c *Config) { c.DefaultVolumes = shared })
	// Made at startup.
	if got := e.eng.VolumeNames(); !reflect.DeepEqual(got, []string{"agentbox-vol-cache", "agentbox-vol-models"}) {
		t.Fatalf("volumes at startup: %v", got)
	}
	plain := mustCreate(t, e.m, CreateRequest{})
	want := []engine.Mount{{Volume: "agentbox-vol-cache", Path: "/cache"}, {Volume: "agentbox-vol-models", Path: "/models", ReadOnly: true}}
	if got := mountsOf(t, e, plain.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("a plain sandbox mounts: %+v", got)
	}
	if len(plain.Volumes) != 2 {
		t.Fatalf("a plain sandbox reports: %+v", plain.Volumes)
	}
	// A sandbox's own mount at a default's path takes its place: that is how
	// the shared, read-only volume gets filled.
	mustVolume(t, e.m, "own")
	writer := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "models", Path: "/models"}, {Name: "own", Path: "/own"}}})
	want = []engine.Mount{
		{Volume: "agentbox-vol-cache", Path: "/cache"},
		{Volume: "agentbox-vol-models", Path: "/models"},
		{Volume: "agentbox-vol-own", Path: "/own"},
	}
	if got := mountsOf(t, e, writer.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("a sandbox with its own mount at a default's path: %+v", got)
	}
	// A default is listed as one and cannot be deleted, even with no
	// sandbox running.
	for _, sb := range e.m.List() {
		if err := e.m.Kill(ctx, sb.ID); err != nil {
			t.Fatal(err)
		}
	}
	var inUse *InUseError
	if err := e.m.DeleteVolume(ctx, "models"); !errors.As(err, &inUse) || !strings.Contains(err.Error(), "/models") {
		t.Fatalf("deleting a default volume: %v", err)
	}
	list := volumes(t, e.m)
	if len(list) != 3 || list[0].DefaultPath != "/cache" || list[1].DefaultPath != "/models" || list[2].DefaultPath != "" {
		t.Fatalf("listed: %+v", list)
	}
	// A second start finds them there and what is in them is not touched:
	// the same volumes, not new ones.
	before, _ := e.eng.Volume(ctx, "agentbox-vol-models")
	if _, err := New(ctx, e.cfg); err != nil {
		t.Fatal(err)
	}
	after, _ := e.eng.Volume(ctx, "agentbox-vol-models")
	if !after.CreatedAt.Equal(before.CreatedAt) || len(e.eng.VolumeNames()) != 3 {
		t.Fatalf("after a second start: created %v then %v, volumes %v", before.CreatedAt, after.CreatedAt, e.eng.VolumeNames())
	}

	// Defaults are checked like any mount, and a daemon with a wrong one
	// does not start.
	for _, bad := range [][]Mount{{{Name: "Models", Path: "/models"}}, {{Name: "m", Path: "/proc"}}, {{Name: "a", Path: "/x"}, {Name: "b", Path: "/x"}}} {
		cfg := e.cfg
		cfg.DefaultVolumes = bad
		var inv *InvalidError
		if _, err := New(ctx, cfg); !errors.As(err, &inv) {
			t.Errorf("default volumes %+v: %v", bad, err)
		}
	}
	// Nor one whose name the engine has taken for a volume that is not ours.
	e.eng.AddVolume("agentbox-vol-taken", nil)
	cfg := e.cfg
	cfg.DefaultVolumes = []Mount{{Name: "taken", Path: "/t"}}
	if _, err := New(ctx, cfg); err == nil || !strings.Contains(err.Error(), "agentbox did not make") {
		t.Fatalf("a default whose name is taken: %v", err)
	}
}

func TestMaxVolumes(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, func(c *Config) { c.MaxVolumes = 2 })
	mustVolume(t, e.m, "a")
	mustVolume(t, e.m, "b")
	var limit *LimitError
	if _, err := e.m.CreateVolume(ctx, "c"); !errors.As(err, &limit) {
		t.Fatalf("a third volume: %v", err)
	}
	if err := e.m.DeleteVolume(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	mustVolume(t, e.m, "c")
	// Many at once do not slip past the limit, and one name is made once.
	e2 := setup(t, 0, func(c *Config) { c.MaxVolumes = 3 })
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e2.m.CreateVolume(ctx, []string{"x", "y", "z", "w"}[i%4]); err == nil {
				mu.Lock()
				made++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if made != 3 || len(e2.eng.VolumeNames()) != 3 {
		t.Fatalf("made %d, engine has %v", made, e2.eng.VolumeNames())
	}
}

// slowVolumes is an engine whose answer about a volume can be held up.
type slowVolumes struct {
	*enginetest.Fake
	looking chan struct{}
	carryOn chan struct{}
	once    sync.Once
}

func (s *slowVolumes) Volume(ctx context.Context, name string) (engine.Volume, error) {
	v, err := s.Fake.Volume(ctx, name)
	if s.looking != nil {
		s.once.Do(func() {
			close(s.looking)
			<-s.carryOn
		})
	}
	return v, err
}

func TestAVolumeIsNotDeletedFromUnderASandboxThatIsStarting(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	slow := &slowVolumes{Fake: e.eng}
	e.m.cfg.Engine = slow

	// A sandbox is on its way up: it has looked the volume up and not yet
	// been recorded.
	slow.looking, slow.carryOn = make(chan struct{}), make(chan struct{})
	type made struct {
		sb  Sandbox
		err error
	}
	done := make(chan made, 1)
	go func() {
		sb, err := e.m.Create(ctx, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
		done <- made{sb, err}
	}()
	<-slow.looking
	e.m.cfg.Engine = e.eng // the delete's own lookup is not held up
	var inUse *InUseError
	if err := e.m.DeleteVolume(ctx, "data"); !errors.As(err, &inUse) || !strings.Contains(err.Error(), "starting") {
		t.Fatalf("deleting the volume of a sandbox that is starting: %v", err)
	}
	close(slow.carryOn)
	got := <-done
	if got.err != nil {
		t.Fatalf("the sandbox: %v", got.err)
	}
	if len(e.eng.VolumeNames()) != 1 || len(mountsOf(t, e, got.sb.ID)) != 1 {
		t.Fatalf("the volume after both: %v", e.eng.VolumeNames())
	}
	// A create that failed no longer counts as a user.
	if err := e.m.Kill(ctx, got.sb.ID); err != nil {
		t.Fatal(err)
	}
	e.eng.SetFail("Start", errors.New("no"))
	if _, err := e.m.Create(ctx, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}}); err == nil {
		t.Fatal("the create was meant to fail")
	}
	e.eng.SetFail("Start", nil)
	if _, err := e.m.Create(ctx, CreateRequest{Snapshot: "snap_nosuch", Volumes: []Mount{{Name: "data", Path: "/data"}}}); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("a create from a snapshot that is not there: %v", err)
	}
	if err := e.m.DeleteVolume(ctx, "data"); err != nil {
		t.Fatalf("deleting it after failed creates: %v", err)
	}
}

func TestAVolumeBeingDeletedIsNotMounted(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	// The engine is in the middle of deleting it when a sandbox asks for it.
	e.m.mu.Lock()
	e.m.volDeleting["data"] = true
	e.m.mu.Unlock()
	_, err := e.m.Create(ctx, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	if !errors.Is(err, ErrVolumeNotFound) || !strings.Contains(err.Error(), "being deleted") {
		t.Fatalf("mounting a volume that is being deleted: %v", err)
	}
	e.m.mu.Lock()
	pending := len(e.m.volPending)
	delete(e.m.volDeleting, "data")
	e.m.mu.Unlock()
	if pending != 0 || len(e.eng.Containers()) != 0 {
		t.Fatalf("left behind: %d pending, %d containers", pending, len(e.eng.Containers()))
	}
	// A delete the engine refuses or fails leaves the volume usable.
	e.eng.SetFail("RemoveVolume", errors.New("disk on fire"))
	if err := e.m.DeleteVolume(ctx, "data"); err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Fatalf("a failed delete: %v", err)
	}
	e.eng.SetFail("RemoveVolume", nil)
	mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
}

func TestALeftoverContainerHoldingAVolume(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	// A container no sandbox stands for still has the volume mounted: one
	// that is on its way out, or that was started by hand.
	if _, err := e.eng.Create(ctx, engine.CreateSpec{Name: "leftover", Image: "ubuntu:24.04", Mounts: []engine.Mount{{Volume: "agentbox-vol-data", Path: "/d"}}}); err != nil {
		t.Fatal(err)
	}
	var inUse *InUseError
	if err := e.m.DeleteVolume(ctx, "data"); !errors.As(err, &inUse) || !strings.Contains(err.Error(), "being removed") {
		t.Fatalf("deleting a volume a leftover container holds: %v", err)
	}
	if len(e.eng.VolumeNames()) != 1 {
		t.Fatal("the volume went while a container had it")
	}
	// A volume that went between the look and the delete was not there.
	mustVolume(t, e.m, "brief")
	e.eng.SetFail("RemoveVolume", engine.ErrNotFound)
	if err := e.m.DeleteVolume(ctx, "brief"); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("deleting a volume that went meanwhile: %v", err)
	}
}

// slowRemoval is an engine that can be held in the middle of removing a
// volume.
type slowRemoval struct {
	*enginetest.Fake
	removing chan struct{}
	carryOn  chan struct{}
}

func (s *slowRemoval) RemoveVolume(ctx context.Context, name string) error {
	close(s.removing)
	<-s.carryOn
	return s.Fake.RemoveVolume(ctx, name)
}

func TestNoSandboxTakesUpAVolumeWhileTheEngineDeletesIt(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	slow := &slowRemoval{Fake: e.eng, removing: make(chan struct{}), carryOn: make(chan struct{})}
	e.m.cfg.Engine = slow
	done := make(chan error, 1)
	go func() { done <- e.m.DeleteVolume(ctx, "data") }()
	<-slow.removing
	// The engine still has the volume, and would mount it.
	_, err := e.m.Create(ctx, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	if !errors.Is(err, ErrVolumeNotFound) || !strings.Contains(err.Error(), "being deleted") {
		t.Fatalf("mounting a volume the engine is deleting: %v", err)
	}
	close(slow.carryOn)
	if err := <-done; err != nil {
		t.Fatalf("the delete: %v", err)
	}
	if n := len(e.eng.Containers()); n != 0 || len(e.eng.VolumeNames()) != 0 {
		t.Fatalf("left behind: %d containers, volumes %v", n, e.eng.VolumeNames())
	}
	// Once it is gone the name is free again.
	mustVolume(t, e.m, "data")
	mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
}

// backwards is an engine that lists its volumes last name first.
type backwards struct{ *enginetest.Fake }

func (b backwards) Volumes(ctx context.Context, label string) ([]engine.Volume, error) {
	out, err := b.Fake.Volumes(ctx, label)
	slices.Reverse(out)
	return out, err
}

func TestWhatAListOfVolumesSays(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	for _, name := range []string{"b", "c", "a"} {
		mustVolume(t, e.m, name)
	}
	// By name, in whatever order the engine keeps them.
	e.m.cfg.Engine = backwards{e.eng}
	names := func() (out []string) {
		for _, v := range volumes(t, e.m) {
			out = append(out, v.Name)
		}
		return out
	}
	if got := names(); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("listed as %v", got)
	}
	e.m.cfg.Engine = e.eng

	// Mounts reach the engine and the caller ordered by path, a mount
	// inside another after it, however they were given.
	sb := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "c", Path: "/z"}, {Name: "a", Path: "/a/b"}, {Name: "a", Path: "/a"}}})
	want := []engine.Mount{{Volume: "agentbox-vol-a", Path: "/a"}, {Volume: "agentbox-vol-a", Path: "/a/b"}, {Volume: "agentbox-vol-c", Path: "/z"}}
	if got := mountsOf(t, e, sb.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("mounted as %+v", got)
	}
	if !reflect.DeepEqual(mountPaths(sb.Volumes), []string{"/a", "/a/b", "/z"}) {
		t.Fatalf("reported as %+v", sb.Volumes)
	}
	// A sandbox that mounts a volume twice is named once.
	list := volumes(t, e.m)
	if !reflect.DeepEqual(list[0].Sandboxes, []string{sb.ID}) || len(list[1].Sandboxes) != 0 || !reflect.DeepEqual(list[2].Sandboxes, []string{sb.ID}) {
		t.Fatalf("users: %+v", list)
	}
	// A sandbox on its way out is no longer named, though the volume stays
	// its own until it is gone.
	e.m.mu.Lock()
	e.m.boxes[sb.ID].dying = true
	e.m.mu.Unlock()
	if list = volumes(t, e.m); len(list[0].Sandboxes) != 0 || len(list[2].Sandboxes) != 0 {
		t.Fatalf("users with the sandbox going: %+v", list)
	}
	var inUse *InUseError
	if err := e.m.DeleteVolume(ctx, "a"); !errors.As(err, &inUse) {
		t.Fatalf("deleting the volume of a sandbox that is going: %v", err)
	}
}

func TestDefaultVolumesAtStartup(t *testing.T) {
	ctx := context.Background()
	shared := []Mount{{Name: "models", Path: "/models", ReadOnly: true}, {Name: "cache", Path: "/cache"}}
	// One of the two is there already, from an earlier run: it is kept, and
	// the other is still made.
	e := setup(t, 0, nil)
	cache := mustVolume(t, e.m, "cache")
	cfg := e.cfg
	cfg.StatePath = filepath.Join(t.TempDir(), "state.json")
	cfg.DefaultVolumes = shared
	m, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	list := volumes(t, m)
	if len(list) != 2 || list[0].Name != "cache" || !list[0].CreatedAt.Equal(cache.CreatedAt) || list[1].Name != "models" {
		t.Fatalf("after a start with one of two there: %+v", list)
	}
	// An engine that cannot say whether a default is there stops the start:
	// taking that for "not there" would go on to make a new, empty one.
	e2 := setup(t, 0, nil)
	cfg = e2.cfg
	cfg.StatePath = filepath.Join(t.TempDir(), "state.json")
	cfg.DefaultVolumes = shared
	e2.eng.SetFail("Volume", errors.New("engine not answering"))
	if _, err := New(ctx, cfg); err == nil || !strings.Contains(err.Error(), "engine not answering") {
		t.Fatalf("a start with the engine not answering about a default: %v", err)
	}
	if got := e2.eng.VolumeNames(); len(got) != 0 {
		t.Fatalf("volumes made by a start that failed: %v", got)
	}
}

func TestParseMount(t *testing.T) {
	good := map[string]Mount{
		"data:/data":       {Name: "data", Path: "/data"},
		"data:/data:rw":    {Name: "data", Path: "/data"},
		"models:/m/x:ro":   {Name: "models", Path: "/m/x", ReadOnly: true},
		"a.b_c-1:/var/lib": {Name: "a.b_c-1", Path: "/var/lib"},
	}
	for in, want := range good {
		if got, err := ParseMount(in); err != nil || got != want {
			t.Errorf("%q: %+v, %v", in, got, err)
		}
	}
	// A missing name is said to be that, not a bad name.
	if _, err := ParseMount(":/data"); err == nil || !strings.Contains(err.Error(), "write it as name:/path") {
		t.Errorf("no name: %v", err)
	}
	var inv *InvalidError
	for _, in := range []string{"", "data", "data:", ":/data", "data:/data:", "data:/data:readonly", "data:/data:ro:x", "/host/path:/data", "Data:/data", "data:data", "data:/", "data:/proc"} {
		if got, err := ParseMount(in); !errors.As(err, &inv) {
			t.Errorf("%q: %+v, %v", in, got, err)
		}
	}
}

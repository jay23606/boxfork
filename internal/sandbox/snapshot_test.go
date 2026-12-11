package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/gpu"
	"boxfork/internal/guest"
)

func hasImage(e *env, ref string) bool { return slices.Contains(e.eng.Images(), ref) }

func snapshotImages(e *env) []string {
	var out []string
	for _, ref := range e.eng.Images() {
		if strings.HasPrefix(ref, snapshotRepo+":") {
			out = append(out, ref)
		}
	}
	return out
}

func TestSnapshotAndCreateFromIt(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Image: "python:3.12"})

	snap, err := e.m.Snapshot(ctx, sb.ID, map[string]string{"step": "deps installed"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(snap.ID, "snap_") || snap.SandboxID != sb.ID || snap.Image != "python:3.12" ||
		snap.Temporary || snap.Metadata["step"] != "deps installed" || !snap.CreatedAt.Equal(e.clock.Now()) {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !hasImage(e, snapshotRef(snap.ID)) {
		t.Fatalf("the snapshot's files are not on the engine: %v", e.eng.Images())
	}
	if got, err := e.m.GetSnapshot(snap.ID); err != nil || got.ID != snap.ID {
		t.Fatalf("get: %+v, %v", got, err)
	}
	if list := e.m.ListSnapshots(); len(list) != 1 || list[0].ID != snap.ID {
		t.Fatalf("list = %+v", list)
	}
	// The original carries on.
	if res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo ok"}, nil, 100); err != nil || res.Stdout != "ok\n" {
		t.Fatalf("the original after a snapshot: %+v, %v", res, err)
	}

	pulled := len(e.eng.Pulled)
	copy1, err := e.m.Create(ctx, CreateRequest{Snapshot: snap.ID})
	if err != nil {
		t.Fatal(err)
	}
	if copy1.Snapshot != snap.ID || copy1.Image != "python:3.12" || copy1.ID == sb.ID {
		t.Fatalf("sandbox from a snapshot = %+v", copy1)
	}
	var made bool
	for _, c := range e.eng.Containers() {
		if c.Spec.Labels[LabelID] == copy1.ID {
			made = c.Spec.Image == snapshotRef(snap.ID)
		}
	}
	if !made {
		t.Fatal("the new sandbox's container was not created from the snapshot's files")
	}
	if len(e.eng.Pulled) != pulled {
		t.Fatalf("a snapshot was looked for in a registry: %v", e.eng.Pulled[pulled:])
	}

	var inv *InvalidError
	if _, err := e.m.Create(ctx, CreateRequest{Snapshot: snap.ID, Image: "ubuntu:24.04"}); !errors.As(err, &inv) {
		t.Errorf("image and snapshot together: %v", err)
	}
	if _, err := e.m.Create(ctx, CreateRequest{Snapshot: "snap_nope"}); !errors.Is(err, ErrSnapshotNotFound) {
		t.Errorf("an unknown snapshot: %v", err)
	}
	if _, err := e.m.Snapshot(ctx, "sbx_nope", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("snapshot of an unknown sandbox: %v", err)
	}
	if _, err := e.m.GetSnapshot("snap_nope"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Errorf("get of an unknown snapshot: %v", err)
	}
	if n := len(e.m.List()); n != 2 {
		t.Errorf("%d sandboxes after the failed calls, want 2", n)
	}
}

func TestASnapshotInUseCannotBeDeleted(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap, err := e.m.Snapshot(ctx, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := mustCreate(t, e.m, CreateRequest{Snapshot: snap.ID})
	b := mustCreate(t, e.m, CreateRequest{Snapshot: snap.ID, Timeout: dur(10 * time.Second)})

	var inUse *InUseError
	if err := e.m.DeleteSnapshot(ctx, snap.ID); !errors.As(err, &inUse) {
		t.Fatalf("deleting a snapshot two sandboxes are built on: %v", err)
	}
	if err := e.m.Kill(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteSnapshot(ctx, snap.ID); !errors.As(err, &inUse) {
		t.Fatalf("deleting a snapshot one sandbox is built on: %v", err)
	}
	if !hasImage(e, snapshotRef(snap.ID)) {
		t.Fatal("the files went although the delete was refused")
	}
	// A sandbox that times out stops counting too.
	e.clock.Advance(time.Minute)
	if swept := e.m.Sweep(ctx); len(swept) != 1 || swept[0] != b.ID {
		t.Fatalf("swept %v", swept)
	}
	// The sandbox it was taken from does not hold it.
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatal(err)
	}
	if hasImage(e, snapshotRef(snap.ID)) || len(e.m.ListSnapshots()) != 0 {
		t.Fatalf("after the delete: images %v, snapshots %v", e.eng.Images(), e.m.ListSnapshots())
	}
	if err := e.m.DeleteSnapshot(ctx, snap.ID); !errors.Is(err, ErrSnapshotNotFound) {
		t.Errorf("a second delete: %v", err)
	}
	if _, err := e.m.Create(ctx, CreateRequest{Snapshot: snap.ID}); !errors.Is(err, ErrSnapshotNotFound) {
		t.Errorf("create from a deleted snapshot: %v", err)
	}

	// Files that cannot be deleted leave the snapshot in place.
	snap, _ = e.m.Snapshot(ctx, sb.ID, nil)
	e.eng.SetFail("RemoveImage", errors.New("engine is busy"))
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err == nil {
		t.Fatal("a delete that did not delete reported success")
	}
	if _, err := e.m.GetSnapshot(snap.ID); err != nil {
		t.Fatalf("the snapshot is gone although its files are not: %v", err)
	}
	e.eng.SetFail("RemoveImage", nil)
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatal(err)
	}
}

func TestAFailedSnapshotLeavesNothing(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})

	e.eng.SetFail("Commit", errors.New("no space left on device"))
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); err == nil {
		t.Fatal("snapshot succeeded")
	}
	e.eng.SetFail("Commit", nil)
	// The engine saved the files; the answer never arrived.
	e.eng.Lose = map[string]bool{"Commit": true}
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); err == nil {
		t.Fatal("snapshot succeeded")
	}
	if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2}); err == nil {
		t.Fatal("fork succeeded")
	}
	e.eng.Lose = nil
	if imgs := snapshotImages(e); len(imgs) != 0 {
		t.Errorf("files of failed snapshots were left behind: %v", imgs)
	}
	if n := len(e.m.ListSnapshots()); n != 0 {
		t.Errorf("%d snapshots listed", n)
	}
	if n := len(e.m.List()); n != 1 {
		t.Errorf("%d sandboxes, want only the original", n)
	}
}

func TestFork(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	off := false
	sb := mustCreate(t, e.m, CreateRequest{CPUs: 1, MemoryMB: 512, Network: &off, Metadata: map[string]string{"task": "eval"}})

	fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 3, Timeout: dur(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if len(fork.Sandboxes) != 3 {
		t.Fatalf("%d copies, want 3", len(fork.Sandboxes))
	}
	seen := map[string]bool{sb.ID: true}
	for _, c := range fork.Sandboxes {
		if seen[c.ID] {
			t.Fatalf("id %s twice", c.ID)
		}
		seen[c.ID] = true
		if c.Snapshot != fork.SnapshotID || c.CPUs != 1 || c.MemoryMB != 512 || c.Network || c.Metadata["task"] != "eval" ||
			c.Image != sb.Image || c.ExpiresAt == nil || !c.ExpiresAt.Equal(e.clock.Now().Add(time.Minute)) {
			t.Fatalf("copy = %+v", c)
		}
	}
	for _, c := range e.eng.Containers() {
		if id := c.Spec.Labels[LabelID]; id != sb.ID && c.Spec.Image != snapshotRef(fork.SnapshotID) {
			t.Fatalf("copy %s was created from %s", id, c.Spec.Image)
		}
	}
	snap, err := e.m.GetSnapshot(fork.SnapshotID)
	if err != nil || !snap.Temporary || snap.SandboxID != sb.ID {
		t.Fatalf("the fork's snapshot: %+v, %v", snap, err)
	}
	var inUse *InUseError
	if err := e.m.DeleteSnapshot(ctx, fork.SnapshotID); !errors.As(err, &inUse) {
		t.Fatalf("deleting a fork's snapshot under its copies: %v", err)
	}

	// The snapshot lives exactly as long as the copies.
	for i, c := range fork.Sandboxes {
		if !hasImage(e, snapshotRef(fork.SnapshotID)) {
			t.Fatalf("the snapshot's files went with %d copies left", 3-i)
		}
		if err := e.m.Kill(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	if imgs := snapshotImages(e); len(imgs) != 0 || len(e.m.ListSnapshots()) != 0 {
		t.Fatalf("after the last copy: images %v, snapshots %v", imgs, e.m.ListSnapshots())
	}
	if _, err := e.m.Get(sb.ID); err != nil {
		t.Fatalf("the original: %v", err)
	}

	// One copy by default; new metadata replaces the original's.
	fork, err = e.m.Fork(ctx, sb.ID, ForkRequest{Metadata: map[string]string{"attempt": "2"}})
	if err != nil || len(fork.Sandboxes) != 1 {
		t.Fatalf("default fork: %+v, %v", fork, err)
	}
	if md := fork.Sandboxes[0].Metadata; md["attempt"] != "2" || md["task"] != "" {
		t.Errorf("metadata = %v", md)
	}

	var inv *InvalidError
	before := len(e.eng.Images())
	for _, n := range []int{-1, MaxFork + 1} {
		if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: n}); !errors.As(err, &inv) {
			t.Errorf("fork of %d: %v", n, err)
		}
	}
	if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Timeout: dur(-time.Second)}); !errors.As(err, &inv) {
		t.Errorf("fork with a negative timeout: %v", err)
	}
	if _, err := e.m.Fork(ctx, "sbx_nope", ForkRequest{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("fork of an unknown sandbox: %v", err)
	}
	if len(e.eng.Images()) != before {
		t.Errorf("a refused fork saved files: %v", e.eng.Images())
	}
}

func TestForkIsAllOrNothing(t *testing.T) {
	ctx := context.Background()
	oneGPU := CreateRequest{GPU: &gpu.Request{Count: 1}}
	var unavailable *gpu.ErrUnavailable

	t.Run("not enough GPUs", func(t *testing.T) {
		e := setup(t, 2, nil)
		sb := mustCreate(t, e.m, oneGPU)
		// Each copy of a GPU sandbox needs a GPU; one is free, two are asked for.
		_, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2})
		if !errors.As(err, &unavailable) || !strings.Contains(unavailable.Reason, "set gpu to 0 for copies without a GPU") {
			t.Fatalf("fork: %v", err)
		}
		if n := len(e.m.List()); n != 1 {
			t.Fatalf("%d sandboxes after a failed fork, want only the original", n)
		}
		if n := len(e.eng.Containers()); n != 1 {
			t.Fatalf("%d containers after a failed fork", n)
		}
		if imgs := snapshotImages(e); len(imgs) != 0 || len(e.m.ListSnapshots()) != 0 {
			t.Fatalf("a failed fork left its snapshot: %v", imgs)
		}
		// The free GPU is free again.
		second := mustCreate(t, e.m, oneGPU)
		e.m.Kill(ctx, second.ID)

		// One copy fits.
		fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{})
		if err != nil || len(fork.Sandboxes[0].GPUs) != 1 || fork.Sandboxes[0].GPUs[0].UUID == sb.GPUs[0].UUID {
			t.Fatalf("fork of one: %+v, %v", fork, err)
		}
		e.m.Kill(ctx, fork.Sandboxes[0].ID)

		// Copies without a GPU need none.
		fork, err = e.m.Fork(ctx, sb.ID, ForkRequest{Count: 4, GPU: &gpu.Request{}})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range fork.Sandboxes {
			if len(c.GPUs) != 0 {
				t.Fatalf("a copy asked to have no GPU has %v", c.GPUs)
			}
		}
		for _, c := range e.eng.Containers() {
			if c.Spec.Labels[LabelID] == sb.ID {
				continue
			}
			// Set, and empty: a copy's image carries the original's labels.
			if v, ok := c.Spec.Labels[LabelGPUs]; !ok || v != "" || c.Spec.Env[gpuEnv] != "void" || c.Spec.GPU != nil {
				t.Fatalf("a copy without a GPU: labels %v, env %v, gpu %v", c.Spec.Labels, c.Spec.Env, c.Spec.GPU)
			}
		}
	})

	t.Run("a host without GPUs", func(t *testing.T) {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{})
		// Refused before any files are saved: saving would fail here.
		e.eng.SetFail("Commit", errors.New("files were saved for a fork that could never work"))
		if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{GPU: &gpu.Request{Count: 1}}); !errors.As(err, &unavailable) {
			t.Fatalf("fork: %v", err)
		}
	})

	t.Run("the sandbox limit", func(t *testing.T) {
		e := setup(t, 0, func(c *Config) { c.MaxSandboxes = 3 })
		sb := mustCreate(t, e.m, CreateRequest{})
		var limit *LimitError
		if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 3}); !errors.As(err, &limit) {
			t.Fatalf("fork over the limit: %v", err)
		}
		if n, c := len(e.m.List()), len(e.eng.Containers()); n != 1 || c != 1 {
			t.Fatalf("%d sandboxes and %d containers after a failed fork", n, c)
		}
		if imgs := snapshotImages(e); len(imgs) != 0 {
			t.Fatalf("a failed fork left its snapshot: %v", imgs)
		}
		if fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2}); err != nil || len(fork.Sandboxes) != 2 {
			t.Fatalf("fork up to the limit: %v", err)
		}
	})

	t.Run("one copy fails to start", func(t *testing.T) {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{})
		e.eng.SetFail("Start", errors.New("out of memory"))
		if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 5}); err == nil {
			t.Fatal("fork succeeded")
		}
		e.eng.SetFail("Start", nil)
		if n, c := len(e.m.List()), len(e.eng.Containers()); n != 1 || c != 1 {
			t.Fatalf("%d sandboxes and %d containers after a failed fork", n, c)
		}
		if imgs := snapshotImages(e); len(imgs) != 0 {
			t.Fatalf("a failed fork left its snapshot: %v", imgs)
		}
	})
}

func TestSnapshotsSurviveARestart(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	kept, err := e.m.Snapshot(ctx, sb.ID, map[string]string{"name": "base"})
	if err != nil {
		t.Fatal(err)
	}
	lost, _ := e.m.Snapshot(ctx, sb.ID, nil)
	fromKept := mustCreate(t, e.m, CreateRequest{Snapshot: kept.ID})
	fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2})
	if err != nil {
		t.Fatal(err)
	}
	// One snapshot's files vanish while the daemon is down.
	if err := e.eng.RemoveImage(ctx, snapshotRef(lost.ID)); err != nil {
		t.Fatal(err)
	}

	m2, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := m2.GetSnapshot(kept.ID)
	if err != nil || got.Metadata["name"] != "base" || !got.CreatedAt.Equal(kept.CreatedAt) {
		t.Fatalf("the kept snapshot after a restart: %+v, %v", got, err)
	}
	if _, err := m2.GetSnapshot(lost.ID); !errors.Is(err, ErrSnapshotNotFound) {
		t.Errorf("a snapshot without files is still listed: %v", err)
	}
	if sbx, err := m2.Get(fromKept.ID); err != nil || sbx.Snapshot != kept.ID {
		t.Fatalf("the sandbox from the snapshot: %+v, %v", sbx, err)
	}
	// Who uses what is known again.
	var inUse *InUseError
	if err := m2.DeleteSnapshot(ctx, kept.ID); !errors.As(err, &inUse) {
		t.Fatalf("delete of a snapshot in use, after a restart: %v", err)
	}
	if err := m2.DeleteSnapshot(ctx, fork.SnapshotID); !errors.As(err, &inUse) {
		t.Fatalf("delete of a fork's snapshot in use, after a restart: %v", err)
	}
	for _, c := range fork.Sandboxes {
		if err := m2.Kill(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	if hasImage(e, snapshotRef(fork.SnapshotID)) {
		t.Fatal("the fork's snapshot outlived its copies after a restart")
	}
	if !hasImage(e, snapshotRef(kept.ID)) {
		t.Fatal("the kept snapshot's files are gone")
	}
}

// A temporary snapshot whose files could not be deleted is tried again, by
// the background loop and at the next start.
func TestATemporarySnapshotIsEventuallyDeleted(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"reconcile", "restart"} {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{})
		fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{})
		if err != nil {
			t.Fatal(err)
		}
		e.eng.SetFail("RemoveImage", errors.New("engine is busy"))
		if err := e.m.Kill(ctx, fork.Sandboxes[0].ID); err != nil {
			t.Fatal(err)
		}
		if !hasImage(e, snapshotRef(fork.SnapshotID)) {
			t.Fatal("test is wrong: the files were deleted")
		}
		e.eng.SetFail("RemoveImage", nil)
		if how == "reconcile" {
			e.m.Reconcile(ctx)
		} else if _, err := New(ctx, e.cfg); err != nil {
			t.Fatal(err)
		}
		if imgs := snapshotImages(e); len(imgs) != 0 {
			t.Errorf("%s: the temporary snapshot is still there: %v", how, imgs)
		}
	}
}

func TestMaxSnapshots(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.MaxSnapshots = 1 })
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	first, err := e.m.Snapshot(ctx, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	var limit *LimitError
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); !errors.As(err, &limit) {
		t.Fatalf("a snapshot over the limit: %v", err)
	}
	if imgs := snapshotImages(e); len(imgs) != 1 {
		t.Fatalf("a refused snapshot saved files: %v", imgs)
	}
	// Forks make their own and are not held to the limit.
	if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2}); err != nil {
		t.Fatalf("fork at the snapshot limit: %v", err)
	}
	if err := e.m.DeleteSnapshot(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
		t.Fatalf("a snapshot after one was deleted: %v", err)
	}
}

// A snapshot must never be deleted from under a sandbox being created from it.
func TestDeleteAndCreateDoNotBothWin(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	for i := 0; i < 40; i++ {
		snap, err := e.m.Snapshot(ctx, sb.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var created Sandbox
		var createErr, deleteErr error
		wg.Add(2)
		go func() { defer wg.Done(); created, createErr = e.m.Create(ctx, CreateRequest{Snapshot: snap.ID}) }()
		go func() { defer wg.Done(); deleteErr = e.m.DeleteSnapshot(ctx, snap.ID) }()
		wg.Wait()
		switch {
		case createErr == nil && deleteErr == nil:
			t.Fatalf("round %d: a sandbox was created from a snapshot that was deleted meanwhile", i)
		case createErr == nil:
			if !hasImage(e, snapshotRef(snap.ID)) {
				t.Fatalf("round %d: the delete failed (%v) and the files are gone anyway", i, deleteErr)
			}
			if err := e.m.Kill(ctx, created.ID); err != nil {
				t.Fatal(err)
			}
			if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
				t.Fatal(err)
			}
		case deleteErr == nil:
			if !errors.Is(createErr, ErrSnapshotNotFound) {
				t.Fatalf("round %d: create failed with %v", i, createErr)
			}
		default:
			t.Fatalf("round %d: both failed: %v, %v", i, createErr, deleteErr)
		}
	}
	if n := len(e.m.List()); n != 1 {
		t.Fatalf("%d sandboxes left", n)
	}
}

// The engine refuses to delete an image a container was made from, but the
// manager does not lean on that: it knows itself which snapshots are in use.
func TestTheManagerItselfKnowsWhichSnapshotsAreInUse(t *testing.T) {
	e := setup(t, 0, nil)
	e.eng.RemovesImagesInUse = true
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	kept, err := e.m.Snapshot(ctx, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	user := mustCreate(t, e.m, CreateRequest{Snapshot: kept.ID})
	fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 3})
	if err != nil {
		t.Fatal(err)
	}
	var inUse *InUseError
	check := func(m *Manager, when string) {
		t.Helper()
		if err := m.DeleteSnapshot(ctx, kept.ID); !errors.As(err, &inUse) {
			t.Fatalf("%s: delete of a snapshot in use: %v", when, err)
		}
		if err := m.DeleteSnapshot(ctx, fork.SnapshotID); !errors.As(err, &inUse) {
			t.Fatalf("%s: delete of a fork's snapshot in use: %v", when, err)
		}
		if !hasImage(e, snapshotRef(kept.ID)) || !hasImage(e, snapshotRef(fork.SnapshotID)) {
			t.Fatalf("%s: files of a snapshot in use are gone: %v", when, e.eng.Images())
		}
	}
	check(e.m, "at first")
	if err := e.m.Kill(ctx, fork.Sandboxes[0].ID); err != nil {
		t.Fatal(err)
	}
	check(e.m, "with two copies left")
	if err := e.m.Kill(ctx, fork.Sandboxes[1].ID); err != nil {
		t.Fatal(err)
	}
	check(e.m, "with one copy left")

	m2, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	check(m2, "after a restart")
	m2.Reconcile(ctx)
	check(m2, "after the background loop ran")
	if err := m2.Kill(ctx, fork.Sandboxes[2].ID); err != nil {
		t.Fatal(err)
	}
	if hasImage(e, snapshotRef(fork.SnapshotID)) {
		t.Fatal("the fork's snapshot outlived its last copy")
	}
	if err := m2.Kill(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	if !hasImage(e, snapshotRef(kept.ID)) {
		t.Fatal("a kept snapshot was deleted with its last sandbox")
	}
	if err := m2.DeleteSnapshot(ctx, kept.ID); err != nil {
		t.Fatal(err)
	}
}

// While a sandbox is being removed its files are going: nothing is saved
// from it and nothing copied.
func TestNoSnapshotOfASandboxBeingRemoved(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	var snapErr, forkErr error
	ran := false
	e.eng.OnRemove = func(string) {
		if ran {
			return
		}
		ran = true
		_, snapErr = e.m.Snapshot(ctx, sb.ID, nil)
		_, forkErr = e.m.Fork(ctx, sb.ID, ForkRequest{})
	}
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("the removal hook did not run")
	}
	if !errors.Is(snapErr, ErrNotFound) || !errors.Is(forkErr, ErrNotFound) {
		t.Fatalf("snapshot: %v, fork: %v", snapErr, forkErr)
	}
	if imgs := snapshotImages(e); len(imgs) != 0 || len(e.m.List()) != 0 {
		t.Fatalf("left behind: images %v, sandboxes %v", imgs, e.m.List())
	}
}

// The engine freezes a container while it saves its files. From outside that
// looks like a pause; it is not one.
func TestASnapshotIsNotMistakenForAPause(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Minute)})

	paused := make(chan error, 1)
	var early bool
	e.eng.OnCommit = func(string) {
		// The background loop comes by while the container is frozen.
		e.m.Reconcile(ctx)
		// And the caller asks for a pause, which has to wait its turn.
		go func() { _, err := e.m.Pause(ctx, sb.ID); paused <- err }()
		select {
		case <-paused:
			early = true
		case <-time.After(100 * time.Millisecond):
		}
	}
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
		t.Fatal(err)
	}
	e.eng.OnCommit = nil
	if early {
		t.Fatal("a pause went through while the snapshot had the container frozen; the snapshot's unfreeze would undo it")
	}
	select {
	case err := <-paused:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pause never finished")
	}
	got, _ := e.m.Get(sb.ID)
	if got.State != StatePaused || !e.eng.Containers()[0].Paused {
		t.Fatalf("after the pause: record %s, container paused %v", got.State, e.eng.Containers()[0].Paused)
	}
	if _, err := e.m.Resume(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}

	// With no pause asked for, the sandbox comes out of a snapshot running.
	e.eng.OnCommit = func(string) { e.m.Reconcile(ctx) }
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
		t.Fatal(err)
	}
	got, _ = e.m.Get(sb.ID)
	if got.State != StateRunning || got.ExpiresAt == nil {
		t.Fatalf("a snapshot left the sandbox marked %s, expiry %v", got.State, got.ExpiresAt)
	}
	if res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo ok"}, nil, 100); err != nil || res.Stdout != "ok\n" {
		t.Fatalf("a command after the snapshot: %+v, %v", res, err)
	}
}

func discarded(t *testing.T, e *env) map[string]time.Time {
	t.Helper()
	b, err := os.ReadFile(e.cfg.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	var st struct{ Discarded map[string]time.Time }
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st.Discarded
}

// Files the engine saved must never be left with nothing knowing about them.
func TestNoSnapshotFilesAreEverOrphaned(t *testing.T) {
	ctx := context.Background()

	t.Run("the daemon stops while the engine is saving", func(t *testing.T) {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{})
		var midway []byte
		e.eng.OnCommit = func(string) { midway, _ = os.ReadFile(e.cfg.StatePath) }
		for _, fork := range []bool{false, true} {
			if fork {
				if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
				t.Fatal(err)
			}
			before := len(snapshotImages(e))
			// The engine finished; the daemon died before it could note it.
			if err := os.WriteFile(e.cfg.StatePath, midway, 0o600); err != nil {
				t.Fatal(err)
			}
			m2, err := New(ctx, e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(snapshotImages(e)); got != before-1 {
				t.Fatalf("fork=%v: %d snapshot images after the restart, want %d", fork, got, before-1)
			}
			if _, err := m2.Get(sb.ID); err != nil {
				t.Fatalf("the sandbox after the restart: %v", err)
			}
			e.m = m2
		}
	})

	t.Run("the engine finishes after it was given up on", func(t *testing.T) {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{})
		cid := e.eng.Containers()[0].ID
		e.eng.Lose = map[string]bool{"Commit": true}
		e.eng.SetFail("RemoveImage", errors.New("engine is busy"))
		if _, err := e.m.Snapshot(ctx, sb.ID, nil); err == nil {
			t.Fatal("snapshot succeeded")
		}
		e.eng.Lose = nil
		if len(snapshotImages(e)) != 1 {
			t.Fatal("test is wrong: the files were deleted")
		}
		// The delete that failed is tried again.
		e.eng.SetFail("RemoveImage", nil)
		e.m.Reconcile(ctx)
		if imgs := snapshotImages(e); len(imgs) != 0 {
			t.Fatalf("still there after the retry: %v", imgs)
		}
		gone := discarded(t, e)
		if len(gone) != 1 {
			t.Fatalf("discarded = %v", gone)
		}
		var ref string
		for id := range gone {
			ref = snapshotRef(id)
		}
		// The engine comes round to finishing the save, minutes later.
		e.clock.Advance(10 * time.Minute)
		e.eng.Commit(ctx, cid, ref)
		e.m.Reconcile(ctx)
		if imgs := snapshotImages(e); len(imgs) != 0 {
			t.Fatalf("files that turned up late were kept: %v", imgs)
		}
		// It is not chased for ever.
		e.clock.Advance(2 * trashGrace)
		e.m.Reconcile(ctx)
		if gone := discarded(t, e); len(gone) != 0 {
			t.Fatalf("still listed for deletion after %s: %v", 2*trashGrace, gone)
		}
	})
}

// A fork that fails takes its copies with it, even when removing them does
// not work at first, and even across a restart.
func TestAFailedForkNeverLeavesCopies(t *testing.T) {
	ctx := context.Background()
	for _, restart := range []bool{false, true} {
		e := setup(t, 4, func(c *Config) { c.MaxSandboxes = 3 })
		none := time.Duration(0)
		sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, Timeout: &none})
		// Two copies fit under the limit and the third does not; the two
		// cannot be removed, and with no timeout nothing else would.
		e.eng.SetFail("Remove", errors.New("engine is busy"))
		var limit *LimitError
		if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 3, Timeout: &none}); !errors.As(err, &limit) {
			t.Fatalf("fork: %v", err)
		}
		if n := len(e.eng.Containers()); n != 3 {
			t.Fatalf("test is wrong: %d containers", n)
		}
		// Nobody was told about the copies, and nobody can see or use them.
		if list := e.m.List(); len(list) != 1 || list[0].ID != sb.ID {
			t.Fatalf("copies of a failed fork are listed: %+v", list)
		}
		for _, c := range e.eng.Containers() {
			if id := c.Spec.Labels[LabelID]; id != sb.ID {
				if _, err := e.m.Get(id); !errors.Is(err, ErrNotFound) {
					t.Fatalf("a copy of a failed fork can be fetched: %v", err)
				}
				if _, err := e.m.Exec(ctx, id, guest.RunSpec{Cmd: "true"}); !errors.Is(err, ErrNotFound) {
					t.Fatalf("a copy of a failed fork can be used: %v", err)
				}
			}
		}
		m := e.m
		if restart {
			alloc, err := gpu.NewAllocator(ctx, prober{
				{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960}, {Index: 1, UUID: "GPU-b", Name: "NVIDIA A100", MemoryMB: 40960},
				{Index: 2, UUID: "GPU-c", Name: "NVIDIA A100", MemoryMB: 40960}, {Index: 3, UUID: "GPU-d", Name: "NVIDIA A100", MemoryMB: 40960},
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			cfg := e.cfg
			cfg.GPUs = alloc
			cfg.MaxSandboxes = 0
			if m, err = New(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if list := m.List(); len(list) != 1 {
				t.Fatalf("after a restart, copies of an unfinished fork are listed: %+v", list)
			}
		}
		m.Sweep(ctx)
		if n := len(e.eng.Containers()); n != 3 {
			t.Fatalf("test is wrong: %d containers while removal fails", n)
		}
		e.eng.SetFail("Remove", nil)
		m.Sweep(ctx)
		if n := len(e.eng.Containers()); n != 1 {
			t.Fatalf("restart=%v: %d containers left, want only the original", restart, n)
		}
		if imgs := snapshotImages(e); len(imgs) != 0 {
			t.Fatalf("restart=%v: the fork's snapshot is still there: %v", restart, imgs)
		}
		if restart {
			// All three other GPUs are free again.
			for i := 0; i < 3; i++ {
				if _, err := m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); err != nil {
					t.Fatalf("GPU %d was not given back: %v", i, err)
				}
			}
		}
	}
}

func TestASandboxCannotBeStartedFromASnapshotsImageByName(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap, err := e.m.Snapshot(ctx, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	tag := strings.TrimPrefix(snap.ID, "snap_")
	var inv *InvalidError
	for _, ref := range []string{
		snapshotRef(snap.ID), "docker.io/library/boxfork-snapshot:" + tag, "localhost/boxfork-snapshot:" + tag,
		"boxfork-snapshot", "boxfork-snapshot@sha256:abc",
	} {
		if _, err := e.m.Create(ctx, CreateRequest{Image: ref}); !errors.As(err, &inv) {
			t.Errorf("image %q: %v", ref, err)
		}
	}
	for _, ref := range []string{"boxfork-snapshot-tools:1", "me/boxfork-snapshot/app:1"} {
		if isSnapshotImage(ref) {
			t.Errorf("%q was taken for a snapshot's image", ref)
		}
	}
}

func TestASnapshotWhoseFilesAreGone(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap, _ := e.m.Snapshot(ctx, sb.ID, nil)
	if err := e.eng.RemoveImage(ctx, snapshotRef(snap.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Create(ctx, CreateRequest{Snapshot: snap.ID}); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("create from a snapshot without files: %v", err)
	}
	if list := e.m.ListSnapshots(); len(list) != 0 {
		t.Fatalf("a snapshot without files is still listed: %+v", list)
	}
	if n := len(e.m.List()); n != 1 {
		t.Fatalf("%d sandboxes", n)
	}
}

// scriptedHelper answers file requests the way a runtime would that keeps a
// container's file changes to itself: writing works, the container that
// wrote can see what it wrote, and a container made from the saved files
// cannot.
func scriptedHelper(t *testing.T, e *env, seen *[]string) func(string, engine.ExecSpec) *engine.ExecStream {
	return func(id string, spec engine.ExecSpec) *engine.ExecStream {
		if len(spec.Argv) != 3 || spec.Argv[1] != "fs" {
			return nil
		}
		raw, err := base64.RawURLEncoding.DecodeString(spec.Argv[2])
		if err != nil {
			t.Error(err)
			return nil
		}
		var req guest.FSSpec
		json.Unmarshal(raw, &req)
		*seen = append(*seen, req.Op)
		fromSaved := false
		for _, c := range e.eng.Containers() {
			if c.ID == id {
				fromSaved = strings.HasPrefix(c.Spec.Image, snapshotRepo+":")
			}
		}
		answer := `{"ok":true}`
		if req.Op == "stat" && fromSaved {
			answer = `{"ok":false,"code":"not_found","message":"no such file or directory"}`
		}
		return &engine.ExecStream{Stdin: io.Discard, Stdout: strings.NewReader(answer + "\n"), Stderr: func() string { return "" }, Closer: io.NopCloser(nil)}
	}
}

// On Kubernetes the helper's directory is a volume of the pod, so a saved
// copy of a container does not hold what was written there. The check must
// still see the files a sandbox writes to its own filesystem.
func TestCheckSnapshotsWhereTheHelperIsOnAVolume(t *testing.T) {
	e := setup(t, 0, nil)
	helperDir := guest.Path[:strings.LastIndex(guest.Path, "/")+1]
	written := map[string]bool{}
	e.eng.ExecIn = func(id string, spec engine.ExecSpec) *engine.ExecStream {
		if len(spec.Argv) != 3 || spec.Argv[1] != "fs" {
			return nil
		}
		raw, err := base64.RawURLEncoding.DecodeString(spec.Argv[2])
		if err != nil {
			t.Error(err)
			return nil
		}
		var req guest.FSSpec
		json.Unmarshal(raw, &req)
		fromSaved := false
		for _, c := range e.eng.Containers() {
			if c.ID == id {
				fromSaved = strings.HasPrefix(c.Spec.Image, snapshotRepo+":")
			}
		}
		answer := `{"ok":true}`
		switch {
		case req.Op == "mkdir" && !fromSaved:
			written[req.Path] = true
		case req.Op == "stat" && fromSaved && (!written[req.Path] || strings.HasPrefix(req.Path, helperDir)):
			answer = `{"ok":false,"code":"not_found","message":"no such file or directory"}`
		}
		return &engine.ExecStream{Stdin: io.Discard, Stdout: strings.NewReader(answer + "\n"), Stderr: func() string { return "" }, Closer: io.NopCloser(nil)}
	}
	if why := e.m.CheckSnapshots(context.Background()); why != "" {
		t.Fatalf("check: %s", why)
	}
}

func TestCheckSnapshots(t *testing.T) {
	ctx := context.Background()
	old := snapshotCheckDir
	snapshotCheckDir = t.TempDir()
	t.Cleanup(func() { snapshotCheckDir = old })
	clean := func(t *testing.T, e *env, sandboxes int) {
		t.Helper()
		e.m.Reconcile(ctx)
		if n := len(e.eng.Containers()); n != sandboxes {
			t.Errorf("%d containers after the check, want %d", n, sandboxes)
		}
		if imgs := snapshotImages(e); len(imgs) != 0 {
			t.Errorf("the check left files: %v", imgs)
		}
	}

	t.Run("snapshots hold what was written", func(t *testing.T) {
		e := setup(t, 0, nil)
		if why := e.m.CheckSnapshots(ctx); why != "" {
			t.Fatalf("check: %s", why)
		}
		clean(t, e, 0)
		sb := mustCreate(t, e.m, CreateRequest{})
		if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("snapshots come out empty", func(t *testing.T) {
		e := setup(t, 0, func(c *Config) { c.Runtime = "runsc" })
		e.eng.Runtimes = []string{"runc", "runsc"}
		sb := mustCreate(t, e.m, CreateRequest{})
		var ops []string
		e.eng.ExecIn = scriptedHelper(t, e, &ops)
		why := e.m.CheckSnapshots(ctx)
		e.eng.ExecIn = nil
		if !strings.Contains(why, "missing from a snapshot") || !strings.Contains(why, "--overlay2=none") {
			t.Fatalf("check: %q", why)
		}
		if !slices.Equal(ops, []string{"mkdir", "stat"}) {
			t.Fatalf("the check did %v", ops)
		}
		for _, c := range e.eng.Containers() {
			if c.Spec.Labels[LabelID] == "check" {
				t.Fatalf("a trial container is left: %+v", c.Spec)
			}
		}
		clean(t, e, 1)
		// Refused, not handed out empty.
		var unsupported *UnsupportedError
		if _, err := e.m.Snapshot(ctx, sb.ID, nil); !errors.As(err, &unsupported) {
			t.Fatalf("snapshot: %v", err)
		}
		if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{}); !errors.As(err, &unsupported) {
			t.Fatalf("fork: %v", err)
		}
		clean(t, e, 1)
		// A later check that passes switches them back on.
		if why := e.m.CheckSnapshots(ctx); why != "" {
			t.Fatalf("second check: %s", why)
		}
		if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the trial copy really is made from the saved files", func(t *testing.T) {
		e := setup(t, 0, nil)
		if why := e.m.CheckSnapshots(ctx); why != "" {
			t.Fatal(why)
		}
		pulled := e.eng.Pulled
		if len(pulled) != 1 || pulled[0] != "ubuntu:24.04" {
			t.Fatalf("pulled %v", pulled)
		}
	})

	t.Run("the engine cannot save or start", func(t *testing.T) {
		for _, op := range []string{"Commit", "Start", "Create", "Exec"} {
			e := setup(t, 0, nil)
			e.eng.SetFail(op, errors.New("not supported here"))
			why := e.m.CheckSnapshots(ctx)
			e.eng.SetFail(op, nil)
			if !strings.Contains(why, "not supported here") {
				t.Errorf("%s fails: check says %q", op, why)
			}
			clean(t, e, 0)
		}
	})
}

// A record without a GPU request gives its copy the count only.
// The test removes the request from the state file to make this record.
func TestForkOfARecordWithoutAGPURequestKeepsTheCount(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	alloc, err := gpu.NewAllocator(ctx, prober{
		{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960},
		{Index: 1, UUID: "GPU-b", Name: "NVIDIA T4", MemoryMB: 16384},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.cfg
	cfg.GPUs = alloc
	if e.m, err = New(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1, Model: "A100", MinMemoryMB: 16384}})
	if len(sb.GPUs) != 1 || sb.GPUs[0].UUID != "GPU-a" {
		t.Fatalf("original GPUs: %+v", sb.GPUs)
	}
	// Remove the request to model a state file without a GPU request.
	b, err := os.ReadFile(cfg.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	boxes, _ := st["sandboxes"].([]any)
	for _, s := range boxes {
		if rec, ok := s.(map[string]any); ok {
			delete(rec, "gpu_request")
		}
	}
	if b, err = json.Marshal(st); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.StatePath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if e.m, err = New(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range fork.Sandboxes {
		if len(c.GPUs) != 1 || c.GPUs[0].UUID != "GPU-b" {
			t.Fatalf("copy has GPUs %+v, want the count only: GPU-b", c.GPUs)
		}
	}
}

func TestForkExplainsAnUnavailableInheritedGPURequest(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	alloc, err := gpu.NewAllocator(ctx, prober{
		{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960},
		{Index: 1, UUID: "GPU-b", Name: "NVIDIA T4", MemoryMB: 16384},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.cfg
	cfg.GPUs = alloc
	if e.m, err = New(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1, Model: "A100", MinMemoryMB: 16384}})
	if len(sb.GPUs) != 1 || sb.GPUs[0].UUID != "GPU-a" {
		t.Fatalf("original GPUs: %+v", sb.GPUs)
	}
	_, err = e.m.Fork(ctx, sb.ID, ForkRequest{Count: 1})
	if err == nil {
		t.Fatal("fork succeeded with only a free GPU that did not match the original request")
	}
	if !strings.Contains(err.Error(), "copies inherit the model and minimum memory of the original GPU request") ||
		!strings.Contains(err.Error(), "set gpu to a count without a model or memory requirement to use any free GPU") {
		t.Fatalf("fork error %q does not explain the inherited request and override", err)
	}
}

// A copy asks for the model and minimum memory of its original, not only
// for the count: the lowest free GPU is a T4 and a small A100.
func TestForkKeepsGPURequest(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	alloc, err := gpu.NewAllocator(ctx, prober{
		{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960},
		{Index: 1, UUID: "GPU-b", Name: "NVIDIA T4", MemoryMB: 16384},
		{Index: 2, UUID: "GPU-c", Name: "NVIDIA A100", MemoryMB: 8192},
		{Index: 3, UUID: "GPU-d", Name: "NVIDIA A100", MemoryMB: 40960},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.cfg
	cfg.GPUs = alloc
	if e.m, err = New(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1, Model: "A100", MinMemoryMB: 16384}})
	if len(sb.GPUs) != 1 || sb.GPUs[0].UUID != "GPU-a" {
		t.Fatalf("original GPUs: %+v", sb.GPUs)
	}
	fork, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range fork.Sandboxes {
		if len(c.GPUs) != 1 {
			t.Fatalf("copy has %d GPUs, want 1", len(c.GPUs))
		}
		if g := c.GPUs[0]; !strings.Contains(strings.ToLower(g.Name), "a100") || g.MemoryMB < 16384 {
			t.Fatalf("copy has GPU %s (%s, %d MB); want an A100 with at least 16384 MB", g.UUID, g.Name, g.MemoryMB)
		}
	}
}

package kubeengine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"boxfork/internal/engine"
	"boxfork/operator/api/v1alpha1"
)

const registryImage = "localhost:30500/boxfork/boxfork-snapshot:snap-abc@sha256:0123"

// fakeAgent stands in for the node agent: it saves each new SandboxSnapshot
// as fail says, and lets each deleted one go, until stopped.
type fakeAgent struct {
	mu      sync.Mutex
	fail    string
	deleted []string
}

func (b *bed) runAgent(a *fakeAgent) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	b.t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			var list v1alpha1.SandboxSnapshotList
			if err := b.c.List(ctx, &list, client.InNamespace(ns)); err == nil {
				for i := range list.Items {
					a.handle(ctx, b.c, &list.Items[i])
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

func (a *fakeAgent) handle(ctx context.Context, c client.Client, s *v1alpha1.SandboxSnapshot) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !s.DeletionTimestamp.IsZero() {
		if controllerutil.RemoveFinalizer(s, v1alpha1.FinalizerImage) && c.Update(ctx, s) == nil {
			a.deleted = append(a.deleted, s.Name)
		}
		return
	}
	if s.Status.Phase != "" {
		return
	}
	if controllerutil.AddFinalizer(s, v1alpha1.FinalizerImage) {
		if c.Update(ctx, s) != nil {
			return
		}
	}
	s.Status.NodeName = "node-a"
	if a.fail != "" {
		s.Status.Phase, s.Status.Message = v1alpha1.SnapshotFailed, a.fail
	} else {
		s.Status.Phase, s.Status.Image, s.Status.Layers = v1alpha1.SnapshotReady, registryImage, 3
	}
	_ = c.Status().Update(ctx, s)
}

func (b *bed) withSnapshots() {
	b.e.cfg.Snapshots = true
	b.e.cfg.SaveTimeout = time.Second
}

func (b *bed) running(name string) string {
	b.t.Helper()
	id, err := b.e.Create(ctx, spec(name))
	if err != nil {
		b.t.Fatal(err)
	}
	if err := b.e.Start(ctx, id); err != nil {
		b.t.Fatal(err)
	}
	return id
}

func (b *bed) getSnapshot(name string) (*v1alpha1.SandboxSnapshot, error) {
	var s v1alpha1.SandboxSnapshot
	err := b.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &s)
	return &s, err
}

// The manager's snapshot, restore and delete, through the engine: the files
// go to the registry by the node agent, and a sandbox starts from them on
// whatever node its pod lands on.
func TestASnapshotIsSavedInTheRegistryAndStartsAnywhere(t *testing.T) {
	b := newBed(t, nil)
	b.withSnapshots()
	a := &fakeAgent{}
	b.runAgent(a)
	id := b.running("boxfork-sbx_one")

	if err := b.e.Commit(ctx, id, "boxfork-snapshot:abc"); err != nil {
		t.Fatal(err)
	}
	s, err := b.getSnapshot("snap-abc")
	if err != nil {
		t.Fatal(err)
	}
	if s.Spec.Sandbox != id || !b.e.ours(s.Labels) {
		t.Fatalf("SandboxSnapshot: %+v", s.ObjectMeta)
	}
	img, err := b.e.LocalImage(ctx, "boxfork-snapshot:abc")
	if err != nil || img.ID != registryImage || img.Layers != 3 || img.OS != "linux" || img.Arch == "" {
		t.Fatalf("image %+v: %v", img, err)
	}
	// The answer to the commit may have been lost: asked again, it is the same.
	if err := b.e.Commit(ctx, id, "boxfork-snapshot:abc"); err != nil {
		t.Fatalf("commit again: %v", err)
	}

	restore := spec("boxfork-sbx_two")
	restore.Image = "boxfork-snapshot:abc"
	id2, err := b.e.Create(ctx, restore)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.sandbox(id2).Spec.Image; got != registryImage {
		t.Fatalf("restored from %q", got)
	}

	if err := b.e.RemoveImage(ctx, "boxfork-snapshot:abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.getSnapshot("snap-abc"); !apierrors.IsNotFound(err) {
		t.Fatalf("still there: %v", err)
	}
	a.mu.Lock()
	deleted := slices.Clone(a.deleted)
	a.mu.Unlock()
	if !slices.Equal(deleted, []string{"snap-abc"}) {
		t.Fatalf("the agent deleted %v", deleted)
	}
	if _, err := b.e.LocalImage(ctx, "boxfork-snapshot:abc"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("gone, but found: %v", err)
	}
	restore.Name = "boxfork-sbx_three"
	if _, err := b.e.Create(ctx, restore); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("restore from a deleted snapshot: %v", err)
	}
	if err := b.e.RemoveImage(ctx, "boxfork-snapshot:abc"); err != nil {
		t.Fatalf("a missing image is no error: %v", err)
	}
}

func TestASaveTheAgentCouldNotMakeIsAnError(t *testing.T) {
	b := newBed(t, nil)
	b.withSnapshots()
	b.runAgent(&fakeAgent{fail: "the diff service failed"})
	id := b.running("boxfork-sbx_one")
	err := b.e.Commit(ctx, id, "boxfork-snapshot:abc")
	if err == nil || !strings.Contains(err.Error(), "the diff service failed") {
		t.Fatalf("commit: %v", err)
	}
	if _, err := b.e.LocalImage(ctx, "boxfork-snapshot:abc"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("a failed snapshot is found: %v", err)
	}
	// The manager deletes the files of a failed snapshot like any other.
	if err := b.e.RemoveImage(ctx, "boxfork-snapshot:abc"); err != nil {
		t.Fatal(err)
	}
}

func TestWithoutANodeAgentACommitSaysSo(t *testing.T) {
	b := newBed(t, nil)
	b.withSnapshots()
	b.e.cfg.SaveTimeout = 50 * time.Millisecond
	id := b.running("boxfork-sbx_one")
	err := b.e.Commit(ctx, id, "boxfork-snapshot:abc")
	if err == nil || !strings.Contains(err.Error(), "node agent") {
		t.Fatalf("commit: %v", err)
	}
}

// What another release, or kubectl, made is not this API service's: it
// finds no image in it, deletes nothing of it, and does not take its name.
func TestAnotherReleasesSnapshotIsLeftAlone(t *testing.T) {
	theirs := &v1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-abc", Namespace: ns, Labels: map[string]string{
			v1alpha1.LabelCreatedBy: v1alpha1.CreatedByAPI, v1alpha1.LabelRelease: "other",
		}},
		Spec:   v1alpha1.SandboxSnapshotSpec{Sandbox: "theirs"},
		Status: v1alpha1.SandboxSnapshotStatus{Phase: v1alpha1.SnapshotReady, Image: registryImage},
	}
	b := newBed(t, nil, theirs)
	b.withSnapshots()
	if _, err := b.e.LocalImage(ctx, "boxfork-snapshot:abc"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("found: %v", err)
	}
	if err := b.e.RemoveImage(ctx, "boxfork-snapshot:abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.getSnapshot("snap-abc"); err != nil {
		t.Fatalf("deleted: %v", err)
	}
	id := b.running("boxfork-sbx_one")
	if err := b.e.Commit(ctx, id, "boxfork-snapshot:abc"); err == nil || !strings.Contains(err.Error(), "exists already") {
		t.Fatalf("commit over it: %v", err)
	}
	restore := spec("boxfork-sbx_two")
	restore.Image = "boxfork-snapshot:abc"
	if _, err := b.e.Create(ctx, restore); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("restore from it: %v", err)
	}
}

func TestOnlySnapshotImagesAreSavedAndFound(t *testing.T) {
	b := newBed(t, nil)
	b.withSnapshots()
	id := b.running("boxfork-sbx_one")
	if err := b.e.Commit(ctx, id, "my-image:latest"); err == nil {
		t.Fatal("saved as any image")
	}
	if _, err := b.e.LocalImage(ctx, "ubuntu:24.04"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("local image: %v", err)
	}
	if err := b.e.RemoveImage(ctx, "ubuntu:24.04"); err != nil {
		t.Fatal(err)
	}
	if err := b.e.Commit(ctx, "missing", "boxfork-snapshot:abc"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("commit of a missing sandbox: %v", err)
	}
}

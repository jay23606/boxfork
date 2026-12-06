package kubeengine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"boxfork/internal/engine"
	"boxfork/operator/api/v1alpha1"
)

// The manager names the files of a snapshot as a local image,
// boxfork-snapshot:<tag>. On Kubernetes they are a SandboxSnapshot, which
// the node agent of the sandbox's node saves as an image in the cluster's
// registry. A pod starts from that image, by its digest, on any node.

// snapshotName is the name of the SandboxSnapshot for a snapshot's image
// name, and false for any other image.
func snapshotName(ref string) (string, bool) {
	tag, ok := strings.CutPrefix(ref, v1alpha1.SnapshotRepository+":")
	if !ok || tag == "" {
		return "", false
	}
	return objectName("snap-" + tag), true
}

// snapshot reads one of this release's SandboxSnapshots. Another's, or one
// made some other way, is not found.
func (e *Engine) snapshot(ctx context.Context, name string) (*v1alpha1.SandboxSnapshot, error) {
	var s v1alpha1.SandboxSnapshot
	if err := e.cfg.Client.Get(ctx, types.NamespacedName{Namespace: e.cfg.Namespace, Name: name}, &s); err != nil {
		return nil, notFound(err)
	}
	if !e.ours(s.Labels) {
		return nil, fmt.Errorf("%w: the SandboxSnapshot %s is not this API service's", engine.ErrNotFound, name)
	}
	return &s, nil
}

// savedImage is the image in the registry that holds a snapshot's files.
func (e *Engine) savedImage(ctx context.Context, ref string) (*v1alpha1.SandboxSnapshot, error) {
	name, _ := snapshotName(ref)
	s, err := e.snapshot(ctx, name)
	if err != nil {
		return nil, err
	}
	if s.Status.Phase != v1alpha1.SnapshotReady || s.Status.Image == "" || !s.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("%w: the files of %s are not saved (SandboxSnapshot %s: %s %s)", engine.ErrNotFound, ref, name, s.Status.Phase, s.Status.Message)
	}
	return s, nil
}

// LocalImage finds the images of snapshots, as SandboxSnapshots whose files
// are in the registry. It finds no other: the engine keeps no images of its
// own.
func (e *Engine) LocalImage(ctx context.Context, ref string) (engine.Image, error) {
	if _, ok := snapshotName(ref); !ok {
		return engine.Image{}, fmt.Errorf("%w: image %s: the Kubernetes engine keeps no images of its own", engine.ErrNotFound, ref)
	}
	s, err := e.savedImage(ctx, ref)
	if err != nil {
		return engine.Image{}, err
	}
	// The paths the image keeps in volumes of its own are not known here:
	// the kubelet reads the image, not the engine.
	return engine.Image{ID: s.Status.Image, Arch: runtime.GOARCH, OS: "linux", Layers: int(s.Status.Layers)}, nil
}

// Commit makes a SandboxSnapshot of the sandbox and waits until the node
// agent of its node has saved its files in the registry, or has failed to.
func (e *Engine) Commit(ctx context.Context, id, ref string) error {
	if !e.cfg.Snapshots {
		return unsupported("saving a sandbox's files (snapshot, fork and suspend), which needs the node agent and a registry,")
	}
	name, ok := snapshotName(ref)
	if !ok {
		return fmt.Errorf("kubeengine: a sandbox's files are saved only as %s:<tag>, not as %s", v1alpha1.SnapshotRepository, ref)
	}
	sb, err := e.get(ctx, id)
	if err != nil {
		return err
	}
	snap := &v1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.cfg.Namespace, Labels: e.ourLabels()},
		Spec:       v1alpha1.SandboxSnapshotSpec{Sandbox: sb.Name},
	}
	err = e.cfg.Client.Create(ctx, snap)
	if apierrors.IsAlreadyExists(err) {
		// The answer to an earlier commit of this very snapshot may have been
		// lost. Anything else of that name is not this snapshot.
		old, gerr := e.snapshot(ctx, name)
		if gerr != nil || old.Spec.Sandbox != sb.Name || !old.DeletionTimestamp.IsZero() {
			return fmt.Errorf("a SandboxSnapshot named %s exists already", name)
		}
		err = nil
	}
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, e.cfg.SaveTimeout)
	defer cancel()
	tick := time.NewTicker(e.cfg.Poll)
	defer tick.Stop()
	for {
		s, err := e.snapshot(ctx, name)
		if err != nil {
			return err
		}
		switch s.Status.Phase {
		case v1alpha1.SnapshotReady:
			return nil
		case v1alpha1.SnapshotFailed:
			return fmt.Errorf("the node agent could not save the sandbox's files: %s", s.Status.Message)
		}
		select {
		case <-ctx.Done():
			why := "no node agent took it up: is the boxfork node agent running on node " + sb.Status.NodeName + "?"
			if s.Status.Phase == v1alpha1.SnapshotPending {
				why = "the node agent of " + s.Status.NodeName + " is still saving them: " + s.Status.Message
			}
			return fmt.Errorf("the sandbox's files were not saved in time (SandboxSnapshot %s): %s", name, why)
		case <-tick.C:
		}
	}
}

// RemoveImage deletes the SandboxSnapshot of a snapshot and waits until it
// is gone, which is after the node agent deleted its image from the
// registry. A snapshot that is not there is not an error.
func (e *Engine) RemoveImage(ctx context.Context, ref string) error {
	name, ok := snapshotName(ref)
	if !ok {
		// The engine never made any other image.
		return nil
	}
	s, err := e.snapshot(ctx, name)
	if errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	err = e.cfg.Client.Delete(ctx, s)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	tick := time.NewTicker(e.cfg.Poll)
	defer tick.Stop()
	for {
		cur, err := e.snapshot(ctx, name)
		if errors.Is(err, engine.ErrNotFound) || (err == nil && cur.UID != s.UID) {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			why := cur.Status.Message
			if why == "" {
				why = "is the boxfork node agent running?"
			}
			return fmt.Errorf("the image of the SandboxSnapshot %s is not deleted from the registry yet: %s", name, why)
		case <-tick.C:
		}
	}
}

// image is what a sandbox's pod runs: the image the manager names, or for a
// snapshot's files the image in the registry that holds them, by digest.
func (e *Engine) image(ctx context.Context, ref string) (string, error) {
	if _, ok := snapshotName(ref); !ok {
		return ref, nil
	}
	s, err := e.savedImage(ctx, ref)
	if err != nil {
		return "", err
	}
	return s.Status.Image, nil
}

// Package agent is the node agent: on each node it saves the files of the
// sandboxes there as images in a registry, for the SandboxSnapshots that
// name them, and deletes those images when their SandboxSnapshot goes.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"boxfork/operator/api/v1alpha1"
	"boxfork/operator/internal/registry"
)

// Saver saves the files of a container of this node.
type Saver interface {
	// Save freezes the container while it reads its files, and returns them
	// as an image: the one the container started from, and one layer more.
	Save(ctx context.Context, req Request) (*Image, error)
}

// Request is one save.
type Request struct {
	// Container is the ID of the container in containerd.
	Container string
	// ImageID is the image the container started from, as the kubelet
	// reports it in the pod's status: name@digest, or the digest of its
	// config. The image's tag can name another image on the node by now.
	ImageID string
	// Created is when the new image says it was made: when its
	// SandboxSnapshot was. A second save of the same files then gives the
	// same image, and the registry keeps no manifest of the first that no
	// tag names.
	Created time.Time
}

// Registry is where the saved images go.
type Registry interface {
	HasBlob(ctx context.Context, repo, digest string) (bool, error)
	PushBlob(ctx context.Context, repo, digest string, size int64, r io.Reader) error
	PutManifest(ctx context.Context, repo, tag, mediaType string, body []byte) (string, error)
	ManifestDigest(ctx context.Context, repo, ref string, accept ...string) (string, error)
	DeleteManifest(ctx context.Context, repo, digest string) error
}

var _ Registry = (*registry.Client)(nil)

// manifestTypes are the manifests a saved image can have.
var manifestTypes = []string{
	"application/vnd.oci.image.manifest.v1+json", dockerManifest,
	"application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json",
}

// waitPod is how soon a SandboxSnapshot of a Sandbox whose pod does not run
// yet is looked at again.
const waitPod = 2 * time.Second

// Agent reconciles SandboxSnapshots on one node.
type Agent struct {
	// Client reads SandboxSnapshots from the cache and writes them.
	Client client.Client
	// APIReader reads Sandboxes and pods from the API server: the agent
	// needs no cache of them, and only the right to get one.
	APIReader client.Reader
	// Node is the node the agent runs on. It saves only the sandboxes whose
	// pod runs there.
	Node   string
	Saver  Saver
	Remote Registry
	// Pull is the registry, and a path in it, as the nodes pull from it:
	// the start of the name of each saved image, such as localhost:30500
	// or registry.example.com/boxfork.
	Pull string
	// Release, when set, is the release of the chart the agent is part of.
	// It leaves alone the SandboxSnapshots labelled for another release.
	Release string
	// Grace is how long the agent waits before it deletes the image of a
	// SandboxSnapshot that the agent of another node saved: that agent does
	// it at once, and this one only if that one is gone.
	Grace time.Duration
	Log   *slog.Logger
	Now   func() time.Time
}

// SetupWithManager runs the agent on the SandboxSnapshots of the manager's
// cache.
func (a *Agent) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("sandboxsnapshot-agent").
		For(&v1alpha1.SandboxSnapshot{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 2}).
		Complete(a)
}

// repo is the repository of a namespace's snapshots in the registry, and
// the name of its images as the nodes pull them.
func (a *Agent) repo(namespace string) (repo, name string) {
	name = strings.TrimSuffix(a.Pull, "/") + "/" + namespace + "/" + v1alpha1.SnapshotRepository
	_, repo, _ = strings.Cut(name, "/")
	return repo, name
}

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Reconcile saves the files of a SandboxSnapshot's Sandbox, if its pod runs
// on this node and they are not saved yet, and deletes its image when it is
// being deleted. It works from what exists, so a second run, or a run after
// a crash at any point, comes to the same end.
func (a *Agent) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var snap v1alpha1.SandboxSnapshot
	if err := a.Client.Get(ctx, req.NamespacedName, &snap); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if rel, ok := snap.Labels[v1alpha1.LabelRelease]; ok && a.Release != "" && rel != a.Release {
		return ctrl.Result{}, nil
	}
	if !snap.DeletionTimestamp.IsZero() {
		return a.forget(ctx, &snap)
	}
	if snap.Status.Phase.Done() || (snap.Status.NodeName != "" && snap.Status.NodeName != a.Node) {
		return ctrl.Result{}, nil
	}
	// A save that started and did not end: the agent was killed or evicted
	// in it. A second try would likely stop the same way, again and again.
	if snap.Status.Attempts > 0 {
		return ctrl.Result{}, a.finish(ctx, &snap, v1alpha1.SnapshotFailed, fmt.Sprintf(
			"the save of the files on node %s started and did not end: the node agent stopped in it, as when it is killed or evicted. Make a new snapshot", a.Node))
	}
	pod, save, why, err := a.podOf(ctx, &snap)
	switch {
	case err != nil:
		return ctrl.Result{}, err
	case why != "":
		// Any agent may say so: each sees the same, and the first write wins.
		return ctrl.Result{}, a.finish(ctx, &snap, v1alpha1.SnapshotFailed, why)
	case pod == nil:
		return ctrl.Result{RequeueAfter: waitPod}, nil
	case pod.Spec.NodeName != a.Node:
		return ctrl.Result{}, nil
	}

	// From here the registry may get an image of it: the finalizer keeps the
	// SandboxSnapshot until that is deleted, and the node is written down
	// before anything is saved, so the agent that deletes it is known.
	if controllerutil.AddFinalizer(&snap, v1alpha1.FinalizerImage) {
		if err := a.Client.Update(ctx, &snap); err != nil {
			return requeueOnConflict(err)
		}
	}
	snap.Status.Phase = snap.Status.Phase.Next(v1alpha1.SnapshotPending)
	snap.Status.NodeName = a.Node
	snap.Status.Attempts++
	snap.Status.Message = "saving the files of the sandbox on node " + a.Node
	if err := a.Client.Status().Update(ctx, &snap); err != nil {
		return requeueOnConflict(err)
	}

	// A save that started ends, also when the agent is told to stop, as in
	// a rolling update of its DaemonSet: the manager waits for it, and the
	// snapshot is not left for the next agent to fail. A move to another
	// node waits for this save.
	ctx = context.WithoutCancel(ctx)
	start := a.now()
	save.Created = snap.CreationTimestamp.Time
	img, err := a.Saver.Save(ctx, save)
	if err != nil {
		return ctrl.Result{}, a.finish(ctx, &snap, v1alpha1.SnapshotFailed, "saving the files of the sandbox: "+err.Error())
	}
	defer img.Release()
	saved := a.now()
	repo, name := a.repo(snap.Namespace)
	digest, err := push(ctx, a.Remote, repo, snap.Name, img)
	if err != nil {
		return ctrl.Result{}, a.finish(ctx, &snap, v1alpha1.SnapshotFailed, "putting the files in the registry: "+err.Error())
	}
	snap.Status.Image = name + ":" + snap.Name + "@" + digest
	snap.Status.SourceImage = img.Base
	snap.Status.Layers = int32(img.Layers())
	snap.Status.Size = img.Size
	a.Log.Info("snapshot saved", "snapshot", req.NamespacedName.String(), "sandbox", snap.Spec.Sandbox, "image", snap.Status.Image,
		"layer_bytes", img.Size, "save_ms", saved.Sub(start).Milliseconds(), "push_ms", a.now().Sub(saved).Milliseconds())
	return ctrl.Result{}, a.finish(ctx, &snap, v1alpha1.SnapshotReady, "")
}

// podOf finds the running pod of a SandboxSnapshot's Sandbox, and the
// container to save in it. It returns why the Sandbox's files cannot be
// saved when they never can, and no pod while its pod does not run yet.
func (a *Agent) podOf(ctx context.Context, snap *v1alpha1.SandboxSnapshot) (*corev1.Pod, Request, string, error) {
	key := types.NamespacedName{Namespace: snap.Namespace, Name: snap.Spec.Sandbox}
	var sb v1alpha1.Sandbox
	if err := a.APIReader.Get(ctx, key, &sb); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, Request{}, "there is no Sandbox named " + key.Name, nil
		}
		return nil, Request{}, "", err
	}
	if sb.Status.Phase.Terminal() {
		return nil, Request{}, fmt.Sprintf("the Sandbox %s has ended: %s", key.Name, sb.Status.Message), nil
	}
	if sb.Status.Phase != v1alpha1.PhaseRunning {
		return nil, Request{}, "", nil
	}
	// Its pod has its name, with the number of its moves to other nodes.
	var pod corev1.Pod
	if err := a.APIReader.Get(ctx, types.NamespacedName{Namespace: snap.Namespace, Name: sb.Pod()}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			if sb.Moving() {
				// Its next pod is not made yet.
				return nil, Request{}, "", nil
			}
			return nil, Request{}, "the pod of the Sandbox " + key.Name + " is gone", nil
		}
		return nil, Request{}, "", err
	}
	// The pod of that name is the Sandbox's only if the Sandbox controls it.
	if !metav1.IsControlledBy(&pod, &sb) {
		return nil, Request{}, "the pod named " + pod.Name + " is not the Sandbox's", nil
	}
	if pod.Spec.NodeName != a.Node {
		return &pod, Request{}, "", nil
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != v1alpha1.ContainerName {
			continue
		}
		if cs.State.Terminated != nil {
			return nil, Request{}, "the sandbox's container has ended", nil
		}
		runtime, id, ok := strings.Cut(cs.ContainerID, "://")
		if cs.State.Running == nil || !ok || cs.ImageID == "" {
			return nil, Request{}, "", nil
		}
		if runtime != "containerd" {
			return nil, Request{}, "the node runs containers with " + runtime + "; the node agent saves them only with containerd", nil
		}
		return &pod, Request{Container: id, ImageID: cs.ImageID}, "", nil
	}
	return nil, Request{}, "", nil
}

// finish moves a SandboxSnapshot to an end, if it is not at one.
func (a *Agent) finish(ctx context.Context, snap *v1alpha1.SandboxSnapshot, phase v1alpha1.SnapshotPhase, msg string) error {
	next := snap.Status.Phase.Next(phase)
	if next == snap.Status.Phase {
		return nil
	}
	snap.Status.Phase, snap.Status.Message = next, msg
	err := a.Client.Status().Update(ctx, snap)
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		// Someone else wrote it meanwhile, or the copy was old, as the
		// cache's can be; the next run sees what.
		return nil
	}
	if err == nil && phase == v1alpha1.SnapshotFailed {
		a.Log.Warn("snapshot failed", "snapshot", snap.Namespace+"/"+snap.Name, "why", msg)
	}
	return err
}

// forget deletes the image of a SandboxSnapshot that is being deleted, and
// then lets it go.
func (a *Agent) forget(ctx context.Context, snap *v1alpha1.SandboxSnapshot) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(snap, v1alpha1.FinalizerImage) {
		return ctrl.Result{}, nil
	}
	if node := snap.Status.NodeName; node != "" && node != a.Node {
		if waited := a.now().Sub(snap.DeletionTimestamp.Time); waited < a.Grace {
			return ctrl.Result{RequeueAfter: a.Grace - waited}, nil
		}
	}
	repo, _ := a.repo(snap.Namespace)
	// The manifest the status names, and whatever the tag names now.
	var digests []string
	if _, d, ok := strings.Cut(snap.Status.Image, "@"); ok {
		digests = append(digests, d)
	}
	d, err := a.Remote.ManifestDigest(ctx, repo, snap.Name, manifestTypes...)
	switch {
	case err == nil:
		digests = append(digests, d)
	case !errors.Is(err, registry.ErrNotFound):
		return ctrl.Result{}, a.blocked(ctx, snap, err)
	}
	for _, d := range digests {
		if err := a.Remote.DeleteManifest(ctx, repo, d); err != nil {
			return ctrl.Result{}, a.blocked(ctx, snap, err)
		}
	}
	controllerutil.RemoveFinalizer(snap, v1alpha1.FinalizerImage)
	if err := a.Client.Update(ctx, snap); err != nil && !apierrors.IsNotFound(err) {
		return requeueOnConflict(err)
	}
	a.Log.Info("snapshot image deleted", "snapshot", snap.Namespace+"/"+snap.Name, "image", snap.Status.Image)
	return ctrl.Result{}, nil
}

// blocked says on a SandboxSnapshot why its image is not deleted yet, and
// returns the error so that the deletion is tried again.
func (a *Agent) blocked(ctx context.Context, snap *v1alpha1.SandboxSnapshot, err error) error {
	msg := "the image could not be deleted from the registry: " + err.Error()
	if snap.Status.Message != msg {
		snap.Status.Message = msg
		if uerr := a.Client.Status().Update(ctx, snap); uerr != nil && !apierrors.IsConflict(uerr) && !apierrors.IsNotFound(uerr) {
			a.Log.Error("could not write the status of a snapshot", "snapshot", snap.Namespace+"/"+snap.Name, "error", uerr)
		}
	}
	return err
}

func requeueOnConflict(err error) (ctrl.Result, error) {
	if apierrors.IsConflict(err) {
		return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
	}
	return ctrl.Result{}, err
}

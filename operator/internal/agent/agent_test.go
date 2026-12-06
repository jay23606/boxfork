package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"boxfork/operator/api/v1alpha1"
)

const ns = "boxfork"

// fakeSaver saves a container as a fixed image, and counts.
type fakeSaver struct {
	saved    []string
	err      error
	released int
}

func (s *fakeSaver) Save(_ context.Context, id string) (*Image, error) {
	s.saved = append(s.saved, id)
	if s.err != nil {
		return nil, s.err
	}
	var opened []string
	return &Image{
		Manifest: []byte(`{"schemaVersion":2}`), MediaType: "application/vnd.oci.image.manifest.v1+json",
		Blobs: []Blob{blobOf("base layer", &opened), blobOf("new layer", &opened), blobOf("config", &opened)},
		Base:  "docker.io/library/ubuntu:24.04", Size: 9,
		Release: func() { s.released++ },
	}, nil
}

type bed struct {
	t     *testing.T
	c     client.Client
	reg   *memRegistry
	saver *fakeSaver
	now   time.Time
}

func newBed(t *testing.T, objs ...client.Object) *bed {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Sandbox{}, &v1alpha1.SandboxSnapshot{}).Build()
	return &bed{t: t, c: c, reg: newMem(), saver: &fakeSaver{}, now: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)}
}

func (b *bed) agent(node string) *Agent {
	return &Agent{
		Client: b.c, APIReader: b.c, Node: node, Saver: b.saver, Remote: b.reg,
		Pull: "localhost:30500", Release: "bf", Grace: time.Minute,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return b.now },
	}
}

func (b *bed) reconcile(a *Agent, name string) ctrl.Result {
	b.t.Helper()
	res, err := a.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
	if err != nil {
		b.t.Fatalf("reconcile on %s: %v", a.Node, err)
	}
	return res
}

func (b *bed) snapshot(name string) *v1alpha1.SandboxSnapshot {
	b.t.Helper()
	var s v1alpha1.SandboxSnapshot
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &s); err != nil {
		b.t.Fatal(err)
	}
	return &s
}

// running is a Sandbox whose pod runs on node, with its container id.
func running(name, node, containerID string) []client.Object {
	sb := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
		Spec:       v1alpha1.SandboxSpec{Image: "ubuntu:24.04"},
		Status:     v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, NodeName: node, PodName: name},
	}
	yes := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: v1alpha1.GroupVersion.String(), Kind: "Sandbox", Name: name, UID: sb.UID, Controller: &yes,
		}}},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: v1alpha1.ContainerName, ContainerID: "containerd://" + containerID,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}
	return []client.Object{sb, pod}
}

func snapshotOf(name, sandbox string, labels map[string]string) *v1alpha1.SandboxSnapshot {
	return &v1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
		Spec:       v1alpha1.SandboxSnapshotSpec{Sandbox: sandbox},
	}
}

func TestTheAgentOfTheSandboxsNodeSavesItsFiles(t *testing.T) {
	b := newBed(t, append(running("sbx", "node-a", "c1"), snapshotOf("snap-a", "sbx", nil))...)
	// The agent of the other node has nothing to do with it.
	b.reconcile(b.agent("node-b"), "snap-a")
	if s := b.snapshot("snap-a"); s.Status.Phase != "" || len(s.Finalizers) != 0 || len(b.saver.saved) != 0 {
		t.Fatalf("the agent of another node touched it: %+v, saved %v", s, b.saver.saved)
	}

	a := b.agent("node-a")
	b.reconcile(a, "snap-a")
	s := b.snapshot("snap-a")
	d := b.reg.manifests["boxfork/boxfork-snapshot:snap-a"]
	if s.Status.Phase != v1alpha1.SnapshotReady || s.Status.Image != "localhost:30500/boxfork/boxfork-snapshot:snap-a@"+d ||
		s.Status.NodeName != "node-a" || s.Status.Layers != 2 || s.Status.Size != 9 ||
		s.Status.SourceImage != "docker.io/library/ubuntu:24.04" || s.Status.Message != "" {
		t.Fatalf("status: %+v", s.Status)
	}
	if !slices.Contains(s.Finalizers, v1alpha1.FinalizerImage) {
		t.Fatal("no finalizer: its image would stay in the registry after it is deleted")
	}
	if !slices.Equal(b.saver.saved, []string{"c1"}) || b.saver.released != 1 || len(b.reg.blobs) != 3 {
		t.Fatalf("saved %v, released %d, blobs %d", b.saver.saved, b.saver.released, len(b.reg.blobs))
	}
	// Ready is an end: a second run saves nothing.
	b.reconcile(a, "snap-a")
	if len(b.saver.saved) != 1 {
		t.Fatalf("saved again: %v", b.saver.saved)
	}
}

func TestWhatCannotBeSavedFails(t *testing.T) {
	ended := running("ended", "node-a", "c2")
	ended[0].(*v1alpha1.Sandbox).Status = v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseFailed, Message: "the sandbox's pod was deleted"}
	stranger := running("stranger", "node-a", "c3")
	stranger[1].(*corev1.Pod).OwnerReferences = nil
	objs := append(append(ended, stranger...),
		snapshotOf("of-nothing", "missing", nil), snapshotOf("of-ended", "ended", nil), snapshotOf("of-stranger", "stranger", nil))
	b := newBed(t, objs...)
	for name, want := range map[string]string{
		"of-nothing":  "there is no Sandbox named missing",
		"of-ended":    "the Sandbox ended has ended: the sandbox's pod was deleted",
		"of-stranger": "the pod named stranger is not the Sandbox's",
	} {
		// Any agent says so, as each sees the same.
		b.reconcile(b.agent("node-b"), name)
		if s := b.snapshot(name); s.Status.Phase != v1alpha1.SnapshotFailed || s.Status.Message != want {
			t.Errorf("%s: %+v", name, s.Status)
		}
	}
	if len(b.saver.saved) != 0 {
		t.Fatalf("saved %v", b.saver.saved)
	}
}

func TestASnapshotWaitsForItsSandboxToRun(t *testing.T) {
	objs := running("sbx", "node-a", "c1")
	objs[0].(*v1alpha1.Sandbox).Status = v1alpha1.SandboxStatus{Phase: v1alpha1.PhasePending}
	b := newBed(t, append(objs, snapshotOf("snap-a", "sbx", nil))...)
	if res := b.reconcile(b.agent("node-a"), "snap-a"); res.RequeueAfter == 0 {
		t.Fatal("not looked at again")
	}
	if s := b.snapshot("snap-a"); s.Status.Phase != "" || len(b.saver.saved) != 0 {
		t.Fatalf("%+v", s.Status)
	}
}

func TestASaveThatFailsSaysWhy(t *testing.T) {
	b := newBed(t, append(running("sbx", "node-a", "c1"), snapshotOf("snap-a", "sbx", nil))...)
	b.saver.err = errors.New("the diff service failed")
	b.reconcile(b.agent("node-a"), "snap-a")
	s := b.snapshot("snap-a")
	if s.Status.Phase != v1alpha1.SnapshotFailed || !strings.Contains(s.Status.Message, "the diff service failed") || s.Status.NodeName != "node-a" {
		t.Fatalf("%+v", s.Status)
	}
	// Failed is an end too.
	b.saver.err = nil
	b.reconcile(b.agent("node-a"), "snap-a")
	if len(b.saver.saved) != 1 {
		t.Fatalf("tried again: %v", b.saver.saved)
	}
}

func TestEachReleasesAgentSavesOnlyItsOwn(t *testing.T) {
	b := newBed(t, append(running("sbx", "node-a", "c1"), snapshotOf("theirs", "sbx", map[string]string{v1alpha1.LabelRelease: "other"}))...)
	b.reconcile(b.agent("node-a"), "theirs")
	if len(b.saver.saved) != 0 {
		t.Fatal("saved the snapshot of another release")
	}
}

func TestDeletingASnapshotDeletesItsImage(t *testing.T) {
	b := newBed(t, append(running("sbx", "node-a", "c1"), snapshotOf("snap-a", "sbx", nil))...)
	a, other := b.agent("node-a"), b.agent("node-b")
	b.reconcile(a, "snap-a")
	d := b.reg.manifests["boxfork/boxfork-snapshot:snap-a"]
	if err := b.c.Delete(context.Background(), b.snapshot("snap-a")); err != nil {
		t.Fatal(err)
	}
	b.now = b.snapshot("snap-a").DeletionTimestamp.Time
	// The agent of another node leaves it to the agent that saved it...
	if res := b.reconcile(other, "snap-a"); res.RequeueAfter != time.Minute {
		t.Fatalf("requeue after %v", res.RequeueAfter)
	}
	if len(b.reg.deleted) != 0 {
		t.Fatalf("deleted %v", b.reg.deleted)
	}
	// ... which deletes the image and lets the SandboxSnapshot go.
	b.reconcile(a, "snap-a")
	if !slices.Contains(b.reg.deleted, "boxfork/boxfork-snapshot@"+d) || len(b.reg.manifests) != 0 {
		t.Fatalf("deleted %v, left %v", b.reg.deleted, b.reg.manifests)
	}
	var s v1alpha1.SandboxSnapshot
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "snap-a"}, &s); !apierrors.IsNotFound(err) {
		t.Fatalf("still there: %v %+v", err, s.ObjectMeta)
	}
}

func TestAnotherNodesAgentDeletesTheImageWhenItsOwnIsGone(t *testing.T) {
	b := newBed(t, append(running("sbx", "node-a", "c1"), snapshotOf("snap-a", "sbx", nil))...)
	b.reconcile(b.agent("node-a"), "snap-a")
	d := b.reg.manifests["boxfork/boxfork-snapshot:snap-a"]
	if err := b.c.Delete(context.Background(), b.snapshot("snap-a")); err != nil {
		t.Fatal(err)
	}
	b.now = b.snapshot("snap-a").DeletionTimestamp.Add(2 * time.Minute)
	b.reconcile(b.agent("node-b"), "snap-a")
	if !slices.Contains(b.reg.deleted, "boxfork/boxfork-snapshot@"+d) {
		t.Fatalf("deleted %v", b.reg.deleted)
	}
}

// pauser is a task that records what was done to it.
type pauser struct {
	status containerd.ProcessStatus
	calls  []string
}

func (p *pauser) Status(context.Context) (containerd.Status, error) {
	return containerd.Status{Status: p.status}, nil
}
func (p *pauser) Pause(context.Context) error  { p.calls = append(p.calls, "pause"); return nil }
func (p *pauser) Resume(context.Context) error { p.calls = append(p.calls, "resume"); return nil }

func TestTheContainerRunsAgainAfterItsFilesAreRead(t *testing.T) {
	for _, fail := range []bool{false, true} {
		p := &pauser{status: containerd.Running}
		_, err := frozen(context.Background(), p, func() (int, error) {
			p.calls = append(p.calls, "read")
			if fail {
				return 0, errors.New("diff failed")
			}
			return 1, nil
		})
		if (err != nil) != fail || !slices.Equal(p.calls, []string{"pause", "read", "resume"}) {
			t.Fatalf("fail=%v: %v %v", fail, err, p.calls)
		}
	}
	// One that was paused already is left paused.
	p := &pauser{status: containerd.Paused}
	frozen(context.Background(), p, func() (int, error) { p.calls = append(p.calls, "read"); return 0, nil })
	if !slices.Equal(p.calls, []string{"read"}) {
		t.Fatalf("%v", p.calls)
	}
}

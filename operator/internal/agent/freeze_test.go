package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"boxfork/operator/api/v1alpha1"
)

// podOfContainer gives a container of the fake node the labels the kubelet
// gives the container of a pod.
func podOfContainer(c *fakeContainer, pod string, uid types.UID) {
	c.info.Labels["io.kubernetes.pod.name"] = pod
	c.info.Labels["io.kubernetes.pod.uid"] = string(uid)
}

// A save for a move leaves the sandbox frozen after the read of its files:
// a command that runs after the save cannot write a file that the next pod
// does not get.
func TestASaveForAMoveLeavesTheSandboxFrozen(t *testing.T) {
	n := newFakeNode(t)
	base, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	c := n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "work/a.txt", body: "from-A"}}))
	img, err := n.saver().Save(context.Background(), Request{Container: "c1", ImageID: n.imageID(base), Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	img.Release()
	if st, calls := c.task.state(); st != containerd.Paused || strings.Join(calls, ",") != "pause" {
		t.Fatalf("after the save of a move the task is %s (%v), want paused", st, calls)
	}
}

// A save that is not for a move does not resume a sandbox that a move holds
// frozen.
func TestASaveDoesNotResumeASandboxThatAMoveHolds(t *testing.T) {
	n := newFakeNode(t)
	base, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	c := n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "work/a.txt", body: "from-A"}}))
	podOfContainer(c, "sbx", "uid-pod")
	saver := n.saver()
	img, err := saver.Save(context.Background(), Request{Container: "c1", ImageID: n.imageID(base), Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	img.Release()
	if img, err = saver.Save(context.Background(), Request{Container: "c1", ImageID: n.imageID(base)}); err != nil {
		t.Fatal(err)
	}
	img.Release()
	if st, calls := c.task.state(); st != containerd.Paused {
		t.Fatalf("a second save resumed the sandbox that a move holds: %s (%v)", st, calls)
	}
}

// The agent keeps a frozen sandbox frozen while a move holds it, ends it
// with its pod when its pod is deleted, without letting it run, and resumes
// it when nothing holds it. A gVisor container cannot be signalled while it
// is paused: it is resumed and killed at once.
func TestTheFateOfEachFrozenSandbox(t *testing.T) {
	n := newFakeNode(t)
	_, chain := n.addImage("docker.io/library/base:1", nil)
	held := n.addContainer("held", "docker.io/library/base:1", chain, nil)
	free := n.addContainer("free", "docker.io/library/base:1", chain, nil)
	gone := n.addContainer("gone", "docker.io/library/base:1", chain, nil)
	gvisor := n.addContainer("gvisor", "docker.io/library/base:1", chain, nil)
	gvisor.task.refuseKillPaused = true
	running := n.addContainer("running", "docker.io/library/base:1", chain, nil)
	elsewhere := n.addContainer("elsewhere", "docker.io/library/base:1", chain, nil)
	elsewhere.info.Labels["io.kubernetes.pod.namespace"] = "other"
	for _, c := range []*fakeContainer{held, free, gone, gvisor, elsewhere} {
		c.task.status = containerd.Paused
		podOfContainer(c, c.info.ID, types.UID("uid-"+c.info.ID))
	}
	podOfContainer(running, "running", "uid-running")
	fates := map[string]Fate{"held": Keep, "free": Resume, "gone": End, "gvisor": End, "running": Resume, "elsewhere": Resume}
	var asked []string
	fate := func(_ context.Context, p PodRef) (Fate, error) {
		asked = append(asked, p.Name)
		if p.Namespace != ns || p.UID != types.UID("uid-"+p.Name) {
			return Keep, fmt.Errorf("pod %+v", p)
		}
		return fates[p.Name], nil
	}
	if _, err := n.saver().Thaw(context.Background(), ns, fate); err != nil {
		t.Fatal(err)
	}
	slices.Sort(asked)
	if got := strings.Join(asked, ","); got != "free,gone,gvisor,held" {
		t.Errorf("asked about %s, want only the paused sandboxes of the namespace", got)
	}
	want := map[*fakeContainer]containerd.ProcessStatus{
		held: containerd.Paused, free: containerd.Running, gone: containerd.Stopped,
		gvisor: containerd.Stopped, running: containerd.Running, elsewhere: containerd.Paused,
	}
	for c, st := range want {
		if got, calls := c.task.state(); got != st {
			t.Errorf("%s is %s (%v), want %s", c.info.ID, got, calls, st)
		}
	}
	// The pod that is deleted never runs again where it can be killed paused.
	if _, calls := gone.task.state(); slices.Contains(calls, "resume") {
		t.Errorf("the sandbox of a deleted pod was resumed: %v", calls)
	}
	if _, calls := gvisor.task.state(); strings.Join(calls, ",") != "kill,resume,kill" {
		t.Errorf("gVisor: %v, want a kill, refused while paused, then a resume and a kill", calls)
	}
}

// The agent's own saves for a move are looked at again: once the move
// ends, the next look resumes the sandbox.
func TestASandboxThatAMoveHeldRunsOnceTheMoveEnds(t *testing.T) {
	n := newFakeNode(t)
	base, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	c := n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "work/a.txt", body: "from-A"}}))
	podOfContainer(c, "sbx", "uid-pod")
	saver := n.saver()
	fate := Keep
	look := func(context.Context, PodRef) (Fate, error) { return fate, nil }
	// The agent starts and looks at the node: nothing is paused.
	if _, err := saver.Thaw(context.Background(), ns, look); err != nil {
		t.Fatal(err)
	}
	img, err := saver.Save(context.Background(), Request{Container: "c1", ImageID: n.imageID(base), Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	img.Release()
	if _, err := saver.Thaw(context.Background(), ns, look); err != nil {
		t.Fatal(err)
	}
	if st, _ := c.task.state(); st != containerd.Paused {
		t.Fatalf("while the move holds it: %s", st)
	}
	fate = Resume
	if _, err := saver.Thaw(context.Background(), ns, look); err != nil {
		t.Fatal(err)
	}
	if st, calls := c.task.state(); st != containerd.Running {
		t.Fatalf("after the move: %s (%v)", st, calls)
	}
}

// movingSandbox is a Sandbox whose pod runs on node-a, with a move in the
// step given that holds that pod.
func movingSandbox(step v1alpha1.MoveStep) []client.Object {
	objs := running("sbx", "node-a", "c1")
	pod := objs[1].(*corev1.Pod)
	pod.UID = "uid-pod"
	if step != "" {
		objs[0].(*v1alpha1.Sandbox).Status.Move = &v1alpha1.SandboxMove{Step: step, From: "node-a", Pod: "sbx", PodUID: pod.UID, Snapshot: "sbx-move1", Attempts: 1}
	}
	return objs
}

// The save of the snapshot of a move asks to keep the sandbox frozen; a
// snapshot of a sandbox that does not move does not.
func TestTheAgentHoldsTheSandboxOfAMoveFrozen(t *testing.T) {
	b := newBed(t, append(movingSandbox(v1alpha1.MoveSaving), snapshotOf("sbx-move1", "sbx", nil))...)
	b.reconcile(b.agent("node-a"), "sbx-move1")
	if len(b.saver.requests) != 1 || !b.saver.requests[0].Hold {
		t.Fatalf("requests %+v, want one that holds the sandbox frozen", b.saver.requests)
	}
	b = newBed(t, append(movingSandbox(""), snapshotOf("snap-a", "sbx", nil))...)
	b.reconcile(b.agent("node-a"), "snap-a")
	if len(b.saver.requests) != 1 || b.saver.requests[0].Hold {
		t.Fatalf("requests %+v, want one that resumes the sandbox", b.saver.requests)
	}
}

func TestWhatBecomesOfAFrozenSandbox(t *testing.T) {
	pod := PodRef{Namespace: ns, Name: "sbx", UID: "uid-pod"}
	for _, tc := range []struct {
		name string
		step v1alpha1.MoveStep
		edit func(sb *v1alpha1.Sandbox, pod *corev1.Pod) []client.Object
		want Fate
	}{
		{"saving", v1alpha1.MoveSaving, nil, Keep},
		{"starting", v1alpha1.MoveStarting, nil, Keep},
		{"the move failed", v1alpha1.MoveFailed, nil, Resume},
		{"no move", "", nil, Resume},
		{"a move of another pod", v1alpha1.MoveSaving, func(sb *v1alpha1.Sandbox, _ *corev1.Pod) []client.Object {
			sb.Status.Move.PodUID = "uid-other"
			return nil
		}, Resume},
		{"the pod is deleted", v1alpha1.MoveStarting, func(_ *v1alpha1.Sandbox, pod *corev1.Pod) []client.Object {
			now := metav1.Now()
			pod.DeletionTimestamp, pod.Finalizers = &now, []string{"kubernetes"}
			return nil
		}, End},
		{"the pod is gone", v1alpha1.MoveStarting, func(sb *v1alpha1.Sandbox, _ *corev1.Pod) []client.Object {
			return []client.Object{sb}
		}, End},
		{"another pod has its name", "", func(_ *v1alpha1.Sandbox, pod *corev1.Pod) []client.Object {
			pod.UID = "uid-new"
			return nil
		}, End},
		{"the Sandbox is gone", "", func(_ *v1alpha1.Sandbox, pod *corev1.Pod) []client.Object {
			return []client.Object{pod}
		}, End},
		{"a new Sandbox has its name, and a move", v1alpha1.MoveSaving, func(sb *v1alpha1.Sandbox, _ *corev1.Pod) []client.Object {
			sb.UID = "uid-new-sandbox"
			return nil
		}, End},
	} {
		objs := movingSandbox(tc.step)
		if tc.edit != nil {
			if only := tc.edit(objs[0].(*v1alpha1.Sandbox), objs[1].(*corev1.Pod)); only != nil {
				objs = only
			}
		}
		b := newBed(t, objs...)
		got, err := b.agent("node-a").fate(context.Background(), pod)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// errPaused is what runsc says to a signal for a paused container.
var errPaused = fmt.Errorf("cannot signal container in state paused: %w", errdefs.ErrFailedPrecondition)

// The snapshot of a move is saved only while the move holds the sandbox:
// a save that resumed the sandbox after the diff would lose what it writes
// before the next pod starts. A move that ended, or that the status does
// not show, fails its snapshot, and nothing is saved.
func TestTheSnapshotOfAMoveIsSavedOnlyWhileTheMoveHoldsTheSandbox(t *testing.T) {
	for _, step := range []v1alpha1.MoveStep{"", v1alpha1.MoveFailed} {
		snap := snapshotOf("sbx-move1", "sbx", nil)
		snap.Labels = map[string]string{v1alpha1.LabelCreatedBy: v1alpha1.CreatedByOperator, v1alpha1.LabelSandbox: "sbx"}
		b := newBed(t, append(movingSandbox(step), snap)...)
		b.reconcile(b.agent("node-a"), "sbx-move1")
		if got := b.snapshot("sbx-move1"); len(b.saver.requests) != 0 || got.Status.Phase != v1alpha1.SnapshotFailed {
			t.Errorf("move %q: requests %+v, snapshot %s %q", step, b.saver.requests, got.Status.Phase, got.Status.Message)
		}
	}
}

// The snapshot of an earlier save of a move, which the move left for a
// new one, is not saved: only the save that the move names now keeps the
// sandbox frozen for the move.
func TestOnlyTheSnapshotThatTheMoveNamesIsSaved(t *testing.T) {
	snap := snapshotOf("sbx-move1", "sbx", nil)
	snap.Labels = map[string]string{v1alpha1.LabelCreatedBy: v1alpha1.CreatedByOperator, v1alpha1.LabelSandbox: "sbx"}
	objs := movingSandbox(v1alpha1.MoveSaving)
	objs[0].(*v1alpha1.Sandbox).Status.Move.Snapshot = "sbx-move2"
	b := newBed(t, append(objs, snap)...)
	b.reconcile(b.agent("node-a"), "sbx-move1")
	if got := b.snapshot("sbx-move1"); len(b.saver.requests) != 0 || got.Status.Phase != v1alpha1.SnapshotFailed {
		t.Errorf("requests %+v, snapshot %s %q; want it failed and nothing saved", b.saver.requests, got.Status.Phase, got.Status.Message)
	}
}

// The first look of an agent covers each container of the node: an agent
// that was killed in a save left its sandbox paused. A first look that
// could not see what becomes of a container, as when the API server did
// not answer, is done again at the next look: else that sandbox would stay
// paused for ever.
func TestTheFirstLookIsDoneAgainUntilItSeesEachSandbox(t *testing.T) {
	n := newFakeNode(t)
	_, chain := n.addImage("docker.io/library/base:1", nil)
	c := n.addContainer("c1", "docker.io/library/base:1", chain, nil)
	c.task.status = containerd.Paused
	podOfContainer(c, "c1", "uid-c1")
	s := n.saver()
	answers := false
	fate := func(context.Context, PodRef) (Fate, error) {
		if !answers {
			return Keep, fmt.Errorf("the API server did not answer")
		}
		return Resume, nil
	}
	if _, err := s.Thaw(context.Background(), ns, fate); err == nil {
		t.Fatal("no error from a look that could not see the fate of c1")
	}
	answers = true
	resumed, err := s.Thaw(context.Background(), ns, fate)
	if err != nil || strings.Join(resumed, ",") != "c1" {
		t.Fatalf("the next look resumed %v: %v", resumed, err)
	}
	if st, calls := c.task.state(); st != containerd.Running {
		t.Fatalf("c1 is %s (%v)", st, calls)
	}
}

// The agent says in its log which sandboxes it resumed, by their container
// IDs: the proof of phase 2 looks for them after an agent is killed in a
// pause.
func TestTheAgentSaysWhichSandboxesItResumed(t *testing.T) {
	var logged strings.Builder
	a := &Agent{Saver: &fakeSaver{thawed: []string{"c1"}}, Log: slog.New(slog.NewTextHandler(&logged, nil))}
	a.Thaw(context.Background())
	if out := logged.String(); !strings.Contains(out, "resumed sandboxes") || !strings.Contains(out, "c1") {
		t.Errorf("log: %q", out)
	}
}

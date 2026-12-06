package agent

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"boxfork/operator/api/v1alpha1"
)

// After a move the Sandbox's pod has a new name on a new node. A snapshot
// saves that pod, and not one that has the Sandbox's name.
func TestASnapshotOfASandboxThatMovedSavesItsPodNow(t *testing.T) {
	objs := running("sbx", "node-a", "c-old")
	sb := objs[0].(*v1alpha1.Sandbox)
	sb.Status.Moves, sb.Status.NodeName, sb.Status.PodName = 1, "node-b", "sbx-m1"
	// The pod named after the Sandbox, which it controls, is still on the
	// node it left, as while that pod terminates.
	moved := running("sbx", "node-b", "c-new")[1].(*corev1.Pod)
	moved.Name = v1alpha1.PodName("sbx", 1)
	b := newBed(t, append(objs, moved, snapshotOf("snap-a", "sbx", nil))...)

	b.reconcile(b.agent("node-a"), "snap-a")
	if len(b.saver.saved) != 0 {
		t.Fatalf("the agent of the node it left saved %v", b.saver.saved)
	}
	b.reconcile(b.agent("node-b"), "snap-a")
	if s := b.snapshot("snap-a"); s.Status.Phase != v1alpha1.SnapshotReady || s.Status.NodeName != "node-b" {
		t.Fatalf("snapshot: %+v", s.Status)
	}
	if len(b.saver.saved) != 1 || b.saver.saved[0] != "c-new" {
		t.Errorf("saved %v, want the container of the pod it runs in now", b.saver.saved)
	}
}

// A snapshot asked for while the next pod of a move is not made yet waits
// for that pod: the sandbox is not gone.
func TestASnapshotWaitsForTheNextPodOfAMove(t *testing.T) {
	objs := running("sbx", "node-a", "c-old")
	sb := objs[0].(*v1alpha1.Sandbox)
	sb.Status.Moves = 1
	sb.Status.Move = &v1alpha1.SandboxMove{Step: v1alpha1.MoveStarting, From: "node-a", Pod: "sbx"}
	b := newBed(t, sb, snapshotOf("snap-a", "sbx", nil))
	res := b.reconcile(b.agent("node-b"), "snap-a")
	if s := b.snapshot("snap-a"); s.Status.Phase != "" || res.RequeueAfter == 0 {
		t.Errorf("snapshot %+v, look again after %v; want it to wait", s.Status, res.RequeueAfter)
	}
}

// stoppingSaver is a save during which the agent is told to stop, as in a
// rolling update of the DaemonSet.
type stoppingSaver struct {
	*fakeSaver
	stop      context.CancelFunc
	cancelled bool
}

func (s *stoppingSaver) Save(ctx context.Context, req Request) (*Image, error) {
	s.stop()
	s.cancelled = ctx.Err() != nil
	return s.fakeSaver.Save(ctx, req)
}

// The agent's pod gets SIGTERM in an upgrade. A save under way ends, and
// its snapshot is Ready: it is not left half done for the next agent to
// fail.
func TestASaveUnderWayEndsWhenTheAgentIsToldToStop(t *testing.T) {
	b := newBed(t, append(running("sbx", "node-a", "c1"), snapshotOf("snap-a", "sbx", nil))...)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	saver := &stoppingSaver{fakeSaver: b.saver, stop: stop}
	a := b.agent("node-a")
	a.Saver = saver
	if _, err := a.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "snap-a"}}); err != nil {
		t.Fatal(err)
	}
	if saver.cancelled {
		t.Error("the save was cancelled with the agent")
	}
	if s := b.snapshot("snap-a"); s.Status.Phase != v1alpha1.SnapshotReady {
		t.Errorf("snapshot: %+v", s.Status)
	}
}

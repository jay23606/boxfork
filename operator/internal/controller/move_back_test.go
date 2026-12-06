package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"boxfork/operator/api/v1alpha1"
)

// clock is the time of a bed, which a test moves on.
type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)} }
func (b *bed) withClock() *clock     { c := newClock(); b.r.Now = c.now; return c }
func (b *bed) result(name string) ctrl.Result {
	b.t.Helper()
	res, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
	if err != nil {
		b.t.Fatalf("reconcile: %v", err)
	}
	return res
}

// savedBox is a bed whose Sandbox box runs on node-1, which is cordoned:
// the node agent saved its files, and the move is in Starting.
func savedBox(t *testing.T) (*bed, *clock) {
	t.Helper()
	b := runningBox(t)
	c := b.withClock()
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	b.saved(b.sandbox("box").Status.Move.Snapshot, v1alpha1.SnapshotReady, snapImage, "")
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv == nil || mv.Step != v1alpha1.MoveStarting {
		t.Fatalf("after the save: %+v", mv)
	}
	return b, c
}

func (b *bed) has(name string) bool {
	b.t.Helper()
	var p corev1.Pod
	err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &p)
	if err != nil && !apierrors.IsNotFound(err) {
		b.t.Fatal(err)
	}
	return err == nil
}

// The pod that leaves is deleted only once the next pod runs: a sandbox
// never has no pod because of a move. Until then the status is that of the
// pod that leaves, and commands wait.
func TestThePodThatLeavesIsDeletedOnlyOnceTheNextPodRuns(t *testing.T) {
	b, _ := savedBox(t)
	b.reconcile("box")
	b.reconcile("box")
	if !b.has("box") || !b.has("box-m1") {
		t.Fatalf("pods %v: want the pod that leaves and the next pod", b.podNames())
	}
	sb := b.sandbox("box")
	if st := sb.Status; st.Moves != 0 || st.PodName != "box" || st.NodeName != "node-1" || !sb.Moving() || st.Phase != v1alpha1.PhaseRunning {
		t.Fatalf("while the next pod starts: %+v", st)
	}
	b.setPod("box-m1", func(p *corev1.Pod) { p.Spec.NodeName = "node-2" })
	b.reconcile("box")
	if !b.has("box") {
		t.Fatal("the pod that leaves was deleted while the next pod did not run")
	}
	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
	b.reconcile("box")
	if b.has("box") {
		t.Fatal("the pod that left is still there after the next pod runs")
	}
	if st := b.sandbox("box").Status; st.Move != nil || st.Moves != 1 || st.PodName != "box-m1" || st.NodeName != "node-2" || st.Image != snapImage {
		t.Fatalf("after the move: %+v", st)
	}
}

// A next pod that cannot run in time, or that ends, is deleted. The pod
// that was to leave stays, and the node agent lets it run on: the move
// failed, and the sandbox works where it is.
func TestAMoveWhoseNextPodDoesNotRunGoesBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		next func(b *bed, c *clock)
		why  string
	}{
		{"not scheduled in time", func(b *bed, c *clock) {
			b.setPod("box-m1", func(p *corev1.Pod) {
				p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
					Message: "0/3 nodes are available: 1 node(s) had volume node affinity conflict"}}
			})
			b.reconcile("box")
			if !b.sandbox("box").Moving() || !b.has("box-m1") {
				b.t.Fatalf("before the limit: %+v", b.sandbox("box").Status.Move)
			}
			c.add(defaultStartTimeout)
		}, "volume node affinity conflict"},
		{"an image that cannot be pulled", func(b *bed, c *clock) {
			b.setPod("box-m1", func(p *corev1.Pod) {
				p.Spec.NodeName = "node-2"
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: v1alpha1.ContainerName, State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "pull access denied"}}}}
			})
			c.add(defaultStartTimeout + time.Second)
		}, "ImagePullBackOff"},
		{"it ended", func(b *bed, _ *clock) {
			b.setPod("box-m1", func(p *corev1.Pod) {
				p.Spec.NodeName = "node-2"
				p.Status.Phase = corev1.PodFailed
				p.Status.Reason = "Evicted"
			})
		}, "Evicted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c := savedBox(t)
			b.reconcile("box")
			tc.next(b, c)
			b.reconcile("box")
			sb := b.sandbox("box")
			mv := sb.Status.Move
			if mv == nil || mv.Step != v1alpha1.MoveFailed || !strings.Contains(mv.Message, tc.why) || sb.Moving() {
				t.Fatalf("move %+v, want it failed and why", mv)
			}
			if got := b.podNames(); len(got) != 1 || got[0] != "box" {
				t.Fatalf("pods %v: want only the pod that was to leave", got)
			}
			if st := sb.Status; st.Phase != v1alpha1.PhaseRunning || st.PodName != "box" || st.Moves != 0 || st.Image != "" {
				t.Fatalf("the sandbox must run on where it is: %+v", st)
			}
		})
	}
}

// The move waits for the next pod no longer than the limit, also when
// nothing about the pod changes: the operator looks again at the limit.
func TestAMoveThatWaitsLooksAgainByItsLimit(t *testing.T) {
	b, _ := savedBox(t)
	res := b.result("box")
	if res.RequeueAfter <= 0 || res.RequeueAfter > defaultStartTimeout {
		t.Errorf("look again after %v, want by the limit %v", res.RequeueAfter, defaultStartTimeout)
	}
	b2 := runningBox(t)
	b2.withClock()
	b2.node("node-1", cordon)
	if res := b2.result("box"); res.RequeueAfter <= 0 || res.RequeueAfter > defaultSaveTimeout {
		t.Errorf("a save: look again after %v, want by the limit %v", res.RequeueAfter, defaultSaveTimeout)
	}
}

// A pod with the name of the next pod that the Sandbox does not control
// stops the move: it is not deleted, and the sandbox stays.
func TestAPodInTheWayOfTheNextPodEndsTheMove(t *testing.T) {
	b, _ := savedBox(t)
	if err := b.c.Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box-m1", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	b.reconcile("box")
	mv := b.sandbox("box").Status.Move
	if mv == nil || mv.Step != v1alpha1.MoveFailed || !strings.Contains(mv.Message, "in the way") {
		t.Fatalf("move %+v", mv)
	}
	if !b.has("box-m1") || !b.has("box") {
		t.Errorf("pods %v: the pod in the way and the sandbox's stay", b.podNames())
	}
}

// A next pod that the API server refuses, as for a ResourceQuota, ends the
// move: the sandbox stays. A move needs room for one more pod while it
// lasts.
func TestANextPodThatTheQuotaRefusesEndsTheMove(t *testing.T) {
	b, _ := savedBox(t)
	b.r.Client = interceptor.NewClient(b.c.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if p, ok := obj.(*corev1.Pod); ok && p.Name == "box-m1" {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, p.Name, errorString("exceeded quota: sandboxes, requested: pods=1, used: pods=4, limited: pods=4"))
		}
		return c.Create(ctx, obj, opts...)
	}})
	b.reconcile("box")
	mv := b.sandbox("box").Status.Move
	if mv == nil || mv.Step != v1alpha1.MoveFailed || !strings.Contains(mv.Message, "exceeded quota") {
		t.Fatalf("move %+v", mv)
	}
	if got := b.podNames(); len(got) != 1 || got[0] != "box" {
		t.Errorf("pods %v", got)
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

// The pod that leaves can be gone when its files are saved, as when it was
// deleted in the save. The saved files win: the next pod starts from them,
// and the sandbox does not fail.
func TestASavedMoveGoesOnWhenThePodThatLeavesIsGone(t *testing.T) {
	b := runningBox(t)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	snap := b.sandbox("box").Status.Move.Snapshot
	if err := b.c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	b.reconcile("box")
	if sb := b.sandbox("box"); sb.Status.Phase != v1alpha1.PhaseRunning || !sb.Moving() {
		t.Fatalf("while the files are saved: %+v", sb.Status)
	}
	b.saved(snap, v1alpha1.SnapshotReady, snapImage, "")
	b.reconcile("box")
	b.reconcile("box")
	if !b.has("box-m1") || b.sandbox("box").Status.Phase != v1alpha1.PhaseRunning {
		t.Fatalf("pods %v, status %+v", b.podNames(), b.sandbox("box").Status)
	}
	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
	b.reconcile("box")
	if st := b.sandbox("box").Status; st.Phase != v1alpha1.PhaseRunning || st.Move != nil || st.PodName != "box-m1" || st.Moves != 1 {
		t.Fatalf("after the move: %+v", st)
	}
}

// The pod that leaves is gone and its files were not saved: the sandbox
// lost them with the pod, and fails.
func TestASandboxWhosePodIsGoneInAFailedSaveFails(t *testing.T) {
	b := runningBox(t)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	snap := b.sandbox("box").Status.Move.Snapshot
	if err := b.c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	b.saved(snap, v1alpha1.SnapshotFailed, "", "the pod of the Sandbox box is gone")
	b.reconcile("box")
	b.reconcile("box")
	st := b.sandbox("box").Status
	if st.Phase != v1alpha1.PhaseFailed || st.Move != nil || len(b.pods()) != 0 {
		t.Fatalf("status %+v, pods %v", st, b.podNames())
	}
}

// A save that no node agent does, as on a node without one, ends the move
// at its limit. The sandbox stays and works, and the drain waits.
func TestASaveThatTakesTooLongEndsTheMove(t *testing.T) {
	b := runningBox(t)
	c := b.withClock()
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	c.add(defaultSaveTimeout - time.Second)
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv == nil || mv.Step != v1alpha1.MoveSaving {
		t.Fatalf("before the limit: %+v", mv)
	}
	c.add(time.Second)
	b.reconcile("box")
	sb := b.sandbox("box")
	if mv := sb.Status.Move; mv == nil || mv.Step != v1alpha1.MoveFailed || !strings.Contains(mv.Message, "did not start the save") || sb.Moving() {
		t.Fatalf("after the limit: %+v", mv)
	}
	if got := b.podNames(); len(got) != 1 || got[0] != "box" || sb.Status.Phase != v1alpha1.PhaseRunning {
		t.Fatalf("pods %v, status %+v", got, sb.Status)
	}
	// A save that ends after that does not start the move again.
	b.saved(sb.Status.Move.Snapshot, v1alpha1.SnapshotReady, snapImage, "")
	b.reconcile("box")
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv == nil || mv.Step != v1alpha1.MoveFailed || b.has("box-m1") {
		t.Errorf("a late save: move %+v, pods %v", mv, b.podNames())
	}
}

// With no node agent on the node, the move fails soon, and says why.
func TestAMoveOffANodeWithNoAgentFailsAndSaysWhy(t *testing.T) {
	b := runningBox(t)
	c := b.withClock()
	agents := map[string]bool{"node-1": false}
	var asked []string
	b.r.AgentOn = func(_ context.Context, node string) (bool, error) {
		asked = append(asked, node)
		return agents[node], nil
	}
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv.Step != v1alpha1.MoveSaving || len(asked) != 0 {
		t.Fatalf("at once: %+v, asked %v; an agent that is replaced is back soon", mv, asked)
	}
	c.add(agentGrace)
	agents["node-1"] = true
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv.Step != v1alpha1.MoveSaving || len(asked) != 1 {
		t.Fatalf("with an agent: %+v, asked %v", mv, asked)
	}
	agents["node-1"] = false
	b.reconcile("box")
	mv := b.sandbox("box").Status.Move
	if mv.Step != v1alpha1.MoveFailed || !strings.Contains(mv.Message, "no node agent runs on node node-1") {
		t.Fatalf("with no agent: %+v", mv)
	}
}

// An uncordon lets go of a move that waits: the sandbox stays where it is,
// and the node agent lets it run on.
func TestAnUncordonLetsGoOfAMove(t *testing.T) {
	b := runningBox(t)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	b.node("node-1", uncordon)
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv != nil {
		t.Fatalf("saving, after the uncordon: %+v", mv)
	}

	b, _ = savedBox(t)
	b.reconcile("box")
	if !b.has("box-m1") {
		t.Fatal("no next pod")
	}
	b.node("node-1", uncordon)
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv != nil || b.has("box-m1") || !b.has("box") {
		t.Fatalf("starting, after the uncordon: move %+v, pods %v", mv, b.podNames())
	}
}

// With moves turned off, the operator deletes the budgets it made, which
// would hold up each drain, and ends each move under way where it started.
func TestTurningMovesOffUndoesThem(t *testing.T) {
	b, _ := savedBox(t)
	b.reconcile("box")
	other := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "theirs", Namespace: ns}}
	if err := b.c.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	b.r.Moves = false
	b.reconcile("box")
	var pdb policyv1.PodDisruptionBudget
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box"}, &pdb); !apierrors.IsNotFound(err) {
		t.Errorf("the budget of box: %v, want it deleted", err)
	}
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "theirs"}, &pdb); err != nil {
		t.Errorf("a budget the operator did not make: %v", err)
	}
	if mv := b.sandbox("box").Status.Move; mv != nil || b.has("box-m1") || !b.has("box") {
		t.Fatalf("move %+v, pods %v", mv, b.podNames())
	}
}

// A sandbox that ended has nothing to keep: no budget holds up a drain.
func TestAnEndedSandboxHasNoBudget(t *testing.T) {
	b := runningBox(t)
	key := types.NamespacedName{Namespace: ns, Name: "box"}
	var pdb policyv1.PodDisruptionBudget
	if err := b.c.Get(context.Background(), key, &pdb); err != nil {
		t.Fatal(err)
	}
	b.setPod("box", func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded })
	b.reconcile("box")
	b.reconcile("box")
	if err := b.c.Get(context.Background(), key, &pdb); !apierrors.IsNotFound(err) {
		t.Errorf("an ended sandbox: %v, want no budget", err)
	}
	ended := newSandbox("done", nil)
	ended.Status.Phase = v1alpha1.PhaseFailed
	b2 := newMoveBed(t, ended)
	b2.reconcile("done")
	if err := b2.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "done"}, &pdb); !apierrors.IsNotFound(err) {
		t.Errorf("a sandbox that ended before: %v, want no budget", err)
	}
}

// Only the pod that leaves is deleted: another pod made under its name
// since, which a cache behind the API server does not show, stays.
func TestOnlyThePodThatLeavesIsDeleted(t *testing.T) {
	b, _ := savedBox(t)
	b.reconcile("box")
	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
	// The API server has another pod named box now; the cache still shows
	// the one that leaves.
	var leaving corev1.Pod
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box"}, &leaving); err != nil {
		t.Fatal(err)
	}
	server := b.c
	if err := server.Delete(context.Background(), &leaving); err != nil {
		t.Fatal(err)
	}
	newer := leaving.DeepCopy()
	newer.ResourceVersion, newer.UID = "", "uid-newer"
	if err := server.Create(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	b.r.Client = interceptor.NewClient(server.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if p, ok := obj.(*corev1.Pod); ok && key.Name == "box" {
			leaving.DeepCopyInto(p)
			return nil
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	b.reconcile("box")
	var p corev1.Pod
	if err := server.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box"}, &p); err != nil || p.UID != "uid-newer" {
		t.Errorf("the pod named box made since: %v, %+v", err, p.ObjectMeta)
	}
}

// A SandboxSnapshot named as the move's that the Sandbox does not own, or
// that saves another Sandbox, is not the move's: its image is not used, and
// the move saves again under a new name.
func TestASnapshotInTheWayIsNotTheMoves(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*v1alpha1.SandboxSnapshot)
	}{
		{"not owned", func(s *v1alpha1.SandboxSnapshot) {}},
		{"of another Sandbox", func(s *v1alpha1.SandboxSnapshot) {
			s.Spec.Sandbox = "other"
			yes := true
			s.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Sandbox", Name: "box", UID: "uid-box", Controller: &yes}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			foreign := &v1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "box-move1", Namespace: ns}, Spec: v1alpha1.SandboxSnapshotSpec{Sandbox: "box"}}
			tc.edit(foreign)
			b := newMoveBed(t, newSandbox("box", nil), foreign)
			b.reconcile("box")
			b.setPod("box", running)
			b.reconcile("box")
			b.saved("box-move1", v1alpha1.SnapshotReady, "localhost:30500/elsewhere:x@sha256:bad", "")
			b.node("node-1", cordon)
			b.reconcile("box")
			b.reconcile("box")
			mv := b.sandbox("box").Status.Move
			if mv == nil || mv.Step != v1alpha1.MoveSaving || mv.Snapshot == "box-move1" || mv.Image != "" || mv.Attempts != 2 {
				t.Fatalf("move %+v: want a new save, and not the image of the snapshot in the way", mv)
			}
		})
	}
}

// A SandboxSnapshot of a move deleted in the save is made again: the move
// does not wait for one that is gone.
func TestTheSnapshotOfAMoveDeletedInTheSaveIsMadeAgain(t *testing.T) {
	b := runningBox(t)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	name := b.sandbox("box").Status.Move.Snapshot
	if err := b.c.Delete(context.Background(), &v1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	b.reconcile("box")
	snaps := b.snapshots()
	if len(snaps) != 1 || snaps[0].Name != name || snaps[0].Spec.Sandbox != "box" {
		t.Fatalf("snapshots %+v, want %s made again", snaps, name)
	}
}

// The cache can be behind the operator's own write of a move that went
// back. No next pod is made for it.
func TestNoNextPodIsMadeForAMoveThatWentBack(t *testing.T) {
	sb := newSandbox("box", nil)
	// Since is now: the copy in the cache, in Starting, is within its limit.
	sb.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, PodName: "box", NodeName: "node-1", Saves: 1,
		Move: &v1alpha1.SandboxMove{Step: v1alpha1.MoveFailed, From: "node-1", Pod: "box", PodUID: "uid-pod", Snapshot: "box-move1", Image: snapImage, Attempts: 1,
			Since: metav1.Now()}}
	s := newScheme(t)
	yes := true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: ns, UID: "uid-pod", OwnerReferences: []metav1.OwnerReference{{
		APIVersion: v1alpha1.GroupVersion.String(), Kind: "Sandbox", Name: "box", UID: sb.UID, Controller: &yes}}}}
	running(pod)
	server := fake.NewClientBuilder().WithScheme(s).WithObjects(sb, pod,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: corev1.NodeSpec{Unschedulable: true}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}).
		WithStatusSubresource(&v1alpha1.Sandbox{}).Build()
	cache := interceptor.NewClient(server, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if sb, ok := obj.(*v1alpha1.Sandbox); ok {
			// What the cache held before the write that the move failed.
			sb.Status.Move.Step = v1alpha1.MoveStarting
		}
		return nil
	}})
	made := 0
	cache = interceptor.NewClient(cache, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*corev1.Pod); ok {
			made++
		}
		return c.Create(ctx, obj, opts...)
	}})
	b := &bed{t: t, c: server, r: &SandboxReconciler{Client: cache, APIReader: server, Scheme: s, HelperImage: helper, Moves: true}}
	b.reconcile("box")
	if got := b.podNames(); len(got) != 1 || got[0] != "box" || made != 0 {
		t.Fatalf("pods %v, %d made: want no next pod", got, made)
	}
}

// AgentOn sees a node agent of the release on a node: a pod of the agent
// there that runs, or starts, and is not being deleted.
func TestAgentOnSeesTheNodeAgentOfANode(t *testing.T) {
	agent := func(name, node, release string, phase corev1.PodPhase, deleting bool) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "sys", Labels: map[string]string{
			"app.kubernetes.io/name": "boxfork", "app.kubernetes.io/component": "agent", "app.kubernetes.io/instance": release}},
			Spec: corev1.PodSpec{NodeName: node}, Status: corev1.PodStatus{Phase: phase}}
		if deleting {
			now := metav1.Now()
			p.DeletionTimestamp, p.Finalizers = &now, []string{"hold"}
		}
		return p
	}
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).
		WithObjects(agent("a1", "node-1", "bf", corev1.PodRunning, false), agent("a2", "node-2", "other", corev1.PodRunning, false),
			agent("a3", "node-3", "bf", corev1.PodRunning, true), agent("a4", "node-4", "bf", corev1.PodFailed, false),
			agent("a5", "node-5", "bf", corev1.PodPending, false)).Build()
	on := AgentOn(c, "sys", "bf")
	for node, want := range map[string]bool{"node-1": true, "node-2": false, "node-3": false, "node-4": false, "node-5": true, "node-6": false} {
		if got, err := on(context.Background(), node); err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", node, got, err, want)
		}
	}
}

// The SandboxSnapshot of a move is made only once the status of the
// Sandbox holds the move: the node agent reads the status to know that it
// must keep the sandbox paused after the save. Also for a save tried again.
func TestTheSnapshotOfAMoveComesAfterTheMoveInTheStatus(t *testing.T) {
	b := runningBox(t)
	server := b.c
	var bad []string
	b.r.Client = interceptor.NewClient(server.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if snap, ok := obj.(*v1alpha1.SandboxSnapshot); ok {
			var sb v1alpha1.Sandbox
			if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "box"}, &sb); err != nil {
				return err
			}
			if mv := sb.Status.Move; mv == nil || mv.Step != v1alpha1.MoveSaving || mv.Snapshot != snap.Name {
				bad = append(bad, snap.Name)
			}
		}
		return c.Create(ctx, obj, opts...)
	}})
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	b.reconcile("box")
	first := b.sandbox("box").Status.Move.Snapshot
	b.saved(first, v1alpha1.SnapshotFailed, "", "no space")
	b.reconcile("box")
	b.reconcile("box")
	if n := len(b.snapshots()); n != 2 || len(bad) != 0 {
		t.Errorf("%d snapshots; made before the status held their move: %v", n, bad)
	}
}

// A budget with the name of a Sandbox that the operator did not make is
// not deleted when moves are off: it is someone else's.
func TestTurningMovesOffLeavesABudgetOfTheSameNameThatTheOperatorDidNotMake(t *testing.T) {
	one := intstr.FromInt32(1)
	theirs := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: ns},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: &one}}
	b := newBed(t, newSandbox("box", nil), theirs)
	b.reconcile("box")
	var pdb policyv1.PodDisruptionBudget
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box"}, &pdb); err != nil {
		t.Errorf("the budget box that the operator did not make: %v", err)
	}
}

package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"boxfork/operator/api/v1alpha1"
)

const snapImage2 = "localhost:30500/boxfork/boxfork-snapshot:box-move2@sha256:4567"

// image is the image of the sandbox's container in a pod.
func (b *bed) image(pod string) string {
	b.t.Helper()
	var p corev1.Pod
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: pod}, &p); err != nil {
		b.t.Fatal(err)
	}
	for _, c := range p.Spec.Containers {
		if c.Name == v1alpha1.ContainerName {
			return c.Image
		}
	}
	return ""
}

// missOnce is a cache that has not seen the pod named name yet, once.
func missOnce(server client.Client, name string) client.Client {
	missed := false
	return interceptor.NewClient(server.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Pod); ok && key.Name == name && !missed {
			missed = true
			return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, name)
		}
		return c.Get(ctx, key, obj, opts...)
	}})
}

// A move that goes back deletes its next pod also when the cache has not
// seen that pod yet: it asks the API server.
func TestAMoveThatGoesBackDeletesTheNextPodTheCacheDoesNotShow(t *testing.T) {
	b, _ := savedBox(t)
	b.reconcile("box")
	if !b.has("box-m1") {
		t.Fatal("no next pod")
	}
	b.r.APIReader = b.c
	b.r.Client = missOnce(b.c, "box-m1")
	b.node("node-1", uncordon)
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv != nil || b.has("box-m1") || !b.has("box") {
		t.Fatalf("after the uncordon: move %+v, pods %v; want only the pod box", mv, b.podNames())
	}
}

// A next pod that an earlier move left, from other files, is never the
// pod a later move ends in: the later move would delete the pod with the
// newer files, and run on the older ones. The operator deletes the pod
// that was left, and the move makes its own next pod.
func TestALaterMoveDoesNotEndInANextPodThatAnEarlierMoveLeft(t *testing.T) {
	b, c := savedBox(t)
	b.reconcile("box")
	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
	// The move goes back, and its next pod stays: the cache did not show it.
	b.r.Client = missOnce(b.c, "box-m1")
	b.node("node-1", uncordon)
	b.reconcile("box")
	b.r.Client = b.c
	if mv := b.sandbox("box").Status.Move; mv != nil {
		t.Fatalf("after the uncordon: %+v", mv)
	}

	c.add(time.Minute)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	snap := b.sandbox("box").Status.Move.Snapshot
	if snap == "box-move1" {
		t.Fatalf("the later move saves as %s again", snap)
	}
	b.saved(snap, v1alpha1.SnapshotReady, snapImage2, "")
	for range 3 {
		b.reconcile("box")
		if b.has("box-m1") && b.image("box-m1") == snapImage2 {
			b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
		}
	}
	st := b.sandbox("box").Status
	if st.Move != nil || st.Moves != 1 || st.Image != snapImage2 || st.PodName != "box-m1" {
		t.Fatalf("after the later move: %+v", st)
	}
	if got := b.image("box-m1"); got != snapImage2 {
		t.Fatalf("the sandbox runs on in a pod of image %s, want the files of the later save %s", got, snapImage2)
	}
	if b.has("box") {
		t.Error("the pod that left is still there")
	}
}

// The operator deletes each pod that the Sandbox controls and does not
// need: not its pod, and not the next pod of the move under way. Two
// healthy pods of one sandbox would let a drain evict one of them.
func TestThePodsASandboxDoesNotNeedAreDeleted(t *testing.T) {
	b := runningBox(t)
	sb := b.sandbox("box")
	at := sb.DeepCopy()
	at.Status.Moves = 1
	stray := podFor(at, helper, "", resource.Quantity{})
	if err := controllerutil.SetControllerReference(sb, stray, b.r.Scheme); err != nil {
		t.Fatal(err)
	}
	theirs := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box-m2", Namespace: ns, Labels: map[string]string{v1alpha1.LabelSandbox: "box"}}}
	for _, p := range []*corev1.Pod{stray, theirs} {
		if err := b.c.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	b.reconcile("box")
	if b.has("box-m1") {
		t.Error("a pod of the Sandbox that it does not need is still there")
	}
	if !b.has("box") || !b.has("box-m2") {
		t.Errorf("pods %v: want the sandbox's pod, and the pod it does not control", b.podNames())
	}
}

// The cache of Sandboxes can be behind the end of a move, while the pod
// that left is still going and the next pod is the sandbox's now. That
// pod is not deleted as one the Sandbox does not need.
func TestTheNextPodIsNotDeletedWhileTheCacheIsBehindTheEndOfTheMove(t *testing.T) {
	for _, alive := range []bool{false, true} {
		sb := newSandbox("box", nil)
		sb.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, PodName: "box-m1", NodeName: "node-2", Moves: 1, Saves: 1, Image: snapImage}
		s := newScheme(t)
		next := podFor(sb, helper, "", resource.Quantity{})
		old := podFor(newSandbox("box", nil), helper, "", resource.Quantity{})
		for _, p := range []*corev1.Pod{next, old} {
			if err := controllerutil.SetControllerReference(sb, p, s); err != nil {
				t.Fatal(err)
			}
			running(p)
		}
		next.Spec.NodeName = "node-2"
		now := metav1.Now()
		old.UID, old.DeletionTimestamp, old.Finalizers = "uid-pod", &now, []string{"hold"}
		server := fake.NewClientBuilder().WithScheme(s).WithObjects(sb, next, old,
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: corev1.NodeSpec{Unschedulable: true}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}).
			WithStatusSubresource(&v1alpha1.Sandbox{}).Build()
		cache := interceptor.NewClient(server, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			switch o := obj.(type) {
			case *v1alpha1.Sandbox:
				// What the cache held before the write of the end of the move.
				// An older version: a write from it conflicts.
				o.ResourceVersion = "1"
				o.Status.Moves, o.Status.Image, o.Status.PodName, o.Status.NodeName = 0, "", "box", "node-1"
				o.Status.Move = &v1alpha1.SandboxMove{Step: v1alpha1.MoveStarting, From: "node-1", Pod: "box", PodUID: "uid-pod",
					Snapshot: "box-move1", Attempts: 1, Image: snapImage, Since: metav1.Now()}
			case *corev1.Pod:
				if alive && o.Name == "box" {
					// Nor has the cache seen the delete of the pod that left.
					o.DeletionTimestamp = nil
				}
			}
			return nil
		}})
		b := &bed{t: t, c: server, r: &SandboxReconciler{Client: cache, APIReader: server, Scheme: s, HelperImage: helper, Moves: true}}
		b.reconcile("box")
		b.node("node-1", uncordon)
		b.reconcile("box")
		if !b.has("box-m1") {
			t.Fatalf("the cache shows the pod that left alive %v: the sandbox's pod box-m1 was deleted: pods %v", alive, b.podNames())
		}
	}
}

// A next pod that an earlier move left is still going when the node is
// cordoned again. The later move waits until it is gone, and does not take
// its end for the end of its own next pod.
func TestALaterMoveWaitsForTheNextPodOfAnEarlierMoveToGo(t *testing.T) {
	b, c := savedBox(t)
	b.reconcile("box")
	b.setPod("box-m1", func(p *corev1.Pod) { p.Finalizers = []string{"hold"} })
	b.node("node-1", uncordon)
	b.reconcile("box")
	var p corev1.Pod
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box-m1"}, &p); err != nil || p.DeletionTimestamp.IsZero() {
		t.Fatalf("the next pod of the move that went back: %v, %+v", err, p.ObjectMeta)
	}

	c.add(time.Minute)
	b.node("node-1", cordon)
	b.reconcile("box")
	b.reconcile("box")
	b.saved(b.sandbox("box").Status.Move.Snapshot, v1alpha1.SnapshotReady, snapImage2, "")
	b.reconcile("box")
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv == nil || mv.Step != v1alpha1.MoveStarting {
		t.Fatalf("while the earlier next pod goes: %+v", mv)
	}
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box-m1"}, &p); err != nil {
		t.Fatal(err)
	}
	p.Finalizers = nil
	if err := b.c.Update(context.Background(), &p); err != nil {
		t.Fatal(err)
	}
	if b.has("box-m1") {
		t.Fatal("the earlier next pod is still there")
	}
	b.reconcile("box")
	b.reconcile("box")
	if !b.has("box-m1") || b.image("box-m1") != snapImage2 {
		t.Fatalf("pods %v: want a next pod of the later save", b.podNames())
	}
	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
	b.reconcile("box")
	if st := b.sandbox("box").Status; st.Move != nil || st.Moves != 1 || st.Image != snapImage2 {
		t.Fatalf("after the move: %+v", st)
	}
}

// budgeted are the pods that the budget of the Sandbox counts.
func (b *bed) budgeted(name string) []string {
	b.t.Helper()
	var pdb policyv1.PodDisruptionBudget
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &pdb); err != nil {
		b.t.Fatal(err)
	}
	sel, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
	if err != nil {
		b.t.Fatal(err)
	}
	var out []string
	for _, p := range b.pods() {
		if sel.Matches(labels.Set(p.Labels)) {
			out = append(out, p.Name)
		}
	}
	return out
}

// The budget of a sandbox counts only the pod that the sandbox runs in.
// While the next pod of a move starts, it counts the pod that leaves and
// not the next pod: with two healthy pods counted, a drain would evict the
// pod that leaves before the move ends, and the move could not go back.
// Once the move ends, the budget counts the next pod.
func TestTheBudgetCountsOnlyThePodTheSandboxRunsIn(t *testing.T) {
	b, _ := savedBox(t)
	b.reconcile("box")
	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
	b.r.ProbeNetwork = func(context.Context, string) bool { return false }
	b.reconcile("box")
	if !b.sandbox("box").Moving() {
		t.Fatal("the move ended before the network policy applies to the next pod")
	}
	if got := b.budgeted("box"); len(got) != 1 || got[0] != "box" {
		t.Fatalf("while the next pod runs and the move waits for the policy, the budget counts %v; want only the pod that leaves", got)
	}
	b.r.ProbeNetwork = func(context.Context, string) bool { return true }
	b.reconcile("box")
	if st := b.sandbox("box").Status; st.Move != nil || st.Moves != 1 {
		t.Fatalf("after the policy applies: %+v", st)
	}
	if got := b.budgeted("box"); len(got) != 1 || got[0] != "box-m1" {
		t.Fatalf("in the run that ends the move, the budget comes to count %v; want the next pod box-m1", got)
	}
}

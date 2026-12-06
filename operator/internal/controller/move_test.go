package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"boxfork/operator/api/v1alpha1"
)

const snapImage = "localhost:30500/boxfork/boxfork-snapshot:box-move1@sha256:0123"

// newMoveBed is a bed with moves on, two nodes that take sandboxes, and the
// Sandboxes given.
func newMoveBed(t *testing.T, objs ...client.Object) *bed {
	t.Helper()
	s := newScheme(t)
	objs = append(objs,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}})
	c := withUIDs(fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Sandbox{}, &v1alpha1.SandboxSnapshot{}).Build())
	return &bed{t: t, c: c, r: &SandboxReconciler{Client: c, Scheme: s, HelperImage: helper, Moves: true}}
}

// withUIDs gives each object made through the client a UID of its own, and
// refuses a delete whose UID precondition does not match, as the API server
// does. The fake client does neither.
func withUIDs(c client.WithWatch) client.WithWatch {
	n := 0
	return interceptor.NewClient(c, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				n++
				obj.SetUID(types.UID(fmt.Sprintf("uid-%s-%d", obj.GetName(), n)))
			}
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			o := &client.DeleteOptions{}
			o.ApplyOptions(opts)
			if o.Preconditions != nil && o.Preconditions.UID != nil {
				now := obj.DeepCopyObject().(client.Object)
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), now); err != nil {
					return err
				}
				if now.GetUID() != *o.Preconditions.UID {
					return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, obj.GetName(),
						fmt.Errorf("the UID in the precondition (%s) does not match the UID in record (%s)", *o.Preconditions.UID, now.GetUID()))
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
}

func (b *bed) node(name string, f func(*corev1.Node)) {
	b.t.Helper()
	var n corev1.Node
	if err := b.c.Get(context.Background(), types.NamespacedName{Name: name}, &n); err != nil {
		b.t.Fatal(err)
	}
	f(&n)
	if err := b.c.Update(context.Background(), &n); err != nil {
		b.t.Fatal(err)
	}
}

func cordon(n *corev1.Node)   { n.Spec.Unschedulable = true }
func uncordon(n *corev1.Node) { n.Spec.Unschedulable = false }

func (b *bed) snapshots() []v1alpha1.SandboxSnapshot {
	b.t.Helper()
	var list v1alpha1.SandboxSnapshotList
	if err := b.c.List(context.Background(), &list, client.InNamespace(ns)); err != nil {
		b.t.Fatal(err)
	}
	return list.Items
}

// saved ends a SandboxSnapshot as the node agent would.
func (b *bed) saved(name string, phase v1alpha1.SnapshotPhase, image, msg string) {
	b.t.Helper()
	var s v1alpha1.SandboxSnapshot
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &s); err != nil {
		b.t.Fatal(err)
	}
	s.Status = v1alpha1.SandboxSnapshotStatus{Phase: phase, Image: image, NodeName: "node-1", Attempts: 1, Message: msg}
	if err := b.c.Status().Update(context.Background(), &s); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bed) podNames() []string {
	var names []string
	for _, p := range b.pods() {
		names = append(names, p.Name)
	}
	return names
}

// runningBox is a bed with the Sandbox box running on node-1.
func runningBox(t *testing.T) *bed {
	t.Helper()
	b := newMoveBed(t, newSandbox("box", nil))
	b.reconcile("box")
	b.setPod("box", running)
	b.reconcile("box")
	if st := b.sandbox("box").Status; st.Phase != v1alpha1.PhaseRunning || st.Move != nil {
		t.Fatalf("before the cordon: %+v", st)
	}
	return b
}

// Each Sandbox gets a PodDisruptionBudget that refuses each eviction of its
// pod: kubectl drain and the autoscalers then wait for the operator to move
// the sandbox, and do not delete its files.
func TestEachSandboxHasABudgetThatRefusesTheEvictionOfItsPod(t *testing.T) {
	b := newMoveBed(t, newSandbox("box", nil))
	b.reconcile("box")
	var pdb policyv1.PodDisruptionBudget
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box"}, &pdb); err != nil {
		t.Fatalf("no PodDisruptionBudget: %v", err)
	}
	if pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntValue() != 1 || pdb.Spec.MaxUnavailable != nil {
		t.Errorf("budget: minAvailable %v, maxUnavailable %v; want minAvailable 1, which works for pods of any owner", pdb.Spec.MinAvailable, pdb.Spec.MaxUnavailable)
	}
	if sel := pdb.Spec.Selector; sel == nil || len(sel.MatchLabels) != 1 || sel.MatchLabels[v1alpha1.LabelSandbox] != "box" {
		t.Errorf("selector: %+v", pdb.Spec.Selector)
	}
	if len(pdb.OwnerReferences) != 1 || pdb.OwnerReferences[0].UID != "uid-box" {
		t.Errorf("owners: %+v; want the Sandbox, so that the budget goes with it", pdb.OwnerReferences)
	}
	pods := b.pods()
	if len(pods) != 1 || pods[0].Labels[v1alpha1.LabelSandbox] != "box" {
		t.Fatalf("pods: %v", b.podNames())
	}

	without := newBed(t, newSandbox("box", nil))
	without.reconcile("box")
	if err := without.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box"}, &pdb); !apierrors.IsNotFound(err) {
		t.Errorf("without moves: %v, want no budget", err)
	}
}

func TestASandboxOnACordonedNodeMovesWithItsFilesUnderItsName(t *testing.T) {
	b := runningBox(t)
	if n := len(b.snapshots()); n != 0 {
		t.Fatalf("a node that takes sandboxes: %d snapshots", n)
	}

	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	b.reconcile("box")
	sb := b.sandbox("box")
	mv := sb.Status.Move
	if mv == nil || mv.Step != v1alpha1.MoveSaving || mv.From != "node-1" || mv.Pod != "box" || mv.Attempts != 1 {
		t.Fatalf("move: %+v", mv)
	}
	if sb.Status.Phase != v1alpha1.PhaseRunning || !sb.Moving() {
		t.Errorf("while its files are saved: phase %s, moving %v", sb.Status.Phase, sb.Moving())
	}
	snaps := b.snapshots()
	if len(snaps) != 1 || snaps[0].Name != mv.Snapshot || snaps[0].Spec.Sandbox != "box" {
		t.Fatalf("snapshots: %+v, want one of box named %s", snaps, mv.Snapshot)
	}
	if o := snaps[0].OwnerReferences; len(o) != 1 || o[0].UID != "uid-box" || (o[0].BlockOwnerDeletion != nil && *o[0].BlockOwnerDeletion) {
		t.Errorf("owners of the snapshot: %+v; want the Sandbox, not blocking its deletion", o)
	}
	if got := b.podNames(); len(got) != 1 || got[0] != "box" {
		t.Fatalf("while the files are saved the pod stays: %v", got)
	}

	b.saved(mv.Snapshot, v1alpha1.SnapshotReady, snapImage, "")
	b.reconcile("box")
	sb = b.sandbox("box")
	// The sandbox is that of the pod that leaves until the next pod runs.
	if mv := sb.Status.Move; mv == nil || mv.Step != v1alpha1.MoveStarting || mv.Image != snapImage || sb.Status.Moves != 0 || sb.Status.Image != "" {
		t.Fatalf("after the save: moves %d, image %q, move %+v", sb.Status.Moves, sb.Status.Image, sb.Status.Move)
	}
	b.reconcile("box")
	b.reconcile("box")
	if got := b.podNames(); len(got) != 2 || got[0] != "box" || got[1] != "box-m1" {
		t.Fatalf("pods: %v, want the pod that leaves, frozen, and box-m1 made", got)
	}
	var p corev1.Pod
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "box-m1"}, &p); err != nil {
		t.Fatal(err)
	}
	if p.Spec.Containers[0].Image != snapImage || p.Labels[v1alpha1.LabelSandbox] != "box" || !metav1.IsControlledBy(&p, sb) {
		t.Errorf("the new pod: image %s, labels %v, owners %+v", p.Spec.Containers[0].Image, p.Labels, p.OwnerReferences)
	}
	if p.Spec.Hostname != "box" {
		t.Errorf("host name %q: the sandbox keeps its host name", p.Spec.Hostname)
	}

	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
	b.reconcile("box")
	st := b.sandbox("box").Status
	if st.Move != nil || st.Phase != v1alpha1.PhaseRunning || st.NodeName != "node-2" || st.PodName != "box-m1" || st.Moves != 1 || st.Image != snapImage {
		t.Fatalf("after the move: %+v", st)
	}
	if got := b.podNames(); len(got) != 1 || got[0] != "box-m1" {
		t.Fatalf("pods after the move: %v, want the pod that left deleted", got)
	}
	before := b.sandbox("box").ResourceVersion
	b.reconcile("box")
	if after := b.sandbox("box").ResourceVersion; after != before || len(b.snapshots()) != 1 || len(b.pods()) != 1 {
		t.Errorf("a reconcile after the move changed something: version %s to %s, %d snapshots, pods %v", before, after, len(b.snapshots()), b.podNames())
	}

	// The node that it left takes sandboxes again; the sandbox stays where
	// it is.
	b.node("node-1", uncordon)
	b.reconcile("box")
	if st := b.sandbox("box").Status; st.Move != nil || st.PodName != "box-m1" {
		t.Errorf("after the uncordon: %+v", st)
	}
}

// The new pod is handed out only once the network policy applies to it, as
// a new sandbox is.
func TestAMoveEndsWhenTheNetworkPolicyAppliesToTheNewPod(t *testing.T) {
	b := runningBox(t)
	enforced := true
	var probed []string
	b.r.ProbeNetwork = func(_ context.Context, ip string) bool { probed = append(probed, ip); return enforced }
	b.reconcile("box")
	if !meta.IsStatusConditionTrue(b.sandbox("box").Status.Conditions, v1alpha1.ConditionNetworkPolicy) {
		t.Fatal("the first pod: no policy")
	}
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	b.saved(b.sandbox("box").Status.Move.Snapshot, v1alpha1.SnapshotReady, snapImage, "")
	b.reconcile("box")
	b.reconcile("box")
	enforced = false
	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2"; p.Status.PodIP = "10.244.1.9" })
	b.reconcile("box")
	if st := b.sandbox("box").Status; !b.sandbox("box").Moving() || st.Move.Step != v1alpha1.MoveStarting {
		t.Fatalf("the new pod runs without the policy: move %+v", st.Move)
	}
	enforced = true
	b.reconcile("box")
	sb := b.sandbox("box")
	if sb.Moving() || !meta.IsStatusConditionTrue(sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy) {
		t.Fatalf("with the policy: move %+v, conditions %+v", sb.Status.Move, sb.Status.Conditions)
	}
	if c := meta.FindStatusCondition(sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy); c.LastTransitionTime.Time.Before(sb.Status.Conditions[0].LastTransitionTime.Time) {
		t.Errorf("the condition is that of the pod that left: %+v", c)
	}
	if probed[len(probed)-1] != "10.244.1.9" {
		t.Errorf("probed %v, want the new pod's address last", probed)
	}
}

func TestASaveThatFailsIsTriedAgainThenTheMoveFailsAndTheSandboxStays(t *testing.T) {
	b := runningBox(t)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	names := map[string]bool{}
	for i := 1; i <= maxMoveAttempts; i++ {
		mv := b.sandbox("box").Status.Move
		if mv == nil || mv.Step != v1alpha1.MoveSaving || int(mv.Attempts) != i || names[mv.Snapshot] {
			t.Fatalf("attempt %d: move %+v", i, mv)
		}
		names[mv.Snapshot] = true
		b.reconcile("box")
		b.saved(mv.Snapshot, v1alpha1.SnapshotFailed, "", "the registry is full")
		b.reconcile("box")
	}
	sb := b.sandbox("box")
	mv := sb.Status.Move
	if mv == nil || mv.Step != v1alpha1.MoveFailed || !strings.Contains(mv.Message, "the registry is full") || sb.Moving() {
		t.Fatalf("after %d failed saves: %+v", maxMoveAttempts, mv)
	}
	if sb.Status.Phase != v1alpha1.PhaseRunning || len(b.pods()) != 1 || b.pods()[0].Name != "box" {
		t.Fatalf("the sandbox must run on where it is: phase %s, pods %v", sb.Status.Phase, b.podNames())
	}
	b.reconcile("box")
	if n := len(b.snapshots()); n != maxMoveAttempts {
		t.Errorf("a failed move made more snapshots: %d", n)
	}

	// Once the node takes sandboxes again the failed move is let go, and a
	// later cordon starts a new one.
	b.node("node-1", uncordon)
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv != nil {
		t.Fatalf("after the uncordon: %+v", mv)
	}
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	if mv := b.sandbox("box").Status.Move; mv == nil || mv.Step != v1alpha1.MoveSaving || names[mv.Snapshot] {
		t.Errorf("a new cordon: %+v", mv)
	}
}

// A node back in use lets go of the move at once: the node agent lets the
// sandbox run on, and a save that ends later changes nothing.
func TestASaveThatFailsOnANodeBackInUseEndsTheMove(t *testing.T) {
	b := runningBox(t)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	snap := b.sandbox("box").Status.Move.Snapshot
	b.node("node-1", uncordon)
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv != nil {
		t.Fatalf("a save under way after the uncordon: %+v, want the move let go", mv)
	}
	b.saved(snap, v1alpha1.SnapshotFailed, "", "no space")
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv != nil || len(b.snapshots()) != 1 {
		t.Errorf("move %+v, %d snapshots; want the move let go and no new save", mv, len(b.snapshots()))
	}
}

func TestASandboxThatEndsWhileItsFilesAreSavedIsNotMoved(t *testing.T) {
	b := runningBox(t)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	snap := b.sandbox("box").Status.Move.Snapshot
	b.setPod("box", func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodSucceeded
		p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
	})
	b.reconcile("box")
	b.saved(snap, v1alpha1.SnapshotReady, snapImage, "")
	b.reconcile("box")
	b.reconcile("box")
	st := b.sandbox("box").Status
	if st.Phase != v1alpha1.PhaseSucceeded || st.Move != nil || st.Moves != 0 {
		t.Fatalf("status: %+v", st)
	}
	if got := b.podNames(); len(got) != 1 || got[0] != "box" {
		t.Errorf("pods: %v, want no new pod", got)
	}
}

// A pod that has not run yet has no files to save: the scheduler puts its
// next pod on another node once the eviction, which the budget lets through
// for a pod that waits, removed it.
func TestASandboxThatDidNotRunIsNotMoved(t *testing.T) {
	b := newMoveBed(t, newSandbox("box", nil))
	b.reconcile("box")
	b.setPod("box", func(p *corev1.Pod) { p.Spec.NodeName = "node-1" })
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	if mv := b.sandbox("box").Status.Move; mv != nil || len(b.snapshots()) != 0 {
		t.Errorf("move %+v, %d snapshots", mv, len(b.snapshots()))
	}
}

func TestWithoutMovesACordonChangesNothing(t *testing.T) {
	b := newMoveBed(t, newSandbox("box", nil))
	b.r.Moves = false
	b.reconcile("box")
	b.setPod("box", running)
	b.node("node-1", cordon)
	b.reconcile("box") // the move, in the status
	b.reconcile("box") // its SandboxSnapshot
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv != nil || len(b.snapshots()) != 0 {
		t.Errorf("move %+v, %d snapshots", mv, len(b.snapshots()))
	}
}

// A node is left by its sandboxes when it is cordoned, as kubectl drain
// does first, or when an autoscaler marks it to be removed.
func TestTheNodesThatSandboxesLeave(t *testing.T) {
	taint := func(key string, effect corev1.TaintEffect) corev1.Node {
		return corev1.Node{Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: key, Effect: effect}}}}
	}
	for _, c := range []struct {
		name string
		node corev1.Node
		want bool
	}{
		{"in use", corev1.Node{}, false},
		{"cordoned", corev1.Node{Spec: corev1.NodeSpec{Unschedulable: true}}, true},
		{"the taint of a cordon", taint(corev1.TaintNodeUnschedulable, corev1.TaintEffectNoSchedule), true},
		{"the cluster autoscaler removes it", taint("ToBeDeletedByClusterAutoscaler", corev1.TaintEffectNoSchedule), true},
		{"Karpenter removes it", taint("karpenter.sh/disrupted", corev1.TaintEffectNoSchedule), true},
		{"a GPU node", taint(v1alpha1.GPUResource, corev1.TaintEffectNoSchedule), false},
		// A node that does not answer is not drained: its agent cannot save.
		{"not ready", taint(corev1.TaintNodeNotReady, corev1.TaintEffectNoExecute), false},
		{"a taint that only prefers", taint("ToBeDeletedByClusterAutoscaler", corev1.TaintEffectPreferNoSchedule), false},
	} {
		if got := leaving(&c.node); got != c.want {
			t.Errorf("%s: leaving %v, want %v", c.name, got, c.want)
		}
	}
}

// A change to a node wakes the Sandboxes whose pods are on it, and no
// others.
func TestACordonWakesTheSandboxesOfTheNode(t *testing.T) {
	a, other := newSandbox("a", nil), newSandbox("other", nil)
	a.Status.NodeName, other.Status.NodeName = "node-1", "node-2"
	b := newMoveBed(t, a, other)
	got := b.r.sandboxesOn(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})
	if len(got) != 1 || got[0].Name != "a" || got[0].Namespace != ns {
		t.Errorf("requests: %+v", got)
	}
}

// The operator reads Sandboxes from its cache, which can lag behind its own
// write of the end of a move: the cache still shows the move, and the pod
// that left, which is gone. The sandbox has not failed, and no other next
// pod is made.
func TestAMoveGoesOnWhileTheCacheLags(t *testing.T) {
	sb := newSandbox("box", nil)
	sb.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, PodName: "box-m1", NodeName: "node-2", Moves: 1, Saves: 1, Image: snapImage}
	s := newScheme(t)
	next := podFor(sb, helper, "", resource.Quantity{})
	if err := controllerutil.SetControllerReference(sb, next, s); err != nil {
		t.Fatal(err)
	}
	running(next)
	next.Spec.NodeName = "node-2"
	server := fake.NewClientBuilder().WithScheme(s).WithObjects(sb, next,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: corev1.NodeSpec{Unschedulable: true}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}).
		WithStatusSubresource(&v1alpha1.Sandbox{}).Build()
	cache := interceptor.NewClient(server, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if sb, ok := obj.(*v1alpha1.Sandbox); ok {
			// What the cache held before the write of the end of the move.
			sb.Status.Moves, sb.Status.Image, sb.Status.PodName, sb.Status.NodeName = 0, "", "box", "node-1"
			sb.Status.Move = &v1alpha1.SandboxMove{Step: v1alpha1.MoveStarting, From: "node-1", Pod: "box", PodUID: "uid-pod", Snapshot: "box-move1", Attempts: 1, Image: snapImage}
		}
		return nil
	}})
	b := &bed{t: t, c: server, r: &SandboxReconciler{Client: cache, APIReader: server, Scheme: s, HelperImage: helper, Moves: true}}
	b.reconcile("box")
	if got := b.podNames(); len(got) != 1 || got[0] != "box-m1" {
		t.Fatalf("pods: %v, want only the next pod box-m1", got)
	}
	if st := b.sandbox("box").Status; st.Phase != v1alpha1.PhaseRunning || st.Move != nil || st.NodeName != "node-2" || st.Moves != 1 {
		t.Errorf("status: %+v", st)
	}
}

func TestTheSnapshotsOfMovesHaveNamesOfTheirOwnWithinTheLimit(t *testing.T) {
	sb := newSandbox(strings.Repeat("a", 63), nil)
	seen := map[string]bool{}
	for i := 0; i < 12; i++ {
		name := nextSave(sb)
		if len(name) > 63 || seen[name] {
			t.Fatalf("save %d: %q (%d characters), seen before %v", i+1, name, len(name), seen[name])
		}
		seen[name] = true
	}
	if other := nextSave(newSandbox(strings.Repeat("a", 62)+"b", nil)); seen[other] {
		t.Errorf("two Sandboxes share the name %s", other)
	}
}

// A status write that loses to a change made meanwhile is done again. The
// log says each step of a move once: after the write that makes the step.
func TestTheLogSaysEachStepOfAMoveOnceWhenAWriteConflicts(t *testing.T) {
	s := newScheme(t)
	conflicts := 0
	server := fake.NewClientBuilder().WithScheme(s).WithObjects(newSandbox("box", nil),
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}).
		WithStatusSubresource(&v1alpha1.Sandbox{}, &v1alpha1.SandboxSnapshot{}).Build()
	c := interceptor.NewClient(server, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if _, ok := obj.(*v1alpha1.Sandbox); ok && conflicts > 0 {
			conflicts--
			return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("sandboxes").GroupResource(), obj.GetName(), errors.New("changed meanwhile"))
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}})
	var lines []string
	ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{}))
	b := &bed{t: t, c: server, r: &SandboxReconciler{Client: c, Scheme: s, HelperImage: helper, Moves: true}}
	reconcile := func() {
		t.Helper()
		if _, err := b.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "box"}}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	b.setPod("box", running)
	reconcile()

	b.node("node-1", cordon)
	conflicts = 1
	reconcile()
	reconcile()
	reconcile()
	b.saved(b.sandbox("box").Status.Move.Snapshot, v1alpha1.SnapshotReady, snapImage, "")
	reconcile()
	reconcile()
	b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
	conflicts = 1
	reconcile()
	reconcile()
	if st := b.sandbox("box").Status; st.Move != nil || st.NodeName != "node-2" {
		t.Fatalf("the move did not end: %+v", st)
	}
	count := func(msg string) int {
		n := 0
		for _, l := range lines {
			if strings.Contains(l, `"msg"="`+msg+`"`) {
				n++
			}
		}
		return n
	}
	if n := count("moving a sandbox off a node that is to be emptied"); n != 1 {
		t.Errorf("the start of the move is in the log %d times, want 1: %q", n, lines)
	}
	if n := count("a sandbox moved"); n != 1 {
		t.Errorf("the end of the move is in the log %d times, want 1: %q", n, lines)
	}
}

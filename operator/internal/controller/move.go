package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"boxfork/operator/api/v1alpha1"
)

// maxMoveAttempts is how many saves a move tries before it fails.
const maxMoveAttempts = 3

// leavingTaints are the taints that mark a node to be emptied. kubectl
// cordon and drain set Unschedulable, and with it the first one.
var leavingTaints = map[string]bool{
	corev1.TaintNodeUnschedulable:    true,
	"ToBeDeletedByClusterAutoscaler": true,
	"karpenter.sh/disrupted":         true,
}

// leaving reports whether a node is to be emptied: the sandboxes on it move
// to other nodes.
func leaving(n *corev1.Node) bool {
	if n.Spec.Unschedulable {
		return true
	}
	for _, t := range n.Spec.Taints {
		if leavingTaints[t.Key] && (t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute) {
			return true
		}
	}
	return false
}

func (r *SandboxReconciler) nodeLeaving(ctx context.Context, name string) bool {
	if name == "" {
		return false
	}
	var n corev1.Node
	if err := r.Client.Get(ctx, types.NamespacedName{Name: name}, &n); err != nil {
		// A node that is gone took its pods with it: nothing is left to save.
		return false
	}
	return leaving(&n)
}

// sandboxesOn is the Sandboxes to look at again when a node changes: those
// whose pod is on it, and those whose move from it failed.
func (r *SandboxReconciler) sandboxesOn(ctx context.Context, n *corev1.Node) []reconcile.Request {
	var list v1alpha1.SandboxList
	if err := r.Client.List(ctx, &list); err != nil {
		log.FromContext(ctx).Error(err, "listing the Sandboxes of a node that changed", "node", n.Name)
		return nil
	}
	var out []reconcile.Request
	for _, sb := range list.Items {
		if sb.Status.NodeName == n.Name || (sb.Status.Move != nil && sb.Status.Move.From == n.Name) {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}})
		}
	}
	return out
}

// ensureBudget gives the Sandbox a PodDisruptionBudget that refuses each
// eviction of its pod. kubectl drain and the autoscalers evict through the
// eviction API, which then waits while the operator moves the sandbox. A
// pod that does not run yet, or has ended, is evicted all the same: it has
// no files to lose.
func (r *SandboxReconciler) ensureBudget(ctx context.Context, sb *v1alpha1.Sandbox) error {
	var pdb policyv1.PodDisruptionBudget
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}, &pdb)
	if !apierrors.IsNotFound(err) {
		return err
	}
	// minAvailable, and not maxUnavailable: Kubernetes takes it for pods
	// of any owner, a Sandbox too.
	one := intstr.FromInt32(1)
	pdb = policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: sb.Name, Namespace: sb.Namespace, Labels: map[string]string{"app.kubernetes.io/managed-by": "boxfork-operator"}},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &one,
			Selector:     &metav1.LabelSelector{MatchLabels: map[string]string{v1alpha1.LabelSandbox: sb.Name}},
		},
	}
	if err := controllerutil.SetOwnerReference(sb, &pdb, r.Scheme); err != nil {
		return err
	}
	if err := r.Client.Create(ctx, &pdb); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("making the PodDisruptionBudget of Sandbox %s: %w", sb.Name, err)
	}
	return nil
}

// nextSave counts one more save of the Sandbox and names its
// SandboxSnapshot. The name comes from the status alone: a run after a crash
// before the status was written makes the same name again and finds the
// SandboxSnapshot an earlier run made. A later save never gets the name of
// an earlier one, which may have failed.
func nextSave(sb *v1alpha1.Sandbox) string {
	sb.Status.Saves++
	suffix := "-move" + strconv.Itoa(int(sb.Status.Saves))
	base := sb.Name
	if len(base)+len(suffix) > 63 {
		sum := sha256.Sum256([]byte(sb.Name))
		base = base[:63-len(suffix)-9] + "-" + hex.EncodeToString(sum[:4])
	}
	return base + suffix
}

// runs reports whether the sandbox's container runs in the pod.
func runs(pod *corev1.Pod) bool {
	return pod != nil && pod.DeletionTimestamp.IsZero() && observe(pod).phase == v1alpha1.PhaseRunning
}

// move moves a running sandbox off a node that is to be emptied, one step
// each run, from what exists: the status, the SandboxSnapshot and the pods.
// pod is the Sandbox's pod now, nil if it has none. It reports whether it
// changed the status.
//
//	no move  -> Saving:   the pod runs on a node that is to be emptied
//	Saving   -> Starting: the agent saved the files; the next pod gets them
//	Saving   -> Failed:   maxMoveAttempts saves failed
//	Starting -> no move:  the next pod runs, under the network policy
//	Failed   -> no move:  the node takes sandboxes again
func (r *SandboxReconciler) move(ctx context.Context, sb *v1alpha1.Sandbox, pod *corev1.Pod) (bool, error) {
	mv := sb.Status.Move
	if sb.Status.Phase.Terminal() {
		// It ended, by itself or as its pod was lost: nothing to move.
		sb.Status.Move = nil
		return mv != nil, nil
	}
	if mv == nil {
		if sb.Status.Phase != v1alpha1.PhaseRunning || !runs(pod) || !r.nodeLeaving(ctx, pod.Spec.NodeName) {
			return false, nil
		}
		sb.Status.Move = &v1alpha1.SandboxMove{
			Step: v1alpha1.MoveSaving, From: pod.Spec.NodeName, Pod: pod.Name, PodUID: pod.UID,
			Snapshot: nextSave(sb), Attempts: 1, Started: metav1.Now(),
			Message: "the node agent saves the files of the sandbox",
		}
		return true, r.save(ctx, sb)
	}

	switch mv.Step {
	case v1alpha1.MoveSaving:
		var snap v1alpha1.SandboxSnapshot
		err := r.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: mv.Snapshot}, &snap)
		if apierrors.IsNotFound(err) {
			return false, r.save(ctx, sb)
		}
		if err != nil {
			return false, err
		}
		phase, why := snap.Status.Phase, snap.Status.Message
		if snap.Spec.Sandbox != sb.Name || !isOwner(sb, &snap) {
			phase, why = v1alpha1.SnapshotFailed, "a SandboxSnapshot named "+snap.Name+" is in the way and is not this move's"
		}
		switch phase {
		case v1alpha1.SnapshotReady:
			sb.Status.Moves++
			sb.Status.Image = snap.Status.Image
			mv.Step, mv.Message = v1alpha1.MoveStarting, "the next pod starts from the files on another node"
			// The condition was about the pod that leaves.
			meta.RemoveStatusCondition(&sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy)
			return true, nil
		case v1alpha1.SnapshotFailed:
			switch {
			case !r.nodeLeaving(ctx, mv.From):
				sb.Status.Move = nil
			case mv.Attempts < maxMoveAttempts:
				mv.Attempts++
				mv.Snapshot = nextSave(sb)
				mv.Message = "the save failed and is tried again: " + why
				return true, r.save(ctx, sb)
			default:
				mv.Step = v1alpha1.MoveFailed
				mv.Message = fmt.Sprintf("the files could not be saved in %d tries: %s. The sandbox runs on node %s, and a drain of the node waits. "+
					"Uncordon the node to keep the sandbox there, or delete the Sandbox", mv.Attempts, why, mv.From)
			}
			return true, nil
		}
		return false, nil

	case v1alpha1.MoveStarting:
		// Its files are saved: the pod that leaves goes, and only that pod.
		old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: mv.Pod, Namespace: sb.Namespace}}
		err := r.Client.Delete(ctx, old, client.Preconditions{UID: &mv.PodUID})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return false, fmt.Errorf("deleting the pod %s that leaves node %s: %w", mv.Pod, mv.From, err)
		}
		if runs(pod) && (r.ProbeNetwork == nil || meta.IsStatusConditionTrue(sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy)) {
			sb.Status.Move = nil
			return true, nil
		}
		msg := mv.Message
		switch {
		case pod == nil:
		case runs(pod):
			msg = "the next pod runs; the network policy does not apply to it yet"
		default:
			msg = "the next pod: " + observe(pod).message
		}
		if msg != mv.Message {
			mv.Message = msg
			return true, nil
		}
		return false, nil

	case v1alpha1.MoveFailed:
		if !r.nodeLeaving(ctx, mv.From) {
			sb.Status.Move = nil
			return true, nil
		}
	}
	return false, nil
}

// save makes the SandboxSnapshot of the move, if it is not there.
func (r *SandboxReconciler) save(ctx context.Context, sb *v1alpha1.Sandbox) error {
	labels := map[string]string{v1alpha1.LabelCreatedBy: v1alpha1.CreatedByOperator, v1alpha1.LabelSandbox: sb.Name}
	if rel, ok := sb.Labels[v1alpha1.LabelRelease]; ok {
		labels[v1alpha1.LabelRelease] = rel
	}
	snap := &v1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: sb.Status.Move.Snapshot, Namespace: sb.Namespace, Labels: labels},
		Spec:       v1alpha1.SandboxSnapshotSpec{Sandbox: sb.Name},
	}
	// It goes with the Sandbox, and its deletion does not hold up the
	// Sandbox's: the image a pod runs is on its node by then.
	if err := controllerutil.SetOwnerReference(sb, snap, r.Scheme); err != nil {
		return err
	}
	if err := r.Client.Create(ctx, snap); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("making the SandboxSnapshot %s of a move: %w", snap.Name, err)
	}
	return nil
}

// isOwner reports whether the Sandbox owns the object.
func isOwner(sb *v1alpha1.Sandbox, obj metav1.Object) bool {
	for _, o := range obj.GetOwnerReferences() {
		if o.UID == sb.UID {
			return true
		}
	}
	return false
}

// logMove says in the log what changed in a move, from before, once the
// status that holds the change is written: a run whose write loses to a
// change made meanwhile is done again, and says nothing.
func logMove(ctx context.Context, before *v1alpha1.SandboxMove, sb *v1alpha1.Sandbox) {
	after := sb.Status.Move
	l := log.FromContext(ctx)
	switch {
	case before == nil && after != nil:
		l.Info("moving a sandbox off a node that is to be emptied", "sandbox", sb.Name, "node", after.From)
	case before != nil && after != nil && before.Step != v1alpha1.MoveFailed && after.Step == v1alpha1.MoveFailed:
		l.Info("a sandbox could not move", "sandbox", sb.Name, "node", after.From, "why", after.Message)
	case before != nil && after == nil && before.Step == v1alpha1.MoveStarting && !sb.Status.Phase.Terminal():
		l.Info("a sandbox moved", "sandbox", sb.Name, "from", before.From, "to", sb.Status.NodeName,
			"pod", sb.Status.PodName, "seconds", time.Since(before.Started.Time).Round(100*time.Millisecond).Seconds())
	}
}

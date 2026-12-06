package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

const (
	// maxMoveAttempts is how many saves a move tries before it fails.
	maxMoveAttempts = 3
	// maxMoveRetries is how many times a move that failed starts again
	// while its node stays marked, after retryWait.
	maxMoveRetries = 3
	// The longest a move waits for the node agent to save the files, and
	// for the next pod to run, where the reconciler sets no other.
	defaultSaveTimeout  = 5 * time.Minute
	defaultStartTimeout = 5 * time.Minute
	// agentGrace is how long a save waits for a node agent on the node
	// before the move fails: an agent that is replaced, as in an upgrade
	// of the DaemonSet, is back sooner.
	agentGrace = 30 * time.Second
)

// leavingTaints are the taints that mark a node to be emptied. kubectl
// cordon and drain set Unschedulable, and with it the first one. Karpenter
// before v1 uses karpenter.sh/disruption.
var leavingTaints = map[string]bool{
	corev1.TaintNodeUnschedulable:    true,
	"ToBeDeletedByClusterAutoscaler": true,
	"karpenter.sh/disrupted":         true,
	"karpenter.sh/disruption":        true,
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
// whose pod is on it. A move keeps the node of the pod that leaves in the
// status until it ends.
func (r *SandboxReconciler) sandboxesOn(ctx context.Context, n *corev1.Node) []reconcile.Request {
	var list v1alpha1.SandboxList
	if err := r.Client.List(ctx, &list); err != nil {
		log.FromContext(ctx).Error(err, "listing the Sandboxes of a node that changed", "node", n.Name)
		return nil
	}
	var out []reconcile.Request
	for _, sb := range list.Items {
		if sb.Status.NodeName == n.Name {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}})
		}
	}
	return out
}

// syncBudget gives a Sandbox that may still run, with moves on, a
// PodDisruptionBudget that refuses each eviction of its pod. kubectl drain
// and the autoscalers evict through the eviction API, which then waits
// while the operator moves the sandbox. A pod that does not run yet is
// evicted all the same: it has no files to lose. With moves off, or once
// the sandbox has ended, the operator deletes the budget it made: a budget
// that nothing moves past holds up each drain for ever.
func (r *SandboxReconciler) syncBudget(ctx context.Context, sb *v1alpha1.Sandbox) error {
	var pdb policyv1.PodDisruptionBudget
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}, &pdb)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	want := r.Moves && !sb.Status.Phase.Terminal()
	switch {
	case err == nil && !want:
		if !isOwner(sb, &pdb) {
			return nil
		}
		uid := pdb.UID
		if err := r.Client.Delete(ctx, &pdb, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("deleting the PodDisruptionBudget of Sandbox %s: %w", sb.Name, err)
		}
		return nil
	case err == nil || !want:
		return nil
	}
	// minAvailable, and not maxUnavailable: Kubernetes takes it for pods
	// of any owner, a Sandbox too. The next pod of a move is not counted
	// until the move ends in it: two healthy pods would let a drain evict
	// the pod that leaves before the move ends.
	one := intstr.FromInt32(1)
	pdb = policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: sb.Name, Namespace: sb.Namespace, Labels: map[string]string{"app.kubernetes.io/managed-by": "boxfork-operator"}},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &one,
			Selector: &metav1.LabelSelector{
				MatchLabels:      map[string]string{v1alpha1.LabelSandbox: sb.Name},
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: v1alpha1.LabelMove, Operator: metav1.LabelSelectorOpDoesNotExist}},
			},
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

// AgentOn tells whether a node agent of the release runs on a node: a pod
// of its DaemonSet there that is not being deleted. It reads the pods of
// the agent's namespace on that node from the API server.
func AgentOn(c client.Reader, namespace, release string) func(context.Context, string) (bool, error) {
	sel := client.MatchingLabels{"app.kubernetes.io/name": "boxfork", "app.kubernetes.io/component": "agent"}
	if release != "" {
		sel["app.kubernetes.io/instance"] = release
	}
	return func(ctx context.Context, node string) (bool, error) {
		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.InNamespace(namespace), sel, client.MatchingFields{"spec.nodeName": node}); err != nil {
			return false, err
		}
		for _, p := range pods.Items {
			if p.DeletionTimestamp.IsZero() && (p.Status.Phase == corev1.PodRunning || p.Status.Phase == corev1.PodPending) {
				return true, nil
			}
		}
		return false, nil
	}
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

func (r *SandboxReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// wake is how long until t, at least a moment: when to look again.
func wake(now, t time.Time) time.Duration {
	return max(t.Sub(now), 100*time.Millisecond)
}

// move moves a running sandbox off a node that is to be emptied, one step
// each run, from what exists: the status, the SandboxSnapshot and the pods.
// old is the Sandbox's pod, nil if it has none: in a move, the pod that
// leaves. It reports whether it changed the status, and when to look again.
//
//	no move  -> Saving:   the pod runs on a node that is to be emptied
//	Saving   -> Starting: the agent saved the files, and keeps the pod frozen
//	Saving   -> Failed:   the saves failed, took too long, or no agent runs
//	Starting -> no move:  the next pod runs, under the network policy; the
//	                      pod that leaves is deleted
//	Starting -> Failed:   the next pod did not run in time; it is deleted,
//	                      and the agent lets the pod that was to leave run on
//	any      -> no move:  the node takes sandboxes again, or moves are off:
//	                      the pod that was to leave runs on
//
// A move never leaves the sandbox without a pod: the pod that leaves is
// deleted only once the next pod runs. If it is gone before that, the saved
// files are all the sandbox has, and the move goes on to the next pod.
func (r *SandboxReconciler) move(ctx context.Context, sb *v1alpha1.Sandbox, old *corev1.Pod) (bool, time.Duration, error) {
	mv := sb.Status.Move
	if sb.Status.Phase.Terminal() {
		// It ended, by itself or as its pod was lost: nothing to move.
		sb.Status.Move = nil
		return mv != nil, 0, nil
	}
	now := r.now()
	if mv == nil {
		if !r.Moves || sb.Status.Phase != v1alpha1.PhaseRunning || !runs(old) || !r.nodeLeaving(ctx, old.Spec.NodeName) {
			return false, 0, nil
		}
		at := metav1.NewTime(now)
		sb.Status.Move = &v1alpha1.SandboxMove{
			Step: v1alpha1.MoveSaving, From: old.Spec.NodeName, Pod: old.Name, PodUID: old.UID,
			Snapshot: nextSave(sb), Attempts: 1, Started: at, Since: at,
			Message: "the node agent saves the files of the sandbox",
		}
		// The SandboxSnapshot comes in the next run, once the status holds
		// the move: the node agent reads it there, and keeps the sandbox
		// paused after the save.
		return true, time.Second, nil
	}

	// stays: the pod that leaves is there to go back to.
	stays := old != nil && old.UID == mv.PodUID && old.DeletionTimestamp.IsZero()
	if !r.Moves || !r.nodeLeaving(ctx, mv.From) {
		// Nothing needs to move now. The sandbox stays where it is, if its
		// pod is still there; else the move goes on to the saved files.
		switch {
		case mv.Step == v1alpha1.MoveFailed:
			sb.Status.Move = nil
			return true, 0, nil
		case stays:
			return true, 0, r.back(ctx, sb, stays, "")
		case !r.Moves && mv.Step == v1alpha1.MoveSaving:
			// Moves are off, and the pod that was to leave is gone: the
			// move goes on only if its files are saved.
			saved, err := r.saved(ctx, sb)
			if err != nil {
				return false, 0, err
			}
			if !saved {
				return true, 0, r.back(ctx, sb, stays, "")
			}
		}
	}

	switch mv.Step {
	case v1alpha1.MoveSaving:
		return r.saving(ctx, sb, stays, now)
	case v1alpha1.MoveStarting:
		return r.starting(ctx, sb, old, stays, now)
	case v1alpha1.MoveFailed:
		return r.retry(sb, old, stays, now)
	}
	return false, 0, nil
}

// retryWait is how long a move that failed waits before it starts again,
// after it started again retries times: 30 seconds, then twice as long each
// time.
func retryWait(retries int32) time.Duration {
	return 30 * time.Second << retries
}

// retry starts a move that failed again, from a new save, once it waited
// retryWait, up to maxMoveRetries times: what failed, such as a full quota
// or a short error, can pass. The sandbox runs on in the pod that was to
// leave meanwhile.
func (r *SandboxReconciler) retry(sb *v1alpha1.Sandbox, old *corev1.Pod, stays bool, now time.Time) (bool, time.Duration, error) {
	mv := sb.Status.Move
	if !stays || !runs(old) || sb.Status.Phase != v1alpha1.PhaseRunning || mv.Retries >= maxMoveRetries {
		return false, 0, nil
	}
	at := mv.Since.Add(retryWait(mv.Retries))
	if now.Before(at) {
		return false, wake(now, at), nil
	}
	since := metav1.NewTime(now)
	sb.Status.Move = &v1alpha1.SandboxMove{
		Step: v1alpha1.MoveSaving, From: mv.From, Pod: old.Name, PodUID: old.UID,
		Snapshot: nextSave(sb), Attempts: 1, Retries: mv.Retries + 1, Started: mv.Started, Since: since,
		Message: "the move starts again: the node agent saves the files of the sandbox",
	}
	return true, time.Second, nil
}

func (r *SandboxReconciler) saveTimeout() time.Duration {
	return orDefault(r.SaveTimeout, defaultSaveTimeout)
}

// saved reports whether the SandboxSnapshot of the move is Ready: the
// files of the sandbox are saved.
func (r *SandboxReconciler) saved(ctx context.Context, sb *v1alpha1.Sandbox) (bool, error) {
	var snap v1alpha1.SandboxSnapshot
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Status.Move.Snapshot}, &snap)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return snap.Status.Phase == v1alpha1.SnapshotReady && snap.Spec.Sandbox == sb.Name && isOwner(sb, &snap), nil
}

// saving waits for the node agent to save the files of the pod that leaves.
func (r *SandboxReconciler) saving(ctx context.Context, sb *v1alpha1.Sandbox, stays bool, now time.Time) (bool, time.Duration, error) {
	mv := sb.Status.Move
	deadline := mv.Since.Add(r.saveTimeout())
	var snap v1alpha1.SandboxSnapshot
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: mv.Snapshot}, &snap)
	if apierrors.IsNotFound(err) {
		// Not made yet, as the status that names it is written first, or
		// deleted meanwhile: it is made, under the name in the status.
		return false, wake(now, deadline), r.save(ctx, sb)
	}
	if err != nil {
		return false, 0, err
	}
	phase, why := snap.Status.Phase, snap.Status.Message
	if snap.Spec.Sandbox != sb.Name || !isOwner(sb, &snap) {
		phase, why = v1alpha1.SnapshotFailed, "a SandboxSnapshot named "+snap.Name+" is in the way and is not this move's"
	}
	switch phase {
	case v1alpha1.SnapshotReady:
		mv.Step, mv.Since, mv.Image = v1alpha1.MoveStarting, metav1.NewTime(now), snap.Status.Image
		mv.Message = "the next pod starts from the saved files on another node"
		return true, 0, nil
	case v1alpha1.SnapshotFailed:
		if stays && mv.Attempts < maxMoveAttempts && now.Before(deadline) {
			mv.Attempts++
			mv.Snapshot = nextSave(sb)
			mv.Message = "the save failed and is tried again: " + why
			return true, time.Second, nil
		}
		return true, 0, r.back(ctx, sb, stays, fmt.Sprintf("the files could not be saved in %d tries: %s", mv.Attempts, why))
	}
	if !now.Before(deadline) {
		msg := "the node agent did not start the save"
		if snap.Status.NodeName != "" {
			msg = "the node agent did not end the save: " + snap.Status.Message
		}
		return true, 0, r.back(ctx, sb, stays, fmt.Sprintf("the files were not saved in %s: %s", r.saveTimeout(), msg))
	}
	if snap.Status.NodeName == "" && r.AgentOn != nil {
		if since := now.Sub(mv.Since.Time); since < agentGrace {
			return false, wake(now, mv.Since.Add(agentGrace)), nil
		}
		ok, err := r.AgentOn(ctx, mv.From)
		if err != nil {
			// The save may still end: the limit decides.
			log.FromContext(ctx).Error(err, "could not see whether a node agent runs on a node", "node", mv.From)
		} else if !ok {
			return true, 0, r.back(ctx, sb, stays, fmt.Sprintf("no node agent runs on node %s to save the files. "+
				"The agent must run on each node where sandboxes run: see snapshots.agent.nodeSelector and tolerations", mv.From))
		}
		return false, min(wake(now, deadline), agentGrace), nil
	}
	return false, wake(now, deadline), nil
}

func (r *SandboxReconciler) startTimeout() time.Duration {
	return orDefault(r.StartTimeout, defaultStartTimeout)
}

// starting makes the next pod from the saved files, and ends the move once
// it runs: the pod that leaves is deleted only then.
func (r *SandboxReconciler) starting(ctx context.Context, sb *v1alpha1.Sandbox, old *corev1.Pod, stays bool, now time.Time) (bool, time.Duration, error) {
	mv := sb.Status.Move
	deadline := mv.Since.Add(r.startTimeout())
	var next corev1.Pod
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Next()}, &next)
	switch {
	case apierrors.IsNotFound(err):
		made, err := r.makeNext(ctx, sb)
		if err != nil {
			if !stays {
				return false, 0, err
			}
			if refused(err) || !now.Before(deadline) {
				return true, 0, r.back(ctx, sb, stays, "the next pod could not be made: "+err.Error())
			}
			// A short error, such as a call that timed out: the pod is made
			// again, less often as the step lasts, up to the limit.
			log.FromContext(ctx).Error(err, "could not make the next pod of a move; trying again", "sandbox", sb.Name)
			again := min(max(now.Sub(mv.Since.Time)/4, time.Second), 30*time.Second, wake(now, deadline))
			msg := "the next pod could not be made yet, and is made again: " + err.Error()
			if msg != mv.Message {
				mv.Message = msg
				return true, again, nil
			}
			return false, again, nil
		}
		if made == nil {
			// The cache is behind the status: look again.
			return false, time.Second, nil
		}
		next = *made
	case err != nil:
		return false, 0, err
	}
	if !metav1.IsControlledBy(&next, sb) {
		return true, 0, r.back(ctx, sb, stays, fmt.Sprintf("a pod named %s is in the way and is not this Sandbox's: delete it, and drain the node again", next.Name))
	}
	if !fromSnapshot(&next, mv) {
		// The next pod of an earlier move, from other files. strays deletes
		// it; this move waits until it is gone.
		if stays && !now.Before(deadline) {
			return true, 0, r.back(ctx, sb, stays, fmt.Sprintf("the next pod %s of an earlier move was not gone in %s", next.Name, r.startTimeout()))
		}
		msg := "the next pod of an earlier move is not gone yet"
		if msg != mv.Message {
			mv.Message = msg
			return true, time.Second, nil
		}
		return false, time.Second, nil
	}

	policy := r.ProbeNetwork == nil || (next.Status.PodIP != "" && runs(&next) && r.ProbeNetwork(ctx, next.Status.PodIP))
	if runs(&next) && policy {
		return true, 0, r.commit(ctx, sb, old, &next, r.ProbeNetwork != nil)
	}
	s := observe(&next)
	ended := next.Status.Phase == corev1.PodFailed || next.Status.Phase == corev1.PodSucceeded || !next.DeletionTimestamp.IsZero()
	if ended || !now.Before(deadline) {
		why := fmt.Sprintf("the next pod %s did not run in %s: %s", next.Name, r.startTimeout(), s.message)
		if ended {
			why = fmt.Sprintf("the next pod %s ended: %s", next.Name, s.message)
		}
		if stays {
			return true, 0, r.back(ctx, sb, stays, why)
		}
		// The pod that leaves is gone: the next pod has all the sandbox
		// has, whatever becomes of it.
		return true, 0, r.commit(ctx, sb, old, &next, false)
	}
	msg := "the next pod: " + s.message
	after := wake(now, deadline)
	if runs(&next) {
		msg = "the next pod runs; the network policy does not apply to it yet"
		after = min(after, policyRetry)
	}
	if msg != mv.Message {
		mv.Message = msg
		return true, after, nil
	}
	return false, after, nil
}

// refused reports whether the API server refused a request for what it
// asks, such as a pod past a quota, and not for a short failure: the same
// request is refused again.
func refused(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)
}

// makeNext makes the next pod of a move, from the saved files. It reads the
// Sandbox again from the API server first: a cache behind the operator's
// own write of a move that went back would make a pod nobody wants. It
// returns no pod when the cache is behind.
func (r *SandboxReconciler) makeNext(ctx context.Context, sb *v1alpha1.Sandbox) (*corev1.Pod, error) {
	if r.APIReader != nil {
		var fresh v1alpha1.Sandbox
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sb), &fresh); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		if fresh.Status.Move == nil || fresh.Status.Move.Step != v1alpha1.MoveStarting || fresh.Status.Move.Snapshot != sb.Status.Move.Snapshot ||
			fresh.Status.Moves != sb.Status.Moves {
			return nil, nil
		}
	}
	at := sb.DeepCopy()
	at.Status.Moves++
	at.Status.Image = sb.Status.Move.Image
	want := podFor(at, r.HelperImage, r.PullSecret, r.EphemeralStorage)
	want.Labels[v1alpha1.LabelMove] = sb.Status.Move.Snapshot
	if err := controllerutil.SetControllerReference(sb, want, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Client.Create(ctx, want); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, nil
		}
		return nil, err
	}
	return want, nil
}

// settle takes the label of the next pod of a move off the pod that the
// sandbox runs in, once the move ended in it: the budget of the Sandbox
// then counts it.
func (r *SandboxReconciler) settle(ctx context.Context, pod *corev1.Pod) error {
	if _, ok := pod.Labels[v1alpha1.LabelMove]; !ok {
		return nil
	}
	patch := []byte(`{"metadata":{"labels":{"` + v1alpha1.LabelMove + `":null}}}`)
	if err := r.Client.Patch(ctx, pod, client.RawPatch(types.MergePatchType, patch)); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("taking the label %s off the pod %s: %w", v1alpha1.LabelMove, pod.Name, err)
	}
	return nil
}

// commit ends a move in the next pod: the pod that leaves is deleted, and
// the next pod is the sandbox's. The deletion comes first: a run after a
// crash between the two sees the pod that leaves going, and commits again.
func (r *SandboxReconciler) commit(ctx context.Context, sb *v1alpha1.Sandbox, old, next *corev1.Pod, policy bool) error {
	mv := sb.Status.Move
	if old != nil && old.UID == mv.PodUID {
		// Only that pod: a pod made since under its name is not deleted.
		if err := r.Client.Delete(ctx, old, client.Preconditions{UID: &mv.PodUID}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("deleting the pod %s that leaves node %s: %w", mv.Pod, mv.From, err)
		}
	}
	sb.Status.Moves++
	sb.Status.Image = mv.Image
	sb.Status.Move = nil
	apply(sb, observe(next), next)
	// The condition was about the pod that left.
	meta.RemoveStatusCondition(&sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy)
	if policy {
		meta.SetStatusCondition(&sb.Status.Conditions, cond(v1alpha1.ConditionNetworkPolicy, true, "Enforced",
			"the pod does not answer the operator: the network policy applies to it"))
	}
	return nil
}

// back ends a move where it started: the next pod, if any, is deleted, and
// the node agent lets the pod that was to leave run on, as no move holds it
// now. With why the move is Failed, and the drain of the node waits; else it
// is let go. If the pod that was to leave is gone, nothing is left to go
// back to: the move is let go, and the sandbox has failed with its pod.
func (r *SandboxReconciler) back(ctx context.Context, sb *v1alpha1.Sandbox, stays bool, why string) error {
	mv := sb.Status.Move
	// From the API server: a next pod made in the last run, or one whose
	// Create failed after the API server kept it, is not in the cache yet.
	var next corev1.Pod
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Next()}, &next)
	switch {
	case err == nil && metav1.IsControlledBy(&next, sb):
		fresh, err := r.fresh(ctx, sb)
		if err != nil {
			return err
		}
		if fresh.Pod() == next.Name {
			// The move ended in it, and the cache is behind.
			return errBehind
		}
		uid := next.UID
		if err := r.Client.Delete(ctx, &next, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("deleting the next pod %s of a move that went back: %w", next.Name, err)
		}
	case err != nil && !apierrors.IsNotFound(err):
		return err
	}
	if why == "" || !stays {
		sb.Status.Move = nil
		return nil
	}
	mv.Step, mv.Since = v1alpha1.MoveFailed, metav1.NewTime(r.now())
	again := ""
	if mv.Retries < maxMoveRetries {
		again = fmt.Sprintf("The move starts again in %s while the node is marked. ", retryWait(mv.Retries))
	}
	mv.Message = fmt.Sprintf("%s. The sandbox runs on node %s, and a drain of the node waits. %s"+
		"Uncordon the node to keep the sandbox there, or delete the Sandbox", why, mv.From, again)
	return nil
}

// errBehind is returned when the cache is behind a change that the
// operator made: the run does nothing, and the Sandbox is looked at again.
var errBehind = errors.New("the cache is behind the API server")

// reader reads from the API server where it can, past the cache.
func (r *SandboxReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// fresh is the Sandbox as the API server has it now.
func (r *SandboxReconciler) fresh(ctx context.Context, sb *v1alpha1.Sandbox) (*v1alpha1.Sandbox, error) {
	if r.APIReader == nil {
		return sb, nil
	}
	var fresh v1alpha1.Sandbox
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sb), &fresh); err != nil {
		return nil, err
	}
	return &fresh, nil
}

// imageOf is the image of the sandbox's container in a pod.
func imageOf(p *corev1.Pod) string {
	for _, c := range p.Spec.Containers {
		if c.Name == v1alpha1.ContainerName {
			return c.Image
		}
	}
	return ""
}

// fromSnapshot reports whether a next pod starts from the files that the
// move saved: a next pod that an earlier move left has other files.
func fromSnapshot(p *corev1.Pod, mv *v1alpha1.SandboxMove) bool {
	return p.Labels[v1alpha1.LabelMove] == mv.Snapshot && imageOf(p) == mv.Image
}

// needs reports whether the Sandbox needs a pod that it controls: its pod,
// or the next pod of its move in the step Starting.
func needs(sb *v1alpha1.Sandbox, p *corev1.Pod) bool {
	if p.Name == sb.Pod() {
		return true
	}
	mv := sb.Status.Move
	return mv != nil && mv.Step == v1alpha1.MoveStarting && p.Name == sb.Next() && fromSnapshot(p, mv)
}

// strays deletes each pod that the Sandbox controls and does not need,
// such as a next pod that a move left when the cache did not show it. Such
// a pod has older files than the sandbox, and a later move must not end in
// it; with the sandbox's pod, it is also a second healthy pod that lets a
// drain evict one of them. What the cache shows can be behind the end of a
// move, so the Sandbox is read again from the API server before a pod is
// deleted.
func (r *SandboxReconciler) strays(ctx context.Context, sb *v1alpha1.Sandbox) error {
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(sb.Namespace), client.MatchingLabels{v1alpha1.LabelSandbox: sb.Name}); err != nil {
		return err
	}
	var fresh *v1alpha1.Sandbox
	for i := range pods.Items {
		p := &pods.Items[i]
		if !metav1.IsControlledBy(p, sb) || !p.DeletionTimestamp.IsZero() || needs(sb, p) {
			continue
		}
		if fresh == nil {
			f, err := r.fresh(ctx, sb)
			if err != nil {
				return client.IgnoreNotFound(err)
			}
			fresh = f
		}
		if fresh.UID != sb.UID || needs(fresh, p) {
			continue
		}
		uid := p.UID
		if err := r.Client.Delete(ctx, p, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("deleting the pod %s, which Sandbox %s does not need: %w", p.Name, sb.Name, err)
		}
		log.FromContext(ctx).Info("deleted a pod that the sandbox does not need", "sandbox", sb.Name, "pod", p.Name)
	}
	return nil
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
func logMove(ctx context.Context, before *v1alpha1.SandboxMove, moves int32, sb *v1alpha1.Sandbox) {
	after := sb.Status.Move
	l := log.FromContext(ctx)
	switch {
	case before == nil && after != nil:
		l.Info("moving a sandbox off a node that is to be emptied", "sandbox", sb.Name, "node", after.From)
	case before != nil && after != nil && before.Step == v1alpha1.MoveFailed && after.Step == v1alpha1.MoveSaving:
		l.Info("moving a sandbox again after its move failed", "sandbox", sb.Name, "node", after.From, "retries", after.Retries)
	case before != nil && after != nil && before.Step != v1alpha1.MoveFailed && after.Step == v1alpha1.MoveFailed:
		l.Info("a sandbox could not move", "sandbox", sb.Name, "node", after.From, "why", after.Message)
	case before != nil && after == nil && sb.Status.Moves > moves:
		l.Info("a sandbox moved", "sandbox", sb.Name, "from", before.From, "to", sb.Status.NodeName,
			"pod", sb.Status.PodName, "seconds", time.Since(before.Started.Time).Round(100*time.Millisecond).Seconds())
	case before != nil && after == nil && !sb.Status.Phase.Terminal():
		l.Info("a sandbox stays where it is: the move was let go", "sandbox", sb.Name, "node", before.From)
	}
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"boxfork/operator/api/v1alpha1"
)

// SandboxReconciler makes one pod for each Sandbox and keeps the Sandbox's
// status in line with that pod.
type SandboxReconciler struct {
	Client client.Client
	Scheme *runtime.Scheme
	// HelperImage is the image the init container of each sandbox pod runs
	// to put the boxfork helper in it.
	HelperImage string
	// APIReader reads from the API server, past the cache Client reads
	// from. Before a pod is made, the Sandbox is read again through it: the
	// cache may not have the operator's own write of Running yet.
	APIReader client.Reader
	// Release, when set, is the release of the chart the operator is part
	// of. It runs the Sandboxes labelled LabelRelease for it, and those
	// without that label, and leaves those of other releases alone.
	Release string
	// PullSecret, when set, is the secret the pods log in to the registry of
	// snapshots with.
	PullSecret string
	// EphemeralStorage, when not zero, is the most disk each sandbox
	// writes, its files and its logs. The kubelet evicts a sandbox that
	// writes more.
	EphemeralStorage resource.Quantity
	// ProbeNetwork, when set, tells whether the network policy is in effect
	// on the pod at an address (see PolicyProbe). The result goes to the
	// condition NetworkPolicy of each running Sandbox. Unset: no network
	// policy, and no such condition.
	ProbeNetwork func(ctx context.Context, ip string) bool
	// Moves, when set, moves each running sandbox off a node that is to be
	// emptied, such as one that kubectl drain cordoned: the node agent saves
	// its files, and its next pod starts from them on another node, under
	// the same Sandbox. Each Sandbox gets a PodDisruptionBudget that refuses
	// the eviction of its pod meanwhile. It needs the node agent. Unset, the
	// operator deletes the budgets it made, and ends each move under way.
	Moves bool
	// SaveTimeout and StartTimeout are the longest a move waits for the
	// node agent to save the files, and for the next pod to run (zero: 5
	// minutes each). Past them the move fails and the sandbox stays.
	SaveTimeout, StartTimeout time.Duration
	// AgentOn, when set, tells whether a node agent runs on a node. A move
	// off a node with none fails soon, and says so.
	AgentOn func(ctx context.Context, node string) (bool, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Before a Sandbox's NetworkPolicy condition is true, its pod is probed again
// after policyRetry; after policySlow without the policy in effect, only
// after policyRetrySlow, as the network is then unlikely to enforce it.
const (
	policyRetry     = 250 * time.Millisecond
	policySlow      = 30 * time.Second
	policyRetrySlow = 10 * time.Second
)

// SetupWithManager runs the reconciler on Sandboxes and on the pods they own;
// with moves, also on the SandboxSnapshots of moves and on the nodes. A
// probe waits for no answer, so several Sandboxes are reconciled at once.
func (r *SandboxReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Sandbox{}).
		Owns(&corev1.Pod{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 8})
	if r.Moves {
		b = b.Watches(&v1alpha1.SandboxSnapshot{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			snap := obj.(*v1alpha1.SandboxSnapshot)
			if snap.Labels[v1alpha1.LabelCreatedBy] != v1alpha1.CreatedByOperator {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: snap.Namespace, Name: snap.Spec.Sandbox}}}
		})).
			Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				return r.sandboxesOn(ctx, obj.(*corev1.Node))
			}))
	}
	return b.Complete(r)
}

// Reconcile works from what exists, so running it again, or after a crash at
// any point, comes to the same end: a pod is made only while the Sandbox has
// not run, a pod that is there already is not made again, and the status is
// written only when it changes.
func (r *SandboxReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var sb v1alpha1.Sandbox
	if err := r.Client.Get(ctx, req.NamespacedName, &sb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sb.DeletionTimestamp.IsZero() {
		// The garbage collector removes the pod with it.
		return ctrl.Result{}, nil
	}
	if rel, ok := sb.Labels[v1alpha1.LabelRelease]; ok && r.Release != "" && rel != r.Release {
		// Another release's operator runs it.
		return ctrl.Result{}, nil
	}

	if err := r.syncBudget(ctx, &sb); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.strays(ctx, &sb); err != nil {
		return ctrl.Result{}, err
	}

	var pod corev1.Pod
	getPod := func() error {
		return r.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Pod()}, &pod)
	}
	err := getPod()
	// A pod is made here only for a Sandbox that has not run yet. The next
	// pod of a move is the move's to make.
	makesPod := func(sb *v1alpha1.Sandbox) bool {
		return sb.Status.Phase == "" || sb.Status.Phase == v1alpha1.PhasePending
	}
	if apierrors.IsNotFound(err) && r.APIReader != nil {
		// No pod. The cache can lag behind what the operator wrote: a pod
		// that ran and was deleted before the cache saw Running must not be
		// made again, and the pod of a move is named after the moves the
		// cache may not have yet. Ask the API server.
		var fresh v1alpha1.Sandbox
		if err := r.APIReader.Get(ctx, req.NamespacedName, &fresh); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if !fresh.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		renamed := fresh.Pod() != sb.Pod()
		sb = fresh
		if renamed {
			err = getPod()
		}
	}
	var s seen
	var owned *corev1.Pod
	// In a move the pod that leaves is frozen, or going: what becomes of it
	// is the move's to decide, and the saved files win over its end.
	mv := sb.Status.Move
	moving := mv != nil && (mv.Step == v1alpha1.MoveSaving || mv.Step == v1alpha1.MoveStarting)
	leaves := moving && (apierrors.IsNotFound(err) ||
		(err == nil && metav1.IsControlledBy(&pod, &sb) && (mv.Step == v1alpha1.MoveStarting || !pod.DeletionTimestamp.IsZero())))
	switch {
	case leaves:
		if err == nil {
			owned = &pod
		}
	case apierrors.IsNotFound(err) && makesPod(&sb):
		want := podFor(&sb, r.HelperImage, r.PullSecret, r.EphemeralStorage)
		if err := controllerutil.SetControllerReference(&sb, want, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Client.Create(ctx, want); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, fmt.Errorf("making the pod of Sandbox %s: %w", req.NamespacedName, err)
		}
		owned = want
		s = observe(want)
	case apierrors.IsNotFound(err):
		// It ran, or ended, and its pod is gone: its processes and files
		// went with it. A new pod would be another sandbox under the same
		// name, so none is made.
		msg := "the sandbox's pod was deleted"
		if sb.Status.Phase.Terminal() {
			msg = sb.Status.Message
		}
		s = seen{v1alpha1.PhaseFailed, msg, cond(v1alpha1.ConditionScheduled, sb.Status.NodeName != "", "PodGone", msg),
			cond(v1alpha1.ConditionReady, false, "PodGone", msg)}
	case err != nil:
		return ctrl.Result{}, err
	case !metav1.IsControlledBy(&pod, &sb):
		msg := fmt.Sprintf("a pod named %s is in the way and is not this Sandbox's: delete it, or give the Sandbox another name", pod.Name)
		s = seen{v1alpha1.PhasePending, msg, cond(v1alpha1.ConditionScheduled, false, "PodConflict", msg),
			cond(v1alpha1.ConditionReady, false, "PodConflict", msg)}
	default:
		owned = &pod
		s = observe(&pod)
	}

	if !leaves && owned != nil {
		if err := r.settle(ctx, owned); err != nil {
			return ctrl.Result{}, err
		}
	}
	changed := !leaves && apply(&sb, s, owned)
	var result ctrl.Result
	if !leaves && r.ProbeNetwork != nil && sb.Status.Phase == v1alpha1.PhaseRunning && sb.Status.PodIP != "" &&
		!meta.IsStatusConditionTrue(sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy) {
		c, again := r.probe(ctx, &sb)
		if meta.SetStatusCondition(&sb.Status.Conditions, c) {
			changed = true
		}
		result.RequeueAfter = again
	}
	before, moves := sb.Status.Move.DeepCopy(), sb.Status.Moves
	if r.Moves || sb.Status.Move != nil {
		moved, after, err := r.move(ctx, &sb, owned)
		if err != nil {
			if errors.Is(err, errBehind) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, err
		}
		changed = changed || moved
		if after > 0 && (result.RequeueAfter == 0 || after < result.RequeueAfter) {
			result.RequeueAfter = after
		}
	}
	if !changed {
		return result, nil
	}
	if err := r.Client.Status().Update(ctx, &sb); err != nil {
		if apierrors.IsConflict(err) {
			// Changed meanwhile: read again and start over.
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	logMove(ctx, before, moves, &sb)
	if sb.Status.Moves > moves {
		// The move ended in the next pod: the budget counts it from now.
		var pod corev1.Pod
		if err := r.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Pod()}, &pod); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if err := r.settle(ctx, &pod); err != nil {
			return ctrl.Result{}, err
		}
	}
	return result, nil
}

// probe checks whether the network policy is in effect on a running
// Sandbox's pod, and says when to look again if it is not.
func (r *SandboxReconciler) probe(ctx context.Context, sb *v1alpha1.Sandbox) (metav1.Condition, time.Duration) {
	if r.ProbeNetwork(ctx, sb.Status.PodIP) {
		return cond(v1alpha1.ConditionNetworkPolicy, true, "Enforced", "the pod does not answer the operator: the network policy applies to it"), 0
	}
	again := policyRetry
	if c := meta.FindStatusCondition(sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy); c != nil && time.Since(c.LastTransitionTime.Time) > policySlow {
		again = policyRetrySlow
	}
	return cond(v1alpha1.ConditionNetworkPolicy, false, "NotYetEnforced", "the pod answers the operator: the network policy does not apply to it yet"), again
}

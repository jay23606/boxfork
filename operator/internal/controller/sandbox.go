package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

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
}

// Before a Sandbox's NetworkPolicy condition is true, its pod is probed again
// after policyRetry; after policySlow without the policy in effect, only
// after policyRetrySlow, as the network is then unlikely to enforce it.
const (
	policyRetry     = 250 * time.Millisecond
	policySlow      = 30 * time.Second
	policyRetrySlow = 10 * time.Second
)

// SetupWithManager runs the reconciler on Sandboxes and on the pods they own.
// A probe waits for no answer, so several Sandboxes are reconciled at once.
func (r *SandboxReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Sandbox{}).
		Owns(&corev1.Pod{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 8}).
		Complete(r)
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

	var pod corev1.Pod
	err := r.Client.Get(ctx, req.NamespacedName, &pod)
	notRun := func(sb *v1alpha1.Sandbox) bool {
		return sb.Status.Phase == "" || sb.Status.Phase == v1alpha1.PhasePending
	}
	if apierrors.IsNotFound(err) && notRun(&sb) && r.APIReader != nil {
		// No pod, and it has not run as far as the cache knows. A pod that
		// ran and was deleted before the cache saw Running must not be made
		// again: ask the API server.
		var fresh v1alpha1.Sandbox
		if err := r.APIReader.Get(ctx, req.NamespacedName, &fresh); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if !fresh.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		sb = fresh
	}
	var s seen
	var owned *corev1.Pod
	switch {
	case apierrors.IsNotFound(err) && notRun(&sb):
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

	changed := apply(&sb, s, owned)
	var result ctrl.Result
	if r.ProbeNetwork != nil && sb.Status.Phase == v1alpha1.PhaseRunning && sb.Status.PodIP != "" &&
		!meta.IsStatusConditionTrue(sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy) {
		c, again := r.probe(ctx, &sb)
		if meta.SetStatusCondition(&sb.Status.Conditions, c) {
			changed = true
		}
		result.RequeueAfter = again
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

package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
}

// SetupWithManager runs the reconciler on Sandboxes and on the pods they own.
func (r *SandboxReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Sandbox{}).
		Owns(&corev1.Pod{}).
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

	var pod corev1.Pod
	err := r.Client.Get(ctx, req.NamespacedName, &pod)
	var s seen
	var owned *corev1.Pod
	switch {
	case apierrors.IsNotFound(err) && (sb.Status.Phase == "" || sb.Status.Phase == v1alpha1.PhasePending):
		want := podFor(&sb, r.HelperImage)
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

	if !apply(&sb, s, owned) {
		return ctrl.Result{}, nil
	}
	if err := r.Client.Status().Update(ctx, &sb); err != nil {
		if apierrors.IsConflict(err) {
			// Changed meanwhile: read again and start over.
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

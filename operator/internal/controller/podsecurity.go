package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"boxfork/operator/api/v1alpha1"
)

// CheckPodSecurity shows that namespace admits the pod of a sandbox and
// refuses the same pod with a hostPath. The operator may make pods there: in
// a namespace that admits a hostPath, privileges or the node's network, a
// compromised operator, or anyone with its rights, is root on a node. The
// check sends two creates as dry runs, which make nothing, and so it holds
// whatever refuses the pod: the label of Pod Security on the namespace, the
// cluster's default level, or another admission policy.
func (r *SandboxReconciler) CheckPodSecurity(ctx context.Context, namespace string) error {
	sb := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "boxfork-pod-security-check", Namespace: namespace},
		Spec:       v1alpha1.SandboxSpec{Image: r.HelperImage},
	}
	pod := podFor(sb, r.HelperImage, r.PullSecret, r.EphemeralStorage)
	// No Sandbox owns a dry run.
	pod.OwnerReferences = nil
	if err := r.Client.Create(ctx, pod.DeepCopy(), client.DryRunAll); err != nil {
		return fmt.Errorf("the namespace %s refuses the pod of a sandbox (a dry run): %w. "+
			"Sandboxes run as root: give the namespace the Pod Security level baseline, not restricted", namespace, err)
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "host", VolumeSource: corev1.VolumeSource{
		HostPath: &corev1.HostPathVolumeSource{Path: "/"},
	}})
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "host", MountPath: "/host"})
	err := r.Client.Create(ctx, pod, client.DryRunAll)
	switch {
	case err == nil:
		return fmt.Errorf("the namespace %s admits a pod with a hostPath, which is root on its node, and the operator makes pods there. "+
			"Run: kubectl label namespace %s pod-security.kubernetes.io/enforce=baseline --overwrite", namespace, namespace)
	case apierrors.IsForbidden(err), apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		// Refused. The same create without the hostPath was admitted, so
		// the refusal is for the hostPath, not for the operator's rights.
		return nil
	default:
		return fmt.Errorf("checking that the namespace %s refuses a pod with a hostPath: %w", namespace, err)
	}
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Dial connects to an address, as net.Dialer.DialContext does.
type Dial func(ctx context.Context, network, addr string) (net.Conn, error)

// PolicyProbe returns a check of whether the network policy is in effect on
// the pod at an address. The policy of sandboxes lets nothing in but the API
// service, so the operator connects to port 1 of the pod, where nothing
// listens. Only no answer in time means the policy applies. A connection, or
// "connection refused" from the pod's network stack, means it does not apply
// yet; any other failure, such as no route to the pod or a check that was
// called off, shows nothing, and counts as not yet. dial must give up after
// a short time.
func PolicyProbe(dial Dial) func(ctx context.Context, ip string) bool {
	return func(ctx context.Context, ip string) bool {
		conn, err := dial(ctx, "tcp", net.JoinHostPort(ip, "1"))
		if err == nil {
			conn.Close()
			return false
		}
		var nerr net.Error
		return errors.As(err, &nerr) && nerr.Timeout() && ctx.Err() == nil
	}
}

// ProveProbe shows that PolicyProbe can be trusted from where the operator
// runs: a pod that no network policy covers answers it with "connection
// refused". Without that, no answer from a sandbox's pod could be the
// network's doing and not the policy's. It makes such a pod from image, as a
// dependent of the operator's own pod, so the pod goes when that one does,
// and gives up after wait.
func ProveProbe(ctx context.Context, c client.Client, dial Dial, operator types.NamespacedName, image string, wait, poll time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var own corev1.Pod
	if err := c.Get(ctx, operator, &own); err != nil {
		return fmt.Errorf("reading the operator's own pod: %w", err)
	}
	pod := controlPod(&own, image)
	if err := c.Create(ctx, pod); err != nil {
		return fmt.Errorf("making a pod to check the probe on: %w", err)
	}
	key := client.ObjectKeyFromObject(pod)
	tick := time.NewTicker(poll)
	defer tick.Stop()
	why := "the pod " + pod.Name + " does not run"
	for {
		if err := c.Get(ctx, key, pod); err == nil && pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" {
			conn, err := dial(ctx, "tcp", net.JoinHostPort(pod.Status.PodIP, "1"))
			switch {
			case err == nil:
				conn.Close()
				why = "something listens on port 1 of the pod " + pod.Name
			case errors.Is(err, syscall.ECONNREFUSED):
				return nil
			default:
				why = "the pod " + pod.Name + ", which no network policy covers, does not refuse the operator: " + err.Error()
			}
		}
		select {
		case <-ctx.Done():
			return errors.New(why)
		case <-tick.C:
		}
	}
}

// controlPod is a pod no network policy of boxfork's selects: it has none of
// the labels they select by.
func controlPod(owner *corev1.Pod, image string) *corev1.Pod {
	no, yes := false, true
	user := helperUser
	grace := int64(0)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: owner.Name + "-netcheck-",
			Namespace:    owner.Namespace,
			Labels:       map[string]string{"app.kubernetes.io/managed-by": "boxfork-operator", "boxfork.dev/netcheck": "control"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "Pod", Name: owner.Name, UID: owner.UID,
			}},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  &no,
			EnableServiceLinks:            &no,
			TerminationGracePeriodSeconds: &grace,
			SecurityContext:               &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{
				Name:    "control",
				Image:   image,
				Command: []string{"sleep", "600"},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:                &user,
					RunAsNonRoot:             &yes,
					AllowPrivilegeEscalation: &no,
					ReadOnlyRootFilesystem:   &yes,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
}

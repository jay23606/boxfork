package kubeengine

import (
	"context"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"boxfork/internal/sandbox"
	"boxfork/operator/api/v1alpha1"
)

// Found lists the Sandboxes made some other way than by the engine, such as
// with kubectl, for this release or for none, that run now and are not being
// deleted, and that have the network policy in effect when the engine waits
// for that: what the manager's Adopt takes in.
func (e *Engine) Found(ctx context.Context) ([]sandbox.Found, error) {
	notOurs, err := labels.NewRequirement(v1alpha1.LabelCreatedBy, selection.NotEquals, []string{v1alpha1.CreatedByAPI})
	if err != nil {
		return nil, err
	}
	var list v1alpha1.SandboxList
	if err := e.cfg.Client.List(ctx, &list, client.InNamespace(e.cfg.Namespace),
		client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*notOurs)}); err != nil {
		return nil, err
	}
	var out []sandbox.Found
	for i := range list.Items {
		sb := &list.Items[i]
		if sb.Labels[v1alpha1.LabelCreatedBy] == v1alpha1.CreatedByAPI || !sb.DeletionTimestamp.IsZero() || sb.Status.Phase != v1alpha1.PhaseRunning {
			continue
		}
		if rel, ok := sb.Labels[v1alpha1.LabelRelease]; ok && rel != e.cfg.Release {
			continue
		}
		// Not handed out before the network policy applies to it, as Start
		// does for the engine's own. A Sandbox that moves stays: a command
		// waits for the move, which ends once the policy applies.
		if e.guarded.Load() && !policyApplies(sb.Status) && !sb.Moving() {
			continue
		}
		// Without network only where that holds: under gVisor without
		// network, or under a network policy the network was seen to enforce.
		offline := sb.NetworkMode() == v1alpha1.NetworkNone && (sb.Status.Runtime == e.cfg.OfflineClass || e.guarded.Load())
		f := sandbox.Found{
			ContainerID: sb.Name, Image: sb.Spec.Image, MemoryMB: int(sb.Spec.MemoryMB),
			Network: !offline, Isolation: sandbox.IsolationContainer,
			CreatedAt: sb.CreationTimestamp.Time,
		}
		if sb.Spec.CPU != nil {
			f.CPUs = float64(sb.Spec.CPU.MilliValue()) / 1000
		}
		// Under gVisor where its pod was made with a gVisor RuntimeClass, and
		// the Sandbox asks for one: the status alone can be written by others.
		if class := sb.RuntimeClass(); class != nil && e.isGVisor(*class) && e.isGVisor(sb.Status.Runtime) {
			f.Isolation = sandbox.IsolationGVisor
		}
		out = append(out, f)
	}
	return out, nil
}

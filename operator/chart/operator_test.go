package chart

import (
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
)

// One operator runs at a time, also during a rollout: two operators that
// disagree about a move could each delete one of the two pods of a
// sandbox. The old pod stops before the new pod starts, and each operator
// waits for the lease of its release before it reconciles.
func TestOneOperatorRunsAtATime(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			var d appsv1.Deployment
			if !find(t, objs, "Deployment", release+"-operator", &d) {
				t.Fatal("no Deployment of the operator")
			}
			if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 || d.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
				t.Errorf("replicas %v, strategy %+v; want 1 and Recreate", d.Spec.Replicas, d.Spec.Strategy)
			}
			if a := args(objs, release+"-operator"); !slices.Contains(a, "--leader-elect") {
				t.Errorf("operator arguments %v lack --leader-elect", a)
			}
			got := rules(t, objs, release+"-operator")
			for _, want := range []string{
				"coordination.k8s.io/leases:create",
				"coordination.k8s.io/leases:get,update" + release + "-boxfork-operator",
				"/events:create,patch",
			} {
				if !slices.Contains(got, want) {
					t.Errorf("operator rights %v lack %s", got, want)
				}
			}
		})
	}
}

// The API service watches the Sandboxes: each open command looks at its
// Sandbox for a move in the cache that the watch keeps.
func TestTheAPIServiceWatchesTheSandboxes(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			if got := rules(t, r.render(t, ""), release+"-api"); !slices.Contains(got, "boxfork.dev/sandboxes:get,list,watch,create,delete") {
				t.Errorf("API service rights %v lack the watch of Sandboxes", got)
			}
		})
	}
}

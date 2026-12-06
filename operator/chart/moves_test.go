package chart

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
)

// clusterRules are the rules of a ClusterRole, as rules gives a Role's, and
// whether it is bound to the operator's service account.
func clusterRules(t *testing.T, objs []map[string]any, role string) ([]string, bool) {
	t.Helper()
	var r rbacv1.ClusterRole
	if !find(t, objs, "ClusterRole", role, &r) {
		return nil, false
	}
	var out []string
	for _, rule := range r.Rules {
		out = append(out, strings.Join(rule.APIGroups, ",")+"/"+strings.Join(rule.Resources, ",")+":"+strings.Join(rule.Verbs, ","))
	}
	var b rbacv1.ClusterRoleBinding
	bound := find(t, objs, "ClusterRoleBinding", role, &b) && b.RoleRef.Name == role && len(b.Subjects) == 1 &&
		b.Subjects[0].Name == release+"-operator" && b.Subjects[0].Namespace == namespace
	return out, bound
}

// With snapshots on, the operator moves the sandboxes of a node that is
// drained. It needs the rights to read nodes, to make the snapshots and
// the PodDisruptionBudgets of the moves, and to delete the pod that leaves.
func TestTheOperatorMovesTheSandboxesOfADrainedNode(t *testing.T) {
	nodes := namespace + "-" + release + "-operator-nodes"
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			if a := args(objs, release+"-operator"); !slices.Contains(a, "--move-on-drain") {
				t.Errorf("operator arguments %v lack --move-on-drain", a)
			}
			for _, want := range []string{"--move-save-timeout=5m", "--move-start-timeout=5m", "--agent-namespace=" + systemNamespace} {
				if a := args(objs, release+"-operator"); !slices.Contains(a, want) {
					t.Errorf("operator arguments %v lack %s", a, want)
				}
			}
			got := rules(t, objs, release+"-operator")
			for _, want := range []string{
				"/pods:get,list,watch,create,patch,delete",
				"policy/poddisruptionbudgets:get,list,watch,create,delete",
				"boxfork.dev/sandboxsnapshots:get,list,watch,create",
			} {
				if !slices.Contains(got, want) {
					t.Errorf("operator rights %v lack %s", got, want)
				}
			}
			// It sees whether a node agent runs on a node, and nothing more
			// in the namespace of the agent.
			var agents rbacv1.Role
			if !find(t, objs, "Role", release+"-operator-agents", &agents) || agents.Namespace != systemNamespace {
				t.Fatalf("no Role for the operator in %s: %+v", systemNamespace, agents.ObjectMeta)
			}
			if got := rules(t, objs, release+"-operator-agents"); !slices.Equal(got, []string{"/pods:list"}) {
				t.Errorf("operator rights on the agents: %v", got)
			}
			var ab rbacv1.RoleBinding
			if !find(t, objs, "RoleBinding", release+"-operator-agents", &ab) || ab.Namespace != systemNamespace || ab.RoleRef.Name != release+"-operator-agents" ||
				len(ab.Subjects) != 1 || ab.Subjects[0].Name != release+"-operator" || ab.Subjects[0].Namespace != namespace {
				t.Errorf("the binding of the operator's rights on the agents: %+v", ab)
			}
			cluster, bound := clusterRules(t, objs, nodes)
			if !slices.Equal(cluster, []string{"/nodes:get,list,watch"}) || !bound {
				t.Errorf("operator rights on nodes: %v, bound %v", cluster, bound)
			}

			for _, values := range []string{"snapshots: {enabled: false}", "snapshots: {moveOnDrain: false}"} {
				objs := r.render(t, values)
				if a := args(objs, release+"-operator"); slices.Contains(a, "--move-on-drain") {
					t.Errorf("%s: the operator moves sandboxes", values)
				}
				// It deletes the budgets it made, and the next pod of a move
				// under way: a budget left behind holds up each drain.
				got := rules(t, objs, release+"-operator")
				for _, want := range []string{"/pods:get,list,watch,create,patch,delete", "policy/poddisruptionbudgets:get,list,watch,delete"} {
					if !slices.Contains(got, want) {
						t.Errorf("%s: operator rights %v lack %s", values, got, want)
					}
				}
				for _, rule := range got {
					if strings.Contains(rule, "sandboxsnapshots") || (strings.Contains(rule, "poddisruptionbudgets") && strings.Contains(rule, "create")) {
						t.Errorf("%s: operator right %s", values, rule)
					}
				}
				if find(t, objs, "Role", release+"-operator-agents", &rbacv1.Role{}) {
					t.Errorf("%s: the operator reads the pods of the agents", values)
				}
				if _, there := clusterRules(t, objs, nodes); there {
					t.Errorf("%s: the operator reads nodes", values)
				}
			}
		})
	}
}

// An upgrade of boxfork replaces the node agent on one node at a time, and
// gives each agent the time to end the save it is in.
func TestTheNodeAgentIsUpgradedOneNodeAtATime(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "snapshots: {agent: {stopGracePeriodSeconds: 420}}")
			var ds appsv1.DaemonSet
			if !find(t, objs, "DaemonSet", release+"-agent", &ds) {
				t.Fatal("no node agent")
			}
			u := ds.Spec.UpdateStrategy
			if u.Type != appsv1.RollingUpdateDaemonSetStrategyType || u.RollingUpdate == nil || u.RollingUpdate.MaxUnavailable == nil ||
				u.RollingUpdate.MaxUnavailable.IntValue() != 1 || (u.RollingUpdate.MaxSurge != nil && u.RollingUpdate.MaxSurge.IntValue() != 0) {
				t.Errorf("update strategy: %+v", u)
			}
			g := ds.Spec.Template.Spec.TerminationGracePeriodSeconds
			if g == nil || *g != 420 {
				t.Errorf("grace period %v, want 420", g)
			}
			if a := args(objs, release+"-agent"); !slices.Contains(a, "--stop-grace="+strconv.Itoa(420)+"s") {
				t.Errorf("agent arguments %v lack the grace period", a)
			}
		})
	}
}

// The node agent runs on each node where sandboxes run: a move off a node
// without one fails. Sandboxes with GPUs tolerate the taint nvidia.com/gpu
// of GPU nodes, and so does the agent, with the tolerations given.
func TestTheNodeAgentRunsWhereSandboxesRun(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			for values, want := range map[string][]string{
				"": {"nvidia.com/gpu Exists NoSchedule"},
				"snapshots: {agent: {tolerations: [{key: pool, operator: Equal, value: batch, effect: NoSchedule}]}}": {
					"nvidia.com/gpu Exists NoSchedule", "pool Equal NoSchedule"},
			} {
				var ds appsv1.DaemonSet
				if !find(t, r.render(t, values), "DaemonSet", release+"-agent", &ds) {
					t.Fatal("no node agent")
				}
				var got []string
				for _, tol := range ds.Spec.Template.Spec.Tolerations {
					got = append(got, tol.Key+" "+string(tol.Operator)+" "+string(tol.Effect))
				}
				if !slices.Equal(got, want) {
					t.Errorf("%q: the agent tolerates %v, want %v", values, got, want)
				}
			}
		})
	}
}

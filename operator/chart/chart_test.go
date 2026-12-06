// Package chart holds the Helm chart of boxfork on Kubernetes. Its tests keep
// the chart in line with the code.
package chart

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"boxfork/internal/hostfw"
	"boxfork/operator/api/v1alpha1"
)

// TestSandboxesAreKeptFromTheSameAddressesAsOnOneMachine: the network policy
// of the chart blocks what the daemon's firewall blocks, no more, no less.
func TestSandboxesAreKeptFromTheSameAddressesAsOnOneMachine(t *testing.T) {
	raw, err := os.ReadFile("values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		NetworkPolicy struct {
			Enabled     bool     `json:"enabled"`
			BlockedIPv4 []string `json:"blockedIPv4"`
			BlockedIPv6 []string `json:"blockedIPv6"`
		} `json:"networkPolicy"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	np := values.NetworkPolicy
	if !np.Enabled {
		t.Error("the network policy is off by default")
	}
	if !slices.Equal(np.BlockedIPv4, hostfw.Blocked) {
		t.Errorf("blockedIPv4 is %v, the daemon blocks %v", np.BlockedIPv4, hostfw.Blocked)
	}
	if !slices.Equal(np.BlockedIPv6, hostfw.Blocked6) {
		t.Errorf("blockedIPv6 is %v, the daemon blocks %v", np.BlockedIPv6, hostfw.Blocked6)
	}
}

// policies are the NetworkPolicies among the objects, by name.
func policies(t *testing.T, objs []map[string]any) map[string]networkingv1.NetworkPolicy {
	t.Helper()
	out := map[string]networkingv1.NetworkPolicy{}
	for _, o := range objs {
		if o["kind"] != "NetworkPolicy" {
			continue
		}
		raw, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		var np networkingv1.NetworkPolicy
		if err := json.Unmarshal(raw, &np); err != nil {
			t.Fatal(err)
		}
		out[np.Name] = np
	}
	return out
}

func ipBlocks(peers []networkingv1.NetworkPolicyPeer) map[string][]string {
	out := map[string][]string{}
	for _, p := range peers {
		if p.IPBlock != nil {
			out[p.IPBlock.CIDR] = p.IPBlock.Except
		}
	}
	return out
}

// args are the arguments of the container of a Deployment or a DaemonSet.
func args(objs []map[string]any, workload string) []string {
	for _, o := range objs {
		if (o["kind"] != "Deployment" && o["kind"] != "DaemonSet") || o["metadata"].(map[string]any)["name"] != workload {
			continue
		}
		c := o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
		var out []string
		for _, a := range c["args"].([]any) {
			out = append(out, a.(string))
		}
		return out
	}
	return nil
}

// TestEveryNetworkPolicyOfTheChart renders the chart and checks what each
// network policy selects, what it lets in, and the addresses it keeps
// sandboxes from: the metadata services always, and the cluster's own pods,
// services and nodes as far as the values name them.
func TestEveryNetworkPolicyOfTheChart(t *testing.T) {
	cluster := `networkPolicy:
  podCIDRs: [10.244.0.0/16, "fd00:10:244::/56"]
  serviceCIDRs: [10.96.0.0/16]
  nodeCIDRs: [10.89.0.0/24, "fc00:f853:ccd:e793::/64"]
`
	for _, v := range []struct {
		name, values string
		cluster4     []string
		cluster6     []string
		pods4, pods6 []string
		nodes        []string
	}{
		{"defaults", "", nil, nil, nil, nil, nil},
		{"the cluster's ranges", cluster, []string{"10.244.0.0/16", "10.96.0.0/16", "10.89.0.0/24"},
			[]string{"fd00:10:244::/56", "fc00:f853:ccd:e793::/64"}, []string{"10.244.0.0/16"}, []string{"fd00:10:244::/56"},
			[]string{"10.89.0.0/24", "fc00:f853:ccd:e793::/64"}},
	} {
		for _, r := range renderers() {
			t.Run(v.name+"/"+r.name, func(t *testing.T) {
				objs := r.render(t, v.values)
				nps := policies(t, objs)
				if len(nps) != 6 {
					t.Fatalf("network policies: %v", slices.Collect(maps.Keys(nps)))
				}
				checkSandboxes(t, nps[release+"-sandboxes"], append(slices.Clone(hostfw.Blocked), v.cluster4...), append(slices.Clone(hostfw.Blocked6), v.cluster6...))
				checkOffline(t, nps[release+"-sandboxes-offline"])
				checkAPI(t, nps[release+"-api"], v.pods4, v.pods6)
				checkOperator(t, nps[release+"-operator"])
				checkAgent(t, nps[release+"-agent"])
				checkRegistry(t, nps[release+"-registry"], v.pods4, v.pods6, v.nodes)
				if a := args(objs, release+"-api"); !slices.Contains(a, "--network-policy="+release+"-sandboxes") {
					t.Errorf("the API service does not check the policy: %v", a)
				}
				if a := args(objs, release+"-operator"); !slices.Contains(a, "--network-policy-check") {
					t.Errorf("the operator does not probe the policy: %v", a)
				}
			})
		}
	}
}

var (
	ingressOnly = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
	both        = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}
)

func component(c string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": "boxfork", "app.kubernetes.io/instance": release, "app.kubernetes.io/component": c}
}

func checkSandboxes(t *testing.T, sb networkingv1.NetworkPolicy, except4, except6 []string) {
	t.Helper()
	sel := sb.Spec.PodSelector
	if len(sel.MatchLabels) != 0 || len(sel.MatchExpressions) != 2 ||
		sel.MatchExpressions[0].Key != v1alpha1.LabelSandbox || sel.MatchExpressions[0].Operator != metav1.LabelSelectorOpExists ||
		sel.MatchExpressions[1].Key != v1alpha1.LabelNetwork || sel.MatchExpressions[1].Operator != metav1.LabelSelectorOpNotIn ||
		!slices.Equal(sel.MatchExpressions[1].Values, []string{string(v1alpha1.NetworkNone)}) {
		t.Errorf("sandboxes: selects %+v", sel)
	}
	if !slices.Equal(sb.Spec.PolicyTypes, both) {
		t.Errorf("sandboxes: policy types %v", sb.Spec.PolicyTypes)
	}
	if in := sb.Spec.Ingress; len(in) != 1 || len(in[0].From) != 1 || in[0].From[0].IPBlock != nil || in[0].From[0].NamespaceSelector != nil ||
		in[0].From[0].PodSelector == nil || !maps.Equal(in[0].From[0].PodSelector.MatchLabels, component("api")) {
		t.Errorf("sandboxes: let in %+v, want only the API service's pods", in)
	}
	eg := sb.Spec.Egress
	if len(eg) != 3 {
		t.Fatalf("sandboxes: egress %+v", eg)
	}
	if got := ipBlocks(eg[0].To); len(got) != 2 || !slices.Equal(got["0.0.0.0/0"], except4) || !slices.Equal(got["::/0"], except6) || len(eg[0].Ports) != 0 {
		t.Errorf("sandboxes: let out to %v on %v, want all but %v and %v", got, eg[0].Ports, except4, except6)
	}
	dns := ipBlocks(eg[1].To)
	for _, a := range append(slices.Clone(hostfw.Blocked), hostfw.Blocked6...) {
		if except, ok := dns[a]; !ok || len(except) != 0 {
			t.Errorf("sandboxes: no name lookups at %s: %v", a, dns)
		}
	}
	if len(dns) != len(hostfw.Blocked)+len(hostfw.Blocked6) || !port53(eg[1].Ports) {
		t.Errorf("sandboxes: name lookups %v on %v", dns, eg[1].Ports)
	}
	// The cluster's name servers, which are among its pods.
	if to := eg[2].To; len(to) != 1 || to[0].IPBlock != nil ||
		to[0].NamespaceSelector == nil || !maps.Equal(to[0].NamespaceSelector.MatchLabels, map[string]string{"kubernetes.io/metadata.name": "kube-system"}) ||
		to[0].PodSelector == nil || !maps.Equal(to[0].PodSelector.MatchLabels, map[string]string{"k8s-app": "kube-dns"}) || !port53(eg[2].Ports) {
		t.Errorf("sandboxes: the cluster's name servers: %+v on %v", to, eg[2].Ports)
	}
}

func port53(ports []networkingv1.NetworkPolicyPort) bool {
	return len(ports) == 2 && *ports[0].Protocol == "UDP" && ports[0].Port.IntValue() == 53 && *ports[1].Protocol == "TCP" && ports[1].Port.IntValue() == 53
}

func checkOffline(t *testing.T, off networkingv1.NetworkPolicy) {
	t.Helper()
	if !maps.Equal(off.Spec.PodSelector.MatchLabels, map[string]string{v1alpha1.LabelNetwork: string(v1alpha1.NetworkNone)}) ||
		len(off.Spec.PodSelector.MatchExpressions) != 0 || len(off.Spec.Ingress)+len(off.Spec.Egress) != 0 || !slices.Equal(off.Spec.PolicyTypes, both) {
		t.Errorf("sandboxes without network: %+v", off.Spec)
	}
}

// The API service takes calls on its port from any pod but a sandbox, and
// from outside the cluster's pods: a load balancer, say.
func checkAPI(t *testing.T, api networkingv1.NetworkPolicy, pods4, pods6 []string) {
	t.Helper()
	if !maps.Equal(api.Spec.PodSelector.MatchLabels, component("api")) || !slices.Equal(api.Spec.PolicyTypes, ingressOnly) {
		t.Errorf("api: selects %+v, types %v", api.Spec.PodSelector, api.Spec.PolicyTypes)
	}
	in := api.Spec.Ingress
	if len(in) != 1 || len(in[0].Ports) != 1 || *in[0].Ports[0].Protocol != "TCP" || in[0].Ports[0].Port.IntValue() != 7070 {
		t.Fatalf("api: let in %+v", in)
	}
	from := in[0].From
	notSandbox := from[0]
	if notSandbox.IPBlock != nil || notSandbox.NamespaceSelector == nil || len(notSandbox.NamespaceSelector.MatchLabels)+len(notSandbox.NamespaceSelector.MatchExpressions) != 0 ||
		notSandbox.PodSelector == nil || len(notSandbox.PodSelector.MatchLabels) != 0 || len(notSandbox.PodSelector.MatchExpressions) != 1 ||
		notSandbox.PodSelector.MatchExpressions[0].Key != v1alpha1.LabelSandbox || notSandbox.PodSelector.MatchExpressions[0].Operator != metav1.LabelSelectorOpDoesNotExist {
		t.Errorf("api: let in %+v, want every pod but sandboxes", notSandbox)
	}
	want := map[string][]string{}
	if len(pods4) > 0 {
		want["0.0.0.0/0"] = pods4
	}
	if len(pods6) > 0 {
		want["::/0"] = pods6
	}
	if got := ipBlocks(from[1:]); len(from) != 1+len(want) || !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("api: let in from %v, want all but the pods' ranges %v", got, want)
	}
}

// Nothing comes in to the operator from a pod. The kubelet's probes come
// from the node, which network policies do not hold back.
func checkOperator(t *testing.T, op networkingv1.NetworkPolicy) {
	t.Helper()
	if !maps.Equal(op.Spec.PodSelector.MatchLabels, component("operator")) || !slices.Equal(op.Spec.PolicyTypes, ingressOnly) || len(op.Spec.Ingress) != 0 {
		t.Errorf("operator: %+v", op.Spec)
	}
}

// Nothing comes in to the node agent: it opens no port.
func checkAgent(t *testing.T, ag networkingv1.NetworkPolicy) {
	t.Helper()
	if !maps.Equal(ag.Spec.PodSelector.MatchLabels, component("agent")) || !slices.Equal(ag.Spec.PolicyTypes, ingressOnly) || len(ag.Spec.Ingress) != 0 {
		t.Errorf("agent: %+v", ag.Spec)
	}
}

// The registry takes pushes and deletes from the agent alone, at the port of
// the push registry. It takes pulls at the port of the read-only registry,
// from the nodes through its node port: from the nodes' ranges, or, where
// the values do not name them, from outside the pods' ranges.
func checkRegistry(t *testing.T, reg networkingv1.NetworkPolicy, pods4, pods6, nodes []string) {
	t.Helper()
	if !maps.Equal(reg.Spec.PodSelector.MatchLabels, component("registry")) || !slices.Equal(reg.Spec.PolicyTypes, ingressOnly) {
		t.Errorf("registry: selects %+v, types %v", reg.Spec.PodSelector, reg.Spec.PolicyTypes)
	}
	in := reg.Spec.Ingress
	port := func(r networkingv1.NetworkPolicyIngressRule) int {
		if len(r.Ports) != 1 || *r.Ports[0].Protocol != "TCP" {
			return 0
		}
		return r.Ports[0].Port.IntValue()
	}
	if len(in) != 2 || port(in[0]) != 5000 || port(in[1]) != 5001 {
		t.Fatalf("registry: let in %+v, want the push port 5000 and the pull port 5001", in)
	}
	push := in[0].From
	if len(push) != 1 || push[0].PodSelector == nil || push[0].NamespaceSelector != nil || push[0].IPBlock != nil ||
		!maps.Equal(push[0].PodSelector.MatchLabels, component("agent")) {
		t.Errorf("registry: the push port lets in %+v, want the agent only", push)
	}
	want := map[string][]string{"0.0.0.0/0": pods4, "::/0": pods6}
	if len(nodes) > 0 {
		want = map[string][]string{}
		for _, n := range nodes {
			want[n] = nil
		}
	}
	pull := in[1].From
	for _, p := range pull {
		if p.IPBlock == nil {
			t.Errorf("registry: the pull port lets in %+v", p)
		}
	}
	if got := ipBlocks(pull); !maps.EqualFunc(got, want, func(a, b []string) bool { return len(a)+len(b) == 0 || slices.Equal(a, b) }) {
		t.Errorf("registry: the pull port lets in %v, want %v", got, want)
	}
}

// With the policies off, the chart makes none, and neither the API service
// nor the operator waits for one.
func TestNetworkPoliciesOff(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "networkPolicy: {enabled: false}")
			if nps := policies(t, objs); len(nps) != 0 {
				t.Errorf("network policies: %v", nps)
			}
			for _, a := range append(args(objs, release+"-api"), args(objs, release+"-operator")...) {
				if strings.HasPrefix(a, "--network-policy") {
					t.Errorf("argument %s", a)
				}
			}
		})
	}
}

// The API service and the operator each know their release: what the one
// makes carries it, and the other runs only that.
func TestEachPartKnowsItsRelease(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			for _, d := range []string{release + "-api", release + "-operator"} {
				if a := args(objs, d); !slices.Contains(a, "--release="+release) {
					t.Errorf("%s: %v", d, a)
				}
			}
		})
	}
}

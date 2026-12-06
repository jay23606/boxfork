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

// args are the arguments of the container of a Deployment.
func args(objs []map[string]any, deployment string) []string {
	for _, o := range objs {
		if o["kind"] != "Deployment" || o["metadata"].(map[string]any)["name"] != deployment {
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
// network policy selects, and the addresses it keeps sandboxes from.
func TestEveryNetworkPolicyOfTheChart(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			nps := policies(t, objs)
			if len(nps) != 2 {
				t.Fatalf("network policies: %v", nps)
			}

			sb, ok := nps[release+"-sandboxes"]
			if !ok {
				t.Fatalf("no policy %s-sandboxes: %v", release, nps)
			}
			sel := sb.Spec.PodSelector
			if len(sel.MatchLabels) != 0 || len(sel.MatchExpressions) != 2 ||
				sel.MatchExpressions[0].Key != v1alpha1.LabelSandbox || sel.MatchExpressions[0].Operator != metav1.LabelSelectorOpExists ||
				sel.MatchExpressions[1].Key != v1alpha1.LabelNetwork || sel.MatchExpressions[1].Operator != metav1.LabelSelectorOpNotIn ||
				!slices.Equal(sel.MatchExpressions[1].Values, []string{string(v1alpha1.NetworkNone)}) {
				t.Errorf("sandboxes: selects %+v", sel)
			}
			if !slices.Equal(sb.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}) {
				t.Errorf("sandboxes: policy types %v", sb.Spec.PolicyTypes)
			}
			if in := sb.Spec.Ingress; len(in) != 1 || len(in[0].From) != 1 || in[0].From[0].IPBlock != nil || in[0].From[0].NamespaceSelector != nil ||
				!maps.Equal(in[0].From[0].PodSelector.MatchLabels, map[string]string{
					"app.kubernetes.io/name": "boxfork", "app.kubernetes.io/instance": release, "app.kubernetes.io/component": "api",
				}) {
				t.Errorf("sandboxes: let in %+v, want only the API service's pods", in)
			}
			eg := sb.Spec.Egress
			if len(eg) != 2 {
				t.Fatalf("sandboxes: egress %+v", eg)
			}
			if got := ipBlocks(eg[0].To); len(got) != 2 || !slices.Equal(got["0.0.0.0/0"], hostfw.Blocked) || !slices.Equal(got["::/0"], hostfw.Blocked6) || len(eg[0].Ports) != 0 {
				t.Errorf("sandboxes: let out to %v on %v", got, eg[0].Ports)
			}
			dns := ipBlocks(eg[1].To)
			for _, a := range append(slices.Clone(hostfw.Blocked), hostfw.Blocked6...) {
				if except, ok := dns[a]; !ok || len(except) != 0 {
					t.Errorf("sandboxes: no name lookups at %s: %v", a, dns)
				}
			}
			if len(dns) != len(hostfw.Blocked)+len(hostfw.Blocked6) || len(eg[1].Ports) != 2 || eg[1].Ports[0].Port.IntValue() != 53 || eg[1].Ports[1].Port.IntValue() != 53 {
				t.Errorf("sandboxes: name lookups %v on %v", dns, eg[1].Ports)
			}

			off, ok := nps[release+"-sandboxes-offline"]
			if !ok {
				t.Fatalf("no policy %s-sandboxes-offline: %v", release, nps)
			}
			if !maps.Equal(off.Spec.PodSelector.MatchLabels, map[string]string{v1alpha1.LabelNetwork: string(v1alpha1.NetworkNone)}) ||
				len(off.Spec.PodSelector.MatchExpressions) != 0 || len(off.Spec.Ingress)+len(off.Spec.Egress) != 0 ||
				!slices.Equal(off.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}) {
				t.Errorf("sandboxes without network: %+v", off.Spec)
			}

			if a := args(objs, release+"-api"); !slices.Contains(a, "--network-policy="+release+"-sandboxes") {
				t.Errorf("the API service does not check the policy: %v", a)
			}
			if a := args(objs, release+"-operator"); !slices.Contains(a, "--network-policy-check") {
				t.Errorf("the operator does not probe the policy: %v", a)
			}
		})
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

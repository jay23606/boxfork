// Package chart holds the Helm chart of boxfork on Kubernetes. Its tests keep
// the chart in line with the code.
package chart

import (
	"os"
	"slices"
	"testing"

	"sigs.k8s.io/yaml"

	"boxfork/internal/hostfw"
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

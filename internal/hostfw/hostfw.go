// Package hostfw keeps sandboxes away from the addresses a cloud machine
// answers its own questions on.
//
// A cloud gives each machine a metadata service at a fixed address. Anything
// on the machine that asks is told the machine's start-up script and, where
// the machine has a role or service account, handed credentials for it. A
// sandbox's traffic leaves through the machine, so without a rule against it
// code in a sandbox can ask too.
package hostfw

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"strings"
)

// Chain holds the rules. Docker's own DOCKER-USER chain, which Docker
// leaves alone and consults before its own rules, sends sandbox traffic
// through it.
const Chain = "AGENTBOX-METADATA"

const dockerUser = "DOCKER-USER"

// Blocked are the IPv4 destinations sandboxes are kept from.
var Blocked = []string{
	"169.254.0.0/16",     // link-local: the metadata service of AWS, Google Cloud, Azure, DigitalOcean, Hetzner, Oracle and others
	"168.63.129.16/32",   // Azure's host agent
	"100.100.100.200/32", // Alibaba Cloud's metadata service
	"192.0.0.192/32",     // Oracle Cloud's older metadata address
}

// Blocked6 are the IPv6 destinations.
var Blocked6 = []string{
	"fd00:ec2::254/128", // AWS's metadata service over IPv6
	"fd20:ce::254/128",  // Google Cloud's
	"fd00:42::42/128",   // Scaleway's
}

// Run runs a command with text on its standard input and returns what it
// printed, errors included.
type Run func(ctx context.Context, stdin string, name string, args ...string) (string, error)

// Exec runs commands on this machine.
func Exec(ctx context.Context, stdin string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// ErrUnavailable reports that this machine's firewall cannot be set from
// here: there is no iptables, no right to use it, or no Docker chain to
// hook into.
var ErrUnavailable = errors.New("the firewall cannot be set from here")

// Block keeps traffic from the subnets, a sandbox network's own, away from
// the metadata addresses. Name lookups (port 53) stay allowed: on some
// clouds the machine's name server is at the same address as its metadata
// service. It can be called again at any time: it leaves one copy of each
// rule, puts its rules back in front of any that were added before them
// since, and takes away the ones it set for a subnet that is no longer one
// of the sandbox network's.
//
// The rules are met by traffic the machine forwards. An address that the
// machine itself answers on, such as a credentials helper it runs at a
// link-local address, is not forwarded and so not covered.
func Block(ctx context.Context, run Run, subnets []string) error {
	v4, v6, err := split(subnets)
	if err != nil {
		return err
	}
	if len(v4)+len(v6) == 0 {
		return fmt.Errorf("%w: the sandbox network has no subnet", ErrUnavailable)
	}
	if len(v4) > 0 {
		if err := block(ctx, run, "iptables", v4, Blocked); err != nil {
			return err
		}
	}
	if len(v6) > 0 {
		if err := block(ctx, run, "ip6tables", v6, Blocked6); err != nil {
			return err
		}
	}
	return nil
}

// Unblock takes away what Block set, for a daemon told not to block. It
// reports whether there was anything to take away. A machine without the
// firewall, or one this process may not change, has nothing of Block's.
func Unblock(ctx context.Context, run Run) (removed bool, err error) {
	for _, tool := range []string{"iptables", "ip6tables"} {
		r, e := unblock(ctx, run, tool)
		removed = removed || r
		if e != nil && err == nil {
			err = e
		}
	}
	return removed, err
}

func split(subnets []string) (v4, v6 []string, err error) {
	for _, s := range subnets {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, nil, fmt.Errorf("the sandbox network's subnet %q is not one: %w", s, err)
		}
		if p.Addr().Is4() {
			v4 = append(v4, p.Masked().String())
		} else {
			v6 = append(v6, p.Masked().String())
		}
	}
	return v4, v6, nil
}

// jumps lists the rules of Docker's chain, first to last, each as the words
// after "-A DOCKER-USER ".
func jumps(ctx context.Context, run Run, tool string) ([]string, error) {
	out, err := run(ctx, "", tool, "-w", "5", "-S", dockerUser)
	if err != nil {
		return nil, errors.New(firstLine(out, err))
	}
	var rules []string
	for _, line := range strings.Split(out, "\n") {
		if rule, ok := strings.CutPrefix(strings.TrimSpace(line), "-A "+dockerUser+" "); ok {
			rules = append(rules, rule)
		}
	}
	return rules, nil
}

// ours reports whether a rule of Docker's chain is one Block wrote, and for
// which subnet.
func ours(rule string) (subnet string, ok bool) {
	f := strings.Fields(rule)
	if len(f) == 4 && f[0] == "-s" && f[2] == "-j" && f[3] == Chain {
		return f[1], true
	}
	return "", false
}

func block(ctx context.Context, run Run, tool string, subnets, blocked []string) error {
	// -w: wait for the lock other tools hold while they change rules.
	rules, err := jumps(ctx, run, tool)
	if err != nil {
		return fmt.Errorf("%w: %s has no %s chain to hook into, or cannot be run: %s", ErrUnavailable, tool, dockerUser, err)
	}
	// Docker sends what the machine forwards through its chain. Where that
	// is not so, rules in the chain are met by nothing.
	if out, err := run(ctx, "", tool, "-w", "5", "-C", "FORWARD", "-j", dockerUser); err != nil {
		return fmt.Errorf("%w: forwarded traffic is not sent through the %s chain, so rules in it would not be met: %s", ErrUnavailable, dockerUser, firstLine(out, err))
	}
	// The chain is replaced in one step, so there is no moment without its
	// rules. A refusal the sender hears of beats a silence it waits out;
	// where the kernel cannot refuse, the packets are dropped.
	var lastOut string
	var lastErr error
	for _, verdict := range []string{"REJECT", "DROP"} {
		var b strings.Builder
		b.WriteString("*filter\n:" + Chain + " - [0:0]\n")
		for _, dst := range blocked {
			b.WriteString("-A " + Chain + " -d " + dst + " -p udp --dport 53 -j RETURN\n")
			b.WriteString("-A " + Chain + " -d " + dst + " -p tcp --dport 53 -j RETURN\n")
			b.WriteString("-A " + Chain + " -d " + dst + " -j " + verdict + "\n")
		}
		b.WriteString("COMMIT\n")
		if lastOut, lastErr = run(ctx, b.String(), tool+"-restore", "-w", "5", "--noflush"); lastErr == nil {
			break
		}
	}
	if lastErr != nil {
		return fmt.Errorf("%w: writing the %s rules failed: %s", ErrUnavailable, tool, firstLine(lastOut, lastErr))
	}
	// A subnet's rule is in place when nothing but rules of ours comes
	// before it: a rule somebody added in front since could let the
	// traffic through first.
	inPlace := map[string]bool{}
	for _, rule := range rules {
		subnet, ok := ours(rule)
		if !ok {
			break
		}
		inPlace[subnet] = true
	}
	added := false
	for _, subnet := range subnets {
		if inPlace[subnet] {
			continue
		}
		// First, so that no rule before it lets the traffic through. A copy
		// further down is taken away below, after this one is there.
		if out, err := run(ctx, "", tool, "-w", "5", "-I", dockerUser, "-s", subnet, "-j", Chain); err != nil {
			return fmt.Errorf("%w: adding the %s rule for %s failed: %s", ErrUnavailable, tool, subnet, firstLine(out, err))
		}
		added = true
	}
	if added {
		if rules, err = jumps(ctx, run, tool); err != nil {
			return fmt.Errorf("%w: reading the %s chain back failed: %s", ErrUnavailable, dockerUser, err)
		}
	}
	return tidy(ctx, run, tool, rules, subnets)
}

// tidy takes away the rules of ours that are not wanted: a second copy of
// one, and one for a subnet that is not the sandbox network's any more,
// which would otherwise fall on whatever network is given that range next.
// From the last rule up, so that the numbers of the ones before stay right.
func tidy(ctx context.Context, run Run, tool string, rules, keep []string) error {
	first := map[string]int{}
	for i, rule := range rules {
		if subnet, ok := ours(rule); ok {
			if _, seen := first[subnet]; !seen {
				first[subnet] = i
			}
		}
	}
	for i := len(rules) - 1; i >= 0; i-- {
		subnet, ok := ours(rules[i])
		if !ok || (first[subnet] == i && contains(keep, subnet)) {
			continue
		}
		if out, err := run(ctx, "", tool, "-w", "5", "-D", dockerUser, fmt.Sprint(i+1)); err != nil {
			return fmt.Errorf("%w: taking away an old %s rule for %s failed: %s", ErrUnavailable, tool, subnet, firstLine(out, err))
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func unblock(ctx context.Context, run Run, tool string) (removed bool, err error) {
	rules, err := jumps(ctx, run, tool)
	if err != nil {
		return false, nil // no firewall here, or not ours to read: nothing of Block's
	}
	// The rules that send traffic to the chain first. While one of them
	// stays, the chain keeps its own: emptied, it would let through what
	// it is still asked about.
	if err := tidy(ctx, run, tool, rules, nil); err != nil {
		return false, err
	}
	// Then the chain itself: emptied and removed. Where it never was,
	// emptying fails and there was nothing of Block's: a rule of ours
	// cannot be there without it.
	if _, err := run(ctx, "", tool, "-w", "5", "-F", Chain); err != nil {
		return false, nil
	}
	if out, err := run(ctx, "", tool, "-w", "5", "-X", Chain); err != nil {
		return true, fmt.Errorf("removing the %s chain failed: %s", Chain, firstLine(out, err))
	}
	return true, nil
}

func firstLine(out string, err error) string {
	out = strings.TrimSpace(out)
	if line, _, _ := strings.Cut(out, "\n"); line != "" {
		return line
	}
	return err.Error()
}

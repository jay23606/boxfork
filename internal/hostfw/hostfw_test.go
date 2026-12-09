package hostfw

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// fw stands in for iptables: it keeps chains of rules and understands the
// few commands Block uses.
type fw struct {
	chains map[string][]string // per tool: "iptables/CHAIN" -> rules
	calls  []string
	// noReject makes a restore with REJECT in it fail, as a kernel without
	// that target does.
	noReject bool
	// fail makes a command whose text contains the key fail with the value.
	fail map[string]string
}

// newFW is a machine with Docker on it: the chain Docker makes for others'
// rules, and forwarded traffic sent through it.
func newFW(tools ...string) *fw {
	f := &fw{chains: map[string][]string{}, fail: map[string]string{}}
	for _, tool := range tools {
		f.chains[tool+"/"+dockerUser] = []string{}
		f.chains[tool+"/FORWARD"] = []string{"-j " + dockerUser, "-j DOCKER-FORWARD"}
	}
	return f
}

func (f *fw) run(_ context.Context, stdin, name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	for key, msg := range f.fail {
		if strings.Contains(call, key) {
			return msg + "\n", errors.New("exit status 1")
		}
	}
	tool := strings.TrimSuffix(name, "-restore")
	if _, known := f.chains[tool+"/"+dockerUser]; !known && tool != "iptables" && tool != "ip6tables" {
		return "", fmt.Errorf("exec: %q: executable file not found in $PATH", name)
	}
	if strings.HasSuffix(name, "-restore") {
		if !slices.Contains(args, "--noflush") {
			return "restore would flush every chain\n", errors.New("exit status 1")
		}
		if f.noReject && strings.Contains(stdin, "-j REJECT") {
			return "iptables-restore: line 4 failed: No chain/target/match by that name.\n", errors.New("exit status 2")
		}
		lines := strings.Split(strings.TrimSpace(stdin), "\n")
		if lines[0] != "*filter" || lines[len(lines)-1] != "COMMIT" {
			return "bad restore input\n", errors.New("exit status 1")
		}
		for _, line := range lines[1 : len(lines)-1] {
			if chain, ok := strings.CutPrefix(line, ":"); ok {
				// Naming a chain empties it.
				f.chains[tool+"/"+strings.Fields(chain)[0]] = []string{}
			} else if rest, ok := strings.CutPrefix(line, "-A "); ok {
				chain, rule, _ := strings.Cut(rest, " ")
				key := tool + "/" + chain
				if _, ok := f.chains[key]; !ok {
					return "no chain " + chain + "\n", errors.New("exit status 1")
				}
				f.chains[key] = append(f.chains[key], rule)
			} else {
				return "bad line " + line + "\n", errors.New("exit status 1")
			}
		}
		return "", nil
	}
	// iptables -w 5 <op> CHAIN rule...
	if len(args) < 4 || args[0] != "-w" {
		return "bad arguments\n", errors.New("exit status 2")
	}
	op, rest := args[2], args[3:]
	key := tool + "/" + rest[0]
	rules, ok := f.chains[key]
	if !ok {
		return "iptables: No chain/target/match by that name.\n", errors.New("exit status 1")
	}
	rule := strings.Join(rest[1:], " ")
	switch op {
	case "-S":
		out := "-N " + rest[0] + "\n"
		for _, r := range rules {
			out += "-A " + rest[0] + " " + r + "\n"
		}
		return out, nil
	case "-D": // by number, counted from 1
		var n int
		if _, err := fmt.Sscanf(rule, "%d", &n); err != nil || n < 1 || n > len(rules) {
			return "iptables: Index of deletion too big.\n", errors.New("exit status 1")
		}
		f.chains[key] = slices.Delete(slices.Clone(rules), n-1, n)
		return "", nil
	case "-F":
		f.chains[key] = []string{}
		return "", nil
	case "-X":
		for k, rs := range f.chains {
			if strings.HasPrefix(k, tool+"/") && slices.ContainsFunc(rs, func(r string) bool { return strings.HasSuffix(r, "-j "+rest[0]) }) {
				return "iptables: Too many links.\n", errors.New("exit status 1")
			}
		}
		if len(rules) != 0 {
			return "iptables: Directory not empty.\n", errors.New("exit status 1")
		}
		delete(f.chains, key)
		return "", nil
	case "-C":
		if !slices.Contains(rules, rule) {
			return "iptables: Bad rule (does a matching rule exist in that chain?).\n", errors.New("exit status 1")
		}
		return "", nil
	case "-I":
		f.chains[key] = append([]string{rule}, rules...)
		return "", nil
	}
	return "unknown operation " + op + "\n", errors.New("exit status 2")
}

func TestBlock(t *testing.T) {
	ctx := context.Background()
	f := newFW("iptables")
	// A rule somebody else put in Docker's chain stays where it is, after ours.
	f.chains["iptables/"+dockerUser] = []string{"-s 10.1.0.0/16 -j ACCEPT"}
	if err := Block(ctx, f.run, []string{"172.18.0.1/16"}); err != nil {
		t.Fatal(err)
	}
	// Sandbox traffic is sent through the chain first, by the network's
	// subnet and not the address inside it that was given.
	if got := f.chains["iptables/"+dockerUser]; !slices.Equal(got, []string{"-s 172.18.0.0/16 -j " + Chain, "-s 10.1.0.0/16 -j ACCEPT"}) {
		t.Fatalf("%s: %q", dockerUser, got)
	}
	rules := f.chains["iptables/"+Chain]
	if len(rules) != 3*len(Blocked) {
		t.Fatalf("%d rules for %d destinations: %q", len(rules), len(Blocked), rules)
	}
	for i, dst := range Blocked {
		// Name lookups are let through before the rest is refused.
		want := []string{
			"-d " + dst + " -p udp --dport 53 -j RETURN",
			"-d " + dst + " -p tcp --dport 53 -j RETURN",
			"-d " + dst + " -j REJECT",
		}
		if got := rules[3*i : 3*i+3]; !slices.Equal(got, want) {
			t.Errorf("rules for %s: %q", dst, got)
		}
	}
	// The address every large cloud answers on is among them.
	if !slices.Contains(rules, "-d 169.254.0.0/16 -j REJECT") {
		t.Errorf("the link-local range is not refused: %q", rules)
	}

	// Again, as at each start of the daemon: one copy of everything.
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	if got := f.chains["iptables/"+dockerUser]; len(got) != 2 {
		t.Fatalf("%s after a second call: %q", dockerUser, got)
	}
	if got := f.chains["iptables/"+Chain]; !slices.Equal(got, rules) {
		t.Fatalf("the chain after a second call: %q", got)
	}
	// A second subnet gets its own jump.
	if err := Block(ctx, f.run, []string{"172.18.0.0/16", "10.77.0.0/24"}); err != nil {
		t.Fatal(err)
	}
	if got := f.chains["iptables/"+dockerUser]; len(got) != 3 || got[0] != "-s 10.77.0.0/24 -j "+Chain {
		t.Fatalf("%s with two subnets: %q", dockerUser, got)
	}
	// Nothing was run that takes anything away, here where there was
	// nothing of ours to take, or that changes any other chain.
	for _, call := range f.calls {
		if strings.Contains(call, "-F") || strings.Contains(call, "-D ") || strings.Contains(call, "-P ") || strings.Contains(call, "-X") {
			t.Errorf("ran %q", call)
		}
	}
	if got := f.chains["iptables/FORWARD"]; !slices.Equal(got, []string{"-j " + dockerUser, "-j DOCKER-FORWARD"}) {
		t.Errorf("FORWARD was changed: %q", got)
	}
}

// A rule somebody adds in front of ours later could let sandbox traffic
// through before ours is met. The next call puts ours first again, with the
// new one there before the old one goes, and leaves the other's rule.
func TestBlockPutsItsRuleBackInFront(t *testing.T) {
	ctx := context.Background()
	f := newFW("iptables")
	jump := "-s 172.18.0.0/16 -j " + Chain
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	f.chains["iptables/"+dockerUser] = append([]string{"-s 172.16.0.0/12 -j ACCEPT"}, f.chains["iptables/"+dockerUser]...)
	f.calls = nil
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	if got := f.chains["iptables/"+dockerUser]; !slices.Equal(got, []string{jump, "-s 172.16.0.0/12 -j ACCEPT"}) {
		t.Fatalf("%s: %q", dockerUser, got)
	}
	var changes []string
	for _, call := range f.calls {
		if strings.Contains(call, " -I ") || strings.Contains(call, " -D ") {
			changes = append(changes, call)
		}
	}
	if !slices.Equal(changes, []string{"iptables -w 5 -I " + dockerUser + " " + jump, "iptables -w 5 -D " + dockerUser + " 3"}) {
		t.Fatalf("changes, in order: %q", changes)
	}
	// With two subnets, each other's rule in front does not count as
	// being out of place.
	f = newFW("iptables")
	both := []string{"172.18.0.0/16", "10.77.0.0/24"}
	if err := Block(ctx, f.run, both); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if err := Block(ctx, f.run, both); err != nil {
		t.Fatal(err)
	}
	for _, call := range f.calls {
		if strings.Contains(call, " -I ") || strings.Contains(call, " -D ") {
			t.Errorf("a second call with nothing changed ran %q", call)
		}
	}
}

// A sandbox network that was made again may have another range. The rule
// for the old one would fall on whatever network is given that range next,
// which then could not reach its own cloud's metadata service.
func TestBlockTakesAwayTheRuleForARangeNoLongerUsed(t *testing.T) {
	ctx := context.Background()
	f := newFW("iptables")
	f.chains["iptables/"+dockerUser] = []string{"-s 10.9.0.0/16 -j " + Chain + " -m comment --comment theirs", "-s 10.1.0.0/16 -j ACCEPT"}
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	if err := Block(ctx, f.run, []string{"172.19.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	// Ours for the new range first; ours for the old one gone; a rule that
	// is not exactly of our making, and the other's rule, where they were.
	want := []string{"-s 172.19.0.0/16 -j " + Chain, "-s 10.9.0.0/16 -j " + Chain + " -m comment --comment theirs", "-s 10.1.0.0/16 -j ACCEPT"}
	if got := f.chains["iptables/"+dockerUser]; !slices.Equal(got, want) {
		t.Fatalf("%s: %q", dockerUser, got)
	}
	// A copy too many, as two daemons racing could leave, goes as well.
	f = newFW("iptables")
	jump := "-s 172.18.0.0/16 -j " + Chain
	f.chains["iptables/"+dockerUser] = []string{jump, jump, "-s 10.1.0.0/16 -j ACCEPT", jump}
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	if got := f.chains["iptables/"+dockerUser]; !slices.Equal(got, []string{jump, "-s 10.1.0.0/16 -j ACCEPT"}) {
		t.Fatalf("%s after copies: %q", dockerUser, got)
	}
	// A rule that cannot be taken away is said.
	f = newFW("iptables")
	f.chains["iptables/"+dockerUser] = []string{"-s 10.9.0.0/16 -j " + Chain}
	f.fail[" -D "] = "iptables: Resource temporarily unavailable."
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "taking away an old iptables rule for 10.9.0.0/16 failed") {
		t.Fatalf("a rule that stays: %v", err)
	}
}

// Rules in Docker's chain are met only by traffic that is sent through it.
func TestBlockWhereDockersChainIsNotConsulted(t *testing.T) {
	f := newFW("iptables")
	f.chains["iptables/FORWARD"] = []string{"-j ACCEPT"}
	err := Block(context.Background(), f.run, []string{"172.18.0.0/16"})
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "forwarded traffic is not sent through the DOCKER-USER chain") {
		t.Fatalf("%v", err)
	}
	if _, made := f.chains["iptables/"+Chain]; made || len(f.chains["iptables/"+dockerUser]) != 0 {
		t.Fatalf("rules were written all the same: %q", f.chains)
	}
}

func TestUnblock(t *testing.T) {
	ctx := context.Background()
	f := newFW("iptables", "ip6tables")
	theirs := "-s 10.1.0.0/16 -j ACCEPT"
	f.chains["iptables/"+dockerUser] = []string{theirs}
	if err := Block(ctx, f.run, []string{"172.18.0.0/16", "fd12:3456::/64"}); err != nil {
		t.Fatal(err)
	}
	removed, err := Unblock(ctx, f.run)
	if err != nil || !removed {
		t.Fatalf("removed %v, %v", removed, err)
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		if _, there := f.chains[tool+"/"+Chain]; there {
			t.Errorf("%s: the chain is still there", tool)
		}
	}
	if got := f.chains["iptables/"+dockerUser]; !slices.Equal(got, []string{theirs}) {
		t.Errorf("%s: %q", dockerUser, got)
	}
	if got := f.chains["ip6tables/"+dockerUser]; len(got) != 0 {
		t.Errorf("ip6tables %s: %q", dockerUser, got)
	}
	// Again, with nothing left: nothing removed, nothing wrong.
	if removed, err := Unblock(ctx, f.run); err != nil || removed {
		t.Fatalf("a second time: removed %v, %v", removed, err)
	}
	// The chain alone, its rule in Docker's chain gone already, as after
	// Docker was started again: that is something taken away too.
	f.chains["iptables/"+Chain] = []string{"-d 169.254.0.0/16 -j REJECT"}
	if removed, err := Unblock(ctx, f.run); err != nil || !removed {
		t.Fatalf("with only the chain left: removed %v, %v", removed, err)
	}
	if _, there := f.chains["iptables/"+Chain]; there {
		t.Fatal("the chain is still there")
	}
	// On a machine with no firewall of this kind there is nothing to do.
	none := &fw{chains: map[string][]string{}, fail: map[string]string{"tables": "not found"}}
	if removed, err := Unblock(ctx, none.run); err != nil || removed {
		t.Fatalf("with no firewall: removed %v, %v", removed, err)
	}
	// A rule that will not go is said, and the chain is not called gone.
	f = newFW("iptables")
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	f.fail[" -D "] = "iptables: Resource temporarily unavailable."
	if _, err := Unblock(ctx, f.run); err == nil {
		t.Fatal("a rule that could not be taken away went unsaid")
	}
	// And the chain it still sends traffic to keeps its rules: emptied,
	// it would let through what it is still asked about.
	if got := f.chains["iptables/"+Chain]; len(got) != 3*len(Blocked) {
		t.Fatalf("the chain under a rule that stayed: %q", got)
	}
	f = newFW("iptables")
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	f.fail[" -X "] = "iptables: Too many links."
	if removed, err := Unblock(ctx, f.run); err == nil || !removed || !strings.Contains(err.Error(), "removing the "+Chain+" chain failed") {
		t.Fatalf("a chain that could not be removed: removed %v, %v", removed, err)
	}
}

func TestBlockOverIPv6(t *testing.T) {
	f := newFW("iptables", "ip6tables")
	if err := Block(context.Background(), f.run, []string{"172.18.0.0/16", "fd12:3456::/64"}); err != nil {
		t.Fatal(err)
	}
	if got := f.chains["ip6tables/"+dockerUser]; !slices.Equal(got, []string{"-s fd12:3456::/64 -j " + Chain}) {
		t.Fatalf("ip6tables %s: %q", dockerUser, got)
	}
	if got := f.chains["ip6tables/"+Chain]; !slices.Contains(got, "-d fd00:ec2::254/128 -j REJECT") {
		t.Fatalf("ip6tables chain: %q", got)
	}
	// An IPv4 network alone never touches ip6tables.
	f = newFW("iptables")
	f.fail["ip6tables"] = "should not be run"
	if err := Block(context.Background(), f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
}

// The addresses are named here one by one: a list checked only against
// itself would not notice one going missing.
func TestWhatIsBlocked(t *testing.T) {
	f := newFW("iptables", "ip6tables")
	if err := Block(context.Background(), f.run, []string{"172.18.0.0/16", "fd12:3456::/64"}); err != nil {
		t.Fatal(err)
	}
	for _, dst := range []string{
		"169.254.0.0/16",     // AWS, Google Cloud, Azure and most others, at 169.254.169.254; Scaleway at 169.254.42.42
		"168.63.129.16/32",   // Azure's host agent
		"100.100.100.200/32", // Alibaba Cloud
		"192.0.0.192/32",     // Oracle Cloud's older address
	} {
		if got := f.chains["iptables/"+Chain]; !slices.Contains(got, "-d "+dst+" -j REJECT") {
			t.Errorf("%s is not refused: %q", dst, got)
		}
	}
	// Over IPv6: AWS, Google Cloud, Scaleway.
	var want6 []string
	for _, dst := range []string{"fd00:ec2::254/128", "fd20:ce::254/128", "fd00:42::42/128"} {
		want6 = append(want6, "-d "+dst+" -p udp --dport 53 -j RETURN", "-d "+dst+" -p tcp --dport 53 -j RETURN", "-d "+dst+" -j REJECT")
	}
	if got := f.chains["ip6tables/"+Chain]; !slices.Equal(got, want6) {
		t.Errorf("the IPv6 chain: %q", got)
	}
}

// On Azure the name server of the machine is 168.63.129.16, and on Google
// Cloud it is 169.254.169.254. Both are addresses that these rules keep a
// sandbox from. A sandbox that was given one of them as its name server asks
// it directly, so the rules must let a name lookup through and nothing else.
// The addresses are named here one by one, because the lists above are read
// from the code they shape.
func TestTheNameServerOfACloudStillAnswersALookup(t *testing.T) {
	f := newFW("iptables")
	if err := Block(context.Background(), f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	rules := f.chains["iptables/"+Chain]
	for _, server := range []string{"168.63.129.16", "169.254.169.254"} {
		addr, err := netip.ParseAddr(server)
		if err != nil {
			t.Fatal(err)
		}
		// The rules a packet to that address meets, in the order it meets
		// them, each without its destination.
		var met []string
		for _, rule := range rules {
			w := strings.Fields(rule)
			if len(w) < 2 || w[0] != "-d" {
				t.Fatalf("a rule of the chain is not for a destination: %q", rule)
			}
			p, err := netip.ParsePrefix(w[1])
			if err != nil {
				t.Fatalf("the destination of %q is not an address range: %v", rule, err)
			}
			if p.Contains(addr) {
				met = append(met, strings.Join(w[2:], " "))
			}
		}
		want := []string{"-p udp --dport 53 -j RETURN", "-p tcp --dport 53 -j RETURN", "-j REJECT"}
		if !slices.Equal(met, want) {
			t.Errorf("a packet to %s meets %q, want %q", server, met, want)
		}
	}
}

// A network with IPv6 on a machine whose IPv6 firewall cannot be set is not
// reported as blocked because the IPv4 half went through.
func TestBlockWhereOnlyIPv4CanBeSet(t *testing.T) {
	f := newFW("iptables")
	err := Block(context.Background(), f.run, []string{"172.18.0.0/16", "fd12:3456::/64"})
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "ip6tables") {
		t.Fatalf("with no IPv6 chain to hook into: %v", err)
	}
	f = newFW("iptables", "ip6tables")
	f.fail["ip6tables-restore"] = "ip6tables-restore: line 2 failed"
	if err := Block(context.Background(), f.run, []string{"172.18.0.0/16", "fd12:3456::/64"}); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "writing the ip6tables rules failed") {
		t.Fatalf("with the IPv6 rules refused: %v", err)
	}
}

func TestBlockWhereRejectIsMissing(t *testing.T) {
	f := newFW("iptables")
	f.noReject = true
	if err := Block(context.Background(), f.run, []string{"172.18.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	if got := f.chains["iptables/"+Chain]; !slices.Contains(got, "-d 169.254.0.0/16 -j DROP") || slices.ContainsFunc(got, func(r string) bool { return strings.Contains(r, "REJECT") }) {
		t.Fatalf("the chain: %q", got)
	}
}

func TestBlockThatCannotBeDone(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		setup   func(*fw)
		subnets []string
		saying  string
	}{
		"no Docker chain": {func(f *fw) { delete(f.chains, "iptables/"+dockerUser) }, []string{"172.18.0.0/16"}, "has no DOCKER-USER chain"},
		"not allowed": {func(f *fw) {
			f.fail["-S"] = "iptables v1.8.10 (nf_tables): Could not fetch rule set generation id: Permission denied (you must be root)"
		}, []string{"172.18.0.0/16"}, "you must be root"},
		"the rules are refused":    {func(f *fw) { f.fail["iptables-restore"] = "iptables-restore: line 2 failed" }, []string{"172.18.0.0/16"}, "writing the iptables rules failed: iptables-restore: line 2 failed"},
		"the jump is refused":      {func(f *fw) { f.fail["-I"] = "iptables: Resource temporarily unavailable." }, []string{"172.18.0.0/16"}, "adding the iptables rule for 172.18.0.0/16 failed"},
		"a network with no subnet": {func(*fw) {}, nil, "has no subnet"},
	} {
		f := newFW("iptables")
		tc.setup(f)
		err := Block(ctx, f.run, tc.subnets)
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), tc.saying) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A subnet that is not one is a mistake of the caller's, not a missing
	// firewall.
	if err := Block(ctx, newFW("iptables").run, []string{"not-a-subnet"}); err == nil || errors.Is(err, ErrUnavailable) {
		t.Errorf("a bad subnet: %v", err)
	}
	// With the jump refused, the daemon is told; the traffic is not said
	// to be blocked.
	f := newFW("iptables")
	f.fail["-I"] = "no"
	if err := Block(ctx, f.run, []string{"172.18.0.0/16"}); err == nil || len(f.chains["iptables/"+dockerUser]) != 0 {
		t.Errorf("a refused jump: %v", err)
	}
}

func TestExecRunsACommandWithItsInput(t *testing.T) {
	out, err := Exec(context.Background(), "hello\n", "cat")
	if err != nil || out != "hello\n" {
		t.Fatalf("%q, %v", out, err)
	}
	if out, err := Exec(context.Background(), "", "sh", "-c", "echo why >&2; exit 3"); err == nil || out != "why\n" {
		t.Fatalf("a failing command: %q, %v", out, err)
	}
	if _, err := Exec(context.Background(), "", "boxfork-no-such-tool"); err == nil {
		t.Fatal("a tool that is not there ran")
	}
}

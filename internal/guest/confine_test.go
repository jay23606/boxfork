package guest

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func aSpec() ConfineSpec {
	return ConfineSpec{
		UID: 500001, GID: 500001, Dir: "/var/lib/boxfork/process/sandboxes/abc",
		Read: []string{"/"}, Write: []string{"/var/lib/boxfork/process/sandboxes/abc"},
		Devices: []string{"/dev/null"},
		Bind:    []PortRange{{Lo: 20000, Hi: 20031}},
		Env:     []string{"HOME=/var/lib/boxfork/process/sandboxes/abc"},
	}
}

func TestConfineSpecGoesThereAndBack(t *testing.T) {
	want := aSpec()
	got, err := readConfineSpec(bytes.NewReader(EncodeConfineSpec(want)))
	if err != nil {
		t.Fatal(err)
	}
	if got.UID != want.UID || got.Dir != want.Dir || !slices.Equal(got.Env, want.Env) || !slices.Equal(got.Bind, want.Bind) {
		t.Fatalf("the spec came back as %+v, want %+v", got, want)
	}
}

func TestReadConfineSpecRefusesRubbish(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte("not json !!"),
		append(EncodeConfineSpec(aSpec()), '~'),
		nil,
		bytes.Repeat([]byte(" "), maxConfineSpec+1),
	} {
		if _, err := readConfineSpec(bytes.NewReader(raw)); err == nil {
			t.Fatalf("%.40q was read as a confinement spec", raw)
		}
	}
}

// TestTheLaunchersCommandLineHoldsTheTargetAndNothingElse is what keeps one
// sandbox's environment from every other: the command line of a process is
// there for every user of the machine to read, and the launcher's runs as
// long as the launcher does.
func TestTheLaunchersCommandLineHoldsTheTargetAndNothingElse(t *testing.T) {
	argv := ConfineArgv(Path, []string{Path, "run"})
	if want := []string{Path, "confine", "--", Path, "run"}; !slices.Equal(argv, want) {
		t.Fatalf("the command line is %v, want %v: the launcher, the separator and the target, and nothing of the spec", argv, want)
	}
	target, err := splitConfine(argv[2:])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(target, []string{Path, "run"}) {
		t.Fatalf("the launcher reads %v as the program to run", target)
	}
}

func TestSplitConfineNeedsTheSeparator(t *testing.T) {
	// Without it a word a later change put before the target could be read
	// as the program to run.
	for _, args := range [][]string{
		{},
		{"--"},
		{"/bin/sh"},
		{"x", "--", "/bin/sh"},
	} {
		if _, err := splitConfine(args); err == nil {
			t.Fatalf("%v was read as a confinement", args)
		}
	}
}

func TestCheckConfineSpecRefusesWhatWouldNotConfine(t *testing.T) {
	cases := map[string]func(*ConfineSpec){
		"a sandbox as root":             func(s *ConfineSpec) { s.UID = 0 },
		"a sandbox in the root group":   func(s *ConfineSpec) { s.GID = 0 },
		"a user below zero":             func(s *ConfineSpec) { s.UID = -1 },
		"no folder":                     func(s *ConfineSpec) { s.Dir = "" },
		"a folder that is not a path":   func(s *ConfineSpec) { s.Dir = "sandboxes/abc" },
		"nothing to read":               func(s *ConfineSpec) { s.Read = nil },
		"a port below one":              func(s *ConfineSpec) { s.Bind = []PortRange{{Lo: 0, Hi: 10}} },
		"a port over the last one":      func(s *ConfineSpec) { s.Bind = []PortRange{{Lo: 1, Hi: 65536}} },
		"a range that is turned round":  func(s *ConfineSpec) { s.Connect = []PortRange{{Lo: 100, Hi: 10}} },
		"a free port without a network": func(s *ConfineSpec) { s.EphemeralBind = true },
	}
	for name, break_ := range cases {
		spec := aSpec()
		break_(&spec)
		if err := checkConfineSpec(spec); err == nil {
			t.Fatalf("a spec with %s was accepted", name)
		}
	}
	if err := checkConfineSpec(aSpec()); err != nil {
		t.Fatalf("a spec that confines was refused: %v", err)
	}
}

// TestAKernelWithoutPortRulesIsToldWhy is what keeps the daemon's report of
// the ports from being a "no" with no reason.
func TestAKernelWithoutPortRulesIsToldWhy(t *testing.T) {
	for abi := 1; abi <= 3; abi++ {
		if why := portsNeedABI(abi); !strings.Contains(why, "ABI 4") || !strings.Contains(why, strconv.Itoa(abi)) {
			t.Errorf("a kernel of Landlock ABI %d is told %q about its ports", abi, why)
		}
	}
	for _, abi := range []int{4, 5, 9} {
		if why := portsNeedABI(abi); why != "" {
			t.Errorf("a kernel of Landlock ABI %d, which has the rules for ports, is told %q", abi, why)
		}
	}
}

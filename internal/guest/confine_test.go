package guest

import (
	"bytes"
	"embed"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The two lists are held against each other by name, and a test binary is
// run where its sources are not, so they are built into it.
//
//go:embed confine_linux_amd64.go confine_linux_arm64.go
var callFiles embed.FS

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
		"a sandbox as root":            func(s *ConfineSpec) { s.UID = 0 },
		"a sandbox in the root group":  func(s *ConfineSpec) { s.GID = 0 },
		"a user below zero":            func(s *ConfineSpec) { s.UID = -1 },
		"no folder":                    func(s *ConfineSpec) { s.Dir = "" },
		"a folder that is not a path":  func(s *ConfineSpec) { s.Dir = "sandboxes/abc" },
		"nothing to read":              func(s *ConfineSpec) { s.Read = nil },
		"a port below one":             func(s *ConfineSpec) { s.Bind = []PortRange{{Lo: 0, Hi: 10}} },
		"a port over the last one":     func(s *ConfineSpec) { s.Bind = []PortRange{{Lo: 1, Hi: 65536}} },
		"a range that is turned round": func(s *ConfineSpec) { s.Connect = []PortRange{{Lo: 100, Hi: 10}} },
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

// TestRefusedCallsMatchAcrossInstructionSets holds the two lists of
// refused calls against each other, by name. A call named on one
// instruction set and forgotten on the other would be a filter that
// refuses less than it says, and the numbers are different there, so the
// compiler cannot catch it.
func TestRefusedCallsMatchAcrossInstructionSets(t *testing.T) {
	amd64, onlyAMD64 := readRefused(t, "confine_linux_amd64.go")
	arm64, onlyARM64 := readRefused(t, "confine_linux_arm64.go")
	if len(amd64) == 0 || len(arm64) == 0 {
		t.Fatal("one of the lists of refused calls is empty")
	}
	missing := func(from, in []string, only []string) []string {
		var out []string
		for _, name := range from {
			if !slices.Contains(in, name) && !slices.Contains(only, name) {
				out = append(out, name)
			}
		}
		return out
	}
	if gone := missing(amd64, arm64, onlyAMD64); len(gone) > 0 {
		t.Errorf("the arm64 filter does not refuse %v, which the amd64 one does", gone)
	}
	if gone := missing(arm64, amd64, onlyARM64); len(gone) > 0 {
		t.Errorf("the amd64 filter does not refuse %v, which the arm64 one does", gone)
	}
	for _, list := range [][]string{amd64, arm64} {
		seen := map[string]bool{}
		for _, name := range list {
			if seen[name] {
				t.Errorf("%s is refused twice", name)
			}
			seen[name] = true
		}
	}
}

var (
	callLine = regexp.MustCompile(`\{"([a-z0-9_]+)",`)
	onlyLine = regexp.MustCompile(`onlyHere = \[\]string\{([^}]*)\}`)
)

// readRefused reads the names of the calls one of the lists refuses, and
// the names it says the other instruction set does not have.
func readRefused(t *testing.T, file string) (names, only []string) {
	t.Helper()
	data, err := callFiles.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// The list of names the other instruction set does not have is taken
	// out first: those names are written the same way and are not refusals
	// of their own.
	text := onlyLine.ReplaceAllString(string(data), "")
	for _, m := range callLine.FindAllStringSubmatch(text, -1) {
		names = append(names, m[1])
	}
	if m := onlyLine.FindStringSubmatch(string(data)); m != nil {
		for _, name := range strings.Split(m[1], ",") {
			if name = strings.Trim(strings.TrimSpace(name), `"`); name != "" {
				only = append(only, name)
			}
		}
	}
	return names, only
}

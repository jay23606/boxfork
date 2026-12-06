package v1alpha1

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The CRD the chart installs is what controller-gen makes of the types here
// today: a field added to a type and not to the chart fails this test.
// Rerun `go generate ./api/...` in the operator module to fix it.
func TestCRDMatchesTypes(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	// controller-gen prints the CRDs one after the other, by name.
	var want []byte
	for _, name := range []string{"sandboxes", "sandboxsnapshots"} {
		crd, err := os.ReadFile(filepath.Join(root, "chart", "crds", "boxfork.dev_"+name+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, crd...)
	}
	for _, gen := range []struct{ name, file string }{
		{"crd", ""},
		{"object", "zz_generated.deepcopy.go"},
	} {
		cmd := exec.Command("go", "tool", "controller-gen", gen.name, "paths=./api/...", "output:stdout")
		cmd.Dir = root
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		got, err := cmd.Output()
		if err != nil {
			t.Fatalf("controller-gen %s: %v\n%s", gen.name, err, stderr.String())
		}
		have := want
		if gen.file != "" {
			if have, err = os.ReadFile(gen.file); err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got, have) {
			t.Errorf("the committed output of controller-gen %s is out of date: run `go generate ./api/...` in the operator module", gen.name)
		}
	}
}

func TestPhaseMovesOnlyForward(t *testing.T) {
	all := []Phase{"", PhasePending, PhaseRunning, PhaseSucceeded, PhaseFailed}
	allowed := map[[2]Phase]bool{}
	for from, tos := range moves {
		for _, to := range tos {
			allowed[[2]Phase{from, to}] = true
		}
	}
	for _, from := range all {
		for _, seen := range all[1:] {
			got := from.Next(seen)
			switch {
			case seen == from:
				if got != from {
					t.Errorf("%q seen again moved to %q", from, got)
				}
			case allowed[[2]Phase{from, seen}]:
				if got != seen {
					t.Errorf("%q -> %q is allowed, got %q", from, seen, got)
				}
			default:
				if got != from {
					t.Errorf("%q -> %q is not allowed, but moved to %q", from, seen, got)
				}
			}
		}
	}
	// The ends are ends, and what ran never waits again.
	for _, c := range []struct{ from, seen, want Phase }{
		{PhaseFailed, PhaseRunning, PhaseFailed},
		{PhaseSucceeded, PhasePending, PhaseSucceeded},
		{PhaseRunning, PhasePending, PhaseRunning},
		{PhasePending, PhaseRunning, PhaseRunning},
		{PhaseRunning, PhaseFailed, PhaseFailed},
		{"", PhasePending, PhasePending},
	} {
		if got := c.from.Next(c.seen); got != c.want {
			t.Errorf("%q seeing %q: got %q, want %q", c.from, c.seen, got, c.want)
		}
	}
	if !PhaseFailed.Terminal() || !PhaseSucceeded.Terminal() || PhaseRunning.Terminal() || PhasePending.Terminal() {
		t.Error("Terminal is wrong")
	}
}

func TestSnapshotPhaseEndsAreEnds(t *testing.T) {
	for _, c := range []struct{ from, want, got SnapshotPhase }{
		{"", SnapshotPending, SnapshotPending},
		{"", SnapshotReady, SnapshotReady},
		{"", SnapshotFailed, SnapshotFailed},
		{SnapshotPending, SnapshotReady, SnapshotReady},
		{SnapshotPending, SnapshotFailed, SnapshotFailed},
		{SnapshotPending, "", SnapshotPending},
		// A snapshot that is ready is not taken again, nor made to fail; one
		// that failed is not tried again.
		{SnapshotReady, SnapshotPending, SnapshotReady},
		{SnapshotReady, SnapshotFailed, SnapshotReady},
		{SnapshotFailed, SnapshotPending, SnapshotFailed},
		{SnapshotFailed, SnapshotReady, SnapshotFailed},
	} {
		if got := c.from.Next(c.want); got != c.got {
			t.Errorf("%q asked for %q: got %q, want %q", c.from, c.want, got, c.got)
		}
	}
	if !SnapshotReady.Done() || !SnapshotFailed.Done() || SnapshotPending.Done() || SnapshotPhase("").Done() {
		t.Error("Done is wrong")
	}
}

func TestRuntimeClassAndNetworkDefaults(t *testing.T) {
	var s Sandbox
	if rc := s.RuntimeClass(); rc == nil || *rc != DefaultRuntimeClass {
		t.Errorf("no runtime class named: got %v, want gvisor", rc)
	}
	empty := ""
	s.Spec.RuntimeClassName = &empty
	if rc := s.RuntimeClass(); rc != nil {
		t.Errorf("an empty runtime class is the node's default, got %q", *rc)
	}
	other := "kata"
	s.Spec.RuntimeClassName = &other
	if rc := s.RuntimeClass(); rc == nil || *rc != "kata" {
		t.Errorf("got %v, want kata", rc)
	}
	if s.NetworkMode() != NetworkDefault {
		t.Errorf("network left out: got %q", s.NetworkMode())
	}
	s.Spec.Network = NetworkNone
	if s.NetworkMode() != NetworkNone {
		t.Errorf("got %q", s.NetworkMode())
	}
}

func TestEachMoveGivesThePodANewName(t *testing.T) {
	var sb Sandbox
	sb.Name = "box"
	if got := sb.Pod(); got != "box" {
		t.Errorf("before a move: pod %q, want the Sandbox's name", got)
	}
	seen := map[string]bool{"box": true}
	for moves := int32(1); moves <= 3; moves++ {
		sb.Status.Moves = moves
		got := sb.Pod()
		if seen[got] {
			t.Errorf("after %d moves: pod %q, a name an earlier pod had", moves, got)
		}
		seen[got] = true
	}
	if got := PodName("box", 2); got != "box-m2" {
		t.Errorf("PodName(box, 2) = %q", got)
	}
}

func TestOnlyAMoveUnderWayIsMoving(t *testing.T) {
	var sb Sandbox
	if sb.Moving() {
		t.Error("no move: moving")
	}
	for step, want := range map[MoveStep]bool{MoveSaving: true, MoveStarting: true, MoveFailed: false} {
		sb.Status.Move = &SandboxMove{Step: step}
		if sb.Moving() != want {
			t.Errorf("step %s: moving %v, want %v", step, sb.Moving(), want)
		}
	}
}

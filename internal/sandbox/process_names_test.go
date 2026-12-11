package sandbox

import (
	"strings"
	"testing"

	"boxfork/internal/engine/process"
)

// TestTheProcessEngineKnowsTheNameOfASnapshot holds the name the daemon
// gives a snapshot against the one the engine of the process isolation
// mode reads. The engine tells a snapshot whose files are gone from an
// image it cannot take by that name, and the daemon drops the first and
// keeps the second.
func TestTheProcessEngineKnowsTheNameOfASnapshot(t *testing.T) {
	if ref := snapshotRef("snap_abc"); !strings.HasPrefix(ref, process.SnapshotPrefix) {
		t.Fatalf("the daemon names a snapshot %q, and the engine of the process isolation mode looks for %q", ref, process.SnapshotPrefix)
	}
}

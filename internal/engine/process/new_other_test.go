//go:build !(linux && (amd64 || arm64))

package process

import (
	"errors"
	"testing"
)

// TestTheModeIsRefusedWhereItCannotRun is the answer on a machine that is
// not Linux on amd64 or arm64: no engine, and the reason in the words the
// daemon shows whoever started it.
func TestTheModeIsRefusedWhereItCannotRun(t *testing.T) {
	e, err := New(Config{Root: t.TempDir()})
	if e != nil || !errors.Is(err, ErrNeedsLinux) {
		t.Fatalf("the mode answered %v and %v here, want no engine and %v", e, err, ErrNeedsLinux)
	}
}

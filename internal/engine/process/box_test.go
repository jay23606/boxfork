package process

import (
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSaveAndLoadFindASandboxAgain(t *testing.T) {
	// What a restart of the daemon rests on: the folder, the user and the
	// first process are read back from disk.
	r := root(t.TempDir())
	if err := r.dirs(); err != nil {
		t.Fatal(err)
	}
	want := &Box{ID: "b1", Name: "boxfork-sbx_1", Dir: "/x/b1", UID: 500001, GID: 500001, User: "boxfork500001", PortLo: 20000, PortHi: 20031, PID: 42, Started: 99887766}
	if err := r.save(want); err != nil {
		t.Fatal(err)
	}
	if err := r.save(&Box{ID: "b0", Name: "boxfork-sbx_0", UID: 500002, PID: 7}); err != nil {
		t.Fatal(err)
	}
	got, err := r.load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d sandboxes came back, want 2", len(got))
	}
	// By identifier, so that two daemons read the same order.
	if got[0].ID != "b0" || got[1].ID != "b1" {
		t.Fatalf("the sandboxes came back as %s, %s", got[0].ID, got[1].ID)
	}
	if !reflect.DeepEqual(got[1], want) {
		t.Fatalf("the record came back as %+v, want %+v", got[1], want)
	}
}

func TestLoadRefusesARecordItCannotRead(t *testing.T) {
	// A record that is there and unreadable must not be read as a sandbox
	// that was never made: its user may still have processes running, and
	// giving that user away again would hand them the next sandbox.
	r := root(t.TempDir())
	if err := r.dirs(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.boxPath("broken"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.load(); err == nil {
		t.Fatal("a record that cannot be read was passed over")
	} else if !strings.Contains(err.Error(), "broken") {
		t.Fatalf("the error does not name the sandbox: %v", err)
	}
}

func TestLoadRefusesARecordThatNamesNoSandbox(t *testing.T) {
	r := root(t.TempDir())
	if err := r.dirs(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.boxPath("empty"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.load(); err == nil {
		t.Fatal("a record naming no sandbox was accepted")
	}
}

func TestForgetTwice(t *testing.T) {
	r := root(t.TempDir())
	if err := r.dirs(); err != nil {
		t.Fatal(err)
	}
	if err := r.save(&Box{ID: "b1"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := r.forget("b1"); err != nil {
			t.Fatalf("forgetting the sandbox the %d. time: %v", i+1, err)
		}
	}
	got, err := r.load()
	if err != nil || len(got) != 0 {
		t.Fatalf("%d sandboxes are left, %v", len(got), err)
	}
}

func TestSaveLeavesNoHalfWrittenRecord(t *testing.T) {
	// It is written to a new file and moved into place, so the directory
	// never holds a record that was being written.
	r := root(t.TempDir())
	if err := r.dirs(); err != nil {
		t.Fatal(err)
	}
	if err := r.save(&Box{ID: "b1", UID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := r.save(&Box{ID: "b1", UID: 2}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(string(r), boxesDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("the directory holds %d files, want the one record", len(entries))
	}
	got, err := r.load()
	if err != nil {
		t.Fatal(err)
	}
	if got[0].UID != 2 {
		t.Fatalf("the record says user %d, want the one that was written last", got[0].UID)
	}
}

// TestAVolumeKeepsItsStickyBit is the one thing that holds two sandboxes
// which both write in one volume: without the sticky bit either of them
// deletes and replaces the files of the other. Go drops the bit when it is
// written as a raw 0o1000, which is what this holds.
func TestAVolumeKeepsItsStickyBit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a-volume")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := sticky(dir); err != nil {
		t.Fatalf("making the folder of a volume open to every sandbox: %v", err)
	}
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeSticky == 0 {
		t.Errorf("the folder of a volume is mode %v and has no sticky bit, so one sandbox can delete what another wrote", st.Mode())
	}
	if st.Mode().Perm() != 0o777 {
		t.Errorf("the folder of a volume is mode %v, want 0777: every sandbox that mounts it writes there as its own user", st.Mode())
	}
}

// TestStickyRefusesAFolderItCannotRead is the other half: the mode is read
// back from the kernel, so a folder that did not take the bit is a refusal
// and not a volume two sandboxes write in.
func TestStickyRefusesAFolderItCannotRead(t *testing.T) {
	if err := sticky(filepath.Join(t.TempDir(), "no-such-folder")); err == nil {
		t.Fatal("a folder that is not there was made open to every sandbox")
	}
}

func TestSafeNameMakesOnePathElement(t *testing.T) {
	for _, ref := range []string{"boxfork-snapshot:abc123", "process:local", "a/b:c", "../escape"} {
		got := safeName(ref)
		if strings.ContainsAny(got, "/:.") && !strings.Contains(ref, ".") {
			t.Fatalf("%q came out as %q, which is not one path element", ref, got)
		}
		if strings.Contains(got, "/") {
			t.Fatalf("%q came out as %q, which holds a path separator", ref, got)
		}
	}
	if safeName("a:b") == safeName("a_b") {
		t.Fatal("two references came out as one name")
	}
}

func TestImagePathStaysUnderTheRoot(t *testing.T) {
	r := root("/var/lib/boxfork/process")
	for _, ref := range []string{"../../etc", "a/../../b", "boxfork-snapshot:x"} {
		got := r.imagePath(ref)
		if !strings.HasPrefix(got, "/var/lib/boxfork/process/"+imagesDir+"/") {
			t.Fatalf("%q leads to %q, which is outside the engine's folder", ref, got)
		}
	}
}

// TestAHalfMadeSnapshotIsDeletedAtTheStart is what a daemon killed in the
// middle of a snapshot leaves: a copy of part of a folder beside the
// snapshots. The next start deletes it and nothing else.
func TestAHalfMadeSnapshotIsDeletedAtTheStart(t *testing.T) {
	r := root(t.TempDir())
	if err := r.dirs(); err != nil {
		t.Fatal(err)
	}
	half := r.imagePath("boxfork-snapshot:half") + partialSuffix
	whole := r.imagePath("boxfork-snapshot:whole")
	for _, d := range []string{half, whole} {
		if err := os.MkdirAll(filepath.Join(d, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(safeName("boxfork-snapshot:a,partial"), partialSuffix) {
		t.Fatal("a snapshot's own name can end like a half-made one")
	}
	if err := r.sweepPartial(slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(half); !os.IsNotExist(err) {
		t.Errorf("the half-made snapshot is still there: %v", err)
	}
	if _, err := os.Stat(whole); err != nil {
		t.Errorf("a whole snapshot was deleted with it: %v", err)
	}
}

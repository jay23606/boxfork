package guest

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// volumes stands in for a sandbox's volumes and who its commands run as.
type volumes struct {
	who    owner
	whoErr error
	dirs   map[string]*volume
	given  []string
}

type volume struct {
	has   owner
	empty bool
	err   error // looking at it fails
	stuck error // handing it over fails
}

func (v *volumes) user() (owner, error) { return v.who, v.whoErr }
func (v *volumes) dir(path string) (owner, bool, error) {
	d, ok := v.dirs[path]
	if !ok {
		return owner{}, false, os.ErrNotExist
	}
	return d.has, d.empty, d.err
}
func (v *volumes) give(path string, to owner) error {
	if err := v.dirs[path].stuck; err != nil {
		return err
	}
	v.given = append(v.given, path)
	v.dirs[path].has = to
	return nil
}

func TestANewVolumeIsGivenToTheSandboxsUser(t *testing.T) {
	root, user := owner{0, 0}, owner{1000, 1000}
	v := &volumes{who: user, dirs: map[string]*volume{
		"/new":       {has: root, empty: true},
		"/used":      {has: root, empty: false},             // somebody's files: theirs to arrange
		"/anothers":  {has: owner{2000, 2000}, empty: true}, // given to another user before
		"/group":     {has: owner{0, 50}, empty: true},      // arranged by hand: root's, for a group
		"/new-again": {has: root, empty: true},
		"/hers":      {has: owner{2000, 0}, empty: true}, // another user's, in root's group
	}}
	if got := giveVolumes(v, []string{"/new", "/used", "/anothers", "/group", "/hers", "/new-again"}); got != OwnDone+" 2" {
		t.Fatalf("answer: %q", got)
	}
	if !slices.Equal(v.given, []string{"/new", "/new-again"}) || v.dirs["/new"].has != user {
		t.Fatalf("given: %q, /new is %+v's", v.given, v.dirs["/new"].has)
	}
	// A second time there is nothing left to give.
	if got := giveVolumes(v, []string{"/new", "/new-again"}); got != OwnDone+" 0" || len(v.given) != 2 {
		t.Fatalf("a second time: %q, given %q", got, v.given)
	}
}

func TestASandboxThatRunsAsRootKeepsItsVolumes(t *testing.T) {
	v := &volumes{who: owner{0, 0}, dirs: map[string]*volume{"/new": {empty: true}}}
	if got := giveVolumes(v, []string{"/new"}); got != OwnKept || len(v.given) != 0 {
		t.Fatalf("%q, given %q", got, v.given)
	}
	// Root with another group is root all the same.
	v.who = owner{0, 1000}
	if got := giveVolumes(v, []string{"/new"}); got != OwnKept || len(v.given) != 0 {
		t.Fatalf("%q, given %q", got, v.given)
	}
}

func TestVolumesThatCannotBeGiven(t *testing.T) {
	// Who the sandbox runs as cannot be told: nothing is touched.
	v := &volumes{whoErr: errors.New("no /proc"), dirs: map[string]*volume{"/new": {empty: true}}}
	if got := giveVolumes(v, []string{"/new"}); got != OwnErr+" no /proc" || len(v.given) != 0 {
		t.Fatalf("%q, given %q", got, v.given)
	}
	// One that fails does not keep the others from being given, and the
	// answer names it, on one line.
	v = &volumes{who: owner{1000, 1000}, dirs: map[string]*volume{
		"/gone":  {err: errors.New("no such\nfile")},
		"/stuck": {empty: true, stuck: errors.New("operation not permitted")},
		"/new":   {empty: true},
	}}
	got := giveVolumes(v, []string{"/gone", "/missing", "/stuck", "/new"})
	if !strings.HasPrefix(got, OwnErr+" ") || strings.Contains(got, "\n") || !strings.Contains(got, "/gone: no such file") || !strings.Contains(got, "/missing: ") || !strings.Contains(got, "/stuck: operation not permitted") {
		t.Fatalf("answer: %q", got)
	}
	if !slices.Equal(v.given, []string{"/new"}) {
		t.Fatalf("given: %q", v.given)
	}
}

// What the real system is asked: a directory is looked at as itself, not
// through a link, and "empty" means holding nothing at all.
func TestLookingAtAVolume(t *testing.T) {
	tmp := t.TempDir()
	empty, full := filepath.Join(tmp, "empty"), filepath.Join(tmp, "full")
	for _, d := range []string{empty, full} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(full, ".hidden"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link, file := filepath.Join(tmp, "link"), filepath.Join(tmp, "file")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	me := owner{uint32(os.Getuid()), uint32(os.Getgid())}
	sys := procSys{}
	if o, isEmpty, err := sys.dir(empty); err != nil || !isEmpty || o.uid != me.uid {
		t.Fatalf("an empty directory: %+v, empty %v, %v", o, isEmpty, err)
	}
	if _, isEmpty, err := sys.dir(full); err != nil || isEmpty {
		t.Fatalf("a directory with a hidden file: empty %v, %v", isEmpty, err)
	}
	for _, p := range []string{link, file, filepath.Join(tmp, "nosuch")} {
		if _, _, err := sys.dir(p); err == nil {
			t.Errorf("%s was taken for a directory", p)
		}
	}
	// Giving a directory to who has it already is allowed to anyone, and
	// goes through the real call.
	if err := sys.give(empty, me); err != nil {
		t.Fatalf("give: %v", err)
	}
}

func TestOwnCommand(t *testing.T) {
	var out, errOut bytes.Buffer
	// On the machine the tests run on there may be no /proc; either way
	// the helper answers with one line and changes nothing: no path is
	// given.
	if code := Main([]string{"own"}, nil, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	line := strings.TrimSuffix(out.String(), "\n")
	word, _, _ := strings.Cut(line, " ")
	if strings.Contains(line, "\n") || (word != OwnDone && word != OwnKept && word != OwnErr) {
		t.Fatalf("answer: %q", out.String())
	}
}

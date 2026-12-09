package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
)

// local is the test daemon with a client of its own, for the parts of a run
// that a test drives call by call: the copy of a directory into a sandbox
// and the copy of the work back.
//
// A sandbox of the test daemon has the paths of this machine, so the tests
// below copy into a directory of their own and not into /work. The run of
// the whole command keeps /work, and TestRunCopiesTheProjectToWork reads
// the requests to prove it.
func local(t *testing.T) (*client.Client, *apitest.Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	d, err := apitest.New(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(d.Server.Handler())
	t.Cleanup(ts.Close)
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	return c, d, dir
}

// project writes a small project of its own and gives its directory.
func project(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, body string, mode os.FileMode) {
		t.Helper()
		at := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("main.py", "print('hello')\n", 0o644)
	write("run.sh", "#!/bin/sh\necho hi\n", 0o755)
	write("pkg/lib.py", "X = 1\n", 0o644)
	write(".hidden", "kept\n", 0o644)
	return dir
}

// A project arrives in the sandbox with its own shape: each file in its own
// directory below the destination, with its own permission bits.
func TestCopyInCarriesEachFileWithItsPlaceAndItsMode(t *testing.T) {
	c, _, dir := local(t)
	from := project(t)
	sb, err := c.Create(context.Background(), client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dir, "work")
	tr, err := walkTree(from, maxCopyFiles, maxCopyBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.files) != 4 {
		t.Fatalf("the walk found %d files: %+v", len(tr.files), tr.files)
	}
	if err := copyIn(context.Background(), c, sb.ID, to, tr); err != nil {
		t.Fatalf("copying the project in: %v", err)
	}
	for _, want := range []struct {
		rel, body string
		mode      os.FileMode
	}{
		{"main.py", "print('hello')\n", 0o644},
		{"run.sh", "#!/bin/sh\necho hi\n", 0o755},
		{"pkg/lib.py", "X = 1\n", 0o644},
		{".hidden", "kept\n", 0o644},
	} {
		at := filepath.Join(to, want.rel)
		got, err := os.ReadFile(at)
		if err != nil {
			t.Errorf("%s did not arrive: %v", want.rel, err)
			continue
		}
		if string(got) != want.body {
			t.Errorf("%s holds %q, want %q", want.rel, got, want.body)
		}
		st, err := os.Stat(at)
		if err != nil || st.Mode().Perm() != want.mode {
			t.Errorf("%s has the mode %v (%v), want %v", want.rel, st.Mode().Perm(), err, want.mode)
		}
	}
}

// A symlink is not followed and not copied, whether it points inside the
// project or outside it. A link to a file outside is how a file that the
// person did not mean to send gets into a sandbox, so the rule is one rule
// for both: the link stays behind and the count says how many there were.
func TestCopyInLeavesEveryLinkBehind(t *testing.T) {
	c, _, dir := local(t)
	from := project(t)
	outside := filepath.Join(dir, "outside")
	if err := os.WriteFile(outside, []byte("marked-outside-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(from, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("main.py", filepath.Join(from, "inside-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(from, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	tr, err := walkTree(from, maxCopyFiles, maxCopyBytes)
	if err != nil {
		t.Fatal(err)
	}
	if tr.skipped != 3 {
		t.Errorf("the walk left %d entries, want the 3 links", tr.skipped)
	}
	if len(tr.files) != 4 {
		t.Fatalf("the walk found %d files, want the 4 of the project: %+v", len(tr.files), tr.files)
	}
	sb, err := c.Create(context.Background(), client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dir, "work")
	if err := copyIn(context.Background(), c, sb.ID, to, tr); err != nil {
		t.Fatalf("copying the project in: %v", err)
	}
	for _, rel := range []string{"escape", "inside-link", "escape-dir"} {
		if _, err := os.Lstat(filepath.Join(to, rel)); err == nil {
			t.Errorf("%s reached the sandbox", rel)
		}
	}
	// And nothing of the file outside the project is in the sandbox.
	var found []string
	filepath.Walk(to, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			body, _ := os.ReadFile(path)
			if strings.Contains(string(body), "marked-outside-secret") {
				found = append(found, path)
			}
		}
		return nil
	})
	if len(found) > 0 {
		t.Errorf("the file outside the project arrived as %v", found)
	}
}

// A directory of very many files, or of very many bytes, is refused before
// the first file goes, and the message says what to do.
func TestWalkTreeRefusesADirectoryThatIsTooLarge(t *testing.T) {
	t.Run("too many files", func(t *testing.T) {
		dir := project(t)
		_, err := walkTree(dir, 3, maxCopyBytes)
		if err == nil {
			t.Fatal("a directory of more files than the bound was accepted")
		}
		if !strings.Contains(err.Error(), "more than 3 files") {
			t.Errorf("the message does not give the bound: %v", err)
		}
	})
	t.Run("too many bytes", func(t *testing.T) {
		dir := project(t)
		if err := os.WriteFile(filepath.Join(dir, "model.bin"), make([]byte, 3<<20), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := walkTree(dir, maxCopyFiles, 2<<20)
		if err == nil {
			t.Fatal("a directory of more bytes than the bound was accepted")
		}
		if !strings.Contains(err.Error(), "2 MiB") {
			t.Errorf("the message does not give the size: %v", err)
		}
	})
	t.Run("the bounds of a run", func(t *testing.T) {
		// The directory of this test is far below both bounds, so a run of
		// it copies the project and does not refuse it.
		if _, err := walkTree(project(t), maxCopyFiles, maxCopyBytes); err != nil {
			t.Errorf("a small project was refused: %v", err)
		}
	})
	t.Run("a run names the flags that make the copy smaller", func(t *testing.T) {
		// One file of a size above the bound, and no byte of it on the
		// disk: the walk reads the size and refuses before anything starts.
		dir := project(t)
		f, err := os.Create(filepath.Join(dir, "model.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(maxCopyBytes + 1); err != nil {
			t.Fatal(err)
		}
		f.Close()
		c, s := newStub(t, nil)
		o := c.run("run", "--dir", dir, "--image", "python:3.12", "--", "the-program")
		if o.status != 1 {
			t.Fatalf("a project above the bound of bytes: %+v", o)
		}
		for _, want := range []string{"1024 MiB", "--dir", "--no-copy"} {
			if !strings.Contains(o.stderr, want) {
				t.Errorf("the refusal of the run does not say %q: %q", want, o.stderr)
			}
		}
		if len(s.ids()) != 0 {
			t.Errorf("it made a sandbox before it refused: %v", s.ids())
		}
	})
}

// The work of the sandbox comes back with its shape, and a path of the
// sandbox that is not a file is left.
func TestCopyBackBringsTheWorkOut(t *testing.T) {
	c, _, dir := local(t)
	sb, err := c.Create(context.Background(), client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "in-the-sandbox")
	if err := os.MkdirAll(filepath.Join(work, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "result.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "pkg", "new.py"), []byte("Y = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("result.json", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	sum, err := copyOut(context.Background(), c, sb.ID, work, out, copyBounds())
	if err != nil {
		t.Fatalf("copying the work back: %v", err)
	}
	if sum.files != 2 || sum.skipped != 1 {
		t.Errorf("copied %d files and left %d, want 2 and 1", sum.files, sum.skipped)
	}
	if got, err := os.ReadFile(filepath.Join(out, "result.json")); err != nil || string(got) != `{"ok":true}` {
		t.Errorf("result.json came back as %q (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "pkg", "new.py")); err != nil || string(got) != "Y = 2\n" {
		t.Errorf("pkg/new.py came back as %q (%v)", got, err)
	}
	if _, err := os.Lstat(filepath.Join(out, "link")); err == nil {
		t.Error("a link of the sandbox came back")
	}
}

// The whole command copies this directory to /work and starts the program
// there. The requests say so: each file goes to a path below /work, and
// the session asks for /work.
func TestRunCopiesTheProjectToWork(t *testing.T) {
	c, s := newStub(t, nil)
	from := project(t)
	o := c.run("run", "--dir", from, "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	var body struct {
		Cwd  string   `json:"cwd"`
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal([]byte(s.body("/shell")), &body); err != nil {
		t.Fatal(err)
	}
	cwd := body.Cwd
	if !reflect.DeepEqual(body.Argv, []string{"the-program"}) {
		t.Errorf("the session starts %v, want the program on the line", body.Argv)
	}
	paths := s.paths()
	sort.Strings(paths)
	want := []string{"/work/.hidden", "/work/main.py", "/work/pkg/lib.py", "/work/run.sh"}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("the files went to %v, want %v", paths, want)
	}
	if cwd != "/work" {
		t.Errorf("the program starts in %q, want /work", cwd)
	}
	if !strings.Contains(o.stderr, "4 files") {
		t.Errorf("the person is not told what is copied: %q", o.stderr)
	}
}

// --no-copy copies nothing, and the program then starts where its image
// starts it.
func TestRunWithNoCopySendsNoFile(t *testing.T) {
	c, s := newStub(t, nil)
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	for _, r := range s.all() {
		if r.method == "PUT" {
			t.Errorf("--no-copy sent a file: %s %s?%s", r.method, r.path, r.query)
		}
		if strings.HasSuffix(r.path, "/shell") && strings.Contains(r.body, "cwd") {
			t.Errorf("--no-copy asked for a directory: %s", r.body)
		}
	}
}

// A project that the person reaches through a symlink is the directory that
// the link points at. "cd ~/code/current && boxfork run claude" is that
// case, because the shell keeps the name of the link in $PWD and os.Getwd
// gives it back, and so is --dir with a link. A link inside the project is
// still left behind: that rule is a rule of the files of the project, and
// this one is the project itself.
func TestAProjectBehindALinkIsTheDirectoryItPointsAt(t *testing.T) {
	real := project(t)
	link := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	// On this machine the temporary directory itself can be behind a link
	// (/var is /private/var on macOS), so the name to compare with is the
	// resolved name of the real project.
	if resolved, err := filepath.EvalSymlinks(real); err == nil {
		real = resolved
	} else {
		t.Fatal(err)
	}
	// The name is resolved one time, where the directory to copy is chosen,
	// and the walk then has the directory itself.
	at, err := resolvedDir(link)
	if err != nil {
		t.Fatalf("the project behind a link: %v", err)
	}
	if at != real {
		t.Fatalf("--dir %s is %s, want %s", link, at, real)
	}
	tr, err := walkTree(at, maxCopyFiles, maxCopyBytes)
	if err != nil {
		t.Fatalf("the walk of a project behind a link: %v", err)
	}
	if len(tr.files) != 4 {
		t.Fatalf("the walk found %d files, want the 4 of the project: %+v", len(tr.files), tr.files)
	}
	c, s := newStub(t, nil)
	o := c.run("run", "--dir", link, "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	paths := s.paths()
	sort.Strings(paths)
	want := []string{"/work/.hidden", "/work/main.py", "/work/pkg/lib.py", "/work/run.sh"}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("the files went to %v, want %v", paths, want)
	}
	if !strings.Contains(o.stderr, "4 files") {
		t.Errorf("the run of a project of 4 files said: %q", o.stderr)
	}

	// The same through the working directory of the person: a run with no
	// --dir copies the directory that the person is in, which is the
	// directory the link points at. The run must copy, so that projectDir
	// runs inside it.
	c2, s2 := newStub(t, nil)
	cmd := exec.Command(os.Args[0], "run", "--image", "python:3.12", "--", "the-program")
	cmd.Env = append(append([]string{}, c2.env...), "PWD="+link)
	cmd.Dir = link
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the run in the directory behind the link: %v\n%s", err, out)
	}
	paths = s2.paths()
	sort.Strings(paths)
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("the files of the working directory behind the link went to %v, want %v", paths, want)
	}
	here, err := atDir(link, func() (string, error) { return projectDir() })
	if err != nil {
		t.Fatal(err)
	}
	if here != real {
		t.Errorf("the project of the working directory %s is %s, want %s", link, here, real)
	}
}

// atDir runs a function with the working directory of this process set to
// dir, as a person who changed into that directory has it.
func atDir(dir string, f func() (string, error)) (string, error) {
	was, err := os.Getwd()
	if err != nil {
		return "", err
	}
	defer os.Chdir(was)
	if err := os.Chdir(dir); err != nil {
		return "", err
	}
	os.Setenv("PWD", dir)
	defer os.Unsetenv("PWD")
	return f()
}

// A project with no file to copy still gets its /work: the copy is one
// request for each file, so nothing else would make the directory, and the
// session asks to start in it.
func TestAnEmptyProjectStillMakesWork(t *testing.T) {
	c, s := newStub(t, nil)
	o := c.run("run", "--dir", t.TempDir(), "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	made := false
	for _, r := range s.all() {
		if r.method == "POST" && strings.HasSuffix(r.path, "/files/mkdir") && strings.Contains(r.body, `"/work"`) {
			made = true
		}
	}
	if !made {
		t.Errorf("no request made /work: %v", s.all())
	}
	if !strings.Contains(s.body("/shell"), `"cwd":"/work"`) {
		t.Errorf("the session does not start in /work: %s", s.body("/shell"))
	}
	if !strings.Contains(o.stderr, "0 files") {
		t.Errorf("the person is not told that nothing was copied: %q", o.stderr)
	}
}

// The line of the copy says how many files and how many bytes went in, and
// how many entries went nowhere.
func TestTheCopyInSaysWhatWentInAndWhatWasLeft(t *testing.T) {
	from := project(t)
	if err := os.Symlink("main.py", filepath.Join(from, "inside-link")); err != nil {
		t.Fatal(err)
	}
	c, _ := newStub(t, nil)
	o := c.run("run", "--dir", from, "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	line := firstLineWith(o.stderr, "copying")
	for _, want := range []string{"4 files", "KiB", "1 entries", "not copied"} {
		if !strings.Contains(line, want) {
			t.Errorf("the line of the copy %q does not say %q", line, want)
		}
	}
}

// firstLineWith is the first line of some output that holds part.
func firstLineWith(text, part string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, part) {
			return line
		}
	}
	return ""
}

// --dir names another directory, and a path that is not a directory is
// refused before anything starts.
func TestRunRefusesADirThatIsNotADirectory(t *testing.T) {
	c := newCLI(t)
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := c.run("run", "--dir", file, "--image", "python:3.12", "--", "the-program")
	if o.status != 1 || !strings.Contains(o.stderr, "not a directory") {
		t.Fatalf("--dir with a file: %+v", o)
	}
	o = c.run("run", "--dir", filepath.Join(t.TempDir(), "nope"), "--image", "python:3.12", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("--dir with a path that is not there: %+v", o)
	}
	if list := c.d.Manager.List(); len(list) != 0 {
		t.Errorf("a wrong --dir left a sandbox: %+v", list)
	}
}

// The walk of the project and the copy of its files are far apart: on a
// first run the create, the setup and the snapshot are between them, which
// is minutes. A path that the walk found as a regular file, and that is a
// link by the time the copy opens it, is not followed. The seam is the two
// calls below, so this test needs no timing of its own.
func TestCopyInFollowsNoLink(t *testing.T) {
	const marked = "-----BEGIN OPENSSH PRIVATE KEY----- marked-secret-of-the-person\n"

	// swap is what another program of the person does to the project while
	// the setup runs: it puts something else in the place of a file.
	for _, tc := range []struct {
		what string
		swap func(t *testing.T, dir, outsideDir string)
	}{{
		what: "a link to a file outside the project",
		swap: func(t *testing.T, dir, outsideDir string) {
			at := filepath.Join(dir, "main.py")
			if err := os.Remove(at); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outsideDir, "id_ed25519"), at); err != nil {
				t.Fatal(err)
			}
		},
	}, {
		what: "a link to another file of the project",
		swap: func(t *testing.T, dir, outsideDir string) {
			at := filepath.Join(dir, "main.py")
			if err := os.Remove(at); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("run.sh", at); err != nil {
				t.Fatal(err)
			}
		},
	}, {
		what: "a directory of the project that is a link to outside",
		swap: func(t *testing.T, dir, outsideDir string) {
			at := filepath.Join(dir, "pkg")
			if err := os.RemoveAll(at); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsideDir, at); err != nil {
				t.Fatal(err)
			}
		},
	}, {
		what: "a named pipe in the place of a file",
		swap: func(t *testing.T, dir, outsideDir string) {
			at := filepath.Join(dir, "main.py")
			if err := os.Remove(at); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(at, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}} {
		t.Run(tc.what, func(t *testing.T) {
			_, s := newStub(t, nil)
			c, err := client.New(s.url, apitest.Key)
			if err != nil {
				t.Fatal(err)
			}
			dir := project(t)
			// Outside the project: a key of the person, and a file with the
			// name of a file of the project, so a link to this directory
			// gives the copy something to read under that name.
			outsideDir := t.TempDir()
			for _, name := range []string{"id_ed25519", "lib.py"} {
				if err := os.WriteFile(filepath.Join(outsideDir, name), []byte(marked), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			tr, err := walkTree(dir, maxCopyFiles, maxCopyBytes)
			if err != nil {
				t.Fatal(err)
			}
			tc.swap(t, dir, outsideDir)
			// A named pipe with nobody at the other end would hold a copy
			// that opens it, so the copy must end by itself.
			err = stoppedAtMost(t, tc.what, func() error {
				return copyIn(context.Background(), c, "sbx_x", workDir, tr)
			})
			if err == nil {
				t.Fatal("the copy went on with something else in the place of a file of the walk")
			}
			if !strings.Contains(err.Error(), "changed while the copy ran") && !strings.Contains(err.Error(), "opening") {
				t.Errorf("the error does not say what happened: %v", err)
			}
			for _, r := range s.all() {
				if strings.Contains(r.body, "marked-secret-of-the-person") {
					t.Fatalf("a file outside the project went into the sandbox: %q", r.body)
				}
			}
		})
	}
}

// The honest project still goes in whole, through the same handle.
func TestCopyInSendsTheFilesOfTheProject(t *testing.T) {
	_, s := newStub(t, nil)
	c, err := client.New(s.url, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := walkTree(project(t), maxCopyFiles, maxCopyBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := copyIn(context.Background(), c, "sbx_x", workDir, tr); err != nil {
		t.Fatalf("the copy of an honest project: %v", err)
	}
	paths := s.paths()
	sort.Strings(paths)
	want := []string{"/work/.hidden", "/work/main.py", "/work/pkg/lib.py", "/work/run.sh"}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("the files went to %v, want %v", paths, want)
	}
}

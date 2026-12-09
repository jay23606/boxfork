package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// boxfork cp copies a directory in both directions, with the walk of
// boxfork run for the way in and the hardened copy of copyout.go for the way
// out. A sandbox of the test daemon has the paths of this machine, so each
// test gives it directories of its own.

// A directory goes into a sandbox with its shape and the modes of its files,
// and the link in it stays behind.
func TestCpCopiesADirectoryIntoASandbox(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	from := project(t)
	outside := filepath.Join(t.TempDir(), "outside-the-project")
	if err := os.WriteFile(outside, []byte("marked-outside-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(from, "escape")); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(c.dir, "in-the-sandbox")
	o := c.run("cp", from, id+":"+to)
	if o.status != 0 {
		t.Fatalf("cp of a directory into a sandbox: %+v", o)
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
		if err != nil || string(got) != want.body {
			t.Errorf("%s arrived as %q (%v), want %q", want.rel, got, err, want.body)
			continue
		}
		if st, err := os.Stat(at); err != nil || st.Mode().Perm() != want.mode {
			t.Errorf("%s has the mode %v (%v), want %v", want.rel, st.Mode().Perm(), err, want.mode)
		}
	}
	if _, err := os.Lstat(filepath.Join(to, "escape")); err == nil {
		t.Error("the link of the project reached the sandbox")
	}
	if !strings.Contains(o.stderr, "4 files") {
		t.Errorf("the person is not told what went in: %q", o.stderr)
	}
	if !strings.Contains(o.stderr, "1 entries") {
		t.Errorf("the person is not told what was left: %q", o.stderr)
	}
}

// A destination that ends with a separator takes the directory with its own
// name, as it takes a file with its own name.
func TestCpIntoAPathThatEndsWithASeparatorKeepsTheName(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	from := filepath.Join(t.TempDir(), "service")
	if err := os.MkdirAll(from, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "main.py"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(c.dir, "work")
	if o := c.run("cp", from, id+":"+to+"/"); o.status != 0 {
		t.Fatalf("cp into a path that ends with a separator: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(to, "service", "main.py")); err != nil || string(got) != "x\n" {
		t.Errorf("the directory arrived as %q (%v)", got, err)
	}
}

// An empty directory still makes the directory in the sandbox: the copy is
// one request for each file, and nothing else would make it.
func TestCpOfAnEmptyDirectoryStillMakesIt(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	to := filepath.Join(c.dir, "made")
	if o := c.run("cp", t.TempDir(), id+":"+to); o.status != 0 {
		t.Fatalf("cp of an empty directory: %+v", o)
	}
	st, err := os.Stat(to)
	if err != nil || !st.IsDir() {
		t.Errorf("the directory was not made: %v (%v)", st, err)
	}
}

// A directory comes out of a sandbox with the hardened copy: the shape, the
// counts and the modes of copyout.go, and nothing of the sandbox that is not
// a file or a directory.
func TestCpCopiesADirectoryOutOfASandbox(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	work := filepath.Join(c.dir, "work")
	if err := os.MkdirAll(filepath.Join(work, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "result.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "pkg", "new.py"), []byte("Y = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(work, "to-etc")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("cp", id+":"+work, out)
	if o.status != 0 {
		t.Fatalf("cp of a directory out of a sandbox: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(out, "result.json")); err != nil || string(got) != `{"ok":true}` {
		t.Errorf("result.json came back as %q (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "pkg", "new.py")); err != nil || string(got) != "Y = 2\n" {
		t.Errorf("pkg/new.py came back as %q (%v)", got, err)
	}
	if _, err := os.Lstat(filepath.Join(out, "to-etc")); err == nil {
		t.Error("the link of the sandbox came back")
	}
	if _, err := os.Lstat(filepath.Join(out, ".git")); err == nil {
		t.Error(".git came back without --with-git")
	}
	for _, want := range []string{"2 files", "1 entries", ".git"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the summary does not say %q: %q", want, o.stderr)
		}
	}
	// And with the flag it comes back, with the one line of warning.
	with := filepath.Join(t.TempDir(), "with")
	o = c.run("cp", "--with-git", id+":"+work, with)
	if o.status != 0 {
		t.Fatalf("cp --with-git: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(with, ".git", "config")); err != nil || string(got) != "[core]\n" {
		t.Errorf(".git/config came back as %q (%v)", got, err)
	}
	if !strings.Contains(o.stderr, "--with-git brought") {
		t.Errorf("--with-git gave no warning: %q", o.stderr)
	}
}

// The directory of the work is a directory of its own, for cp as for a run.
func TestCpOutRefusesADirectoryThatHoldsSomething(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	work := filepath.Join(c.dir, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "result.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "mine.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := c.run("cp", id+":"+work, out)
	if o.status != 1 || !strings.Contains(o.stderr, "not empty") {
		t.Fatalf("cp of a directory into a directory that holds something: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(out, "mine.txt")); err != nil || string(got) != "keep me" {
		t.Errorf("the file of the person is %q (%v)", got, err)
	}
}

// One file is one file, as it was: the mode comes out, the copy is written
// beside the target and moved into place, and nothing says anything.
func TestCpOfOneFileIsUnchanged(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := filepath.Join(c.dir, "in-the-sandbox.sh")
	if err := os.WriteFile(src, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "out.sh")
	o := c.run("cp", id+":"+src, dst)
	if o.status != 0 || o.stdout != "" || o.stderr != "" {
		t.Fatalf("cp of one file: %+v", o)
	}
	st, err := os.Stat(dst)
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("the copy has the mode %v (%v), want 0755", st, err)
	}
}

// A directory that is above a bound is refused, and the message names no
// flag of another command: --dir and --no-copy are flags of boxfork run.
func TestCpRefusesADirectoryThatIsTooLargeWithoutNamingAnotherCommandsFlags(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	from := project(t)
	o := c.run("cp", from, id+":"+filepath.Join(c.dir, "in"))
	if o.status != 0 {
		t.Fatalf("a small directory was refused: %+v", o)
	}
	// The bound of a run is 10000 files, so a test cannot reach it in a
	// reasonable time. The message of the walk is what this test reads.
	_, err := walkTree(from, 2, maxCopyBytes)
	if err == nil {
		t.Fatal("a directory above the bound was accepted")
	}
	if !strings.Contains(err.Error(), "more than 2 files") {
		t.Errorf("the message does not give the bound: %v", err)
	}
	for _, flag := range []string{"--dir", "--no-copy"} {
		if strings.Contains(err.Error(), flag) {
			t.Errorf("the message of the walk names %s, which is a flag of boxfork run only: %v", flag, err)
		}
	}
}

// The shape of a directory of the sandbox decides, and that shape is the
// shape a program in the sandbox gave it. So the rule holds for the
// directory that the person named on the line as well: without --with-git a
// copy of a repository writes nothing and says so. It must hold there,
// because a sandbox that gives /work itself the shape of a repository would
// otherwise reach the machine of the person through boxfork cp <id>:/work.
func TestCpOutOfARepositoryCopiesNothingWithoutWithGit(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	repo := filepath.Join(c.dir, "the-repo")
	for _, d := range []string{"objects/pack", "refs/heads"} {
		if err := os.MkdirAll(filepath.Join(repo, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"HEAD":   "ref: refs/heads/main\n",
		"config": "[core]\n\tfsmonitor = ./m.sh\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("cp", id+":"+repo, out)
	if o.status != 0 {
		t.Fatalf("the copy of a repository: %+v", o)
	}
	if got := entriesOf(t, out); len(got) != 0 {
		t.Errorf("the directory of the work holds %v, want nothing of the repository", got)
	}
	for _, want := range []string{"git repositories did not come back", "--with-git"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the summary does not say %q: %q", want, o.stderr)
		}
	}
	// And with the flag the whole repository comes back.
	with := filepath.Join(t.TempDir(), "with")
	if o := c.run("cp", "--with-git", id+":"+repo, with); o.status != 0 {
		t.Fatalf("cp --with-git of a repository: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(with, "HEAD")); err != nil || string(got) != "ref: refs/heads/main\n" {
		t.Errorf("HEAD came back as %q (%v)", got, err)
	}
}

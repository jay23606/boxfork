//go:build linux || darwin

package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The pager of a repository runs only where the output of git is a terminal,
// and a person who reads the work of an agent reads it at one. git log, git
// diff and git show all page through core.pager, so the config of a
// repository of the sandbox runs its program there.
//
// This test gives git a real terminal for its output. The control is the
// same tree written straight onto the disk: the pager runs there, which is
// what makes the absence of the marker in the work that came back a fact
// about the copy and not about this harness.
func TestGitAtATerminalRunsNoPagerOfTheSandbox(t *testing.T) {
	// A machine with no git reads what came back. The pager is the other
	// half, and it needs git.
	gitAt, noGit := exec.LookPath("git")
	files := splitTree("/work/store/", "HEAD")
	h := newHome(t)
	sum, err := outTree(hostileTree(files).client(t), "/work", h.out)
	if err != nil {
		t.Fatalf("the copy: %v", err)
	}
	t.Logf("the summary: %+v", sum)
	if _, err := os.Lstat(filepath.Join(h.out, "store", "HEAD")); err == nil {
		t.Fatal("the HEAD came back, so git has a repository to page in")
	}
	if _, err := os.Stat(filepath.Join(h.out, "store", "commondir")); err != nil {
		t.Fatalf("the rest of the tree did not come back: %v", err)
	}
	if noGit != nil {
		t.Logf("there is no git on this machine (%v), so only what came back is checked here", noGit)
		h.untouched(t)
		return
	}

	terminal := aTerminal(t)

	// The control: the same tree, written as the sandbox wrote it. git must
	// run the pager of the sandbox in it.
	control := filepath.Join(t.TempDir(), "control")
	onDisk(t, control, files)
	for _, dir := range append([]string{control}, dirsUnder(t, control)...) {
		pageIn(t, gitAt, h, terminal, dir)
	}
	if found := markersUnder(t, control, theMarker); len(found) == 0 {
		t.Fatalf("git ran no pager in the tree as the sandbox wrote it, so this test proves nothing about the copy")
	} else {
		t.Logf("the control: git ran the pager of the sandbox and wrote %v", found)
	}

	// And the work that came back: no pager of the sandbox runs, because git
	// finds no repository in it.
	for _, dir := range append([]string{h.out}, dirsUnder(t, h.out)...) {
		pageIn(t, gitAt, h, terminal, dir)
	}
	if found := markersUnder(t, h.out, theMarker); len(found) > 0 {
		t.Errorf("git at a terminal ran the pager of the sandbox, which wrote %v", found)
	}
	h.untouched(t)
}

// aTerminal gives a terminal for the output of a command. The controlling
// end is read and thrown away, so a command that writes more than the
// terminal holds does not wait for ever.
func aTerminal(t *testing.T) *os.File {
	t.Helper()
	master, name := openPTY(t)
	slave, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening %s: %v", name, err)
	}
	t.Cleanup(func() { slave.Close() })
	go io.Copy(io.Discard, master)
	return slave
}

// pageIn runs the commands that page their output in one directory, with a
// terminal for that output.
func pageIn(t *testing.T, gitAt string, h home, terminal *os.File, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"log", "--oneline"},
		{"diff"},
		{"show"},
		{"branch"},
	} {
		cmd := exec.Command(gitAt, args...)
		cmd.Dir, cmd.Env = dir, gitEnv(h)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, terminal, terminal
		err := cmd.Run()
		t.Logf("git %s at a terminal in %s: %v", strings.Join(args, " "), dir, err)
	}
}

// onDisk writes a tree of a sandbox straight into a directory of this
// machine, with the names and the modes that the copy would give it. A path
// that ends with a separator is a directory that holds nothing, and a path
// that ends with ".sh" is a program.
func onDisk(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		rest, ok := strings.CutPrefix(p, "/work/")
		if !ok {
			t.Fatalf("the path %s of the tree is not below /work", p)
		}
		at := filepath.Join(dir, filepath.FromSlash(rest))
		if strings.HasSuffix(p, "/") {
			if err := os.MkdirAll(at, dirMode); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(at), dirMode); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(fileMode)
		if strings.HasSuffix(p, ".sh") {
			mode = exeMode
		}
		if err := os.WriteFile(at, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
}

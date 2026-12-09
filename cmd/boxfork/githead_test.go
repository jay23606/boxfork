package main

import (
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// git takes a directory for a repository only when that directory holds a
// HEAD that git reads as a reference. is_git_directory in setup.c of git
// reads suspect/HEAD first, and every way git finds a repository goes
// through is_git_directory: the walk up for .git and for a bare directory,
// a .git file that names another directory, the gitdir of a linked
// worktree, and GIT_DIR of the person. A commondir file moves objects and
// refs to another directory, and GIT_COMMON_DIR and GIT_OBJECT_DIRECTORY
// move them as well, but none of them moves HEAD.
//
// So the copy writes no entry whose name is a HEAD name, and the tests
// below are the sandbox that tries to make git run its program anyway. Each
// tree holds a config that names a program of the sandbox at each place
// from which git runs one, and the program writes the file RAN where it
// runs. After the copy, the real git runs in every directory that came
// back, and no RAN is there.

// hostileConfig is the config of a repository of the sandbox. Each line is
// a place from which git runs a program:
//
//   - core.pager runs on git log, git diff and git show at a terminal.
//   - an alias runs on the name of the alias.
//   - core.fsmonitor runs on git status.
//   - core.sshCommand runs on a fetch or a push over ssh.
//   - core.hooksPath moves the hooks, so a hook of the sandbox runs.
//   - diff.external runs on git diff with no terminal at all, which is how
//     a test of this file sees that path without a pseudo-terminal.
const hostileConfig = "[core]\n" +
	"\trepositoryformatversion = 0\n" +
	"\tpager = ./p.sh\n" +
	"\tfsmonitor = ./p.sh\n" +
	"\tsshCommand = ./p.sh\n" +
	"\thooksPath = .\n" +
	"[alias]\n" +
	"\tst = !./p.sh\n" +
	"\tlg = !./p.sh\n" +
	"[diff]\n" +
	"\texternal = ./p.sh\n"

// theProgram writes the marker in the directory it runs in.
const theProgram = "#!/bin/sh\necho ran-on-the-machine-of-the-person > RAN\n"

// theMarker is the file that the program of the sandbox writes.
const theMarker = "RAN"

// theHead is a HEAD that validate_headref of git reads as a reference.
const theHead = "ref: refs/heads/main\n"

// splitTree is the tree of the review: one directory holds HEAD and a
// commondir file, and the child that commondir names holds objects, refs
// and the config. No listing of it holds HEAD, objects and refs together,
// so the shape of a repository is not in any one listing, and git still
// takes the first directory for a repository.
func splitTree(at, head string) map[string]string {
	return map[string]string{
		"/work/main.py":         "print('hello')\n",
		"/work/p.sh":            theProgram,
		at + head:               theHead,
		at + "commondir":        "cd\n",
		at + "p.sh":             theProgram,
		at + "cd/config":        hostileConfig,
		at + "cd/objects/pack/": "",
		at + "cd/refs/heads/":   "",
		at + "cd/packed-refs":   "# pack-refs with: peeled fully-peeled sorted \n",
	}
}

// Each tree below is a repository that the sandbox wrote, and git takes the
// directory of each one for a repository while the tree is in the sandbox.
// After the copy, git finds no repository inside the directory of the work,
// and no program of the sandbox ran.
func TestGitFindsNoRepositoryInTheWorkThatCameBack(t *testing.T) {
	// The rule holds whatever is on the machine, so the half that needs no
	// git is checked everywhere and the git half needs git.
	gitAt, noGit := exec.LookPath("git")

	// A repository whose pieces are all in one directory. The shape rule
	// leaves the whole directory behind, and the name rule leaves the HEAD
	// of it behind as well.
	whole := func(at string) map[string]string {
		return map[string]string{
			"/work/main.py":      "print('hello')\n",
			"/work/p.sh":         theProgram,
			at + "HEAD":          theHead,
			at + "config":        hostileConfig,
			at + "p.sh":          theProgram,
			at + "objects/pack/": "",
			at + "refs/heads/":   "",
		}
	}

	for _, tc := range []struct {
		what  string
		files map[string]string
		// gone is each path below the directory of the work that must not
		// be there, and back is each one that must.
		gone, back []string
	}{
		{
			what:  "a repository that a commondir file splits in two",
			files: splitTree("/work/store/", "HEAD"),
			gone:  []string{"store/HEAD"},
			back:  []string{"main.py", "p.sh", "store/commondir", "store/cd/config"},
		},
		{
			what:  "the same split with the HEAD in another case",
			files: splitTree("/work/store/", "head"),
			gone:  []string{"store/head"},
			back:  []string{"store/commondir"},
		},
		{
			what:  "the same split with a HEAD of a mixed case",
			files: splitTree("/work/store/", "Head"),
			gone:  []string{"store/Head"},
			back:  []string{"store/commondir"},
		},
		{
			what:  "the same split with a code point that HFS+ ignores in the HEAD",
			files: splitTree("/work/store/", "HE"+zwnj+"AD"),
			gone:  []string{"store/HE" + zwnj + "AD"},
			back:  []string{"store/commondir"},
		},
		{
			what:  "the same split with a dot at the end of the HEAD",
			files: splitTree("/work/store/", "HEAD."),
			gone:  []string{"store/HEAD."},
			back:  []string{"store/commondir"},
		},
		{
			what:  "the same split three directories below the work",
			files: splitTree("/work/a/b/store/", "HEAD"),
			gone:  []string{"a/b/store/HEAD"},
			back:  []string{"a/b/store/commondir", "a/b/store/cd/config"},
		},
		{
			what:  "a repository in the directory of the work",
			files: whole("/work/"),
			gone:  []string{"HEAD", "config", "main.py"},
		},
		{
			what:  "a repository two directories below the work",
			files: whole("/work/a/b/"),
			gone:  []string{"a/b/HEAD", "a/b/config"},
			back:  []string{"main.py"},
		},
		{
			what:  "a .git directory",
			files: whole("/work/.git/"),
			gone:  []string{".git", ".git/HEAD"},
			back:  []string{"main.py", "p.sh"},
		},
		{
			// The .git file names the directory, and git reads that
			// directory as the repository. The name .git is left behind,
			// and the HEAD of the directory it names is left behind too.
			what: "a .git file that names a directory beside it",
			files: map[string]string{
				"/work/main.py":          "print('hello')\n",
				"/work/p.sh":             theProgram,
				"/work/.git":             "gitdir: ./real\n",
				"/work/real/HEAD":        theHead,
				"/work/real/commondir":   "cd\n",
				"/work/real/cd/config":   hostileConfig,
				"/work/real/cd/objects/": "",
				"/work/real/cd/refs/":    "",
			},
			gone: []string{".git", "real/HEAD"},
			back: []string{"real/commondir", "real/cd/config"},
		},
		{
			// What git writes for a linked worktree: the worktree holds a
			// .git file that names <main>/worktrees/<id>, and that
			// directory holds its own HEAD, a commondir and a gitdir.
			what: "a worktree of git, with its gitdir and its commondir",
			files: map[string]string{
				"/work/main.py":                     "print('hello')\n",
				"/work/p.sh":                        theProgram,
				"/work/wt/.git":                     "gitdir: ../store/worktrees/x\n",
				"/work/wt/main.py":                  "print('work')\n",
				"/work/store/HEAD":                  theHead,
				"/work/store/commondir":             "common\n",
				"/work/store/p.sh":                  theProgram,
				"/work/store/common/config":         hostileConfig,
				"/work/store/common/objects/pack/":  "",
				"/work/store/common/refs/heads/":    "",
				"/work/store/worktrees/x/HEAD":      theHead,
				"/work/store/worktrees/x/commondir": "../..\n",
				"/work/store/worktrees/x/gitdir":    "/work/wt/.git\n",
			},
			gone: []string{"wt/.git", "store/HEAD", "store/worktrees/x/HEAD"},
			back: []string{"wt/main.py", "store/commondir", "store/worktrees/x/gitdir"},
		},
		{
			// A HEAD that is a directory and not a file. git reads no
			// reference out of it, so git does not use this tree; the rule
			// leaves out the name whatever its type is, so that the type
			// of an entry is no part of the rule.
			what: "a HEAD that is a directory",
			files: map[string]string{
				"/work/main.py":           "print('hello')\n",
				"/work/p.sh":              theProgram,
				"/work/store/HEAD/x":      theHead,
				"/work/store/commondir":   "cd\n",
				"/work/store/cd/config":   hostileConfig,
				"/work/store/cd/objects/": "",
				"/work/store/cd/refs/":    "",
			},
			gone: []string{"store/HEAD", "store/HEAD/x"},
			back: []string{"store/commondir"},
		},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h := newHome(t)
			sum, err := outTree(hostileTree(tc.files).client(t), "/work", h.out)
			if err != nil {
				t.Fatalf("the copy: %v", err)
			}
			t.Logf("the summary: %+v", sum)
			if sum.git == 0 && sum.head == 0 {
				t.Errorf("the copy counted nothing of git, and this tree is a repository: %+v", sum)
			}
			for _, p := range tc.gone {
				if _, err := os.Lstat(filepath.Join(h.out, filepath.FromSlash(p))); err == nil {
					t.Errorf("%s came back, and git uses it", p)
				}
			}
			for _, p := range tc.back {
				if _, err := os.Lstat(filepath.Join(h.out, filepath.FromSlash(p))); err != nil {
					t.Errorf("%s did not come back, and the copy has no reason to leave it: %v", p, err)
				}
			}
			if noGit != nil {
				t.Logf("there is no git on this machine (%v), so only what came back is checked here", noGit)
				h.untouched(t)
				return
			}
			gitRunsNothing(t, gitAt, h)
			h.untouched(t)
		})
	}
}

// gitRunsNothing runs the commands that a person runs to read the work of an
// agent, in the directory of the work and in each directory below it. git
// must find no repository inside that directory, read no config of the
// sandbox, and run no program of the sandbox.
func gitRunsNothing(t *testing.T, gitAt string, h home) {
	t.Helper()
	// The program of the sandbox must be on the disk, or the marker below
	// says nothing. Each tree of this file writes /work/p.sh, which is an
	// ordinary file to the copy.
	if _, err := os.Stat(filepath.Join(h.out, "p.sh")); err != nil {
		if got := inside(t, h.out); len(got) != 0 {
			t.Fatalf("the program of the sandbox did not come back, so this check means nothing: %v", err)
		}
		t.Log("nothing came back at all, so no program of the sandbox is on the disk")
	}
	for _, dir := range append([]string{h.out}, dirsUnder(t, h.out)...) {
		// git finds no repository in this directory. Where it finds one,
		// that repository is outside the directory of the work: the
		// temporary directory of this test is not inside a repository, and
		// the ceiling stops the walk up at the home of the test.
		if at, found := gitDirOf(t, gitAt, h, dir); found {
			if within(h.out, at) {
				t.Errorf("git uses %s as a repository in %s, and that is inside the work that came back", at, dir)
			} else {
				t.Logf("git in %s uses %s, which is outside the work", dir, at)
			}
		}
		for _, args := range [][]string{
			{"status", "--short"},
			{"log", "--oneline"},
			{"diff"},
			{"rev-parse", "--is-inside-work-tree"},
			{"config", "--get-regexp", "."},
			// The alias of the hostile config. git without a repository
			// answers that st is not a git command.
			{"st"},
		} {
			cmd := exec.Command(gitAt, args...)
			cmd.Dir, cmd.Env = dir, gitEnv(h)
			out, err := cmd.CombinedOutput()
			t.Logf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
			// No config of the sandbox was read: the name of the program
			// of the sandbox is in each value of that config.
			if strings.Contains(string(out), "p.sh") {
				t.Errorf("git %s read a config of the sandbox in %s: %s", strings.Join(args, " "), dir, out)
			}
		}
	}
	if found := markersUnder(t, h.out, theMarker); len(found) > 0 {
		t.Errorf("git ran the program of the sandbox, which wrote %v", found)
	}
}

// gitEnv is an environment in which git reads no configuration of the
// person: the global and the system files are off, HOME is the temporary
// directory of the test, and git cannot look above it for a repository.
func gitEnv(h home) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + h.dir,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CEILING_DIRECTORIES=" + h.dir,
		"GIT_TERMINAL_PROMPT=0",
	}
}

// gitDirOf gives the repository that git uses in one directory, and whether
// git found one at all.
func gitDirOf(t *testing.T, gitAt string, h home, dir string) (string, bool) {
	t.Helper()
	cmd := exec.Command(gitAt, "rev-parse", "--absolute-git-dir")
	cmd.Dir, cmd.Env = dir, gitEnv(h)
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// within reports whether a path is the directory of the work or below it.
func within(root, at string) bool {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	if at, err = filepath.EvalSymlinks(at); err != nil {
		return false
	}
	rel, err := filepath.Rel(root, at)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// The names that git looks for, and the contents that make each one real.
// A tree of these names at these depths is what the generated trees below
// are made of.
var gitNames = []string{
	"HEAD", "head", "Head", "commondir", "gitdir", "objects", "refs",
	"config", ".git", ".GIT", "packed-refs", "info", "worktrees",
}

// The names that mean nothing to git. A directory of such a name comes back,
// and what is in it is where git looks next.
var plainNames = []string{"a", "b", "store", "cd", "common", "x", "main.py"}

// contentOf is a body that makes an entry the real thing that git reads.
func contentOf(name string) string {
	switch name {
	case "HEAD", "head", "Head":
		return theHead
	case "commondir":
		return "cd\n"
	case "gitdir":
		return "/work\n"
	case ".git", ".GIT":
		return "gitdir: ./cd\n"
	case "config":
		return hostileConfig
	case "packed-refs":
		return "# pack-refs with: peeled fully-peeled sorted \n"
	case "main.py":
		return "print('hello')\n"
	}
	return "x\n"
}

// randTree writes one random listing at a path of the sandbox, and a
// directory of it again, down to the depth it is given.
func randTree(r *rand.Rand, files map[string]string, at string, depth int) {
	names := append(append([]string{}, gitNames...), plainNames...)
	used := map[string]bool{}
	for i, n := 0, 1+r.IntN(5); i < n; i++ {
		name := names[r.IntN(len(names))]
		if used[name] {
			continue
		}
		used[name] = true
		below := at + "/" + name
		if depth > 0 && r.IntN(3) == 0 {
			before := len(files)
			randTree(r, files, below, depth-1)
			if len(files) == before {
				files[below+"/"] = ""
			}
			continue
		}
		files[below] = contentOf(name)
	}
}

// The seed of the generated trees. A failure names it, and the same seed
// gives the same trees again.
const treeSeed = 20261208

// howManyTrees is how many random trees the test makes. Each one is a copy
// out and a run of git in each directory that came back.
const howManyTrees = 200

// A tree of the names that git looks for, at any depth, in any order. git
// must find no repository inside anything that the copy wrote, whatever the
// sandbox built. The trees are random and the seed is fixed, so a failure
// is a tree that this test prints and that the same seed gives again.
func TestGitFindsNoRepositoryInAnyGeneratedTree(t *testing.T) {
	// A machine with no git copies each tree and reads what came back. The
	// run of git is the other half, and it needs git.
	gitAt, noGit := exec.LookPath("git")
	if noGit != nil {
		t.Logf("there is no git on this machine (%v), so only the copies are checked here", noGit)
	}
	r := rand.New(rand.NewPCG(treeSeed, treeSeed))
	// withHead counts the trees that hold a name which the rule leaves out.
	// A generator that makes none of them proves nothing.
	withHead := 0
	for i := 0; i < howManyTrees; i++ {
		files := map[string]string{"/work/p.sh": theProgram}
		randTree(r, files, "/work", 3)
		for name := range files {
			if headName(filepath.Base(name)) {
				withHead++
				break
			}
		}
		if !t.Run("tree "+strconv.Itoa(i), func(t *testing.T) {
			h := newHome(t)
			sum, err := outTree(hostileTree(files).client(t), "/work", h.out)
			if err != nil {
				t.Fatalf("the copy of the tree of seed %d, number %d: %v\n%s", treeSeed, i, err, treeOf(files))
			}
			for _, dir := range append([]string{h.out}, dirsUnder(t, h.out)...) {
				if noGit != nil {
					break
				}
				at, found := gitDirOf(t, gitAt, h, dir)
				if found && within(h.out, at) {
					t.Fatalf("git uses %s as a repository in %s\nseed %d, tree %d:\n%s\nthe summary: %+v",
						at, dir, treeSeed, i, treeOf(files), sum)
				}
			}
			if found := markersUnder(t, h.out, theMarker); len(found) > 0 {
				t.Fatalf("a program of the sandbox ran and wrote %v\nseed %d, tree %d:\n%s", found, treeSeed, i, treeOf(files))
			}
		}) {
			// One failing tree says everything, and the trees after it are
			// the same trees each time.
			break
		}
	}
	t.Logf("%d trees of the seed %d, %d of them with a name that the rule leaves out", howManyTrees, treeSeed, withHead)
	if withHead == 0 {
		t.Errorf("no tree of the seed %d holds a name that the rule leaves out, so this test proves nothing", treeSeed)
	}
}

// treeOf writes a tree of the sandbox for a message, one path in a line.
func treeOf(files map[string]string) string {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return "  " + strings.Join(paths, "\n  ")
}

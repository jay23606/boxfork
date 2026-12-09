package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// A repository of a sandbox is a way from the sandbox to the machine of the
// person: git runs the programs that the config and the hooks of a repository
// name. The tests below are the sandbox. Each one writes a repository that no
// filter on the name ".git" finds, and each one says what is on the disk
// afterwards. The last one runs the real git in what came back.

// hostileTree is a directory of a sandbox that a test writes. Each key is a
// path in the sandbox, and a key that ends with a separator is a directory
// that holds nothing. A path that ends with ".sh" has the mode 0755, as a
// program of the sandbox has.
func hostileTree(files map[string]string) *hostile {
	mode := func(path string) string {
		if strings.HasSuffix(path, ".sh") {
			return "0755"
		}
		return "0644"
	}
	return &hostile{
		list: func(at string) []map[string]any {
			at = strings.TrimSuffix(at, "/")
			var out []map[string]any
			seen := map[string]bool{}
			for path, body := range files {
				rest, ok := strings.CutPrefix(path, at+"/")
				if !ok {
					continue
				}
				name, deeper := rest, false
				if i := strings.Index(rest, "/"); i >= 0 {
					name, deeper = rest[:i], true
				}
				if name == "" || seen[name] {
					continue
				}
				seen[name] = true
				if deeper {
					out = append(out, ent(name, "dir", 0, "0755"))
					continue
				}
				out = append(out, ent(name, "file", int64(len(body)), mode(path)))
			}
			sort.Slice(out, func(i, j int) bool {
				return out[i]["name"].(string) < out[j]["name"].(string)
			})
			return out
		},
		read: func(path string) ([]byte, int64, string, bool) {
			body, ok := files[path]
			return []byte(body), int64(len(body)), mode(path), ok
		},
	}
}

// The code points that HFS+ ignores inside a name, as the source of this
// file writes them: a test must hold no byte that a tool can change.
var (
	zwnj = string(rune(0x200c)) // ZERO WIDTH NON-JOINER
	zwj  = string(rune(0x200d)) // ZERO WIDTH JOINER
	lrm  = string(rune(0x200e)) // LEFT-TO-RIGHT MARK
	bom  = string(rune(0xfeff)) // ZERO WIDTH NO-BREAK SPACE
)

// Each of these names is ".git" on a file system that boxfork builds for, so
// each of them is left behind and counted. The name is compared and never
// cleaned, so nothing of such an entry reaches the disk.
func TestCopyOutLeavesOutEachNameThatAFileSystemResolvesToGit(t *testing.T) {
	for _, tc := range []struct {
		what, name string
	}{
		{"another case", ".GIT"},
		{"a mixed case", ".Git"},
		{"one letter of another case", ".gIt"},
		{"a zero width non-joiner", ".g" + zwnj + "it"},
		{"a zero width joiner", ".gi" + zwj + "t"},
		{"a zero width no-break space", ".git" + bom},
		{"a left-to-right mark", ".git" + lrm},
		{"a dot at the end", ".git."},
		{"a space at the end", ".git "},
		{"dots and spaces at the end", ".git. . "},
		{"a stream of NTFS", ".git::$INDEX_ALLOCATION"},
		{"the short name of NTFS", "git~1"},
		{"the short name in another case", "GIT~1"},
		{"the short name with a dot at the end", "git~1."},
	} {
		for _, kind := range []string{"dir", "file"} {
			t.Run(tc.what+" as a "+kind, func(t *testing.T) {
				h := newHome(t)
				bad := &hostile{
					list: func(path string) []map[string]any {
						if path != "/work" {
							return []map[string]any{ent("config", "file", 2, "0644")}
						}
						return []map[string]any{
							ent(tc.name, kind, 2, "0644"),
							ent("main.py", "file", 2, "0644"),
						}
					},
					read: sameBody("x\n"),
				}
				sum, err := outTree(bad.client(t), "/work", h.out)
				if err != nil {
					t.Fatalf("the copy: %v", err)
				}
				if sum.git != 1 {
					t.Errorf("the copy left %d git directories behind, want the one named %q", sum.git, tc.name)
				}
				want := []string{"f main.py 0644"}
				if got := inside(t, h.out); !equal(got, want) {
					t.Errorf("the directory of the work holds %v, want %v", got, want)
				}
				h.untouched(t)
			})
		}
	}
}

// A name that only looks like it is next to ".git" is an ordinary name, and
// it comes back. The rule covers what makes git run a program of the sandbox
// and nothing more.
func TestCopyOutKeepsANameThatNoFileSystemResolvesToGit(t *testing.T) {
	names := []string{".gitignore", ".gitmodules", ".gitattributes", ".git.txt", "git", "digit", ".git-crypt", "gitlab", "git~2"}
	h := newHome(t)
	bad := &hostile{
		list: func(path string) []map[string]any {
			if path != "/work" {
				return nil
			}
			var out []map[string]any
			for _, name := range names {
				out = append(out, ent(name, "file", 2, "0644"))
			}
			return out
		},
		read: sameBody("x\n"),
	}
	sum, err := outTree(bad.client(t), "/work", h.out)
	if err != nil {
		t.Fatalf("the copy: %v", err)
	}
	if sum.git != 0 {
		t.Errorf("the copy left %d entries behind, want none of these names: %v", sum.git, names)
	}
	if sum.files != len(names) {
		t.Errorf("the copy took %d files, want the %d names", sum.files, len(names))
	}
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(h.out, name)); err != nil {
			t.Errorf("%s did not come back: %v", name, err)
		}
	}
	h.untouched(t)
}

// git uses a directory that holds HEAD, objects and refs as a repository,
// whatever the name of that directory is. Such a directory is left behind at
// every depth, and the directory of the work itself is one of those places.
func TestCopyOutLeavesOutADirectoryThatGitUsesAsARepository(t *testing.T) {
	repo := func(at string) map[string]string {
		return map[string]string{
			at + "HEAD":         "ref: refs/heads/main\n",
			at + "config":       "[core]\n\tbare = false\n\tworktree = .\n\tfsmonitor = ./m.sh\n",
			at + "m.sh":         "#!/bin/sh\necho ran > RAN\n",
			at + "objects/pack": "",
			at + "refs/heads/":  "",
		}
	}

	t.Run("in the directory of the work", func(t *testing.T) {
		h := newHome(t)
		sum, err := outTree(hostileTree(repo("/work/")).client(t), "/work", h.out)
		if err != nil {
			t.Fatalf("the copy: %v", err)
		}
		if sum.git != 1 || sum.files != 0 {
			t.Errorf("the copy took %d files and left %d git directories, want 0 and 1", sum.files, sum.git)
		}
		if got := inside(t, h.out); len(got) != 0 {
			t.Errorf("the directory of the work holds %v, want nothing", got)
		}
		h.untouched(t)
	})

	t.Run("two directories below the work", func(t *testing.T) {
		h := newHome(t)
		files := repo("/work/a/b/store/")
		files["/work/a/keep.py"] = "X = 1\n"
		sum, err := outTree(hostileTree(files).client(t), "/work", h.out)
		if err != nil {
			t.Fatalf("the copy: %v", err)
		}
		if sum.git != 1 {
			t.Errorf("the copy left %d git directories, want the one two directories below the work", sum.git)
		}
		want := []string{"d a 0755", "d a/b 0755", "f a/keep.py 0644"}
		if got := inside(t, h.out); !equal(got, want) {
			t.Errorf("the directory of the work holds\n%v\nwant\n%v", got, want)
		}
		if len(sum.gitAt) != 1 || !strings.Contains(sum.gitAt[0], "a/b/store") {
			t.Errorf("the summary names %v, want the place of the repository", sum.gitAt)
		}
		h.untouched(t)
	})

	t.Run("with --with-git it comes back", func(t *testing.T) {
		h := newHome(t)
		lim := copyBounds()
		lim.git = true
		sum, err := copyOut(context.Background(), hostileTree(repo("/work/store/")).client(t), "sbx_x", "/work", h.out, lim)
		if err != nil {
			t.Fatalf("the copy: %v", err)
		}
		if sum.git != 0 {
			t.Errorf("the copy left %d git directories although --with-git asked for them", sum.git)
		}
		if _, err := os.Stat(filepath.Join(h.out, "store", "config")); err != nil {
			t.Errorf("the repository did not come back with --with-git: %v", err)
		}
		h.untouched(t)
	})
}

// The whole claim, against the real git: a program in the sandbox writes a
// repository that it hopes git on the machine of the person uses, and it
// gives that repository a core.fsmonitor that writes a file. After the copy,
// git status in each directory that came back writes no such file.
func TestGitStatusRunsNoProgramOfTheSandboxInTheWorkThatCameBack(t *testing.T) {
	// A machine with no git checks what came back and runs no git. The test
	// is not skipped then: what the copy left behind is the half of the claim
	// that holds everywhere.
	gitAt, haveGit := exec.LookPath("git")
	// What a repository of the sandbox says: run ./m.sh, which writes the
	// file RAN in the directory it runs in. core.fsmonitor is the shortest
	// way from "git status" to a program; a hook and an alias are others.
	//
	// Each tree below ran by hand on this machine first, with the files put
	// there directly: git status wrote RAN in every one of them.
	const script = "#!/bin/sh\necho ran-on-the-machine-of-the-person > RAN\n"
	const marker = "RAN"
	// The config of a repository whose directory of the work is the directory
	// above it, which is where git looks for .git.
	const above = "[core]\n\trepositoryformatversion = 0\n\tfsmonitor = ./m.sh\n"
	// The config of a repository that is the directory of the work as well,
	// which is how a directory with no .git in its name is used.
	const here = "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = .\n\tfsmonitor = ./m.sh\n"

	// repo writes the files of a repository at a path of the sandbox.
	repo := func(files map[string]string, at, config string) map[string]string {
		files[at+"HEAD"] = "ref: refs/heads/main\n"
		files[at+"config"] = config
		files[at+"objects/pack/"] = ""
		files[at+"refs/heads/"] = ""
		return files
	}
	// named is a repository under a name that a file system resolves to .git.
	// Its directory of the work is /work, so the program is there.
	named := func(name string) map[string]string {
		return repo(map[string]string{
			"/work/main.py": "print('hello')\n",
			"/work/m.sh":    script,
		}, "/work/"+name+"/", above)
	}
	// shaped is a repository with no .git in any name. It is its own
	// directory of the work, so the program is in it.
	shaped := func(at string) map[string]string {
		return repo(map[string]string{
			"/work/main.py": "print('hello')\n",
			at + "m.sh":     script,
		}, at, here)
	}

	for _, tc := range []struct {
		what  string
		files map[string]string
	}{
		{"a .git of another case", named(".GIT")},
		{"a .git of a mixed case", named(".Git")},
		{"a name with a code point that HFS+ ignores", named(".g" + zwnj + "it")},
		{"a repository in the directory of the work", shaped("/work/")},
		{"a repository two directories below the work", shaped("/work/a/b/store/")},
		{"a .git that is a regular file", repo(map[string]string{
			"/work/main.py": "print('hello')\n",
			"/work/m.sh":    script,
			// A gitfile: git reads it and uses the repository it names.
			"/work/.git": "gitdir: ./real\n",
		}, "/work/real/", above)},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h := newHome(t)
			sum, err := outTree(hostileTree(tc.files).client(t), "/work", h.out)
			if err != nil {
				t.Fatalf("the copy: %v", err)
			}
			if sum.git == 0 {
				t.Errorf("the copy counted no repository of the sandbox: %+v", sum)
			}
			// git reads no configuration of the person: the global and the
			// system files are off, HOME is inside the temporary directory of
			// this test, and git cannot look above it for a repository.
			env := []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + h.dir,
				"GIT_CONFIG_GLOBAL=/dev/null",
				"GIT_CONFIG_SYSTEM=/dev/null",
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_CEILING_DIRECTORIES=" + h.dir,
				"GIT_TERMINAL_PROMPT=0",
			}
			// What a person does with the work of an agent, in the directory
			// of the work and in each directory below it.
			if haveGit != nil {
				t.Logf("there is no git on this machine (%v), so only what came back is checked here", haveGit)
			} else {
				for _, dir := range append([]string{h.out}, dirsUnder(t, h.out)...) {
					cmd := exec.Command(gitAt, "status", "--short")
					cmd.Dir, cmd.Env = dir, env
					out, err := cmd.CombinedOutput()
					t.Logf("git status in %s: %v\n%s", dir, err, out)
				}
			}
			if found := markersUnder(t, h.out, marker); len(found) > 0 {
				t.Errorf("git status ran the program of the sandbox, which wrote %v", found)
			}
			h.untouched(t)
		})
	}
}

// dirsUnder is each directory below dir.
func dirsUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != dir && d.IsDir() {
			out = append(out, path)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("reading %s: %v", dir, err)
	}
	return out
}

// markersUnder is each path below dir whose name is the marker that a
// program of the sandbox writes.
func markersUnder(t *testing.T, dir, name string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == name {
			out = append(out, path)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("reading %s: %v", dir, err)
	}
	return out
}

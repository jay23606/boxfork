package main

import (
	"strings"

	"boxfork/internal/client"
)

// What makes a directory that comes out of a sandbox a git repository, and
// why such a directory does not come back without --with-git.
//
// git runs programs that a repository names. "git status" runs the program of
// core.fsmonitor, "git log" at a terminal runs the pager of core.pager, a
// command that is an alias runs the program of that alias, and git runs the
// hooks of the repository. A repository that a program in the sandbox wrote
// is thus a way from the sandbox to the machine of the person, and the person
// reads the work of an agent with git.
//
// Two names keep such a repository in the sandbox. The copy writes no entry
// whose name is one of the two, so no directory that the copy wrote holds
// either of them:
//
//   - .git, and each name that a file system resolves to .git. The default
//     file system of macOS ignores case, so .GIT is .git once it is on the
//     disk. HFS+ ignores a set of code points as well, which was
//     CVE-2014-9390 of git. NTFS resolves the short name git~1, it drops a
//     run of dots and spaces at the end of a name, and it reads the name in
//     front of a colon. dotGitName is the rule of git for all three, and
//     boxfork uses it on every system it builds for: a tree that a copy made
//     on Linux is read on a Mac.
//   - HEAD. is_git_directory in setup.c of git reads suspect/HEAD first and
//     answers no for a directory that holds no HEAD. Every way git finds a
//     repository goes through is_git_directory: the walk up for .git and for
//     a directory that is a repository itself, a .git file that names another
//     directory (read_gitfile_gently), the gitdir of a worktree, GIT_DIR of
//     the person (setup_explicit_git_dir) and resolve_gitdir_gently. A
//     commondir file moves objects and refs to another directory, and
//     GIT_COMMON_DIR and GIT_OBJECT_DIRECTORY move them as well, but nothing
//     moves HEAD. headName is that name, compared as the name .git is.
//
// The second rule is there because the first one cannot be enough and
// because a list of the shapes that git accepts cannot be kept: a repository
// whose commondir file puts objects and refs in another directory has the
// shape of a repository in no single listing. One name that git needs in
// every one of its shapes is the rule that holds whatever the sandbox builds.
//
// The rules follow these functions of git, read in git 2.50.1, which is the
// git of this machine, and the same in git 2.51.0:
//
//   - next_hfs_char and is_hfs_dotgit in utf8.c: the code points that HFS+
//     ignores, and the comparison of the rest without case.
//   - is_ntfs_dotgit in path.c: ".git" and "git~1", each with a run of dots
//     and spaces after it, and each with a colon and a stream after that.
//   - is_git_directory and validate_headref in setup.c: the HEAD of the
//     directory itself, and then objects and refs of the common directory.
//
// The rules stop at this one mechanism. They are not a filter of everything
// that git reads: .gitmodules, .gitattributes and .mailmap come back as the
// files they are, because none of them makes git run a program of the
// sandbox on "git status".

// hfsIgnored are the code points that HFS+ ignores inside a name. On such a
// file system a name that holds one of them is the name without it.
//
// The list is the switch of next_hfs_char in utf8.c of git. The comment of
// that switch is "these code points are ignored completely".
var hfsIgnored = map[rune]bool{
	0x200c: true, // ZERO WIDTH NON-JOINER
	0x200d: true, // ZERO WIDTH JOINER
	0x200e: true, // LEFT-TO-RIGHT MARK
	0x200f: true, // RIGHT-TO-LEFT MARK
	0x202a: true, // LEFT-TO-RIGHT EMBEDDING
	0x202b: true, // RIGHT-TO-LEFT EMBEDDING
	0x202c: true, // POP DIRECTIONAL FORMATTING
	0x202d: true, // LEFT-TO-RIGHT OVERRIDE
	0x202e: true, // RIGHT-TO-LEFT OVERRIDE
	0x206a: true, // INHIBIT SYMMETRIC SWAPPING
	0x206b: true, // ACTIVATE SYMMETRIC SWAPPING
	0x206c: true, // INHIBIT ARABIC FORM SHAPING
	0x206d: true, // ACTIVATE ARABIC FORM SHAPING
	0x206e: true, // NATIONAL DIGIT SHAPES
	0x206f: true, // NOMINAL DIGIT SHAPES
	0xfeff: true, // ZERO WIDTH NO-BREAK SPACE
}

// bareName is a name of a listing with the parts that a file system of a
// build target does not keep taken off it. Two names with the same bare name
// can be one name on the disk.
func bareName(name string) string {
	// NTFS reads the name in front of a colon and takes what follows the
	// colon as an alternate data stream of that name: "x.git::$INDEX_ALLOCATION"
	// is the name ".git" with a stream (is_ntfs_dotgit in path.c of git ends
	// its loop at a colon).
	if i := strings.IndexByte(name, ':'); i >= 0 {
		name = name[:i]
	}
	// Win32 drops a run of dots and spaces at the end of a name, so ".git."
	// and ".git " are both ".git" (the same loop of is_ntfs_dotgit).
	name = strings.TrimRight(name, ". ")
	// HFS+ ignores these code points wherever they are in the name.
	return strings.Map(func(r rune) rune {
		if hfsIgnored[r] {
			return -1
		}
		return r
	}, name)
}

// sameName reports whether a name of a listing and a name that git looks for
// are one name on a file system of a build target. The comparison is without
// case, because the default file system of macOS and NTFS both ignore case.
// is must be the name in its plain form.
func sameName(name, is string) bool { return strings.EqualFold(bareName(name), is) }

// dotGitName reports whether a file system can resolve a name of a listing
// to .git. The name of a gitfile, which is a regular file that names a
// repository somewhere else, is one of these names too.
func dotGitName(name string) bool {
	return sameName(name, ".git") || sameName(name, "git~1")
}

// headName reports whether a file system can resolve a name of a listing to
// HEAD. git reads the HEAD of a directory to decide that the directory is a
// repository, and it reads that name in the directory itself.
//
// There is no short name of NTFS here. HEAD is four letters with no dot, so
// it is a name that the short form of NTFS holds as it is; .git begins with
// a dot, which is why git~1 is a name of it. A name of another case is one
// name with HEAD on the file system of a Mac and on NTFS, and sameName
// compares without case.
func headName(name string) bool { return sameName(name, "HEAD") }

// gitShape reports whether a listing is the listing of a directory that git
// uses as a repository, whatever the name of that directory is.
//
// This shape is a convenience and not the guarantee. headName is the
// guarantee: no directory that the copy wrote holds a HEAD, so git takes no
// directory of the copy for a repository, whatever shape the sandbox gave
// it. What this shape adds is that a repository of one directory stays in
// the sandbox whole, as one thing that the summary counts and names, and not
// as a tree whose HEAD alone stayed behind.
//
// The shape is the one that is_git_directory in setup.c of git reads out of
// a single directory: a HEAD that validate_headref reads as a reference, and
// objects and refs that access with X_OK answers for. This check reads a
// listing and not the disk, so it sees the names and not the contents: a
// HEAD of any content is a HEAD here, which leaves out more than git uses
// and never less.
//
// The type of the entry is not part of the check either. access with X_OK
// answers for a regular file that has an execute bit, and the copy gives a
// file of the sandbox the mode 0755 when the sandbox calls it a program. A
// directory whose objects and refs are two such files is thus a directory
// that git uses, and this check finds it.
func gitShape(entries []client.Entry) bool {
	head, objects, refs := false, false, false
	for _, e := range entries {
		switch {
		case headName(e.Name):
			head = true
		case sameName(e.Name, "objects"):
			objects = true
		case sameName(e.Name, "refs"):
			refs = true
		}
	}
	return head && objects && refs
}

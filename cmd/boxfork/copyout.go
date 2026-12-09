package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"boxfork/internal/client"
)

// Everything that comes out of a sandbox onto the disk of the person goes
// through this file: boxfork run --out, and boxfork cp of a directory.
//
// Each byte of a listing and of a file was chosen by whatever runs in the
// sandbox. docs/security.md says that the helper is not trusted: code in the
// sandbox can stop it, replace its file or write to its output, and the
// daemon passes the entries of a listing on as it got them. So the names,
// the types, the sizes, the modes, the number of entries and the bytes
// themselves are all the answers of an attacker, and the copy treats them
// that way:
//
//   - Every write goes through os.Root, which is opened on the directory of
//     the work. "Methods on Root can only access files and directories
//     beneath a root directory. If any component of a file name passed to a
//     method of Root references a location outside the root, the method
//     returns an error." A mistake above this layer thus cannot write
//     outside the directory either.
//   - Before that layer, each name of a listing must be the name of one file
//     in one directory. A name that is not is refused, and no name is ever
//     made into another name.
//   - Only directories and regular files are made. A symlink, a device, a
//     pipe and a socket of the sandbox are left behind and counted.
//   - The modes come from boxfork. The sandbox chooses one bit: whether a
//     file is a program.
//   - The bounds are bounds of the whole copy: the bytes, the number of
//     entries and the depth. At a bound the copy stops, and the message says
//     that what is in the directory is not the whole work.
//   - No entry whose name is .git or HEAD comes back unless --with-git asks
//     for it, so git finds no repository in what came back. git runs the
//     programs that the config and the hooks of a repository name, and a
//     person reads the work of an agent with git. gitlike.go gives the two
//     names and says why git needs one of them for every repository.
//   - A name of the sandbox that goes into a message is printed with its
//     control characters shown. Raw, it would move the cursor of the person
//     or write a line that reads as a line of boxfork.

// The bounds of one copy out of a sandbox. They are bounds of the whole
// copy and not of one directory, so that a tree of many small directories
// passes none of them.
const (
	// maxCopyDepth is how far below the directory of the work the copy goes.
	// A sandbox that answers each listing with one more directory is a tree
	// with no end, and this is what stops it.
	maxCopyDepth = 64
	// sayAtMost is how many names of entries that were left a message gives.
	sayAtMost = 3
	// maxCopyStall is how long one request of the copy waits with nothing
	// arriving. A helper that answers no listing, or that sends one byte each
	// minute, would otherwise hold the command for as long as the sandbox
	// lives: four hours by default, and for ever with --timeout 0. There is
	// no flag for it, because no command of boxfork has a flag for the time
	// of a copy; the other bounds have no flag either.
	maxCopyStall = 2 * time.Minute
	// atTheTop is the place of the directory of the work itself, for a
	// message that must name a place.
	atTheTop = "."
	// The modes that boxfork gives. A file that the sandbox calls a program
	// keeps that one bit, and nothing else of its mode arrives.
	dirMode  = 0o755
	exeMode  = 0o755
	fileMode = 0o644
)

// copyLimits bounds one copy out of a sandbox.
type copyLimits struct {
	// files is the number of entries of the whole tree, directories and
	// entries that are left included: each entry is a request.
	files int
	// bytes is the number of bytes of the whole copy.
	bytes int64
	// depth is how far below the directory of the work the copy goes.
	depth int
	// stall is how long one request waits with nothing arriving. Zero is no
	// bound on the time at all.
	stall time.Duration
	// git copies .git as well. The caller then warns the person.
	git bool
}

// copyBounds are the bounds of a copy that no flag changed.
func copyBounds() copyLimits {
	return copyLimits{files: maxCopyFiles, bytes: maxCopyBytes, depth: maxCopyDepth, stall: maxCopyStall}
}

// paced bounds the time that one request of a copy waits with no progress.
// The context it carries ends when nothing arrives for the whole of after,
// and late then says that this bound is what ended the request and not the
// person who pressed Ctrl-C.
type paced struct {
	after  time.Duration
	timer  *time.Timer
	cancel context.CancelFunc
	late   atomic.Bool
}

// pace gives the context of one request of a copy. The caller must call done.
func pace(ctx context.Context, after time.Duration) (context.Context, *paced) {
	ctx, cancel := context.WithCancel(ctx)
	p := &paced{after: after, cancel: cancel}
	if after > 0 {
		p.timer = time.AfterFunc(after, func() {
			p.late.Store(true)
			cancel()
		})
	}
	return ctx, p
}

// beat says that something of this request arrived.
func (p *paced) beat() {
	if p.timer != nil {
		p.timer.Reset(p.after)
	}
}

// done ends the bound and the request.
func (p *paced) done() {
	if p.timer != nil {
		p.timer.Stop()
	}
	p.cancel()
}

// ticking is a body of a sandbox that says when bytes arrive, so that a body
// which comes in slowly is progress and a body that stops is not.
type ticking struct {
	r    io.Reader
	beat func()
}

func (t ticking) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.beat()
	}
	return n, err
}

// copySummary is what one copy did. The counts are of the whole tree.
type copySummary struct {
	// files and bytes are the regular files that came out whole.
	files int
	bytes int64
	// skipped is each entry that is not a file and not a directory, and left
	// names the first few of them.
	skipped int
	left    []string
	// git is each directory that git uses as a repository and that did not
	// come back, and gitAt names the first few places of one.
	git   int
	gitAt []string
	// head is each entry whose name is a HEAD name and that did not come
	// back, and headAt names the first few of them. Such an entry is what
	// git needs to use a directory as a repository.
	head   int
	headAt []string
	// gitBack says that --with-git brought at least one repository out. A
	// copy that met none must not warn about one.
	gitBack bool
}

// gitStayed says that something that git uses stayed in the sandbox. The
// work on this machine is then not the whole work, nothing removes the
// sandbox, and the command that gets the rest needs --with-git.
func (s copySummary) gitStayed() bool { return s.git > 0 || s.head > 0 }

// copyOut copies a directory of a sandbox into a directory of this machine.
//
// The directory of the work must not exist or must hold nothing. A caller
// that spends an hour between its own check and this call gets the check
// again here, through the same handle that every write goes through.
func copyOut(ctx context.Context, c *client.Client, id, from, to string, lim copyLimits) (copySummary, error) {
	t := &treeOut{c: c, id: id, lim: lim}
	// The directory that the person named is the person's own, so a link
	// that the person made to it is followed one time, here.
	if err := os.MkdirAll(to, dirMode); err != nil {
		return t.sum, err
	}
	root, err := os.OpenRoot(to)
	if err != nil {
		return t.sum, err
	}
	defer root.Close()
	if err := rootIsEmpty(root, to); err != nil {
		return t.sum, err
	}
	t.root = root
	// The copy first, and the summary after it: the order in which Go reads
	// the two operands of one return statement is not defined, and the
	// summary of a copy that stopped is what the caller prints.
	err = t.dir(ctx, path.Clean(from), "", 0)
	return t.sum, err
}

// rootIsEmpty says that the directory of the work holds nothing. It reads
// the directory through the open handle and not through its path, so the
// answer is of the directory that the copy writes into.
func rootIsEmpty(root *os.Root, to string) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	names, err := d.Readdirnames(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(names) > 0 {
		return fmt.Errorf("%s is not empty, and a copy out of a sandbox writes into a directory of its own; it holds %s", to, shown(names[0]))
	}
	return nil
}

// treeOut carries one copy. root is the directory of the work, and nothing
// below this point names a path of this machine again.
type treeOut struct {
	c    *client.Client
	id   string
	root *os.Root
	lim  copyLimits
	sum  copySummary
	// seen is each entry of each listing, and used is each byte that was
	// written. The bounds are on these two and not on the summary, which
	// counts what came out whole.
	seen int
	used int64
}

// dir copies one directory of the sandbox. from is its path in the sandbox,
// at is its place below the directory of the work, and depth is how far
// below that directory it is. The directory of the work itself has the place
// "" and the depth 0.
//
// The listing comes before the directory is made, because the listing is
// what says whether the directory comes back at all: a directory with the
// shape of a git repository is left behind, and then nothing of it, not even
// its own name, reaches the disk.
func (t *treeOut) dir(ctx context.Context, from, at string, depth int) error {
	if depth > t.lim.depth {
		return t.stop("%s is more than %d directories deep", shown(from), t.lim.depth)
	}
	one, p := pace(ctx, t.lim.stall)
	entries, err := t.c.ListDir(one, t.id, from)
	p.done()
	if err != nil {
		if p.late.Load() {
			return t.stop("nothing of the listing of %s arrived for %v", shown(from), t.lim.stall)
		}
		return fmt.Errorf("reading %s of the sandbox: %s", shown(from), fromSandbox(err))
	}
	if gitShape(entries) {
		// git uses this directory as a repository whatever its name is, and
		// the directory of the work itself is one of the places where a
		// sandbox can put that shape.
		t.sum.gitBack = true
		if !t.lim.git {
			t.sum.git++
			place := at
			if place == "" {
				place = atTheTop
			}
			t.note(&t.sum.gitAt, place)
			return nil
		}
	}
	if at != "" {
		// Mkdir makes the name or fails: a name that is there already, a link
		// included, is never written into.
		if err := t.root.Mkdir(at, dirMode); err != nil {
			return t.stop("the directory %s of the sandbox could not be made: %s", shown(at), shown(err.Error()))
		}
	}
	for _, e := range entries {
		if err := t.entry(ctx, from, at, depth, e); err != nil {
			return err
		}
	}
	return nil
}

// entry copies one entry of a listing, or leaves it and counts it.
func (t *treeOut) entry(ctx context.Context, from, at string, depth int, e client.Entry) error {
	if !oneName(e.Name) {
		return t.stop("the sandbox named an entry of %s that is not the name of one file: %s", shown(from), shown(e.Name))
	}
	t.seen++
	if t.seen > t.lim.files {
		return t.stop("%s of the sandbox holds more than %d entries", shown(from), t.lim.files)
	}
	below := e.Name
	if at != "" {
		below = at + "/" + e.Name
	}
	if dotGitName(e.Name) {
		// A file system of a build target resolves this name to .git, so git
		// finds it under that name. A regular file with such a name is a
		// gitfile, which names a repository somewhere else, and it is left
		// behind as well.
		t.sum.gitBack = true
		if !t.lim.git {
			t.sum.git++
			t.note(&t.sum.gitAt, below)
			return nil
		}
	}
	if headName(e.Name) {
		// git takes a directory for a repository only when that directory
		// holds a HEAD, and it reads that name in the directory itself. The
		// entry stays in the sandbox whatever its type is: the copy makes
		// files and directories, and a rule with no condition on the type
		// has no condition to get wrong.
		t.sum.gitBack = true
		if !t.lim.git {
			t.sum.head++
			t.note(&t.sum.headAt, below)
			return nil
		}
	}
	switch e.Type {
	case "dir":
		return t.dir(ctx, path.Join(from, e.Name), below, depth+1)
	case "file":
		return t.file(ctx, path.Join(from, e.Name), below, e)
	default:
		// A symlink, a device, a pipe, a socket, and each type that a later
		// helper can name. None of them is made on this machine.
		t.sum.skipped++
		t.note(&t.sum.left, below)
		return nil
	}
}

// file copies one regular file of the sandbox.
func (t *treeOut) file(ctx context.Context, from, below string, e client.Entry) error {
	one, p := pace(ctx, t.lim.stall)
	defer p.done()
	body, err := t.c.ReadFile(one, t.id, from)
	if err != nil {
		if p.late.Load() {
			return t.stop("nothing of %s arrived for %v", shown(from), t.lim.stall)
		}
		return t.stop("%s could not be read: %s", shown(from), fromSandbox(err))
	}
	defer body.Close()
	// O_CREATE with O_EXCL: the name must not be there already, and the
	// standard library never follows a link for a name it creates that way
	// ("Never follow symlinks when O_CREATE|O_EXCL, no matter what error the
	// OS returns", rootOpenFileNolog in os/root_unix.go). A link that
	// something put in the directory of the work between the check and this
	// write is thus not written through.
	f, err := t.root.OpenFile(below, os.O_WRONLY|os.O_CREATE|os.O_EXCL, modeOf(e.Mode))
	if err != nil {
		return t.stop("%s of the sandbox could not be written: %s", shown(below), shown(err.Error()))
	}
	// One byte past what is left of the bound is read, and no more: a stream
	// with no end does not fill the disk of the person.
	left := t.lim.bytes - t.used
	n, cerr := io.Copy(f, io.LimitReader(ticking{body, p.beat}, left+1))
	if err := f.Close(); cerr == nil {
		cerr = err
	}
	t.used += n
	switch {
	case cerr != nil && p.late.Load():
		return t.stop("%s stopped after %d bytes, and nothing more arrived for %v", shown(from), n, t.lim.stall)
	case cerr != nil:
		return t.stop("%s could not be copied: %s", shown(from), shown(cerr.Error()))
	case n > left:
		return t.stop("the whole copy is above %s", inUnits(t.lim.bytes))
	case e.Size >= 0 && n > e.Size:
		// The size of the listing is a claim of the sandbox, and the bytes
		// that arrive are what the copy counts.
		return t.stop("%s sent more than the %d bytes that the sandbox said: %d bytes arrived", shown(from), e.Size, n)
	case body.Size >= 0 && n != body.Size:
		return t.stop("%s was cut short: %d of %d bytes arrived", shown(from), n, body.Size)
	}
	t.sum.files++
	t.sum.bytes += n
	return nil
}

// oneFileOut copies one file of a sandbox to a path of this machine.
//
// Whatever the helper says a path is, the bytes that reach the disk of the
// person go through the rules of this file: the same bound on the bytes,
// the modes of boxfork and not the mode bits of the sandbox, the bound on
// the time, and every message with its control characters shown. The helper
// chooses which of the two copies runs, because the type that Stat answers
// with is an answer of the helper; so neither of the two may be a way around
// a bound.
//
// What the person sees is the behaviour of cp:
//
//   - A destination that is a directory, or a link to one, takes the file
//     under the last name of the path that the person typed. No name of the
//     sandbox is used.
//   - A destination that is a file is replaced, whole or not at all.
//   - A destination that is a link, dangling or not, is replaced by the file
//     itself. The copy is written beside the destination and renamed over
//     it, so nothing is written through the link.
func oneFileOut(ctx context.Context, c *client.Client, id, from, to string, lim copyLimits) error {
	one, p := pace(ctx, lim.stall)
	defer p.done()
	body, err := c.ReadFile(one, id, from)
	if err != nil {
		if p.late.Load() {
			return fmt.Errorf("nothing of %s of the sandbox arrived for %v", shown(from), lim.stall)
		}
		return fmt.Errorf("reading %s of the sandbox: %s", shown(from), fromSandbox(err))
	}
	defer body.Close()
	// The last name of the path that the person typed, for a destination
	// that is a directory. os.Stat and not os.Lstat: a link that the person
	// made to a directory is that directory.
	if st, serr := os.Stat(to); serr == nil && st.IsDir() {
		to = filepath.Join(to, filepath.Base(from))
	}
	// Beside the destination and then renamed, so a copy that is cut short
	// never leaves half a file under the real name, and a link that is there
	// is replaced and not written through.
	var name [8]byte
	rand.Read(name[:])
	tmpName := filepath.Join(filepath.Dir(to), ".boxfork-cp-"+hex.EncodeToString(name[:]))
	tmp, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, modeFor(body.Mode))
	if err != nil {
		return err
	}
	defer os.Remove(tmpName)
	n, cerr := io.Copy(tmp, io.LimitReader(ticking{body, p.beat}, lim.bytes+1))
	if err := tmp.Close(); cerr == nil {
		cerr = err
	}
	switch {
	case cerr != nil && p.late.Load():
		return fmt.Errorf("%s of the sandbox stopped after %d bytes, and nothing more arrived for %v", shown(from), n, lim.stall)
	case cerr != nil:
		return fmt.Errorf("copying %s of the sandbox: %s", shown(from), shown(cerr.Error()))
	case n > lim.bytes:
		return fmt.Errorf("%s of the sandbox is above %s, which is the most that one copy writes", shown(from), inUnits(lim.bytes))
	case body.Size >= 0 && n != body.Size:
		return fmt.Errorf("the copy of %s was cut short: %d of %d bytes arrived", shown(from), n, body.Size)
	}
	return os.Rename(tmpName, to)
}

// stop ends the copy. What was written stays where it is, and the message
// says that it is not the whole work: the person must know that before they
// read it.
func (t *treeOut) stop(format string, args ...any) error {
	return fmt.Errorf("the sandbox stopped this copy, so the copy is not complete: "+format, args...)
}

// note keeps the first few names for a message.
func (t *treeOut) note(list *[]string, name string) {
	if len(*list) < sayAtMost {
		*list = append(*list, shown(name))
	}
}

// oneName reports whether a name of a listing is the name of one file in one
// directory. Everything else is the sandbox naming a place of its own
// choosing: ".." is the directory above the work, "a/b" is a path and not a
// name, and an empty name and "." are the directory itself, which is how a
// listing names itself again and again.
//
// A name that is refused stops the copy. It is never cleaned into a name
// that is accepted: a copy that cannot be made as it was asked for is a
// copy that the person did not ask for.
func oneName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\x00") {
		return false
	}
	// And it must be usable as one element of a path of this machine:
	// filepath.IsLocal refuses a name that is absolute or that walks up, and
	// on Windows it also refuses the names that the system reserves.
	return filepath.IsLocal(name) && filepath.Base(name) == name
}

// modeOf is the mode of a file that comes out of a sandbox. The sandbox
// chooses one bit, whether the file is a program, and nothing else: no
// set-uid bit, no set-gid bit and no sticky bit can arrive, and no owner and
// no time of the sandbox is used.
func modeOf(mode string) os.FileMode {
	if m, err := strconv.ParseUint(mode, 8, 32); err == nil {
		return modeFor(uint32(m))
	}
	return fileMode
}

// modeFor is the same choice, from the permission bits that the daemon
// reported for one file.
func modeFor(bits uint32) os.FileMode {
	if bits&0o111 != 0 {
		return exeMode
	}
	return fileMode
}

// inUnits gives a number of bytes in the unit that a person reads.
func inUnits(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%d GiB", n>>30)
	case n >= 1<<20:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// sayCopyOut writes what did not come back and what the person must know
// before they read what did. The line that names the sandbox and the
// directory belongs to the command, which says it in its own words.
func sayCopyOut(w io.Writer, sum copySummary, lim copyLimits) {
	if sum.skipped > 0 {
		fmt.Fprintf(w, "boxfork: %d entries did not come back%s: a symlink, a device, a pipe and a socket go nowhere\n",
			sum.skipped, named(sum.left))
	}
	if sum.git > 0 {
		fmt.Fprintf(w, "boxfork: %d git repositories did not come back%s: git on this machine runs the programs that a config and a hook of the sandbox name; --with-git brings them out\n",
			sum.git, named(sum.gitAt))
	}
	if sum.head > 0 {
		fmt.Fprintf(w, "boxfork: %d entries named HEAD did not come back%s: git takes a directory that holds a HEAD for a repository, and it runs the programs that the config of one names; --with-git brings them out\n",
			sum.head, named(sum.headAt))
	}
	if lim.git && sum.gitBack {
		fmt.Fprint(w, "boxfork: --with-git brought the git repositories out of the sandbox: read the config and the hooks of each one before you run git in that directory, because git runs the programs they name\n")
	}
}

// named gives the first few names of a list, for a message.
func named(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return " (" + strings.Join(list, ", ") + ")"
}

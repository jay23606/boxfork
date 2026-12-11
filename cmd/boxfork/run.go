package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"boxfork/internal/client"
	"boxfork/internal/sandbox"
)

// boxfork run is the one command that puts a coding agent, or any other
// program, in a fresh sandbox with a copy of the person's project, lets the
// person talk to it, and says at the end where the work is.
//
// It adds nothing to the daemon. A run is the commands that exist, in one
// order: create a sandbox, run a setup line in it, keep the result as a
// snapshot, copy the project in, open a session for the program, and copy
// the work back. Decision 25 in docs/decisions.md gives the reason for each
// part.
//
// Three things are worth knowing before you read on:
//
//   - A recipe is a preset of the flags --image, --setup and the program on
//     the line. It is a name for an image, a line that installs a program,
//     the program itself and the environment variables that program usually
//     needs. recipes below is the whole table.
//   - The snapshot of the setup is the cache. The first run of a recipe
//     installs the program and keeps the result; each run after it creates
//     its sandbox from that snapshot and installs nothing. The cache is
//     found by the metadata of the snapshot, never by a name, so a snapshot
//     that a person made is never taken for it.
//   - A value of --env goes into one request only: the one that starts the
//     program. It is never in the request that creates the sandbox, never in
//     the setup, never in the snapshot or its metadata, and never in what
//     the daemon writes down. secrets below says what that costs.

// recipe is a name for a program that a person runs in a sandbox.
type recipe struct {
	// name is what a person writes on the line.
	name string
	// about is the program, for the help text and for a message.
	about string
	// image is the image to start from. It must hold git and the
	// certificates of the authorities, because an agent uses both.
	image string
	// setup is one line of shell that installs the program.
	setup string
	// argv is the program and the arguments it always gets.
	argv []string
	// keys are the environment variables the program usually needs. They are
	// used for one hint on the error output. A value of one of them reaches
	// the sandbox only when --env names it.
	keys []string
}

// recipes is the whole table of recipes. Each one was proven: the setup line
// ran in a sandbox under gVisor and the program then gave its version. Both
// images hold git, curl and the certificates of the authorities already,
// because the image of Node.js is built on the image of the build tools.
var recipes = []recipe{{
	name:  "claude",
	about: "Claude Code",
	image: "node:22",
	setup: "npm install -g @anthropic-ai/claude-code@latest",
	argv:  []string{"claude"},
	keys:  []string{"ANTHROPIC_API_KEY"},
}, {
	name:  "codex",
	about: "the OpenAI Codex CLI",
	image: "node:22",
	setup: "npm install -g @openai/codex@latest",
	argv:  []string{"codex"},
	keys:  []string{"OPENAI_API_KEY"},
}}

func recipeNames() string {
	names := make([]string, 0, len(recipes))
	for _, r := range recipes {
		names = append(names, r.name)
	}
	return strings.Join(names, ", ")
}

// The metadata that marks the snapshot of a setup. The cache is found by
// these keys, and not by the id or a name of the snapshot: a person who
// gives a snapshot of their own the same name does not get it in the place
// of the cache, and a person who deletes it loses nothing but the time of
// one setup.
const (
	// cacheKey holds a hash of the image and the setup line. Two runs share
	// a cache exactly when both are the same.
	cacheKey = "boxfork.run.setup"
	// cacheRecipe holds the name of the recipe, for a person who reads
	// "boxfork snapshots --json". A run of --image with --setup leaves it
	// out.
	cacheRecipe = "boxfork.run.recipe"
)

// cacheMark is the hash of an image and a setup line.
func cacheMark(image, setup string) string {
	sum := sha256.Sum256([]byte(image + "\n" + setup))
	return hex.EncodeToString(sum[:12])
}

// spec is one run: where the sandbox starts from, what installs the program,
// and the program itself.
type spec struct {
	recipe string
	image  string
	setup  string
	argv   []string
	keys   []string
}

// readSpec turns the line into a spec. A recipe is a preset of the flags, so
// the two forms end in the same place.
func readSpec(args []string) (spec, error) {
	byFlags := opt.image != "" || opt.setup != ""
	switch {
	case byFlags && opt.image == "":
		return spec{}, errors.New("--setup needs --image: the image the setup line runs in")
	case byFlags && len(args) == 0:
		return spec{}, errors.New("--image and --setup have no program to run; write the program after --, as in: boxfork run --image python:3.12 -- python3")
	case byFlags:
		return spec{image: opt.image, setup: opt.setup, argv: args}, nil
	case len(args) == 0:
		return spec{}, fmt.Errorf("missing the recipe to run (%s), or --image with the program after --", recipeNames())
	}
	for _, r := range recipes {
		if r.name == args[0] {
			return spec{recipe: r.name, image: r.image, setup: r.setup, argv: append(append([]string{}, r.argv...), args[1:]...), keys: r.keys}, nil
		}
	}
	return spec{}, fmt.Errorf("%q is not a recipe; the recipes are %s, and --image with --setup runs any other program", args[0], recipeNames())
}

// secrets reads the --env flags of one run.
//
// Nothing of the person's environment reaches the sandbox unless the person
// names it. --env NAME passes the variable NAME of this environment, and
// --env NAME=value passes that value.
//
// A value here goes into the request that starts the program and nowhere
// else. That is the whole rule, and it is what makes the other parts of a
// run safe to keep: the snapshot of the setup is shared by every later run
// of the same recipe, the state file of the daemon outlives the sandbox, and
// both are written where a person can read them. A value that is only in the
// session is in the memory of one process of the daemon and in the
// environment of one program.
type secrets struct {
	// env is each variable to pass, by its name.
	env map[string]string
	// n is how many --env flags the line gave so far, so a message can name
	// one of them without a word of its argument.
	n int
	// refused says that a flag was refused. Set wrote the message itself,
	// and the command stops before anything starts.
	refused bool
}

func (s *secrets) String() string { return "" }

// Set reads one --env flag. No message holds any part of the argument: a
// message goes to the error output, which a person copies into a bug report.
func (s *secrets) Set(v string) error {
	s.n++
	name, value, given := strings.Cut(v, "=")
	switch {
	case !isEnvName(name):
		return s.no("the %s --env is not NAME and not NAME=value; a name is a letter or _ and then letters, digits or _")
	case !given:
		found, ok := os.LookupEnv(name)
		if !ok {
			return s.no("the variable that the %s --env names is not set in this environment; give the value as NAME=value, or set the variable")
		}
		value = found
	}
	s.env[name] = value
	return nil
}

// no refuses one --env and names it by its position. The message says why it
// names a position: a person who counts their flags to find the name of the
// variable reads the reason for the counting.
//
// Not a word of the argument is in the message. "--env $KEY" with the name
// forgotten is the case that matters: a shell then puts the whole value
// where the name belongs. A token of GitHub, of Hugging Face, of npm and of
// Stripe is letters, digits and _, which is the form of a name, so a check
// of the form does not tell such a value from a name.
//
// The flag package gets no error of its own, because it puts the whole
// argument in the message it writes. runCommand reads refused and stops the
// command with the status of a wrong line.
func (s *secrets) no(format string) error {
	fmt.Fprintf(os.Stderr, "boxfork: "+format+"; nothing of the argument is printed here, because such an argument can hold a secret\n", ordinal(s.n))
	s.refused = true
	return nil
}

// ordinal names a position in words, for a message about one flag of a line.
func ordinal(n int) string {
	words := []string{"first", "second", "third", "fourth", "fifth", "sixth", "seventh", "eighth", "ninth", "tenth"}
	if n >= 1 && n <= len(words) {
		return words[n-1]
	}
	return fmt.Sprintf("number %d", n)
}

// isEnvName reports whether a name is the name of an environment variable:
// a letter or _ followed by letters, digits or _, as a shell has it.
func isEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// missingKeys are the variables of a recipe that the person did not give.
func missingKeys(sp spec, env map[string]string) []string {
	var missing []string
	for _, k := range sp.keys {
		if _, ok := env[k]; !ok {
			missing = append(missing, k)
		}
	}
	return missing
}

// findCache is the newest snapshot that marks this image and setup line, or
// an empty string when there is none.
func findCache(ctx context.Context, c *client.Client, mark string) (string, error) {
	list, err := c.ListSnapshots(ctx)
	if err != nil {
		return "", err
	}
	best := sandbox.Snapshot{}
	for _, s := range list {
		if s.Temporary || s.Metadata[cacheKey] != mark {
			continue
		}
		if best.ID == "" || s.CreatedAt.After(best.CreatedAt) {
			best = s
		}
	}
	return best.ID, nil
}

// where the project goes in the sandbox, and where the program starts.
const workDir = "/work"

// runTimeout is the life that a run asks for when the person gave no
// --timeout. A person who talks to an agent needs hours, and the default of
// a daemon is five minutes; a default of its own for this one command is
// the smaller cost (decision 15 keeps one default for one thing).
const runTimeout = 4 * time.Hour

// longestLife is the longest life a daemon permits, read out of its refusal
// of a timeout that is above it: "timeout 4h0m0s is over this host's limit
// of 30m0s" (timeout in internal/sandbox/manager.go).
//
// No field of the API says it, and this feature does not change the HTTP API
// (CONTRIBUTING.md). A refusal that cannot be read this way is passed on to
// the person as it is, so a daemon whose message changes costs the run its
// four hours and nothing else.
func longestLife(err error) (time.Duration, bool) {
	var e *client.Error
	if !errors.As(err, &e) || e.Code != "invalid_request" {
		return 0, false
	}
	_, after, ok := strings.Cut(e.Message, "limit of ")
	if !ok {
		return 0, false
	}
	most, perr := time.ParseDuration(strings.TrimSpace(after))
	if perr != nil || most <= 0 {
		return 0, false
	}
	return most, true
}

// Copying a project is one request for each file, as boxfork cp is. A very
// large directory is thus slow, and a person who gave the wrong directory
// must not wait for it with no end in sight. These bounds refuse such a
// directory before the first file goes.
const (
	maxCopyFiles = 10000
	maxCopyBytes = 1 << 30
)

// treeFile is one file to copy.
type treeFile struct {
	// rel is the place of the file below the directory of the walk, with
	// forward slashes. It is the name that the copy opens, through the
	// handle on that directory, and the place the file takes in the sandbox.
	rel  string
	mode uint32
	size int64
}

// tree is what a walk of a directory found.
type tree struct {
	// dir is the directory of the walk, resolved. Each file below is opened
	// through a handle on it and never by its path again.
	dir   string
	files []treeFile
	bytes int64
	// skipped counts what has no bytes to copy: a symlink, a socket, a
	// named pipe or a device.
	skipped int
}

// tooLarge is a directory that is above a bound of the copy. It is a type of
// its own because each command names other flags for a smaller copy, and a
// message that names a flag of another command helps nobody.
type tooLarge struct{ msg string }

func (t *tooLarge) Error() string { return t.msg }

// walkTree lists the files of a directory. It stops at maxFiles and at
// maxBytes, so that a directory of a million files is a message and not a
// wait.
//
// A symlink is not followed and not copied. The copy of boxfork carries the
// bytes of a file, and a link that points outside the directory is also the
// way a file the person did not mean to send gets in: a link to
// ~/.ssh/id_rsa in the project would put that key in the sandbox. So the
// link is left behind and counted, and the file it names stays where it is.
func walkTree(dir string, maxFiles int, maxBytes int64) (tree, error) {
	t := tree{dir: dir}
	stop := errors.New("stop")
	var bound error
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type() != 0 {
			t.skipped++
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		t.files = append(t.files, treeFile{rel: filepath.ToSlash(rel), mode: uint32(info.Mode().Perm()), size: info.Size()})
		t.bytes += info.Size()
		switch {
		case len(t.files) > maxFiles:
			bound = &tooLarge{fmt.Sprintf("%s holds more than %d files, which is more than boxfork copies into a sandbox", dir, maxFiles)}
			return stop
		case t.bytes > maxBytes:
			bound = &tooLarge{fmt.Sprintf("%s holds more than %d MiB, which is more than boxfork copies into a sandbox", dir, maxBytes>>20)}
			return stop
		}
		return nil
	})
	if bound != nil {
		return tree{}, bound
	}
	if err != nil {
		return tree{}, fmt.Errorf("reading %s: %w", dir, err)
	}
	// In the order of the walk the files of one directory are together,
	// which is the order a person reads.
	sort.Slice(t.files, func(i, j int) bool { return t.files[i].rel < t.files[j].rel })
	return t, nil
}

// copyIn copies the files of a walk into a sandbox, one file at a time,
// with the file copy that boxfork cp uses. The helper makes the directories
// of each path, so an empty directory of the project is not in the sandbox.
//
// Every file goes through one handle on the project, which os.Root opens on
// the directory of the walk. A name below it is thus a name below it: no
// path of this machine is used again after the walk.
func copyIn(ctx context.Context, c *client.Client, id, to string, t tree) error {
	if len(t.files) == 0 {
		return nil
	}
	root, err := os.OpenRoot(t.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range t.files {
		src, err := openInProject(root, f)
		if err != nil {
			return err
		}
		_, err = c.WriteFile(ctx, id, to+"/"+f.rel, f.mode, src)
		src.Close()
		if err != nil {
			return fmt.Errorf("copying %s: %s", f.rel, fromSandbox(err))
		}
	}
	return nil
}

// openInProject opens one file that the walk found, and refuses it where it
// is no longer that file.
//
// The walk and this open are far apart: on a first run the create, the setup
// and the snapshot are between them, which is minutes. Another program of
// the person can put a link in the place of a file in that time: a checkout
// of another branch does it, and so does a build tool that links into a
// store. The bytes of the file that such a link names must not go into the
// sandbox, where an agent with the network reads them.
//
// Three rules make that impossible:
//
//   - os.Root refuses each component of the path that leads out of the
//     project, so a link to a directory outside it is an error and not a
//     read.
//   - O_NONBLOCK, and the check of the type below, mean that a named pipe in
//     the place of the file does not hold this command with no end. Every
//     signal of a run is caught, so only SIGKILL would end such a wait.
//   - The open file must be the file that the name is, read without
//     following a link. A link that points inside the project is refused
//     this way too, because the name and the open file are then two files.
func openInProject(root *os.Root, f treeFile) (*os.File, error) {
	src, err := root.OpenFile(f.rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("opening %s of the project: %w", f.rel, err)
	}
	byName, err := root.Lstat(f.rel)
	if err == nil {
		var open fs.FileInfo
		open, err = src.Stat()
		switch {
		case err != nil:
		case !open.Mode().IsRegular():
			err = fmt.Errorf("it is %s now, and the copy carries the bytes of a regular file", open.Mode().String())
		case !os.SameFile(byName, open):
			err = errors.New("the name is a link now, and the copy follows no link")
		}
	}
	if err != nil {
		src.Close()
		return nil, fmt.Errorf("%s of the project changed while the copy ran: %w", f.rel, err)
	}
	return src, nil
}

// emptyDir makes sure a directory for --out can take the work. It is
// checked before the run starts: a person must learn of it before the
// program spends an hour in the sandbox.
func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("%s is not empty; --out writes the work of the sandbox into a directory of its own", dir)
	}
	return nil
}

// runRun carries out boxfork run. The order of its parts is the design:
// everything that can be refused is refused before a sandbox exists, the
// setup runs before the project is copied so that no project is in the
// cache, and the end of the program is not the end of the command.
func runRun(ctx context.Context, c *client.Client, args []string, _ bool) error {
	sp, err := readSpec(args)
	if err != nil {
		return err
	}
	// Before anything is copied or made: a run copies the project into
	// /work of a sandbox made from an image and starts the program there,
	// and a sandbox of the process isolation mode has no image and writes
	// only in its own folder.
	info, err := c.Info(ctx)
	if err != nil {
		return err
	}
	if info.Isolation == sandbox.IsolationProcess {
		return errors.New("boxfork run does not work with a daemon in the process isolation mode: a run copies the project into /work of a sandbox made from an image, and in that mode a sandbox has no image of its own and writes only in its own folder. Make a sandbox with boxfork create, copy the project into the folder that boxfork ls shows as its WORKDIR with boxfork cp, and start the program with boxfork exec or boxfork shell")
	}
	// A closed output must not end this command: the clean-up of this
	// function is what removes the sandbox that the run made, and a sandbox
	// that is left behind holds a copy of the person's project. The Go
	// runtime ends a program that writes to a closed standard output or
	// error output, which "boxfork run ... | head -1" makes; ignored, the
	// write fails with an error instead and each way out of this function
	// runs.
	signal.Ignore(syscall.SIGPIPE)
	// Before anything exists. A directory that holds something, or a project
	// that cannot be read, must not cost the person a setup first.
	if opt.out != "" {
		if err := emptyDir(opt.out); err != nil {
			return err
		}
	}
	var project tree
	from := ""
	if !opt.noCopy {
		if from, err = projectDir(); err != nil {
			return err
		}
		if project, err = walkTree(from, maxCopyFiles, maxCopyBytes); err != nil {
			var big *tooLarge
			if errors.As(err, &big) {
				return fmt.Errorf("%w; give a smaller directory with --dir, or --no-copy to copy nothing", err)
			}
			return err
		}
	}
	// The kind of session, which also says what a flag must not ask for.
	shell := client.ShellOptions{Argv: sp.argv, Env: opt.pass.env}
	if !opt.noCopy {
		shell.Cwd = workDir
	}
	own, err := askedTerminal(&shell)
	if err != nil {
		return err
	}
	if missing := missingKeys(sp, opt.pass.env); len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "boxfork: %s is not given to the sandbox; pass it with --env %s if %s needs it, or let the program ask for its own login\n",
			strings.Join(missing, " and "), missing[0], sp.about())
	}

	// A sandbox from the cache of this setup, or from the image.
	mark := cacheMark(sp.image, sp.setup)
	create := client.CreateOptions{
		Image: sp.image, GPU: opt.gpu, CPUs: opt.cpus, MemoryMB: opt.memoryMB,
		TimeoutSeconds: secondsPtr(parsed, "timeout", opt.timeout),
	}
	// The timeout of the sandbox ends the session and the program with it,
	// and the default of a daemon is five minutes, which is nothing for a
	// person who talks to an agent. So a run that was given no --timeout
	// asks for hours of its own.
	ownTimeout := create.TimeoutSeconds == nil
	if ownTimeout {
		seconds := runTimeout.Seconds()
		create.TimeoutSeconds = &seconds
	}
	if opt.noNetwork {
		off := false
		create.Network = &off
	}
	cached := ""
	if sp.setup != "" && !opt.fresh {
		if cached, err = findCache(ctx, c, mark); err != nil {
			return err
		}
		if cached != "" {
			create.Image, create.Snapshot = "", cached
		}
	}
	sb, err := c.Create(ctx, create)
	if err != nil && ownTimeout {
		// A daemon can permit less than a run asks for. The most it permits
		// is better than no sandbox at all, so the run asks for that and
		// says so. A timeout that the person gave is never made smaller:
		// the refusal of the daemon is then the answer.
		if most, ok := longestLife(err); ok {
			fmt.Fprintf(os.Stderr, "boxfork: this daemon permits a sandbox of at most %v, so this run asks for that and not for %v\n", most, runTimeout)
			seconds := most.Seconds()
			create.TimeoutSeconds = &seconds
			sb, err = c.Create(ctx, create)
		}
	}
	if err != nil && create.Snapshot != "" {
		// The cache of this setup is there and no sandbox starts from it.
		// The person has two ways out and must not look for them.
		return fmt.Errorf("the sandbox could not be started from the cache of this setup, the snapshot %s: %w\nboxfork: --fresh does the setup again and keeps a new cache, and boxfork rmsnapshot %s removes this one",
			create.Snapshot, err, create.Snapshot)
	}
	if err != nil {
		return err
	}
	// From here a sandbox exists. keepSandbox and keepSnapshot say what this
	// run leaves behind, and both start false: a run that fails before the
	// program started leaves nothing at all. A signal is one of those
	// failures, and its context is already done, so the cleanup gets one of
	// its own.
	keepSandbox, keepSnapshot, snapshot := false, false, ""
	defer func() {
		if keepSandbox && (keepSnapshot || snapshot == "") {
			return
		}
		away, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if !keepSandbox {
			if err := c.Kill(away, sb.ID); err != nil {
				fmt.Fprintf(os.Stderr, "boxfork: the sandbox %s of this run could not be removed and is left to expire: %s\n", sb.ID, fromSandbox(err))
			}
		}
		// After the sandbox, because the daemon refuses to delete a snapshot
		// that a sandbox was created from.
		if snapshot != "" && !keepSnapshot {
			if err := c.DeleteSnapshot(away, snapshot); err != nil {
				fmt.Fprintf(os.Stderr, "boxfork: the snapshot %s of this run could not be deleted: %s\n", snapshot, fromSandbox(err))
			}
		}
	}()

	if sp.setup != "" && cached == "" {
		if err := doSetup(ctx, c, sb.ID, sp.setup); err != nil {
			return err
		}
		// The snapshot is the cache, and it is taken before the project is
		// copied: the cache holds the program and nothing of the person's
		// work. A signal must not leave half of one, so the call keeps a
		// context of its own and the id is known the moment it answers.
		marks := map[string]string{cacheKey: mark}
		if sp.recipe != "" {
			marks[cacheRecipe] = sp.recipe
		}
		away, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		snap, serr := c.Snapshot(away, sb.ID, marks)
		cancel()
		if serr != nil {
			return fmt.Errorf("keeping the setup as a snapshot: %w", serr)
		}
		// The setup finished, so the cache is whole and the next run of this
		// recipe uses it. It stays even where the rest of this run fails.
		snapshot, keepSnapshot = snap.ID, true
		fmt.Fprintf(os.Stderr, "boxfork: the setup is kept as the snapshot %s, which the next run of it starts from\n", snap.ID)
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	if !opt.noCopy {
		left := ""
		if project.skipped > 0 {
			left = fmt.Sprintf("; %d entries are not copied, because a symlink, a device, a pipe and a socket go nowhere", project.skipped)
		}
		fmt.Fprintf(os.Stderr, "boxfork: copying %s to %s of %s: %d files, %d KiB%s\n",
			from, workDir, sb.ID, len(project.files), (project.bytes+1023)/1024, left)
		// The directory itself, before the files. The copy is one request
		// for each file and the helper makes the directories of a path that
		// arrives, so a project with no file would leave the sandbox with no
		// /work at all and the session asks to start there.
		if err := c.Mkdir(ctx, sb.ID, workDir); err != nil {
			return fmt.Errorf("making %s in the sandbox: %s", workDir, fromSandbox(err))
		}
		if err := copyIn(ctx, c, sb.ID, workDir, project); err != nil {
			return err
		}
	}

	// The program. Its status is the status of this command, and the end of
	// it is not the end of this command: the work must come back and the
	// person must learn where the sandbox is.
	ran := session(ctx, c, sb.ID, shell, attach{in: os.Stdin, raw: own && *shell.TTY, report: true})
	var status exitError
	if ran != nil && !errors.As(ran, &status) {
		var refused notOpened
		if errors.As(ran, &refused) {
			// The daemon never opened the session, so the program never
			// started and nothing of it is in the sandbox. Decision 25: a
			// run that fails before the program started leaves nothing, so
			// the sandbox goes, with --rm and without it.
			if isUnsupported(ran) {
				// And this address holds no session at all, so no run here
				// can ever use the snapshot of this setup either.
				keepSnapshot = false
				return fmt.Errorf("%w\nboxfork: nothing of this run is left here, because a run is a session and this address holds none", ran)
			}
			// The snapshot of a setup that finished is a whole cache, and
			// the next run of the same setup uses it.
			return fmt.Errorf("the session of the program was refused: %w", ran)
		}
		// The program never ended by itself: the session was cut short, or
		// this program was asked to stop. The work is in the sandbox, and
		// the work is what matters, so the sandbox is kept and neither
		// --out nor --rm runs. The person decides what to do with it.
		keepSandbox = true
		// Nothing came out: --out does not run for a program that did
		// not end by itself.
		sayKept(ctx, c, sb, !opt.noCopy, false, "the program did not end by itself, so the sandbox is kept", "")
		return ran
	}
	if own && *shell.TTY {
		// The program had the terminal and left it as it pleased: on the
		// alternate screen, with the text concealed, or with the cursor in
		// the middle of a line. The lines below are the ones the person
		// needs, so the terminal goes back to the ordinary screen with no
		// attributes set, and to the start of a line.
		fmt.Fprint(os.Stderr, "\x1b[?1049l\x1b[0m\r\n")
	}

	// stayed says that work of the agent is in the sandbox only. Nothing
	// removes the sandbox then, whatever --rm says: decision 25 says that
	// the command never destroys work, and a git repository, a HEAD or a
	// symlink that the copy left behind is work that only the sandbox holds.
	//
	// inWork says that /work of the sandbox holds the work, which is what
	// the command that gets it reads. The project went there, or a copy out
	// read it: with --no-copy and no copy out, boxfork made no /work, and
	// the end then offers a terminal in the place of that command.
	stayed, withGit, inWork := false, false, !opt.noCopy
	if opt.out != "" {
		lim := copyBounds()
		lim.git = opt.withGit
		sum, err := copyOut(ctx, c, sb.ID, workDir, opt.out, lim)
		if err != nil {
			// The work did not come out, or not all of it, so it is in the
			// sandbox: --rm must not take it away now.
			keepSandbox = true
			sayKept(ctx, c, sb, !opt.noCopy, sum.gitStayed(), "the work could not come back, so the sandbox is kept", opt.out)
			return err
		}
		fmt.Fprintf(os.Stderr, "boxfork: the work of %s is in %s: %d files, %d KiB\n", sb.ID, opt.out, sum.files, (sum.bytes+1023)/1024)
		sayCopyOut(os.Stderr, sum, lim)
		// The copy read /work, so /work is there whatever --no-copy says.
		stayed, withGit, inWork = sum.gitStayed() || sum.skipped > 0, sum.gitStayed(), true
	}
	if opt.rm && !stayed {
		// The kill is here, and not in the cleanup above, because a kill
		// that the person asked for is a failure of the command when it
		// does not work.
		keepSandbox = true
		away, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := c.Kill(away, sb.ID); err != nil {
			return fmt.Errorf("removing the sandbox %s: %w", sb.ID, err)
		}
		fmt.Fprintf(os.Stderr, "boxfork: the sandbox %s is removed\n", sb.ID)
		return ran
	}
	keepSandbox = true
	why := "the sandbox is kept"
	if stayed {
		why = "the lines above say what did not come back, so the sandbox is kept and --rm did not remove it"
	}
	sayKept(ctx, c, sb, inWork, withGit, why, opt.out)
	return ran
}

// sayKept says where the work is, how to get it and how to get rid of the
// sandbox. It goes to the error output: the output of the command belongs
// to the program that ran.
//
// alsoAt is the directory of this machine that already holds the work of a
// run, or an empty string when the work is in the sandbox only. withGit says
// that a git repository stayed in the sandbox, so the command that gets the
// work must carry the flag that brings one out.
func sayKept(ctx context.Context, c *client.Client, sb sandbox.Sandbox, copied, withGit bool, why, alsoAt string) {
	// The sandbox is looked at before the person is told that it is there.
	// A session that ends with no status of the program most often ends
	// because the sandbox passed its timeout, and the daemon has removed
	// the sandbox by then: a message that names it, with two commands that
	// answer "no sandbox with that id", is worse than no message.
	look, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	now, err := c.Get(look, sb.ID)
	var e *client.Error
	switch {
	case errors.As(err, &e) && e.NotFound():
		// The daemon has no record of it.
	case err == nil && now.ExpiresAt != nil && !now.ExpiresAt.After(time.Now()):
		// The record is there and its timeout has passed. The sweep of the
		// daemon takes such a sandbox away within a second, so a command
		// that names it would answer that there is no sandbox with that id.
	default:
		if err == nil {
			sb = now
		}
		when := "it never ends by itself"
		if left := expires(sb); left != "never" {
			when = "it goes " + left
		}
		sayWhere(sb, copied, withGit, why, when)
		return
	}
	fmt.Fprintf(os.Stderr, "boxfork: %s is gone: its timeout passed, or somebody removed it\n", sb.ID)
	if alsoAt != "" {
		fmt.Fprintf(os.Stderr, "boxfork:   what came out of it is in %s\n", alsoAt)
		return
	}
	fmt.Fprintf(os.Stderr, "boxfork:   the work that was in %s is gone with the sandbox; --out copies the work out while the sandbox is there\n", workDir)
}

// sayWhere writes the lines of a sandbox that is there.
//
// Each line is a command that runs as it is printed: the person copies it
// into the shell. So each line carries the address of this run, and each id
// and each path is quoted for the shell. The key is the one thing that is
// never printed, because a person reads these lines off a terminal whose
// output is often kept.
//
// The command that gets the work is boxfork cp, which copies the tree with
// the rules of copyout.go. A tar of the sandbox through a pipe into the tar
// of the person is not offered: tar in the sandbox is whatever the program
// made it, and the tar of the person then makes the links, the pipes and
// the devices that this copy leaves behind.
func sayWhere(sb sandbox.Sandbox, copied, withGit bool, why, when string) {
	at, needKey := address()
	if copied {
		// The copy left a git repository in the sandbox, so the command that
		// gets the work asks for it here: without the flag it would leave
		// the repository there a second time.
		cp := at
		if withGit {
			cp += " --with-git"
		}
		fmt.Fprintf(os.Stderr, "boxfork: %s: %s, with the work in %s, and %s\n", why, sb.ID, workDir, when)
		fmt.Fprintf(os.Stderr, "boxfork:   get the work:  boxfork cp%s %s %s\n",
			cp, shellArg(sb.ID+":"+workDir), shellArg("work-"+sb.ID))
	} else {
		// Without a copy there is no /work to take, and the command that
		// reads it would fail as it is printed.
		fmt.Fprintf(os.Stderr, "boxfork: %s: %s, and %s\n", why, sb.ID, when)
		fmt.Fprintf(os.Stderr, "boxfork:   look inside:   boxfork shell%s %s\n", at, shellArg(sb.ID))
	}
	fmt.Fprintf(os.Stderr, "boxfork:   remove it:     boxfork kill%s %s\n", at, shellArg(sb.ID))
	if needKey {
		fmt.Fprintln(os.Stderr, "boxfork:   each line needs the same --key as this run, which is not printed here")
	}
}

// address is the part of a printed command that sends it to the daemon of
// this run, and whether that run was given a key of its own.
//
// Without --url the lines reach the same daemon as this run does:
// $BOXFORK_URL, or the daemon of this machine. With --url they must carry
// it, or they go to another daemon and answer that there is no sandbox with
// that id.
func address() (flags string, needsKey bool) {
	if parsed == nil {
		return "", false
	}
	url := ""
	parsed.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "url":
			url = f.Value.String()
		case "key":
			needsKey = true
		}
	})
	if url != "" {
		flags = " --url " + shellArg(url)
	}
	return flags, needsKey
}

// shellArg makes one argument of a printed command safe for a shell. An id
// of a sandbox needs no quotes, and a path or an address that the person
// gave can need them.
func shellArg(s string) string {
	if s != "" && !strings.ContainsFunc(s, needsQuote) {
		return s
	}
	// One pair of single quotes, with each single quote of the text closed,
	// escaped and opened again: inside them a shell reads every other byte
	// as it is.
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func needsQuote(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	case strings.ContainsRune("_./:=-+@", r):
		return false
	}
	return true
}

// doSetup runs the setup line and shows its output to the person, as
// boxfork exec does. The output goes to the error output: what the program
// of the run writes is the output of this command.
func doSetup(ctx context.Context, c *client.Client, id, line string) error {
	fmt.Fprintf(os.Stderr, "boxfork: setting %s up, one time for this image and setup line\n", id)
	exit, err := c.ExecStream(ctx, id, client.ExecOptions{Cmd: line}, func(ev client.Event) {
		switch ev.Type {
		case "stdout", "stderr":
			os.Stderr.Write(ev.Data)
		}
	})
	switch {
	case err != nil:
		return fmt.Errorf("the setup could not be run: %w", err)
	case exit.Error != "":
		// The text of the daemon holds a path, and that path came from the
		// sandbox: shown, its control characters cannot move the cursor.
		return errors.New("the setup could not be started: " + shown(exit.Error))
	case exit.TimedOut:
		return errors.New("the setup was killed when its timeout ran out")
	case exit.Signal != "":
		return errors.New("the setup was ended by signal " + shown(exit.Signal))
	case exit.ExitCode != nil && *exit.ExitCode != 0:
		return fmt.Errorf("the setup ended with status %d, so nothing of it is kept; correct the setup line and run it again", *exit.ExitCode)
	}
	return nil
}

// projectDir is the directory to copy: --dir, or this directory.
func projectDir() (string, error) {
	dir := opt.dir
	if dir == "" {
		here, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = here
	}
	return resolvedDir(dir)
}

// resolvedDir is one directory of this machine, by the name the person gave
// it, as the directory to copy.
//
// The name is resolved one time, at the top: a person who writes --dir
// link, or who changed into a directory through a link, means the directory
// that the link points at. os.Getwd gives the name of the link back, because
// the shell keeps it in $PWD, and filepath.WalkDir does not follow a link at
// the root of a walk, so without this the walk finds nothing at all.
//
// A link inside the project stays a link that is not followed. That rule
// keeps a file the person did not mean to send out of the sandbox; this one
// is about the project itself, which the person named.
func resolvedDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory; --dir names the project to copy", abs)
	}
	return real, nil
}

// isUnsupported reports whether the daemon said it holds no session at all,
// which is what a control service and a cluster on Kubernetes say.
func isUnsupported(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Code == "unsupported"
}

// about is the program of a spec, in words for a message.
func (s spec) about() string {
	for _, r := range recipes {
		if r.name == s.recipe {
			return r.about
		}
	}
	if len(s.argv) > 0 {
		return s.argv[0]
	}
	return "the program"
}

package main

import (
	"strings"
	"testing"

	"boxfork/internal/sandbox"
)

// The test engine's session is a scripted program: it echoes what is typed
// and ends on the line "exit <code>". So a run whose input is that line
// shows what a person sees at the end of a program: the output, the status
// and the lines that say where the work is.

// The first run of an image and a setup line does the setup, keeps the
// result as a snapshot of its own, starts the program, and gives the
// program's status.
func TestRunDoesTheSetupAndKeepsItAsASnapshot(t *testing.T) {
	c := newCLI(t)
	o := c.runWith("exit 7\n", "run", "--no-copy", "--image", "python:3.12",
		"--setup", "echo installed-here", "--", "the-program")
	if o.status != 7 {
		t.Fatalf("status %d, want the program's 7\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	// The output of the setup is progress, so it goes to the error output:
	// the output of the command belongs to the program that ran.
	if !strings.Contains(o.stderr, "installed-here") {
		t.Errorf("the output of the setup did not reach the person; stderr: %q", o.stderr)
	}
	if strings.Contains(o.stdout, "installed-here") {
		t.Errorf("the output of the setup is in the output of the command; stdout: %q", o.stdout)
	}
	// One sandbox, from the image, and it is kept.
	list := c.d.Manager.List()
	if len(list) != 1 || list[0].Image != "python:3.12" {
		t.Fatalf("sandboxes after a run: %+v", list)
	}
	id := list[0].ID
	if !strings.Contains(o.stderr, id) {
		t.Errorf("the end did not name the sandbox that is kept; stderr: %q", o.stderr)
	}
	// One snapshot, marked as the cache of this setup, and the mark is not a
	// name that a person gives.
	snaps := c.d.Manager.ListSnapshots()
	if len(snaps) != 1 {
		t.Fatalf("snapshots after a run: %+v", snaps)
	}
	if got := snaps[0].Metadata["boxfork.run.setup"]; got == "" {
		t.Errorf("the snapshot has no mark of the setup: %v", snaps[0].Metadata)
	}
	if got := snaps[0].Metadata["boxfork.run.recipe"]; got != "" {
		t.Errorf("a run without a recipe named one: %q", got)
	}
}

// The second run of the same image and setup line creates its sandbox from
// the snapshot that the first run kept, and does no setup.
func TestRunUsesTheSnapshotOfTheSetupAgain(t *testing.T) {
	c := newCLI(t)
	args := []string{"run", "--no-copy", "--image", "python:3.12", "--setup", "echo installed-here", "--", "the-program"}
	first := c.runWith("exit 0\n", args...)
	if first.status != 0 {
		t.Fatalf("the first run: %+v", first)
	}
	second := c.runWith("exit 0\n", args...)
	if second.status != 0 {
		t.Fatalf("the second run: %+v", second)
	}
	if strings.Contains(second.stderr, "installed-here") {
		t.Errorf("the second run did the setup again; stderr: %q", second.stderr)
	}
	if snaps := c.d.Manager.ListSnapshots(); len(snaps) != 1 {
		t.Errorf("the second run made a second cache: %+v", snaps)
	}
	list := c.d.Manager.List()
	if len(list) != 2 {
		t.Fatalf("sandboxes after two runs: %+v", list)
	}
	snap := c.d.Manager.ListSnapshots()[0].ID
	for _, sb := range list {
		if sb.Snapshot != snap && sb.ID == list[1].ID {
			t.Errorf("the second run did not start from the cache: %+v", sb)
		}
	}
}

// --fresh ignores the cache and keeps a new one.
func TestRunFreshDoesTheSetupAgain(t *testing.T) {
	c := newCLI(t)
	args := []string{"run", "--no-copy", "--image", "python:3.12", "--setup", "echo installed-here", "--", "the-program"}
	if o := c.runWith("exit 0\n", args...); o.status != 0 {
		t.Fatalf("the first run: %+v", o)
	}
	o := c.runWith("exit 0\n", append([]string{"run", "--fresh"}, args[1:]...)...)
	if o.status != 0 {
		t.Fatalf("the run with --fresh: %+v", o)
	}
	if !strings.Contains(o.stderr, "installed-here") {
		t.Errorf("--fresh did not do the setup again; stderr: %q", o.stderr)
	}
	if snaps := c.d.Manager.ListSnapshots(); len(snaps) != 2 {
		t.Errorf("--fresh kept no new cache: %+v", snaps)
	}
}

// A setup that fails stops the run, and nothing of it is kept: no cache
// that would make the next run start from a sandbox where the program is
// not installed, and no sandbox.
func TestRunKeepsNothingWhenTheSetupFails(t *testing.T) {
	c := newCLI(t)
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--setup", "echo no-space >&2; exit 9", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("status %d, want 1\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	if !strings.Contains(o.stderr, "no-space") {
		t.Errorf("the error output of the setup did not reach the person: %q", o.stderr)
	}
	if !strings.Contains(o.stderr, "9") {
		t.Errorf("the message does not give the status of the setup: %q", o.stderr)
	}
	if snaps := c.d.Manager.ListSnapshots(); len(snaps) != 0 {
		t.Errorf("a failed setup was kept as a cache: %+v", snaps)
	}
	if list := c.d.Manager.List(); len(list) != 0 {
		t.Errorf("a failed setup left a sandbox: %+v", list)
	}
}

// An image with no setup line needs no cache at all: the image is the
// cache.
func TestRunWithoutASetupKeepsNoSnapshot(t *testing.T) {
	c := newCLI(t)
	o := c.runWith("exit 0\n", "run", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("a run without a setup: %+v", o)
	}
	if snaps := c.d.Manager.ListSnapshots(); len(snaps) != 0 {
		t.Errorf("a run without a setup kept a snapshot: %+v", snaps)
	}
	if list := c.d.Manager.List(); len(list) != 1 || list[0].Image != "python:3.12" {
		t.Fatalf("sandboxes: %+v", list)
	}
}

// A daemon of the process isolation mode has no image to make a run's
// sandbox from, and its sandboxes write only in their own folders, so a run
// is refused before it copies or makes anything, and the refusal says what
// to do instead.
func TestRunIsRefusedByADaemonOfTheProcessIsolationMode(t *testing.T) {
	c := newCLI(t)
	c.d.Server.Info.Isolation = sandbox.IsolationProcess
	o := c.runWith("exit 0\n", "run", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status == 0 {
		t.Fatalf("a run against a daemon of the process isolation mode ended with status 0\nstdout: %q\nstderr: %q", o.stdout, o.stderr)
	}
	for _, want := range []string{"process isolation mode", "boxfork create", "WORKDIR"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the refusal does not say %q: %q", want, o.stderr)
		}
	}
	if list := c.d.Manager.List(); len(list) != 0 {
		t.Errorf("a refused run made sandboxes: %+v", list)
	}
}

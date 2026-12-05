package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentbox/internal/gpu"
	"agentbox/internal/guest"
)

func say(t *testing.T, m *Manager, id, cmd string) string {
	t.Helper()
	res, err := m.Run(context.Background(), id, guest.RunSpec{Cmd: cmd}, nil, 1<<20)
	if err != nil {
		t.Fatalf("running %q in %s: %v", cmd, id, err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("%q exited with %d: %s", cmd, res.ExitCode, res.Stderr)
	}
	return strings.TrimSpace(res.Stdout)
}

func state(t *testing.T, m *Manager, id string) Sandbox {
	t.Helper()
	sb, err := m.Get(id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return sb
}

// kept are the snapshots someone asked for, without the files of
// suspended sandboxes and of forks.
func kept(m *Manager) []Snapshot {
	var out []Snapshot
	for _, s := range m.ListSnapshots() {
		if !s.Temporary {
			out = append(out, s)
		}
	}
	return out
}

func held(e *env) map[string]string {
	out := map[string]string{}
	for _, s := range e.gpus.Status(context.Background()) {
		if s.SandboxID != "" {
			out[s.UUID] = s.SandboxID
		}
	}
	return out
}

func TestAnIdleSandboxIsSuspendedAndComesBack(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(time.Hour), Metadata: map[string]string{"k": "v"}})
	if sb.SuspendAfterSeconds != 60 {
		t.Fatalf("suspend after = %d", sb.SuspendAfterSeconds)
	}
	first := e.eng.Containers()[0]

	// Not before its time.
	e.clock.Advance(59 * time.Second)
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v after 59 s", got)
	}
	// A command is a use: the minute starts again when it ends.
	say(t, e.m, sb.ID, "true")
	e.clock.Advance(59 * time.Second)
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v 59 s after a command", got)
	}
	e.clock.Advance(time.Second)
	if got := e.m.Reclaim(ctx); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("after a minute idle, suspended %v", got)
	}

	// Its container is gone; its files are in an image; it is still listed.
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers after the suspension", n)
	}
	images := snapshotImages(e)
	if len(images) != 1 {
		t.Fatalf("saved files: %v", images)
	}
	got := state(t, e.m, sb.ID)
	if got.State != StateSuspended || !got.ExpiresAt.Equal(*sb.ExpiresAt) || got.Metadata["k"] != "v" {
		t.Fatalf("suspended sandbox: %+v", got)
	}
	if l := e.m.List(); len(l) != 1 || l[0].State != StateSuspended {
		t.Fatalf("list: %+v", l)
	}
	// The saved files are listed as a fork's are, marked temporary, and
	// cannot be deleted from under the sandbox.
	l := e.m.ListSnapshots()
	if len(l) != 1 || !l[0].Temporary || l[0].SandboxID != sb.ID {
		t.Fatalf("the saved files as a snapshot: %+v", l)
	}
	var inUse *InUseError
	if err := e.m.DeleteSnapshot(ctx, l[0].ID); !errors.As(err, &inUse) {
		t.Fatalf("deleting a suspended sandbox's files: %v", err)
	}
	if len(snapshotImages(e)) != 1 {
		t.Fatal("a suspended sandbox's files were deleted")
	}
	// Nothing happens to it for being left alone, whatever the daemon's
	// loops find.
	e.clock.Advance(10 * time.Minute)
	if a, b, c := e.m.Reclaim(ctx), e.m.Reconcile(ctx), e.m.Sweep(ctx); len(a)+len(b)+len(c) != 0 {
		t.Fatalf("left alone: reclaimed %v, reconciled %v, swept %v", a, b, c)
	}

	// The next command brings it back, under its id, from those files.
	if out := say(t, e.m, sb.ID, "echo back"); out != "back" {
		t.Fatalf("command after the suspension said %q", out)
	}
	cs := e.eng.Containers()
	if len(cs) != 1 {
		t.Fatalf("%d containers after coming back", len(cs))
	}
	c := cs[0]
	if c.ID == first.ID || c.Spec.Image != images[0] || c.Spec.Name != first.Spec.Name ||
		c.Spec.Labels[LabelID] != sb.ID || c.Spec.Labels[LabelManaged] != "true" ||
		c.Spec.CPUs != first.Spec.CPUs || c.Spec.MemoryMB != first.Spec.MemoryMB || c.Spec.Network != first.Spec.Network ||
		c.Spec.Env[gpuEnv] != "void" || string(c.Files[guest.Path].Data) != "helper" {
		t.Fatalf("the container it came back in: %+v", c.Spec)
	}
	got = state(t, e.m, sb.ID)
	if got.State != StateRunning || !got.ExpiresAt.Equal(*sb.ExpiresAt) || !got.CreatedAt.Equal(sb.CreatedAt) {
		t.Fatalf("back: %+v", got)
	}
	// Coming back is a use.
	e.clock.Advance(59 * time.Second)
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v 59 s after coming back", got)
	}

	// Suspended again, it rests on the new files only; the earlier ones go.
	e.clock.Advance(time.Second)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("second suspension: %v", got)
	}
	again := snapshotImages(e)
	if len(again) != 1 || again[0] == images[0] {
		t.Fatalf("saved files after a second suspension: %v, first were %v", again, images)
	}
	// Killed while suspended, nothing of it is left.
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Get(sb.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after the kill: %v", err)
	}
	if imgs, cs := snapshotImages(e), e.eng.Containers(); len(imgs)+len(cs) != 0 {
		t.Fatalf("left after the kill: images %v, %d containers", imgs, len(cs))
	}
}

func TestWhatKeepsASandboxFromBeingSuspended(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	asked := atomic.Int32{}
	procs := atomic.Int32{}
	var procsFail atomic.Bool
	e.eng.Procs = func(string) (int, error) {
		asked.Add(1)
		if procsFail.Load() {
			return 0, errors.New("no /proc")
		}
		return int(procs.Load()), nil
	}
	none := func(what string) {
		t.Helper()
		if got := e.m.Reclaim(ctx); len(got) != 0 {
			t.Fatalf("%s: suspended %v", what, got)
		}
		if n := len(e.eng.Containers()); n != 2 {
			t.Fatalf("%s: %d containers", what, n)
		}
	}

	// One that never asked for it, however long it sits.
	never := mustCreate(t, e.m, CreateRequest{Timeout: dur(0)})
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(0)})
	if never.SuspendAfterSeconds != 0 {
		t.Fatalf("default for a sandbox without GPUs: %d", never.SuspendAfterSeconds)
	}

	// A process left running in it: asked once, then left alone for another
	// minute, not asked on every pass.
	procs.Store(1)
	e.clock.Advance(time.Minute)
	none("a process is running")
	none("a process is running, second pass")
	if asked.Load() != 1 {
		t.Fatalf("asked %d times within one idle period", asked.Load())
	}
	e.clock.Advance(time.Minute)
	none("a process is still running")
	if asked.Load() != 2 {
		t.Fatalf("asked %d times after two idle periods", asked.Load())
	}

	// It cannot say what is running: it stays.
	procs.Store(0)
	procsFail.Store(true)
	e.clock.Advance(time.Minute)
	none("the count failed")
	procsFail.Store(false)

	// A command under way, even one that has printed nothing for a minute.
	p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Cmd: "cat", Stdin: true})
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(5 * time.Minute)
	before := asked.Load()
	none("a command is under way")
	if asked.Load() != before {
		t.Error("a sandbox with a command under way was asked what is running in it")
	}
	// Its minute starts when the command ends, not when it began.
	p.Close()
	e.clock.Advance(59 * time.Second)
	none("59 s after a command ended")

	// Paused: frozen is not idle, and its processes are not to be lost.
	if _, err := e.m.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(5 * time.Minute)
	tried := e.eng.Execs()
	none("paused")
	if e.eng.Execs() != tried {
		t.Error("a paused sandbox was asked what is running in it")
	}
	if _, err := e.m.Resume(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	// Resuming is a use.
	none("just resumed")
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("idle at last: suspended %v", got)
	}
	if state(t, e.m, never.ID).State != StateRunning {
		t.Error("the sandbox that never asked for it was suspended")
	}
}

// The question of what is running takes a moment. A command that starts in
// that moment, even one that is over before the answer comes, keeps the
// sandbox.
func TestACommandWhileTheSandboxIsBeingAsked(t *testing.T) {
	ctx := context.Background()
	for _, ends := range []bool{true, false} {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(0)})
		var once sync.Once
		var open interface{ Close() error }
		e.eng.Procs = func(string) (int, error) {
			once.Do(func() {
				p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Cmd: "cat", Stdin: true})
				if err != nil {
					t.Errorf("a command while the sandbox was being asked: %v", err)
					return
				}
				if ends {
					p.Close()
				} else {
					open = p
				}
			})
			return 0, nil
		}
		e.clock.Advance(time.Minute)
		if got := e.m.Reclaim(ctx); len(got) != 0 {
			t.Fatalf("command ended=%v: suspended %v", ends, got)
		}
		if got := state(t, e.m, sb.ID); got.State != StateRunning || len(e.eng.Containers()) != 1 || len(snapshotImages(e)) != 0 {
			t.Fatalf("command ended=%v: %+v, images %v", ends, got, snapshotImages(e))
		}
		if open != nil {
			open.Close()
		}
		// Its minute starts over from that command.
		e.clock.Advance(59 * time.Second)
		if got := e.m.Reclaim(ctx); len(got) != 0 {
			t.Fatalf("command ended=%v: suspended %v 59 s later", ends, got)
		}
		e.clock.Advance(time.Second)
		if got := e.m.Reclaim(ctx); len(got) != 1 {
			t.Fatalf("command ended=%v: not suspended a minute later", ends)
		}
	}
}

// Coming back is a use: a sandbox that has just come back is not suspended
// again before whatever brought it back has had its turn.
func TestASandboxThatJustCameBackIsNotIdle(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(0)})
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatal("not suspended")
	}
	e.clock.Advance(time.Hour)
	e.m.mu.Lock()
	rec := e.m.boxes[sb.ID]
	e.m.mu.Unlock()
	if err := e.m.wake(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v straight after it came back", got)
	}
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatal("not suspended a minute after it came back")
	}
}

// How long a sandbox sat unused is not kept across a restart of the daemon:
// every sandbox starts its idle time again, and none is suspended the moment
// the daemon is back.
func TestIdleTimeStartsAgainAfterARestart(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(0)})
	e.clock.Advance(time.Hour)
	again, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v the moment the daemon was back", got)
	}
	e.clock.Advance(59 * time.Second)
	if got := again.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v 59 s after the restart", got)
	}
	e.clock.Advance(time.Second)
	if got := again.Reclaim(ctx); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("a minute after the restart, suspended %v", got)
	}
}

// The host's idle time is for sandboxes that hold a GPU. One without stays
// until it is asked to do otherwise.
func TestTheHostsIdleTimeIsForGPUSandboxes(t *testing.T) {
	e := setup(t, 1, func(c *Config) { c.GPUIdleSuspend = 5 * time.Minute })
	if sb := mustCreate(t, e.m, CreateRequest{}); sb.SuspendAfterSeconds != 0 {
		t.Errorf("a sandbox without a GPU took the host's idle time: %d", sb.SuspendAfterSeconds)
	}
	if sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}}); sb.SuspendAfterSeconds != 300 {
		t.Errorf("a GPU sandbox on a host with an idle time of 5 minutes: %d", sb.SuspendAfterSeconds)
	}
	if sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)}); sb.SuspendAfterSeconds != 60 {
		t.Errorf("a sandbox without a GPU that asked for a minute: %d", sb.SuspendAfterSeconds)
	}
}

func TestAFileBeingReadKeepsItsSandbox(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	path := t.TempDir() + "/f"
	if _, err := e.m.WriteFile(ctx, sb.ID, path, 0o644, strings.NewReader("contents")); err != nil {
		t.Fatal(err)
	}
	r, _, err := e.m.ReadFile(ctx, sb.ID, path)
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Hour)
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v with a download under way", got)
	}
	r.Close()
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v the moment the download ended", got)
	}
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("a minute after the download: %v", got)
	}
	// A file operation brings it back as a command does.
	if _, err := e.m.Stat(ctx, sb.ID, path); err != nil {
		t.Fatalf("stat on a suspended sandbox: %v", err)
	}
	if state(t, e.m, sb.ID).State != StateRunning {
		t.Error("not back after a file operation")
	}
}

func TestSuspendingFreesTheGPU(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 1, func(c *Config) { c.GPUIdleSuspend = 5 * time.Minute })
	a := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1, Model: "A100"}, Timeout: dur(0)})
	if a.SuspendAfterSeconds != 300 {
		t.Fatalf("a GPU sandbox on a host with a GPU idle time: %d", a.SuspendAfterSeconds)
	}
	e.clock.Advance(5 * time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	got := state(t, e.m, a.ID)
	if got.State != StateSuspended || len(got.GPUs) != 0 || got.GPUVerified {
		t.Fatalf("suspended GPU sandbox: %+v", got)
	}
	if h := held(e); len(h) != 0 {
		t.Fatalf("GPUs still held: %v", h)
	}

	// The GPU is someone else's now. A sandbox can opt out of being
	// suspended.
	b := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(0)})
	if b.SuspendAfterSeconds != 0 {
		t.Fatalf("a GPU sandbox that opted out: %d", b.SuspendAfterSeconds)
	}
	// The first cannot come back while it is, and says why; it keeps its
	// files and stays as it is.
	var noGPU *gpu.ErrUnavailable
	_, err := e.m.Run(ctx, a.ID, guest.RunSpec{Cmd: "true"}, nil, 1024)
	if !errors.As(err, &noGPU) || !strings.Contains(err.Error(), "was suspended while it sat idle and cannot carry on until it has a GPU again; its files are kept") {
		t.Fatalf("command while its GPU is taken: %v", err)
	}
	if state(t, e.m, a.ID).State != StateSuspended || len(e.eng.Containers()) != 1 || len(snapshotImages(e)) != 1 {
		t.Fatalf("after the refusal: %+v, %d containers, images %v", state(t, e.m, a.ID), len(e.eng.Containers()), snapshotImages(e))
	}
	if h := held(e); len(h) != 1 || h["GPU-a"] != b.ID {
		t.Fatalf("held: %v", h)
	}
	if err := e.m.Kill(ctx, b.ID); err != nil {
		t.Fatal(err)
	}

	// With the GPU free it comes back with one, checked from inside.
	say(t, e.m, a.ID, "true")
	got = state(t, e.m, a.ID)
	if got.State != StateRunning || len(got.GPUs) != 1 || got.GPUs[0].UUID != "GPU-a" || !got.GPUVerified {
		t.Fatalf("back: %+v", got)
	}
	c := e.eng.Containers()[0]
	if c.Spec.GPU == nil || len(c.Spec.GPU.DeviceIDs) != 1 || c.Spec.GPU.DeviceIDs[0] != "GPU-a" || c.Spec.Env[gpuEnv] != "GPU-a" || c.Spec.Labels[LabelGPUs] != "GPU-a" {
		t.Fatalf("the container it came back in: %+v", c.Spec)
	}
	if h := held(e); len(h) != 1 || h["GPU-a"] != a.ID {
		t.Fatalf("held: %v", h)
	}
}

func TestASandboxComesBackWithTheKindOfGPUItHad(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 2, nil)
	a := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatal("not suspended")
	}
	// Its old GPU is taken by the time it comes back: another one will do.
	other := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	if other.GPUs[0].UUID != a.GPUs[0].UUID {
		t.Fatalf("the test needs the freed GPU to be handed out next: %v, %v", other.GPUs, a.GPUs)
	}
	say(t, e.m, a.ID, "true")
	got := state(t, e.m, a.ID)
	if len(got.GPUs) != 1 || got.GPUs[0].UUID == a.GPUs[0].UUID || !got.GPUVerified {
		t.Fatalf("back: %+v", got)
	}

	// A sandbox that comes back to a GPU it cannot see does not come back.
	e.clock.Advance(time.Minute)
	if err := e.m.Kill(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatal("not suspended a second time")
	}
	e.eng.GPUsSeen = func(string) string { return "OK" }
	if _, err := e.m.Run(ctx, a.ID, guest.RunSpec{Cmd: "true"}, nil, 1024); err == nil || !strings.Contains(err.Error(), "sees no GPU") || !strings.Contains(err.Error(), "stays suspended") {
		t.Fatalf("coming back without its GPU: %v", err)
	}
	if state(t, e.m, a.ID).State != StateSuspended || len(e.eng.Containers()) != 0 || len(held(e)) != 0 {
		t.Fatalf("after that: %+v, %d containers, held %v", state(t, e.m, a.ID), len(e.eng.Containers()), held(e))
	}
	e.eng.GPUsSeen = nil
	say(t, e.m, a.ID, "true")
}

func TestASuspensionThatFailsLeavesTheSandboxRunning(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 1, nil)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	container := e.eng.Containers()[0].ID
	same := func(what string) {
		t.Helper()
		got := state(t, e.m, sb.ID)
		cs := e.eng.Containers()
		if got.State != StateRunning || len(got.GPUs) != 1 || len(cs) != 1 || cs[0].ID != container || held(e)["GPU-a"] != sb.ID {
			t.Fatalf("%s: %+v, containers %+v, held %v", what, got, cs, held(e))
		}
		if out := say(t, e.m, sb.ID, "echo ok"); out != "ok" {
			t.Fatalf("%s: a command said %q", what, out)
		}
		if imgs := snapshotImages(e); len(imgs) != 0 {
			t.Fatalf("%s: saved files left behind: %v", what, imgs)
		}
		// And it is tried again, a minute later.
		e.clock.Advance(time.Minute)
	}

	e.clock.Advance(time.Minute)
	e.eng.SetFail("Commit", errors.New("disk full"))
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended %v although its files could not be saved", got)
	}
	e.eng.SetFail("Commit", nil)
	same("files not saved")

	// Its files are saved and its container cannot be removed. There is no
	// going back from here: an engine that fails to remove a container may
	// have killed it. The sandbox is suspended on the saved files, and the
	// container, which may still be on the GPU, keeps that GPU out of reach.
	e.eng.SetFail("Remove", errors.New("engine busy"))
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("with a container that cannot be removed: %v", got)
	}
	if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(snapshotImages(e)) != 1 || held(e)["GPU-a"] != sb.ID || len(e.eng.Containers()) != 1 {
		t.Fatalf("container not removed: %+v, images %v, held %v", got, snapshotImages(e), held(e))
	}
	e.eng.SetFail("Remove", nil)
	e.m.Reconcile(ctx)
	if len(e.eng.Containers()) != 0 || len(held(e)) != 0 {
		t.Fatalf("once it could be removed: %d containers, held %v", len(e.eng.Containers()), held(e))
	}
	if out := say(t, e.m, sb.ID, "echo ok"); out != "ok" {
		t.Fatalf("back: %q", out)
	}
	e.clock.Advance(time.Minute)

	// The engine removes the container and its answer is lost: it is
	// suspended, and nothing is taken back.
	e.eng.Lose = map[string]bool{"Remove": true}
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("with a lost answer: %v", got)
	}
	e.eng.Lose = nil
	if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(held(e)) != 0 || len(snapshotImages(e)) != 1 {
		t.Fatalf("after a lost answer: %+v, held %v, images %v", got, held(e), snapshotImages(e))
	}
	say(t, e.m, sb.ID, "true")
}

func TestComingBackThatFails(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 1, nil)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatal("not suspended")
	}
	run := func() error {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1024)
		return err
	}
	suspended := func(what string, containers int) {
		t.Helper()
		if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(got.GPUs) != 0 || len(e.eng.Containers()) != containers || len(snapshotImages(e)) != 1 {
			t.Fatalf("%s: %+v, %d containers, images %v", what, got, len(e.eng.Containers()), snapshotImages(e))
		}
	}

	// The container cannot be started: suspended still, GPU given back.
	e.eng.SetFail("Start", errors.New("no memory"))
	if err := run(); err == nil || !strings.Contains(err.Error(), "no memory") || !strings.Contains(err.Error(), "stays suspended") {
		t.Fatalf("start failed: %v", err)
	}
	e.eng.SetFail("Start", nil)
	suspended("start failed", 0)
	if len(held(e)) != 0 {
		t.Fatalf("GPU held after a failed start: %v", held(e))
	}

	// It cannot be started and the half-made container cannot be removed
	// either: the GPU stays held, and it does not come back until that
	// container is gone.
	e.eng.SetFail("Start", errors.New("no memory"))
	e.eng.SetFail("Remove", errors.New("engine busy"))
	if err := run(); err == nil {
		t.Fatal("came back although its container did not start")
	}
	e.eng.SetFail("Start", nil)
	suspended("leftover", 1)
	if held(e)["GPU-a"] != sb.ID {
		t.Fatalf("the GPU of a container that may still run was freed: %v", held(e))
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "still being removed") {
		t.Fatalf("with the leftover there: %v", err)
	}
	e.eng.SetFail("Remove", nil)
	e.m.Reconcile(ctx)
	suspended("leftover removed", 0)
	if err := run(); err != nil {
		t.Fatalf("after the leftover was removed: %v", err)
	}
	if got := state(t, e.m, sb.ID); got.State != StateRunning || len(got.GPUs) != 1 || held(e)["GPU-a"] != sb.ID || len(e.eng.Containers()) != 1 {
		t.Fatalf("back: %+v, held %v", got, held(e))
	}

	// It comes back but that cannot be written down: it stays suspended,
	// with nothing of the attempt left, and comes back when it can be.
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatal("not suspended again")
	}
	dir := filepath.Dir(e.cfg.StatePath)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	err := run()
	if cerr := os.Chmod(dir, 0o700); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil || !strings.Contains(err.Error(), "recording that sandbox") {
		t.Fatalf("with the state file unwritable: %v", err)
	}
	suspended("state not saved", 0)
	if len(held(e)) != 0 {
		t.Fatalf("held: %v", held(e))
	}
	if err := run(); err != nil {
		t.Fatalf("once the state can be saved: %v", err)
	}

	// Its saved files were deleted behind the daemon's back: it says so,
	// every time, until it is killed or times out.
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatal("not suspended again")
	}
	if err := e.eng.RemoveImage(ctx, snapshotImages(e)[0]); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := run(); err == nil || !strings.Contains(err.Error(), "saved files are no longer on this machine") {
			t.Fatalf("with its files gone: %v", err)
		}
	}
	if len(held(e)) != 0 {
		t.Fatalf("held after that: %v", held(e))
	}
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatalf("killing it: %v", err)
	}
}

func TestSuspendedSandboxesAndTheirTimeout(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(10 * time.Minute)})
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatal("not suspended")
	}
	// The clock keeps running: a suspended sandbox's files take disk.
	e.clock.Advance(8 * time.Minute)
	if got := e.m.Sweep(ctx); len(got) != 0 {
		t.Fatalf("swept %v a minute early", got)
	}
	// It can be given more time without being brought back.
	if _, err := e.m.SetTimeout(sb.ID, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if state(t, e.m, sb.ID).State != StateSuspended {
		t.Error("a new timeout brought it back")
	}
	e.clock.Advance(5 * time.Minute)
	if got := e.m.Sweep(ctx); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("swept %v", got)
	}
	if imgs := snapshotImages(e); len(imgs) != 0 || len(e.m.List()) != 0 {
		t.Fatalf("left after it timed out: %v, %+v", imgs, e.m.List())
	}
}

func TestSuspendedSandboxesSurviveARestart(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 1, nil)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1, Model: "a100"}, SuspendAfter: dur(time.Minute)})

	// The daemon stops after the suspension was written down and before the
	// container was removed: at the next start the sandbox is suspended, and
	// the container, which nothing owns any more, is cleared away.
	var restarting atomic.Bool
	var stopped []Sandbox
	e.eng.OnRemove = func(string) {
		if !restarting.CompareAndSwap(false, true) {
			return
		}
		saved, err := os.ReadFile(e.cfg.StatePath)
		if err != nil {
			t.Error(err)
			return
		}
		cfg := e.cfg
		cfg.StatePath = t.TempDir() + "/state.json"
		if err := os.WriteFile(cfg.StatePath, saved, 0o600); err != nil {
			t.Error(err)
			return
		}
		if n := len(e.eng.Containers()); n != 1 {
			t.Errorf("%d containers at the moment the daemon stops", n)
		}
		restarted, err := New(ctx, cfg)
		if err != nil {
			t.Error(err)
			return
		}
		stopped = restarted.List()
		if n := len(e.eng.Containers()); n != 0 {
			t.Errorf("%d containers after the restart", n)
		}
	}
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	e.eng.OnRemove = nil
	if len(stopped) != 1 || stopped[0].ID != sb.ID || stopped[0].State != StateSuspended || len(stopped[0].GPUs) != 0 {
		t.Fatalf("a daemon restarted in the middle of a suspension has %+v", stopped)
	}
	based := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}

	// An ordinary restart, with both suspended.
	again, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if l := again.List(); len(l) != 2 || l[0].State != StateSuspended || l[1].State != StateSuspended || len(l[0].GPUs) != 0 {
		t.Fatalf("after a restart: %+v", l)
	}
	if imgs := snapshotImages(e); len(imgs) != 2 {
		t.Fatalf("the restart deleted saved files: %v", imgs)
	}
	if h := held(e); len(h) != 0 {
		t.Fatalf("a suspended sandbox holds a GPU after a restart: %v", h)
	}
	// They come back as they would have, the GPU one with the kind of GPU
	// it asked for at the start.
	say(t, again, sb.ID, "true")
	say(t, again, based.ID, "true")
	got := state(t, again, sb.ID)
	if got.State != StateRunning || len(got.GPUs) != 1 || !got.GPUVerified {
		t.Fatalf("back after a restart: %+v", got)
	}

	// And a restart with them running again keeps the files they are built
	// on.
	third, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if l := third.List(); len(l) != 2 || l[0].State != StateRunning || l[1].State != StateRunning {
		t.Fatalf("after a second restart: %+v", l)
	}
	if imgs := snapshotImages(e); len(imgs) != 2 {
		t.Fatalf("saved files after a second restart: %v", imgs)
	}
	for _, snap := range third.ListSnapshots() {
		if err := third.DeleteSnapshot(ctx, snap.ID); err == nil || !strings.Contains(err.Error(), "in use by 1 sandbox") {
			t.Fatalf("deleting the files a running sandbox is built on: %v", err)
		}
	}
	for _, id := range []string{sb.ID, based.ID} {
		if err := third.Kill(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if imgs := snapshotImages(e); len(imgs) != 0 {
		t.Fatalf("saved files after both were killed: %v", imgs)
	}
}

func TestStateFilesFromTheMiddleOfASuspension(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	edit := func(change func(rec map[string]any)) {
		t.Helper()
		b, err := os.ReadFile(e.cfg.StatePath)
		if err != nil {
			t.Fatal(err)
		}
		var st map[string]any
		if err := json.Unmarshal(b, &st); err != nil {
			t.Fatal(err)
		}
		change(st["sandboxes"].([]any)[0].(map[string]any))
		if b, err = json.Marshal(st); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.cfg.StatePath, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Marked as being suspended, container still there: it never stopped.
	edit(func(rec map[string]any) { rec["state"] = "suspended" })
	m, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := state(t, m, sb.ID); got.State != StateRunning || len(e.eng.Containers()) != 1 {
		t.Fatalf("restarted while being suspended: %+v, %d containers", got, len(e.eng.Containers()))
	}
	if out := say(t, m, sb.ID, "echo ok"); out != "ok" {
		t.Fatalf("a command said %q", out)
	}

	// Suspended on files that no longer exist: there is nothing to keep.
	edit(func(rec map[string]any) {
		rec["state"], rec["container_id"], rec["disk"] = "suspended", "", "snap_gone"
	})
	if m, err = New(ctx, e.cfg); err != nil {
		t.Fatal(err)
	}
	if l := m.List(); len(l) != 0 {
		t.Fatalf("a suspended sandbox without files: %+v", l)
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers left", n)
	}
}

func TestOperationsOnASuspendedSandbox(t *testing.T) {
	ctx := context.Background()
	suspend := func(t *testing.T, gpus int, req CreateRequest) (*env, Sandbox) {
		t.Helper()
		e := setup(t, gpus, nil)
		req.SuspendAfter = dur(time.Minute)
		sb := mustCreate(t, e.m, req)
		e.clock.Advance(time.Minute)
		if got := e.m.Reclaim(ctx); len(got) != 1 {
			t.Fatal("not suspended")
		}
		return e, sb
	}

	t.Run("resume brings it back", func(t *testing.T) {
		e, sb := suspend(t, 0, CreateRequest{})
		got, err := e.m.Resume(ctx, sb.ID)
		if err != nil || got.State != StateRunning || len(e.eng.Containers()) != 1 {
			t.Fatalf("resume: %+v, %v", got, err)
		}
	})
	t.Run("pause brings it back and freezes it", func(t *testing.T) {
		e, sb := suspend(t, 0, CreateRequest{})
		got, err := e.m.Pause(ctx, sb.ID)
		if err != nil || got.State != StatePaused {
			t.Fatalf("pause: %+v, %v", got, err)
		}
		if cs := e.eng.Containers(); len(cs) != 1 || !cs[0].Paused {
			t.Fatalf("containers: %+v", cs)
		}
	})
	t.Run("a snapshot brings it back and saves it", func(t *testing.T) {
		e, sb := suspend(t, 0, CreateRequest{})
		snap, err := e.m.Snapshot(ctx, sb.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		if state(t, e.m, sb.ID).State != StateRunning || len(kept(e.m)) != 1 || kept(e.m)[0].ID != snap.ID {
			t.Fatalf("after the snapshot: %+v, %+v", state(t, e.m, sb.ID), e.m.ListSnapshots())
		}
		copy := mustCreate(t, e.m, CreateRequest{Snapshot: snap.ID})
		if copy.SuspendAfterSeconds != 0 {
			t.Errorf("a sandbox made from a snapshot took the original's idle time: %d", copy.SuspendAfterSeconds)
		}
	})
	t.Run("a fork brings it back, and its copies take after it", func(t *testing.T) {
		e, sb := suspend(t, 3, CreateRequest{GPU: &gpu.Request{Count: 1}})
		f, err := e.m.Fork(ctx, sb.ID, ForkRequest{Count: 2})
		if err != nil {
			t.Fatal(err)
		}
		if got := state(t, e.m, sb.ID); got.State != StateRunning || len(got.GPUs) != 1 {
			t.Fatalf("the original after the fork: %+v", got)
		}
		for _, c := range f.Sandboxes {
			if len(c.GPUs) != 1 || c.SuspendAfterSeconds != 60 {
				t.Errorf("copy: %+v", c)
			}
		}
		if len(held(e)) != 3 {
			t.Fatalf("held: %v", held(e))
		}
	})
	t.Run("a fork of one that cannot come back", func(t *testing.T) {
		e, sb := suspend(t, 1, CreateRequest{GPU: &gpu.Request{Count: 1}})
		taker := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
		var noGPU *gpu.ErrUnavailable
		if _, err := e.m.Fork(ctx, sb.ID, ForkRequest{GPU: &gpu.Request{}}); !errors.As(err, &noGPU) {
			t.Fatalf("fork: %v", err)
		}
		// Said as what it is, not as a failure to save files.
		if _, err := e.m.Snapshot(ctx, sb.ID, nil); !errors.As(err, &noGPU) || !strings.HasPrefix(err.Error(), "sandbox "+sb.ID+" was suspended") {
			t.Fatalf("snapshot: %v", err)
		}
		if _, err := e.m.Pause(ctx, sb.ID); !errors.As(err, &noGPU) {
			t.Fatalf("pause: %v", err)
		}
		// Nothing of the attempts is left, and the sandbox is where it was.
		if got := state(t, e.m, sb.ID); got.State != StateSuspended || len(kept(e.m)) != 0 || len(e.m.ListSnapshots()) != 1 || len(snapshotImages(e)) != 1 || len(e.eng.Containers()) != 1 {
			t.Fatalf("after the attempts: %+v, snapshots %+v, images %v", got, e.m.ListSnapshots(), snapshotImages(e))
		}
		if err := e.m.Kill(ctx, taker.ID); err != nil {
			t.Fatal(err)
		}
		say(t, e.m, sb.ID, "true")
	})
}

func TestSuspendAfterIsChecked(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	var inv *InvalidError
	for _, d := range []time.Duration{-time.Second, time.Second, MinSuspendAfter - time.Millisecond} {
		if _, err := e.m.Create(ctx, CreateRequest{SuspendAfter: dur(d)}); !errors.As(err, &inv) {
			t.Errorf("suspend after %s: %v", d, err)
		}
	}
	if sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(MinSuspendAfter)}); sb.SuspendAfterSeconds != 10 {
		t.Errorf("the shortest allowed: %d", sb.SuspendAfterSeconds)
	}
	// Never sooner than asked.
	if sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(10*time.Second + time.Millisecond)}); sb.SuspendAfterSeconds != 11 {
		t.Errorf("10.001 s is kept as %d s", sb.SuspendAfterSeconds)
	}
	if len(e.eng.Containers()) != 2 {
		t.Errorf("%d containers", len(e.eng.Containers()))
	}

	// Where files cannot be saved, a sandbox cannot be suspended, and one
	// that asks to be is told; the host's own default is just not applied.
	e = setup(t, 1, func(c *Config) { c.GPUIdleSuspend = time.Minute })
	e.m.mu.Lock()
	e.m.noSnapshots = "the runtime keeps file changes to itself"
	e.m.mu.Unlock()
	var unsup *UnsupportedError
	if _, err := e.m.Create(ctx, CreateRequest{SuspendAfter: dur(time.Minute)}); !errors.As(err, &unsup) || !strings.Contains(err.Error(), "keeps file changes to itself") {
		t.Errorf("on a host without snapshots: %v", err)
	}
	mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(0)})
	if sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}}); sb.SuspendAfterSeconds != 0 {
		t.Errorf("the host's default on a host that cannot save files: %d", sb.SuspendAfterSeconds)
	}
	e.clock.Advance(time.Hour)
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Errorf("suspended %v on a host that cannot save files", got)
	}
}

// A command that arrives while its sandbox is being suspended waits for that
// to end and then runs, in the sandbox as it comes back.
func TestACommandDuringASuspension(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 1, nil)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	first := e.eng.Containers()[0].ID

	type result struct {
		out string
		err error
	}
	ran := make(chan result, 1)
	killed := make(chan error, 1)
	other := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	e.eng.OnCommit = func(id string) {
		if id != first {
			return
		}
		go func() {
			res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo late"}, nil, 1024)
			ran <- result{strings.TrimSpace(res.Stdout), err}
		}()
		// Long enough for the command to have started in the old container,
		// if anything let it.
		select {
		case r := <-ran:
			t.Errorf("the command did not wait for the suspension: %+v", r)
			ran <- r
		case <-time.After(300 * time.Millisecond):
		}
	}
	e.clock.Advance(time.Minute)
	done := e.m.Reclaim(ctx)
	if len(done) != 2 {
		t.Fatalf("suspended %v", done)
	}
	select {
	case r := <-ran:
		if r.err != nil || r.out != "late" {
			t.Fatalf("the command that arrived during the suspension: %+v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command that arrived during the suspension never ran")
	}
	cs := e.eng.Containers()
	if len(cs) != 1 || cs[0].ID == first || state(t, e.m, sb.ID).State != StateRunning {
		t.Fatalf("after it: %+v, %+v", cs, state(t, e.m, sb.ID))
	}

	// A kill that arrives during a suspension waits too, and leaves nothing.
	e.eng.OnCommit = func(id string) {
		go func() { killed <- e.m.Kill(ctx, sb.ID) }()
		select {
		case err := <-killed:
			t.Errorf("the kill did not wait for the suspension: %v", err)
			killed <- err
		case <-time.After(300 * time.Millisecond):
		}
	}
	e.clock.Advance(time.Minute)
	if got := e.m.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("second suspension: %v", got)
	}
	select {
	case err := <-killed:
		if err != nil {
			t.Fatalf("kill during a suspension: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the kill never finished")
	}
	e.eng.OnCommit = nil
	if err := e.m.Kill(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if l, cs, imgs, h := e.m.List(), e.eng.Containers(), snapshotImages(e), held(e); len(l)+len(cs)+len(imgs)+len(h) != 0 {
		t.Fatalf("left: %+v, %+v, %v, %v", l, cs, imgs, h)
	}
}

// Commands, suspensions, the daemon's loops and a kill, all at once.
func TestSuspensionUnderLoad(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 2, nil)
	var ids []string
	for i := range 4 {
		req := CreateRequest{SuspendAfter: dur(time.Minute), Timeout: dur(0)}
		if i < 2 {
			req.GPU = &gpu.Request{Count: 1}
		}
		ids = append(ids, mustCreate(t, e.m, req).ID)
	}
	stop := make(chan struct{})
	var loops, commands sync.WaitGroup
	loops.Add(1)
	go func() {
		defer loops.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			e.clock.Advance(time.Minute)
			e.m.Reclaim(ctx)
			e.m.Sweep(ctx)
			e.m.Reconcile(ctx)
		}
	}()
	for n, id := range ids {
		commands.Add(1)
		go func() {
			defer commands.Done()
			for i := range 25 {
				res, err := e.m.Run(ctx, id, guest.RunSpec{Cmd: "echo x"}, nil, 1024)
				if n == 3 && errors.Is(err, ErrNotFound) {
					return // the one that is killed below
				}
				if err != nil || strings.TrimSpace(res.Stdout) != "x" {
					t.Errorf("%s, command %d: %q, %v", id, i, res.Stdout, err)
					return
				}
				if i%5 == 0 {
					if _, err := e.m.Stat(ctx, id, "/"); err != nil && !(n == 3 && errors.Is(err, ErrNotFound)) {
						t.Errorf("%s, stat %d: %v", id, i, err)
						return
					}
				}
			}
		}()
	}
	commands.Add(1)
	go func() {
		defer commands.Done()
		time.Sleep(50 * time.Millisecond)
		if err := e.m.Kill(ctx, ids[3]); err != nil {
			t.Errorf("kill: %v", err)
		}
	}()
	commands.Wait()
	close(stop)
	loops.Wait()

	// Every sandbox that is left is whole: running in one container with
	// the GPUs it says it has, or suspended with neither.
	left := e.m.List()
	if len(left) != 3 {
		t.Fatalf("%d sandboxes left", len(left))
	}
	running, gpus := 0, 0
	for _, sb := range left {
		switch sb.State {
		case StateRunning:
			running++
			gpus += len(sb.GPUs)
		case StateSuspended:
			if len(sb.GPUs) != 0 {
				t.Errorf("suspended with GPUs: %+v", sb)
			}
		default:
			t.Errorf("state %q", sb.State)
		}
		for _, d := range sb.GPUs {
			if held(e)[d.UUID] != sb.ID {
				t.Errorf("%s says it has %s; held: %v", sb.ID, d.UUID, held(e))
			}
		}
	}
	if n := len(e.eng.Containers()); n != running {
		t.Errorf("%d containers for %d running sandboxes", n, running)
	}
	if n := len(held(e)); n != gpus {
		t.Errorf("%d GPUs held, the sandboxes have %d", n, gpus)
	}
	// One set of saved files per sandbox that was ever suspended, at most.
	if n := len(snapshotImages(e)); n > 3 {
		t.Errorf("%d sets of saved files for 3 sandboxes", n)
	}
}

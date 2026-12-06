package sandbox

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
	"boxfork/internal/gpu"
	"boxfork/internal/guest"
)

// containerIDOf is the container the manager has a sandbox in.
func containerIDOf(e *env, id string) string {
	e.m.mu.Lock()
	defer e.m.mu.Unlock()
	if rec, ok := e.m.boxes[id]; ok {
		return rec.ContainerID
	}
	return ""
}

func containerByID(e *env, id string) (enginetest.Container, bool) {
	for _, c := range e.eng.Containers() {
		if c.ID == id {
			return c, true
		}
	}
	return enginetest.Container{}, false
}

func mustSnapshot(t *testing.T, m *Manager, id string) Snapshot {
	t.Helper()
	snap, err := m.Snapshot(context.Background(), id, nil)
	if err != nil {
		t.Fatalf("snapshot of %s: %v", id, err)
	}
	return snap
}

func mustReset(t *testing.T, m *Manager, id string, req ResetRequest) Sandbox {
	t.Helper()
	sb, err := m.Reset(context.Background(), id, req)
	if err != nil {
		t.Fatalf("reset of %s: %v", id, err)
	}
	return sb
}

// holdBoot makes the next start of a container wait, at the helper's first
// answer, until release is called. started is closed when it waits.
func holdBoot(e *env) (started <-chan struct{}, release func()) {
	in, out := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var armed atomic.Bool
	armed.Store(true)
	e.eng.BeforeExec = func(_ context.Context, spec engine.ExecSpec) error {
		if len(spec.Argv) == 2 && spec.Argv[1] == "version" && armed.CompareAndSwap(true, false) {
			close(in)
			<-out
		}
		return nil
	}
	return in, func() { once.Do(func() { close(out) }) }
}

// waitFor waits for a file a command in the fake engine writes on this
// machine.
func waitFor(t *testing.T, path string) {
	t.Helper()
	for range 500 {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", path)
}

func TestAResetGivesTheSandboxTheFilesOfTheSnapshotUnderItsID(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)

	got := mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if got.ID != sb.ID || got.State != StateRunning || got.Snapshot != snap.ID {
		t.Fatalf("after the reset: %+v", got)
	}
	now := containerIDOf(e, sb.ID)
	if now == old || now == "" {
		t.Fatalf("container %q after the reset, %q before", now, old)
	}
	if _, ok := containerByID(e, old); ok {
		t.Fatalf("the old container %s is still there", old)
	}
	c, ok := containerByID(e, now)
	if !ok || !c.Running || c.Spec.Image != snapshotRef(snap.ID) || c.Spec.Labels[LabelID] != sb.ID {
		t.Fatalf("the new container: %+v", c)
	}
	if n := len(e.eng.Containers()); n != 1 {
		t.Fatalf("%d containers after the reset, want 1", n)
	}
	// It runs commands, in the new container.
	if out := say(t, e.m, sb.ID, "echo hi"); out != "hi" {
		t.Fatalf("command after the reset said %q", out)
	}
	// And it is the same sandbox to everyone.
	if l := e.m.List(); len(l) != 1 || l[0].ID != sb.ID {
		t.Fatalf("list: %+v", l)
	}
}

func TestAResetKeepsWhatTheSandboxIs(t *testing.T) {
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	off := false
	sb := mustCreate(t, e.m, CreateRequest{
		CPUs: 1.5, MemoryMB: 2048, Network: &off, Timeout: dur(time.Hour), Metadata: map[string]string{"run": "7"},
		Volumes: []Mount{{Name: "data", Path: "/data"}}, SuspendAfter: dur(time.Minute),
	})
	snap := mustSnapshot(t, e.m, sb.ID)
	e.clock.Advance(10 * time.Minute)
	before := containerIDOf(e, sb.ID)
	beforeSpec, _ := containerByID(e, before)

	got := mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if !got.CreatedAt.Equal(sb.CreatedAt) || got.ExpiresAt == nil || !got.ExpiresAt.Equal(*sb.ExpiresAt) {
		t.Fatalf("the clock of the sandbox changed: created %v expires %v, was %v %v", got.CreatedAt, got.ExpiresAt, sb.CreatedAt, sb.ExpiresAt)
	}
	if got.CPUs != 1.5 || got.MemoryMB != 2048 || got.Network || got.Metadata["run"] != "7" || got.SuspendAfterSeconds != 60 {
		t.Fatalf("the settings changed: %+v", got)
	}
	if !slices.Equal(got.Volumes, sb.Volumes) || len(got.Volumes) != 1 {
		t.Fatalf("volumes %+v, were %+v", got.Volumes, sb.Volumes)
	}
	c, _ := containerByID(e, containerIDOf(e, sb.ID))
	if c.Spec.CPUs != 1.5 || c.Spec.MemoryMB != 2048 || c.Spec.Network != "none" || !slices.Equal(c.Spec.Mounts, beforeSpec.Spec.Mounts) {
		t.Fatalf("the new container is not made as the old one was: %+v, old %+v", c.Spec, beforeSpec.Spec)
	}
}

func TestAResetGivesTheNewContainerTheEnvironmentOfTheRequest(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID, Env: map[string]string{"EPISODE": "2"}})
	c, _ := containerByID(e, containerIDOf(e, sb.ID))
	if c.Spec.Env["EPISODE"] != "2" || c.Spec.Env[gpuEnv] != "void" {
		t.Fatalf("environment of the new container: %v", c.Spec.Env)
	}
	var inv *InvalidError
	if _, err := e.m.Reset(context.Background(), sb.ID, ResetRequest{Snapshot: snap.ID, Env: map[string]string{gpuEnv: "all"}}); !errors.As(err, &inv) {
		t.Fatalf("a reset that asks for all GPUs: %v", err)
	}
}

func TestAResetNeedsASnapshotThatExists(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var inv *InvalidError
	if _, err := e.m.Reset(context.Background(), sb.ID, ResetRequest{}); !errors.As(err, &inv) {
		t.Fatalf("a reset without a snapshot: %v", err)
	}
	if _, err := e.m.Reset(context.Background(), sb.ID, ResetRequest{Snapshot: "snap_nope"}); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("a reset to a snapshot that does not exist: %v", err)
	}
	snap := mustSnapshot(t, e.m, sb.ID)
	if _, err := e.m.Reset(context.Background(), "sbx_nope", ResetRequest{Snapshot: snap.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a reset of a sandbox that does not exist: %v", err)
	}
	if containerIDOf(e, sb.ID) != e.eng.Containers()[0].ID || len(e.eng.Containers()) != 1 {
		t.Fatal("a refused reset changed the sandbox")
	}
}

func TestAResetToASnapshotOfAnotherSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	a := mustCreate(t, e.m, CreateRequest{Image: "python:3.12"})
	b := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, a.ID)
	got := mustReset(t, e.m, b.ID, ResetRequest{Snapshot: snap.ID})
	if got.ID != b.ID || got.Image != "python:3.12" || got.Snapshot != snap.ID {
		t.Fatalf("after a reset to a snapshot of another sandbox: %+v", got)
	}
	// The one it came from is not touched.
	if s := state(t, e.m, a.ID); s.State != StateRunning || say(t, e.m, a.ID, "echo a") != "a" {
		t.Fatalf("the other sandbox: %+v", s)
	}
}

func TestACommandUnderWayAtAResetIsToldSo(t *testing.T) {
	for _, c := range []struct {
		name      string
		own, stay bool
	}{
		{"kept connection", false, false},
		{"connection of its own", true, false},
		// The engine does not remove the old container: nothing but the
		// reset itself can end what runs there.
		{"kept connection, the old container stays", false, true},
		{"connection of its own, the old container stays", true, true},
	} {
		own := c.own
		t.Run(c.name, func(t *testing.T) {
			e := setup(t, 0, func(c *Config) {
				if own {
					c.ConnectionIdle = -1
				}
			})
			ctx := context.Background()
			sb := mustCreate(t, e.m, CreateRequest{})
			snap := mustSnapshot(t, e.m, sb.ID)
			dir := t.TempDir()
			errs := make(chan error, 1)
			go func() {
				_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "touch " + dir + "/started; sleep 30"}, nil, 1<<20)
				errs <- err
			}()
			waitFor(t, filepath.Join(dir, "started"))
			if c.stay {
				e.eng.SetFail("Remove", errors.New("device or resource busy"))
			}
			mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
			e.eng.SetFail("Remove", nil)
			select {
			case err := <-errs:
				if !errors.Is(err, ErrReset) {
					t.Fatalf("the command under way got %v, want ErrReset", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the command under way did not end with the reset")
			}
			// The next one runs, in the new container.
			if say(t, e.m, sb.ID, "echo after") != "after" {
				t.Fatal("no command after the reset")
			}
		})
	}
}

// A command that had its turn before the reset, but whose process the
// engine starts only after the old container is gone, is told of the reset,
// not that the sandbox is gone.
func TestACommandThatStartsTooLateInTheOldContainerIsToldOfTheReset(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	in, out := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	e.eng.BeforeExec = func(_ context.Context, spec engine.ExecSpec) error {
		if armed.CompareAndSwap(true, false) {
			close(in)
			<-out
		}
		return nil
	}
	errs := make(chan error, 1)
	go func() {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo late"}, nil, 1<<20)
		errs <- err
	}()
	<-in
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if _, ok := containerByID(e, old); ok {
		t.Fatal("the old container is still there")
	}
	close(out)
	if err := <-errs; !errors.Is(err, ErrReset) {
		t.Fatalf("the command got %v, want ErrReset", err)
	}
	if _, err := e.m.Get(sb.ID); err != nil {
		t.Fatalf("the sandbox: %v", err)
	}
}

func TestAStreamedCommandUnderWayAtAResetIsToldSo(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Cmd: "echo one; sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for {
		ev, err := p.Next()
		if err != nil {
			t.Fatalf("before the reset: %v", err)
		}
		if ev.Type == "stdout" {
			break
		}
	}
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	for {
		ev, err := p.Next()
		if err != nil {
			if !errors.Is(err, ErrReset) {
				t.Fatalf("the stream ended with %v, want ErrReset", err)
			}
			return
		}
		if ev.Type == "exit" {
			t.Fatalf("the command ended as if nothing happened: %+v", ev.Exit)
		}
	}
}

func TestAFileWrittenAtAResetIsToldSo(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	body, feed := io.Pipe()
	errs := make(chan error, 1)
	go func() {
		_, err := e.m.WriteFile(ctx, sb.ID, filepath.Join(t.TempDir(), "f"), 0, body)
		errs <- err
	}()
	if _, err := feed.Write([]byte("part one")); err != nil {
		t.Fatal(err)
	}
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	// The rest arrives after the reset, and goes nowhere.
	go func() {
		feed.Write([]byte("part two"))
		feed.Close()
	}()
	select {
	case err := <-errs:
		if !errors.Is(err, ErrReset) {
			t.Fatalf("the upload got %v, want ErrReset", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the upload did not end with the reset")
	}
}

func TestACommandThatArrivesDuringAResetRunsAfterIt(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	var ranIn atomic.Value
	e.eng.ExecIn = func(id string, spec engine.ExecSpec) *engine.ExecStream {
		if len(spec.Argv) == 2 && (spec.Argv[1] == "run" || spec.Argv[1] == "serve") {
			ranIn.Store(id)
		}
		return nil
	}
	started, release := holdBoot(e)
	defer release()
	resets := make(chan error, 1)
	go func() {
		_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
		resets <- err
	}()
	<-started
	runs := make(chan string, 1)
	go func() { runs <- say(t, e.m, sb.ID, "echo later") }()
	select {
	case out := <-runs:
		t.Fatalf("a command ran while the reset had not ended: %q", out)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-resets; err != nil {
		t.Fatal(err)
	}
	if out := <-runs; out != "later" {
		t.Fatalf("the command said %q", out)
	}
	if got, _ := ranIn.Load().(string); got == old || got != containerIDOf(e, sb.ID) {
		t.Fatalf("the command ran in %q; the old container was %s, the new one %s", got, old, containerIDOf(e, sb.ID))
	}
}

func TestAResetThatFailsLeavesTheSandboxAsItWas(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	dir := t.TempDir()
	errs := make(chan error, 1)
	go func() {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "touch " + dir + "/started; sleep 1; echo done"}, nil, 1<<20)
		errs <- err
	}()
	waitFor(t, filepath.Join(dir, "started"))

	e.eng.SetFail("Start", errors.New("no room"))
	if _, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID}); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Fatalf("reset with a container that cannot start: %v", err)
	}
	e.eng.SetFail("Start", nil)
	if got := containerIDOf(e, sb.ID); got != old || len(e.eng.Containers()) != 1 {
		t.Fatalf("after a failed reset the sandbox is in %q (was %s), %d containers", got, old, len(e.eng.Containers()))
	}
	// What ran goes on, as if nothing had happened.
	if err := <-errs; err != nil {
		t.Fatalf("a command under a failed reset: %v", err)
	}
	if s := state(t, e.m, sb.ID); s.Snapshot != "" || s.State != StateRunning {
		t.Fatalf("after a failed reset: %+v", s)
	}
	// It did not keep the snapshot.
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatalf("the snapshot of a failed reset cannot be deleted: %v", err)
	}
}

func TestASnapshotThatAResetUsesCannotBeDeleted(t *testing.T) {
	e := setup(t, 0, nil)
	// The daemon's own count must refuse it: an engine refuses to delete an
	// image only once a container exists, and a delete can come sooner.
	e.eng.RemovesImagesInUse = true
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	started, release := holdBoot(e)
	defer release()
	resets := make(chan error, 1)
	go func() {
		_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
		resets <- err
	}()
	<-started
	var inUse *InUseError
	if err := e.m.DeleteSnapshot(ctx, snap.ID); !errors.As(err, &inUse) {
		t.Fatalf("delete of the snapshot of a reset under way: %v", err)
	}
	release()
	if err := <-resets; err != nil {
		t.Fatal(err)
	}
	// The sandbox is built on it now.
	if err := e.m.DeleteSnapshot(ctx, snap.ID); !errors.As(err, &inUse) {
		t.Fatalf("delete of the snapshot of a reset sandbox: %v", err)
	}
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatalf("delete of the snapshot after the kill: %v", err)
	}
}

func TestAResetLetsGoOfTheSnapshotTheSandboxCameFrom(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	base := mustCreate(t, e.m, CreateRequest{})
	first := mustSnapshot(t, e.m, base.ID)
	sb := mustCreate(t, e.m, CreateRequest{Snapshot: first.ID})
	second := mustSnapshot(t, e.m, sb.ID)
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: second.ID})
	if err := e.m.DeleteSnapshot(ctx, first.ID); err != nil {
		t.Fatalf("the snapshot the sandbox came from is still held after a reset to another: %v", err)
	}
	// A reset to the snapshot it is on already holds it once.
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: second.ID})
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteSnapshot(ctx, second.ID); err != nil {
		t.Fatalf("the snapshot is held after the kill: %v", err)
	}
}

func TestAResetBringsASuspendedSandboxBackOnTheSnapshot(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{SuspendAfter: dur(time.Minute)})
	snap := mustSnapshot(t, e.m, sb.ID)
	suspendOne(t, e, sb.ID)
	if n := len(snapshotImages(e)); n != 2 {
		t.Fatalf("%d saved images while suspended", n)
	}

	got := mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if got.State != StateRunning || got.Snapshot != snap.ID {
		t.Fatalf("after the reset: %+v", got)
	}
	c, ok := containerByID(e, containerIDOf(e, sb.ID))
	if !ok || c.Spec.Image != snapshotRef(snap.ID) {
		t.Fatalf("the new container: %+v", c)
	}
	// The files the suspension saved are nobody's now, and go.
	if imgs := snapshotImages(e); len(imgs) != 1 || imgs[0] != snapshotRef(snap.ID) {
		t.Fatalf("saved images after the reset: %v", imgs)
	}
	e.m.mu.Lock()
	disk := e.m.boxes[sb.ID].Disk
	e.m.mu.Unlock()
	if disk != "" {
		t.Fatalf("the reset sandbox is still on its saved files %s", disk)
	}
	if say(t, e.m, sb.ID, "echo up") != "up" {
		t.Fatal("no command after the reset")
	}
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
}

func TestAPausedSandboxIsNotReset(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	if _, err := e.m.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID}); !errors.Is(err, ErrPaused) {
		t.Fatalf("reset of a paused sandbox: %v", err)
	}
	if s := state(t, e.m, sb.ID); s.State != StatePaused || len(e.eng.Containers()) != 1 {
		t.Fatalf("after a refused reset: %+v", s)
	}
}

// noReset is an engine that cannot reset, as Kubernetes cannot.
type noReset struct{ *enginetest.Fake }

func (noReset) NoReset() string { return "a reset is not built here" }

func TestAResetIsRefusedOnAnEngineThatCannotDoIt(t *testing.T) {
	var fake *enginetest.Fake
	e := setup(t, 0, func(c *Config) {
		fake = c.Engine.(*enginetest.Fake)
		c.Engine = noReset{fake}
	})
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	var unsup *UnsupportedError
	if _, err := e.m.Reset(context.Background(), sb.ID, ResetRequest{Snapshot: snap.ID}); !errors.As(err, &unsup) || unsup.Msg != "a reset is not built here" {
		t.Fatalf("reset on an engine that cannot: %v", err)
	}
	if n := len(fake.Containers()); n != 1 {
		t.Fatalf("%d containers after a refused reset", n)
	}
}

func TestAGPUSandboxKeepsItsGPUsAcrossAReset(t *testing.T) {
	e := setup(t, 2, nil)
	ctx := context.Background()
	other := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	snap := mustSnapshot(t, e.m, sb.ID)
	old, _ := containerByID(e, containerIDOf(e, sb.ID))
	var asked []string
	var mu sync.Mutex
	e.eng.GPUsSeen = func(id string) string {
		mu.Lock()
		asked = append(asked, id)
		mu.Unlock()
		c, _ := containerByID(e, id)
		return guest.GPUsOK + " " + c.Spec.Labels[LabelGPUs]
	}

	got := mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if len(got.GPUs) != 1 || got.GPUs[0].UUID != sb.GPUs[0].UUID || !got.GPUVerified {
		t.Fatalf("GPUs after the reset: %+v, before %+v", got.GPUs, sb.GPUs)
	}
	now := containerIDOf(e, sb.ID)
	c, _ := containerByID(e, now)
	if c.Spec.GPU == nil || !slices.Equal(c.Spec.GPU.DeviceIDs, old.Spec.GPU.DeviceIDs) || c.Spec.Env[gpuEnv] != old.Spec.Env[gpuEnv] {
		t.Fatalf("the new container's GPUs: %+v %v, the old one's %+v", c.Spec.GPU, c.Spec.Env[gpuEnv], old.Spec.GPU)
	}
	if !slices.Contains(asked, now) {
		t.Fatalf("the new container was not asked which GPUs it sees (asked %v)", asked)
	}
	if h := held(e); h[sb.GPUs[0].UUID] != sb.ID || h[other.GPUs[0].UUID] != other.ID || len(h) != 2 {
		t.Fatalf("GPUs held after the reset: %v", h)
	}

	// A new container that sees the wrong GPU is not moved into: the
	// sandbox stays in the one it has, on its GPU.
	e.eng.GPUsSeen = func(string) string { return guest.GPUsOK + " " + other.GPUs[0].UUID }
	if _, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID}); err == nil || !strings.Contains(err.Error(), "sees") {
		t.Fatalf("a reset whose container sees another GPU: %v", err)
	}
	if containerIDOf(e, sb.ID) != now || len(e.eng.Containers()) != 2 {
		t.Fatalf("after the failed reset the sandbox is in %s (was %s), %d containers", containerIDOf(e, sb.ID), now, len(e.eng.Containers()))
	}
	if h := held(e); h[sb.GPUs[0].UUID] != sb.ID {
		t.Fatalf("the failed reset gave the sandbox's GPU back: %v", h)
	}
}

func TestAKillDuringAResetLeavesNothing(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	snap := mustSnapshot(t, e.m, sb.ID)
	started, release := holdBoot(e)
	defer release()
	resets := make(chan error, 1)
	go func() {
		_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
		resets <- err
	}()
	<-started
	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	// The container the reset starts may run on the GPU: it is nobody
	// else's yet.
	if h := held(e); h[sb.GPUs[0].UUID] != sb.ID {
		t.Fatalf("the GPU was given back while a container of the reset could run on it: %v", h)
	}
	release()
	if err := <-resets; !errors.Is(err, ErrNotFound) {
		t.Fatalf("a reset of a sandbox killed meanwhile: %v", err)
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers after the kill", n)
	}
	if h := held(e); len(h) != 0 {
		t.Fatalf("GPUs still held: %v", h)
	}
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatalf("the snapshot is held: %v", err)
	}
}

func TestAResetWaitsForASnapshotAndAForkWaitsForTheReset(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	started, release := holdBoot(e)
	defer release()
	resets := make(chan error, 1)
	go func() {
		_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
		resets <- err
	}()
	<-started
	var committed atomic.Value
	e.eng.OnCommit = func(id string) { committed.Store(id) }
	forks := make(chan error, 1)
	go func() {
		_, err := e.m.Fork(ctx, sb.ID, ForkRequest{})
		forks <- err
	}()
	select {
	case err := <-forks:
		t.Fatalf("a fork ended while the reset had not: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	// Nor is an idle sandbox suspended in the middle of its reset.
	e.clock.Advance(time.Hour)
	if got := e.m.Reclaim(ctx); len(got) != 0 {
		t.Fatalf("suspended during a reset: %v", got)
	}
	release()
	if err := <-resets; err != nil {
		t.Fatal(err)
	}
	if err := <-forks; err != nil {
		t.Fatal(err)
	}
	if got, _ := committed.Load().(string); got != containerIDOf(e, sb.ID) {
		t.Fatalf("the fork copied %q, not the container of the reset sandbox %s", got, containerIDOf(e, sb.ID))
	}
}

func TestAResetTakesAContainerFromAPoolOfTheSnapshot(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	base := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, base.ID)
	sb := mustCreate(t, e.m, CreateRequest{Snapshot: snap.ID, Metadata: map[string]string{"env": "a"}, Timeout: dur(time.Hour)})
	pool := mustPool(t, e, PoolRequest{Snapshot: snap.ID, Size: 1})
	waiting := waitingIDs(e, pool.ID)
	if len(waiting) != 1 {
		t.Fatalf("waiting: %v", waiting)
	}
	e.m.mu.Lock()
	warm := e.m.boxes[waiting[0]].ContainerID
	e.m.mu.Unlock()
	old := containerIDOf(e, sb.ID)
	creates := len(e.eng.Containers())

	got := mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if containerIDOf(e, sb.ID) != warm {
		t.Fatalf("the reset sandbox is in %s, not in the waiting container %s", containerIDOf(e, sb.ID), warm)
	}
	if got.ID != sb.ID || got.Metadata["env"] != "a" || !got.ExpiresAt.Equal(*sb.ExpiresAt) {
		t.Fatalf("the sandbox took what the waiting one was: %+v", got)
	}
	if _, ok := containerByID(e, old); ok || len(e.eng.Containers()) != creates-1 {
		t.Fatalf("containers after a reset from the pool: %d, before %d", len(e.eng.Containers()), creates)
	}
	if ids := waitingIDs(e, pool.ID); len(ids) != 0 {
		t.Fatalf("still waiting: %v", ids)
	}
	if l := e.m.List(); len(l) != 2 {
		t.Fatalf("list: %+v", l)
	}
	if say(t, e.m, sb.ID, "echo warm") != "warm" {
		t.Fatal("no command after a reset from the pool")
	}
	// The pool fills again; the snapshot is held by what is built on it.
	e.m.FillPools(ctx)
	if p, _ := e.m.GetPool(pool.ID); p.Ready != 1 {
		t.Fatalf("the pool after the reset: %+v", p)
	}
	for _, id := range []string{sb.ID, base.ID} {
		if err := e.m.Kill(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.m.DeletePool(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatalf("the snapshot is held after all is gone: %v", err)
	}
}

func TestAResetTakesNoContainerOfAnotherShapeFromAPool(t *testing.T) {
	e := setup(t, 0, nil)
	mustVolume(t, e.m, "data")
	base := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, base.ID)
	off := false
	pool := mustPool(t, e, PoolRequest{Snapshot: snap.ID, Size: 2})
	for name, c := range map[string]struct {
		create CreateRequest
		reset  ResetRequest
	}{
		"other memory":   {CreateRequest{MemoryMB: 512}, ResetRequest{Snapshot: snap.ID}},
		"no network":     {CreateRequest{Network: &off}, ResetRequest{Snapshot: snap.ID}},
		"an environment": {CreateRequest{}, ResetRequest{Snapshot: snap.ID, Env: map[string]string{"A": "1"}}},
		"a volume":       {CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}}, ResetRequest{Snapshot: snap.ID}},
	} {
		sb := mustCreate(t, e.m, c.create)
		mustReset(t, e.m, sb.ID, c.reset)
		if n := len(waitingIDs(e, pool.ID)); n != 2 {
			t.Errorf("%s: a reset took a waiting container (%d wait)", name, n)
		}
	}
}

func TestAResetOfAGPUSandboxTakesNothingFromAPool(t *testing.T) {
	e := setup(t, 1, nil)
	base := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, base.ID)
	pool := mustPool(t, e, PoolRequest{Snapshot: snap.ID, Size: 1, MemoryMB: 8192})
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	got := mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if len(waitingIDs(e, pool.ID)) != 1 || len(got.GPUs) != 1 {
		t.Fatalf("a GPU sandbox took a container without its GPU: %+v", got)
	}
}

func TestADaemonThatStopsInTheMiddleOfAResetComesBackWithOneContainer(t *testing.T) {
	t.Run("before the move", func(t *testing.T) {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{})
		snap := mustSnapshot(t, e.m, sb.ID)
		old := containerIDOf(e, sb.ID)
		started, release := holdBoot(e)
		go e.m.Reset(context.Background(), sb.ID, ResetRequest{Snapshot: snap.ID})
		<-started
		// The daemon stops here, and a new one starts on what is left.
		m2, err := New(context.Background(), e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		release()
		got, err := m2.Get(sb.ID)
		if err != nil || got.Snapshot != "" {
			t.Fatalf("after the restart: %+v %v", got, err)
		}
		m2.mu.Lock()
		in := m2.boxes[sb.ID].ContainerID
		m2.mu.Unlock()
		if in != old {
			t.Fatalf("the sandbox is in %s, was in %s", in, old)
		}
		if cs := e.eng.Containers(); len(cs) != 1 || cs[0].ID != old {
			t.Fatalf("containers after the restart: %+v", cs)
		}
		// A reset asked again ends as the first would have.
		if _, err := m2.Reset(context.Background(), sb.ID, ResetRequest{Snapshot: snap.ID}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("after the move", func(t *testing.T) {
		e := setup(t, 0, nil)
		sb := mustCreate(t, e.m, CreateRequest{})
		snap := mustSnapshot(t, e.m, sb.ID)
		old := containerIDOf(e, sb.ID)
		in, out := make(chan struct{}), make(chan struct{})
		var once atomic.Bool
		e.eng.OnRemove = func(id string) {
			if id == old && once.CompareAndSwap(false, true) {
				close(in)
				<-out
			}
		}
		go e.m.Reset(context.Background(), sb.ID, ResetRequest{Snapshot: snap.ID})
		<-in
		m2, err := New(context.Background(), e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		close(out)
		got, err := m2.Get(sb.ID)
		if err != nil || got.Snapshot != snap.ID {
			t.Fatalf("after the restart: %+v %v", got, err)
		}
		m2.mu.Lock()
		now := m2.boxes[sb.ID].ContainerID
		m2.mu.Unlock()
		if now == old {
			t.Fatal("the sandbox is in the container the reset replaced")
		}
		if cs := e.eng.Containers(); len(cs) != 1 || cs[0].ID != now {
			t.Fatalf("containers after the restart: %+v", cs)
		}
		if err := m2.DeleteSnapshot(context.Background(), snap.ID); err == nil {
			t.Fatal("the snapshot the sandbox is built on was deleted after the restart")
		}
	})
}

func TestAResetThatCannotBeRecordedLeavesTheSandboxAsItWas(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	mend := brokenState(t, e)
	_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
	mend()
	if err == nil || !strings.Contains(err.Error(), "recording the reset") {
		t.Fatalf("a reset that cannot be recorded: %v", err)
	}
	if containerIDOf(e, sb.ID) != old || len(e.eng.Containers()) != 1 {
		t.Fatalf("after it the sandbox is in %s (was %s), %d containers", containerIDOf(e, sb.ID), old, len(e.eng.Containers()))
	}
	if s := state(t, e.m, sb.ID); s.Snapshot != "" {
		t.Fatalf("after it: %+v", s)
	}
	// Nothing of it is left for a pass that removes waste to take.
	e.m.Reconcile(ctx)
	if say(t, e.m, sb.ID, "echo still") != "still" {
		t.Fatal("the sandbox does not run commands")
	}
	if err := e.m.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatalf("the snapshot is held: %v", err)
	}
}

// An old container that the engine does not remove at the reset is kept on
// the list of waste, and goes at the next pass that removes waste.
func TestAnOldContainerThatStaysAfterAResetIsRemovedLater(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	e.eng.SetFail("Remove", errors.New("device or resource busy"))
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	e.eng.SetFail("Remove", nil)
	if _, ok := containerByID(e, old); !ok {
		t.Fatal("the old container is gone although the engine did not remove it")
	}
	e.m.Reconcile(ctx)
	if _, ok := containerByID(e, old); ok {
		t.Fatal("the old container is still there after the waste was removed")
	}
	if say(t, e.m, sb.ID, "echo still") != "still" {
		t.Fatal("the sandbox does not run commands")
	}
}

// A command that had its turn in the old container, and asks for the kept
// connection only after the reset, does not end the kept connection of the
// new container, over which another command runs.
func TestALateCommandOfTheOldContainerLeavesTheNewConnectionAlone(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)

	stale, err := e.m.use(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})

	dir := t.TempDir()
	errs := make(chan error, 1)
	go func() {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "touch " + dir + "/started; sleep 2; echo done"}, nil, 1<<20)
		errs <- err
	}()
	waitFor(t, filepath.Join(dir, "started"))

	// The late command goes on, as runKept does after use.
	if k := e.m.keptFor(ctx, sb.ID, stale.containerID); k != nil {
		t.Fatal("a command of the old container got a connection")
	}
	stale.done()
	select {
	case err := <-errs:
		if err != nil {
			t.Fatalf("the command in the new container: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command in the new container did not end")
	}
	if say(t, e.m, sb.ID, "echo next") != "next" {
		t.Fatal("no command after it")
	}
}

// A command that had its turn in the old container, and waited for the kept
// connection while the reset ran, is told of the reset. It does not run in
// the new container, which is to start from the snapshot alone.
func TestACommandThatWaitedForTheConnectionDuringAResetDoesNotRunAfterIt(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	say(t, e.m, sb.ID, "true")
	e.m.mu.Lock()
	rec := e.m.boxes[sb.ID]
	gate := rec.connGate
	e.m.mu.Unlock()
	// Another command opens the connection now; this one waits for it.
	gate <- struct{}{}
	dir := t.TempDir()
	errs := make(chan error, 1)
	go func() {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "touch " + dir + "/ran"}, nil, 1<<20)
		errs <- err
	}()
	for range 500 {
		e.m.mu.Lock()
		n := len(rec.leases)
		e.m.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	<-gate
	if err := <-errs; !errors.Is(err, ErrReset) {
		t.Fatalf("the command got %v, want ErrReset", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("the command of the old container ran after the reset")
	}
}

// A snapshot asked for while a reset runs is taken after it, and says what
// the new container is.
func TestASnapshotAskedForDuringAResetSaysWhatTheNewContainerIs(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	mustVolume(t, e.m, "data")
	// This image keeps /cache in a volume of its own; the image the
	// sandbox had keeps nothing so.
	e.eng.SetImage("python:3.12", engine.Image{ID: "sha256:py", Arch: "arm64", OS: "linux", Volumes: []string{"/cache"}})
	a := mustCreate(t, e.m, CreateRequest{Image: "python:3.12"})
	b := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	snapA := mustSnapshot(t, e.m, a.ID)
	started, release := holdBoot(e)
	defer release()
	resets := make(chan error, 1)
	go func() {
		_, err := e.m.Reset(ctx, b.ID, ResetRequest{Snapshot: snapA.ID})
		resets <- err
	}()
	<-started
	snaps := make(chan Snapshot, 1)
	go func() {
		s, err := e.m.Snapshot(ctx, b.ID, nil)
		if err != nil {
			t.Error(err)
		}
		snaps <- s
	}()
	time.Sleep(100 * time.Millisecond)
	release()
	if err := <-resets; err != nil {
		t.Fatal(err)
	}
	s := <-snaps
	if s.Image != "python:3.12" {
		t.Fatalf("the snapshot of the reset sandbox says it is of image %q", s.Image)
	}
	if !slices.Contains(s.ExcludedPaths, "/cache") || !slices.Contains(s.ExcludedPaths, "/data") {
		t.Fatalf("the snapshot of the reset sandbox leaves out %v", s.ExcludedPaths)
	}
}

// refuseRemoveOf makes the engine refuse to remove one container until the
// returned function is called.
func refuseRemoveOf(e *env, id string) (allow func()) {
	var refused atomic.Bool
	refused.Store(true)
	e.eng.RefuseRemove = func(target string) error {
		if target == id && refused.Load() {
			return errors.New("device or resource busy")
		}
		return nil
	}
	return func() { refused.Store(false) }
}

// An old container that the engine does not remove has its processes
// stopped before the reset answers. None of them goes on in the sandbox's
// volumes or GPUs after the reset.
func TestAnOldContainerThatIsNotRemovedIsStoppedBeforeTheResetAnswers(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	allow := refuseRemoveOf(e, old)
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	c, ok := containerByID(e, old)
	if !ok {
		t.Fatal("the old container is gone although the engine did not remove it")
	}
	if c.Running {
		t.Fatal("the old container still runs after the reset answered")
	}
	allow()
	e.m.Reconcile(ctx)
	if _, ok := containerByID(e, old); ok {
		t.Fatal("the old container is still there after the waste was removed")
	}
	if say(t, e.m, sb.ID, "echo still") != "still" {
		t.Fatal("the sandbox does not run commands")
	}
}

// When the engine neither removes nor stops the old container, the reset
// says so: its processes may still run. The sandbox is in the new container
// all the same, and a command that had its turn in the old one, but whose
// process the engine starts there only after the reset, does not succeed.
func TestAResetSaysSoWhenTheOldContainerMayStillRun(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	e.m.stopWait = 200 * time.Millisecond
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	in, out := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	e.eng.BeforeExec = func(_ context.Context, spec engine.ExecSpec) error {
		if armed.CompareAndSwap(true, false) {
			close(in)
			<-out
		}
		return nil
	}
	dir := t.TempDir()
	errs := make(chan error, 1)
	go func() {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "touch " + dir + "/ran; echo late"}, nil, 1<<20)
		errs <- err
	}()
	<-in

	allow := refuseRemoveOf(e, old)
	e.eng.SetFail("Kill", errors.New("the engine is busy"))
	_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
	if err == nil || errors.Is(err, ErrReset) || !strings.Contains(err.Error(), "may still run") {
		t.Fatalf("a reset whose old container still runs: %v", err)
	}
	if c, ok := containerByID(e, old); !ok || !c.Running {
		t.Fatal("the test needs the old container to run on")
	}
	if s := state(t, e.m, sb.ID); s.Snapshot != snap.ID || containerIDOf(e, sb.ID) == old {
		t.Fatalf("after the reset: %+v in %s", s, containerIDOf(e, sb.ID))
	}

	close(out)
	if err := <-errs; !errors.Is(err, ErrReset) {
		t.Fatalf("the command that started in the old container got %v, want ErrReset", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("the command ran in the old container after the reset")
	}

	e.eng.SetFail("Kill", nil)
	allow()
	e.m.Reconcile(ctx)
	if _, ok := containerByID(e, old); ok {
		t.Fatal("the old container is still there after the waste was removed")
	}
	if say(t, e.m, sb.ID, "echo still") != "still" {
		t.Fatal("the sandbox does not run commands")
	}
}

// A daemon that stops after a reset is recorded, but before the old
// container of a GPU sandbox is gone, finds that container at its next
// start. When the engine does not remove it then, the GPU stays held while
// it is there, also after the sandbox is killed.
func TestAGPUStaysHeldWhileAContainerAResetReplacedIsLeftAtAStart(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	in, out := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	e.eng.OnRemove = func(id string) {
		if id == old && once.CompareAndSwap(false, true) {
			close(in)
			<-out
		}
	}
	go e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
	<-in
	t.Cleanup(func() { close(out) })
	// The daemon stops here. The next one counts the GPUs afresh, and the
	// engine does not remove the old container.
	allow := refuseRemoveOf(e, old)
	cfg := e.cfg
	alloc, err := gpu.NewAllocator(ctx, prober{{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg.GPUs = alloc
	m2, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	var noGPU *gpu.ErrUnavailable
	if _, err := m2.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); !errors.As(err, &noGPU) {
		t.Fatalf("a new sandbox while the old container is still there: %v", err)
	}
	allow()
	m2.Reconcile(ctx)
	if _, ok := containerByID(e, old); ok {
		t.Fatal("the old container is still there")
	}
	if _, err := m2.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); err != nil {
		t.Fatalf("a new sandbox once the old container is gone: %v", err)
	}
}

// While a container of a sandbox may still run on its GPU, the GPU is no one
// else's: not after a kill during a reset, and not when an older container
// goes while the reset still runs.
func TestAGPUStaysHeldWhileAnyContainerOfAKilledSandboxIsThere(t *testing.T) {
	for _, first := range []string{"the reset ends", "the older container goes"} {
		t.Run(first, func(t *testing.T) {
			e := setup(t, 1, nil)
			ctx := context.Background()
			sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
			snap := mustSnapshot(t, e.m, sb.ID)
			older := containerIDOf(e, sb.ID)
			allow := refuseRemoveOf(e, older)
			mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
			started, release := holdBoot(e)
			defer release()
			resets := make(chan error, 1)
			go func() {
				_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
				resets <- err
			}()
			<-started
			if err := e.m.Kill(ctx, sb.ID); err != nil {
				t.Fatal(err)
			}
			gpuHeld := func(when string) {
				t.Helper()
				if held(e)["GPU-a"] == "" {
					t.Fatalf("the GPU is free %s", when)
				}
			}
			gpuHeld("after the kill")
			if first == "the reset ends" {
				release()
				if err := <-resets; !errors.Is(err, ErrNotFound) {
					t.Fatalf("the reset of a killed sandbox: %v", err)
				}
				gpuHeld("while the older container is still there")
				allow()
				e.m.Reconcile(ctx)
			} else {
				allow()
				e.m.Reconcile(ctx)
				if _, ok := containerByID(e, older); ok {
					t.Fatal("the older container is still there")
				}
				gpuHeld("while the container of the reset starts")
				release()
				if err := <-resets; !errors.Is(err, ErrNotFound) {
					t.Fatalf("the reset of a killed sandbox: %v", err)
				}
			}
			if n := len(e.eng.Containers()); n != 0 {
				t.Fatalf("%d containers are left", n)
			}
			if h := held(e); len(h) != 0 {
				t.Fatalf("the GPU is held with no container on it: %v", h)
			}
		})
	}
}

// A kill that is removing the sandbox's container when the reset's new
// container runs wins: the reset does not move the sandbox into the new
// container, and leaves neither a container nor a held GPU.
func TestAKillUnderWayWhenTheNewContainerRunsWins(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	started, release := holdBoot(e)
	defer release()
	resets := make(chan error, 1)
	go func() {
		_, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
		resets <- err
	}()
	<-started
	in, out := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	e.eng.OnRemove = func(id string) {
		if id == old && once.CompareAndSwap(false, true) {
			close(in)
			<-out
		}
	}
	kills := make(chan error, 1)
	go func() { kills <- e.m.Kill(ctx, sb.ID) }()
	<-in
	release()
	err := <-resets
	close(out)
	if kerr := <-kills; kerr != nil {
		t.Fatal(kerr)
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("a reset of a sandbox that is being killed: %v", err)
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers after the kill", n)
	}
	if h := held(e); len(h) != 0 {
		t.Fatalf("GPUs still held: %v", h)
	}
}

// A reset of a running GPU sandbox whose new container cannot have the
// GPUs says that the sandbox stays as it was. It was not suspended.
func TestARunningGPUSandboxThatCannotBeResetStaysAsItWas(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	snap := mustSnapshot(t, e.m, sb.ID)
	// The next daemon finds no GPU on this host; the sandbox runs on.
	cfg := e.cfg
	cfg.GPUs = nil
	m2, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m2.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID})
	var noGPU *gpu.ErrUnavailable
	if !errors.As(err, &noGPU) || strings.Contains(err.Error(), "suspended") || !strings.Contains(err.Error(), "stays as it was") {
		t.Fatalf("a reset of a running GPU sandbox without its GPU: %v", err)
	}
	if got, err := m2.Get(sb.ID); err != nil || got.State != StateRunning || got.Snapshot != "" {
		t.Fatalf("after it: %+v %v", got, err)
	}
	if say(t, m2, sb.ID, "echo on") != "on" {
		t.Fatal("the sandbox does not run commands")
	}
}

// A reset of a suspended GPU sandbox gives it a GPU again, as a wake does.
func TestAResetOfASuspendedGPUSandboxGivesItAGPU(t *testing.T) {
	e := setup(t, 1, nil)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	snap := mustSnapshot(t, e.m, sb.ID)
	suspendOne(t, e, sb.ID)
	if h := held(e); len(h) != 0 {
		t.Fatalf("a suspended sandbox holds %v", h)
	}
	got := mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if len(got.GPUs) != 1 || !got.GPUVerified {
		t.Fatalf("after the reset: GPUs %+v, verified %v", got.GPUs, got.GPUVerified)
	}
	c, _ := containerByID(e, containerIDOf(e, sb.ID))
	if c.Spec.GPU == nil || len(c.Spec.GPU.DeviceIDs) != 1 || c.Spec.GPU.DeviceIDs[0] != got.GPUs[0].UUID {
		t.Fatalf("the new container's GPUs: %+v", c.Spec.GPU)
	}
	if h := held(e); h[got.GPUs[0].UUID] != sb.ID {
		t.Fatalf("held after the reset: %v", h)
	}
}

// A suspended sandbox whose earlier container is still being removed is not
// reset yet: that container may still run on the GPU the sandbox had, and
// a second GPU for the sandbox would be one too many.
func TestASuspendedSandboxWhoseOldContainerStaysIsNotResetYet(t *testing.T) {
	ctx := context.Background()
	e, eng := faulty(t, 2)
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: dur(time.Minute)})
	snap := mustSnapshot(t, e.m, sb.ID)
	eng.kills.Store(true)
	suspendOne(t, e, sb.ID)
	if _, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID}); err == nil || !strings.Contains(err.Error(), "still being removed") {
		t.Fatalf("a reset while the old container is there: %v", err)
	}
	if h := held(e); len(h) != 1 || h[sb.GPUs[0].UUID] != sb.ID {
		t.Fatalf("held: %v", h)
	}
	eng.kills.Store(false)
	e.m.Reconcile(ctx)
	got := mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if h := held(e); len(got.GPUs) != 1 || len(h) != 1 {
		t.Fatalf("after the reset: GPUs %+v, held %v", got.GPUs, h)
	}
}

// A container that waited in a pool and has stopped is not given to a reset.
func TestAResetTakesNoStoppedContainerFromAPool(t *testing.T) {
	e := setup(t, 0, nil)
	base := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, base.ID)
	sb := mustCreate(t, e.m, CreateRequest{Snapshot: snap.ID})
	pool := mustPool(t, e, PoolRequest{Snapshot: snap.ID, Size: 1})
	waiting := waitingIDs(e, pool.ID)
	if len(waiting) != 1 {
		t.Fatalf("waiting: %v", waiting)
	}
	warm := containerIDOf(e, waiting[0])
	e.eng.Stop(warm)
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if containerIDOf(e, sb.ID) == warm {
		t.Fatal("the reset took a container that has stopped")
	}
	if say(t, e.m, sb.ID, "echo up") != "up" {
		t.Fatal("no command after the reset")
	}
}

// What a client sends to a command that a reset cut is refused with
// ErrReset, as the command's own end is.
func TestInputToACommandAResetCutIsToldSo(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Cmd: "cat", Stdin: true})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if ev, err := p.Next(); err != nil || ev.Type != "started" {
		t.Fatalf("before the reset: %+v %v", ev, err)
	}
	mustReset(t, e.m, sb.ID, ResetRequest{Snapshot: snap.ID})
	if err := p.Write([]byte("after\n")); !errors.Is(err, ErrReset) {
		t.Fatalf("input after the reset: %v", err)
	}
	if err := p.Signal("TERM"); !errors.Is(err, ErrReset) {
		t.Fatalf("a signal after the reset: %v", err)
	}
}

// When the old container runs on after the reset, a command on its kept
// connection does not finish there as if nothing happened: the reset closes
// the connection, and the command is told of the reset.
func TestAKeptCommandInAnOldContainerThatRunsOnIsToldOfTheReset(t *testing.T) {
	e := setup(t, 0, nil)
	e.m.stopWait = 200 * time.Millisecond
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	snap := mustSnapshot(t, e.m, sb.ID)
	old := containerIDOf(e, sb.ID)
	dir := t.TempDir()
	errs := make(chan error, 1)
	go func() {
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "touch " + dir + "/started; sleep 1; echo done"}, nil, 1<<20)
		errs <- err
	}()
	waitFor(t, filepath.Join(dir, "started"))
	allow := refuseRemoveOf(e, old)
	defer allow()
	e.eng.SetFail("Kill", errors.New("the engine is busy"))
	defer e.eng.SetFail("Kill", nil)
	if _, err := e.m.Reset(ctx, sb.ID, ResetRequest{Snapshot: snap.ID}); err == nil {
		t.Fatal("the reset did not say that the old container may still run")
	}
	select {
	case err := <-errs:
		if !errors.Is(err, ErrReset) {
			t.Fatalf("the command on the kept connection got %v, want ErrReset", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not end")
	}
}

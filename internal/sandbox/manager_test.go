package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
	"boxfork/internal/gpu"
	"boxfork/internal/guest"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type prober []gpu.Device

func (p prober) Devices(context.Context) ([]gpu.Device, error) { return p, nil }

// Usage lists every device, idle ones too, as nvidia-smi does.
func (p prober) Usage(context.Context) (map[string]gpu.Usage, error) {
	out := make(map[string]gpu.Usage, len(p))
	for _, d := range p {
		out[d.UUID] = gpu.Usage{}
	}
	return out, nil
}

type env struct {
	m     *Manager
	eng   *enginetest.Fake
	clock *clock
	gpus  *gpu.Allocator
	cfg   Config
}

// setup builds a manager on a fake engine with n GPUs.
func setup(t *testing.T, n int, change func(*Config)) *env {
	t.Helper()
	eng := enginetest.New("ubuntu:24.04", "python:3.12")
	ck := &clock{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
	var devs prober
	for i := 0; i < n; i++ {
		devs = append(devs, gpu.Device{Index: i, UUID: "GPU-" + string(rune('a'+i)), Name: "NVIDIA A100", MemoryMB: 40960})
	}
	var alloc *gpu.Allocator
	if n > 0 {
		var err error
		if alloc, err = gpu.NewAllocator(context.Background(), devs, 0); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{
		Engine:    eng,
		GPUs:      alloc,
		Helper:    func(string) ([]byte, error) { return []byte("helper"), nil },
		StatePath: filepath.Join(t.TempDir(), "state.json"),
		Now:       ck.Now,
	}
	if change != nil {
		change(&cfg)
	}
	m, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &env{m: m, eng: eng, clock: ck, gpus: alloc, cfg: cfg}
}

func mustCreate(t *testing.T, m *Manager, req CreateRequest) Sandbox {
	t.Helper()
	sb, err := m.Create(context.Background(), req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return sb
}

func dur(d time.Duration) *time.Duration { return &d }

func TestCreateRunKill(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Env: map[string]string{"A": "1"}, Metadata: map[string]string{"task": "x"}})

	if !strings.HasPrefix(sb.ID, "sbx_") || sb.State != StateRunning || sb.Image != "ubuntu:24.04" {
		t.Fatalf("unexpected sandbox: %+v", sb)
	}
	if sb.CPUs != 2 || sb.MemoryMB != 1024 || !sb.Network || sb.Isolation != IsolationContainer {
		t.Fatalf("unexpected defaults: %+v", sb)
	}
	if want := e.clock.Now().Add(5 * time.Minute); sb.ExpiresAt == nil || !sb.ExpiresAt.Equal(want) {
		t.Fatalf("expires at %v, want %v", sb.ExpiresAt, want)
	}

	cs := e.eng.Containers()
	if len(cs) != 1 {
		t.Fatalf("want 1 container, got %d", len(cs))
	}
	c := cs[0]
	if got := c.Spec.Entrypoint; len(got) != 2 || got[0] != guest.Path || got[1] != "init" {
		t.Errorf("entrypoint = %v", got)
	}
	if c.Spec.Labels[LabelManaged] != "true" || c.Spec.Labels[LabelID] != sb.ID {
		t.Errorf("labels = %v", c.Spec.Labels)
	}
	if c.Spec.Network != NetworkName || c.Spec.Env["A"] != "1" || c.Spec.PidsLimit != 4096 || c.Spec.MemoryMB != 1024 {
		t.Errorf("spec = %+v", c.Spec)
	}
	if h := c.Files[guest.Path]; string(h.Data) != "helper" || h.Mode != 0o755 {
		t.Errorf("helper file = %+v", h)
	}
	if got := e.eng.Networks(); len(got) != 1 || got[0] != NetworkName {
		t.Errorf("networks = %v", got)
	}

	res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo hi; echo oops >&2; exit 3"}, nil, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "hi\n" || res.Stderr != "oops\n" || res.ExitCode != 3 || res.Truncated {
		t.Fatalf("result = %+v", res)
	}

	if err := e.m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if len(e.eng.Containers()) != 0 {
		t.Error("container still exists after kill")
	}
	if _, err := e.m.Get(sb.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("get after kill: %v", err)
	}
	if err := e.m.Kill(ctx, sb.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second kill: %v", err)
	}
	if _, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("run after kill: %v", err)
	}
}

func TestCreateValidation(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.MaxTimeout = time.Hour })
	ctx := context.Background()
	no := false
	cases := map[string]CreateRequest{
		"negative timeout": {Timeout: dur(-time.Second)},
		"over the cap":     {Timeout: dur(2 * time.Hour)},
		"no timeout":       {Timeout: dur(0)},
		"bad env name":     {Env: map[string]string{"A=B": "1"}},
		"empty env name":   {Env: map[string]string{"": "1"}},
		"negative cpus":    {CPUs: -1},
		"unknown image":    {Image: "nope:1"},
	}
	for name, req := range cases {
		var inv *InvalidError
		if _, err := e.m.Create(ctx, req); !errors.As(err, &inv) {
			t.Errorf("%s: want an InvalidError, got %v", name, err)
		}
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers left by rejected requests", n)
	}
	var unavailable *gpu.ErrUnavailable
	if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); !errors.As(err, &unavailable) {
		t.Errorf("gpu on a host without one: %v", err)
	}

	sb := mustCreate(t, e.m, CreateRequest{Image: "python:3.12", CPUs: 0.5, MemoryMB: 256, Network: &no, Timeout: dur(time.Minute)})
	c := e.eng.Containers()[0]
	if c.Spec.Network != "none" || c.Spec.Image != "python:3.12" || c.Spec.CPUs != 0.5 || c.Spec.MemoryMB != 256 {
		t.Errorf("spec = %+v", c.Spec)
	}
	if sb.Network || len(e.eng.Networks()) != 0 {
		t.Errorf("a sandbox without network still got one: %+v, %v", sb, e.eng.Networks())
	}
}

func TestFailedCreateLeavesNothing(t *testing.T) {
	for _, op := range []string{"EnsureImage", "EnsureNetwork", "Create", "CopyIn", "Start", "Exec"} {
		t.Run(op, func(t *testing.T) {
			e := setup(t, 1, nil)
			ctx := context.Background()
			e.eng.SetFail(op, errors.New("boom"))
			if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); err == nil {
				t.Fatal("create succeeded")
			}
			if n := len(e.eng.Containers()); n != 0 {
				t.Errorf("%d containers left behind", n)
			}
			if n := len(e.m.List()); n != 0 {
				t.Errorf("%d sandboxes recorded", n)
			}
			// The GPU must have been given back.
			e.eng.SetFail(op, nil)
			sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
			if len(sb.GPUs) != 1 {
				t.Errorf("gpus = %v", sb.GPUs)
			}
		})
	}
}

func TestGPUsAreExclusive(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	first := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	if len(first.GPUs) != 1 || first.GPUs[0].UUID != "GPU-a" || first.MemoryMB != 8192 {
		t.Fatalf("first = %+v", first)
	}
	spec := e.eng.Containers()[0].Spec
	if spec.GPU == nil || spec.GPU.Driver != "nvidia" || len(spec.GPU.DeviceIDs) != 1 || spec.GPU.DeviceIDs[0] != "GPU-a" {
		t.Fatalf("gpu request = %+v", spec.GPU)
	}

	var unavailable *gpu.ErrUnavailable
	if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); !errors.As(err, &unavailable) {
		t.Fatalf("second GPU sandbox: %v", err)
	}
	// A CPU sandbox is unaffected.
	mustCreate(t, e.m, CreateRequest{})

	// A kill that does not remove the container must not free the GPU.
	e.eng.SetFail("Remove", errors.New("engine is down"))
	if err := e.m.Kill(ctx, first.ID); err == nil {
		t.Fatal("kill reported success while the container remains")
	}
	if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); !errors.As(err, &unavailable) {
		t.Fatalf("GPU was handed out while its sandbox still runs: %v", err)
	}
	if _, err := e.m.Get(first.ID); err != nil {
		t.Fatalf("the unkilled sandbox was forgotten: %v", err)
	}

	e.eng.SetFail("Remove", nil)
	if err := e.m.Kill(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	third := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	if third.GPUs[0].UUID != "GPU-a" {
		t.Fatalf("third = %+v", third)
	}
}

func TestCDIDeviceNames(t *testing.T) {
	e := setup(t, 2, func(c *Config) { c.GPUDriver = "cdi" })
	mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 2}})
	g := e.eng.Containers()[0].Spec.GPU
	if g.Driver != "cdi" || len(g.DeviceIDs) != 2 || g.DeviceIDs[0] != "nvidia.com/gpu=0" || g.DeviceIDs[1] != "nvidia.com/gpu=1" {
		t.Fatalf("gpu request = %+v", g)
	}
}

func TestTimeoutSweep(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	short := mustCreate(t, e.m, CreateRequest{Timeout: dur(10 * time.Second), GPU: &gpu.Request{Count: 1}})
	long := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Hour)})
	forever := mustCreate(t, e.m, CreateRequest{Timeout: dur(0)})
	if forever.ExpiresAt != nil {
		t.Fatalf("a sandbox without a timeout has an expiry: %v", forever.ExpiresAt)
	}

	e.clock.Advance(9 * time.Second)
	if got := e.m.Sweep(ctx); len(got) != 0 {
		t.Fatalf("swept early: %v", got)
	}
	e.clock.Advance(time.Second)
	if got := e.m.Sweep(ctx); len(got) != 1 || got[0] != short.ID {
		t.Fatalf("swept %v, want %s", got, short.ID)
	}
	if len(e.eng.Containers()) != 2 {
		t.Errorf("containers = %d, want 2", len(e.eng.Containers()))
	}
	// Its GPU is free again.
	mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})

	e.clock.Advance(1000 * time.Hour)
	e.m.Sweep(ctx)
	if _, err := e.m.Get(long.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the one-hour sandbox outlived its timeout: %v", err)
	}
	if _, err := e.m.Get(forever.ID); err != nil {
		t.Errorf("the sandbox without a timeout was swept: %v", err)
	}
}

func TestSweepRetriesAFailedKill(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Second)})
	e.clock.Advance(time.Minute)
	e.eng.SetFail("Remove", errors.New("engine is down"))
	if got := e.m.Sweep(ctx); len(got) != 0 {
		t.Fatalf("swept %v while the engine refused", got)
	}
	e.eng.SetFail("Remove", nil)
	if got := e.m.Sweep(ctx); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("retry swept %v", got)
	}
}

func TestPauseStopsTheClock(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Minute)})
	e.clock.Advance(10 * time.Second)

	paused, err := e.m.Pause(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if paused.State != StatePaused || paused.ExpiresAt != nil {
		t.Fatalf("paused = %+v", paused)
	}
	if !e.eng.Containers()[0].Paused {
		t.Fatal("the container was not paused")
	}
	if _, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "true"}, nil, 10); !errors.Is(err, ErrPaused) {
		t.Fatalf("run while paused: %v", err)
	}
	if _, err := e.m.Stat(ctx, sb.ID, "/"); !errors.Is(err, ErrPaused) {
		t.Fatalf("stat while paused: %v", err)
	}

	e.clock.Advance(24 * time.Hour)
	if got := e.m.Sweep(ctx); len(got) != 0 {
		t.Fatalf("a paused sandbox was swept: %v", got)
	}

	resumed, err := e.m.Resume(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := e.clock.Now().Add(50 * time.Second); resumed.State != StateRunning || resumed.ExpiresAt == nil || !resumed.ExpiresAt.Equal(want) {
		t.Fatalf("resumed = %+v, want expiry %v", resumed, want)
	}
	if res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo back"}, nil, 100); err != nil || res.Stdout != "back\n" {
		t.Fatalf("run after resume: %+v, %v", res, err)
	}
	// Pausing twice or resuming twice changes nothing.
	if again, err := e.m.Resume(ctx, sb.ID); err != nil || !again.ExpiresAt.Equal(*resumed.ExpiresAt) {
		t.Fatalf("second resume: %+v, %v", again, err)
	}
}

func TestSetTimeout(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Minute)})
	e.clock.Advance(50 * time.Second)

	got, err := e.m.SetTimeout(sb.ID, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if want := e.clock.Now().Add(10 * time.Minute); !got.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %v, want %v", got.ExpiresAt, want)
	}
	e.clock.Advance(5 * time.Minute)
	if swept := e.m.Sweep(ctx); len(swept) != 0 {
		t.Fatalf("swept %v after the timeout was extended", swept)
	}
	if got, err = e.m.SetTimeout(sb.ID, 0); err != nil || got.ExpiresAt != nil {
		t.Fatalf("no timeout: %+v, %v", got, err)
	}
	var inv *InvalidError
	if _, err := e.m.SetTimeout(sb.ID, -1); !errors.As(err, &inv) {
		t.Errorf("negative timeout: %v", err)
	}
	if _, err := e.m.SetTimeout("sbx_missing", time.Minute); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing sandbox: %v", err)
	}

	// On a paused sandbox the new timeout starts when it resumes.
	if _, err := e.m.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.SetTimeout(sb.ID, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Hour)
	resumed, err := e.m.Resume(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := e.clock.Now().Add(30 * time.Second); resumed.ExpiresAt == nil || !resumed.ExpiresAt.Equal(want) {
		t.Fatalf("resumed expiry = %v, want %v", resumed.ExpiresAt, want)
	}
}

func TestMaxSandboxes(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.MaxSandboxes = 2 })
	ctx := context.Background()
	a := mustCreate(t, e.m, CreateRequest{})
	mustCreate(t, e.m, CreateRequest{})
	var limit *LimitError
	if _, err := e.m.Create(ctx, CreateRequest{}); !errors.As(err, &limit) {
		t.Fatalf("third sandbox: %v", err)
	}
	if err := e.m.Kill(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, e.m, CreateRequest{})
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still running", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStreamingExec(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})

	t.Run("stdin", func(t *testing.T) {
		p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Argv: []string{"cat"}, Stdin: true})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		ev, err := p.Next()
		if err != nil || ev.Type != "started" || ev.PID <= 0 {
			t.Fatalf("first event = %+v, %v", ev, err)
		}
		if err := p.Write([]byte("one\ntwo\n")); err != nil {
			t.Fatal(err)
		}
		if err := p.CloseStdin(); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		for {
			ev, err := p.Next()
			if err != nil {
				t.Fatal(err)
			}
			if ev.Type == "stdout" {
				out.Write(ev.Data)
			}
			if ev.Type == "exit" {
				if ev.Exit.ExitCode != 0 {
					t.Fatalf("exit = %+v", ev.Exit)
				}
				break
			}
		}
		if out.String() != "one\ntwo\n" {
			t.Fatalf("stdout = %q", out.String())
		}
		if _, err := p.Next(); err != io.EOF {
			t.Fatalf("after exit: %v", err)
		}
	})

	t.Run("signal", func(t *testing.T) {
		p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Argv: []string{"sleep", "60"}})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		if ev, err := p.Next(); err != nil || ev.Type != "started" {
			t.Fatalf("first event = %+v, %v", ev, err)
		}
		var inv *InvalidError
		if err := p.Signal("NOPE"); !errors.As(err, &inv) {
			t.Fatalf("bad signal: %v", err)
		}
		if err := p.Signal("TERM"); err != nil {
			t.Fatal(err)
		}
		ev, err := p.Next()
		if err != nil || ev.Type != "exit" || ev.Exit.Signal != "SIGTERM" || ev.Exit.ExitCode != 143 {
			t.Fatalf("exit event = %+v (%+v), %v", ev, ev.Exit, err)
		}
	})

	t.Run("close kills the command", func(t *testing.T) {
		p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Cmd: "sleep 60 & sleep 60"})
		if err != nil {
			t.Fatal(err)
		}
		ev, err := p.Next()
		if err != nil || ev.Type != "started" {
			t.Fatalf("first event = %+v, %v", ev, err)
		}
		if !alive(ev.PID) {
			t.Fatal("the command is not running")
		}
		p.Close()
		waitGone(t, ev.PID)
	})

	t.Run("command timeout", func(t *testing.T) {
		res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "sleep 60", TimeoutMS: 200}, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		if !res.TimedOut || res.ExitCode != 137 {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("cannot start", func(t *testing.T) {
		res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Argv: []string{"/no/such/program"}}, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != 127 || res.Error == "" {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("bad specs", func(t *testing.T) {
		var inv *InvalidError
		for _, spec := range []guest.RunSpec{{}, {Cmd: "true", Argv: []string{"true"}}, {Cmd: "true", TimeoutMS: -1}} {
			if _, err := e.m.Exec(ctx, sb.ID, spec); !errors.As(err, &inv) {
				t.Errorf("%+v: %v", spec, err)
			}
		}
	})
}

func TestRunStdinTruncationAndCancel(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	ctx := context.Background()

	res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "tr a-z A-Z"}, []byte("shout"), 100)
	if err != nil || res.Stdout != "SHOUT" {
		t.Fatalf("stdin run: %+v, %v", res, err)
	}

	res, err = e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "head -c 5000 /dev/zero | tr '\\0' x; printf '\\377' >&2"}, nil, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || len(res.Stdout) != 1000 || res.Stdout != strings.Repeat("x", 1000) {
		t.Fatalf("truncated=%v len=%d", res.Truncated, len(res.Stdout))
	}
	if res.Stderr != "�" {
		t.Fatalf("invalid UTF-8 was passed through: %q", res.Stderr)
	}

	cctx, cancel := context.WithCancel(ctx)
	started := time.Now()
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	_, err = e.m.Run(cctx, sb.ID, guest.RunSpec{Cmd: "sleep 60"}, nil, 100)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled run: %v", err)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("cancel took %s", took)
	}
}

type brokenReader struct{ sent bool }

func (b *brokenReader) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, "partial"), nil
	}
	return 0, io.ErrUnexpectedEOF
}

func TestFiles(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	ctx := context.Background()
	dir := t.TempDir()

	data := make([]byte, 700<<10) // more than two frames
	rand.Read(data)
	path := filepath.Join(dir, "a", "b", "blob.bin")
	n, err := e.m.WriteFile(ctx, sb.ID, path, 0o600, bytes.NewReader(data))
	if err != nil || n != int64(len(data)) {
		t.Fatalf("write: %d, %v", n, err)
	}
	onDisk, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(onDisk, data) {
		t.Fatalf("the file on disk differs: %v", err)
	}

	r, size, err := e.m.ReadFile(ctx, sb.ID, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	r.Close()
	if err != nil || size != int64(len(data)) || !bytes.Equal(got, data) {
		t.Fatalf("read back %d bytes (size %d): %v", len(got), size, err)
	}

	st, err := e.m.Stat(ctx, sb.ID, path)
	if err != nil || st.Type != "file" || st.Size != int64(len(data)) || st.Mode != 0o600 {
		t.Fatalf("stat = %+v, %v", st, err)
	}

	if err := e.m.Mkdir(ctx, sb.ID, filepath.Join(dir, "a", "empty")); err != nil {
		t.Fatal(err)
	}
	entries, err := e.m.ListDir(ctx, sb.ID, filepath.Join(dir, "a"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("list = %+v, %v", entries, err)
	}
	if empty, err := e.m.ListDir(ctx, sb.ID, filepath.Join(dir, "a", "empty")); err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty list = %#v, %v", empty, err)
	}

	moved := filepath.Join(dir, "moved", "blob.bin")
	if err := e.m.Rename(ctx, sb.ID, path, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(moved); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Remove(ctx, sb.ID, filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(moved); !os.IsNotExist(err) {
		t.Fatalf("still there after remove: %v", err)
	}

	code := func(err error) string {
		var fe *FSError
		if errors.As(err, &fe) {
			return fe.Code
		}
		return "not an FSError: " + err.Error()
	}
	if _, _, err := e.m.ReadFile(ctx, sb.ID, filepath.Join(dir, "missing")); err == nil || code(err) != guest.CodeNotFound {
		t.Errorf("read missing: %v", err)
	}
	if _, _, err := e.m.ReadFile(ctx, sb.ID, dir); err == nil || code(err) != guest.CodeIsDir {
		t.Errorf("read a directory: %v", err)
	}
	if _, err := e.m.WriteFile(ctx, sb.ID, dir, 0, strings.NewReader("x")); err == nil || code(err) != guest.CodeIsDir {
		t.Errorf("write over a directory: %v", err)
	}
	if err := e.m.Remove(ctx, sb.ID, filepath.Join(dir, "missing")); err == nil || code(err) != guest.CodeNotFound {
		t.Errorf("remove missing: %v", err)
	}
	var inv *InvalidError
	if _, err := e.m.Stat(ctx, sb.ID, ""); !errors.As(err, &inv) {
		t.Errorf("empty path: %v", err)
	}
	if err := e.m.Rename(ctx, sb.ID, dir, ""); !errors.As(err, &inv) {
		t.Errorf("rename without a target: %v", err)
	}

	// An upload that breaks off must not leave a file, whole or partial.
	target := filepath.Join(dir, "upload.txt")
	if _, err := e.m.WriteFile(ctx, sb.ID, target, 0, &brokenReader{}); err == nil {
		t.Fatal("a broken upload reported success")
	}
	time.Sleep(100 * time.Millisecond) // the helper cleans up after the stream closes
	left, _ := os.ReadDir(dir)
	for _, de := range left {
		if strings.Contains(de.Name(), "upload") || strings.Contains(de.Name(), "boxfork-write") {
			t.Errorf("a broken upload left %s behind", de.Name())
		}
	}
}

func TestRestartRecovery(t *testing.T) {
	e := setup(t, 2, nil)
	ctx := context.Background()
	keep := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, Timeout: dur(time.Hour)})
	died := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	paused := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Minute)})
	if _, err := e.m.Pause(ctx, paused.ID); err != nil {
		t.Fatal(err)
	}

	containerOf := map[string]string{}
	for _, c := range e.eng.Containers() {
		containerOf[c.Spec.Labels[LabelID]] = c.ID
	}
	// While the daemon is down: one container dies, and a container appears
	// that carries the label but that no record knows.
	e.eng.Stop(containerOf[died.ID])
	stray, _ := e.eng.Create(ctx, engine.CreateSpec{Name: "boxfork-sbx_stray", Labels: map[string]string{LabelManaged: "true", LabelID: "sbx_stray"}})
	e.eng.Start(ctx, stray)
	// And one that is not boxfork's at all.
	other, _ := e.eng.Create(ctx, engine.CreateSpec{Labels: map[string]string{"app": "db"}})
	e.eng.Start(ctx, other)

	alloc, err := gpu.NewAllocator(ctx, prober{
		{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960},
		{Index: 1, UUID: "GPU-b", Name: "NVIDIA A100", MemoryMB: 40960},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.cfg
	cfg.GPUs = alloc
	m2, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	list := m2.List()
	if len(list) != 2 {
		t.Fatalf("recovered %d sandboxes, want 2: %+v", len(list), list)
	}
	got, err := m2.Get(keep.ID)
	if err != nil || got.ExpiresAt == nil || !got.ExpiresAt.Equal(*keep.ExpiresAt) || len(got.GPUs) != 1 {
		t.Fatalf("kept sandbox = %+v, %v", got, err)
	}
	if p, err := m2.Get(paused.ID); err != nil || p.State != StatePaused || p.ExpiresAt != nil {
		t.Fatalf("paused sandbox = %+v, %v", p, err)
	}
	if _, err := m2.Get(died.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the dead sandbox was recovered: %v", err)
	}
	ids := map[string]bool{}
	for _, c := range e.eng.Containers() {
		ids[c.ID] = true
	}
	if ids[stray] {
		t.Error("the stray boxfork container was not removed")
	}
	if !ids[other] {
		t.Error("a container that is not boxfork's was removed")
	}

	// The survivor still owns its GPU; the dead one's is free.
	status := alloc.Status(ctx)
	owners := map[string]string{}
	for _, s := range status {
		owners[s.UUID] = s.SandboxID
	}
	if owners[keep.GPUs[0].UUID] != keep.ID {
		t.Errorf("GPU owners after restart = %v", owners)
	}
	if owners[died.GPUs[0].UUID] != "" {
		t.Errorf("the dead sandbox still holds a GPU: %v", owners)
	}

	// The recovered sandbox still works.
	if res, err := m2.Run(ctx, keep.ID, guest.RunSpec{Cmd: "echo alive"}, nil, 100); err != nil || res.Stdout != "alive\n" {
		t.Fatalf("run after restart: %+v, %v", res, err)
	}
}

// An engine that ignores the label filter must not cost the host its other
// containers.
func TestOnlyOwnContainersAreEverRemoved(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	mine := mustCreate(t, e.m, CreateRequest{})
	var theirs []string
	for _, labels := range []map[string]string{nil, {"app": "db"}, {LabelManaged: "false"}, {LabelID: "sbx_lookalike"}} {
		id, _ := e.eng.Create(ctx, engine.CreateSpec{Labels: labels})
		e.eng.Start(ctx, id)
		theirs = append(theirs, id)
	}
	// Started by hand from a snapshot's image, whose labels it inherits.
	byHand, _ := e.eng.Create(ctx, engine.CreateSpec{Name: "quirky_hopper", Labels: map[string]string{LabelManaged: "true", LabelID: mine.ID, LabelGPUs: "GPU-a"}})
	e.eng.Start(ctx, byHand)
	theirs = append(theirs, byHand)
	stopped, _ := e.eng.Create(ctx, engine.CreateSpec{Labels: map[string]string{"app": "batch"}})
	theirs = append(theirs, stopped)

	e.eng.IgnoreFilter = true
	m2, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	m2.Reconcile(ctx)
	e.clock.Advance(1000 * time.Hour)
	m2.Sweep(ctx)

	left := map[string]bool{}
	for _, c := range e.eng.Containers() {
		left[c.ID] = true
	}
	for _, id := range theirs {
		if !left[id] {
			t.Errorf("container %s, which is not boxfork's, was removed", id)
		}
	}
	if _, err := m2.Get(mine.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the expired sandbox was not swept: %v", err)
	}
	if len(left) != len(theirs) {
		t.Errorf("%d containers left, want the %d that are not boxfork's", len(left), len(theirs))
	}
}

func TestDamagedStateFile(t *testing.T) {
	e := setup(t, 0, nil)
	if err := os.WriteFile(e.cfg.StatePath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(context.Background(), e.cfg); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("a damaged state file was accepted: %v", err)
	}
}

func TestStateFileHoldsNoEnvironment(t *testing.T) {
	e := setup(t, 0, nil)
	mustCreate(t, e.m, CreateRequest{Env: map[string]string{"TOKEN": "s3cret-value"}})
	b, err := os.ReadFile(e.cfg.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "s3cret-value") {
		t.Fatal("an environment value was written to the state file")
	}
	if info, _ := os.Stat(e.cfg.StatePath); info.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode = %v", info.Mode().Perm())
	}
}

func TestReconcile(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	healthy := mustCreate(t, e.m, CreateRequest{})
	if got := e.m.Reconcile(ctx); len(got) != 0 {
		t.Fatalf("reconcile removed healthy sandboxes: %v", got)
	}
	for _, c := range e.eng.Containers() {
		if c.Spec.Labels[LabelID] == sb.ID {
			e.eng.Stop(c.ID)
		}
	}
	if got := e.m.Reconcile(ctx); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("reconcile removed %v, want %s", got, sb.ID)
	}
	if _, err := e.m.Get(healthy.ID); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
}

func TestVanishedContainer(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.Remove(ctx, e.eng.Containers()[0].ID)
	if _, err := e.m.Pause(ctx, sb.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pause of a vanished sandbox: %v", err)
	}
	if _, err := e.m.Get(sb.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a vanished sandbox is still listed: %v", err)
	}
}

// The trial container runs an image that may ask for every GPU, so it must hide them.
func TestTrialContainerHidesGPUs(t *testing.T) {
	ctx := context.Background()
	helper := func(string) ([]byte, error) { return []byte("helper"), nil }
	const image = "nvidia/cuda:12.4.0-base-ubuntu22.04"
	eng := enginetest.New(image)
	eng.Runtimes = []string{"runc", "runsc"}
	var seen []string
	eng.OnRemove = func(id string) {
		for _, c := range eng.Containers() {
			if c.ID == id {
				seen = append(seen, c.Spec.Env[gpuEnv])
			}
		}
	}
	d, err := Detect(ctx, eng, "auto", image, helper)
	if err != nil || d.Runtime != "runsc" {
		t.Fatalf("detect: %+v, %v", d, err)
	}
	if len(seen) != 1 || seen[0] != "void" {
		t.Errorf("trial container %s = %q, want \"void\"", gpuEnv, seen)
	}
}

func TestDetect(t *testing.T) {
	ctx := context.Background()
	helper := func(string) ([]byte, error) { return []byte("helper"), nil }
	const image = "ubuntu:24.04"
	engineWith := func(runtimes ...string) *enginetest.Fake {
		eng := enginetest.New(image)
		eng.Runtimes = runtimes
		return eng
	}
	noTrace := func(t *testing.T, eng *enginetest.Fake) {
		t.Helper()
		if n := len(eng.Containers()); n != 0 {
			t.Errorf("detection left %d containers behind", n)
		}
	}

	t.Run("no gVisor", func(t *testing.T) {
		eng := engineWith("runc")
		if d, err := Detect(ctx, eng, "auto", image, helper); err != nil || d.Runtime != "" || d.Isolation != IsolationContainer || d.Note != "" {
			t.Errorf("auto: %+v, %v", d, err)
		}
		if _, err := Detect(ctx, eng, "gvisor", image, helper); err == nil {
			t.Error("gvisor was required, is missing, and that was accepted")
		}
		if len(eng.Pulled) != 0 {
			t.Errorf("an image was pulled although there was nothing to try: %v", eng.Pulled)
		}
	})

	t.Run("gVisor works", func(t *testing.T) {
		for _, want := range []string{"auto", "", "gvisor"} {
			eng := engineWith("runc", "runsc")
			d, err := Detect(ctx, eng, want, image, helper)
			if err != nil || d.Runtime != "runsc" || d.Isolation != IsolationGVisor || d.Note != "" {
				t.Errorf("%q: %+v, %v", want, d, err)
			}
			noTrace(t, eng)
		}
	})

	// Podman lists runsc whether or not it is installed.
	t.Run("gVisor listed but not working", func(t *testing.T) {
		eng := engineWith("runc", "runsc")
		eng.BrokenRuntimes = map[string]bool{"runsc": true}
		d, err := Detect(ctx, eng, "auto", image, helper)
		if err != nil || d.Runtime != "" || d.Isolation != IsolationContainer || !strings.Contains(d.Note, "not found") {
			t.Errorf("auto: %+v, %v", d, err)
		}
		noTrace(t, eng)
		if _, err := Detect(ctx, eng, "gvisor", image, helper); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("gvisor required but broken: %v", err)
		}
		noTrace(t, eng)
	})

	// Podman's Docker-compatible API goes further: it accepts the name and
	// starts the container with its default runtime.
	t.Run("gVisor accepted but not used", func(t *testing.T) {
		eng := engineWith("crun", "runsc")
		eng.IgnoreRuntime = true
		d, err := Detect(ctx, eng, "auto", image, helper)
		if err != nil || d.Runtime != "" || d.Isolation != IsolationContainer || !strings.Contains(d.Note, `"oci"`) {
			t.Errorf("auto: %+v, %v", d, err)
		}
		noTrace(t, eng)
		if _, err := Detect(ctx, eng, "gvisor", image, helper); err == nil || !strings.Contains(err.Error(), `"oci"`) {
			t.Errorf("gvisor required but not used: %v", err)
		}
		noTrace(t, eng)
	})

	// Not knowing must never turn into plain containers.
	t.Run("the trial cannot run", func(t *testing.T) {
		for _, op := range []string{"EnsureImage", "Remove"} {
			eng := engineWith("runc", "runsc")
			eng.SetFail(op, errors.New("boom"))
			for _, want := range []string{"auto", "gvisor"} {
				if d, err := Detect(ctx, eng, want, image, helper); err == nil {
					t.Errorf("%s failing, %q: no error, got %+v", op, want, d)
				}
			}
		}
		eng := engineWith("runc", "runsc")
		noHelper := func(string) ([]byte, error) { return nil, errors.New("no helper for this machine") }
		if d, err := Detect(ctx, eng, "auto", image, noHelper); err == nil {
			t.Errorf("no helper: no error, got %+v", d)
		}
	})

	// The process isolation mode is never picked by itself: it holds less
	// than a container, so only an operator who asks for it gets it, on a
	// machine whatever it can run. Every engine an auto run meets answers
	// with one of the two container isolations, and asking for the mode by
	// name here is refused, because the daemon sets it up itself.
	t.Run("auto never picks the process isolation mode", func(t *testing.T) {
		for _, runtimes := range [][]string{{"runc"}, {"runc", "runsc"}, {"crun"}, nil} {
			for _, want := range []string{"", "auto"} {
				eng := engineWith(runtimes...)
				d, err := Detect(ctx, eng, want, image, helper)
				if err != nil {
					t.Fatalf("%q with runtimes %v: %v", want, runtimes, err)
				}
				if d.Isolation != IsolationContainer && d.Isolation != IsolationGVisor {
					t.Errorf("%q with runtimes %v picked the %q isolation", want, runtimes, d.Isolation)
				}
			}
		}
		if _, err := Detect(ctx, engineWith("runc"), IsolationProcess, image, helper); err == nil || !strings.Contains(err.Error(), "sets up itself") {
			t.Errorf("asking Detect for the process isolation mode answered %v", err)
		}
	})

	t.Run("container on request", func(t *testing.T) {
		eng := engineWith("runc", "runsc")
		d, err := Detect(ctx, eng, "container", image, helper)
		if err != nil || d.Runtime != "" || d.Isolation != IsolationContainer {
			t.Errorf("%+v, %v", d, err)
		}
		if len(eng.Pulled) != 0 {
			t.Errorf("an image was pulled for plain containers: %v", eng.Pulled)
		}
	})

	t.Run("unknown isolation", func(t *testing.T) {
		if _, err := Detect(ctx, engineWith("runc", "runsc"), "vm", image, helper); err == nil {
			t.Error("an unknown isolation was accepted")
		}
	})

	e := setup(t, 0, func(c *Config) { c.Runtime, c.Isolation = "runsc", IsolationGVisor })
	sb := mustCreate(t, e.m, CreateRequest{})
	if sb.Isolation != IsolationGVisor || e.eng.Containers()[0].Spec.Runtime != "runsc" {
		t.Errorf("sandbox isolation %q, runtime %q", sb.Isolation, e.eng.Containers()[0].Spec.Runtime)
	}

	// Every sandbox is checked, not only the trial at startup: an engine that
	// stops honouring the runtime must not yield a sandbox called gVisor.
	e.eng.IgnoreRuntime = true
	if got, err := e.m.Create(ctx, CreateRequest{}); err == nil || !strings.Contains(err.Error(), `"oci"`) {
		t.Errorf("a sandbox the engine ran without gVisor was accepted: %+v, %v", got, err)
	}
	if n := len(e.eng.Containers()); n != 1 {
		t.Errorf("%d containers, want only the first sandbox's", n)
	}
	if n := len(e.m.List()); n != 1 {
		t.Errorf("%d sandboxes recorded, want 1", n)
	}
}

func TestCheckNetwork(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	if isolated, err := e.m.CheckNetwork(ctx); err != nil || !isolated {
		t.Fatalf("isolating engine: %v, %v", isolated, err)
	}
	if got := e.eng.Networks(); len(got) != 1 || got[0] != NetworkName {
		t.Fatalf("networks = %v", got)
	}
	e.eng.OpenNetwork = true
	if isolated, err := e.m.CheckNetwork(ctx); err != nil || isolated {
		t.Fatalf("engine that does not isolate: %v, %v", isolated, err)
	}
	e.eng.SetFail("EnsureNetwork", errors.New("boom"))
	if isolated, err := e.m.CheckNetwork(ctx); err == nil || isolated {
		t.Fatalf("failing engine: %v, %v", isolated, err)
	}
}

// endless is output that never contains a newline and never stops.
type endless struct{ read *int64 }

func (e endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	atomic.AddInt64(e.read, int64(len(p)))
	return len(p), nil
}

func fakeHelper(stdout io.Reader) *engine.ExecStream {
	return &engine.ExecStream{
		Stdin:  io.Discard,
		Stdout: stdout,
		Stderr: func() string { return "" },
		Closer: io.NopCloser(nil),
	}
}

// Code in a sandbox can replace the helper. Whatever answers in its place
// must not be able to make the daemon read without end.
func TestAHostileHelperCannotExhaustMemory(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{})

	var read int64
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream { return fakeHelper(endless{&read}) }
	calls := map[string]func() error{
		"stat":  func() error { _, err := e.m.Stat(ctx, sb.ID, "/x"); return err },
		"list":  func() error { _, err := e.m.ListDir(ctx, sb.ID, "/x"); return err },
		"read":  func() error { _, _, err := e.m.ReadFile(ctx, sb.ID, "/x"); return err },
		"write": func() error { _, err := e.m.WriteFile(ctx, sb.ID, "/x", 0, strings.NewReader("x")); return err },
	}
	for name, call := range calls {
		atomic.StoreInt64(&read, 0)
		err := call()
		var fe *FSError
		if !errors.As(err, &fe) || fe.Code != CodeTooLarge {
			t.Errorf("%s: %v", name, err)
		}
		if got := atomic.LoadInt64(&read); got > maxAnswer+(1<<20) {
			t.Errorf("%s: read %d bytes of an answer limited to %d", name, got, maxAnswer)
		}
	}

	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		return fakeHelper(strings.NewReader(`{"ok":true,"size":-5}` + "\n"))
	}
	if _, _, err := e.m.ReadFile(ctx, sb.ID, "/x"); err == nil {
		t.Error("a negative size was accepted")
	}
}

func TestAGPUStaysHeldWhileItsContainerCannotBeRemoved(t *testing.T) {
	ctx := context.Background()
	var unavailable *gpu.ErrUnavailable
	wantGPU := CreateRequest{GPU: &gpu.Request{Count: 1}}

	t.Run("a create that fails half-way", func(t *testing.T) {
		e := setup(t, 1, nil)
		e.eng.SetFail("Exec", errors.New("helper does not answer"))
		e.eng.SetFail("Remove", errors.New("engine is busy"))
		if _, err := e.m.Create(ctx, wantGPU); err == nil {
			t.Fatal("create succeeded")
		}
		if n := len(e.eng.Containers()); n != 1 {
			t.Fatalf("%d containers, want the one that could not be removed", n)
		}
		e.eng.SetFail("Exec", nil)
		if _, err := e.m.Create(ctx, wantGPU); !errors.As(err, &unavailable) {
			t.Fatalf("the GPU was handed out while its first container still exists: %v", err)
		}
		// Still refused while the engine keeps refusing.
		e.m.Reconcile(ctx)
		if _, err := e.m.Create(ctx, wantGPU); !errors.As(err, &unavailable) {
			t.Fatalf("after a failed retry: %v", err)
		}
		e.eng.SetFail("Remove", nil)
		e.m.Reconcile(ctx)
		if n := len(e.eng.Containers()); n != 0 {
			t.Fatalf("%d containers left after the retry", n)
		}
		mustCreate(t, e.m, wantGPU)
	})

	t.Run("a leftover found at startup", func(t *testing.T) {
		e := setup(t, 1, nil)
		sb := mustCreate(t, e.m, wantGPU)
		if got := e.eng.Containers()[0].Spec.Labels[LabelGPUs]; got != "GPU-a" {
			t.Fatalf("GPU label = %q", got)
		}
		// The record is lost; the container, with its GPU, is not.
		if err := os.Remove(e.cfg.StatePath); err != nil {
			t.Fatal(err)
		}
		alloc, err := gpu.NewAllocator(ctx, prober{{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960}}, 0)
		if err != nil {
			t.Fatal(err)
		}
		cfg := e.cfg
		cfg.GPUs = alloc
		e.eng.SetFail("Remove", errors.New("engine is busy"))
		m2, err := New(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m2.Get(sb.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the lost sandbox is listed: %v", err)
		}
		if _, err := m2.Create(ctx, wantGPU); !errors.As(err, &unavailable) {
			t.Fatalf("the GPU of a container that still exists was handed out: %v", err)
		}
		e.eng.SetFail("Remove", nil)
		m2.Reconcile(ctx)
		if n := len(e.eng.Containers()); n != 0 {
			t.Fatalf("%d containers left after the retry", n)
		}
		mustCreate(t, m2, wantGPU)
	})
}

// The engine can create the container and the answer never arrive, for
// example when the caller hangs up at that moment.
func TestACreateWhoseAnswerIsLostLeavesNoContainer(t *testing.T) {
	ctx := context.Background()
	wantGPU := CreateRequest{GPU: &gpu.Request{Count: 1}}

	e := setup(t, 1, nil)
	e.eng.Lose = map[string]bool{"Create": true}
	if _, err := e.m.Create(ctx, wantGPU); err == nil {
		t.Fatal("create succeeded")
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers left behind", n)
	}
	e.eng.Lose = nil
	mustCreate(t, e.m, wantGPU)

	// And when that container cannot be removed either, its GPU waits.
	e = setup(t, 1, nil)
	e.eng.Lose = map[string]bool{"Create": true}
	e.eng.SetFail("Remove", errors.New("engine is busy"))
	if _, err := e.m.Create(ctx, wantGPU); err == nil {
		t.Fatal("create succeeded")
	}
	e.eng.Lose = nil
	var unavailable *gpu.ErrUnavailable
	if _, err := e.m.Create(ctx, wantGPU); !errors.As(err, &unavailable) {
		t.Fatalf("the GPU was handed out while the lost container exists: %v", err)
	}
	e.eng.SetFail("Remove", nil)
	e.m.Reconcile(ctx)
	if n := len(e.eng.Containers()); n != 0 {
		t.Fatalf("%d containers left after the retry", n)
	}
	mustCreate(t, e.m, wantGPU)
}

func TestPauseAndResumeSurviveALostAnswer(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Minute)})
	// A caller that has already hung up.
	gone, cancel := context.WithCancel(context.Background())
	cancel()

	e.eng.Lose = map[string]bool{"Pause": true, "Unpause": true}
	got, err := e.m.Pause(gone, sb.ID)
	if err != nil || got.State != StatePaused || got.ExpiresAt != nil {
		t.Fatalf("pause: %+v, %v", got, err)
	}
	if !e.eng.Containers()[0].Paused {
		t.Fatal("the container is not paused")
	}
	e.clock.Advance(time.Hour)
	got, err = e.m.Resume(gone, sb.ID)
	if err != nil || got.State != StateRunning || got.ExpiresAt == nil || !got.ExpiresAt.Equal(e.clock.Now().Add(time.Minute)) {
		t.Fatalf("resume: %+v, %v", got, err)
	}
	if e.eng.Containers()[0].Paused {
		t.Fatal("the container is still paused")
	}
	if res, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "echo ok"}, nil, 100); err != nil || res.Stdout != "ok\n" {
		t.Fatalf("run after resume: %+v, %v", res, err)
	}

	// A real refusal is still an error, and changes nothing.
	e.eng.Lose = nil
	e.eng.SetFail("Pause", errors.New("cgroup freezer is unavailable"))
	if got, err := e.m.Pause(context.Background(), sb.ID); err == nil {
		t.Fatalf("a refused pause reported success: %+v", got)
	}
	if got, _ := e.m.Get(sb.ID); got.State != StateRunning || got.ExpiresAt == nil {
		t.Fatalf("after a refused pause: %+v", got)
	}
}

// A container paused or resumed behind the daemon's back.
func TestReconcileCorrectsThePausedState(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Minute)})
	cid := e.eng.Containers()[0].ID

	e.eng.Pause(ctx, cid)
	e.m.Reconcile(ctx)
	if got, _ := e.m.Get(sb.ID); got.State != StatePaused || got.ExpiresAt != nil {
		t.Fatalf("after an outside pause: %+v", got)
	}
	e.clock.Advance(1000 * time.Hour)
	if swept := e.m.Sweep(ctx); len(swept) != 0 {
		t.Fatalf("a paused sandbox was swept: %v", swept)
	}
	e.eng.Unpause(ctx, cid)
	e.m.Reconcile(ctx)
	got, _ := e.m.Get(sb.ID)
	if got.State != StateRunning || got.ExpiresAt == nil || !got.ExpiresAt.Equal(e.clock.Now().Add(time.Minute)) {
		t.Fatalf("after an outside resume: %+v", got)
	}
}

// A timeout extended while the sweep is busy with another sandbox counts.
func TestSweepHonoursWhatChangedSinceItLooked(t *testing.T) {
	e := setup(t, 0, nil)
	ctx := context.Background()
	a := mustCreate(t, e.m, CreateRequest{Timeout: dur(10 * time.Second)})
	b := mustCreate(t, e.m, CreateRequest{Timeout: dur(10 * time.Second)})
	owner := map[string]string{}
	for _, c := range e.eng.Containers() {
		owner[c.ID] = c.Spec.Labels[LabelID]
	}
	e.clock.Advance(time.Minute)

	var dyingErrs []error
	calls := 0
	e.eng.OnRemove = func(containerID string) {
		calls++
		if calls > 1 {
			return
		}
		dying, other := a.ID, b.ID
		if owner[containerID] == b.ID {
			dying, other = b.ID, a.ID
		}
		if _, err := e.m.SetTimeout(other, time.Hour); err != nil {
			t.Errorf("extending the other sandbox: %v", err)
		}
		// Nothing is promised about the one being removed.
		_, err1 := e.m.SetTimeout(dying, time.Hour)
		_, err2 := e.m.Pause(ctx, dying)
		_, err3 := e.m.Exec(ctx, dying, guest.RunSpec{Cmd: "true"})
		dyingErrs = []error{err1, err2, err3}
	}
	swept := e.m.Sweep(ctx)
	if len(swept) != 1 || len(e.m.List()) != 1 || len(e.eng.Containers()) != 1 {
		t.Fatalf("swept %v; %d sandboxes and %d containers remain, want 1 and 1", swept, len(e.m.List()), len(e.eng.Containers()))
	}
	if left := e.m.List()[0]; left.ID == swept[0] || !left.ExpiresAt.Equal(e.clock.Now().Add(time.Hour)) {
		t.Fatalf("the survivor is %+v", left)
	}
	if len(dyingErrs) != 3 {
		t.Fatal("the removal hook did not run")
	}
	for i, err := range dyingErrs {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("call %d on a sandbox being removed: %v", i, err)
		}
	}
}

func TestSandboxesOnlySeeTheGPUsTheyWereGiven(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 2, nil)
	callerEnv := map[string]string{"A": "1"}
	mustCreate(t, e.m, CreateRequest{Env: callerEnv})
	mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	cs := e.eng.Containers()
	if got := cs[0].Spec.Env[gpuEnv]; got != "void" {
		t.Errorf("a sandbox without GPUs has %s=%q", gpuEnv, got)
	}
	if cs[0].Spec.Env["A"] != "1" || len(callerEnv) != 1 {
		t.Errorf("env = %v, caller's map = %v", cs[0].Spec.Env, callerEnv)
	}
	if got := cs[1].Spec.Env[gpuEnv]; got != "GPU-a" {
		t.Errorf("a sandbox with one GPU has %s=%q", gpuEnv, got)
	}
	var inv *InvalidError
	if _, err := e.m.Create(ctx, CreateRequest{Env: map[string]string{gpuEnv: "all"}}); !errors.As(err, &inv) {
		t.Errorf("a caller set %s: %v", gpuEnv, err)
	}

	// With CDI the engine attaches the devices itself.
	e = setup(t, 1, func(c *Config) { c.GPUDriver = "cdi" })
	mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	if got := e.eng.Containers()[0].Spec.Env[gpuEnv]; got != "void" {
		t.Errorf("with CDI, %s=%q", gpuEnv, got)
	}
}

func TestConfigAndStateEdges(t *testing.T) {
	ctx := context.Background()

	// A limit below the built-in default must not make plain requests fail.
	e := setup(t, 0, func(c *Config) { c.MaxTimeout = time.Minute })
	sb := mustCreate(t, e.m, CreateRequest{})
	if sb.ExpiresAt == nil || !sb.ExpiresAt.Equal(e.clock.Now().Add(time.Minute)) {
		t.Errorf("expiry = %v, want the one-minute limit", sb.ExpiresAt)
	}

	var inv *InvalidError
	for _, ref := range []string{"ubuntu:24.04?force=1", "../etc", "a b", "-x", "img#frag", "a/../b"} {
		if _, err := e.m.Create(ctx, CreateRequest{Image: ref}); !errors.As(err, &inv) {
			t.Errorf("image %q: %v", ref, err)
		}
	}
	if pulled := e.eng.Pulled; len(pulled) != 1 {
		t.Errorf("bad image references reached the engine: %v", pulled)
	}

	// A state file with an empty entry is survivable.
	if err := os.WriteFile(e.cfg.StatePath, []byte(`{"version":1,"sandboxes":[null,{}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(ctx, e.cfg); err != nil {
		t.Errorf("a state file with empty entries: %v", err)
	}
}

// A daemon that starts on a host that lists no GPUs now, for example with
// nvidia-smi missing from the service's PATH after a driver change, keeps the
// GPU sandboxes that still run: their containers and their files are there.
func TestARestartThatFindsNoGPUsKeepsTheGPUSandboxesThatRun(t *testing.T) {
	e := setup(t, 1, nil)
	ctx := context.Background()
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}, Timeout: dur(time.Hour)})
	containers := len(e.eng.Containers())

	cfg := e.cfg
	cfg.GPUs = nil
	m2, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := m2.Get(sb.ID)
	if err != nil || len(got.GPUs) != 1 || got.State != StateRunning {
		t.Fatalf("the GPU sandbox after the restart: %+v, %v", got, err)
	}
	if n := len(e.eng.Containers()); n != containers {
		t.Fatalf("%d containers after the restart, %d before", n, containers)
	}
	if res, err := m2.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo alive"}, nil, 100); err != nil || res.Stdout != "alive\n" {
		t.Fatalf("run after the restart: %+v, %v", res, err)
	}
	// No other sandbox gets a GPU from a host that lists none.
	if _, err := m2.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); err == nil {
		t.Fatal("a GPU sandbox was made on a host that lists no GPUs")
	}
	if err := m2.Kill(ctx, sb.ID); err != nil {
		t.Fatalf("killing the kept GPU sandbox: %v", err)
	}
}

// TestADaemonThatHoldsNoLimitReportsNone is the process isolation mode,
// whose engine holds a sandbox to no number of CPUs and no amount of
// memory. A sandbox there reports none, a request that asks for one is
// refused with the reason, and a pool is held to the same.
func TestADaemonThatHoldsNoLimitReportsNone(t *testing.T) {
	const why = "nothing holds a sandbox to a limit here"
	e := setup(t, 0, func(c *Config) { c.NoLimits = why })
	sb := mustCreate(t, e.m, CreateRequest{Image: "ubuntu:24.04"})
	if sb.CPUs != 0 || sb.MemoryMB != 0 {
		t.Errorf("the sandbox reports %v CPUs and %d MiB, which nothing holds it to", sb.CPUs, sb.MemoryMB)
	}
	for _, req := range []CreateRequest{{Image: "ubuntu:24.04", CPUs: 1}, {Image: "ubuntu:24.04", MemoryMB: 512}} {
		_, err := e.m.Create(context.Background(), req)
		var inv *InvalidError
		if !errors.As(err, &inv) || !strings.Contains(err.Error(), why) {
			t.Errorf("a request for %v CPUs and %d MiB was answered %v, want a refusal that says why", req.CPUs, req.MemoryMB, err)
		}
	}
	if _, _, err := e.m.SetPool(context.Background(), PoolRequest{Image: "ubuntu:24.04", Size: 1, MemoryMB: 512}); err == nil || !strings.Contains(err.Error(), why) {
		t.Errorf("a pool that asked for memory was answered %v, want a refusal that says why", err)
	}
	p, _, err := e.m.SetPool(context.Background(), PoolRequest{Image: "ubuntu:24.04", Size: 1})
	if err != nil {
		t.Fatalf("a pool that asked for no limit: %v", err)
	}
	if p.CPUs != 0 || p.MemoryMB != 0 {
		t.Errorf("the pool reports %v CPUs and %d MiB, which nothing holds its sandboxes to", p.CPUs, p.MemoryMB)
	}
}

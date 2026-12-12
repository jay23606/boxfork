package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/engine/enginetest"
	"boxfork/internal/gpu"
	"boxfork/internal/sandbox"
)

// A sandbox that is suspended while idle, as a caller of the API sees it.
func TestSuspendedSandboxesOverTheAPI(t *testing.T) {
	ctx := context.Background()
	alloc, err := gpu.NewAllocator(ctx, prober{{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ahead atomic.Int64
	start := time.Now()
	mgr, err := sandbox.New(ctx, sandbox.Config{
		Engine:    enginetest.New("ubuntu:24.04"),
		GPUs:      alloc,
		Helper:    func(string) ([]byte, error) { return []byte("helper"), nil },
		StatePath: filepath.Join(t.TempDir(), "state.json"),
		Now:       func() time.Time { return start.Add(time.Duration(ahead.Load())) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer((&Server{Manager: mgr, GPUs: alloc, Key: testKey}).Handler())
	t.Cleanup(ts.Close)
	c := &client{t: t, base: ts.URL, key: testKey}
	idle := func(want int) {
		t.Helper()
		ahead.Add(int64(time.Minute))
		if got := mgr.Reclaim(ctx); len(got) != want {
			t.Fatalf("suspended %v, want %d", got, want)
		}
	}
	get := func(id string) sandbox.Sandbox {
		t.Helper()
		return sandboxFrom(t, c.want(http.StatusOK, "GET", "/v1/sandboxes/"+id, nil))
	}

	for _, body := range []string{`{"suspend_after_seconds": 5}`, `{"suspend_after_seconds": -1}`, `{"suspend_after_seconds": "10m"}`} {
		if status, out := c.do("POST", "/v1/sandboxes", body); status != http.StatusBadRequest || errCode(t, out) != "invalid_request" {
			t.Errorf("%s: %d %s", body, status, out)
		}
	}
	if sb := c.create(`{}`); sb.SuspendAfterSeconds != 0 {
		t.Errorf("left out: %d", sb.SuspendAfterSeconds)
	} else {
		c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
	}

	sb := c.create(`{"gpu": 1, "suspend_after_seconds": 60, "timeout_seconds": 0}`)
	if sb.SuspendAfterSeconds != 60 || !sb.GPUVerified || len(sb.GPUs) != 1 {
		t.Fatalf("created: %+v", sb)
	}
	ep := "/v1/sandboxes/" + sb.ID

	idle(1)
	if got := get(sb.ID); got.State != sandbox.StateSuspended || len(got.GPUs) != 0 || got.GPUVerified {
		t.Fatalf("suspended: %+v", got)
	}
	var gpus struct{ GPUs []gpu.Status }
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/gpus", nil), &gpus)
	if len(gpus.GPUs) != 1 || gpus.GPUs[0].SandboxID != "" {
		t.Fatalf("GPUs with the sandbox suspended: %+v", gpus)
	}
	// It is listed, as what it is.
	var list struct{ Sandboxes []sandbox.Sandbox }
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/sandboxes", nil), &list)
	if len(list.Sandboxes) != 1 || list.Sandboxes[0].State != sandbox.StateSuspended {
		t.Fatalf("list: %+v", list)
	}

	// A command just works, a moment later than usual.
	var res sandbox.Result
	json.Unmarshal(c.want(http.StatusOK, "POST", ep+"/exec", map[string]any{"cmd": "echo back"}), &res)
	if res.Stdout != "back\n" {
		t.Fatalf("command on a suspended sandbox: %+v", res)
	}
	if got := get(sb.ID); got.State != sandbox.StateRunning || len(got.GPUs) != 1 || !got.GPUVerified {
		t.Fatalf("back: %+v", got)
	}

	// With its GPU taken meanwhile, the caller is told what is in the way,
	// whatever it tries, and the sandbox is still there afterwards.
	idle(1)
	taker := c.create(`{"gpu": 1}`)
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{"POST", ep + "/exec", map[string]any{"cmd": "true"}},
		{"GET", ep + "/files?path=/etc/hostname", nil},
		{"POST", ep + "/resume", nil},
		{"POST", ep + "/pause", nil},
		{"POST", ep + "/snapshot", nil},
		{"POST", ep + "/fork", map[string]any{"count": 1, "gpu": 0}},
	} {
		status, out := c.do(req.method, req.path, req.body)
		if status != http.StatusConflict || errCode(t, out) != "gpu_unavailable" || !strings.Contains(string(out), "was suspended while it sat idle") {
			t.Errorf("%s %s with its GPU taken: %d %s", req.method, req.path, status, out)
		}
	}
	if got := get(sb.ID); got.State != sandbox.StateSuspended {
		t.Fatalf("after the refusals: %+v", got)
	}
	c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+taker.ID, nil)

	// Resuming brings it back ahead of the first command.
	if got := sandboxFrom(t, c.want(http.StatusOK, "POST", ep+"/resume", nil)); got.State != sandbox.StateRunning || len(got.GPUs) != 1 {
		t.Fatalf("resumed: %+v", got)
	}
	// Its timeout can be changed while it is suspended, and it can be killed.
	idle(1)
	c.want(http.StatusOK, "POST", ep+"/timeout", map[string]any{"timeout_seconds": 600})
	if got := get(sb.ID); got.State != sandbox.StateSuspended || got.ExpiresAt == nil {
		t.Fatalf("after a new timeout: %+v", got)
	}
	c.want(http.StatusNoContent, "DELETE", ep, nil)
	c.want(http.StatusNotFound, "GET", ep, nil)
}

func TestGPUCheckFailedOnWakeKeepsSandboxSuspended(t *testing.T) {
	ctx := context.Background()
	alloc, err := gpu.NewAllocator(ctx, prober{{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ahead atomic.Int64
	start := time.Now()
	eng := enginetest.New("ubuntu:24.04")
	mgr, err := sandbox.New(ctx, sandbox.Config{
		Engine:    eng,
		GPUs:      alloc,
		Helper:    func(string) ([]byte, error) { return []byte("helper"), nil },
		StatePath: filepath.Join(t.TempDir(), "state.json"),
		Now:       func() time.Time { return start.Add(time.Duration(ahead.Load())) },
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Manager: mgr, GPUs: alloc, Key: testKey}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	c := &client{t: t, base: ts.URL, key: testKey, eng: eng, srv: srv}
	sb := c.create(`{"gpu": 1, "suspend_after_seconds": 10, "timeout_seconds": 0}`)
	ahead.Add(int64(10 * time.Second))
	if got := mgr.Reclaim(ctx); len(got) != 1 || got[0] != sb.ID {
		t.Fatalf("suspend the sandbox before wake: %v", got)
	}
	if got := sandboxFrom(t, c.want(http.StatusOK, "GET", "/v1/sandboxes/"+sb.ID, nil)); got.State != sandbox.StateSuspended {
		t.Fatalf("before wake: %+v", got)
	}

	c.eng.GPUsSeen = func(string) string { return "ERR Failed to initialize NVML" }
	status, out := c.do("POST", "/v1/sandboxes/"+sb.ID+"/exec", map[string]any{"cmd": "true"})
	if status != http.StatusBadGateway || errCode(t, out) != "gpu_check_failed" {
		t.Fatalf("a failed GPU check while waking: %d %s", status, out)
	}
	got := sandboxFrom(t, c.want(http.StatusOK, "GET", "/v1/sandboxes/"+sb.ID, nil))
	if got.ID != sb.ID || got.State != sandbox.StateSuspended {
		t.Fatalf("after the failed wake, sandbox should stay suspended: %+v", got)
	}
}

// A suspended sandbox whose volume is gone cannot come back. That is said
// as a conflict about the sandbox, not as "not found": a caller asking
// whether a file exists must not read it as "no such file".
func TestASuspendedSandboxThatCannotComeBackOverTheAPI(t *testing.T) {
	ctx := context.Background()
	var ahead atomic.Int64
	start := time.Now()
	eng := enginetest.New("ubuntu:24.04")
	mgr, err := sandbox.New(ctx, sandbox.Config{
		Engine:    eng,
		Helper:    func(string) ([]byte, error) { return []byte("helper"), nil },
		StatePath: filepath.Join(t.TempDir(), "state.json"),
		Now:       func() time.Time { return start.Add(time.Duration(ahead.Load())) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer((&Server{Manager: mgr, Key: testKey}).Handler())
	t.Cleanup(ts.Close)
	c := &client{t: t, base: ts.URL, key: testKey}
	c.want(http.StatusCreated, "POST", "/v1/volumes", map[string]string{"name": "data"})
	sb := c.create(`{"volumes": [{"name": "data", "path": "/data"}], "suspend_after_seconds": 60, "timeout_seconds": 0}`)
	ahead.Add(int64(time.Minute))
	if got := mgr.Reclaim(ctx); len(got) != 1 {
		t.Fatalf("suspended %v", got)
	}
	eng.DropVolume("boxfork-vol-data")
	ep := "/v1/sandboxes/" + sb.ID
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{"POST", ep + "/exec", map[string]any{"cmd": "true"}},
		{"GET", ep + "/files/stat?path=/etc/hostname", nil},
		{"GET", ep + "/files?path=/etc/hostname", nil},
		{"POST", ep + "/resume", nil},
	} {
		status, out := c.do(req.method, req.path, req.body)
		if status != http.StatusConflict || errCode(t, out) != "sandbox_stuck" || !strings.Contains(string(out), "data") || !strings.Contains(string(out), "stays suspended") {
			t.Errorf("%s %s with its volume gone: %d %s", req.method, req.path, status, out)
		}
	}
	// It is still there, and comes back when the volume does.
	if got := sandboxFrom(t, c.want(http.StatusOK, "GET", ep, nil)); got.State != sandbox.StateSuspended {
		t.Fatalf("after the refusals: %+v", got)
	}
	c.want(http.StatusCreated, "POST", "/v1/volumes", map[string]string{"name": "data"})
	if got := sandboxFrom(t, c.want(http.StatusOK, "POST", ep+"/resume", nil)); got.State != sandbox.StateRunning {
		t.Fatalf("resumed: %+v", got)
	}
}

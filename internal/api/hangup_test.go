package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentbox/internal/engine"
	"agentbox/internal/engine/enginetest"
	"agentbox/internal/gpu"
	"agentbox/internal/guest"
	"agentbox/internal/sandbox"
)

// caller is a request's context that says its caller has hung up from a
// chosen moment on. Nothing is woken by it, as nothing is woken when a
// caller goes just as the last step of its request ends.
type caller struct {
	context.Context
	gone atomic.Bool
}

func (c *caller) Err() error {
	if c.gone.Load() {
		return context.Canceled
	}
	return nil
}

type twoGPUs struct{}

func (twoGPUs) Devices(context.Context) ([]gpu.Device, error) {
	return []gpu.Device{
		{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960},
		{Index: 1, UUID: "GPU-b", Name: "NVIDIA A100", MemoryMB: 40960},
	}, nil
}

func (twoGPUs) Usage(context.Context) (map[string]gpu.Usage, error) {
	return map[string]gpu.Usage{"GPU-a": {}, "GPU-b": {}}, nil
}

// A caller that hangs up just as its sandbox is ready never learns the
// sandbox's id. Left alone it would hold its GPU until it timed out, or for
// ever with no timeout.
func TestASandboxItsCallerNeverHeardOfIsRemoved(t *testing.T) {
	eng := enginetest.New("ubuntu:24.04")
	alloc, err := gpu.NewAllocator(context.Background(), twoGPUs{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := sandbox.New(context.Background(), sandbox.Config{
		Engine: eng, GPUs: alloc, GPUCheck: sandbox.GPUCheckOff,
		Helper:    func(string) ([]byte, error) { return []byte("helper"), nil },
		StatePath: filepath.Join(t.TempDir(), "state.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Manager: mgr, GPUs: alloc, Key: testKey, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := s.Handler()
	never := time.Duration(0)
	kept, err := mgr.Create(context.Background(), sandbox.CreateRequest{Timeout: &never})
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct{ path, body string }{
		"create":          {"/v1/sandboxes", `{"gpu": 1, "timeout_seconds": 0}`},
		"fork":            {"/v1/sandboxes/" + kept.ID + "/fork", `{"count": 2, "gpu": 1}`},
		"the create tool": {"/v1/tools/sandbox_create", `{"gpu": 1, "timeout_seconds": 0}`},
		"the fork tool":   {"/v1/tools/sandbox_fork", `{"sandbox_id": "` + kept.ID + `", "count": 2, "gpu": 1}`},
	} {
		ctx := &caller{Context: context.Background()}
		// The last thing a new sandbox is asked is whether its helper
		// answers. The caller goes while that is under way.
		// Copies of a fork are started side by side, so the count is shared.
		var probes atomic.Int32
		last := int32(strings.Count(c.body, `"count": 2`) + 1)
		eng.ExecIn = func(_ string, spec engine.ExecSpec) *engine.ExecStream {
			if len(spec.Argv) == 2 && spec.Argv[0] == guest.Path && spec.Argv[1] == "version" {
				if probes.Add(1) == last {
					ctx.gone.Store(true)
				}
			}
			return nil
		}
		req := httptest.NewRequest("POST", c.path, strings.NewReader(c.body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+testKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		eng.ExecIn = nil

		if l := mgr.List(); len(l) != 1 || l[0].ID != kept.ID {
			t.Errorf("%s: sandboxes left after the caller hung up: %+v", name, l)
		}
		if n := len(eng.Containers()); n != 1 {
			t.Errorf("%s: %d containers left", name, n)
		}
		for _, st := range alloc.Status(context.Background()) {
			if st.SandboxID != "" {
				t.Errorf("%s: %s is still held by %s", name, st.UUID, st.SandboxID)
			}
		}
		if rec.Body.Len() != 0 {
			t.Errorf("%s: a caller that had gone was answered %s", name, rec.Body)
		}
	}

	// A caller that is still there gets its sandbox as ever.
	req := httptest.NewRequest("POST", "/v1/sandboxes", strings.NewReader(`{"gpu": 1}`))
	req.Header.Set("Authorization", "Bearer "+testKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || len(mgr.List()) != 2 {
		t.Fatalf("a create whose caller stayed: %d %s", rec.Code, rec.Body)
	}
}

// Input that is not text reaches the command byte for byte.
func TestExecStdinThatIsNotText(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	ep := "/v1/sandboxes/" + sb.ID + "/exec"
	raw := make([]byte, 1024)
	for i := range raw {
		raw[i] = byte(i)
	}
	out := filepath.Join(t.TempDir(), "got.bin")
	var res sandbox.Result
	json.Unmarshal(c.want(http.StatusOK, "POST", ep, map[string]any{
		"argv": []string{"sh", "-c", `cat > "$0"`, out}, "stdin_base64": base64.StdEncoding.EncodeToString(raw),
	}), &res)
	got, err := os.ReadFile(out)
	if err != nil || res.ExitCode != 0 || string(got) != string(raw) {
		t.Fatalf("%d bytes arrived of 1024 (%v, exit %d)", len(got), err, res.ExitCode)
	}

	// Empty input is input: the command sees the end of it and is not left
	// waiting.
	res = sandbox.Result{}
	json.Unmarshal(c.want(http.StatusOK, "POST", ep, map[string]any{"cmd": "cat; echo done", "stdin_base64": "", "timeout_seconds": 20}), &res)
	if res.Stdout != "done\n" || res.TimedOut {
		t.Fatalf("with empty input: %+v", res)
	}

	for name, body := range map[string]string{
		"both kinds of stdin": `{"cmd": "cat", "stdin": "a", "stdin_base64": "YQ=="}`,
		"not base64":          `{"cmd": "cat", "stdin_base64": "not base64!"}`,
	} {
		status, out := c.do("POST", ep, body)
		if status != http.StatusBadRequest || errCode(t, out) != "invalid_request" {
			t.Errorf("%s: %d %s", name, status, out)
		}
	}
}

// A download says what the file's permission bits are, so that a copy of a
// script can be a script.
func TestADownloadCarriesTheFilesMode(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	dir := t.TempDir()
	for name, mode := range map[string]os.FileMode{"script.sh": 0o755, "secret": 0o600, "empty": 0o644} {
		path := filepath.Join(dir, name)
		content := "x"
		if name == "empty" {
			content = "" // read by a different path in the helper
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(path, mode)
		req, _ := http.NewRequest("GET", c.base+"/v1/sandboxes/"+sb.ID+"/files?path="+url.QueryEscape(path), nil)
		req.Header.Set("Authorization", "Bearer "+c.key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if got := res.Header.Get(ModeHeader); res.StatusCode != 200 || got != octal(mode) {
			t.Errorf("%s: status %d, mode header %q, want %q", name, res.StatusCode, got, octal(mode))
		}
	}
}

func octal(m os.FileMode) string {
	const digits = "01234567"
	p := uint32(m.Perm())
	return string([]byte{'0', digits[p>>6&7], digits[p>>3&7], digits[p&7]})
}

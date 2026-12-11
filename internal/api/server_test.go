package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
	"boxfork/internal/gpu"
	"boxfork/internal/sandbox"
)

const testKey = "abx_test_key_0123456789abcdef"

type prober []gpu.Device

func (p prober) Devices(context.Context) ([]gpu.Device, error) { return p, nil }
func (p prober) Usage(context.Context) (map[string]gpu.Usage, error) {
	return map[string]gpu.Usage{"GPU-a": {MemoryUsedMB: 10}}, nil
}

type client struct {
	t    *testing.T
	base string
	key  string
	// eng is the test engine the daemon runs on, for a test that makes the
	// engine behave in a certain way.
	eng *enginetest.Fake
	// srv is the daemon's own server, for a test that serves it in another
	// way than the plain test server does.
	srv *Server
}

func newServer(t *testing.T, change func(*Server)) *client {
	t.Helper()
	alloc, err := gpu.NewAllocator(context.Background(), prober{{Index: 0, UUID: "GPU-a", Name: "NVIDIA A100", MemoryMB: 40960}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	eng := enginetest.New("ubuntu:24.04")
	mgr, err := sandbox.New(context.Background(), sandbox.Config{
		Engine:    eng,
		GPUs:      alloc,
		Helper:    func(string) ([]byte, error) { return []byte("helper"), nil },
		StatePath: filepath.Join(t.TempDir(), "state.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Manager: mgr, GPUs: alloc, Key: testKey, Info: Info{Version: "test", Isolation: "container", NetworkIsolated: true, GPUs: 1}}
	if change != nil {
		change(s)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &client{t: t, base: ts.URL, key: testKey, eng: eng, srv: s}
}

// do sends a request and returns the status and body. A string body is sent
// as is; anything else is sent as JSON.
func (c *client) do(method, path string, body any) (int, []byte) {
	c.t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	case []byte:
		r = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		r = bytes.NewReader(j)
	}
	req, err := http.NewRequest(method, c.base+path, r)
	if err != nil {
		c.t.Fatal(err)
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	// With a deadline: a route that answers and then holds the connection,
	// as the terminal session does, must fail this call and not the whole
	// package.
	resp, err := (&http.Client{Timeout: answerWait}).Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// answerWait is how long a test waits for a whole answer of the API.
const answerWait = 30 * time.Second

func (c *client) want(status int, method, path string, body any) []byte {
	c.t.Helper()
	got, out := c.do(method, path, body)
	if got != status {
		c.t.Fatalf("%s %s: status %d, want %d: %s", method, path, got, status, out)
	}
	return out
}

func errCode(t *testing.T, body []byte) string {
	t.Helper()
	var e errorBody
	if err := json.Unmarshal(body, &e); err != nil || e.Error.Code == "" || e.Error.Message == "" {
		t.Fatalf("not an error body: %s", body)
	}
	return e.Error.Code
}

func (c *client) create(body any) sandbox.Sandbox {
	c.t.Helper()
	var sb sandbox.Sandbox
	if err := json.Unmarshal(c.want(http.StatusCreated, "POST", "/v1/sandboxes", body), &sb); err != nil {
		c.t.Fatal(err)
	}
	return sb
}

// sandboxFrom decodes into a fresh value, so a field the answer leaves out is
// not filled in by an earlier answer.
func sandboxFrom(t *testing.T, body []byte) sandbox.Sandbox {
	t.Helper()
	var sb sandbox.Sandbox
	if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatalf("not a sandbox: %s", body)
	}
	return sb
}

func TestAuth(t *testing.T) {
	c := newServer(t, nil)
	c.want(http.StatusOK, "GET", "/v1/sandboxes", nil)

	for name, key := range map[string]string{"no key": "", "wrong key": "abx_wrong", "prefix of the key": testKey[:10]} {
		bad := &client{t: t, base: c.base, key: key}
		for _, ep := range []string{"GET /v1/sandboxes", "POST /v1/sandboxes", "GET /v1/info", "GET /v1/gpus", "DELETE /v1/sandboxes/x", "POST /v1/sandboxes/x/exec", "POST /v1/sandboxes/x/shell", "GET /v1/sandboxes/x/files"} {
			method, path, _ := strings.Cut(ep, " ")
			status, body := bad.do(method, path, nil)
			if status != http.StatusUnauthorized || errCode(t, body) != "unauthorized" {
				t.Errorf("%s, %s: status %d: %s", name, ep, status, body)
			}
		}
	}

	// The other accepted header.
	req, _ := http.NewRequest("GET", c.base+"/v1/sandboxes", nil)
	req.Header.Set("X-API-Key", testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("X-API-Key: %v, %v", resp, err)
	}
	resp.Body.Close()

	// Health needs no key and says nothing about the host.
	anon := &client{t: t, base: c.base}
	if got := string(anon.want(http.StatusOK, "GET", "/v1/health", nil)); strings.TrimSpace(got) != `{"status":"ok"}` {
		t.Errorf("health = %s", got)
	}
}

func TestAnEmptyKeyAdmitsNobody(t *testing.T) {
	c := newServer(t, func(s *Server) { s.Key = "" })
	c.key = ""
	if status, _ := c.do("GET", "/v1/sandboxes", nil); status != http.StatusUnauthorized {
		t.Fatalf("a server without a key answered %d", status)
	}
}

func TestSandboxLifecycle(t *testing.T) {
	var srv *Server
	c := newServer(t, func(s *Server) { srv = s })
	sb := c.create(map[string]any{"metadata": map[string]string{"task": "demo"}, "timeout_seconds": 120})
	if sb.ID == "" || sb.State != "running" || sb.Metadata["task"] != "demo" || sb.ExpiresAt == nil {
		t.Fatalf("created = %+v", sb)
	}
	if left := time.Until(*sb.ExpiresAt); left < 110*time.Second || left > 121*time.Second {
		t.Fatalf("expires in %s, want about 120s", left)
	}

	got := sandboxFrom(t, c.want(http.StatusOK, "GET", "/v1/sandboxes/"+sb.ID, nil))
	if got.ID != sb.ID {
		t.Fatalf("get = %+v", got)
	}
	var list struct{ Sandboxes []sandbox.Sandbox }
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/sandboxes", nil), &list)
	if len(list.Sandboxes) != 1 {
		t.Fatalf("list = %+v", list)
	}

	got = sandboxFrom(t, c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/pause", nil))
	if got.State != "paused" || got.ExpiresAt != nil {
		t.Fatalf("paused = %+v", got)
	}
	status, body := c.do("POST", "/v1/sandboxes/"+sb.ID+"/exec", map[string]any{"cmd": "true"})
	if status != http.StatusConflict || errCode(t, body) != "sandbox_paused" {
		t.Fatalf("exec while paused: %d %s", status, body)
	}
	got = sandboxFrom(t, c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/resume", nil))
	if got.State != "running" || got.ExpiresAt == nil {
		t.Fatalf("resumed = %+v", got)
	}

	got = sandboxFrom(t, c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/timeout", map[string]any{"timeout_seconds": 3600}))
	if left := time.Until(*got.ExpiresAt); left < 3500*time.Second {
		t.Fatalf("timeout not extended: %s", left)
	}
	got = sandboxFrom(t, c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/timeout", map[string]any{"timeout_seconds": 0}))
	if got.ExpiresAt != nil {
		t.Fatalf("timeout 0 left an expiry: %v", got.ExpiresAt)
	}
	status, body = c.do("POST", "/v1/sandboxes/"+sb.ID+"/timeout", map[string]any{})
	if status != http.StatusBadRequest || errCode(t, body) != "invalid_request" {
		t.Fatalf("timeout without a value: %d %s", status, body)
	}

	var info Info
	raw := c.want(http.StatusOK, "GET", "/v1/info", nil)
	json.Unmarshal(raw, &info)
	if info.Version != "test" || info.Sandboxes != 1 || info.GPUs != 1 || !info.NetworkIsolated || info.MetadataBlocked {
		t.Fatalf("info = %+v", info)
	}
	// A daemon that named no name servers leaves both fields out, so a
	// client of an earlier build sees the answer it saw before.
	if strings.Contains(string(raw), "name_servers") {
		t.Fatalf("info names name servers that the daemon has none of: %s", raw)
	}
	// What the daemon gives a sandbox, and where it came from.
	srv.Info.NameServers = []string{"168.63.129.16"}
	srv.Info.NameServersFrom = "/run/systemd/resolve/resolv.conf"
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/info", nil), &info)
	if !reflect.DeepEqual(info.NameServers, []string{"168.63.129.16"}) || info.NameServersFrom != "/run/systemd/resolve/resolv.conf" {
		t.Fatalf("info with name servers = %+v", info)
	}
	// Whether sandboxes are kept from the cloud's metadata service is asked
	// anew each time: the rules behind it can come and go.
	var blocked atomic.Bool
	blocked.Store(true)
	srv.MetadataBlocked = blocked.Load
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/info", nil), &info)
	if !info.MetadataBlocked {
		t.Fatalf("info with the rules in place = %+v", info)
	}
	blocked.Store(false)
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/info", nil), &info)
	if info.MetadataBlocked {
		t.Fatalf("info with the rules gone = %+v", info)
	}

	c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
	for _, ep := range []string{"GET /v1/sandboxes/" + sb.ID, "DELETE /v1/sandboxes/" + sb.ID, "POST /v1/sandboxes/" + sb.ID + "/pause"} {
		method, path, _ := strings.Cut(ep, " ")
		status, body := c.do(method, path, nil)
		if status != http.StatusNotFound || errCode(t, body) != "sandbox_not_found" {
			t.Errorf("%s after kill: %d %s", ep, status, body)
		}
	}
}

func TestCreateRejectsBadRequests(t *testing.T) {
	c := newServer(t, nil)
	for name, body := range map[string]string{
		"unknown field":    `{"imagee": "ubuntu:24.04"}`,
		"not JSON":         `{"image": `,
		"two values":       `{} {}`,
		"wrong type":       `{"cpus": "two"}`,
		"negative timeout": `{"timeout_seconds": -5}`,
		"bad gpu":          `{"gpu": "yes"}`,
		"negative gpu":     `{"gpu": -1}`,
		"unknown gpu key":  `{"gpu": {"count": 1, "vendor": "amd"}}`,
		"unknown image":    `{"image": "nope:1"}`,
	} {
		status, out := c.do("POST", "/v1/sandboxes", body)
		if status != http.StatusBadRequest || errCode(t, out) != "invalid_request" {
			t.Errorf("%s: %d %s", name, status, out)
		}
	}
	var list struct{ Sandboxes []sandbox.Sandbox }
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/sandboxes", nil), &list)
	if len(list.Sandboxes) != 0 {
		t.Fatalf("rejected requests created sandboxes: %+v", list)
	}
	// No body at all takes every default.
	c.create(nil)
}

// A daemon takes the placement a control service reads, and does nothing
// with it: one client works with both. It must still be labels.
func TestADaemonIgnoresThePlacement(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(`{"placement": {"region": "eu-west-1", "cloud": "aws"}}`)
	if sb.ID == "" {
		t.Fatal("no sandbox")
	}
	c.want(http.StatusCreated, "POST", "/v1/volumes", `{"name": "data", "placement": {"region": "eu"}}`)
	c.want(http.StatusCreated, "POST", "/v1/pools", `{"size": 1, "placement": {"region": "eu"}}`)
	for path, body := range map[string]string{
		"/v1/sandboxes": `{"placement": "eu"}`,
		"/v1/volumes":   `{"name": "more", "placement": ["eu"]}`,
		"/v1/pools":     `{"size": 1, "placement": {"region": 1}}`,
	} {
		if status, out := c.do("POST", path, body); status != http.StatusBadRequest || errCode(t, out) != "invalid_request" {
			t.Errorf("%s %s: %d %s", path, body, status, out)
		}
	}
}

func TestGPURequests(t *testing.T) {
	c := newServer(t, nil)
	for _, body := range []string{`{"gpu": 1}`, `{"gpu": true}`, `{"gpu": {"model": "a100"}}`, `{"gpu": {"count": 1, "min_memory_mb": 40000}}`} {
		var sb sandbox.Sandbox
		json.Unmarshal(c.want(http.StatusCreated, "POST", "/v1/sandboxes", body), &sb)
		if len(sb.GPUs) != 1 || sb.GPUs[0].UUID != "GPU-a" {
			t.Fatalf("%s: gpus = %+v", body, sb.GPUs)
		}

		var gpus struct{ GPUs []gpu.Status }
		json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/gpus", nil), &gpus)
		if len(gpus.GPUs) != 1 || gpus.GPUs[0].SandboxID != sb.ID || gpus.GPUs[0].MemoryUsedMB != 10 {
			t.Fatalf("gpu status = %+v", gpus)
		}

		status, out := c.do("POST", "/v1/sandboxes", `{"gpu": 1}`)
		if status != http.StatusConflict || errCode(t, out) != "gpu_unavailable" {
			t.Fatalf("second GPU sandbox: %d %s", status, out)
		}
		c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
	}
	for _, body := range []string{`{"gpu": 0}`, `{"gpu": false}`, `{"gpu": null}`} {
		if sb := c.create(body); len(sb.GPUs) != 0 {
			t.Errorf("%s gave GPUs: %+v", body, sb.GPUs)
		}
	}
	status, out := c.do("POST", "/v1/sandboxes", `{"gpu": {"model": "H100"}}`)
	if status != http.StatusConflict || errCode(t, out) != "gpu_unavailable" {
		t.Fatalf("a model this host lacks: %d %s", status, out)
	}
}

func TestExec(t *testing.T) {
	c := newServer(t, func(s *Server) { s.MaxOutput = 2000 })
	sb := c.create(nil)
	ep := "/v1/sandboxes/" + sb.ID + "/exec"

	var res sandbox.Result
	json.Unmarshal(c.want(http.StatusOK, "POST", ep, map[string]any{"cmd": "echo out; echo err >&2; exit 4"}), &res)
	if res.Stdout != "out\n" || res.Stderr != "err\n" || res.ExitCode != 4 {
		t.Fatalf("result = %+v", res)
	}

	dir := t.TempDir()
	res = sandbox.Result{}
	json.Unmarshal(c.want(http.StatusOK, "POST", ep, map[string]any{
		"argv": []string{"sh", "-c", "pwd; echo $GREETING; cat"}, "cwd": dir,
		"env": map[string]string{"GREETING": "hello"}, "stdin": "from stdin",
	}), &res)
	real, _ := filepath.EvalSymlinks(dir)
	if res.Stdout != real+"\nhello\nfrom stdin" && res.Stdout != dir+"\nhello\nfrom stdin" {
		t.Fatalf("stdout = %q", res.Stdout)
	}

	res = sandbox.Result{}
	json.Unmarshal(c.want(http.StatusOK, "POST", ep, map[string]any{"cmd": "sleep 60", "timeout_seconds": 0.2}), &res)
	if !res.TimedOut {
		t.Fatalf("timeout result = %+v", res)
	}

	res = sandbox.Result{}
	json.Unmarshal(c.want(http.StatusOK, "POST", ep, map[string]any{"cmd": "head -c 9000 /dev/zero | tr '\\0' x"}), &res)
	if !res.Truncated || len(res.Stdout) != 2000 {
		t.Fatalf("truncated=%v len=%d", res.Truncated, len(res.Stdout))
	}

	for name, body := range map[string]string{
		"neither cmd nor argv": `{}`,
		"both":                 `{"cmd": "true", "argv": ["true"]}`,
		"unknown field":        `{"command": "true"}`,
	} {
		status, out := c.do("POST", ep, body)
		if status != http.StatusBadRequest || errCode(t, out) != "invalid_request" {
			t.Errorf("%s: %d %s", name, status, out)
		}
	}
	status, out := c.do("POST", "/v1/sandboxes/sbx_missing/exec", `{"cmd": "true"}`)
	if status != http.StatusNotFound || errCode(t, out) != "sandbox_not_found" {
		t.Fatalf("exec in a missing sandbox: %d %s", status, out)
	}
}

func (c *client) stream(ctx context.Context, path string, body any) *http.Response {
	c.t.Helper()
	j, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, "POST", c.base+path, bytes.NewReader(j))
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		out, _ := io.ReadAll(resp.Body)
		c.t.Fatalf("stream: status %d: %s", resp.StatusCode, out)
	}
	return resp
}

func TestExecStream(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	ep := "/v1/sandboxes/" + sb.ID + "/exec"

	resp := c.stream(context.Background(), ep, map[string]any{
		"cmd": "printf 'a\\377b'; echo late >&2; cat; exit 7", "stdin": "typed", "stream": true,
	})
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("content type = %q", ct)
	}
	var types []string
	var stdout, stderr []byte
	var last event
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		var ev event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("bad line %q: %v", sc.Text(), err)
		}
		types = append(types, ev.Type)
		switch ev.Type {
		case "stdout":
			stdout = append(stdout, ev.Data...)
		case "stderr":
			stderr = append(stderr, ev.Data...)
		}
		last = ev
	}
	if len(types) < 3 || types[0] != "started" || last.Type != "exit" {
		t.Fatalf("events = %v", types)
	}
	// Bytes that are not text arrive unchanged.
	if string(stdout) != "a\xffbtyped" || string(stderr) != "late\n" {
		t.Fatalf("stdout = %q, stderr = %q", stdout, stderr)
	}
	if last.ExitCode == nil || *last.ExitCode != 7 {
		t.Fatalf("exit event = %+v", last)
	}

	// A zero exit code is still present in the event.
	resp2 := c.stream(context.Background(), ep, map[string]any{"cmd": "true", "stream": true})
	raw, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if !strings.Contains(string(raw), `"exit_code":0`) {
		t.Fatalf("exit code 0 was left out: %s", raw)
	}
}

func TestHangingUpStopsTheCommand(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	ctx, cancel := context.WithCancel(context.Background())
	resp := c.stream(ctx, "/v1/sandboxes/"+sb.ID+"/exec", map[string]any{"cmd": "echo ready; sleep 60 & sleep 60", "stream": true})
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() {
		t.Fatal("no first event")
	}
	var ev event
	json.Unmarshal(sc.Bytes(), &ev)
	if ev.Type != "started" || ev.PID <= 0 || syscall.Kill(ev.PID, 0) != nil {
		t.Fatalf("first event = %+v", ev)
	}
	// Output arrives while the command is still running, not when it ends.
	if !sc.Scan() {
		t.Fatal("no output event while the command runs")
	}
	var out event
	json.Unmarshal(sc.Bytes(), &out)
	if out.Type != "stdout" || string(out.Data) != "ready\n" || syscall.Kill(ev.PID, 0) != nil {
		t.Fatalf("second event = %+v", out)
	}
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(ev.PID, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("process %d outlived the request", ev.PID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFiles(t *testing.T) {
	c := newServer(t, func(s *Server) { s.MaxUpload = 1 << 20 })
	sb := c.create(nil)
	base := "/v1/sandboxes/" + sb.ID + "/files"
	dir := t.TempDir()
	q := func(p string) string { return "?path=" + url.QueryEscape(p) }
	file := filepath.Join(dir, "sub dir", "note.txt")

	content := []byte("line one\nline two\n\x00\xff binary too")
	var wrote struct {
		Path string
		Size int64
	}
	json.Unmarshal(c.want(http.StatusOK, "PUT", base+q(file)+"&mode=640", content), &wrote)
	if wrote.Size != int64(len(content)) || wrote.Path != file {
		t.Fatalf("write answer = %+v", wrote)
	}
	if got := c.want(http.StatusOK, "GET", base+q(file), nil); !bytes.Equal(got, content) {
		t.Fatalf("read back %q", got)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode on disk: %v, %v", info, err)
	}

	var st struct {
		Name, Type, Mode string
		Size             int64
	}
	json.Unmarshal(c.want(http.StatusOK, "GET", base+"/stat"+q(file), nil), &st)
	if st.Name != "note.txt" || st.Type != "file" || st.Size != int64(len(content)) || st.Mode != "0640" {
		t.Fatalf("stat = %+v", st)
	}
	// The mode a stat reports is accepted back by an upload.
	c.want(http.StatusOK, "PUT", base+q(file)+"&mode="+st.Mode, content)
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode after writing it back: %v, %v", info, err)
	}

	c.want(http.StatusNoContent, "POST", base+"/mkdir", map[string]string{"path": filepath.Join(dir, "made", "deep")})
	var listing struct {
		Entries []struct{ Name, Type, Mode string }
	}
	json.Unmarshal(c.want(http.StatusOK, "GET", base+"/list"+q(dir), nil), &listing)
	if len(listing.Entries) != 2 {
		t.Fatalf("listing = %+v", listing)
	}
	for _, e := range listing.Entries {
		if e.Type != "dir" || len(e.Mode) != 4 || e.Mode[0] != '0' {
			t.Fatalf("listing entry = %+v", e)
		}
	}
	if got := string(c.want(http.StatusOK, "GET", base+"/list"+q(filepath.Join(dir, "made", "deep")), nil)); !strings.Contains(got, `"entries":[]`) {
		t.Fatalf("an empty directory lists as %s", got)
	}

	moved := filepath.Join(dir, "moved.txt")
	c.want(http.StatusNoContent, "POST", base+"/rename", map[string]string{"from": file, "to": moved})
	c.want(http.StatusOK, "GET", base+q(moved), nil)
	c.want(http.StatusNoContent, "DELETE", base+q(moved), nil)

	checks := []struct {
		name, method, path string
		body               any
		status             int
		code               string
	}{
		{"read a missing file", "GET", base + q(moved), nil, 404, "not_found"},
		{"delete a missing file", "DELETE", base + q(moved), nil, 404, "not_found"},
		{"read a directory", "GET", base + q(dir), nil, 400, "is_directory"},
		{"read without a path", "GET", base, nil, 400, "invalid_request"},
		{"write without a path", "PUT", base, "x", 400, "invalid_request"},
		{"a mode that is not octal", "PUT", base + q(moved) + "&mode=rw", "x", 400, "invalid_request"},
		{"a mode of zero", "PUT", base + q(moved) + "&mode=0", "x", 400, "invalid_request"},
		{"mkdir without a path", "POST", base + "/mkdir", map[string]string{}, 400, "invalid_request"},
		{"rename without a target", "POST", base + "/rename", map[string]string{"from": dir}, 400, "invalid_request"},
		{"an upload over the limit", "PUT", base + q(moved), bytes.Repeat([]byte("x"), 2<<20), 413, "too_large"},
		{"a missing sandbox", "GET", "/v1/sandboxes/sbx_missing/files" + q(moved), nil, 404, "sandbox_not_found"},
	}
	for _, ck := range checks {
		status, out := c.do(ck.method, ck.path, ck.body)
		if status != ck.status || errCode(t, out) != ck.code {
			t.Errorf("%s: %d %s, want %d %s", ck.name, status, out, ck.status, ck.code)
		}
	}
	// The oversized upload must not have left a file.
	if _, err := os.Stat(moved); !os.IsNotExist(err) {
		t.Errorf("a refused upload left a file: %v", err)
	}
}

func TestUnknownEndpoint(t *testing.T) {
	c := newServer(t, nil)
	for _, ep := range []string{"GET /", "GET /v1/nope", "PATCH /v1/sandboxes"} {
		method, path, _ := strings.Cut(ep, " ")
		status, out := c.do(method, path, nil)
		if status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
			t.Errorf("%s: status %d: %s", ep, status, out)
		}
	}
	status, out := c.do("GET", "/v1/nope", nil)
	if status != http.StatusNotFound || errCode(t, out) != "not_found" {
		t.Errorf("unknown endpoint: %d %s", status, out)
	}
}

func TestSeconds(t *testing.T) {
	if d := seconds(1e-10); d <= 0 {
		t.Errorf("a tiny positive timeout became %v, which would mean none", d)
	}
	if d := seconds(1e300); d <= 0 {
		t.Errorf("a huge timeout overflowed to %v", d)
	}
	if d := seconds(-1e300); d >= 0 {
		t.Errorf("a huge negative timeout became %v", d)
	}
	if seconds(0) != 0 || seconds(1.5) != 1500*time.Millisecond || seconds(-2) != -2*time.Second {
		t.Error("ordinary values changed")
	}
}

func TestATinyTimeoutIsNotNoTimeout(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(map[string]any{"timeout_seconds": 1e-10})
	if sb.ExpiresAt == nil {
		t.Fatal("a sandbox asked to live for an instant has no expiry at all")
	}
	other := c.create(nil)
	var res sandbox.Result
	json.Unmarshal(c.want(http.StatusOK, "POST", "/v1/sandboxes/"+other.ID+"/exec", map[string]any{"cmd": "sleep 30", "timeout_seconds": 1e-10}), &res)
	if !res.TimedOut {
		t.Fatalf("a command given an instant ran without a timeout: %+v", res)
	}
}

func TestSnapshotsAndForks(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(map[string]any{"metadata": map[string]string{"task": "eval"}})
	base := "/v1/sandboxes/" + sb.ID

	var snap sandbox.Snapshot
	if err := json.Unmarshal(c.want(http.StatusCreated, "POST", base+"/snapshot", map[string]any{"metadata": map[string]string{"name": "base"}}), &snap); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(snap.ID, "snap_") || snap.SandboxID != sb.ID || snap.Metadata["name"] != "base" || snap.Temporary {
		t.Fatalf("snapshot = %+v", snap)
	}
	// With no body at all.
	c.want(http.StatusCreated, "POST", base+"/snapshot", nil)

	var list struct{ Snapshots []sandbox.Snapshot }
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/snapshots", nil), &list)
	if len(list.Snapshots) != 2 || list.Snapshots[0].ID != snap.ID {
		t.Fatalf("list = %+v", list.Snapshots)
	}
	var got sandbox.Snapshot
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/snapshots/"+snap.ID, nil), &got)
	if got.ID != snap.ID {
		t.Fatalf("get = %+v", got)
	}

	from := c.create(map[string]any{"snapshot": snap.ID})
	if from.Snapshot != snap.ID || from.ID == sb.ID {
		t.Fatalf("sandbox from a snapshot = %+v", from)
	}
	if code := errCode(t, c.want(http.StatusConflict, "DELETE", "/v1/snapshots/"+snap.ID, nil)); code != "in_use" {
		t.Errorf("delete in use: code %q", code)
	}
	c.want(http.StatusNoContent, "DELETE", base[:len("/v1/sandboxes/")]+from.ID, nil)
	c.want(http.StatusNoContent, "DELETE", "/v1/snapshots/"+snap.ID, nil)
	for _, call := range [][2]string{
		{"GET", "/v1/snapshots/" + snap.ID}, {"DELETE", "/v1/snapshots/" + snap.ID},
	} {
		if code := errCode(t, c.want(http.StatusNotFound, call[0], call[1], nil)); code != "snapshot_not_found" {
			t.Errorf("%s of a deleted snapshot: code %q", call[0], code)
		}
	}
	if code := errCode(t, c.want(http.StatusNotFound, "POST", "/v1/sandboxes", map[string]any{"snapshot": snap.ID})); code != "snapshot_not_found" {
		t.Errorf("create from a deleted snapshot: code %q", code)
	}
	if code := errCode(t, c.want(http.StatusBadRequest, "POST", "/v1/sandboxes", map[string]any{"snapshot": "snap_x", "image": "ubuntu:24.04"})); code != "invalid_request" {
		t.Errorf("image and snapshot: code %q", code)
	}
	if code := errCode(t, c.want(http.StatusNotFound, "POST", "/v1/sandboxes/sbx_nope/snapshot", nil)); code != "sandbox_not_found" {
		t.Errorf("snapshot of an unknown sandbox: code %q", code)
	}

	var fork sandbox.Fork
	if err := json.Unmarshal(c.want(http.StatusCreated, "POST", base+"/fork", map[string]any{"count": 3, "timeout_seconds": 90}), &fork); err != nil {
		t.Fatal(err)
	}
	if len(fork.Sandboxes) != 3 || !strings.HasPrefix(fork.SnapshotID, "snap_") {
		t.Fatalf("fork = %+v", fork)
	}
	for _, cp := range fork.Sandboxes {
		if cp.Snapshot != fork.SnapshotID || cp.Metadata["task"] != "eval" || cp.ExpiresAt == nil ||
			cp.ExpiresAt.Sub(cp.CreatedAt) != 90*time.Second {
			t.Fatalf("copy = %+v", cp)
		}
		var res sandbox.Result
		json.Unmarshal(c.want(http.StatusOK, "POST", "/v1/sandboxes/"+cp.ID+"/exec", map[string]any{"cmd": "echo copy"}), &res)
		if res.Stdout != "copy\n" {
			t.Fatalf("a command in a copy: %+v", res)
		}
	}
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/snapshots/"+fork.SnapshotID, nil), &got)
	if !got.Temporary {
		t.Errorf("the fork's snapshot is not marked temporary: %+v", got)
	}
	// No body means one copy.
	fork = sandbox.Fork{}
	json.Unmarshal(c.want(http.StatusCreated, "POST", base+"/fork", nil), &fork)
	if len(fork.Sandboxes) != 1 {
		t.Fatalf("a fork with no body made %d copies", len(fork.Sandboxes))
	}
	for _, bad := range []any{map[string]any{"count": 1000}, map[string]any{"count": -1}, map[string]any{"copies": 2}, `{"count": "two"}`} {
		if code := errCode(t, c.want(http.StatusBadRequest, "POST", base+"/fork", bad)); code != "invalid_request" {
			t.Errorf("fork %v: code %q", bad, code)
		}
	}
	if code := errCode(t, c.want(http.StatusNotFound, "POST", "/v1/sandboxes/sbx_nope/fork", nil)); code != "sandbox_not_found" {
		t.Errorf("fork of an unknown sandbox: code %q", code)
	}
}

func TestForkingAGPUSandbox(t *testing.T) {
	c := newServer(t, nil) // one GPU
	sb := c.create(map[string]any{"gpu": 1})
	base := "/v1/sandboxes/" + sb.ID

	// The only GPU is the original's, and each copy would need its own.
	body := c.want(http.StatusConflict, "POST", base+"/fork", map[string]any{"count": 2})
	if code := errCode(t, body); code != "gpu_unavailable" || !strings.Contains(string(body), "gpu set to 0") {
		t.Fatalf("fork of a GPU sandbox with no GPU free: %s", body)
	}
	var list struct{ Sandboxes []sandbox.Sandbox }
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/sandboxes", nil), &list)
	if len(list.Sandboxes) != 1 {
		t.Fatalf("%d sandboxes after a failed fork", len(list.Sandboxes))
	}
	var snaps struct{ Snapshots []sandbox.Snapshot }
	json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/snapshots", nil), &snaps)
	if len(snaps.Snapshots) != 0 {
		t.Fatalf("a failed fork left a snapshot: %+v", snaps.Snapshots)
	}

	for _, none := range []any{0, false, map[string]any{"count": 0}} {
		var fork sandbox.Fork
		json.Unmarshal(c.want(http.StatusCreated, "POST", base+"/fork", map[string]any{"count": 2, "gpu": none}), &fork)
		if len(fork.Sandboxes) != 2 || len(fork.Sandboxes[0].GPUs) != 0 || len(fork.Sandboxes[1].GPUs) != 0 {
			t.Fatalf("fork with gpu %v: %+v", none, fork)
		}
	}
}

func TestSnapshotsSwitchedOffIsReportedAsSuch(t *testing.T) {
	s := &Server{Log: slog.New(slog.DiscardHandler)}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/sandboxes/sbx_x/fork", nil)
	s.writeErr(rec, req, &sandbox.UnsupportedError{Msg: "snapshot and fork are switched off on this host: why"})
	if rec.Code != http.StatusNotImplemented || errCode(t, rec.Body.Bytes()) != "unsupported" || !strings.Contains(rec.Body.String(), "why") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

// An engine that cannot do what was asked, such as pausing a pod on
// Kubernetes, is answered as such and with what it said, not as a failure
// of the daemon.
func TestEngineThatCannotIsReportedAsUnsupported(t *testing.T) {
	s := &Server{Log: slog.New(slog.DiscardHandler)}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/sandboxes/sbx_x/pause", nil)
	s.writeErr(rec, req, fmt.Errorf("%w: pausing a sandbox is not available on Kubernetes", engine.ErrUnsupported))
	if rec.Code != http.StatusNotImplemented || errCode(t, rec.Body.Bytes()) != "unsupported" || !strings.Contains(rec.Body.String(), "pausing a sandbox is not available on Kubernetes") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

// A snapshot whose files are gone is not the same as no snapshot: the answer
// says which.
func TestASnapshotWhoseFilesAreGoneIsSaidToBeSo(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{sandbox.ErrSnapshotNotFound, "no snapshot with that id"},
		{fmt.Errorf("%w: the files of snap_1 are no longer on this machine", sandbox.ErrSnapshotNotFound), "the files of snap_1 are no longer on this machine"},
	} {
		w := httptest.NewRecorder()
		s.writeErr(w, httptest.NewRequest("POST", "/v1/sandboxes", nil), tc.err)
		var body errorBody
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusNotFound || body.Error.Code != "snapshot_not_found" || !strings.Contains(body.Error.Message, tc.want) {
			t.Fatalf("%v: %d %s", tc.err, w.Code, w.Body.Bytes())
		}
	}
}

// An engine that has nothing left to give a new sandbox, no user and no
// range of ports, is a limit the caller reached and not a failure of the
// daemon.
func TestAnEngineWithNoRoomLeftIsALimit(t *testing.T) {
	s := &Server{}
	w := httptest.NewRecorder()
	s.writeErr(w, httptest.NewRequest("POST", "/v1/sandboxes", nil),
		fmt.Errorf("creating the sandbox: %w", fmt.Errorf("%w: every range of 32 ports from 20000 to 60000 is held by a sandbox", engine.ErrNoRoom)))
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusTooManyRequests || body.Error.Code != "limit_reached" || !strings.Contains(body.Error.Message, "every range of 32 ports") {
		t.Fatalf("an engine with no room left is answered %d %s", w.Code, w.Body.Bytes())
	}
}

// A sandbox whose GPU check fails is a failure of the GPU, not of the daemon:
// it answers with its own code, and not with "internal".
func TestAFailedGPUCheckHasItsOwnCode(t *testing.T) {
	c := newServer(t, nil)
	c.eng.GPUsSeen = func(string) string { return "ERR Failed to initialize NVML" }
	status, out := c.do("POST", "/v1/sandboxes", map[string]any{"gpu": 1})
	if status != http.StatusBadGateway || errCode(t, out) != "gpu_check_failed" {
		t.Fatalf("a failed GPU check: got %d %s, want 502 gpu_check_failed", status, out)
	}
}

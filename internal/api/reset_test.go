package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boxfork/internal/sandbox"
)

func waitForFile(t *testing.T, path string) {
	t.Helper()
	for range 500 {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", path)
}

func TestResetOverTheAPI(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(`{"metadata": {"run": "1"}, "timeout_seconds": 600}`)
	ep := "/v1/sandboxes/" + sb.ID
	var snap sandbox.Snapshot
	json.Unmarshal(c.want(http.StatusCreated, "POST", ep+"/snapshot", `{}`), &snap)

	got := sandboxFrom(t, c.want(http.StatusOK, "POST", ep+"/reset", `{"snapshot": "`+snap.ID+`", "env": {"EPISODE": "2"}}`))
	if got.ID != sb.ID || got.Snapshot != snap.ID || got.Metadata["run"] != "1" || !got.ExpiresAt.Equal(*sb.ExpiresAt) {
		t.Fatalf("after the reset: %+v", got)
	}

	for body, code := range map[string]string{
		`{}`:                     "invalid_request",
		`{"snapshot": "snap_x"}`: "snapshot_not_found",
		`{"snapshot": "` + snap.ID + `", "timeout_seconds": 5}`:                     "invalid_request",
		`{"snapshot": "` + snap.ID + `", "env": {"A=B": "1"}}`:                      "invalid_request",
		`{"snapshot": "` + snap.ID + `", "env": {"NVIDIA_VISIBLE_DEVICES": "all"}}`: "invalid_request",
	} {
		status, out := c.do("POST", ep+"/reset", body)
		if errCode(t, out) != code || (code == "invalid_request") != (status == http.StatusBadRequest) {
			t.Errorf("%s: %d %s, want %s", body, status, out, code)
		}
	}
	if status, out := c.do("POST", "/v1/sandboxes/sbx_nope/reset", `{"snapshot": "`+snap.ID+`"}`); status != http.StatusNotFound || errCode(t, out) != "sandbox_not_found" {
		t.Errorf("unknown sandbox: %d %s", status, out)
	}
	c.want(http.StatusOK, "POST", ep+"/pause", nil)
	if status, out := c.do("POST", ep+"/reset", `{"snapshot": "`+snap.ID+`"}`); status != http.StatusConflict || errCode(t, out) != "sandbox_paused" {
		t.Errorf("paused: %d %s", status, out)
	}
}

func TestGPUCheckFailedOnResetKeepsSandbox(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(`{"gpu": 1, "timeout_seconds": 0}`)
	ep := "/v1/sandboxes/" + sb.ID
	var snap sandbox.Snapshot
	json.Unmarshal(c.want(http.StatusCreated, "POST", ep+"/snapshot", `{}`), &snap)

	c.eng.GPUsSeen = func(string) string { return "ERR Failed to initialize NVML" }
	status, out := c.do("POST", ep+"/reset", map[string]any{"snapshot": snap.ID})
	if status != http.StatusBadGateway || errCode(t, out) != "gpu_check_failed" {
		t.Fatalf("a failed GPU check while resetting: %d %s", status, out)
	}
	got := sandboxFrom(t, c.want(http.StatusOK, "GET", ep, nil))
	if got.ID != sb.ID || got.State != sandbox.StateRunning {
		t.Fatalf("after the failed reset, sandbox should stay as it was: %+v", got)
	}
}

// A command that a reset stops is answered with its own code, also when its
// output is streamed and the status line is already sent.
func TestACommandAResetStopsIsAnsweredSandboxReset(t *testing.T) {
	c := newServer(t, nil)
	sb := c.create(nil)
	ep := "/v1/sandboxes/" + sb.ID
	var snap sandbox.Snapshot
	json.Unmarshal(c.want(http.StatusCreated, "POST", ep+"/snapshot", `{}`), &snap)
	dir := t.TempDir()

	type answer struct {
		status int
		body   []byte
	}
	plain := make(chan answer, 1)
	go func() {
		s, b := c.do("POST", ep+"/exec", map[string]any{"cmd": "touch " + filepath.Join(dir, "a") + "; sleep 30"})
		plain <- answer{s, b}
	}()
	resp := c.stream(context.Background(), ep+"/exec", map[string]any{"cmd": "touch " + filepath.Join(dir, "b") + "; sleep 30", "stream": true})
	defer resp.Body.Close()
	waitForFile(t, filepath.Join(dir, "a"))
	waitForFile(t, filepath.Join(dir, "b"))

	c.want(http.StatusOK, "POST", ep+"/reset", `{"snapshot": "`+snap.ID+`"}`)

	a := <-plain
	if a.status != http.StatusConflict || errCode(t, a.body) != "sandbox_reset" {
		t.Errorf("the command under way: %d %s", a.status, a.body)
	}
	var last event
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		json.Unmarshal(sc.Bytes(), &last)
	}
	if last.Type != "error" || last.Code != "sandbox_reset" || !strings.Contains(last.Message, "reset") {
		t.Errorf("the streamed command ended with %+v", last)
	}
}

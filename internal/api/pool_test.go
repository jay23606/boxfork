package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"agentbox/internal/engine/enginetest"
	"agentbox/internal/sandbox"
)

func TestAPoolIsDeletedInFullForACallerThatHangsUp(t *testing.T) {
	eng := enginetest.New("ubuntu:24.04")
	mgr, err := sandbox.New(context.Background(), sandbox.Config{
		Engine:    eng,
		Helper:    func(string) ([]byte, error) { return []byte("helper"), nil },
		StatePath: filepath.Join(t.TempDir(), "state.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, _, err := mgr.SetPool(context.Background(), sandbox.PoolRequest{Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	mgr.FillPools(context.Background())
	if n := len(eng.Containers()); n != 3 {
		t.Fatalf("%d containers wait, want 3", n)
	}
	s := &Server{Manager: mgr, Key: testKey}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("DELETE", "/v1/pools/"+pool.ID, nil).WithContext(gone)
	req.Header.Set("Authorization", "Bearer "+testKey)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if n := len(eng.Containers()); n != 0 {
		t.Fatalf("%d of the pool's sandboxes were left by a caller that hung up", n)
	}
}

func TestPoolsOverTheAPI(t *testing.T) {
	var mgr *sandbox.Manager
	c := newServer(t, func(s *Server) { mgr = s.Manager })
	pool := func(status int, method, path string, body any) sandbox.Pool {
		t.Helper()
		var p sandbox.Pool
		out := c.want(status, method, path, body)
		if err := json.Unmarshal(out, &p); err != nil || p.ID == "" {
			t.Fatalf("not a pool: %s", out)
		}
		return p
	}
	// With none, the list is an empty list, not null.
	if body := string(c.want(http.StatusOK, "GET", "/v1/pools", nil)); !strings.Contains(body, `"pools":[]`) {
		t.Fatalf("pools at the start: %s", body)
	}

	p := pool(http.StatusCreated, "POST", "/v1/pools", map[string]any{"size": 2})
	if !strings.HasPrefix(p.ID, "pool_") || p.Size != 2 || p.Ready != 0 || p.Image != "ubuntu:24.04" || !p.Network || p.CPUs != 2 || p.MemoryMB != 1024 || p.CreatedAt.IsZero() {
		t.Fatalf("created: %+v", p)
	}
	// Asked for again it is the same pool, with the new size, and says so
	// with another status.
	again := pool(http.StatusOK, "POST", "/v1/pools", map[string]any{"size": 3, "image": "ubuntu:24.04", "network": true})
	if again.ID != p.ID || again.Size != 3 {
		t.Fatalf("asked for again: %+v", again)
	}
	for _, bad := range []any{map[string]any{}, map[string]any{"size": 0}, map[string]any{"size": 1, "cpus": -1}, `{"size": 1, "gpu": 1}`, `{"size": "two"}`, map[string]any{"size": 1, "image": "ubuntu:24.04", "snapshot": "snap_x"}} {
		if code := errCode(t, c.want(http.StatusBadRequest, "POST", "/v1/pools", bad)); code != "invalid_request" {
			t.Fatalf("%v: %s", bad, code)
		}
	}
	// Every part of a pool's kind is taken from the request.
	shaped := pool(http.StatusCreated, "POST", "/v1/pools", map[string]any{"size": 1, "image": "ubuntu:24.04", "cpus": 1.5, "memory_mb": 512, "network": false})
	if shaped.ID == p.ID || shaped.CPUs != 1.5 || shaped.MemoryMB != 512 || shaped.Network || shaped.Image != "ubuntu:24.04" {
		t.Fatalf("a pool of another kind: %+v", shaped)
	}
	c.want(http.StatusNoContent, "DELETE", "/v1/pools/"+shaped.ID, nil)
	if body := string(c.want(http.StatusOK, "GET", "/v1/pools", nil)); strings.Contains(body, shaped.ID) || !strings.Contains(body, p.ID) {
		t.Fatalf("pools after deleting one of two: %s", body)
	}
	if code := errCode(t, c.want(http.StatusNotFound, "POST", "/v1/pools", map[string]any{"size": 1, "snapshot": "snap_none"})); code != "snapshot_not_found" {
		t.Fatalf("a pool of no snapshot: %s", code)
	}

	// A pool's size is changed by its id too.
	if got := pool(http.StatusOK, "PATCH", "/v1/pools/"+p.ID, map[string]any{"size": 4}); got.ID != p.ID || got.Size != 4 {
		t.Fatalf("resized: %+v", got)
	}
	if got := pool(http.StatusOK, "PATCH", "/v1/pools/"+p.ID, map[string]any{"size": 3}); got.Size != 3 {
		t.Fatalf("resized back: %+v", got)
	}
	for _, bad := range []any{map[string]any{}, map[string]any{"size": 0}, `{"size": 1, "image": "python:3.12"}`} {
		if code := errCode(t, c.want(http.StatusBadRequest, "PATCH", "/v1/pools/"+p.ID, bad)); code != "invalid_request" {
			t.Fatalf("resize with %v: %s", bad, code)
		}
	}
	if code := errCode(t, c.want(http.StatusNotFound, "PATCH", "/v1/pools/pool_none", map[string]any{"size": 1})); code != "pool_not_found" {
		t.Fatalf("resizing no pool: %s", code)
	}
	// The host's limit on what waits is a limit, not a bad request.
	for _, over := range []func() []byte{
		func() []byte {
			return c.want(http.StatusTooManyRequests, "PATCH", "/v1/pools/"+p.ID, map[string]any{"size": 65})
		},
		func() []byte {
			return c.want(http.StatusTooManyRequests, "POST", "/v1/pools", map[string]any{"size": 62, "image": "python:3.12"})
		},
	} {
		if code := errCode(t, over()); code != "limit_reached" {
			t.Fatalf("over the host's limit: %s", code)
		}
	}

	mgr.FillPools(context.Background())
	if got := pool(http.StatusOK, "GET", "/v1/pools/"+p.ID, nil); got.Ready != 3 {
		t.Fatalf("after filling: %+v", got)
	}
	// What waits is nobody's sandbox yet.
	if body := string(c.want(http.StatusOK, "GET", "/v1/sandboxes", nil)); !strings.Contains(body, `"sandboxes":[]`) {
		t.Fatalf("waiting sandboxes are listed: %s", body)
	}
	sb := c.create(map[string]any{"metadata": map[string]string{"a": "b"}})
	if sb.Metadata["a"] != "b" || sb.ExpiresAt == nil {
		t.Fatalf("created from the pool: %+v", sb)
	}
	var list struct {
		Pools []sandbox.Pool `json:"pools"`
	}
	if err := json.Unmarshal(c.want(http.StatusOK, "GET", "/v1/pools", nil), &list); err != nil || len(list.Pools) != 1 || list.Pools[0].Ready != 2 {
		t.Fatalf("pools after a hand-out: %+v, %v", list, err)
	}

	// A snapshot with a pool on it is in use.
	var snap sandbox.Snapshot
	if err := json.Unmarshal(c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/snapshot", nil), &snap); err != nil {
		t.Fatal(err)
	}
	onSnap := pool(http.StatusCreated, "POST", "/v1/pools", map[string]any{"size": 1, "snapshot": snap.ID})
	if onSnap.Snapshot != snap.ID || onSnap.Image != "" {
		t.Fatalf("a pool of a snapshot: %+v", onSnap)
	}
	if code := errCode(t, c.want(http.StatusConflict, "DELETE", "/v1/snapshots/"+snap.ID, nil)); code != "in_use" {
		t.Fatalf("deleting a snapshot under a pool: %s", code)
	}

	c.want(http.StatusNoContent, "DELETE", "/v1/pools/"+p.ID, nil)
	for _, method := range []string{"GET", "DELETE"} {
		if code := errCode(t, c.want(http.StatusNotFound, method, "/v1/pools/"+p.ID, nil)); code != "pool_not_found" {
			t.Fatalf("%s of a deleted pool: %s", method, code)
		}
	}
	// The sandbox handed out is still there.
	c.want(http.StatusOK, "GET", "/v1/sandboxes/"+sb.ID, nil)
	c.want(http.StatusNoContent, "DELETE", "/v1/pools/"+onSnap.ID, nil)
	c.want(http.StatusNoContent, "DELETE", "/v1/snapshots/"+snap.ID, nil)
}

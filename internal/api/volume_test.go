package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"agentbox/internal/sandbox"
)

func TestVolumesOverTheAPI(t *testing.T) {
	c := newServer(t, nil)
	list := func() []sandbox.Volume {
		t.Helper()
		var out struct {
			Volumes []sandbox.Volume `json:"volumes"`
		}
		body := c.want(http.StatusOK, "GET", "/v1/volumes", nil)
		if err := json.Unmarshal(body, &out); err != nil || out.Volumes == nil {
			t.Fatalf("not a list of volumes: %s", body)
		}
		return out.Volumes
	}
	// With none, the list is an empty list, not null.
	if got := list(); len(got) != 0 {
		t.Fatalf("volumes at the start: %+v", got)
	}

	var v sandbox.Volume
	body := c.want(http.StatusCreated, "POST", "/v1/volumes", map[string]string{"name": "data"})
	if err := json.Unmarshal(body, &v); err != nil || v.Name != "data" || v.CreatedAt.IsZero() {
		t.Fatalf("created: %s", body)
	}
	// A volume nobody mounts says so with an empty list.
	if !strings.Contains(string(body), `"sandboxes":[]`) {
		t.Fatalf("a new volume's sandboxes: %s", body)
	}
	if code := errCode(t, c.want(http.StatusConflict, "POST", "/v1/volumes", map[string]string{"name": "data"})); code != "already_exists" {
		t.Fatalf("creating it twice: %s", code)
	}
	for _, bad := range []any{map[string]string{"name": "Not A Name"}, map[string]string{}, `{"name": "x", "size": 5}`, `{"name": 5}`} {
		if code := errCode(t, c.want(http.StatusBadRequest, "POST", "/v1/volumes", bad)); code != "invalid_request" {
			t.Fatalf("%v: %s", bad, code)
		}
	}

	sb := c.create(map[string]any{"volumes": []map[string]any{{"name": "data", "path": "/data"}, {"name": "data", "path": "/ro", "read_only": true}}})
	want := []sandbox.Mount{{Name: "data", Path: "/data"}, {Name: "data", Path: "/ro", ReadOnly: true}}
	if !reflect.DeepEqual(sb.Volumes, want) {
		t.Fatalf("created with volumes: %+v", sb.Volumes)
	}
	got := sandboxFrom(t, c.want(http.StatusOK, "GET", "/v1/sandboxes/"+sb.ID, nil))
	if !reflect.DeepEqual(got.Volumes, want) {
		t.Fatalf("read back: %+v", got.Volumes)
	}
	if vols := list(); len(vols) != 1 || !reflect.DeepEqual(vols[0].Sandboxes, []string{sb.ID}) {
		t.Fatalf("listed: %+v", vols)
	}

	// The mistakes a caller can make, each with a code of its own.
	for _, tc := range []struct {
		body         any
		status       int
		code, saying string
	}{
		{map[string]any{"volumes": []map[string]any{{"name": "nosuch", "path": "/x"}}}, 404, "volume_not_found", "nosuch"},
		{map[string]any{"volumes": []map[string]any{{"name": "data", "path": "relative"}}}, 400, "invalid_request", "absolute path"},
		{map[string]any{"volumes": []map[string]any{{"name": "data", "path": "/proc/1"}}}, 400, "invalid_request", "/proc"},
		{map[string]any{"volumes": []map[string]any{{"name": "data"}}}, 400, "invalid_request", "not a path"},
		{map[string]any{"volumes": []map[string]any{{"path": "/x"}}}, 400, "invalid_request", "not a volume name"},
		{`{"volumes": ["data:/data"]}`, 400, "invalid_request", "invalid JSON"},
		{`{"volumes": [{"name": "data", "path": "/x", "readonly": true}]}`, 400, "invalid_request", "unknown field"},
		{`{"volumes": [{"name": "data", "path": "/x", "source": "/etc"}]}`, 400, "invalid_request", "unknown field"},
	} {
		status, out := c.do("POST", "/v1/sandboxes", tc.body)
		if status != tc.status || errCode(t, out) != tc.code || !strings.Contains(string(out), tc.saying) {
			t.Errorf("%v: %d %s, want %d %s saying %q", tc.body, status, out, tc.status, tc.code, tc.saying)
		}
	}

	out := c.want(http.StatusConflict, "DELETE", "/v1/volumes/data", nil)
	if errCode(t, out) != "in_use" || !strings.Contains(string(out), sb.ID) {
		t.Fatalf("deleting a mounted volume: %s", out)
	}
	c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+sb.ID, nil)
	c.want(http.StatusNoContent, "DELETE", "/v1/volumes/data", nil)
	for _, name := range []string{"data", "nosuch", "Not%20A%20Name", "..%2F..%2Fsandboxes"} {
		if code := errCode(t, c.want(http.StatusNotFound, "DELETE", "/v1/volumes/"+name, nil)); code != "volume_not_found" {
			t.Errorf("deleting %s: %s", name, code)
		}
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("volumes at the end: %+v", got)
	}

	// Volumes need the key like everything else.
	c.key = ""
	for _, req := range [][2]string{{"GET", "/v1/volumes"}, {"POST", "/v1/volumes"}, {"DELETE", "/v1/volumes/data"}} {
		if status, _ := c.do(req[0], req[1], nil); status != http.StatusUnauthorized {
			t.Errorf("%s %s without a key: %d", req[0], req[1], status)
		}
	}
}

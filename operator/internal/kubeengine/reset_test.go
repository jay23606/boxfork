package kubeengine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"boxfork/internal/api"
	"boxfork/internal/sandbox"
)

// The API service on Kubernetes refuses a reset, with words that say so,
// before it touches the sandbox: a reset is built for a daemon only.
func TestTheAPIOnKubernetesRefusesAReset(t *testing.T) {
	b := newBed(t, nil)
	mgr, err := sandbox.New(ctx, sandbox.Config{
		Engine:    b.e,
		Helper:    func(string) ([]byte, error) { return []byte("helper"), nil },
		StatePath: filepath.Join(t.TempDir(), "state.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer((&api.Server{Manager: mgr, Key: "k"}).Handler())
	t.Cleanup(ts.Close)
	req, _ := http.NewRequest("POST", ts.URL+"/v1/sandboxes/sbx_any/reset", strings.NewReader(`{"snapshot": "snap_any"}`))
	req.Header.Set("Authorization", "Bearer k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var body struct {
		Error struct{ Code, Message string }
	}
	json.Unmarshal(raw, &body)
	if resp.StatusCode != http.StatusNotImplemented || body.Error.Code != "unsupported" || !strings.Contains(body.Error.Message, "Kubernetes") {
		t.Fatalf("a reset on Kubernetes gave %d %s", resp.StatusCode, raw)
	}
}

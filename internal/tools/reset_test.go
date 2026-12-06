package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boxfork/internal/tools"
)

func TestResetTool(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	tool, ok := tools.Find("sandbox_reset")
	if !ok || !tool.Destructive || tool.ReadOnly || !tool.SessionSandbox {
		t.Fatalf("the tool: %+v %v", tool, ok)
	}
	snapID, _ := data(t, k.ok("sandbox_snapshot", obj{"sandbox_id": id}))["snapshot_id"].(string)

	res := k.ok("sandbox_reset", obj{"sandbox_id": id, "snapshot_id": snapID})
	if d := data(t, res); d["sandbox_id"] != id || d["snapshot_id"] != snapID {
		t.Fatalf("reset data: %v", d)
	}
	if !strings.Contains(res.Text, id) || !strings.Contains(res.Text, snapID) || !strings.Contains(res.Text, "processes") || len(res.Created) != 0 || len(res.Removed) != 0 {
		t.Fatalf("reset said %q, created %v, removed %v", res.Text, res.Created, res.Removed)
	}
	sb, err := k.d.Manager.Get(id)
	if err != nil || sb.Snapshot != snapID {
		t.Fatalf("after the reset: %+v %v", sb, err)
	}

	for _, c := range []struct {
		args obj
		code string
	}{
		{obj{"sandbox_id": id}, tools.CodeInvalid},
		{obj{"snapshot_id": snapID}, tools.CodeInvalid},
		{obj{"sandbox_id": id, "snapshot_id": "snap_nope"}, "snapshot_not_found"},
		{obj{"sandbox_id": "sbx_nope", "snapshot_id": snapID}, tools.CodeSandboxNotFound},
		{obj{"sandbox_id": id, "snapshot_id": snapID, "env": obj{}}, tools.CodeInvalid},
	} {
		if r := k.call("sandbox_reset", c.args); !r.IsError || r.Code != c.code {
			t.Errorf("%v: %+v, want %s", c.args, r, c.code)
		}
	}
}

// A command a model started is answered with sandbox_reset when a reset
// stops it, so the model knows to run it again.
func TestACommandAResetStopsTellsTheModel(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	snapID, _ := data(t, k.ok("sandbox_snapshot", obj{"sandbox_id": id}))["snapshot_id"].(string)
	mark := filepath.Join(k.dir, "started")
	done := make(chan tools.Result, 1)
	go func() {
		raw, _ := json.Marshal(obj{"sandbox_id": id, "command": "touch " + mark + "; sleep 30"})
		res, _ := k.Call(context.Background(), "sandbox_exec", raw)
		done <- res
	}()
	for range 500 {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	k.ok("sandbox_reset", obj{"sandbox_id": id, "snapshot_id": snapID})
	if res := <-done; !res.IsError || res.Code != "sandbox_reset" || !strings.Contains(res.Text, "reset") {
		t.Fatalf("the command said %+v", res)
	}
}

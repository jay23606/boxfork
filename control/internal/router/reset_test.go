package router_test

import (
	"encoding/json"
	"errors"
	"testing"

	"boxfork/internal/client"
)

// A reset goes to the cluster of the sandbox, the one that has its
// snapshots, as a call and as a tool call.
func TestAResetGoesToTheClusterOfTheSandbox(t *testing.T) {
	ctl, a, b := two(t, options{})
	c := ctl.api
	sb, err := c.Create(bg, client.CreateOptions{GPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.Snapshot(bg, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Reset(bg, sb.ID, client.ResetOptions{Snapshot: snap.ID})
	if err != nil || got.ID != sb.ID || got.Snapshot != snap.ID || len(got.GPUs) != 1 {
		t.Fatalf("reset through the control service: %+v %v", got, err)
	}
	if !b.has(sb.ID) || a.has(sb.ID) {
		t.Fatalf("the sandbox moved: a has %v, b has %v", a.Manager.List(), b.Manager.List())
	}
	args, _ := json.Marshal(map[string]string{"sandbox_id": sb.ID, "snapshot_id": snap.ID})
	if res, err := c.CallTool(bg, "sandbox_reset", args); err != nil || res.IsError {
		t.Fatalf("sandbox_reset through the control service: %+v %v", res, err)
	}
	var apiErr *client.Error
	if _, err := c.Reset(bg, sb.ID, client.ResetOptions{Snapshot: "snap_nope"}); !errors.As(err, &apiErr) || apiErr.Code != "snapshot_not_found" {
		t.Fatalf("a reset to a snapshot that does not exist: %v", err)
	}
}

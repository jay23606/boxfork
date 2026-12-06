package client_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"boxfork/internal/client"
)

func TestReset(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{Metadata: map[string]string{"run": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.Snapshot(ctx, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Reset(ctx, sb.ID, client.ResetOptions{Snapshot: snap.ID, Env: map[string]string{"EPISODE": "2"}})
	if err != nil || got.ID != sb.ID || got.Snapshot != snap.ID || got.Metadata["run"] != "1" {
		t.Fatalf("reset %+v %v", got, err)
	}
	var apiErr *client.Error
	if _, err := c.Reset(ctx, sb.ID, client.ResetOptions{Snapshot: "snap_nope"}); !errors.As(err, &apiErr) || apiErr.Code != "snapshot_not_found" {
		t.Fatalf("a reset to a snapshot that does not exist gave %v", err)
	}
}

func TestAStreamedCommandThatAResetStopsHasTheCode(t *testing.T) {
	c, dir := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.Snapshot(ctx, sb.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(dir, "started")
	errs := make(chan error, 1)
	go func() {
		_, err := c.ExecStream(ctx, sb.ID, client.ExecOptions{Cmd: "touch " + mark + "; sleep 30"}, nil)
		errs <- err
	}()
	for range 500 {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := c.Reset(ctx, sb.ID, client.ResetOptions{Snapshot: snap.ID}); err != nil {
		t.Fatal(err)
	}
	var apiErr *client.Error
	if err := <-errs; !errors.As(err, &apiErr) || apiErr.Code != "sandbox_reset" {
		t.Fatalf("the streamed command ended with %v", err)
	}
}

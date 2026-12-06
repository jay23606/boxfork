package main

import (
	"encoding/json"
	"strings"
	"testing"

	"boxfork/internal/sandbox"
)

func TestCLIReset(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create", "--timeout", "20m")
	snap := c.ok("snapshot", id)
	before, _ := c.d.Manager.Get(id)

	if out := c.ok("reset", "--env", "EPISODE=2", id, snap); out != id {
		t.Fatalf("reset printed %q", out)
	}
	sb, err := c.d.Manager.Get(id)
	if err != nil || sb.Snapshot != snap || !sb.ExpiresAt.Equal(*before.ExpiresAt) {
		t.Fatalf("after the reset: %+v %v", sb, err)
	}
	var newest string
	for _, ct := range c.d.Engine.Containers() {
		if ct.Spec.Env["EPISODE"] == "2" {
			newest = ct.ID
		}
	}
	if newest == "" {
		t.Fatal("no container has the environment given to the reset")
	}
	// Flags stand anywhere, and --json prints the sandbox.
	var got sandbox.Sandbox
	if err := json.Unmarshal([]byte(c.ok("reset", id, snap, "--json")), &got); err != nil || got.ID != id || got.Snapshot != snap {
		t.Fatalf("reset --json: %+v %v", got, err)
	}

	for _, tc := range []struct {
		args   []string
		status int
		say    string
	}{
		{[]string{"reset"}, 1, "missing the sandbox id and the snapshot id"},
		{[]string{"reset", id}, 1, "missing the sandbox id and the snapshot id"},
		{[]string{"reset", id, snap, "extra"}, 1, `unexpected argument "extra"`},
		{[]string{"reset", id, "snap_nope"}, 1, "snapshot"},
		{[]string{"reset", "--env", "novalue", id, snap}, 2, "NAME=value"},
	} {
		o := c.run(tc.args...)
		if o.status != tc.status || !strings.Contains(o.stderr, tc.say) || o.stdout != "" {
			t.Errorf("boxfork %v\n  gave status %d, stdout %q, stderr %q\n  want status %d and stderr containing %q", tc.args, o.status, o.stdout, o.stderr, tc.status, tc.say)
		}
	}
	if o := c.run("help"); !strings.Contains(o.stdout, "boxfork reset") {
		t.Errorf("help does not list reset:\n%s", o.stdout)
	}
}

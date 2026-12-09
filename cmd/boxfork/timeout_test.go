package main

import (
	"strings"
	"testing"
	"time"
)

// TestCLITimeout sets a sandbox's timeout through the CLI and reads it back
// with ls: 0 means no timeout, and a duration gives an expiry from now.
func TestCLITimeout(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")

	row := func() string {
		t.Helper()
		for _, line := range strings.Split(c.ok("ls"), "\n") {
			if strings.HasPrefix(line, id) {
				return line
			}
		}
		t.Fatalf("ls does not list %s", id)
		return ""
	}

	c.ok("timeout", id, "0")
	if r := row(); !strings.Contains(r, "never") {
		t.Fatalf("timeout 0: ls row %q does not say never", r)
	}

	c.ok("timeout", id, "2h")
	if r := row(); strings.Contains(r, "never") {
		t.Fatalf("timeout 2h: ls row %q still says never", r)
	}
	sb, err := c.d.Manager.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if sb.ExpiresAt == nil || time.Until(*sb.ExpiresAt) < 119*time.Minute {
		t.Fatalf("timeout 2h: expiry %v is not about two hours from now", sb.ExpiresAt)
	}

	if o := c.run("timeout", id, "soon"); o.status == 0 || !strings.Contains(o.stderr, `duration "soon"`) {
		t.Fatalf("a duration that is not one: %+v", o)
	}

	// A negative duration would set an expiry in the past and end the sandbox.
	if o := c.run("timeout", "--", id, "-1h"); o.status == 0 || !strings.Contains(o.stderr, `duration "-1h" must not be negative`) {
		t.Fatalf("a negative duration: %+v", o)
	}
	if r := row(); strings.Contains(r, "never") {
		t.Fatalf("a negative duration changed the timeout: ls row %q", r)
	}
}

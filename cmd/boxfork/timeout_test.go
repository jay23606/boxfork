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

	// The daemon refuses a negative duration too (timeout in
	// internal/sandbox/manager.go); the CLI refuses it first and names it.
	if o := c.run("timeout", "--", id, "-1h"); o.status == 0 || !strings.Contains(o.stderr, `duration "-1h" must not be negative`) {
		t.Fatalf("a negative duration: %+v", o)
	}
	if r := row(); strings.Contains(r, "never") {
		t.Fatalf("a negative duration changed the timeout: ls row %q", r)
	}
}

// TestCLITimeoutOverHostLimit checks that a timeout over the host's
// --max-timeout is refused with the error of the host, and the timeout stays.
func TestCLITimeoutOverHostLimit(t *testing.T) {
	c := newCLILimited(t, time.Hour)
	id := c.ok("create", "--timeout", "30m")

	o := c.run("timeout", id, "2h")
	if o.status == 0 || !strings.Contains(o.stderr, "timeout 2h0m0s is over this host's limit of 1h0m0s") {
		t.Fatalf("a timeout over the host limit: %+v", o)
	}
	sb, err := c.d.Manager.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if sb.ExpiresAt == nil || time.Until(*sb.ExpiresAt) > 31*time.Minute {
		t.Fatalf("a refused timeout changed the expiry to %v", sb.ExpiresAt)
	}
}

// TestEveryCommandIsInTheHelp checks that "boxfork help" lists each command
// that the program has. A command that is not in the list works, but a person
// cannot find it.
func TestEveryCommandIsInTheHelp(t *testing.T) {
	help := usage()
	for name, cmd := range commands {
		if !strings.Contains(help, "  boxfork "+cmd.usage) {
			t.Errorf("the help does not list the command %q (usage %q)", name, cmd.usage)
		}
	}
}

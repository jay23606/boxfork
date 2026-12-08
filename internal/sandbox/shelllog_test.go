package sandbox

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// The daemon writes a line for each session that opens. A value of an
// environment variable is not in it, and must never be: the log of the
// daemon goes to the journal of the machine, which other programs read and
// which a person copies into a bug report. boxfork run puts the key of an
// agent in the environment of one session, so this line is the place where
// such a key would come out.
//
// The names of the variables are also left out. A name is not a secret, but
// one name for one thing: the line says which sandbox and which kind of
// session, and the request itself is the record of what it carried.
func TestASessionLogsNoEnvironment(t *testing.T) {
	var log bytes.Buffer
	e := setup(t, 0, func(c *Config) {
		c.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	sb := mustCreate(t, e.m, CreateRequest{})
	const secret = "marked-secret-value-0000"
	sh, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{
		Argv: []string{"/bin/sh"}, Env: map[string]string{"MARKED_NAME": secret}, Terminal: true,
	})
	if err != nil {
		t.Fatalf("opening a session: %v", err)
	}
	sh.Close()
	if err := e.m.Kill(context.Background(), sb.ID); err != nil {
		t.Fatalf("kill: %v", err)
	}
	for _, bad := range []string{secret, "MARKED_NAME"} {
		if strings.Contains(log.String(), bad) {
			t.Errorf("the log of the daemon holds %q:\n%s", bad, log.String())
		}
	}
	// The line itself is there, so the test fails for the right reason when
	// the daemon stops writing it.
	if !strings.Contains(log.String(), "a session was opened in a sandbox") {
		t.Fatalf("the daemon wrote no line for the session:\n%s", log.String())
	}
}

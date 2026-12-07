package router_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"boxfork/internal/client"
)

// A terminal session is not available through a control service, and the
// answer says so plainly and says where to open one. It never hangs and it
// is never a failure of the service.
func TestATerminalSessionThroughAControlServiceIsRefused(t *testing.T) {
	ctl, _, _ := two(t, options{})
	id := ctl.create(t, map[string]any{})

	status, body := ctl.do(t, "POST", "/v1/sandboxes/"+id+"/shell", map[string]any{"cols": 100, "rows": 40})
	if status != http.StatusNotImplemented || errCode(body) != "unsupported" {
		t.Fatalf("status %d (%v), want 501 (unsupported)", status, body)
	}
	e, _ := body["error"].(map[string]any)
	msg, _ := e["message"].(string)
	for _, want := range []string{"cluster", "GET /v1/clusters", "not known here"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("the answer does not hold %q: %q", want, msg)
		}
	}

	// The same for a sandbox that the control service does not know: the
	// refusal comes before anything is looked up.
	status, body = ctl.do(t, "POST", "/v1/sandboxes/sbx_nope/shell", nil)
	if status != http.StatusNotImplemented || errCode(body) != "unsupported" {
		t.Fatalf("an unknown sandbox: status %d (%v), want 501 (unsupported)", status, body)
	}

	// The Go client gives it as an error with the code, not as a session.
	var apiErr *client.Error
	c := ctl.api
	if _, err := c.Shell(bg, id, client.ShellOptions{}); err == nil {
		t.Fatal("the client opened a session through the control service")
	} else if !errors.As(err, &apiErr) || apiErr.Code != "unsupported" {
		t.Fatalf("the client got %v, want the code unsupported", err)
	}
}

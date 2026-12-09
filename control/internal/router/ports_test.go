package router_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"boxfork/internal/client"
)

// A connection to a port of a sandbox is not available through a control
// service, and the answer says so plainly and says where to open one. It
// never hangs and it is never a failure of the service.
func TestAConnectionToAPortThroughAControlServiceIsRefused(t *testing.T) {
	ctl, _, _ := two(t, options{})
	id := ctl.create(t, map[string]any{})

	status, body := ctl.do(t, "POST", "/v1/sandboxes/"+id+"/ports/8000", nil)
	if status != http.StatusNotImplemented || errCode(body) != "unsupported" {
		t.Fatalf("status %d (%v), want 501 (unsupported)", status, body)
	}
	e, _ := body["error"].(map[string]any)
	msg, _ := e["message"].(string)
	for _, want := range []string{"port", "cluster", "GET /v1/clusters", "not known here"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("the answer does not hold %q: %q", want, msg)
		}
	}

	// The same for a sandbox that the control service does not know: the
	// refusal comes before anything is looked up.
	status, body = ctl.do(t, "POST", "/v1/sandboxes/sbx_nope/ports/8000", nil)
	if status != http.StatusNotImplemented || errCode(body) != "unsupported" {
		t.Fatalf("an unknown sandbox: status %d (%v), want 501 (unsupported)", status, body)
	}

	// The Go client gives it as an error with the code, not as a bridge.
	var apiErr *client.Error
	if _, err := ctl.api.Bridge(bg, id, 8000); err == nil {
		t.Fatal("the client opened a bridge through the control service")
	} else if !errors.As(err, &apiErr) || apiErr.Code != "unsupported" {
		t.Fatalf("the client got %v, want the code unsupported", err)
	}
}

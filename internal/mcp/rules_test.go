package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"agentbox/internal/apitest"
	"agentbox/internal/client"
	"agentbox/internal/mcp"
	"agentbox/internal/sandbox"
	"agentbox/internal/tools"
)

// call sends a tools/call under the given id without waiting for its answer.
func (a *agent) call(id any, name string, args any) {
	a.t.Helper()
	a.write(obj{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": obj{"name": name, "arguments": args}})
}

// outcome waits for the answer to a tools/call and returns its text and
// whether it reported an error.
func (a *agent) outcome(id any) (string, bool) {
	a.t.Helper()
	reply := a.wait(id, 30*time.Second)
	res, _ := reply["result"].(obj)
	if res == nil {
		a.t.Fatalf("call %v was answered with %v", id, reply)
	}
	isErr, _ := res["isError"].(bool)
	return res["content"].([]any)[0].(obj)["text"].(string), isErr
}

// One of the protocol versions this server speaks lets a client send several
// messages as one. Their answers go back as one.
func TestABatchOfMessages(t *testing.T) {
	a := connect(t, nil)
	a.write(`[` +
		`{"jsonrpc":"2.0","id":1,"method":"ping"},` +
		`{"jsonrpc":"2.0","method":"notifications/initialized"},` +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"},` +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox_exec","arguments":{"command":"sleep 0.3; echo batched"}}},` +
		`{"jsonrpc":"2.0","id":4,"method":"no/such"},` +
		`5]`)
	for _, id := range []any{1, 2, 3, 4} {
		if a.wait(id, 20*time.Second) == nil {
			t.Fatalf("no answer to %v", id)
		}
	}
	a.mu.Lock()
	lines, batches := a.lines, a.batches
	a.mu.Unlock()
	// One line for the lot, sent once the slowest was done, with an answer
	// for everything that asked and for the entry that was not a message.
	if lines != 1 || len(batches) != 1 || len(batches[0]) != 5 {
		t.Fatalf("%d lines, batches %v", lines, batches)
	}
	if text, isErr := a.outcome(3); isErr || !strings.Contains(text, "batched") {
		t.Fatalf("the call in the batch: (%v) %q", isErr, text)
	}
	if code, _, _ := rpcError(a.wait(4, 0)); code != -32601 {
		t.Fatalf("an unknown method in a batch gave %v", code)
	}
	if code, _, _ := rpcError(a.wait(nil, 0)); code != -32600 {
		t.Fatalf("an entry that is not a message gave %v", code)
	}

	// Notifications alone are answered with nothing at all.
	a.write(`[{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":99}}]`)
	a.ask("ping", nil)
	a.mu.Lock()
	lines = a.lines
	a.mu.Unlock()
	if lines != 2 {
		t.Fatalf("%d lines after a batch of notifications and a ping", lines)
	}
}

// A message over the size limit cannot be answered under its id, which went
// by with the rest of it, but it is refused in words, and the messages
// behind it are served.
func TestAMessageOverTheLimit(t *testing.T) {
	a := connect(t, nil)
	a.ok("sandbox_exec", obj{"command": "true"})
	// The limit is what the daemon takes for the arguments of a tool call,
	// 8 MiB, with room for the envelope: a file just under that goes through.
	if text := a.ok("sandbox_write_file", obj{"path": "/tmp/big", "content": strings.Repeat("b", 7<<20)}); !strings.Contains(text, "/tmp/big") {
		t.Fatalf("a file of 7 MiB: %q", text)
	}
	go io.WriteString(a.in, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_write_file","arguments":{"path":"/tmp/x","content":"`+strings.Repeat("a", 10<<20)+`"}}}`+"\n")
	reply := a.wait(nil, 60*time.Second)
	if code, msg, _ := rpcError(reply); code != -32600 || !strings.Contains(msg, "9 MiB") {
		t.Fatalf("a message of 10 MiB gave %v", reply)
	}
	if text := a.ok("sandbox_exec", obj{"command": "echo still here"}); !strings.Contains(text, "still here") {
		t.Fatalf("after the long message: %q", text)
	}
	if n := len(a.sandboxes()); n != 1 {
		t.Fatalf("%d sandboxes", n)
	}
}

type deaf struct{}

func (deaf) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// An agent that has stopped reading cannot be served any more, whether or
// not it has stopped writing. The server ends, so that its sandboxes can be
// cleaned up.
func TestTheAgentStopsReading(t *testing.T) {
	dir := t.TempDir()
	d, err := apitest.New(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(d.Server.Handler())
	defer ts.Close()
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	sess := &mcp.Session{Backend: c}
	srv := &mcp.Server{Session: sess, Version: "test"}
	inR, inW := io.Pipe()
	defer inW.Close()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background(), inR, deaf{}) }()
	go io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_exec","arguments":{"command":"true"}}}`+"\n")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the server went on serving an agent that cannot hear it")
	}
	if n := len(d.Manager.List()); n != 1 {
		t.Fatalf("%d sandboxes before the session closed", n)
	}
	if errs := sess.Close(context.Background()); len(errs) != 0 || len(d.Manager.List()) != 0 {
		t.Fatalf("after the session closed: %v, %d sandboxes", errs, len(d.Manager.List()))
	}
}

// The cap is on what the session has, not on what it had when a call was
// looked at: calls made at once are held to it together.
func TestTheCapHoldsForCallsMadeAtOnce(t *testing.T) {
	a := connect(t, func(s *mcp.Session) { s.MaxSandboxes = 2 })
	for i := 0; i < 8; i++ {
		a.call(fmt.Sprintf("c%d", i), "sandbox_create", obj{})
	}
	made, refused := 0, 0
	for i := 0; i < 8; i++ {
		text, isErr := a.outcome(fmt.Sprintf("c%d", i))
		switch {
		case !isErr:
			made++
		case strings.Contains(text, "at most 2"):
			refused++
		default:
			t.Errorf("call %d: %q", i, text)
		}
	}
	if made != 2 || refused != 6 || len(a.sandboxes()) != 2 {
		t.Fatalf("%d made, %d refused, %d exist under a cap of 2", made, refused, len(a.sandboxes()))
	}

	// The same for the session's own sandbox and forks of it.
	a = connect(t, func(s *mcp.Session) { s.MaxSandboxes = 3 })
	for i := 0; i < 6; i++ {
		a.call(fmt.Sprintf("f%d", i), "sandbox_fork", obj{"count": 2})
	}
	made = 0
	for i := 0; i < 6; i++ {
		if _, isErr := a.outcome(fmt.Sprintf("f%d", i)); !isErr {
			made++
		}
	}
	if made != 1 || len(a.sandboxes()) != 3 {
		t.Fatalf("%d forks of two were made and %d sandboxes exist under a cap of 3", made, len(a.sandboxes()))
	}
}

// Space set aside for a call that then fails is given back.
func TestACallThatFailsTakesNoRoom(t *testing.T) {
	a := connect(t, func(s *mcp.Session) { s.MaxSandboxes = 1 })
	for i := 0; i < 3; i++ {
		if text, isErr := a.tool("sandbox_create", obj{"image": "no/such:image"}); !isErr || strings.Contains(text, "at most") {
			t.Fatalf("a create from an image that does not exist: (%v) %q", isErr, text)
		}
		if text, isErr := a.tool("sandbox_create", obj{"cpus": "many"}); !isErr || strings.Contains(text, "at most") {
			t.Fatalf("a create that is refused: (%v) %q", isErr, text)
		}
	}
	a.ok("sandbox_create", obj{})
	if text, isErr := a.tool("sandbox_create", obj{}); !isErr || !strings.Contains(text, "at most 1") {
		t.Fatalf("a create past the cap: (%v) %q", isErr, text)
	}
}

// What the daemon reads as a count, the session counts. Any other spelling
// is refused by the daemon and starts nothing.
func TestTheCapCannotBeSpeltAround(t *testing.T) {
	a := connect(t, func(s *mcp.Session) { s.MaxSandboxes = 3 })
	a.ok("sandbox_exec", obj{"command": "true"})
	for _, args := range []obj{{"Count": 6}, {"COUNT": 6}, {"count": 2.5}, {"count": "6"}} {
		if text, isErr := a.tool("sandbox_fork", args); !isErr {
			t.Errorf("a fork with %v was carried out: %q", args, text)
		}
	}
	if n := len(a.sandboxes()); n != 1 {
		t.Fatalf("%d sandboxes under a cap of 3", n)
	}
	// And the refusals took no room.
	a.ok("sandbox_fork", obj{"count": 2})
}

// A call is refused for what it says before anything is started on the
// strength of it.
func TestACallThatMakesNoSenseStartsNothing(t *testing.T) {
	a := connect(t, nil)
	for _, args := range []any{[]int{1, 2}, "ls", 7} {
		reply := a.ask("tools/call", obj{"name": "sandbox_exec", "arguments": args})
		res, _ := reply["result"].(obj)
		if res == nil || res["isError"] != true || !strings.Contains(fmt.Sprint(res["content"]), "must be a JSON object") {
			t.Errorf("arguments %v were answered %v", args, reply)
		}
	}
	if n := len(a.sandboxes()); n != 0 {
		t.Fatalf("%d sandboxes were started for calls that made no sense", n)
	}
}

func TestASandboxIDThatIsNotOne(t *testing.T) {
	a := connect(t, nil)
	for _, id := range []any{123, []string{"sbx_1"}, true} {
		text, isErr := a.tool("sandbox_exec", obj{"sandbox_id": id, "command": "echo ran"})
		if !isErr || strings.Contains(text, "ran") || !strings.Contains(text, "sandbox_id") {
			t.Errorf("sandbox_id %v: (%v) %q", id, isErr, text)
		}
	}
	// Not replaced with the session's own sandbox, and none was started.
	if n := len(a.sandboxes()); n != 0 {
		t.Fatalf("%d sandboxes were started", n)
	}
	// Left out, null or empty, the session's own is used.
	if text := a.ok("sandbox_exec", obj{"sandbox_id": nil, "command": "echo ran"}); !strings.Contains(text, "ran") {
		t.Fatalf("a null sandbox_id: %q", text)
	}
}

type backend struct {
	err error
}

func (b backend) CallTool(context.Context, string, json.RawMessage) (tools.Result, error) {
	return tools.Result{}, b.err
}
func (backend) Kill(context.Context, string) error { return nil }
func (backend) SetTimeout(context.Context, string, time.Duration) (sandbox.Sandbox, error) {
	return sandbox.Sandbox{}, nil
}

// What the daemon refuses is named as the daemon names it, so that a program
// around the agent can tell "too large" from "no daemon".
func TestARefusalKeepsTheDaemonsCode(t *testing.T) {
	ctx := context.Background()
	s := &mcp.Session{Backend: backend{err: &client.Error{Status: 413, Code: "too_large", Message: "the request body is too large"}}}
	res, err := s.Call(ctx, "sandbox_list", nil)
	if err != nil || !res.IsError || res.Code != "too_large" || !strings.Contains(res.Text, "refused the call: the request body is too large") {
		t.Fatalf("a refusal: %+v, %v", res, err)
	}
	s = &mcp.Session{Backend: backend{err: errors.New("the agentbox daemon at http://127.0.0.1:1 could not be reached")}}
	res, err = s.Call(ctx, "sandbox_list", nil)
	if err != nil || !res.IsError || res.Code != "unreachable" || !strings.HasPrefix(res.Text, "the agentbox daemon at") {
		t.Fatalf("no daemon: %+v, %v", res, err)
	}
}

// A sandbox the session looks after is removed once it has gone unused for
// the session's idle time. A command that runs longer than that is using
// it all the while.
func TestASandboxOutlivesTheCommandsRunningInIt(t *testing.T) {
	a := connect(t, func(s *mcp.Session) { s.Idle = time.Minute })
	left := func(id string) time.Duration {
		sb, err := a.d.Manager.Get(id)
		if err != nil || sb.ExpiresAt == nil {
			t.Fatalf("sandbox %s: %+v %v", id, sb, err)
		}
		return time.Until(*sb.ExpiresAt)
	}
	a.ok("sandbox_exec", obj{"command": "true"})
	own := a.sandboxes()[0]
	if d := left(own); d > time.Minute {
		t.Fatalf("at rest it expires in %v", d)
	}

	a.call("long", "sandbox_exec", obj{"command": "sleep 3"})
	time.Sleep(time.Second)
	// It can run for half an hour, so its sandbox is there that long.
	if d := left(own); d < 30*time.Minute || d > 31*time.Minute+5*time.Second {
		t.Fatalf("with a command under way it expires in %v", d)
	}
	// A short call in the same sandbox does not cut that down behind the
	// long one's back.
	a.ok("sandbox_exec", obj{"command": "true"})
	a.ok("sandbox_read_file", obj{"path": "/etc/hosts"})
	if d := left(own); d < 30*time.Minute {
		t.Fatalf("after a short call beside the long one it expires in %v", d)
	}
	if _, isErr := a.outcome("long"); isErr {
		t.Fatal("the long command failed")
	}
	// Once nothing runs in it, it is back to the idle time.
	if d := left(own); d > time.Minute || d < 50*time.Second {
		t.Fatalf("after the command it expires in %v", d)
	}

	// One with a timeout the agent chose keeps it.
	before := a.sandboxes()
	a.ok("sandbox_create", obj{"timeout_seconds": 45})
	ids := a.sandboxes()
	sort.Strings(ids)
	var chosen string
	for _, id := range ids {
		if !strings.Contains(strings.Join(before, " "), id) {
			chosen = id
		}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.call("chosen", "sandbox_exec", obj{"sandbox_id": chosen, "command": "sleep 1"})
		a.outcome("chosen")
	}()
	time.Sleep(500 * time.Millisecond)
	if d := left(chosen); d > 45*time.Second {
		t.Fatalf("a sandbox with a chosen timeout of 45 s expires in %v while a command runs", d)
	}
	wg.Wait()
}

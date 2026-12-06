package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
	"boxfork/internal/mcp"
	"boxfork/internal/sandbox"
	"boxfork/internal/tools"
)

type obj = map[string]any

// agent plays the part of an MCP client on the other end of the streams.
type agent struct {
	t    *testing.T
	d    *apitest.Daemon
	dir  string
	sess *mcp.Session
	in   io.WriteCloser
	done chan error

	mu      sync.Mutex
	cond    *sync.Cond
	replies map[string]obj
	batches [][]obj
	lines   int
	bad     []string
}

func connect(t *testing.T, change func(*mcp.Session)) *agent {
	t.Helper()
	dir := t.TempDir()
	d, err := apitest.New(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(d.Server.Handler())
	t.Cleanup(ts.Close)
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	sess := &mcp.Session{Backend: c, Idle: 10 * time.Minute}
	if change != nil {
		change(sess)
	}
	a := &agent{t: t, d: d, dir: dir, sess: sess, done: make(chan error, 1), replies: map[string]obj{}}
	a.cond = sync.NewCond(&a.mu)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	a.in = inW
	srv := &mcp.Server{Session: sess, Version: "test"}
	go func() {
		err := srv.Serve(context.Background(), inR, outW)
		// A server that has stopped reads no more: a test that still writes
		// to it is told so at once instead of waiting for ever.
		inR.CloseWithError(fmt.Errorf("the server has stopped: %v", err))
		a.done <- err
		outW.Close()
	}()
	go func() {
		r := bufio.NewReaderSize(outR, 1<<20)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				a.mu.Lock()
				a.lines++
				var msg obj
				var batch []obj
				// Everything the server writes must be one protocol message
				// per line, or one batch of them, and nothing else.
				switch {
				case !strings.HasSuffix(line, "\n"):
					a.bad = append(a.bad, line)
				case json.Unmarshal([]byte(line), &msg) == nil && msg["jsonrpc"] == "2.0":
					batch = []obj{msg}
				case json.Unmarshal([]byte(line), &batch) == nil && len(batch) > 0:
					a.batches = append(a.batches, batch)
				default:
					a.bad = append(a.bad, line)
				}
				for _, msg := range batch {
					if msg["jsonrpc"] != "2.0" {
						a.bad = append(a.bad, line)
						break
					}
					id, _ := json.Marshal(msg["id"])
					a.replies[string(id)] = msg
				}
				a.cond.Broadcast()
				a.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		a.in.Close()
		a.mu.Lock()
		defer a.mu.Unlock()
		if len(a.bad) > 0 {
			t.Errorf("the server wrote lines that are not protocol messages: %q", a.bad)
		}
	})
	return a
}

func (a *agent) write(msg any) {
	a.t.Helper()
	raw, ok := msg.(string)
	if !ok {
		b, err := json.Marshal(msg)
		if err != nil {
			a.t.Fatal(err)
		}
		raw = string(b)
	}
	if _, err := io.WriteString(a.in, raw+"\n"); err != nil {
		a.t.Fatal(err)
	}
}

// wait returns the reply to the request with that id, or nil after d.
func (a *agent) wait(id any, d time.Duration) obj {
	key, _ := json.Marshal(id)
	deadline := time.Now().Add(d)
	timer := time.AfterFunc(d, func() { a.mu.Lock(); a.cond.Broadcast(); a.mu.Unlock() })
	defer timer.Stop()
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.replies[string(key)] == nil {
		if time.Now().After(deadline) {
			return nil
		}
		a.cond.Wait()
	}
	return a.replies[string(key)]
}

var nextID = 100

// ask sends a request in the stateless protocol and returns its reply.
func (a *agent) ask(method string, params obj) obj {
	a.t.Helper()
	nextID++
	id := nextID
	if params == nil {
		params = obj{}
	}
	params["_meta"] = obj{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientCapabilities": obj{},
		"io.modelcontextprotocol/clientInfo":         obj{"name": "test", "version": "1"},
	}
	a.write(obj{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	reply := a.wait(id, 20*time.Second)
	if reply == nil {
		a.t.Fatalf("no reply to %s", method)
	}
	return reply
}

// tool calls a tool and returns its text and whether it reported an error.
func (a *agent) tool(name string, args obj) (string, bool) {
	a.t.Helper()
	reply := a.ask("tools/call", obj{"name": name, "arguments": args})
	res, _ := reply["result"].(obj)
	if res == nil {
		a.t.Fatalf("%s was answered with %v", name, reply)
	}
	if res["resultType"] != "complete" {
		a.t.Fatalf("%s: resultType is %v", name, res["resultType"])
	}
	content := res["content"].([]any)
	if len(content) != 1 || content[0].(obj)["type"] != "text" {
		a.t.Fatalf("%s: content is %v", name, content)
	}
	isErr, _ := res["isError"].(bool)
	return content[0].(obj)["text"].(string), isErr
}

func (a *agent) ok(name string, args obj) string {
	a.t.Helper()
	text, isErr := a.tool(name, args)
	if isErr {
		a.t.Fatalf("%s failed: %s", name, text)
	}
	return text
}

func rpcError(reply obj) (float64, string, obj) {
	e, _ := reply["error"].(obj)
	if e == nil {
		return 0, "", nil
	}
	data, _ := e["data"].(obj)
	return e["code"].(float64), e["message"].(string), data
}

func (a *agent) sandboxes() []string {
	var ids []string
	for _, sb := range a.d.Manager.List() {
		ids = append(ids, sb.ID)
	}
	return ids
}

func TestDiscoverDescribesTheServer(t *testing.T) {
	a := connect(t, nil)
	res := a.ask("server/discover", nil)["result"].(obj)
	versions := fmt.Sprint(res["supportedVersions"])
	if versions != "[2026-07-28 2025-11-25 2025-06-18 2025-03-26 2024-11-05]" {
		t.Fatalf("supportedVersions %s", versions)
	}
	if res["resultType"] != "complete" || res["cacheScope"] != "public" || res["ttlMs"].(float64) <= 0 {
		t.Fatalf("discover result %v", res)
	}
	if caps := res["capabilities"].(obj); caps["tools"] == nil || len(caps) != 1 {
		t.Fatalf("capabilities %v", caps)
	}
	info := res["_meta"].(obj)["io.modelcontextprotocol/serverInfo"].(obj)
	if info["name"] != "boxfork" || info["version"] != "test" {
		t.Fatalf("serverInfo %v", info)
	}
	text, _ := res["instructions"].(string)
	if !strings.Contains(text, "sandbox") {
		t.Fatalf("instructions %q", text)
	}
	// They name each tool that works without a sandbox_id, and no other.
	for _, tool := range tools.List() {
		if named := strings.Contains(text, tool.Name+",") || strings.Contains(text, tool.Name+" "); named != tool.SessionSandbox {
			t.Errorf("the instructions name %s: %v; it works without a sandbox_id: %v", tool.Name, named, tool.SessionSandbox)
		}
	}
}

func TestToolsList(t *testing.T) {
	a := connect(t, nil)
	first := a.ask("tools/list", nil)["result"].(obj)
	second := a.ask("tools/list", obj{"cursor": "anything"})["result"].(obj)
	x, _ := json.Marshal(first["tools"])
	y, _ := json.Marshal(second["tools"])
	if string(x) != string(y) {
		t.Fatal("the tool list is not the same on every request")
	}
	if first["resultType"] != "complete" || first["cacheScope"] != "public" || first["ttlMs"] == nil || first["nextCursor"] != nil {
		t.Fatalf("list result fields: %v %v %v %v", first["resultType"], first["cacheScope"], first["ttlMs"], first["nextCursor"])
	}
	list := first["tools"].([]any)
	var names []string
	for _, raw := range list {
		tool := raw.(obj)
		names = append(names, tool["name"].(string))
		schema := tool["inputSchema"].(obj)
		if schema["type"] != "object" || tool["description"] == "" || tool["title"] == "" {
			t.Errorf("tool %v is not well formed", tool["name"])
		}
		if tool["input_schema"] != nil {
			t.Errorf("tool %v carries the API's field names, not the protocol's", tool["name"])
		}
	}
	want := "sandbox_create sandbox_exec sandbox_read_file sandbox_write_file sandbox_snapshot sandbox_fork sandbox_reset sandbox_list sandbox_kill gpu_list"
	if strings.Join(names, " ") != want {
		t.Fatalf("tools: %v", names)
	}
	ann := list[8].(obj)["annotations"].(obj)
	if ann["destructiveHint"] != true || ann["readOnlyHint"] != false {
		t.Fatalf("sandbox_kill is annotated %v", ann)
	}
	if ann := list[6].(obj)["annotations"].(obj); ann["destructiveHint"] != true || ann["readOnlyHint"] != false {
		t.Fatalf("sandbox_reset is annotated %v", ann)
	}
	if ann := list[7].(obj)["annotations"].(obj); ann["readOnlyHint"] != true || ann["destructiveHint"] != false {
		t.Fatalf("sandbox_list is annotated %v", ann)
	}
}

func TestTheSessionGetsItsOwnSandbox(t *testing.T) {
	a := connect(t, nil)
	if len(a.sandboxes()) != 0 {
		t.Fatal("a sandbox exists before anything was asked")
	}
	// Listing tools or asking who the server is starts nothing.
	a.ask("tools/list", nil)
	a.ask("server/discover", nil)
	a.ok("sandbox_list", obj{})
	if len(a.sandboxes()) != 0 {
		t.Fatal("a sandbox was started without being needed")
	}

	file := filepath.Join(a.dir, "note.txt")
	text := a.ok("sandbox_write_file", obj{"path": file, "content": "kept"})
	ids := a.sandboxes()
	if len(ids) != 1 || !strings.Contains(text, ids[0]) || !strings.Contains(text, "started for this session") {
		t.Fatalf("first use: sandboxes %v, said %q", ids, text)
	}
	// Later calls use the same one, and say nothing more about it.
	text = a.ok("sandbox_exec", obj{"command": "cat " + file})
	if !strings.Contains(text, "kept") || strings.Contains(text, "started for this session") || len(a.sandboxes()) != 1 {
		t.Fatalf("second use: sandboxes %v, said %q", a.sandboxes(), text)
	}
	if text = a.ok("sandbox_read_file", obj{"path": file}); text != "kept" {
		t.Fatalf("read said %q", text)
	}
	// Naming a sandbox uses that one.
	other := a.d.Manager.List()[0].ID
	if text = a.ok("sandbox_exec", obj{"sandbox_id": other, "command": "echo named"}); !strings.Contains(text, "named") || len(a.sandboxes()) != 1 {
		t.Fatalf("named use: %q", text)
	}
}

func TestTwoFirstCallsAtOnceShareOneSandbox(t *testing.T) {
	a := connect(t, nil)
	for i := 1; i <= 6; i++ {
		a.write(obj{"jsonrpc": "2.0", "id": i, "method": "tools/call", "params": obj{"name": "sandbox_exec", "arguments": obj{"command": "echo " + strconv.Itoa(i)}}})
	}
	for i := 1; i <= 6; i++ {
		if a.wait(i, 20*time.Second) == nil {
			t.Fatalf("no reply to call %d", i)
		}
	}
	if ids := a.sandboxes(); len(ids) != 1 {
		t.Fatalf("%d sandboxes were started for one session", len(ids))
	}
}

func TestTheOwnSandboxFollowsTheSessionsSettings(t *testing.T) {
	a := connect(t, func(s *mcp.Session) { s.Image, s.GPU = "python:3.12", 1 })
	a.ok("sandbox_exec", obj{"command": "true"})
	sb := a.d.Manager.List()[0]
	if sb.Image != "python:3.12" || len(sb.GPUs) != 1 {
		t.Fatalf("the session's sandbox is %+v", sb)
	}
}

func TestSandboxesLiveWhileUsed(t *testing.T) {
	a := connect(t, nil) // idle time 10 minutes; the daemon's own default is 5
	left := func(id string) time.Duration {
		sb, err := a.d.Manager.Get(id)
		if err != nil || sb.ExpiresAt == nil {
			t.Fatalf("sandbox %s: %+v %v", id, sb, err)
		}
		return time.Until(*sb.ExpiresAt)
	}
	near := func(d, want time.Duration) bool { return d > want-5*time.Second && d <= want }

	a.ok("sandbox_exec", obj{"command": "true"})
	own := a.sandboxes()[0]
	if !near(left(own), 10*time.Minute) {
		t.Fatalf("the session's sandbox expires in %v", left(own))
	}
	// Time passes; using it pushes the expiry back out.
	if _, err := a.d.Manager.SetTimeout(own, time.Minute); err != nil {
		t.Fatal(err)
	}
	a.ok("sandbox_exec", obj{"command": "true"})
	if !near(left(own), 10*time.Minute) {
		t.Fatalf("after use the session's sandbox expires in %v", left(own))
	}

	// One the agent starts without a timeout is looked after the same way.
	a.ok("sandbox_create", obj{})
	var made string
	for _, id := range a.sandboxes() {
		if id != own {
			made = id
		}
	}
	if !near(left(made), 10*time.Minute) {
		t.Fatalf("a sandbox the agent started expires in %v", left(made))
	}
	a.d.Manager.SetTimeout(made, time.Minute)
	a.ok("sandbox_exec", obj{"sandbox_id": made, "command": "true"})
	if !near(left(made), 10*time.Minute) {
		t.Fatalf("after use it expires in %v", left(made))
	}

	// One the agent gave a timeout keeps exactly that: the session does not
	// overrule a choice.
	before := a.sandboxes()
	a.ok("sandbox_create", obj{"timeout_seconds": 60})
	var chosen string
	for _, id := range a.sandboxes() {
		if !strings.Contains(strings.Join(before, " "), id) {
			chosen = id
		}
	}
	a.ok("sandbox_exec", obj{"sandbox_id": chosen, "command": "true"})
	if left(chosen) > time.Minute {
		t.Fatalf("a sandbox with a chosen timeout of 60s now expires in %v", left(chosen))
	}

	// One the session did not start is not touched either.
	outside, err := a.d.Manager.Create(context.Background(), sandbox.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	a.d.Manager.SetTimeout(outside.ID, time.Minute)
	a.ok("sandbox_exec", obj{"sandbox_id": outside.ID, "command": "true"})
	if left(outside.ID) > time.Minute {
		t.Fatalf("someone else's sandbox had its expiry moved to %v", left(outside.ID))
	}
}

func TestASandboxThatExpiredIsReplacedAndSaidSo(t *testing.T) {
	a := connect(t, nil)
	a.ok("sandbox_exec", obj{"command": "true"})
	old := a.sandboxes()[0]
	if err := a.d.Manager.Kill(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	text := a.ok("sandbox_exec", obj{"command": "echo still works"})
	ids := a.sandboxes()
	if len(ids) != 1 || ids[0] == old {
		t.Fatalf("sandboxes after the old one went: %v", ids)
	}
	// The agent must learn that its files are gone, not find out later.
	if !strings.Contains(text, old) || !strings.Contains(text, ids[0]) || !strings.Contains(text, "Files from before are gone") || !strings.Contains(text, "still works") {
		t.Fatalf("the replacement was announced as %q", text)
	}
	// A sandbox the agent named that is gone is not replaced by guesswork.
	text, isErr := a.tool("sandbox_exec", obj{"sandbox_id": old, "command": "true"})
	if !isErr || !strings.Contains(text, "No sandbox has that id") || len(a.sandboxes()) != 1 {
		t.Fatalf("a named, missing sandbox gave (%v) %q", isErr, text)
	}
}

func TestTheSessionsCap(t *testing.T) {
	a := connect(t, func(s *mcp.Session) { s.MaxSandboxes = 3 })
	a.ok("sandbox_exec", obj{"command": "true"}) // the session's own: 1
	a.ok("sandbox_create", obj{})                // 2
	if text, isErr := a.tool("sandbox_fork", obj{"count": 2}); !isErr || !strings.Contains(text, "at most 3") {
		t.Fatalf("a fork past the cap gave (%v) %q", isErr, text)
	}
	a.ok("sandbox_fork", obj{"count": 1}) // 3
	if text, isErr := a.tool("sandbox_create", obj{}); !isErr || !strings.Contains(text, "sandbox_kill") {
		t.Fatalf("a create past the cap gave (%v) %q", isErr, text)
	}
	if n := len(a.sandboxes()); n != 3 {
		t.Fatalf("%d sandboxes exist under a cap of 3", n)
	}
	// Removing one makes room again.
	a.ok("sandbox_kill", obj{"sandbox_id": a.sess.Sandboxes()[0]})
	a.ok("sandbox_create", obj{})
}

func TestTheOlderHandshake(t *testing.T) {
	a := connect(t, nil)
	for i, c := range []struct{ asked, want string }{
		{"2025-06-18", "2025-06-18"}, // one both sides know: that one
		{"2024-11-05", "2024-11-05"},
		{"2099-01-01", "2025-11-25"}, // unknown: the newest this server has of that era
		{"", "2025-11-25"},
	} {
		a.write(obj{"jsonrpc": "2.0", "id": i, "method": "initialize", "params": obj{"protocolVersion": c.asked, "capabilities": obj{}, "clientInfo": obj{"name": "old", "version": "1"}}})
		res := a.wait(i, 5*time.Second)["result"].(obj)
		if res["protocolVersion"] != c.want {
			t.Errorf("asked for %q, got %v", c.asked, res["protocolVersion"])
		}
		if res["serverInfo"].(obj)["name"] != "boxfork" || res["capabilities"].(obj)["tools"] == nil || res["instructions"] == "" {
			t.Errorf("initialize result %v", res)
		}
	}
	// The rest of an old client's conversation: no _meta anywhere.
	a.write(obj{"jsonrpc": "2.0", "method": "notifications/initialized"})
	a.write(obj{"jsonrpc": "2.0", "id": "p", "method": "ping"})
	if res, ok := a.wait("p", 5*time.Second)["result"].(obj); !ok || len(res) != 0 {
		t.Fatalf("ping answered %v", res)
	}
	a.write(obj{"jsonrpc": "2.0", "id": "l", "method": "tools/list"})
	if n := len(a.wait("l", 5*time.Second)["result"].(obj)["tools"].([]any)); n != 10 {
		t.Fatalf("%d tools listed to an old client", n)
	}
	a.write(obj{"jsonrpc": "2.0", "id": "c", "method": "tools/call", "params": obj{"name": "sandbox_exec", "arguments": obj{"command": "echo old client"}}})
	res := a.wait("c", 20*time.Second)["result"].(obj)
	if res["isError"] != false || !strings.Contains(res["content"].([]any)[0].(obj)["text"].(string), "old client") {
		t.Fatalf("an old client's call gave %v", res)
	}
}

func TestProtocolErrors(t *testing.T) {
	a := connect(t, nil)

	a.write(obj{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": obj{"_meta": obj{"io.modelcontextprotocol/protocolVersion": "1900-01-01"}}})
	code, _, data := rpcError(a.wait(1, 5*time.Second))
	if code != -32022 || data["requested"] != "1900-01-01" || len(data["supported"].([]any)) != 5 {
		t.Fatalf("an unknown version gave %v %v", code, data)
	}
	a.write(obj{"jsonrpc": "2.0", "id": 2, "method": "resources/list"})
	if code, msg, _ := rpcError(a.wait(2, 5*time.Second)); code != -32601 || !strings.Contains(msg, "resources/list") {
		t.Fatalf("an unknown method gave %v %q", code, msg)
	}
	a.write(obj{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": obj{"name": "sandbox_teleport", "arguments": obj{}}})
	if code, msg, _ := rpcError(a.wait(3, 5*time.Second)); code != -32602 || msg != "Unknown tool: sandbox_teleport" {
		t.Fatalf("an unknown tool gave %v %q", code, msg)
	}
	a.write(obj{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": obj{}})
	if code, _, _ := rpcError(a.wait(4, 5*time.Second)); code != -32602 {
		t.Fatalf("a call with no tool name gave %v", code)
	}
	a.write(`{"jsonrpc": "2.0", "id": 5, "method": `)
	if code, _, _ := rpcError(a.wait(nil, 5*time.Second)); code != -32700 {
		t.Fatalf("broken JSON gave %v", code)
	}
	a.mu.Lock()
	delete(a.replies, "null")
	a.mu.Unlock()
	// A method that is not a string is a bad request, and is answered under
	// its own id.
	a.write(`{"jsonrpc": "2.0", "id": 7, "method": 123}`)
	if code, _, _ := rpcError(a.wait(7, 5*time.Second)); code != -32600 {
		t.Fatalf("a method that is a number gave %v", code)
	}
	a.write(`[]`)
	if code, _, _ := rpcError(a.wait(nil, 5*time.Second)); code != -32600 {
		t.Fatalf("an empty batch gave %v", code)
	}
	a.mu.Lock()
	delete(a.replies, "null")
	a.mu.Unlock()

	// A mistake in a tool's arguments is not a protocol error: the model
	// must see it to correct itself.
	text, isErr := a.tool("sandbox_exec", obj{"comand": "ls"})
	if !isErr || !strings.Contains(text, `unknown field "comand"`) {
		t.Fatalf("a misspelt argument gave (%v) %q", isErr, text)
	}

	// Notifications, known or not, and stray replies are never answered.
	a.mu.Lock()
	before := a.lines
	a.mu.Unlock()
	a.write(obj{"jsonrpc": "2.0", "method": "notifications/initialized"})
	a.write(obj{"jsonrpc": "2.0", "method": "notifications/whatever", "params": obj{}})
	a.write(obj{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": obj{"requestId": 424242}})
	a.write(obj{"jsonrpc": "2.0", "id": 9, "result": obj{}})
	a.write("")
	a.ask("server/discover", nil) // everything before this has been read
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lines != before+1 {
		t.Fatalf("%d lines were written in answer to notifications", a.lines-before-1)
	}
}

func TestALongCallDoesNotHoldUpOthersAndCanBeCancelled(t *testing.T) {
	a := connect(t, nil)
	a.ok("sandbox_exec", obj{"command": "true"})
	pidFile := filepath.Join(a.dir, "pid")
	a.write(obj{"jsonrpc": "2.0", "id": "slow", "method": "tools/call", "params": obj{"name": "sandbox_exec", "arguments": obj{"command": "echo $$ > " + pidFile + "; exec sleep 60"}}})

	// Wait for the slow command to be running.
	var pid int
	for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if time.Now().After(deadline) {
			t.Fatal("the slow command never started")
		}
	}
	// Other calls are answered while it runs.
	begin := time.Now()
	if text := a.ok("sandbox_exec", obj{"command": "echo quick"}); !strings.Contains(text, "quick") || time.Since(begin) > 5*time.Second {
		t.Fatalf("a quick call behind a slow one took %v", time.Since(begin))
	}
	if a.wait("slow", 0) != nil {
		t.Fatal("the slow call was answered early")
	}

	a.write(obj{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": obj{"requestId": "slow", "reason": "the user pressed stop"}})
	// The command is stopped...
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the cancelled command is still running")
		}
	}
	// ...and a cancelled request gets no answer.
	a.ask("server/discover", nil)
	if reply := a.wait("slow", 300*time.Millisecond); reply != nil {
		t.Fatalf("a cancelled call was answered: %v", reply)
	}
	// The sandbox is still usable.
	a.ok("sandbox_exec", obj{"command": "true"})
}

func TestWhenTheAgentLeaves(t *testing.T) {
	a := connect(t, nil)
	a.ok("sandbox_exec", obj{"command": "true"})
	a.ok("sandbox_create", obj{})
	a.ok("sandbox_fork", obj{"count": 2})
	outside, err := a.d.Manager.Create(context.Background(), sandbox.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// One of its own that it removed itself is not removed twice.
	a.ok("sandbox_kill", obj{"sandbox_id": a.sess.Sandboxes()[0]})
	if n := len(a.sandboxes()); n != 4 {
		t.Fatalf("%d sandboxes before the agent leaves", n)
	}

	// A call still on its way when the agent hangs up is answered: this is
	// how `echo request | boxfork mcp` works.
	a.write(obj{"jsonrpc": "2.0", "id": "last", "method": "tools/call", "params": obj{"name": "sandbox_exec", "arguments": obj{"command": "sleep 0.5; echo last words"}}})
	a.in.Close()
	select {
	case err := <-a.done:
		if err != nil {
			t.Fatalf("Serve ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the server did not stop when its input closed")
	}
	if reply := a.wait("last", time.Second); reply == nil || !strings.Contains(fmt.Sprint(reply), "last words") {
		t.Fatalf("the last call was answered with %v", reply)
	}

	if errs := a.sess.Close(context.Background()); len(errs) != 0 {
		t.Fatal(errs)
	}
	// Everything the session started is gone; what it did not start is not.
	if ids := a.sandboxes(); len(ids) != 1 || ids[0] != outside.ID {
		t.Fatalf("after the session closed: %v (the outside one is %s)", ids, outside.ID)
	}
	if len(a.sess.Sandboxes()) != 0 {
		t.Fatal("the session still lists sandboxes")
	}
}

func TestKeepLeavesSandboxesRunning(t *testing.T) {
	a := connect(t, func(s *mcp.Session) { s.Keep = true })
	a.ok("sandbox_exec", obj{"command": "true"})
	a.in.Close()
	<-a.done
	if errs := a.sess.Close(context.Background()); len(errs) != 0 {
		t.Fatal(errs)
	}
	if len(a.sandboxes()) != 1 {
		t.Fatal("--keep did not keep the sandbox")
	}
}

func TestACallStillRunningWhenTheAgentLeavesIsStopped(t *testing.T) {
	a := connect(t, nil)
	a.ok("sandbox_exec", obj{"command": "true"})
	pidFile := filepath.Join(a.dir, "pid")
	a.write(obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": "sandbox_exec", "arguments": obj{"command": "echo $$ > " + pidFile + "; exec sleep 120"}}})
	var pid int
	for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never started")
		}
	}
	begin := time.Now()
	a.in.Close()
	select {
	case <-a.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the server waited for a two-minute command after the agent left")
	}
	if time.Since(begin) < 4*time.Second {
		t.Fatalf("running calls were given %v, not the grace period", time.Since(begin))
	}
	// Stopped means the command itself, not only the wait for it.
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command is still running after the server stopped")
		}
	}
}

func TestNoDaemon(t *testing.T) {
	c, err := client.New("http://127.0.0.1:1", "abx_some_key_0000000000000")
	if err != nil {
		t.Fatal(err)
	}
	a := connect(t, func(s *mcp.Session) { s.Backend = c })
	// The tools are still listed: an agent started before the daemon is not
	// left with nothing.
	if n := len(a.ask("tools/list", nil)["result"].(obj)["tools"].([]any)); n != 10 {
		t.Fatalf("%d tools listed with no daemon", n)
	}
	for _, call := range []struct {
		name string
		args obj
	}{{"sandbox_exec", obj{"command": "true"}}, {"sandbox_list", obj{}}} {
		text, isErr := a.tool(call.name, call.args)
		if !isErr || !strings.Contains(text, "could not be reached") || !strings.Contains(text, "boxfork serve") {
			t.Fatalf("%s with no daemon gave (%v) %q", call.name, isErr, text)
		}
	}
}

func TestALargeMessage(t *testing.T) {
	a := connect(t, nil)
	// Larger than any read buffer: a file written through a tool arrives as
	// one long line.
	content := strings.Repeat("0123456789abcdef", 200000) // 3.2 MB
	file := filepath.Join(a.dir, "large.txt")
	a.ok("sandbox_write_file", obj{"path": file, "content": content})
	got, err := os.ReadFile(file)
	if err != nil || string(got) != content {
		t.Fatalf("a %d byte file arrived as %d bytes (%v)", len(content), len(got), err)
	}
}

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"boxfork/internal/tools"
)

// The protocol comes in two eras. From 2026-07-28 it is stateless: there is
// no handshake, every request names its version in _meta, and the server
// describes itself in answer to server/discover. Before that a client opens
// with initialize. This server speaks both, so that old and new agents work.
const modern = "2026-07-28"

var legacy = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// Supported lists every protocol version this server speaks, newest first.
func Supported() []string { return append([]string{modern}, legacy...) }

const (
	metaVersion = "io.modelcontextprotocol/protocolVersion"
	metaServer  = "io.modelcontextprotocol/serverInfo"

	codeParse          = -32700
	codeInvalidRequest = -32600
	codeNoMethod       = -32601
	codeInvalidParams  = -32602
	codeBadVersion     = -32022

	// maxLine bounds one message; a file written through a tool travels in
	// one. The daemon takes the arguments of a tool call up to 8 MiB, so a
	// longer message could only be refused there; the rest is room for the
	// envelope.
	maxLine = 9 << 20
	// grace is how long calls still running get once the agent has hung up.
	grace = 5 * time.Second
)

const instructions = "boxfork runs code in isolated Linux sandboxes on the user's own machine or server. " +
	"sandbox_exec, sandbox_read_file, sandbox_write_file, sandbox_snapshot, sandbox_fork and sandbox_reset work with no sandbox_id: this session gets a sandbox of its own on first use. " +
	"Files stay between calls; shell state such as cd or exported variables does not. " +
	"Sandboxes started in this session are removed when it ends or after they go unused for a while, so save what matters outside them."

// Server speaks MCP over a pair of streams, one JSON-RPC message per line.
type Server struct {
	Session *Session
	Version string
	// Log gets diagnostics. It must not be the stream the agent reads.
	Log *slog.Logger

	out   io.Writer
	outMu sync.Mutex
	// gone ends Serve: the agent can no longer be answered.
	gone context.CancelFunc

	mu      sync.Mutex
	running map[string]context.CancelFunc
	wg      sync.WaitGroup
}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"-"`
	Params json.RawMessage `json:"params"`
}

// answer is where the answer to one message goes: straight to the agent, or
// into the batch the message came in. It is called exactly once for every
// message, with nil for one that gets no answer.
type answer func(msg map[string]any)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// envelope wraps a result or an error as the answer to the request with
// that id.
func envelope(id json.RawMessage, result any, e *rpcError) map[string]any {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if e != nil {
		msg["error"] = e
	} else {
		msg["result"] = result
	}
	return msg
}

// write sends one line to the agent: a message, or a batch of them.
func (s *Server) write(v any) {
	line, err := json.Marshal(v)
	if err != nil {
		s.Log.Error("an answer could not be encoded", "error", err)
		return
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	// One write per message: a line is never interleaved with another.
	if _, err := s.out.Write(append(line, '\n')); err != nil {
		// Nobody is reading. There is nothing left to serve, and the
		// session's sandboxes are waiting to be cleaned up.
		s.Log.Info("the agent has stopped reading; ending the session", "error", err)
		s.gone()
	}
}

// direct sends an answer straight to the agent.
func (s *Server) direct(msg map[string]any) {
	if msg != nil {
		s.write(msg)
	}
}

func (s *Server) serverInfo() map[string]any {
	return map[string]any{"name": "boxfork", "title": "boxfork sandboxes", "version": s.Version}
}

// result adds what every result carries in the stateless protocol. Older
// clients ignore fields they do not know.
func (s *Server) result(fields map[string]any) map[string]any {
	fields["resultType"] = "complete"
	fields["_meta"] = map[string]any{metaServer: s.serverInfo()}
	return fields
}

// Tools returns the tool list in the protocol's shape.
func Tools() []map[string]any {
	list := tools.List()
	out := make([]map[string]any, len(list))
	for i, t := range list {
		out[i] = map[string]any{
			"name":        t.Name,
			"title":       t.Title,
			"description": t.Description,
			"inputSchema": t.InputSchema,
			"annotations": map[string]any{
				"title":           t.Title,
				"readOnlyHint":    t.ReadOnly,
				"destructiveHint": t.Destructive,
				// Only running a command reaches beyond the sandbox host.
				"openWorldHint": t.Name == "sandbox_exec",
			},
		}
	}
	return out
}

// Serve answers requests from in on out until in ends or ctx is cancelled.
// It does not close the session: the caller does, once Serve has returned.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if s.Log == nil {
		s.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s.out = out
	s.running = map[string]context.CancelFunc{}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.gone = cancel

	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		r := bufio.NewReaderSize(in, 64<<10)
		for {
			line, tooLong, err := readLine(r)
			if tooLong {
				line = nil // told apart from a line by being nil
			}
			if tooLong || len(bytes.TrimSpace(line)) > 0 {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	var err error
loop:
	for {
		select {
		case line := <-lines:
			if line == nil {
				// Whose it was cannot be told: its id went by with the rest.
				s.write(envelope(nil, nil, &rpcError{Code: codeInvalidRequest, Message: fmt.Sprintf("a message was longer than the %d MiB this server accepts and was not read", maxLine>>20)}))
				continue
			}
			s.handle(ctx, line)
		case err = <-readErr:
			break loop
		case <-ctx.Done():
			err = ctx.Err()
			break loop
		}
	}
	// The agent has stopped sending. Calls already running may finish and
	// answer, briefly; then they are stopped.
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
	case <-ctx.Done():
	}
	cancel()
	<-done
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// readLine reads one line, however long. One over maxLine is read to its
// end and dropped, so that the lines after it are still served.
func readLine(r *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		part, err := r.ReadSlice('\n')
		if !tooLong {
			if line = append(line, part...); len(line) > maxLine {
				line, tooLong = nil, true
			}
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, tooLong, err
		}
	}
}

// handle takes one line: a message, or a batch of them. Batches were part of
// the protocol in one of the versions this server speaks.
func (s *Server) handle(ctx context.Context, line []byte) {
	line = bytes.TrimSpace(line)
	if line[0] != '[' {
		s.one(ctx, line, s.direct)
		return
	}
	var items []json.RawMessage
	if err := json.Unmarshal(line, &items); err != nil {
		s.write(envelope(nil, nil, &rpcError{Code: codeParse, Message: "the message is not valid JSON"}))
		return
	}
	if len(items) == 0 {
		s.write(envelope(nil, nil, &rpcError{Code: codeInvalidRequest, Message: "an empty batch asks for nothing"}))
		return
	}
	// The answers go back together, once the last of them is in.
	var mu sync.Mutex
	answers, left := make([]map[string]any, 0, len(items)), len(items)
	for _, item := range items {
		s.one(ctx, item, func(msg map[string]any) {
			mu.Lock()
			defer mu.Unlock()
			if msg != nil {
				answers = append(answers, msg)
			}
			if left--; left == 0 && len(answers) > 0 {
				s.write(answers)
			}
		})
	}
}

// one takes one message and sees that it is answered, if it is to be.
func (s *Server) one(ctx context.Context, raw []byte, to answer) {
	var msg message
	var shape struct {
		Method json.RawMessage `json:"method"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		code, text := codeInvalidRequest, "a message must be a JSON object"
		if !json.Valid(raw) {
			code, text = codeParse, "the message is not valid JSON"
		}
		to(envelope(nil, nil, &rpcError{Code: code, Message: text}))
		return
	}
	json.Unmarshal(raw, &shape)
	if len(shape.Method) > 0 && json.Unmarshal(shape.Method, &msg.Method) != nil {
		to(envelope(msg.ID, nil, &rpcError{Code: codeInvalidRequest, Message: "method must be a string"}))
		return
	}
	if msg.Method == "" {
		to(nil) // an answer to something; this server asks nothing
		return
	}
	if len(msg.ID) == 0 || bytes.Equal(msg.ID, []byte("null")) {
		s.notified(msg)
		to(nil)
		return
	}

	var params struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	json.Unmarshal(msg.Params, &params)
	if raw, ok := params.Meta[metaVersion]; ok && msg.Method != "initialize" {
		var v string
		if json.Unmarshal(raw, &v) != nil || !slices.Contains(Supported(), v) {
			to(envelope(msg.ID, nil, &rpcError{
				Code: codeBadVersion, Message: "Unsupported protocol version",
				Data: map[string]any{"supported": Supported(), "requested": v},
			}))
			return
		}
	}

	switch msg.Method {
	case "initialize":
		to(envelope(msg.ID, s.initialize(msg.Params), nil))
	case "ping":
		to(envelope(msg.ID, map[string]any{}, nil))
	case "server/discover":
		to(envelope(msg.ID, s.result(map[string]any{
			"supportedVersions": Supported(),
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"instructions":      instructions,
			// What this server is does not change while it runs.
			"ttlMs":      3600000,
			"cacheScope": "public",
		}), nil))
	case "tools/list":
		to(envelope(msg.ID, s.result(map[string]any{"tools": Tools(), "ttlMs": 3600000, "cacheScope": "public"}), nil))
	case "tools/call":
		s.call(ctx, msg, to)
	default:
		to(envelope(msg.ID, nil, &rpcError{Code: codeNoMethod, Message: "Method not found: " + msg.Method}))
	}
}

// initialize answers the opening of a client from before the stateless
// protocol, agreeing on the newest version both sides know.
func (s *Server) initialize(params json.RawMessage) map[string]any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	json.Unmarshal(params, &p)
	version := legacy[0]
	if slices.Contains(legacy, p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      s.serverInfo(),
		"instructions":    instructions,
	}
}

func (s *Server) notified(msg message) {
	if msg.Method != "notifications/cancelled" {
		return
	}
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(msg.Params, &p) != nil || len(p.RequestID) == 0 {
		return
	}
	s.mu.Lock()
	cancel := s.running[string(p.RequestID)]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// call runs a tool on its own goroutine, so that a long command does not hold
// up the calls behind it and can be cancelled.
func (s *Server) call(ctx context.Context, msg message, to answer) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil || p.Name == "" {
		to(envelope(msg.ID, nil, &rpcError{Code: codeInvalidParams, Message: "tools/call needs params with a tool name"}))
		return
	}
	if _, ok := tools.Find(p.Name); !ok {
		to(envelope(msg.ID, nil, &rpcError{Code: codeInvalidParams, Message: "Unknown tool: " + p.Name}))
		return
	}
	if bytes.Equal(bytes.TrimSpace(p.Arguments), []byte("null")) {
		p.Arguments = nil
	}
	key := string(msg.ID)
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	if _, busy := s.running[key]; busy {
		s.mu.Unlock()
		cancel()
		to(envelope(msg.ID, nil, &rpcError{Code: codeInvalidRequest, Message: "a request with this id is still running"}))
		return
	}
	s.running[key] = cancel
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, key)
			s.mu.Unlock()
			cancel()
		}()
		res, err := s.Session.Call(ctx, p.Name, p.Arguments)
		if ctx.Err() != nil {
			to(nil) // cancelled: the agent is not waiting for an answer
			return
		}
		if err != nil {
			to(envelope(msg.ID, nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}))
			return
		}
		to(envelope(msg.ID, s.result(map[string]any{
			"content": []map[string]any{{"type": "text", "text": res.Text}},
			"isError": res.IsError,
		}), nil))
	}()
}

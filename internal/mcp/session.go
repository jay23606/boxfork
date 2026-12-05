// Package mcp serves the sandbox tools to agents over the Model Context
// Protocol, and holds the session rules those agents work under.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"agentbox/internal/sandbox"
	"agentbox/internal/tools"
)

// Backend is what a session needs from a daemon.
type Backend interface {
	CallTool(ctx context.Context, name string, args json.RawMessage) (tools.Result, error)
	Kill(ctx context.Context, id string) error
	SetTimeout(ctx context.Context, id string, d time.Duration) (sandbox.Sandbox, error)
}

// Session is one agent's use of the tools, from when it connects until it
// leaves. It gives the agent a sandbox of its own without being asked, keeps
// the sandboxes the agent starts alive while they are in use, caps how many
// it may have, and removes them all at the end.
type Session struct {
	Backend Backend
	// Image and GPU describe the session's own sandbox.
	Image string
	GPU   int
	// Idle is how long a sandbox the session started lives without being
	// used. Zero means 30 minutes.
	Idle time.Duration
	// MaxSandboxes caps how many sandboxes the session has at once; zero
	// means no cap.
	MaxSandboxes int
	// Keep leaves the session's sandboxes running when it ends.
	Keep bool

	ownMu sync.Mutex // held while the session's own sandbox is being started
	mu    sync.Mutex
	own   string
	// started holds the sandboxes this session started and has not removed.
	// The value is whether the session looks after their lifetime: true
	// unless the agent chose a timeout itself.
	started map[string]bool
	// reserved is how many more sandboxes the calls under way may start.
	// They count towards the cap from the moment a call is let through.
	reserved int
	// long counts, by sandbox, the calls under way that can take long.
	long map[string]int
}

func (s *Session) idle() time.Duration {
	if s.Idle > 0 {
		return s.Idle
	}
	return 30 * time.Minute
}

// fields reads a call's arguments as an object; nil if they are not one.
func fields(args json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return nil
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m
}

func with(args json.RawMessage, key string, value any) json.RawMessage {
	m := fields(args)
	if m == nil {
		return args // not an object: the daemon says so
	}
	m[key], _ = json.Marshal(value)
	out, _ := json.Marshal(m)
	return out
}

// refused is the result for a call the daemon would not or could not take.
func refused(err error) tools.Result {
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) && coded.ErrorCode() != "" {
		return tools.Result{Text: "The agentbox daemon refused the call: " + err.Error(), IsError: true, Code: coded.ErrorCode()}
	}
	return tools.Result{Text: err.Error(), IsError: true, Code: "unreachable"}
}

// room sets space aside for want more sandboxes, or refuses a call that
// would take the session over its cap. The space is given back by track,
// when what the call started is counted for itself.
func (s *Session) room(want int) *tools.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	have := len(s.started) + s.reserved
	if s.MaxSandboxes > 0 && have+want > s.MaxSandboxes {
		starting := ""
		if s.reserved > 0 {
			starting = fmt.Sprintf(", counting %d being started now", s.reserved)
		}
		return &tools.Result{
			IsError: true, Code: "limit_reached",
			Text: fmt.Sprintf("This session may have at most %d sandboxes at once and has %d%s. Remove one with sandbox_kill first; sandbox_list shows them.", s.MaxSandboxes, have, starting),
		}
	}
	s.reserved += want
	return nil
}

// track records what a call started and removed, and gives back the space
// that was set aside for it.
func (s *Session) track(res tools.Result, looked bool, reserved int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved -= reserved
	if s.started == nil {
		s.started = map[string]bool{}
	}
	for _, id := range res.Created {
		s.started[id] = looked
	}
	for _, id := range res.Removed {
		delete(s.started, id)
		if s.own == id {
			s.own = ""
		}
	}
}

// ownSandbox returns the session's own sandbox, starting it if there is
// none. On failure it returns the result to hand to the agent.
func (s *Session) ownSandbox(ctx context.Context) (id string, isNew bool, failure *tools.Result) {
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	s.mu.Lock()
	id = s.own
	s.mu.Unlock()
	if id != "" {
		return id, false, nil
	}
	if full := s.room(1); full != nil {
		return "", false, full
	}
	args := map[string]any{"timeout_seconds": s.idle().Seconds()}
	if s.Image != "" {
		args["image"] = s.Image
	}
	if s.GPU != 0 {
		// A negative count is refused by the daemon, as the tool kit's is.
		args["gpu"] = s.GPU
	}
	raw, _ := json.Marshal(args)
	res, err := s.Backend.CallTool(ctx, "sandbox_create", raw)
	if err != nil {
		s.track(tools.Result{}, false, 1)
		r := refused(err)
		return "", false, &r
	}
	if res.IsError || len(res.Created) != 1 {
		s.track(res, true, 1)
		res.IsError = true
		res.Text = "A sandbox for this session could not be started. " + res.Text
		return "", false, &res
	}
	s.track(res, true, 1)
	s.mu.Lock()
	s.own = res.Created[0]
	s.mu.Unlock()
	return res.Created[0], true, nil
}

// Call carries out one tool call under the session's rules.
func (s *Session) Call(ctx context.Context, name string, args json.RawMessage) (tools.Result, error) {
	if _, ok := tools.Find(name); !ok {
		return tools.Result{}, fmt.Errorf("%w: %s", tools.ErrUnknownTool, name)
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if fields(args) == nil {
		// Said before anything is started on the strength of the call.
		return tools.Result{IsError: true, Code: tools.CodeInvalid, Text: "Invalid arguments: they must be a JSON object."}, nil
	}
	note := ""
	own := tools.NeedsSandbox(name, args)
	if own {
		id, isNew, failure := s.ownSandbox(ctx)
		if failure != nil {
			return *failure, nil
		}
		args = with(args, "sandbox_id", id)
		if isNew {
			note = fmt.Sprintf("Sandbox %s was started for this session and is used whenever sandbox_id is left out.", id)
		}
	}

	// A sandbox the agent starts without choosing a timeout is looked after
	// by the session: it lives while it is used.
	looked, want := false, 0
	if name == "sandbox_create" || name == "sandbox_fork" {
		f := fields(args)
		want = 1
		if name == "sandbox_fork" {
			// Read as the daemon reads it: any other spelling of count, or
			// a count that is not a whole number, is refused there.
			var n int
			if json.Unmarshal(f["count"], &n) == nil && n > 1 {
				want = n
			}
		}
		if full := s.room(want); full != nil {
			return *full, nil
		}
		if _, chosen := f["timeout_seconds"]; !chosen {
			args, looked = with(args, "timeout_seconds", s.idle().Seconds()), true
		}
	}
	call := func() (tools.Result, error) {
		defer s.hold(ctx, name, args)()
		return s.Backend.CallTool(ctx, name, args)
	}

	res, err := call()
	if err != nil {
		s.track(tools.Result{}, false, want)
		return refused(err), nil
	}
	if own && res.Code == tools.CodeSandboxNotFound {
		// The session's sandbox expired or was removed behind its back. The
		// call did nothing, so it is safe to make again in a new one.
		var gone struct {
			ID string `json:"sandbox_id"`
		}
		json.Unmarshal(args, &gone)
		s.track(tools.Result{Removed: []string{gone.ID}}, false, 0)
		id, _, failure := s.ownSandbox(ctx)
		if failure != nil {
			s.track(tools.Result{}, false, want)
			return *failure, nil
		}
		args = with(args, "sandbox_id", id)
		if res, err = call(); err != nil {
			s.track(tools.Result{}, false, want)
			return refused(err), nil
		}
		note = fmt.Sprintf("The session's sandbox %s no longer existed (it expired or was removed), so a new, empty one, %s, was started. Files from before are gone.", gone.ID, id)
	}
	s.track(res, looked, want)
	s.touch(ctx, used(args))
	if note != "" {
		res.Text = note + "\n\n" + res.Text
	}
	return res, nil
}

// used is the sandbox a call's arguments name.
func used(args json.RawMessage) string {
	var a struct {
		ID string `json:"sandbox_id"`
	}
	json.Unmarshal(args, &a)
	return a.ID
}

// longest is the longest any tool's call can take.
var longest = func() time.Duration {
	var most float64
	for _, t := range tools.List() {
		most = max(most, t.LongestSeconds)
	}
	return time.Duration(most * float64(time.Second))
}()

// hold keeps the sandbox a call is about to run in for as long as the call
// can take, until the returned function is called. A sandbox's expiry is
// otherwise only pushed back when a call returns, so a command longer than
// what was left would lose its sandbox half-way.
func (s *Session) hold(ctx context.Context, name string, args json.RawMessage) (done func()) {
	id := used(args)
	if t, ok := tools.Find(name); !ok || t.LongestSeconds <= 0 || id == "" {
		return func() {}
	}
	s.mu.Lock()
	if s.long == nil {
		s.long = map[string]int{}
	}
	s.long[id]++
	s.mu.Unlock()
	s.touch(ctx, id)
	return func() {
		s.mu.Lock()
		if s.long[id]--; s.long[id] <= 0 {
			delete(s.long, id)
		}
		s.mu.Unlock()
	}
}

// touch pushes back the expiry of a sandbox the session looks after: to the
// session's idle time from now, and for as long as a call that can take long
// is under way in it, by that much more.
func (s *Session) touch(ctx context.Context, id string) {
	s.mu.Lock()
	looked := s.started[id]
	d := s.idle()
	if s.long[id] > 0 {
		d += longest
	}
	s.mu.Unlock()
	if looked {
		// Best effort: a sandbox that is gone is found out on its next use.
		s.Backend.SetTimeout(ctx, id, d)
	}
}

// Sandboxes returns the sandboxes the session started and has not removed.
func (s *Session) Sandboxes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.started))
	for id := range s.started {
		ids = append(ids, id)
	}
	return ids
}

// Close removes the sandboxes the session started, unless it was told to
// keep them. It returns what could not be removed; those expire on their own.
func (s *Session) Close(ctx context.Context) []error {
	if s.Keep {
		return nil
	}
	ids := s.Sandboxes()
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Backend.Kill(ctx, id); err != nil && !notFound(err) {
				errs[i] = fmt.Errorf("removing %s: %w", id, err)
				return
			}
			s.track(tools.Result{Removed: []string{id}}, false, 0)
		}()
	}
	wg.Wait()
	var out []error
	for _, err := range errs {
		if err != nil {
			out = append(out, err)
		}
	}
	return out
}

// notFound reports whether a kill failed because the sandbox was already
// gone, which is the outcome that was wanted.
func notFound(err error) bool {
	var nf interface{ NotFound() bool }
	return errors.As(err, &nf) && nf.NotFound()
}

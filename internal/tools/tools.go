// Package tools is the one definition of what a model can do with sandboxes:
// a short list of tools, each a name, a description and a JSON Schema, and the
// code that carries a call out. The MCP server, the SDKs' tool kits and plain
// HTTP callers all use this list, so a model sees the same tools whichever way
// it is connected. Nothing here knows about any model or provider.
package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"boxfork/internal/gpu"
	"boxfork/internal/guest"
	"boxfork/internal/sandbox"
)

// Tool describes one tool to a model.
type Tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
	// ReadOnly is true when the tool changes nothing.
	ReadOnly bool `json:"read_only"`
	// Destructive is true when the tool can destroy work.
	Destructive bool `json:"destructive"`
	// SessionSandbox is true when sandbox_id may be left out in a session,
	// which then supplies its own sandbox.
	SessionSandbox bool `json:"session_sandbox"`
	// LongestSeconds is the longest a call can run before it answers, for
	// the tools where that is long. A session that removes sandboxes once
	// they go unused keeps the one a call is running in for this long more.
	LongestSeconds float64 `json:"longest_seconds,omitempty"`
}

// Result is the outcome of a tool call.
type Result struct {
	// Text is the outcome written for a model to read.
	Text string `json:"text"`
	// Data is the same outcome as structured values.
	Data any `json:"data,omitempty"`
	// IsError is true when the call did not do what was asked. Text then
	// says why, in terms the model can act on.
	IsError bool `json:"is_error"`
	// Code names the kind of failure for a program, in the API's own error
	// codes: "sandbox_not_found", "invalid_request", "gpu_unavailable",
	// "gpu_check_failed" and so on.
	// It is empty when the call worked.
	Code string `json:"code,omitempty"`
	// Created and Removed are the sandboxes this call started and ended, so
	// that whoever runs a session can clean up after it.
	Created []string `json:"created,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

// ScratchDir is the directory in a sandbox where output that was too long
// to show, and the logs of background commands, are kept.
var ScratchDir = "/tmp"

// ErrUnknownTool means no tool has that name.
var ErrUnknownTool = errors.New("unknown tool")

const (
	// modelChars is the most of one output stream handed to a model. Longer
	// output is cut in the middle and kept whole in a file in the sandbox.
	modelChars = 12000
	// captureBytes is the most of one output stream that is kept at all.
	captureBytes = 2 << 20
	// defaultExec and maxExec bound how long a command may hold a call open.
	defaultExec = 2 * time.Minute
	maxExec     = 30 * time.Minute
	// readBytes is the most of a file handed to a model unless it asks.
	readBytes    = 256 << 10
	maxReadBytes = 4 << 20
)

func obj(required []string, props map[string]any) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func prop(typ, desc string) map[string]any { return map[string]any{"type": typ, "description": desc} }

const sandboxIDDesc = "The sandbox to use, as returned by sandbox_create. In a session (the MCP server or an SDK tool session) it can be left out: the session's own sandbox is used, and started on first use."

var list = []Tool{
	{
		Name:  "sandbox_create",
		Title: "Create a sandbox",
		Description: "Start a new isolated Linux machine to run code in. It has its own filesystem and processes, and is removed when its timeout runs out. " +
			"Returns its sandbox_id. Use this when you need a specific image, a GPU, more memory, or a second sandbox; for ordinary work in a session, sandbox_exec starts one for you.",
		InputSchema: obj(nil, map[string]any{
			"image":           prop("string", "Container image to start from, for example \"python:3.12\". Left out, the host's default image is used."),
			"snapshot":        prop("string", "A snapshot_id from sandbox_snapshot to start from instead of an image: the new sandbox has that sandbox's files."),
			"gpu":             prop("integer", "How many whole GPUs to attach. Left out or 0, none. Fails if that many are not free."),
			"cpus":            prop("number", "CPU cores, for example 2."),
			"memory_mb":       prop("integer", "Memory in MiB."),
			"timeout_seconds": prop("number", "How long the sandbox lives before it is removed. Left out, the host's default."),
			"network":         prop("boolean", "Whether the sandbox can reach the internet. Default true."),
		}),
	},
	{
		Name:           "sandbox_exec",
		SessionSandbox: true,
		Destructive:    true,
		LongestSeconds: maxExec.Seconds(),
		Title:          "Run a command",
		Description: "Run a shell command in a sandbox and return its exit code, stdout and stderr. The command runs with sh -c, so pipes and && work. " +
			"Each call is a new shell: a cd or an export does not carry over, so use cwd, or put the steps in one command. " +
			"Very long output is cut in the middle and saved whole to a file in the sandbox, whose path is returned. " +
			"For anything that runs longer than a couple of minutes (a server, a training run), set background to true and read its log later.",
		InputSchema: obj([]string{"command"}, map[string]any{
			"sandbox_id":      prop("string", sandboxIDDesc),
			"command":         prop("string", "The shell command to run."),
			"cwd":             prop("string", "Directory to run it in. It must exist."),
			"timeout_seconds": prop("number", fmt.Sprintf("Kill the command after this long. Default %d, at most %d.", int(defaultExec.Seconds()), int(maxExec.Seconds()))),
			"background":      prop("boolean", "Start the command and return at once, with its process id and the path of the log file its output goes to."),
		}),
	},
	{
		Name:           "sandbox_read_file",
		SessionSandbox: true,
		Title:          "Read a file",
		Description:    "Read a file from a sandbox. Text is returned as it is; a file that is not text is returned base64-encoded. Only the first part of a large file is returned, with a note saying how much was left out.",
		ReadOnly:       true,
		InputSchema: obj([]string{"path"}, map[string]any{
			"sandbox_id": prop("string", sandboxIDDesc),
			"path":       prop("string", "Absolute path of the file."),
			"max_bytes":  prop("integer", fmt.Sprintf("The most to return. Default %d, at most %d.", readBytes, maxReadBytes)),
		}),
	},
	{
		Name:           "sandbox_write_file",
		SessionSandbox: true,
		Destructive:    true,
		Title:          "Write a file",
		Description:    "Create or replace a file in a sandbox with the given text. Directories on the way are created. Prefer this to echo or a heredoc in sandbox_exec: nothing needs escaping.",
		InputSchema: obj([]string{"path", "content"}, map[string]any{
			"sandbox_id": prop("string", sandboxIDDesc),
			"path":       prop("string", "Absolute path of the file."),
			"content":    prop("string", "The whole content of the file."),
			"executable": prop("boolean", "Make the file executable."),
		}),
	},
	{
		Name:           "sandbox_snapshot",
		SessionSandbox: true,
		Title:          "Snapshot a sandbox",
		Description: "Save a sandbox's files as they are now and return a snapshot_id. New sandboxes can be started from it with sandbox_create. " +
			"Running processes are not saved, only files. Use it before a risky step, or to keep a prepared environment.",
		InputSchema: obj(nil, map[string]any{
			"sandbox_id": prop("string", sandboxIDDesc),
		}),
	},
	{
		Name:           "sandbox_fork",
		SessionSandbox: true,
		Title:          "Fork a sandbox",
		Description: "Make copies of a sandbox, each a new sandbox with the same files, to try several approaches side by side from one prepared state. " +
			"The copies have the files but none of the running processes, and changes in one do not reach the others. Returns their sandbox_ids. " +
			"A copy of a GPU sandbox needs a free GPU of its own unless gpu is set to 0.",
		InputSchema: obj(nil, map[string]any{
			"sandbox_id":      prop("string", sandboxIDDesc),
			"count":           prop("integer", fmt.Sprintf("How many copies, 1 to %d. Default 1.", sandbox.MaxFork)),
			"gpu":             prop("integer", "GPUs for each copy. Left out, as many as the original has; 0 for copies without one."),
			"timeout_seconds": prop("number", "How long each copy lives. Left out, the host's default."),
		}),
	},
	{
		Name:           "sandbox_reset",
		SessionSandbox: true,
		Destructive:    true,
		Title:          "Reset a sandbox to a snapshot",
		Description: "Put a sandbox back to the files of a snapshot from sandbox_snapshot. It keeps its sandbox_id, so the same id can be used again from that state, for example to try a task again from the same start. " +
			"Everything written since is lost, and its running processes are stopped: a command still running in it at that moment fails.",
		InputSchema: obj([]string{"snapshot_id"}, map[string]any{
			"sandbox_id":  prop("string", sandboxIDDesc),
			"snapshot_id": prop("string", "The snapshot whose files the sandbox gets."),
		}),
	},
	{
		Name:        "sandbox_list",
		Title:       "List sandboxes",
		Description: "List the sandboxes that exist on this host, with their image, state, GPUs and when they expire.",
		ReadOnly:    true,
		InputSchema: obj(nil, map[string]any{}),
	},
	{
		Name:        "sandbox_kill",
		Title:       "Remove a sandbox",
		Description: "Stop a sandbox and delete everything in it. Its GPUs are freed. This cannot be undone; take a snapshot first if the files matter.",
		Destructive: true,
		InputSchema: obj([]string{"sandbox_id"}, map[string]any{
			"sandbox_id": prop("string", "The sandbox to remove."),
		}),
	},
	{
		Name:        "gpu_list",
		Title:       "List GPUs",
		Description: "List this host's GPUs: model, memory, and which are free or in use by which sandbox.",
		ReadOnly:    true,
		InputSchema: obj(nil, map[string]any{}),
	},
}

// List returns the tools, always in the same order.
func List() []Tool { return append([]Tool(nil), list...) }

// Find returns the tool with that name.
func Find(name string) (Tool, bool) {
	for _, t := range list {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// NeedsSandbox reports whether a call to the tool with these arguments needs
// a sandbox that the arguments do not name. A session answers that by
// supplying its own.
func NeedsSandbox(name string, args json.RawMessage) bool {
	if t, ok := Find(name); !ok || !t.SessionSandbox {
		return false
	}
	if len(bytes.TrimSpace(args)) == 0 {
		return true // no arguments at all name no sandbox
	}
	var a map[string]json.RawMessage
	if json.Unmarshal(args, &a) != nil {
		return false // not an object: the call is refused as it stands
	}
	raw, given := a["sandbox_id"]
	if !given || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true
	}
	// Something that is not a sandbox id is not replaced with one: the call
	// is refused for what it says.
	var id string
	return json.Unmarshal(raw, &id) == nil && id == ""
}

// Kit carries tool calls out on a host's sandboxes.
type Kit struct {
	Manager *sandbox.Manager
	GPUs    *gpu.Allocator
}

func fail(code, format string, a ...any) Result {
	return Result{Text: fmt.Sprintf(format, a...), IsError: true, Code: code}
}

// Codes a session acts on.
const (
	CodeSandboxNotFound = "sandbox_not_found"
	CodeInvalid         = "invalid_request"
)

const needID = "sandbox_id is required here. Start a sandbox with sandbox_create and pass its id."

// explain turns a failure into words a model can act on.
func explain(err error) Result {
	var (
		inv   *sandbox.InvalidError
		limit *sandbox.LimitError
		noGPU *gpu.ErrUnavailable
		fsErr *sandbox.FSError
		inUse *sandbox.InUseError
		unsup *sandbox.UnsupportedError
	)
	switch {
	case errors.Is(err, sandbox.ErrNotFound):
		return fail(CodeSandboxNotFound, "No sandbox has that id. It may have timed out or been removed. Use sandbox_list to see what exists, or sandbox_create to start one.")
	case errors.Is(err, sandbox.ErrSnapshotNotFound):
		return fail("snapshot_not_found", "No snapshot has that id. It may have been deleted.")
	case errors.Is(err, sandbox.ErrPaused):
		return fail("sandbox_paused", "The sandbox is paused and cannot run anything until it is resumed.")
	case errors.Is(err, sandbox.ErrReset):
		return fail("sandbox_reset", "The sandbox was reset to a snapshot while this ran, and it was stopped. Its files are now those of the snapshot; run it again if it is still wanted.")
	case errors.As(err, &inv):
		return fail(CodeInvalid, "Invalid request: %s", inv.Msg)
	case errors.As(err, &limit):
		return fail("limit_reached", "%s", limit.Msg)
	case errors.As(err, &noGPU):
		return fail("gpu_unavailable", "No GPU is available: %s. Use gpu_list to see what is in use.", noGPU.Reason)
	case errors.Is(err, sandbox.ErrGPUCheck):
		return fail("gpu_check_failed", "%s", err)
	case errors.As(err, &fsErr):
		return fail(fsErr.Code, "%s", fsErr.Message)
	case errors.As(err, &inUse):
		return fail("in_use", "%s", inUse.Msg)
	case errors.As(err, &unsup):
		return fail("unsupported", "%s", unsup.Msg)
	}
	return fail("failed", "The call failed: %v", err)
}

// decode reads a call's arguments strictly: a misspelt argument is an error
// the model gets to see, not something silently ignored.
func decode(args json.RawMessage, into any) *Result {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	// The decoder below takes "Count" for "count". The schema does not, and
	// neither does a session that reads the arguments before they get here
	// to hold the model to its limits, so the names are checked exactly.
	var given map[string]json.RawMessage
	if json.Unmarshal(args, &given) == nil {
		known := argNames(into)
		names := make([]string, 0, len(given))
		for name := range given {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if !known[name] {
				r := fail(CodeInvalid, "Invalid arguments: unknown field %q", name)
				return &r
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		r := fail(CodeInvalid, "Invalid arguments: %s", strings.TrimPrefix(err.Error(), "json: "))
		return &r
	}
	return nil
}

// argNames lists the argument names a struct of arguments takes.
func argNames(into any) map[string]bool {
	names := map[string]bool{}
	t := reflect.TypeOf(into)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return names
	}
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			names[name] = true
		}
	}
	return names
}

// seconds turns a JSON number into a duration. A positive value never comes
// out as less than a millisecond, the unit time limits are handed on in:
// rounded down to none it would mean "no limit". It never overflows.
func seconds(v float64) time.Duration {
	const most = 100 * 365 * 24 * time.Hour
	if v >= most.Seconds() {
		return most
	}
	d := time.Duration(v * float64(time.Second))
	if v > 0 && d < time.Millisecond {
		return time.Millisecond
	}
	return d
}

// Call carries out one tool call. An unknown tool is an error; everything
// else, including a call that fails, is a Result for the model to read.
func (k *Kit) Call(ctx context.Context, name string, args json.RawMessage) (Result, error) {
	switch name {
	case "sandbox_create":
		return k.create(ctx, args), nil
	case "sandbox_exec":
		return k.exec(ctx, args), nil
	case "sandbox_read_file":
		return k.readFile(ctx, args), nil
	case "sandbox_write_file":
		return k.writeFile(ctx, args), nil
	case "sandbox_snapshot":
		return k.snapshot(ctx, args), nil
	case "sandbox_fork":
		return k.fork(ctx, args), nil
	case "sandbox_reset":
		return k.reset(ctx, args), nil
	case "sandbox_list":
		return k.listSandboxes(args), nil
	case "sandbox_kill":
		return k.kill(ctx, args), nil
	case "gpu_list":
		return k.gpus(ctx, args), nil
	}
	return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, name)
}

func describe(sb sandbox.Sandbox) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  image %s  %s", sb.ID, sb.Image, sb.State)
	if n := len(sb.GPUs); n > 0 {
		fmt.Fprintf(&b, "  %d GPU (%s)", n, sb.GPUs[0].Name)
	}
	if sb.State == sandbox.StateSuspended {
		b.WriteString(" while idle (its files are kept; the next command brings it back, without the processes it had)")
	}
	if sb.ExpiresAt != nil {
		fmt.Fprintf(&b, "  expires %s", sb.ExpiresAt.Format(time.RFC3339))
	}
	return b.String()
}

func (k *Kit) create(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		Image          string   `json:"image"`
		Snapshot       string   `json:"snapshot"`
		GPU            int      `json:"gpu"`
		CPUs           float64  `json:"cpus"`
		MemoryMB       int      `json:"memory_mb"`
		TimeoutSeconds *float64 `json:"timeout_seconds"`
		Network        *bool    `json:"network"`
	}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if a.GPU < 0 {
		return fail(CodeInvalid, "Invalid arguments: gpu cannot be negative.")
	}
	req := sandbox.CreateRequest{Image: a.Image, Snapshot: a.Snapshot, CPUs: a.CPUs, MemoryMB: a.MemoryMB, Network: a.Network}
	if a.GPU > 0 {
		req.GPU = &gpu.Request{Count: a.GPU}
	}
	if a.TimeoutSeconds != nil {
		d := seconds(*a.TimeoutSeconds)
		req.Timeout = &d
	}
	sb, err := k.Manager.Create(ctx, req)
	if err != nil {
		return explain(err)
	}
	return Result{Text: "Created sandbox " + describe(sb), Data: sb, Created: []string{sb.ID}}
}

// middle cuts the middle out of long text, keeping its start and its end,
// where the cause and the outcome of a command usually are.
func middle(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	head, tail := s[:limit/2], s[len(s)-limit/2:]
	// Not in the middle of a character.
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	for len(tail) > 0 && !utf8.ValidString(tail) {
		tail = tail[1:]
	}
	omitted := utf8.RuneCountInString(s[len(head) : len(s)-len(tail)])
	return fmt.Sprintf("%s\n[... %d characters left out here ...]\n%s", head, omitted, tail), true
}

func token() string {
	var b [6]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (k *Kit) exec(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		SandboxID      string   `json:"sandbox_id"`
		Command        string   `json:"command"`
		Cwd            string   `json:"cwd"`
		TimeoutSeconds *float64 `json:"timeout_seconds"`
		Background     bool     `json:"background"`
	}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if a.SandboxID == "" {
		return fail(CodeInvalid, needID)
	}
	if strings.TrimSpace(a.Command) == "" {
		return fail(CodeInvalid, "Invalid arguments: command is empty.")
	}
	if a.Background {
		return k.background(ctx, a.SandboxID, a.Command, a.Cwd)
	}
	timeout := defaultExec
	if a.TimeoutSeconds != nil {
		timeout = seconds(*a.TimeoutSeconds)
		if timeout <= 0 || timeout > maxExec {
			return fail(CodeInvalid, "Invalid arguments: timeout_seconds must be more than 0 and at most %d. For longer work set background to true.", int(maxExec.Seconds()))
		}
	}
	res, err := k.Manager.Run(ctx, a.SandboxID, guest.RunSpec{Cmd: a.Command, Cwd: a.Cwd, TimeoutMS: timeout.Milliseconds()}, nil, captureBytes)
	if err != nil {
		return explain(err)
	}
	if res.Error != "" {
		return fail("failed", "The command could not be started: %s", res.Error)
	}
	stdout, cutOut := middle(res.Stdout, modelChars)
	stderr, cutErr := middle(res.Stderr, modelChars)
	data := map[string]any{"sandbox_id": a.SandboxID, "exit_code": res.ExitCode, "stdout": stdout, "stderr": stderr}
	var b strings.Builder
	switch {
	case res.TimedOut:
		fmt.Fprintf(&b, "The command was killed after %s without finishing. For long work, run it again with background set to true.\n", timeout)
		data["timed_out"] = true
	case res.Signal != "":
		fmt.Fprintf(&b, "The command was ended by signal %s.\n", res.Signal)
		data["signal"] = res.Signal
	default:
		fmt.Fprintf(&b, "exit code: %d\n", res.ExitCode)
	}
	if stdout != "" {
		fmt.Fprintf(&b, "stdout:\n%s\n", strings.TrimRight(stdout, "\n"))
	}
	if stderr != "" {
		fmt.Fprintf(&b, "stderr:\n%s\n", strings.TrimRight(stderr, "\n"))
	}
	if stdout == "" && stderr == "" {
		b.WriteString("(no output)\n")
	}
	if cutOut || cutErr || res.Truncated {
		// The model got part of it; the rest must not be lost.
		path := ScratchDir + "/boxfork-output-" + token() + ".txt"
		full := "==== stdout ====\n" + res.Stdout + "\n==== stderr ====\n" + res.Stderr
		if _, err := k.Manager.WriteFile(ctx, a.SandboxID, path, 0o644, strings.NewReader(full)); err == nil {
			fmt.Fprintf(&b, "The output was too long to show whole. All of it that was kept is in %s in the sandbox; read parts of it with sandbox_exec, for example with grep, head or tail.\n", path)
			data["output_file"] = path
		} else {
			b.WriteString("The output was too long to show whole, and the rest could not be saved.\n")
		}
		if res.Truncated {
			fmt.Fprintf(&b, "Output beyond %d MiB per stream was not kept at all.\n", captureBytes>>20)
		}
	}
	out := Result{Text: strings.TrimRight(b.String(), "\n"), Data: data, IsError: res.TimedOut}
	if res.TimedOut {
		out.Code = "timed_out"
	}
	return out
}

// background starts a command that outlives the call. Its output goes to a
// log file in the sandbox.
func (k *Kit) background(ctx context.Context, id, command, cwd string) Result {
	log := ScratchDir + "/boxfork-bg-" + token() + ".log"
	// $0 is the log and $1 the command, so neither needs quoting here.
	script := `nohup sh -c "$1" > "$0" 2>&1 < /dev/null & echo $!`
	res, err := k.Manager.Run(ctx, id, guest.RunSpec{Argv: []string{"sh", "-c", script, log, command}, Cwd: cwd, TimeoutMS: 30000}, nil, 4096)
	if err != nil {
		return explain(err)
	}
	if res.Error != "" || res.ExitCode != 0 {
		return fail("failed", "The command could not be started in the background: %s", strings.TrimSpace(res.Error+" "+res.Stderr))
	}
	pid := strings.TrimSpace(res.Stdout)
	return Result{
		Text: fmt.Sprintf("Started in the background with process id %s. Its output goes to %s in the sandbox: read it with sandbox_exec, for example \"tail -n 50 %s\". Check whether it still runs with \"kill -0 %s\".", pid, log, log, pid),
		Data: map[string]any{"sandbox_id": id, "pid": pid, "log_file": log},
	}
}

func (k *Kit) readFile(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		SandboxID string `json:"sandbox_id"`
		Path      string `json:"path"`
		MaxBytes  int    `json:"max_bytes"`
	}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if a.SandboxID == "" {
		return fail(CodeInvalid, needID)
	}
	limit := readBytes
	if a.MaxBytes != 0 {
		if a.MaxBytes < 0 || a.MaxBytes > maxReadBytes {
			return fail(CodeInvalid, "Invalid arguments: max_bytes must be between 1 and %d.", maxReadBytes)
		}
		limit = a.MaxBytes
	}
	body, size, err := k.Manager.ReadFile(ctx, a.SandboxID, a.Path)
	if err != nil {
		return explain(err)
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, int64(limit)))
	if err != nil {
		return fail("failed", "The file could not be read: %v", err)
	}
	data := map[string]any{"sandbox_id": a.SandboxID, "path": a.Path, "size": size}
	cut := int64(len(raw)) < size
	binary := !utf8.Valid(raw)
	if binary && cut {
		// A limit that falls inside a character does not make a file binary.
		whole := raw
		for i := 0; i < utf8.UTFMax-1 && len(whole) > 0 && !utf8.Valid(whole); i++ {
			whole = whole[:len(whole)-1]
		}
		if utf8.Valid(whole) {
			raw, binary = whole, false
		}
	}
	note := ""
	if cut {
		note = fmt.Sprintf("\n[only the first %d of %d bytes are shown; read the rest with sandbox_exec, for example with tail -c or sed]", len(raw), size)
		data["truncated"] = true
	}
	if binary {
		data["encoding"] = "base64"
		data["content"] = base64.StdEncoding.EncodeToString(raw)
		return Result{Text: fmt.Sprintf("%s is not text. Its content, base64-encoded:\n%s%s", a.Path, data["content"], note), Data: data}
	}
	data["content"] = string(raw)
	return Result{Text: string(raw) + note, Data: data}
}

func (k *Kit) writeFile(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		SandboxID  string  `json:"sandbox_id"`
		Path       string  `json:"path"`
		Content    *string `json:"content"`
		Executable bool    `json:"executable"`
	}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if a.SandboxID == "" {
		return fail(CodeInvalid, needID)
	}
	if a.Content == nil {
		return fail(CodeInvalid, "Invalid arguments: content is required. Pass an empty string for an empty file.")
	}
	mode := uint32(0o644)
	if a.Executable {
		mode = 0o755
	}
	n, err := k.Manager.WriteFile(ctx, a.SandboxID, a.Path, mode, strings.NewReader(*a.Content))
	if err != nil {
		return explain(err)
	}
	return Result{Text: fmt.Sprintf("Wrote %d bytes to %s", n, a.Path), Data: map[string]any{"sandbox_id": a.SandboxID, "path": a.Path, "size": n}}
}

func (k *Kit) snapshot(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		SandboxID string `json:"sandbox_id"`
	}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if a.SandboxID == "" {
		return fail(CodeInvalid, needID)
	}
	snap, err := k.Manager.Snapshot(ctx, a.SandboxID, nil)
	if err != nil {
		return explain(err)
	}
	return Result{
		Text: fmt.Sprintf("Saved the files of %s as snapshot %s. Start a sandbox from it with sandbox_create and snapshot set to that id. Running processes were not saved.", a.SandboxID, snap.ID),
		Data: map[string]any{"snapshot_id": snap.ID, "sandbox_id": a.SandboxID},
	}
}

func (k *Kit) fork(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		SandboxID      string   `json:"sandbox_id"`
		Count          int      `json:"count"`
		GPU            *int     `json:"gpu"`
		TimeoutSeconds *float64 `json:"timeout_seconds"`
	}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if a.SandboxID == "" {
		return fail(CodeInvalid, needID)
	}
	req := sandbox.ForkRequest{Count: a.Count}
	if a.GPU != nil {
		if *a.GPU < 0 {
			return fail(CodeInvalid, "Invalid arguments: gpu cannot be negative.")
		}
		req.GPU = &gpu.Request{Count: *a.GPU}
	}
	if a.TimeoutSeconds != nil {
		d := seconds(*a.TimeoutSeconds)
		req.Timeout = &d
	}
	f, err := k.Manager.Fork(ctx, a.SandboxID, req)
	if err != nil {
		return explain(err)
	}
	ids := make([]string, len(f.Sandboxes))
	var b strings.Builder
	fmt.Fprintf(&b, "Made %d copies of %s, each with its files and none of its processes:\n", len(ids), a.SandboxID)
	for i, sb := range f.Sandboxes {
		ids[i] = sb.ID
		b.WriteString(describe(sb) + "\n")
	}
	return Result{Text: strings.TrimRight(b.String(), "\n"), Data: map[string]any{"sandbox_ids": ids, "sandboxes": f.Sandboxes}, Created: ids}
}

func (k *Kit) reset(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		SandboxID  string `json:"sandbox_id"`
		SnapshotID string `json:"snapshot_id"`
	}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if a.SandboxID == "" {
		return fail(CodeInvalid, needID)
	}
	if a.SnapshotID == "" {
		return fail(CodeInvalid, "Invalid arguments: snapshot_id is required. sandbox_snapshot makes one.")
	}
	if _, err := k.Manager.Reset(ctx, a.SandboxID, sandbox.ResetRequest{Snapshot: a.SnapshotID}); err != nil {
		return explain(err)
	}
	return Result{
		Text: fmt.Sprintf("Reset %s to snapshot %s: it has that snapshot's files, under the same id. Its processes were stopped, and nothing written since the snapshot is left.", a.SandboxID, a.SnapshotID),
		Data: map[string]any{"sandbox_id": a.SandboxID, "snapshot_id": a.SnapshotID},
	}
}

func (k *Kit) listSandboxes(args json.RawMessage) Result {
	var a struct{}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	all := k.Manager.List()
	if len(all) == 0 {
		return Result{Text: "There are no sandboxes.", Data: map[string]any{"sandboxes": all}}
	}
	lines := make([]string, len(all))
	for i, sb := range all {
		lines[i] = describe(sb)
	}
	return Result{Text: strings.Join(lines, "\n"), Data: map[string]any{"sandboxes": all}}
}

func (k *Kit) kill(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		SandboxID string `json:"sandbox_id"`
	}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if a.SandboxID == "" {
		return fail(CodeInvalid, "Invalid arguments: sandbox_id is required.")
	}
	// A caller that hangs up must not stop a kill half-way.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := k.Manager.Kill(ctx, a.SandboxID); err != nil {
		return explain(err)
	}
	return Result{Text: "Removed sandbox " + a.SandboxID, Data: map[string]any{"sandbox_id": a.SandboxID}, Removed: []string{a.SandboxID}}
}

func (k *Kit) gpus(ctx context.Context, args json.RawMessage) Result {
	var a struct{}
	if bad := decode(args, &a); bad != nil {
		return *bad
	}
	if k.GPUs == nil {
		return Result{Text: "This host has no GPUs.", Data: map[string]any{"gpus": []gpu.Status{}}}
	}
	status := k.GPUs.Status(ctx)
	lines := make([]string, len(status))
	for i, g := range status {
		state := "free"
		switch {
		case g.Missing && g.SandboxID != "":
			state = "held by " + g.SandboxID + ", but it has stopped answering"
		case g.Missing:
			state = "not answering; it cannot be used"
		case g.SandboxID != "":
			state = "in use by " + g.SandboxID
		case g.Busy:
			state = "in use by another program"
		case g.Suspect:
			state = "free, but the last sandbox given it could not use it; it is handed out only when no other GPU will do"
		}
		lines[i] = fmt.Sprintf("GPU %d  %s  %d MiB  %s", g.Index, g.Name, g.MemoryMB, state)
	}
	return Result{Text: strings.Join(lines, "\n"), Data: map[string]any{"gpus": status}}
}

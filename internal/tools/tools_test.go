package tools_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"boxfork/internal/apitest"
	"boxfork/internal/gpu"
	"boxfork/internal/sandbox"
	"boxfork/internal/tools"
)

type kit struct {
	t *testing.T
	*tools.Kit
	dir string
	d   *apitest.Daemon
}

func newKit(t *testing.T, gpus int) *kit {
	t.Helper()
	dir := t.TempDir()
	d, err := apitest.New(dir, gpus)
	if err != nil {
		t.Fatal(err)
	}
	return &kit{t: t, Kit: &tools.Kit{Manager: d.Manager, GPUs: d.GPUs}, dir: dir, d: d}
}

// call runs a tool that is expected to exist.
func (k *kit) call(name string, args any) tools.Result {
	k.t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		k.t.Fatal(err)
	}
	res, err := k.Call(context.Background(), name, raw)
	if err != nil {
		k.t.Fatalf("%s: %v", name, err)
	}
	return res
}

// ok runs a tool that is expected to work.
func (k *kit) ok(name string, args any) tools.Result {
	k.t.Helper()
	res := k.call(name, args)
	if res.IsError {
		k.t.Fatalf("%s failed: %s", name, res.Text)
	}
	return res
}

func (k *kit) create() string {
	k.t.Helper()
	res := k.ok("sandbox_create", map[string]any{})
	if len(res.Created) != 1 {
		k.t.Fatalf("create reported %v", res.Created)
	}
	return res.Created[0]
}

type obj = map[string]any

func data(t *testing.T, res tools.Result) obj {
	t.Helper()
	raw, err := json.Marshal(res.Data)
	if err != nil {
		t.Fatal(err)
	}
	var m obj
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("data is not an object: %s", raw)
	}
	return m
}

func TestTheListIsWellFormedAndStable(t *testing.T) {
	name := regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`) // the strictest of the model APIs
	first, _ := json.Marshal(tools.List())
	second, _ := json.Marshal(tools.List())
	if string(first) != string(second) {
		t.Fatal("the list changes between calls")
	}
	seen := map[string]bool{}
	for _, tool := range tools.List() {
		if !name.MatchString(tool.Name) || seen[tool.Name] {
			t.Errorf("bad or repeated name %q", tool.Name)
		}
		seen[tool.Name] = true
		if tool.Description == "" || tool.Title == "" {
			t.Errorf("%s has no description or title", tool.Name)
		}
		if tool.InputSchema["type"] != "object" {
			t.Errorf("%s: the schema's type is %v", tool.Name, tool.InputSchema["type"])
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		if props == nil {
			t.Errorf("%s: no properties object", tool.Name)
		}
		for _, r := range asStrings(tool.InputSchema["required"]) {
			if props[r] == nil {
				t.Errorf("%s requires %q, which it does not describe", tool.Name, r)
			}
		}
		_, takesID := props["sandbox_id"]
		if tool.SessionSandbox && (!takesID || contains(asStrings(tool.InputSchema["required"]), "sandbox_id")) {
			t.Errorf("%s says a session can supply its sandbox, but its schema disagrees", tool.Name)
		}
		if tool.ReadOnly && tool.Destructive {
			t.Errorf("%s is both read-only and destructive", tool.Name)
		}
	}
	if len(seen) != 10 {
		t.Fatalf("%d tools, want 10", len(seen))
	}
}

func asStrings(v any) []string {
	out, _ := v.([]string)
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestEveryToolIsDispatched(t *testing.T) {
	k := newKit(t, 0)
	for _, tool := range tools.List() {
		if _, err := k.Call(context.Background(), tool.Name, json.RawMessage(`{"no_such_argument":1}`)); err != nil {
			t.Errorf("%s is listed but cannot be called: %v", tool.Name, err)
		}
	}
	if _, err := k.Call(context.Background(), "sandbox_teleport", nil); !errors.Is(err, tools.ErrUnknownTool) {
		t.Fatalf("an unknown tool gave %v", err)
	}
}

func TestAWholeTask(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	file := filepath.Join(k.dir, "work", "hello.py")

	w := k.ok("sandbox_write_file", obj{"sandbox_id": id, "path": file, "content": "print('héllo')\n"})
	if !strings.Contains(w.Text, "Wrote 16 bytes") {
		t.Fatalf("write said %q", w.Text)
	}
	r := k.ok("sandbox_read_file", obj{"sandbox_id": id, "path": file})
	if r.Text != "print('héllo')\n" || data(t, r)["content"] != "print('héllo')\n" {
		t.Fatalf("read back %q", r.Text)
	}
	x := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": "cat hello.py | wc -l && echo oops >&2 && exit 3", "cwd": filepath.Dir(file)})
	d := data(t, x)
	if d["exit_code"] != float64(3) || strings.TrimSpace(d["stdout"].(string)) != "1" || d["stderr"] != "oops\n" {
		t.Fatalf("exec gave %v", d)
	}
	// A command that fails is an answer, not a failed call: the model reads
	// the exit code and carries on.
	if x.IsError || !strings.Contains(x.Text, "exit code: 3") || !strings.Contains(x.Text, "stderr:\noops") {
		t.Fatalf("exec said (error=%v) %q", x.IsError, x.Text)
	}

	snap := k.ok("sandbox_snapshot", obj{"sandbox_id": id})
	snapID, _ := data(t, snap)["snapshot_id"].(string)
	if !strings.HasPrefix(snapID, "snap_") {
		t.Fatalf("snapshot id %q", snapID)
	}
	from := k.ok("sandbox_create", obj{"snapshot": snapID})
	fork := k.ok("sandbox_fork", obj{"sandbox_id": id, "count": 2})
	if len(fork.Created) != 2 {
		t.Fatalf("fork created %v", fork.Created)
	}
	list := k.ok("sandbox_list", obj{})
	for _, want := range append([]string{id, from.Created[0]}, fork.Created...) {
		if !strings.Contains(list.Text, want) {
			t.Fatalf("the list lacks %s:\n%s", want, list.Text)
		}
	}
	gone := k.ok("sandbox_kill", obj{"sandbox_id": id})
	if len(gone.Removed) != 1 || gone.Removed[0] != id {
		t.Fatalf("kill reported %v", gone.Removed)
	}
	after := k.call("sandbox_exec", obj{"sandbox_id": id, "command": "true"})
	if !after.IsError || after.Code != tools.CodeSandboxNotFound {
		t.Fatalf("a removed sandbox answered %+v", after)
	}
}

func TestMistakesAreExplainedToTheModel(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	cases := []struct {
		tool string
		args obj
		code string
		say  string
	}{
		{"sandbox_exec", obj{"sandbox_id": id, "comand": "ls"}, tools.CodeInvalid, `unknown field "comand"`},
		{"sandbox_exec", obj{"sandbox_id": id, "command": "  "}, tools.CodeInvalid, "command is empty"},
		{"sandbox_exec", obj{"command": "ls"}, tools.CodeInvalid, "sandbox_id is required"},
		{"sandbox_exec", obj{"sandbox_id": id, "command": "ls", "timeout_seconds": 999999}, tools.CodeInvalid, "background"},
		{"sandbox_exec", obj{"sandbox_id": id, "command": "ls", "timeout_seconds": 0}, tools.CodeInvalid, "timeout_seconds"},
		{"sandbox_exec", obj{"sandbox_id": "sbx_nope", "command": "ls"}, tools.CodeSandboxNotFound, "sandbox_list"},
		{"sandbox_exec", obj{"sandbox_id": id, "command": "ls", "cwd": filepath.Join(k.dir, "missing")}, "failed", "could not be started"},
		{"sandbox_write_file", obj{"sandbox_id": id, "path": filepath.Join(k.dir, "f")}, tools.CodeInvalid, "content is required"},
		{"sandbox_read_file", obj{"sandbox_id": id, "path": filepath.Join(k.dir, "missing")}, "not_found", ""},
		{"sandbox_read_file", obj{"sandbox_id": id, "path": "relative"}, "", ""},
		{"sandbox_read_file", obj{"sandbox_id": id, "path": k.dir, "max_bytes": -1}, tools.CodeInvalid, "max_bytes"},
		{"sandbox_create", obj{"gpu": -1}, tools.CodeInvalid, "negative"},
		{"sandbox_create", obj{"gpu": 1}, "gpu_unavailable", "No GPU"},
		{"sandbox_create", obj{"snapshot": "snap_nope"}, "snapshot_not_found", ""},
		{"sandbox_create", obj{"image": "ubuntu:24.04", "snapshot": "snap_x"}, tools.CodeInvalid, ""},
		{"sandbox_fork", obj{"sandbox_id": id, "count": 1000}, tools.CodeInvalid, ""},
		{"sandbox_kill", obj{}, tools.CodeInvalid, "sandbox_id is required"},
		{"sandbox_list", obj{"all": true}, tools.CodeInvalid, "unknown field"},
	}
	for _, c := range cases {
		res := k.call(c.tool, c.args)
		if !res.IsError || res.Text == "" || (c.code != "" && res.Code != c.code) || !strings.Contains(res.Text, c.say) {
			t.Errorf("%s %v\n  gave error=%v code=%q text=%q\n  want code=%q text containing %q", c.tool, c.args, res.IsError, res.Code, res.Text, c.code, c.say)
		}
	}
	// An empty file is not a missing argument.
	if res := k.call("sandbox_write_file", obj{"sandbox_id": id, "path": filepath.Join(k.dir, "empty"), "content": ""}); res.IsError {
		t.Fatalf("an empty file was refused: %s", res.Text)
	}
}

func TestGPUCheckFailureHasItsOwnCode(t *testing.T) {
	k := newKit(t, 1)
	k.d.Engine.GPUsSeen = func(string) string { return "ERR Failed to initialize NVML" }
	res := k.call("sandbox_create", obj{"gpu": 1})
	if !res.IsError || res.Code != "gpu_check_failed" || !strings.Contains(res.Text, "GPU check failed") {
		t.Fatalf("a failed GPU check: %+v", res)
	}
}

func TestLongOutputIsCutInTheMiddleAndKeptWhole(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	// 60,000 characters with a distinct start, middle and end.
	res := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": `echo START; i=0; while [ $i -lt 1000 ]; do echo "line $i padding padding padding padding padding padding"; i=$((i+1)); done; echo END`})
	d := data(t, res)
	shown := d["stdout"].(string)
	if len(shown) > 13000 {
		t.Fatalf("%d characters were handed to the model", len(shown))
	}
	if !strings.HasPrefix(shown, "START\n") || !strings.HasSuffix(shown, "END\n") || !strings.Contains(shown, "characters left out here") {
		t.Fatalf("the cut lost the start or the end: %q ... %q", shown[:40], shown[len(shown)-40:])
	}
	if strings.Contains(shown, "line 500 ") {
		t.Fatal("the middle was not cut")
	}
	path, _ := d["output_file"].(string)
	if path == "" || !strings.Contains(res.Text, path) {
		t.Fatalf("the model was not told where the rest is: %q", res.Text[len(res.Text)-300:])
	}
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(whole), "line 500 ") || !strings.Contains(string(whole), "START") || !strings.Contains(string(whole), "END") {
		t.Fatal("the saved output is not whole")
	}

	// Short output is neither cut nor saved.
	short := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": "echo hi"})
	if _, saved := data(t, short)["output_file"]; saved || short.Text != "exit code: 0\nstdout:\nhi" {
		t.Fatalf("short output: %q", short.Text)
	}
	// Silence is said, not left as a blank the model has to interpret.
	if quiet := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": "true"}); !strings.Contains(quiet.Text, "(no output)") {
		t.Fatalf("no output: %q", quiet.Text)
	}
}

func TestTheCutNeverSplitsACharacter(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	// Three-byte characters between one byte in front and two behind: a cut
	// by bytes alone lands inside a character at both ends of what is left
	// out, two bytes into one at the front and one byte into one at the back.
	res := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": `printf x; i=0; while [ $i -lt 9000 ]; do printf '€'; i=$((i+1)); done; printf yy`})
	shown := data(t, res)["stdout"].(string)
	if strings.ContainsRune(shown, '\uFFFD') || !strings.Contains(shown, "left out here") {
		t.Fatalf("the cut broke a character or did not happen")
	}
	// Nothing but whole characters on either side of the note.
	head, rest, _ := strings.Cut(shown, "\n[... ")
	_, tail, _ := strings.Cut(rest, " ...]\n")
	if strings.Trim(head, "€") != "x" || strings.Trim(tail, "€") != "yy" || len(head) < 5000 || len(tail) < 5000 {
		t.Fatalf("around the cut: %d bytes ending %q, then %d bytes starting %q", len(head), head[len(head)-6:], len(tail), tail[:6])
	}
	if raw, _ := json.Marshal(shown); strings.Contains(string(raw), `\ufffd`) {
		t.Fatal("the cut output is not valid text")
	}
}

func TestTheCutReportsOmittedCharacterCount(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	const totalRunes = 9000
	res := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": `i=0; while [ $i -lt 9000 ]; do printf '€'; i=$((i+1)); done`})
	shown := data(t, res)["stdout"].(string)
	head, rest, ok := strings.Cut(shown, "\n[... ")
	if !ok {
		t.Fatalf("missing omitted marker in %q", shown)
	}
	marker, tail, ok := strings.Cut(rest, " characters left out here ...]\n")
	if !ok {
		t.Fatalf("unexpected marker format in %q", shown)
	}
	wantOmitted := totalRunes - utf8.RuneCountInString(head) - utf8.RuneCountInString(tail)
	if marker != fmt.Sprintf("%d", wantOmitted) {
		t.Fatalf("omitted count = %s, want %d (bytes would be %d)", marker, wantOmitted, wantOmitted*3)
	}
}

func TestACommandThatRunsTooLongIsStoppedAndSaidSo(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	start := time.Now()
	res := k.call("sandbox_exec", obj{"sandbox_id": id, "command": "echo before; sleep 30", "timeout_seconds": 0.5})
	if time.Since(start) > 10*time.Second {
		t.Fatalf("the call took %v", time.Since(start))
	}
	if !res.IsError || res.Code != "timed_out" || !strings.Contains(res.Text, "background") || !strings.Contains(res.Text, "before") {
		t.Fatalf("a timed-out command answered %+v", res)
	}
}

// A limit too small to hand on as milliseconds is the shortest limit there
// is, not no limit at all.
func TestATimeLimitUnderAMillisecondIsStillALimit(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	start := time.Now()
	res := k.call("sandbox_exec", obj{"sandbox_id": id, "command": "sleep 20; echo survived", "timeout_seconds": 0.0005})
	if !res.IsError || res.Code != "timed_out" || strings.Contains(res.Text, "survived") || time.Since(start) > 10*time.Second {
		t.Fatalf("after %v, a command with a limit of half a millisecond answered %+v", time.Since(start), res)
	}
}

// Argument names are the schema's, letter for letter. A session reads
// "count" to hold a model to its cap; the daemon must not read "Count" as
// the same thing behind its back.
func TestArgumentNamesAreExact(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	for name, args := range map[string]obj{
		"sandbox_fork":   {"sandbox_id": id, "Count": 3},
		"sandbox_create": {"Image": "python:3.12"},
		"sandbox_exec":   {"sandbox_id": id, "command": "true", "Timeout_Seconds": 5},
		"sandbox_kill":   {"Sandbox_ID": id},
	} {
		res := k.call(name, args)
		if !res.IsError || res.Code != "invalid_request" || !strings.Contains(res.Text, "unknown field") {
			t.Errorf("%s with %v answered %+v", name, args, res)
		}
	}
	if n := len(k.d.Manager.List()); n != 1 {
		t.Fatalf("%d sandboxes after calls that were all refused", n)
	}
}

func TestBackgroundCommands(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	start := time.Now()
	res := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": `echo "it's \"started\" $((1+1))"; sleep 30; echo never`, "background": true})
	if time.Since(start) > 5*time.Second {
		t.Fatalf("a background command held the call for %v", time.Since(start))
	}
	d := data(t, res)
	log, pid := d["log_file"].(string), d["pid"].(string)
	if log == "" || pid == "" || !strings.Contains(res.Text, log) {
		t.Fatalf("background start said %q", res.Text)
	}
	t.Cleanup(func() { k.call("sandbox_exec", obj{"sandbox_id": id, "command": "kill " + pid}) })

	// The command is running, and its output so far is in the log, with the
	// quotes in the command intact.
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, _ := os.ReadFile(log)
		if string(out) == "it's \"started\" 2\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the log holds %q", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if alive := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": "kill -0 " + pid + " && echo alive"}); !strings.Contains(alive.Text, "alive") {
		t.Fatalf("the background command is not running: %s", alive.Text)
	}
}

func TestReadingFilesThatAreNotSmallText(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()

	binary := filepath.Join(k.dir, "blob")
	if err := os.WriteFile(binary, []byte{0xff, 0xfe, 0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}
	res := k.ok("sandbox_read_file", obj{"sandbox_id": id, "path": binary})
	d := data(t, res)
	if d["encoding"] != "base64" || d["content"] != base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe, 0x00, 0x01}) || !strings.Contains(res.Text, "not text") {
		t.Fatalf("a binary file came back as %v", d)
	}

	// A large text file: the first part, and a note saying so. The limit
	// falls inside a three-byte character, which must not make it "binary".
	big := filepath.Join(k.dir, "big.txt")
	if err := os.WriteFile(big, []byte(strings.Repeat("€", 1000)), 0o644); err != nil {
		t.Fatal(err)
	}
	res = k.ok("sandbox_read_file", obj{"sandbox_id": id, "path": big, "max_bytes": 100})
	d = data(t, res)
	if d["encoding"] != nil || d["content"] != strings.Repeat("€", 33) || d["truncated"] != true || d["size"] != float64(3000) {
		t.Fatalf("a cut text file came back as %v", d)
	}
	if !strings.Contains(res.Text, "only the first 99 of 3000 bytes") {
		t.Fatalf("the note says %q", res.Text[len(res.Text)-120:])
	}

	// A file that fits is returned whole with no note.
	res = k.ok("sandbox_read_file", obj{"sandbox_id": id, "path": big})
	if res.Text != strings.Repeat("€", 1000) {
		t.Fatal("a file that fits was changed")
	}
}

func TestWriteFileModes(t *testing.T) {
	k := newKit(t, 0)
	id := k.create()
	for name, want := range map[string]os.FileMode{"plain": 0o644, "tool": 0o755} {
		path := filepath.Join(k.dir, name)
		k.ok("sandbox_write_file", obj{"sandbox_id": id, "path": path, "content": "#!/bin/sh\necho ran\n", "executable": name == "tool"})
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s has mode %v (%v), want %v", name, st.Mode().Perm(), err, want)
		}
	}
	if res := k.ok("sandbox_exec", obj{"sandbox_id": id, "command": filepath.Join(k.dir, "tool")}); !strings.Contains(res.Text, "ran") {
		t.Fatalf("the executable did not run: %s", res.Text)
	}
}

// A sandbox that was suspended while it sat idle, as a model sees it.
func TestSuspendedSandboxes(t *testing.T) {
	ctx := context.Background()
	k := newKit(t, 1)
	after := time.Minute
	sb, err := k.d.Manager.Create(ctx, sandbox.CreateRequest{GPU: &gpu.Request{Count: 1}, SuspendAfter: &after})
	if err != nil {
		t.Fatal(err)
	}
	idle := func() {
		t.Helper()
		k.d.Advance(time.Minute)
		if got := k.d.Manager.Reclaim(ctx); len(got) != 1 {
			t.Fatalf("suspended %v", got)
		}
	}
	idle()
	list := k.ok("sandbox_list", obj{})
	if !strings.Contains(list.Text, sb.ID) || !strings.Contains(list.Text, "suspended while idle (its files are kept; the next command brings it back") || strings.Contains(list.Text, "GPU (") {
		t.Fatalf("a suspended sandbox in the list:\n%s", list.Text)
	}
	if res := k.ok("gpu_list", obj{}); !strings.Contains(res.Text, "free") {
		t.Fatalf("gpu_list with its only user suspended:\n%s", res.Text)
	}
	// A command needs nothing special.
	if res := k.ok("sandbox_exec", obj{"sandbox_id": sb.ID, "command": "echo back"}); !strings.Contains(res.Text, "back") {
		t.Fatalf("a command on a suspended sandbox:\n%s", res.Text)
	}
	if list := k.ok("sandbox_list", obj{}); strings.Contains(list.Text, "suspended") || !strings.Contains(list.Text, "1 GPU") {
		t.Fatalf("back:\n%s", list.Text)
	}
	// With its GPU taken meanwhile, the model is told what is in the way
	// and where to look.
	idle()
	taker := k.ok("sandbox_create", obj{"gpu": 1}).Created[0]
	res := k.call("sandbox_exec", obj{"sandbox_id": sb.ID, "command": "true"})
	if !res.IsError || res.Code != "gpu_unavailable" || !strings.Contains(res.Text, "was suspended while it sat idle and cannot carry on until it has a GPU again") || !strings.Contains(res.Text, "gpu_list") {
		t.Fatalf("a command with its GPU taken: %+v", res)
	}
	k.ok("sandbox_kill", obj{"sandbox_id": taker})
	k.ok("sandbox_write_file", obj{"sandbox_id": sb.ID, "path": filepath.Join(k.dir, "f"), "content": "x"})
	k.ok("sandbox_kill", obj{"sandbox_id": sb.ID})
}

func TestGPUs(t *testing.T) {
	k := newKit(t, 2)
	if res := k.ok("gpu_list", obj{}); strings.Count(res.Text, "free") != 2 || !strings.Contains(res.Text, "NVIDIA A100") {
		t.Fatalf("gpu_list on an idle host:\n%s", res.Text)
	}
	first := k.ok("sandbox_create", obj{"gpu": 1})
	if !strings.Contains(first.Text, "1 GPU") {
		t.Fatalf("create with a GPU said %q", first.Text)
	}
	id := first.Created[0]
	if res := k.ok("gpu_list", obj{}); !strings.Contains(res.Text, "in use by "+id) || strings.Count(res.Text, "free") != 1 {
		t.Fatalf("gpu_list with one in use:\n%s", res.Text)
	}

	// A copy of a GPU sandbox takes a GPU of its own; two copies do not fit.
	if res := k.call("sandbox_fork", obj{"sandbox_id": id, "count": 2}); !res.IsError || res.Code != "gpu_unavailable" {
		t.Fatalf("a fork with too few GPUs answered %+v", res)
	}
	// With gpu 0 the copies need none.
	res := k.ok("sandbox_fork", obj{"sandbox_id": id, "count": 2, "gpu": 0})
	if strings.Contains(res.Text, "GPU (") {
		t.Fatalf("copies made without GPUs report one:\n%s", res.Text)
	}
	// Removing the sandbox frees its GPU.
	k.ok("sandbox_kill", obj{"sandbox_id": id})
	if res := k.ok("gpu_list", obj{}); strings.Count(res.Text, "free") != 2 {
		t.Fatalf("gpu_list after the kill:\n%s", res.Text)
	}

	// A GPU the driver has stopped listing is not handed out, and the model
	// is told which one and why.
	k.d.Driver.SetGone("GPU-0", true)
	if res := k.ok("gpu_list", obj{}); !strings.Contains(res.Text, "GPU 0  NVIDIA A100  40960 MiB  not answering; it cannot be used") || strings.Count(res.Text, "free") != 1 {
		t.Fatalf("gpu_list with one not answering:\n%s", res.Text)
	}
	if res := k.call("sandbox_create", obj{"gpu": 2}); !res.IsError || res.Code != "gpu_unavailable" || !strings.Contains(res.Text, "1 no longer answering") {
		t.Fatalf("asking for the one that does not answer: %+v", res)
	}
	held := k.ok("sandbox_create", obj{"gpu": 1}).Created[0]
	k.d.Driver.SetGone("GPU-1", true)
	if res := k.ok("gpu_list", obj{}); !strings.Contains(res.Text, "held by "+held+", but it has stopped answering") {
		t.Fatalf("gpu_list with a held one not answering:\n%s", res.Text)
	}

	none := newKit(t, 0)
	if res := none.ok("gpu_list", obj{}); res.Text != "This host has no GPUs." {
		t.Fatalf("gpu_list without GPUs: %q", res.Text)
	}
}

func TestNeedsSandbox(t *testing.T) {
	for _, c := range []struct {
		name, args string
		want       bool
	}{
		{"sandbox_exec", `{"command":"ls"}`, true},
		{"sandbox_exec", `{"command":"ls","sandbox_id":""}`, true},
		{"sandbox_exec", `{"command":"ls","sandbox_id":"sbx_1"}`, false},
		{"sandbox_exec", ``, true},
		{"sandbox_exec", `{"command":"ls","sandbox_id":null}`, true},
		// Something that is not an id is not replaced with the session's
		// own sandbox, and neither are arguments that are not an object.
		{"sandbox_exec", `{"command":"ls","sandbox_id":123}`, false},
		{"sandbox_exec", `{"command":"ls","sandbox_id":["sbx_1"]}`, false},
		{"sandbox_exec", `[1,2]`, false},
		{"sandbox_exec", `"ls"`, false},
		{"sandbox_fork", `{}`, true},
		{"sandbox_reset", `{"snapshot_id":"snap_1"}`, true},
		{"sandbox_reset", `{"snapshot_id":"snap_1","sandbox_id":"sbx_1"}`, false},
		{"sandbox_kill", `{}`, false}, // never guessed: removing is asked for by name
		{"sandbox_create", `{}`, false},
		{"sandbox_list", `{}`, false},
		{"gpu_list", `{}`, false},
		{"nope", `{}`, false},
	} {
		if got := tools.NeedsSandbox(c.name, json.RawMessage(c.args)); got != c.want {
			t.Errorf("NeedsSandbox(%s, %s) = %v", c.name, c.args, got)
		}
	}
}

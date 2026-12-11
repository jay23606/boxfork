package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/sandbox"
)

// The tests run this test binary as the boxfork command itself, so that
// exit statuses and the two output streams are the real ones.
func TestMain(m *testing.M) {
	if os.Getenv("BOXFORK_RUN_AS_CLI") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type cli struct {
	t   *testing.T
	d   *apitest.Daemon
	dir string
	env []string
}

func newCLI(t *testing.T) *cli { return newCLILimited(t, 0) }

// newCLILimited is newCLI for a daemon with a longest sandbox life, as
// --max-timeout gives one. Zero means no limit.
func newCLILimited(t *testing.T, maxTimeout time.Duration) *cli {
	t.Helper()
	dir := t.TempDir()
	d, err := apitest.NewLimited(dir, 1, maxTimeout)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(d.Server.Handler())
	t.Cleanup(ts.Close)
	return &cli{t: t, d: d, dir: dir, env: []string{
		"BOXFORK_RUN_AS_CLI=1", "BOXFORK_URL=" + ts.URL, "BOXFORK_API_KEY=" + apitest.Key,
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "BOXFORK_DATA_DIR=" + dir,
	}}
}

type outcome struct {
	stdout, stderr string
	status         int
}

// commandWait bounds a command of the CLI in a test. A command that waits
// for something that never comes must fail its own test and not time the
// whole package out.
const commandWait = 60 * time.Second

func (c *cli) runWith(stdin string, args ...string) outcome {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), commandWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = c.env
	cmd.Stdin = strings.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		c.t.Fatal(err)
	}
	if ctx.Err() != nil {
		c.t.Fatalf("boxfork %v did not end in %v\nstdout: %q\nstderr: %q", args, commandWait, out.String(), errOut.String())
	}
	return outcome{out.String(), errOut.String(), cmd.ProcessState.ExitCode()}
}

func (c *cli) run(args ...string) outcome { c.t.Helper(); return c.runWith("", args...) }

// ok runs a command that must succeed and returns what it printed.
func (c *cli) ok(args ...string) string {
	c.t.Helper()
	o := c.run(args...)
	if o.status != 0 {
		c.t.Fatalf("boxfork %s: status %d\n%s", strings.Join(args, " "), o.status, o.stderr)
	}
	return strings.TrimSpace(o.stdout)
}

func TestCLIWalkthrough(t *testing.T) {
	c := newCLI(t)
	if out := c.ok("ls"); out != "ID  IMAGE  STATE  GPUS  EXPIRES  WORKDIR" {
		t.Fatalf("an empty list printed %q", out)
	}
	id := c.ok("create", "--gpu", "1", "--timeout", "20m", "--image", "python:3.12", "--suspend-after", "15m")
	if !strings.HasPrefix(id, "sbx_") || strings.ContainsAny(id, " \n") {
		t.Fatalf("create printed %q", id)
	}
	sb, err := c.d.Manager.Get(id)
	if err != nil || sb.Image != "python:3.12" || len(sb.GPUs) != 1 || !sb.GPUVerified || sb.SuspendAfterSeconds != 900 || sb.ExpiresAt == nil || time.Until(*sb.ExpiresAt) < 19*time.Minute {
		t.Fatalf("created %+v %v", sb, err)
	}
	// Where its commands start, as the engine reported it.
	if sb.WorkDir != "/" {
		t.Fatalf("the sandbox reports its working directory as %q, want the image's, /", sb.WorkDir)
	}
	if out := c.ok("ls"); !strings.Contains(out, id) || !strings.HasSuffix(strings.TrimSpace(strings.Split(out, "\n")[1]), " /") {
		t.Fatalf("ls does not show the sandbox's working directory:\n%s", out)
	}
	row := c.ok("ls")
	for _, want := range []string{id, "python:3.12", "running", "1 x NVIDIA A100"} {
		if !strings.Contains(row, want) {
			t.Fatalf("ls lacks %q:\n%s", want, row)
		}
	}
	// 20 minutes less however long it took to get here.
	if !strings.Contains(row, "in 19m") && !strings.Contains(row, "in 20m0s") {
		t.Fatalf("ls shows the wrong expiry:\n%s", row)
	}
	c.d.Driver.SetGone("GPU-0", true)
	if out := c.ok("gpus"); !strings.Contains(out, id+" (not answering)") {
		t.Fatalf("gpus with the held one not answering:\n%s", out)
	}
	c.d.Driver.SetGone("GPU-0", false)
	if out := c.ok("gpus"); !strings.Contains(out, id) {
		t.Fatalf("gpus:\n%s", out)
	}

	// A command's output and status come through as they are.
	o := c.run("exec", id, "echo out; echo err >&2; exit 7")
	if o.stdout != "out\n" || o.stderr != "err\n" || o.status != 7 {
		t.Fatalf("exec gave %+v", o)
	}
	// Several arguments are passed on exactly; nothing re-splits them.
	if o = c.run("exec", id, "printf", "%s|", "a b", "$HOME", "c;d"); o.stdout != "a b|$HOME|c;d|" || o.status != 0 {
		t.Fatalf("exec with arguments gave %+v", o)
	}
	if o = c.runWith("piped in", "exec", "--stdin", "--cwd", c.dir, "--env", "WHO=me", id, `cat; echo " $WHO $(basename "$PWD")"`); o.stdout != "piped in me "+filepath.Base(c.dir)+"\n" {
		t.Fatalf("exec with stdin, cwd and env gave %+v", o)
	}
	// A "--" in front of the command is dropped, and the command's own
	// flags are the command's: they are not read as ours.
	if o = c.run("exec", id, "--", "sh", "-c", "echo dashes; exit 3"); o.stdout != "dashes\n" || o.status != 3 {
		t.Errorf("exec <id> -- command: %+v", o)
	}
	if o = c.run("exec", id, "printf", "%s|", "--timeout", "-n", "--json"); o.stdout != "--timeout|-n|--json|" || o.status != 0 {
		t.Errorf("the command's own flags were read as ours: %+v", o)
	}
	if o = c.run("exec", "--env", "WHO=me", id, "--", "sh", "-c", "echo $WHO"); o.stdout != "me\n" {
		t.Errorf("flags before the id, dashes after: %+v", o)
	}
	if o = c.run("exec", "--timeout", "300ms", id, "sleep 30"); o.status != 124 || !strings.Contains(o.stderr, "timeout") {
		t.Fatalf("exec past its timeout gave %+v", o)
	}

	// Files in and out.
	local := filepath.Join(c.dir, "local.sh")
	body := "#!/bin/sh\necho copied\n"
	if err := os.WriteFile(local, []byte(body), 0o750); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(c.dir, "inside") + "/"
	c.ok("cp", local, id+":"+inside)
	if st, err := os.Stat(inside + "local.sh"); err != nil || st.Mode().Perm() != 0o750 {
		t.Fatalf("the copy's mode is %v (%v)", st, err)
	}
	if o = c.run("exec", id, inside+"local.sh"); o.stdout != "copied\n" {
		t.Fatalf("the copied script gave %+v", o)
	}
	back := filepath.Join(c.dir, "back.sh")
	c.ok("cp", id+":"+inside+"local.sh", back)
	if got, err := os.ReadFile(back); err != nil || string(got) != body {
		t.Fatalf("copied back %q (%v)", got, err)
	}
	// A copy that fails leaves nothing behind under the real name.
	missing := filepath.Join(c.dir, "missing-copy")
	if o = c.run("cp", id+":"+inside+"nope", missing); o.status != 1 {
		t.Fatalf("copying a missing file gave %+v", o)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("a failed copy left a file")
	}
	if left, _ := filepath.Glob(filepath.Join(c.dir, ".boxfork-cp-*")); len(left) != 0 {
		t.Fatalf("a failed copy left %v", left)
	}

	snap := c.ok("snapshot", id)
	if out := c.ok("snapshots"); !strings.Contains(out, snap) || !strings.Contains(out, id) {
		t.Fatalf("snapshots:\n%s", out)
	}
	copies := strings.Fields(c.ok("fork", "-n", "2", "--gpu", "0", id))
	if len(copies) != 2 {
		t.Fatalf("fork printed %v", copies)
	}
	for _, copyID := range copies {
		if got, err := c.d.Manager.Get(copyID); err != nil || len(got.GPUs) != 0 {
			t.Fatalf("copy %s: %+v %v", copyID, got, err)
		}
	}
	// Flags are read wherever they stand, after the sandbox id too.
	later := strings.Fields(c.ok("fork", id, "--count", "3", "--gpu", "0"))
	if len(later) != 3 {
		t.Fatalf("fork <id> --count 3 printed %v", later)
	}
	c.ok(append([]string{"kill"}, later...)...)
	// Without --gpu each copy wants what the original has, and there is no
	// second GPU.
	if o = c.run("fork", id); o.status != 1 || !strings.Contains(o.stderr, "GPU") {
		t.Fatalf("a fork that needs a GPU gave %+v", o)
	}

	if out := c.ok("pause", id); out != id+" paused" {
		t.Fatalf("pause printed %q", out)
	}
	if out := c.ok("ls"); !strings.Contains(out, "paused") {
		t.Fatalf("ls of a paused sandbox:\n%s", out)
	}
	c.ok("resume", id)

	var asJSON []map[string]any
	if err := json.Unmarshal([]byte(c.ok("ls", "--json")), &asJSON); err != nil || len(asJSON) != 3 {
		t.Fatalf("ls --json: %v (%d)", err, len(asJSON))
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(c.ok("info", "--json")), &info); err != nil || info["gpus"] != float64(1) {
		t.Fatalf("info --json: %v %v", info, err)
	}
	// The two answers about the network are each its own: here sandboxes
	// are kept apart, and not kept from the metadata service.
	apart := regexp.MustCompile(`(?m)^sandboxes kept apart on the network +yes$`)
	if out := c.ok("info"); !strings.Contains(out, "snapshot and fork") || !apart.MatchString(out) ||
		!regexp.MustCompile(`(?m)^sandboxes kept from the cloud metadata service +no$`).MatchString(out) {
		t.Fatalf("info:\n%s", out)
	}
	c.d.MetadataBlocked.Store(true)
	if out := c.ok("info"); !apart.MatchString(out) || !regexp.MustCompile(`(?m)^sandboxes kept from the cloud metadata service +yes$`).MatchString(out) {
		t.Fatalf("info with the firewall rule in place:\n%s", out)
	}
	c.d.MetadataBlocked.Store(false)

	// Killing several: the ones that exist go, the one that does not is
	// reported, and the status says not everything worked.
	o = c.run("kill", copies[0], "sbx_nope", copies[1])
	if o.status != 1 || o.stdout != copies[0]+"\n"+copies[1]+"\n" || !strings.Contains(o.stderr, "sbx_nope") {
		t.Fatalf("kill gave %+v", o)
	}
	c.ok("kill", id)
	c.ok("rmsnapshot", snap)
	if len(c.d.Manager.List()) != 0 || len(c.d.Manager.ListSnapshots()) != 0 {
		t.Fatal("something is left at the end")
	}
}

func TestCLIMistakes(t *testing.T) {
	c := newCLI(t)
	for _, tc := range []struct {
		args   []string
		status int
		say    string
	}{
		{[]string{}, 2, "Usage:"},
		{[]string{"frobnicate"}, 2, `unknown command "frobnicate"`},
		{[]string{"create", "--no-such-flag"}, 2, "flag provided but not defined"},
		{[]string{"create", "--env", "novalue"}, 2, "NAME=value"},
		{[]string{"exec", "sbx_x"}, 1, "missing the sandbox id and a command"},
		{[]string{"exec", "sbx_nope", "true"}, 1, "no sandbox with that id"},
		{[]string{"kill"}, 1, "missing a sandbox id"},
		{[]string{"ls", "extra"}, 1, `unexpected argument "extra"; usage: boxfork ls`},
		{[]string{"fork", "sbx_a", "sbx_b"}, 1, `unexpected argument "sbx_b"`},
		{[]string{"fork", "sbx_a", "--copies", "2"}, 2, "flag provided but not defined"},
		{[]string{"snapshot", "sbx_a", "--", "--json"}, 1, `unexpected argument "--json"`},
		{[]string{"cp", "a", "b"}, 1, "<sandbox>:<absolute path>"},
		{[]string{"cp", "sbx_a:/x", "sbx_b:/y"}, 1, "<sandbox>:<absolute path>"},
		{[]string{"create", "--gpu", "5"}, 1, "GPU"},
		{[]string{"create", "--volume", "data"}, 2, "write it as name:/path"},
		{[]string{"create", "--volume", "/etc:/host"}, 2, "not a volume name"},
		{[]string{"create", "--volume", "data:/data:readonly"}, 2, `"ro" or "rw"`},
		{[]string{"create", "--volume", "nosuch:/data"}, 1, "volume not found: nosuch"},
		{[]string{"mkvolume"}, 1, "missing a name for the volume"},
		{[]string{"mkvolume", "a", "b"}, 1, `unexpected argument "b"`},
		{[]string{"mkvolume", "Not-A-Name"}, 1, "not a volume name"},
		{[]string{"rmvolume"}, 1, "missing a volume name"},
		{[]string{"rmvolume", "nosuch"}, 1, "nosuch: volume not found"},
		{[]string{"create", "--suspend-after", "2s"}, 1, "suspend_after_seconds must be 0 (never) or at least 10"},
		{[]string{"ls", "--url", "http://127.0.0.1:1"}, 1, "could not be reached"},
		{[]string{"ls", "--key", "abx_wrong_key_000000000000"}, 1, "API key"},
	} {
		o := c.run(tc.args...)
		if o.status != tc.status || !strings.Contains(o.stderr, tc.say) || o.stdout != "" {
			t.Errorf("boxfork %v\n  gave status %d, stdout %q, stderr %q\n  want status %d and stderr containing %q", tc.args, o.status, o.stdout, o.stderr, tc.status, tc.say)
		}
	}
	// Help is not a mistake.
	if o := c.run("help"); o.status != 0 || !strings.Contains(o.stdout, "boxfork fork") {
		t.Fatalf("help gave %+v", o)
	}
	if o := c.run("fork", "-h"); o.status != 0 || !strings.Contains(o.stderr, "how many copies") {
		t.Fatalf("fork -h gave %+v", o)
	}
}

func TestMCPCommandEndToEnd(t *testing.T) {
	c := newCLI(t)
	file := filepath.Join(c.dir, "from-agent.txt")
	requests := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sandbox_write_file","arguments":{"path":"` + file + `","content":"written by the agent"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox_create","arguments":{"gpu":1}}}`,
	}, "\n") + "\n"
	o := c.runWith(requests, "mcp", "--idle-timeout", "7m")
	if o.status != 0 {
		t.Fatalf("mcp ended with status %d: %s", o.status, o.stderr)
	}
	replies := map[float64]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(o.stdout), "\n") {
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("standard output holds something that is not a message: %q", line)
		}
		replies[msg["id"].(float64)] = msg
	}
	if len(replies) != 3 {
		t.Fatalf("%d replies to 3 requests:\n%s", len(replies), o.stdout)
	}
	for id, reply := range replies {
		if reply["error"] != nil {
			t.Fatalf("request %v failed: %v", id, reply["error"])
		}
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "written by the agent" {
		t.Fatalf("the agent's file holds %q (%v)", got, err)
	}
	text := replies[3]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "1 GPU") {
		t.Fatalf("the GPU sandbox was reported as %q", text)
	}
	// The agent left: both of its sandboxes are gone and the GPU is free.
	if left := c.d.Manager.List(); len(left) != 0 {
		t.Fatalf("%d sandboxes are left after the agent went", len(left))
	}
	if st := c.d.GPUs.Status(t.Context()); st[0].SandboxID != "" {
		t.Fatalf("the GPU is still held by %s", st[0].SandboxID)
	}

	// With --keep they stay.
	o = c.runWith(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_exec","arguments":{"command":"true"}}}`+"\n", "mcp", "--keep")
	if o.status != 0 || len(c.d.Manager.List()) != 1 {
		t.Fatalf("mcp --keep: status %d, %d sandboxes", o.status, len(c.d.Manager.List()))
	}
	// A word that is not a flag is refused, not dropped with the flags
	// after it.
	if o = c.runWith("", "mcp", "x", "--keep"); o.status == 0 || !strings.Contains(o.stderr, `unexpected argument "x"`) || o.stdout != "" {
		t.Fatalf("mcp x --keep gave %+v", o)
	}
	// A negative GPU count is refused before the session starts.
	if o = c.runWith("", "mcp", "--gpu", "-1"); o.status == 0 || !strings.Contains(o.stderr, "--gpu cannot be negative") || o.stdout != "" {
		t.Fatalf("mcp --gpu -1 gave %+v", o)
	}
	// No key at all is said before any protocol is spoken.
	bare := &cli{t: t, env: []string{"BOXFORK_RUN_AS_CLI=1", "HOME=" + t.TempDir(), "BOXFORK_DATA_DIR=" + t.TempDir()}}
	if o = bare.run("mcp"); o.status != 1 || !strings.Contains(o.stderr, "API key") || o.stdout != "" {
		t.Fatalf("mcp with no key gave %+v", o)
	}
}

// --placement is sent as labels for a control service to read; a daemon
// takes it and does nothing with it.
func TestCLIPlacement(t *testing.T) {
	c := newCLI(t)
	var mu sync.Mutex
	var bodies []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			json.Unmarshal(raw, &body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		c.d.Server.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	c.env = append(c.env, "BOXFORK_URL="+ts.URL)

	id := c.ok("create", "--placement", "region=eu-west-1", "--placement", "cloud=aws")
	if _, err := c.d.Manager.Get(id); err != nil {
		t.Fatalf("create with a placement: %v", err)
	}
	c.ok("pool", "--size", "1", "--placement", "region=eu-west-1")
	c.ok("create")
	if o := c.run("create", "--placement", "eu-west-1"); o.status != 2 || !strings.Contains(o.stderr, "NAME=value") {
		t.Fatalf("a placement that is not a label: %+v", o)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []any{
		map[string]any{"region": "eu-west-1", "cloud": "aws"},
		map[string]any{"region": "eu-west-1"},
		nil,
	}
	if len(bodies) != len(want) {
		t.Fatalf("bodies %v", bodies)
	}
	for i, w := range want {
		if got := bodies[i]["placement"]; !reflect.DeepEqual(got, w) {
			t.Errorf("request %d sent the placement %v, want %v", i, got, w)
		}
	}
}

func TestCLIPools(t *testing.T) {
	c := newCLI(t)
	if out := c.ok("pools"); out != "ID  FROM  CPUS  MEMORY  NETWORK  READY  PROBLEM" {
		t.Fatalf("an empty list printed %q", out)
	}
	if o := c.run("pool"); o.status != 1 || !strings.Contains(o.stderr, "size must be at least 1") {
		t.Fatalf("pool without a size: %+v", o)
	}
	id := c.ok("pool", "--size", "2")
	if !strings.HasPrefix(id, "pool_") {
		t.Fatalf("pool printed %q", id)
	}
	c.d.Manager.FillPools(context.Background())
	// Asked for again it is the same pool.
	if again := c.ok("pool", "--size", "3", "--image", "ubuntu:24.04"); again != id {
		t.Fatalf("the same pool asked for again printed %q, was %q", again, id)
	}
	// One of another shape, from an image the engine cannot get.
	other := c.ok("pool", "--size", "1", "--image", "ghcr.io/none/such:1", "--cpus", "1", "--memory-mb", "512", "--no-network")
	if other == id {
		t.Fatalf("a pool of another shape was taken for the first")
	}
	c.d.Manager.FillPools(context.Background())
	rows := strings.Split(c.ok("pools"), "\n")
	if len(rows) != 3 {
		t.Fatalf("pools:\n%s", strings.Join(rows, "\n"))
	}
	first, second := strings.Fields(rows[1]), rows[2]
	if strings.Join(first, " ") != id+" ubuntu:24.04 2 1024 MiB yes 3/3 -" {
		t.Fatalf("the first pool's row: %q", rows[1])
	}
	if !strings.HasPrefix(second, other+" ") || strings.Fields(second)[2] != "1" || !strings.Contains(second, " ghcr.io/none/such:1 ") || !strings.Contains(second, " 512 MiB ") || !strings.Contains(second, " no ") || !strings.Contains(second, " 0/1 ") || strings.HasSuffix(second, " -") {
		t.Fatalf("the second pool's row: %q", second)
	}
	var listed []sandbox.Pool
	if err := json.Unmarshal([]byte(c.ok("pools", "--json")), &listed); err != nil || len(listed) != 2 || listed[0].Ready != 3 || listed[1].LastError == "" || listed[1].Network {
		t.Fatalf("pools --json: %+v, %v", listed, err)
	}
	// A sandbox like the pool's is one of the pool's, already running.
	before := len(c.d.Engine.Containers())
	sb := c.ok("create")
	if n := len(c.d.Engine.Containers()); n != before {
		t.Fatalf("create started a container with a pool ready (%d, were %d)", n, before)
	}
	// A pool of a snapshot is listed by its snapshot.
	snap := c.ok("snapshot", sb)
	ofSnap := c.ok("pool", "--snapshot", snap, "--size", "1")
	if rows := strings.Split(c.ok("pools"), "\n"); len(rows) != 4 || !strings.HasPrefix(rows[3], ofSnap+" ") || strings.Fields(rows[3])[1] != snap {
		t.Fatalf("pools with one of a snapshot:\n%s", strings.Join(rows, "\n"))
	}
	if o := c.run("pool", "--snapshot", "snap_none", "--size", "1"); o.status != 1 || !strings.Contains(o.stderr, "no snapshot with that id") {
		t.Fatalf("a pool of no snapshot: %+v", o)
	}
	// One that cannot be deleted does not stop the rest.
	if o := c.run("rmpool", "pool_none", ofSnap); o.status != 1 || strings.TrimSpace(o.stdout) != ofSnap || !strings.Contains(o.stderr, "pool_none") {
		t.Fatalf("rmpool of one that is not there and one that is: %+v", o)
	}
	if out := c.ok("rmpool", id, other); out != id+"\n"+other {
		t.Fatalf("rmpool printed %q", out)
	}
	if o := c.run("rmpool", id); o.status != 1 || !strings.Contains(o.stderr, "no pool with that id") {
		t.Fatalf("rmpool of a deleted pool: %+v", o)
	}
	if o := c.run("rmpool"); o.status != 1 || !strings.Contains(o.stderr, "missing a pool id") {
		t.Fatalf("rmpool without an id: %+v", o)
	}
	if _, err := c.d.Manager.Get(sb); err != nil {
		t.Fatalf("the sandbox handed out went with its pool: %v", err)
	}
}

func TestCLIVolumes(t *testing.T) {
	c := newCLI(t)
	if out := c.ok("volumes"); out != "NAME  CREATED  MOUNTED BY" {
		t.Fatalf("an empty list printed %q", out)
	}
	if out := c.ok("mkvolume", "data"); out != "data" {
		t.Fatalf("mkvolume printed %q", out)
	}
	if o := c.run("mkvolume", "data"); o.status != 1 || !strings.Contains(o.stderr, "a volume named data already exists") {
		t.Fatalf("mkvolume twice: %+v", o)
	}
	c.ok("mkvolume", "models")
	id := c.ok("create", "--volume", "data:/data", "--volume", "models:/models:ro")
	sb, err := c.d.Manager.Get(id)
	want := []sandbox.Mount{{Name: "data", Path: "/data"}, {Name: "models", Path: "/models", ReadOnly: true}}
	if err != nil || !reflect.DeepEqual(sb.Volumes, want) {
		t.Fatalf("created with %+v, %v", sb.Volumes, err)
	}
	// The flag starts empty for each command: a second create without it
	// mounts nothing.
	plain := c.ok("create")
	if sb, _ := c.d.Manager.Get(plain); len(sb.Volumes) != 0 {
		t.Fatalf("a create without --volume mounted %+v", sb.Volumes)
	}
	rows := strings.Split(c.ok("volumes"), "\n")
	if len(rows) != 3 || !strings.HasPrefix(rows[1], "data ") || !strings.HasSuffix(rows[1], id) || !strings.HasPrefix(rows[2], "models ") {
		t.Fatalf("volumes:\n%s", strings.Join(rows, "\n"))
	}
	var listed []sandbox.Volume
	if err := json.Unmarshal([]byte(c.ok("volumes", "--json")), &listed); err != nil || len(listed) != 2 || listed[0].Sandboxes[0] != id {
		t.Fatalf("volumes --json: %+v, %v", listed, err)
	}
	// One that is mounted is refused and said to be; the rest of the
	// command line is still carried out.
	c.ok("mkvolume", "spare")
	o := c.run("rmvolume", "data", "spare")
	if o.status != 1 || !strings.Contains(o.stderr, "data: volume data is mounted by "+id) || strings.TrimSpace(o.stdout) != "spare" {
		t.Fatalf("rmvolume with one in use: %+v", o)
	}
	c.ok("kill", id, plain)
	if out := c.ok("rmvolume", "data", "models"); out != "data\nmodels" {
		t.Fatalf("rmvolume printed %q", out)
	}
	if out := c.ok("volumes"); out != "NAME  CREATED  MOUNTED BY" {
		t.Fatalf("the list at the end: %q", out)
	}
}

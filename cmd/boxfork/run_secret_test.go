package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"boxfork/internal/engine"
)

// requests is the test daemon with each request kept, so that a test can
// look for a value in everything that a command sent.
type requests struct {
	mu   sync.Mutex
	sent []sentRequest
}

type sentRequest struct {
	method, path, query, body string
	// header is each header of the request, as one text: a value that went
	// into a header would be in no other field.
	header string
}

// everything is each part of a request as one text, for a test that looks
// for a value in all of it: the path, the query string, the headers and the
// body.
func (r sentRequest) everything() string {
	return r.method + " " + r.path + "?" + r.query + "\n" + r.header + "\n" + r.body
}

func (q *requests) all() []sentRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]sentRequest(nil), q.sent...)
}

// record puts a recorder in front of the test daemon and points the CLI at
// it.
func (c *cli) record() *requests {
	c.t.Helper()
	q := &requests{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var head strings.Builder
		for name, values := range r.Header {
			fmt.Fprintf(&head, "%s: %s\n", name, strings.Join(values, ", "))
		}
		q.mu.Lock()
		q.sent = append(q.sent, sentRequest{r.Method, r.URL.Path, r.URL.RawQuery, string(raw), head.String()})
		q.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(raw))
		c.d.Server.Handler().ServeHTTP(w, r)
	}))
	c.t.Cleanup(ts.Close)
	c.env = append(c.env, "BOXFORK_URL="+ts.URL)
	return q
}

// A value that --env gives goes into the request that starts the program,
// and into nothing else: not the request that creates the sandbox, not the
// setup, not the file copy, not the snapshot that is the cache or its
// metadata, not the state file of the daemon, and not the output of the
// command.
//
// Each part of each request is searched, and not the body alone: a value in
// a query string or in a header of a request would be in no body.
func TestRunPutsASecretInTheSessionAndNowhereElse(t *testing.T) {
	c := newCLI(t)
	q := c.record()
	const secret = "sk-marked-secret-aaaa0000"
	const fromEnv = "marked-secret-bbbb1111"
	c.env = append(c.env, "PASSED_ON="+fromEnv)
	// A sandbox of the test daemon has the paths of this machine, and /work
	// of this machine is not a directory a test may make, so this run copies
	// nothing. The run with a copy is against the stub, below.
	o := c.runWith("exit 0\n", "run", "--no-copy", "--image", "python:3.12",
		"--setup", "echo set-up", "--env", "MARKED="+secret, "--env", "PASSED_ON",
		"--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	// The one place it belongs: the request that starts the program.
	sessions := 0
	for _, r := range q.all() {
		if !strings.HasSuffix(r.path, "/shell") {
			continue
		}
		sessions++
		for _, want := range []string{secret, fromEnv, `"MARKED"`, `"PASSED_ON"`} {
			if !strings.Contains(r.body, want) {
				t.Errorf("the request of the session lacks %s: %s", want, r.body)
			}
		}
	}
	if sessions != 1 {
		t.Fatalf("%d requests of a session, want 1", sessions)
	}
	// And nowhere else that boxfork sent: not in a path, a query string, a
	// header or a body.
	for _, r := range q.all() {
		if strings.HasSuffix(r.path, "/shell") {
			continue
		}
		for _, bad := range []string{secret, fromEnv} {
			if strings.Contains(r.everything(), bad) {
				t.Errorf("%s %s carried a value of --env: %s", r.method, r.path, r.everything())
			}
		}
	}
	state, err := os.ReadFile(filepath.Join(c.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	places := map[string]string{
		"the state file of the daemon": string(state),
		"the output of the command":    o.stdout,
		"the error output":             o.stderr,
		"boxfork ls --json":            c.ok("ls", "--json"),
		"boxfork snapshots --json":     c.ok("snapshots", "--json"),
	}
	for name, text := range places {
		for _, bad := range []string{secret, fromEnv} {
			if strings.Contains(text, bad) {
				t.Errorf("%s holds a value of --env", name)
			}
		}
	}
	// The metadata of the cache names the setup and the recipe, and nothing
	// of the person's environment: no name of a variable and no value.
	snaps := c.d.Manager.ListSnapshots()
	if len(snaps) != 1 {
		t.Fatalf("snapshots: %+v", snaps)
	}
	for name, value := range snaps[0].Metadata {
		if name != cacheKey && name != cacheRecipe {
			t.Errorf("the metadata of the cache holds %s=%s, want the two marks of a run", name, value)
		}
		for _, bad := range []string{secret, fromEnv, "MARKED", "PASSED_ON"} {
			if strings.Contains(name+"="+value, bad) {
				t.Errorf("the metadata of the cache holds %q: %s=%s", bad, name, value)
			}
		}
	}
}

// The same for a run that copies a project in and the work out: no part of
// a request of the copy carries a value of --env, and the work that comes
// back holds none either.
func TestACopyOfARunCarriesNoSecret(t *testing.T) {
	const secret = "sk-marked-secret-cccc2222"
	out := filepath.Join(t.TempDir(), "out")
	c, s := newStub(t, func(s *stub) {
		s.work = map[string]string{"/work/made-by-agent.txt": "agent was here\n"}
	})
	o := c.run("run", "--dir", project(t), "--out", out, "--image", "python:3.12",
		"--setup", "install it", "--env", "MARKED="+secret, "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	copies := 0
	for _, r := range s.all() {
		if r.method == "PUT" && strings.HasSuffix(r.path, "/files") {
			copies++
		}
		if strings.HasSuffix(r.path, "/shell") {
			continue
		}
		if strings.Contains(r.everything(), secret) {
			t.Errorf("%s %s carried the value of --env: %s", r.method, r.path, r.everything())
		}
	}
	if copies != 4 {
		t.Fatalf("%d files went into the sandbox, want the 4 of the project", copies)
	}
	if !strings.Contains(s.body("/shell"), secret) {
		t.Error("the request of the session does not carry the value of --env")
	}
	if err := filepath.WalkDir(out, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(body), secret) {
			t.Errorf("%s of the work holds the value of --env", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if o.stderr == "" || strings.Contains(o.stderr+o.stdout, secret) {
		t.Errorf("the output of the command holds the value of --env:\n%s", o.stderr)
	}
}

// --env NAME takes the value of this environment, and a variable that is
// not set there is a mistake on the line, not an empty value in the
// sandbox. The message names the flag by its position: the argument can be
// a secret that a shell put where the name belongs.
func TestRunRefusesAVariableThatIsNotSet(t *testing.T) {
	c := newCLI(t)
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--env", "NOT_SET_HERE", "--", "the-program")
	if o.status != 2 {
		t.Fatalf("status %d, want 2\nstderr: %q", o.status, o.stderr)
	}
	if strings.Contains(o.stdout+o.stderr, "NOT_SET_HERE") {
		t.Errorf("the message holds the argument of the flag: %q", o.stderr)
	}
	for _, want := range []string{"first --env", "is not set in this environment", "can hold a secret"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the message does not say %q: %q", want, o.stderr)
		}
	}
	if list := c.d.Manager.List(); len(list) != 0 {
		t.Errorf("a wrong line left a sandbox: %+v", list)
	}
}

// A --env that boxfork refuses must not print the value. The flag package
// puts the whole argument in the message that it writes, so the value of a
// NAME=value that was written wrongly went to the error output, which is
// what a person copies into a bug report.
func TestARefusedEnvPrintsNoValue(t *testing.T) {
	const value = "sk-marked-secret-9999"
	for _, bad := range []string{
		"=" + value,       // the name forgotten
		value,             // --env "$KEY", the name forgotten
		"MY KEY=" + value, // a space in the name
		"1KEY=" + value,   // a digit first
		"MY-KEY=" + value, // a hyphen
		"MY.KEY=" + value, // a dot
		"my key",          // not a name, and no value given
	} {
		c, s := newStub(t, nil)
		o := c.run("run", "--no-copy", "--image", "python:3.12", "--env", bad, "--", "the-program")
		if o.status != 2 {
			t.Errorf("--env %q gave status %d, want 2:\n%s", bad, o.status, o.stderr)
		}
		if strings.Contains(o.stdout+o.stderr, value) {
			t.Errorf("--env %q put the value on the output:\n%s", bad, o.stdout+o.stderr)
		}
		if !strings.Contains(o.stderr, "--env") {
			t.Errorf("--env %q does not say which flag was wrong:\n%s", bad, o.stderr)
		}
		// The person counts their flags to find the name, so the message
		// says why the name is not in it.
		if !strings.Contains(o.stderr, "can hold a secret") {
			t.Errorf("--env %q does not say why no part of the argument is printed:\n%s", bad, o.stderr)
		}
		if len(s.ids()) != 0 {
			t.Errorf("--env %q started a sandbox: %v", bad, s.ids())
		}
	}
}

// A recipe says which variables its program usually needs. One that the
// person did not give is one line on the error output, and the run goes on:
// an agent can have a login of its own.
func TestRunHintsAtTheVariableOfARecipe(t *testing.T) {
	c := newCLI(t)
	r := recipes[0]
	c.d.Engine.SetImage(r.image, engine.Image{})
	// The cache of this recipe is there already, so the setup line of the
	// recipe does not run on the machine of the test.
	id := c.ok("create", "--image", r.image)
	if _, err := c.d.Manager.Snapshot(context.Background(), id, map[string]string{
		cacheKey: cacheMark(r.image, r.setup), cacheRecipe: r.name,
	}); err != nil {
		t.Fatal(err)
	}
	c.ok("kill", id)
	o := c.runWith("exit 0\n", "run", "--no-copy", r.name)
	if o.status != 0 {
		t.Fatalf("a run of the recipe %s: %+v", r.name, o)
	}
	if !strings.Contains(o.stderr, "--env "+r.keys[0]) {
		t.Errorf("no hint for %s: %q", r.keys[0], o.stderr)
	}
	// It used the cache, so it installed nothing.
	if n := len(c.d.Manager.ListSnapshots()); n != 1 {
		t.Errorf("%d snapshots, want the one cache", n)
	}
	// And a variable that was given gets no hint.
	c.env = append(c.env, r.keys[0]+"=marked-value-cccc")
	o = c.runWith("exit 0\n", "run", "--no-copy", "--env", r.keys[0], r.name)
	if o.status != 0 {
		t.Fatalf("a run with the variable: %+v", o)
	}
	if strings.Contains(o.stderr, "is not given to the sandbox") {
		t.Errorf("a hint for a variable that was given: %q", o.stderr)
	}
}

// Each recipe is a preset of the flags, and the line of a recipe takes
// arguments for the program.
func TestRunReadsTheLineOfARecipeAndOfTheFlags(t *testing.T) {
	for _, r := range recipes {
		got, err := readSpec([]string{r.name, "--help"})
		if err != nil {
			t.Fatalf("the recipe %s: %v", r.name, err)
		}
		want := append(append([]string{}, r.argv...), "--help")
		if got.image != r.image || got.setup != r.setup || !reflect.DeepEqual(got.argv, want) {
			t.Errorf("the recipe %s gave %+v, want the image %q, the setup %q and the program %v", r.name, got, r.image, r.setup, want)
		}
		if got.recipe != r.name || len(got.keys) == 0 {
			t.Errorf("the recipe %s gave %+v", r.name, got)
		}
		if !strings.Contains(r.image, ":") {
			t.Errorf("the image of the recipe %s has no tag: %q", r.name, r.image)
		}
	}
	// The flags are the same mechanism without a name.
	opt.image, opt.setup = "alpine:3.21", "apk add git"
	defer func() { opt.image, opt.setup = "", "" }()
	got, err := readSpec([]string{"sh", "-c", "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	if got.recipe != "" || got.image != "alpine:3.21" || !reflect.DeepEqual(got.argv, []string{"sh", "-c", "echo hi"}) {
		t.Errorf("--image with a program gave %+v", got)
	}
}

// A line that names neither a recipe nor an image says what the recipes
// are, and so does a name that is not a recipe. Neither starts anything.
func TestRunSaysWhatTheRecipesAre(t *testing.T) {
	c := newCLI(t)
	for _, args := range [][]string{{"run"}, {"run", "nosuchagent"}} {
		o := c.run(args...)
		if o.status != 1 {
			t.Errorf("%v gave status %d, want 1\nstderr: %q", args, o.status, o.stderr)
		}
		if !strings.Contains(o.stderr, "claude") || !strings.Contains(o.stderr, "codex") {
			t.Errorf("%v does not say what the recipes are: %q", args, o.stderr)
		}
	}
	// --image with no program is the other mistake of the same kind, and
	// --setup without an image says which flag is missing.
	o := c.run("run", "--image", "python:3.12")
	if o.status != 1 || !strings.Contains(o.stderr, "after --") {
		t.Errorf("--image with no program: %+v", o)
	}
	if o = c.run("run", "--setup", "install it"); o.status != 1 || !strings.Contains(o.stderr, "--setup needs --image") {
		t.Errorf("--setup without an image: %+v", o)
	}
	if list := c.d.Manager.List(); len(list) != 0 {
		t.Errorf("a wrong line left a sandbox: %+v", list)
	}
}

// No message of any command holds a part of an --env argument. The case that
// matters is "--env $GITHUB_TOKEN" with the name forgotten: a shell puts the
// value where the name belongs, and a token of GitHub, of Hugging Face, of
// npm and of Stripe is letters, digits and "_", which is the form of a name.
// So a message names the flag by its position and never by its text.
func TestAnEnvArgumentIsNeverPrinted(t *testing.T) {
	// The form of a name, so no check of the form refuses it.
	const token = "ghp_markedsecretmarkedsecretmarkedsecret"

	t.Run("run, with the name of a variable that is not set", func(t *testing.T) {
		c, s := newStub(t, nil)
		o := c.run("run", "--no-copy", "--image", "python:3.12", "--env", "SET_ONE=x", "--env", token, "--", "the-program")
		if o.status != 2 {
			t.Fatalf("the run: %+v", o)
		}
		if strings.Contains(o.stdout+o.stderr, token) {
			t.Errorf("the value is on the output: %q", o.stdout+o.stderr)
		}
		if !strings.Contains(o.stderr, "second --env") {
			t.Errorf("the message does not say which --env it was: %q", o.stderr)
		}
		if len(s.ids()) != 0 {
			t.Errorf("a sandbox was made: %v", s.ids())
		}
	})

	t.Run("run, with a value that is no name", func(t *testing.T) {
		c, _ := newStub(t, nil)
		o := c.run("run", "--no-copy", "--image", "python:3.12", "--env", "sk-"+token, "--", "the-program")
		if o.status != 2 {
			t.Fatalf("the run: %+v", o)
		}
		if strings.Contains(o.stdout+o.stderr, token) {
			t.Errorf("the value is on the output: %q", o.stdout+o.stderr)
		}
		if !strings.Contains(o.stderr, "first --env") {
			t.Errorf("the message does not say which --env it was: %q", o.stderr)
		}
	})

	// The other commands take --env NAME=value, and the same argument of a
	// shell reaches them.
	for _, line := range [][]string{
		{"exec", "--env", token, "sbx_x", "true"},
		{"shell", "--env", token, "sbx_x"},
		{"create", "--env", token},
	} {
		t.Run(line[0], func(t *testing.T) {
			c, s := newStub(t, nil)
			o := c.run(line...)
			if o.status != 2 {
				t.Fatalf("boxfork %s: %+v", line[0], o)
			}
			if strings.Contains(o.stdout+o.stderr, token) {
				t.Errorf("the value is on the output: %q", o.stdout+o.stderr)
			}
			if !strings.Contains(o.stderr, "--env") {
				t.Errorf("the message does not name the flag: %q", o.stderr)
			}
			if !strings.Contains(o.stderr, "can hold a secret") {
				t.Errorf("the message does not say why no part of the argument is printed: %q", o.stderr)
			}
			if len(s.ids()) != 0 {
				t.Errorf("a sandbox was made: %v", s.ids())
			}
		})
	}
}

package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/internal/api"
	"boxfork/internal/apitest"
	"boxfork/internal/sandbox"
)

// A sandbox of the test daemon has the paths of this machine, and a run
// copies the project to /work, which no test may write to. So the tests of
// what a run sends, and of what it does at the end, use a stub: a daemon
// that answers the calls of a run, keeps every request and touches no file.
//
// The tests that need a real daemon are the ones that give it a directory
// of their own: the copy of a project in and the copy of the work back.
type stub struct {
	t *testing.T

	mu   sync.Mutex
	sent []sentRequest
	// made are the sandboxes created, and killed the ones removed, in order.
	made, killed, snapshots []string
	// taken are the metadata of each snapshot taken.
	taken []map[string]string

	// exit is the status the program of the session ends with.
	exit int
	// unsupported refuses the session with the code that a control service
	// and a cluster on Kubernetes answer with.
	unsupported bool
	// refuseSession, when set, refuses the session with that message, as a
	// daemon refuses one for a reserved name or while it stops.
	refuseSession string
	// readFails makes each read of a file fail, as a sandbox that went
	// away makes it fail.
	readFails bool
	// writeFails makes each file that goes into the sandbox fail, as a
	// sandbox with no space left makes it fail.
	writeFails bool
	// cutShort ends the session without an exit status, as a sandbox that
	// goes under a session does.
	cutShort bool
	// expires is the life of the sandbox, or zero for one that never ends.
	// A negative value is a sandbox whose timeout passed and whose record
	// the sweep of the daemon has not taken away yet.
	expires time.Duration
	// maxTimeout is the longest life this daemon permits, as --max-timeout
	// gives a daemon one. A create that asks for more is refused with the
	// message of the daemon (timeout in internal/sandbox/manager.go).
	maxTimeout time.Duration
	// vanished makes the daemon answer that there is no sandbox with that
	// id, as it answers for a sandbox whose timeout passed.
	vanished bool
	// snapshotGone refuses a create from a snapshot, as a daemon refuses
	// one whose files the engine no longer has.
	snapshotGone bool
	// have are the snapshots that GET /v1/snapshots answers with.
	have []sandbox.Snapshot
	// work are the files of /work, by path, for a copy back.
	work map[string]string
	// setupLines are the setup lines that were run, and setupOut is what
	// each of them writes.
	setupLines []string
	setupOut   string
	setupExit  int
	// setupError is the error of the daemon for a setup that could not
	// start, as the engine gives it: its text holds a path of the sandbox.
	setupError string
	// hold, when set, is closed by the test; the setup waits for it, which
	// is how a test interrupts a run in the middle of a setup. release
	// closes it one time, whether the test did or the cleanup does.
	hold    chan struct{}
	release sync.Once
	// holdSession, when set, keeps a session open: the stub writes the
	// output of the program and then waits for the test to close it. A test
	// that must send a signal while the session runs uses it.
	holdSession chan struct{}
	// holdEnd, when set, holds the GET of one sandbox, which the end of a
	// run makes before it says where the sandbox is. A test that must have
	// the command inside its end uses it.
	holdEnd chan struct{}

	url string
}

// newStub starts the stub and points a CLI at it. set changes what the
// stub answers, and it runs before the stub serves: the settings are then
// written before any request reads them, which is what a test of races
// needs.
func newStub(t *testing.T, set func(*stub)) (*cli, *stub) {
	t.Helper()
	dir := t.TempDir()
	s := &stub{t: t, expires: 30 * time.Minute, work: map[string]string{}}
	if set != nil {
		set(s)
	}
	ts := httptest.NewServer(s)
	// The setup of a stub with a hold waits for the test to let it go, and a
	// test that ends before it does would hold Close here for as long as the
	// handler waits. The cleanup lets it go, once, whatever the test did.
	t.Cleanup(func() {
		if s.hold != nil {
			s.release.Do(func() { close(s.hold) })
		}
		ts.Close()
	})
	s.url = ts.URL
	c := &cli{t: t, dir: dir, env: []string{
		"BOXFORK_RUN_AS_CLI=1", "BOXFORK_URL=" + ts.URL, "BOXFORK_API_KEY=" + apitest.Key,
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "BOXFORK_DATA_DIR=" + dir,
	}}
	return c, s
}

func (s *stub) all() []sentRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sentRequest(nil), s.sent...)
}

// What the stub did, each under its lock: the CLI runs while a test reads
// these.
func (s *stub) ids() []string    { return s.copyOf(&s.made) }
func (s *stub) kills() []string  { return s.copyOf(&s.killed) }
func (s *stub) snaps() []string  { return s.copyOf(&s.snapshots) }
func (s *stub) setups() []string { return s.copyOf(&s.setupLines) }

func (s *stub) copyOf(of *[]string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), *of...)
}

// marks are the metadata of each snapshot that was taken.
func (s *stub) marks() []map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]string(nil), s.taken...)
}

// body is the body of the one request to a path that ends with suffix.
func (s *stub) body(suffix string) string {
	s.t.Helper()
	var found []string
	for _, r := range s.all() {
		if strings.HasSuffix(r.path, suffix) {
			found = append(found, r.body)
		}
	}
	if len(found) != 1 {
		s.t.Fatalf("%d requests to a path that ends with %q, want 1", len(found), suffix)
	}
	return found[0]
}

// paths are the paths of the files that went into the sandbox, in order.
func (s *stub) paths() []string {
	s.t.Helper()
	var out []string
	for _, r := range s.all() {
		if r.method != "PUT" || !strings.HasSuffix(r.path, "/files") {
			continue
		}
		v, err := url.ParseQuery(r.query)
		if err != nil {
			s.t.Fatal(err)
		}
		out = append(out, v.Get("path"))
	}
	return out
}

func (s *stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The body of a session is read before the connection is taken over,
	// as the daemon reads it.
	raw := readBody(r)
	var head strings.Builder
	for name, values := range r.Header {
		fmt.Fprintf(&head, "%s: %s\n", name, strings.Join(values, ", "))
	}
	s.mu.Lock()
	s.sent = append(s.sent, sentRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: raw, header: head.String()})
	s.mu.Unlock()

	switch {
	case r.Method == "GET" && r.URL.Path == "/v1/info":
		// A daemon of a mode a run works with: a run asks before it does
		// anything.
		stubJSON(w, api.Info{Version: "stub", Isolation: sandbox.IsolationContainer})
	case r.Method == "POST" && r.URL.Path == "/v1/sandboxes":
		var in struct {
			Image, Snapshot string
			TimeoutSeconds  *float64 `json:"timeout_seconds"`
		}
		json.Unmarshal([]byte(raw), &in)
		if s.maxTimeout > 0 && in.TimeoutSeconds != nil {
			if asked := time.Duration(*in.TimeoutSeconds * float64(time.Second)); asked > s.maxTimeout {
				api.WriteError(w, http.StatusBadRequest, "invalid_request",
					fmt.Sprintf("timeout %s is over this host's limit of %s", asked, s.maxTimeout))
				return
			}
		}
		if s.snapshotGone && in.Snapshot != "" {
			api.WriteError(w, http.StatusNotFound, "snapshot_not_found",
				"the snapshot "+in.Snapshot+" is known but its files are gone")
			return
		}
		id := fmt.Sprintf("sbx_stub%d", len(s.made))
		s.mu.Lock()
		s.made = append(s.made, id)
		s.mu.Unlock()
		sb := sandbox.Sandbox{ID: id, Image: in.Image, Snapshot: in.Snapshot, State: sandbox.StateRunning, Network: true}
		if s.expires != 0 {
			at := time.Now().Add(s.expires)
			sb.ExpiresAt = &at
		}
		stubJSON(w, sb)
	case r.Method == "GET" && oneSandbox(r.URL.Path):
		if s.holdEnd != nil {
			<-s.holdEnd
		}
		if s.vanished {
			api.WriteError(w, http.StatusNotFound, "sandbox_not_found", "no sandbox with that id; it may have timed out or been killed")
			return
		}
		sb := sandbox.Sandbox{ID: strings.TrimPrefix(r.URL.Path, "/v1/sandboxes/"), State: sandbox.StateRunning, Network: true}
		if s.expires != 0 {
			at := time.Now().Add(s.expires)
			sb.ExpiresAt = &at
		}
		stubJSON(w, sb)
	case r.Method == "GET" && r.URL.Path == "/v1/snapshots":
		stubJSON(w, map[string]any{"snapshots": s.have})
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/snapshot"):
		var in struct {
			Metadata map[string]string `json:"metadata"`
		}
		json.Unmarshal([]byte(raw), &in)
		id := fmt.Sprintf("snap_stub%d", len(s.snapshots))
		s.mu.Lock()
		s.snapshots = append(s.snapshots, id)
		s.taken = append(s.taken, in.Metadata)
		s.mu.Unlock()
		stubJSON(w, sandbox.Snapshot{ID: id, Metadata: in.Metadata, CreatedAt: time.Now()})
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/v1/snapshots/"):
		w.WriteHeader(http.StatusOK)
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/v1/sandboxes/"):
		s.mu.Lock()
		s.killed = append(s.killed, strings.TrimPrefix(r.URL.Path, "/v1/sandboxes/"))
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/exec"):
		s.doSetup(w, raw)
	case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/files"):
		if s.writeFails {
			api.WriteError(w, http.StatusInsufficientStorage, "no_space", "no space is left in the sandbox")
			return
		}
		stubJSON(w, map[string]int{"size": len(raw)})
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/files/mkdir"):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/files/list"):
		s.list(w, r)
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/files/stat"):
		s.stat(w, r)
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/files"):
		s.read(w, r)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/shell"):
		s.session(w)
	default:
		api.WriteError(w, http.StatusNotFound, "not_found", "the stub has no "+r.Method+" "+r.URL.Path)
	}
}

// doSetup answers the streamed command that installs the program.
func (s *stub) doSetup(w http.ResponseWriter, raw string) {
	var in struct {
		Cmd string `json:"cmd"`
	}
	json.Unmarshal([]byte(raw), &in)
	s.mu.Lock()
	s.setupLines = append(s.setupLines, in.Cmd)
	hold := s.hold
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	if s.setupOut != "" {
		line, _ := json.Marshal(map[string]any{"type": "stdout", "data": []byte(s.setupOut)})
		w.Write(append(line, '\n'))
		flush()
	}
	if hold != nil {
		// The setup never ends by itself. The test interrupts the command.
		<-hold
		return
	}
	if s.setupError != "" {
		// The command never started, and the text of the engine is what the
		// daemon passes on.
		line, _ := json.Marshal(map[string]any{"type": "exit", "error": s.setupError})
		w.Write(append(line, '\n'))
		flush()
		return
	}
	code := s.setupExit
	line, _ := json.Marshal(map[string]any{"type": "exit", "exit_code": &code})
	w.Write(append(line, '\n'))
	flush()
}

func (s *stub) list(w http.ResponseWriter, r *http.Request) {
	at := strings.TrimSuffix(r.URL.Query().Get("path"), "/")
	var entries []map[string]any
	seen := map[string]bool{}
	for path := range s.work {
		rest, ok := strings.CutPrefix(path, at+"/")
		if !ok {
			continue
		}
		name, deeper := rest, false
		if i := strings.Index(rest, "/"); i >= 0 {
			name, deeper = rest[:i], true
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		// The daemon gives the size of a file in a listing, as the helper
		// read it (entryFor in internal/guest/fs.go), so the stub does too.
		kind, size := "file", len(s.work[path])
		if deeper {
			kind, size = "dir", 0
		}
		entries = append(entries, map[string]any{"name": name, "path": at + "/" + name, "type": kind, "size": size, "mode": "0644"})
	}
	stubJSON(w, map[string]any{"entries": entries})
}

// stat answers what one path of the work is, as the daemon answers it: a
// path that holds other paths below it is a directory. boxfork cp asks this
// first, so a test can run the command that the end of a run printed.
func (s *stub) stat(w http.ResponseWriter, r *http.Request) {
	at := strings.TrimSuffix(r.URL.Query().Get("path"), "/")
	if body, ok := s.work[at]; ok {
		stubJSON(w, map[string]any{"name": path.Base(at), "path": at, "type": "file", "size": len(body), "mode": "0644"})
		return
	}
	for p := range s.work {
		if strings.HasPrefix(p, at+"/") {
			stubJSON(w, map[string]any{"name": path.Base(at), "path": at, "type": "dir", "size": 0, "mode": "0755"})
			return
		}
	}
	api.WriteError(w, http.StatusNotFound, "not_found", "no such file")
}

func (s *stub) read(w http.ResponseWriter, r *http.Request) {
	if s.readFails {
		api.WriteError(w, http.StatusInternalServerError, "engine_error", "the file could not be read")
		return
	}
	body, ok := s.work[r.URL.Query().Get("path")]
	if !ok {
		api.WriteError(w, http.StatusNotFound, "not_found", "no such file")
		return
	}
	w.Header().Set(api.ModeHeader, "644")
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.Write([]byte(body))
}

// session answers the request that starts the program: the upgrade, then
// the frames of the session.
func (s *stub) session(w http.ResponseWriter) {
	if s.unsupported {
		api.WriteError(w, http.StatusNotImplemented, "unsupported",
			"a terminal session is not available through a control service; open it on the daemon of the sandbox's own cluster")
		return
	}
	if s.refuseSession != "" {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", s.refuseSession)
		return
	}
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		s.t.Error(err)
		return
	}
	defer conn.Close()
	buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + api.ShellUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
	api.WriteShellFrame(buf, api.ShellData, []byte("the program ran\n"))
	buf.Flush()
	if s.holdSession != nil {
		// The program of the session never ends by itself. The test ends it.
		<-s.holdSession
	}
	if s.cutShort {
		// No exit frame: the daemon never said how the program ended.
		buf.Flush()
		return
	}
	var code [4]byte
	binary.BigEndian.PutUint32(code[:], uint32(int32(s.exit)))
	api.WriteShellFrame(buf, api.ShellExit, code[:])
	buf.Flush()
}

// oneSandbox reports whether a path names one sandbox and nothing below it:
// /v1/sandboxes/sbx_x, and not /v1/sandboxes/sbx_x/files/list.
func oneSandbox(path string) bool {
	id, ok := strings.CutPrefix(path, "/v1/sandboxes/")
	return ok && id != "" && !strings.Contains(id, "/")
}

func stubJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func readBody(r *http.Request) string {
	var b strings.Builder
	if r.Body == nil {
		return ""
	}
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

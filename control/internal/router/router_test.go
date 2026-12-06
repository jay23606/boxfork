package router_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/control/internal/router"
	"boxfork/control/internal/store"
	"boxfork/internal/apitest"
	"boxfork/internal/client"
	"boxfork/internal/join"
	"boxfork/internal/sandbox"
	"boxfork/internal/tools"
)

const controlKey = "abx_control_key_0123456789"

var bg = context.Background()

// control is a control service on a real listener, with its state in dir.
type control struct {
	t     *testing.T
	dir   string
	addr  string
	store *store.Store
	hub   *join.Hub
	rt    *router.Server
	srv   *httptest.Server
	api   *client.Client
	once  sync.Once
}

type options struct{ wait, listWait time.Duration }

func startControl(t *testing.T, dir, addr string, o options) *control {
	t.Helper()
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	var ln net.Listener
	var err error
	// A port given back by a control service that just stopped can take a
	// moment to be free again.
	for range 50 {
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"a", "b"} {
		if err := st.SetToken(c, "tok-"+c, nil); err != nil {
			t.Fatal(err)
		}
	}
	hub := join.NewHub(nil)
	rt := &router.Server{Store: st, Hub: hub, Key: controlKey, Version: "test", Wait: o.wait, ListWait: o.listWait}
	srv := httptest.NewUnstartedServer(rt.Handler())
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	c := &control{t: t, dir: dir, addr: ln.Addr().String(), store: st, hub: hub, rt: rt, srv: srv,
		api: &client.Client{URL: srv.URL, Key: controlKey, HTTP: &http.Client{}}}
	t.Cleanup(c.stop)
	return c
}

func (c *control) stop() {
	c.once.Do(func() {
		c.hub.Close()
		c.srv.Close()
		c.store.Close()
	})
}

// waitJoined waits until the cluster has all its idle tunnels.
func (c *control) waitJoined(t *testing.T, cluster string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.hub.State(cluster).Idle != join.DefaultIdle {
		if time.Now().After(deadline) {
			t.Fatalf("cluster %s has %+v", cluster, c.hub.State(cluster))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// do sends a request with the control service's key and decodes the answer.
func (c *control) do(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, c.srv.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+controlKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out := map[string]any{}
	raw, _ := io.ReadAll(res.Body)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s %s: %s", method, path, raw)
		}
	}
	return res.StatusCode, out
}

func errCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

// backend is a daemon on the test engine, joined to a control service.
type backend struct {
	*apitest.Daemon
	stop func()
}

func joinDaemon(t *testing.T, addr, cluster, token string, gpus int, labels map[string]string) *backend {
	t.Helper()
	d, err := apitest.New(t.TempDir(), gpus)
	if err != nil {
		t.Fatal(err)
	}
	return &backend{d, joinAgain(t, d, addr, cluster, token, labels)}
}

// joinAgain joins a daemon that runs; the function it returns stops the
// join and waits for it.
func joinAgain(t *testing.T, d *apitest.Daemon, addr, cluster, token string, labels map[string]string) func() {
	conf := join.Config{
		Control: &url.URL{Scheme: "http", Host: addr},
		Token:   token, Cluster: cluster, Labels: labels, Version: "test",
		Log: slog.New(slog.DiscardHandler),
	}
	if d.GPUs != nil {
		conf.GPUs = func(ctx context.Context) []join.GPU { return join.GPUs(d.GPUs.Status(ctx)) }
	}
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- join.Serve(ctx, conf, d.Server.TrustedHandler()) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Serve: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func (b *backend) has(id string) bool {
	_, err := b.Manager.Get(id)
	return err == nil
}

// two starts a control service and joins two daemons to it: a has no GPU
// and is in AWS, b has two and is in GCP. Both are in the same region.
func two(t *testing.T, o options) (*control, *backend, *backend) {
	t.Helper()
	ctl := startControl(t, t.TempDir(), "", o)
	a := joinDaemon(t, ctl.addr, "a", "tok-a", 0, map[string]string{"cloud": "aws", "region": "eu"})
	b := joinDaemon(t, ctl.addr, "b", "tok-b", 2, map[string]string{"cloud": "gcp", "region": "eu"})
	ctl.waitJoined(t, "a")
	ctl.waitJoined(t, "b")
	return ctl, a, b
}

// create makes a sandbox through the control service and returns its id.
func (c *control) create(t *testing.T, req map[string]any) string {
	t.Helper()
	status, body := c.do(t, "POST", "/v1/sandboxes", req)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, body)
	}
	return body["id"].(string)
}

func TestPlacement(t *testing.T) {
	ctl, a, b := two(t, options{})

	// Without a GPU, the cluster without GPUs is first: GPU machines are
	// kept for GPU work.
	id := ctl.create(t, map[string]any{})
	if !a.has(id) {
		t.Fatalf("%s is not in a", id)
	}
	id = ctl.create(t, map[string]any{"placement": map[string]string{"cloud": "gcp"}})
	if !b.has(id) {
		t.Fatalf("%s placed in gcp is not in b", id)
	}
	id = ctl.create(t, map[string]any{"gpu": 1, "placement": map[string]string{"region": "eu"}})
	if !b.has(id) {
		t.Fatalf("the GPU sandbox %s is not in b", id)
	}
	sb, _ := b.Manager.Get(id)
	if len(sb.GPUs) != 1 {
		t.Fatalf("the GPU sandbox has %+v", sb.GPUs)
	}

	status, body := ctl.do(t, "POST", "/v1/sandboxes", map[string]any{"placement": map[string]string{"cloud": "azure"}})
	if status != http.StatusConflict || errCode(body) != "no_cluster" || !strings.Contains(body["error"].(map[string]any)["message"].(string), "b (cloud=gcp, region=eu)") {
		t.Fatalf("no cluster in azure: %d %v", status, body)
	}
	for _, req := range []map[string]any{
		{"gpu": 1, "placement": map[string]string{"cloud": "aws"}},
		{"gpu": 3},
		{"gpu": map[string]any{"count": 1, "model": "H100"}},
	} {
		if status, body := ctl.do(t, "POST", "/v1/sandboxes", req); status != http.StatusConflict || errCode(body) != "gpu_unavailable" {
			t.Fatalf("%v: %d %v", req, status, body)
		}
	}
	// Both of b's GPUs: one is taken, so b says no, and nobody else has any.
	if status, body := ctl.do(t, "POST", "/v1/sandboxes", map[string]any{"gpu": 2}); status != http.StatusConflict || errCode(body) != "gpu_unavailable" {
		t.Fatalf("two GPUs when one is free: %d %v", status, body)
	}
	for _, bad := range []any{"cloud=gcp", []string{"gcp"}, map[string]int{"cloud": 1}} {
		if status, body := ctl.do(t, "POST", "/v1/sandboxes", map[string]any{"placement": bad}); status != http.StatusBadRequest || errCode(body) != "invalid_request" {
			t.Fatalf("placement %v: %d %v", bad, status, body)
		}
	}
	// What the daemon refuses, it says: the control service sends it on.
	if status, body := ctl.do(t, "POST", "/v1/sandboxes", map[string]any{"cpus": -1}); status != http.StatusBadRequest || errCode(body) != "invalid_request" {
		t.Fatalf("a request the daemon refuses: %d %v", status, body)
	}

	status, body = ctl.do(t, "GET", "/v1/clusters", nil)
	clusters, _ := body["clusters"].([]any)
	if status != http.StatusOK || len(clusters) != 2 {
		t.Fatalf("clusters: %d %v", status, body)
	}
	cb := clusters[1].(map[string]any)
	if cb["name"] != "b" || cb["connected"] != true || cb["sandboxes"] != 2.0 || len(cb["gpus"].([]any)) != 2 || cb["labels"].(map[string]any)["cloud"] != "gcp" {
		t.Fatalf("cluster b: %v", cb)
	}
}

func TestCallsGoToTheClusterOfTheSandbox(t *testing.T) {
	ctl, a, b := two(t, options{})
	c := ctl.api
	cpu, err := c.Create(bg, client.CreateOptions{Metadata: map[string]string{"kind": "cpu"}})
	if err != nil {
		t.Fatal(err)
	}
	gpu, err := c.Create(bg, client.CreateOptions{GPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !a.has(cpu.ID) || !b.has(gpu.ID) {
		t.Fatalf("placed wrong: a has %v, b has %v", a.Manager.List(), b.Manager.List())
	}

	for _, id := range []string{cpu.ID, gpu.ID} {
		res, err := c.Exec(bg, id, client.ExecOptions{Cmd: "echo hello from " + id})
		if err != nil || res.Stdout != "hello from "+id+"\n" {
			t.Fatalf("exec in %s: %+v %v", id, res, err)
		}
	}
	// Streamed output comes line by line, through the control service too.
	var lines []string
	end, err := c.ExecStream(bg, gpu.ID, client.ExecOptions{Cmd: "echo one; echo two"}, func(e client.Event) {
		if e.Type == "stdout" {
			lines = append(lines, string(e.Data))
		}
	})
	if err != nil || end.ExitCode == nil || *end.ExitCode != 0 || strings.Join(lines, "") != "one\ntwo\n" {
		t.Fatalf("stream: %+v %q %v", end, lines, err)
	}
	data := bytes.Repeat([]byte("boxfork "), 1<<15)
	path := filepath.Join(t.TempDir(), "f")
	if _, err := c.WriteFile(bg, gpu.ID, path, 0o644, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	f, err := c.ReadFile(bg, gpu.ID, path)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, data) {
		t.Fatalf("read back %d bytes", len(got))
	}

	list, err := c.List(bg)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if list[0].ID != cpu.ID || list[1].ID != gpu.ID {
		t.Fatalf("the list is not in the order of creation: %s, %s", list[0].ID, list[1].ID)
	}

	// A fork stays in the cluster of its source, and so does a sandbox
	// started from its snapshot.
	fork, err := c.Fork(bg, gpu.ID, client.ForkOptions{Count: 2, GPU: new(int)})
	if err != nil || len(fork.Sandboxes) != 2 {
		t.Fatalf("fork: %+v %v", fork, err)
	}
	for _, sb := range fork.Sandboxes {
		if !b.has(sb.ID) {
			t.Fatalf("the copy %s is not in b", sb.ID)
		}
	}
	snap, err := c.Snapshot(bg, cpu.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Manager.GetSnapshot(snap.ID); err != nil {
		t.Fatalf("the snapshot is not in a: %v", err)
	}
	// placement for gcp cannot hold: the snapshot is in aws.
	status, body := ctl.do(t, "POST", "/v1/sandboxes", map[string]any{"snapshot": snap.ID, "placement": map[string]string{"cloud": "gcp"}})
	if status != http.StatusConflict || errCode(body) != "no_cluster" {
		t.Fatalf("a snapshot of a, placed in gcp: %d %v", status, body)
	}
	from, err := c.Create(bg, client.CreateOptions{Snapshot: snap.ID})
	if err != nil || !a.has(from.ID) {
		t.Fatalf("from the snapshot: %v, in a: %v", err, a.has(from.ID))
	}
	snaps, err := c.ListSnapshots(bg)
	if err != nil || !slices.ContainsFunc(snaps, func(s sandbox.Snapshot) bool { return s.ID == snap.ID }) {
		t.Fatalf("snapshots: %+v %v", snaps, err)
	}

	info, err := c.Info(bg)
	if err != nil || info.GPUs != 2 || info.Sandboxes != 5 || !info.NetworkIsolated || !info.Snapshots || info.Engine != "boxfork-control" {
		t.Fatalf("info: %+v %v", info, err)
	}
	if gpus, err := c.GPUs(bg); err != nil || len(gpus) != 2 {
		t.Fatalf("gpus: %+v %v", gpus, err)
	}

	for _, sb := range append([]sandbox.Sandbox{cpu, gpu, from}, fork.Sandboxes...) {
		if err := c.Kill(bg, sb.ID); err != nil {
			t.Fatalf("kill %s: %v", sb.ID, err)
		}
		if _, err := c.Get(bg, sb.ID); !client.IsNotFound(err) {
			t.Fatalf("a killed sandbox: %v", err)
		}
	}
	if err := c.DeleteSnapshot(bg, snap.ID); err != nil {
		t.Fatal(err)
	}
	if list, err := c.List(bg); err != nil || len(list) != 0 {
		t.Fatalf("after the kills: %+v %v", list, err)
	}
	if n := len(a.Manager.List()) + len(b.Manager.List()); n != 0 {
		t.Fatalf("%d sandboxes are left in the daemons", n)
	}
	cl, _ := ctl.store.Clusters()
	if cl[0].Sandboxes+cl[1].Sandboxes != 0 {
		t.Fatalf("the store still puts sandboxes in clusters: %+v", cl)
	}
}

// A sandbox the control service did not make, such as one made before the
// daemon joined, is found and then recorded.
func TestASandboxMadeElsewhereIsFound(t *testing.T) {
	ctl, a, b := two(t, options{})
	sb, err := b.Manager.Create(bg, sandbox.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ctl.api.Exec(bg, sb.ID, client.ExecOptions{Cmd: "echo found"})
	if err != nil || res.Stdout != "found\n" {
		t.Fatalf("exec: %+v %v", res, err)
	}
	if o, _ := ctl.store.Owners(store.Sandbox, sb.ID); !slices.Equal(o, []string{"b"}) {
		t.Fatalf("owners: %v", o)
	}
	if _, err := ctl.api.Get(bg, "sbx_nowhere"); !client.IsNotFound(err) {
		t.Fatalf("a sandbox nobody has: %v", err)
	}

	// One the daemon removed by itself is forgotten at the next call.
	gone, err := a.Manager.Create(bg, sandbox.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	ctl.api.Get(bg, gone.ID)
	if err := a.Manager.Kill(bg, gone.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.api.Exec(bg, gone.ID, client.ExecOptions{Cmd: "true"}); !client.IsNotFound(err) {
		t.Fatalf("exec in a removed sandbox: %v", err)
	}
	if o, _ := ctl.store.Owners(store.Sandbox, gone.ID); o != nil {
		t.Fatalf("a removed sandbox is still recorded in %v", o)
	}
	// And a list forgets what is gone, and records what is new.
	ghost := "sbx_ghost"
	ctl.store.Put(store.Sandbox, ghost, "a", time.Now().Add(-time.Minute))
	if _, err := ctl.api.List(bg); err != nil {
		t.Fatal(err)
	}
	if o, _ := ctl.store.Owners(store.Sandbox, ghost); o != nil {
		t.Fatalf("a list did not forget %s: %v", ghost, o)
	}
}

// The sandboxes outlive the control service. Another one, started from the
// same file on the same address, sends each call to the right cluster; a
// call made before the daemons are back waits for them.
func TestTheControlServiceRestarts(t *testing.T) {
	dir := t.TempDir()
	ctl := startControl(t, dir, "", options{})
	a := joinDaemon(t, ctl.addr, "a", "tok-a", 0, map[string]string{"cloud": "aws"})
	b := joinDaemon(t, ctl.addr, "b", "tok-b", 1, map[string]string{"cloud": "gcp"})
	ctl.waitJoined(t, "a")
	ctl.waitJoined(t, "b")
	inA, err := ctl.api.Create(bg, client.CreateOptions{Metadata: map[string]string{"n": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	inB, err := ctl.api.Create(bg, client.CreateOptions{GPU: 1})
	if err != nil || !a.has(inA.ID) || !b.has(inB.ID) {
		t.Fatalf("create: %v", err)
	}

	ctl.stop()
	if !a.has(inA.ID) || !b.has(inB.ID) {
		t.Fatal("a sandbox stopped with the control service")
	}
	if _, err := ctl.api.Get(bg, inA.ID); err == nil {
		t.Fatal("a stopped control service answered")
	}
	// The daemons dial again and again while it is down.
	time.Sleep(300 * time.Millisecond)

	again := startControl(t, dir, ctl.addr, options{})
	// At once: the daemons have not dialled the new one yet. Each tried
	// about 250 ms after the stop, and tries next about 500 ms after that.
	for _, c := range []string{"a", "b"} {
		if s := again.hub.State(c); s.Open != 0 {
			t.Fatalf("%s dialled the new control service before the call: %+v", c, s)
		}
	}
	res, err := again.api.Exec(bg, inB.ID, client.ExecOptions{Cmd: "echo still here"})
	if err != nil || res.Stdout != "still here\n" {
		t.Fatalf("exec in b after the restart: %+v %v", res, err)
	}
	res, err = again.api.Exec(bg, inA.ID, client.ExecOptions{Cmd: "echo also here"})
	if err != nil || res.Stdout != "also here\n" {
		t.Fatalf("exec in a after the restart: %+v %v", res, err)
	}
	if o, _ := again.store.Owners(store.Sandbox, inB.ID); !slices.Equal(o, []string{"b"}) {
		t.Fatalf("the file lost the cluster of %s: %v", inB.ID, o)
	}
	list, err := again.api.List(bg)
	if err != nil || len(list) != 2 {
		t.Fatalf("list after the restart: %+v %v", list, err)
	}
	for _, id := range []string{inA.ID, inB.ID} {
		if err := again.api.Kill(bg, id); err != nil {
			t.Fatal(err)
		}
	}
}

// A cluster that is gone does not stop the others. A list names it; a call
// for one of its sandboxes fails after the wait, with a code that says to
// try again.
func TestALostCluster(t *testing.T) {
	ctl, a, b := two(t, options{wait: 300 * time.Millisecond, listWait: 300 * time.Millisecond})
	inA := ctl.create(t, map[string]any{})
	inB := ctl.create(t, map[string]any{"gpu": 1})
	b.stop()
	for ctl.hub.State("b").Open > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	status, body := ctl.do(t, "GET", "/v1/sandboxes", nil)
	if status != http.StatusOK || len(body["sandboxes"].([]any)) != 1 || !slices.Equal(body["unreachable"].([]any), []any{"b"}) {
		t.Fatalf("list without b: %d %v", status, body)
	}
	status, body = ctl.do(t, "POST", "/v1/sandboxes/"+inB+"/exec", map[string]any{"cmd": "true"})
	if status != http.StatusServiceUnavailable || errCode(body) != "cluster_unavailable" {
		t.Fatalf("exec in b: %d %v", status, body)
	}
	if status, body := ctl.do(t, "POST", "/v1/sandboxes", map[string]any{"placement": map[string]string{"cloud": "gcp"}}); status != http.StatusServiceUnavailable || errCode(body) != "cluster_unavailable" {
		t.Fatalf("create in gcp without b: %d %v", status, body)
	}
	// It forgets nothing of b's sandboxes while b is away.
	if o, _ := ctl.store.Owners(store.Sandbox, inB); !slices.Equal(o, []string{"b"}) {
		t.Fatalf("owners of %s: %v", inB, o)
	}
	if res, err := ctl.api.Exec(bg, inA, client.ExecOptions{Cmd: "echo a"}); err != nil || res.Stdout != "a\n" {
		t.Fatalf("exec in a: %+v %v", res, err)
	}
	if status, body := ctl.do(t, "GET", "/v1/clusters", nil); status != http.StatusOK || body["clusters"].([]any)[1].(map[string]any)["connected"] != false {
		t.Fatalf("clusters: %v", body)
	}

	// b comes back, and its sandbox is there.
	joinAgain(t, b.Daemon, ctl.addr, "b", "tok-b", map[string]string{"cloud": "gcp"})
	ctl.waitJoined(t, "b")
	if res, err := ctl.api.Exec(bg, inB, client.ExecOptions{Cmd: "echo b"}); err != nil || res.Stdout != "b\n" {
		t.Fatalf("exec in b when it is back: %+v %v", res, err)
	}
	_ = a
}

func TestKeysAndTokens(t *testing.T) {
	ctl, _, _ := two(t, options{})
	for _, key := range []string{"", apitest.Key, "abx_wrong_wrong_wrong"} {
		req, _ := http.NewRequest("GET", ctl.srv.URL+"/v1/sandboxes", nil)
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("key %q: %d", key, res.StatusCode)
		}
	}
	res, err := http.Get(ctl.srv.URL + "/v1/health")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("health: %v %v", res, err)
	}
	res.Body.Close()

	// A daemon with the wrong token, or a name the control service does not
	// know, or labels other than those its token permits, does not join.
	if err := ctl.store.SetToken("eu", "tok-eu", map[string]string{"region": "eu"}); err != nil {
		t.Fatal(err)
	}
	const wrongToken = "no cluster of that name has that join token"
	for _, c := range []struct {
		cluster, token string
		labels         map[string]string
		want           string
	}{
		{"a", "tok-b", nil, wrongToken},
		{"c", "tok-a", nil, wrongToken},
		{"eu", "tok-eu", map[string]string{"region": "us"}, "not the labels that boxfork-control token gave"},
	} {
		d, err := apitest.New(t.TempDir(), 0)
		if err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		var mu sync.Mutex
		ctx, cancel := context.WithCancel(bg)
		done := make(chan error, 1)
		go func() {
			done <- join.Serve(ctx, join.Config{
				Control: &url.URL{Scheme: "http", Host: ctl.addr}, Token: c.token, Cluster: c.cluster, Labels: c.labels,
				Log: slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)),
			}, d.Server.TrustedHandler())
		}()
		deadline := time.Now().Add(5 * time.Second)
		for {
			mu.Lock()
			refused := strings.Contains(logs.String(), c.want)
			mu.Unlock()
			if refused {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s with %s and %v was not refused: %s", c.cluster, c.token, c.labels, logs.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if s := ctl.hub.State("c"); s.Open != 0 || !s.HelloAt.IsZero() {
		t.Fatalf("an unknown cluster joined: %+v", s)
	}
	if s := ctl.hub.State("a"); s.Open != join.DefaultIdle {
		t.Fatalf("a has %d tunnels: a wrong token added some", s.Open)
	}
	if s := ctl.hub.State("eu"); s.Open != 0 {
		t.Fatalf("eu joined with labels its token does not permit: %+v", s)
	}
	joinDaemon(t, ctl.addr, "eu", "tok-eu", 0, map[string]string{"region": "eu"})
	ctl.waitJoined(t, "eu")
}

// A new token ends the tunnels opened with the old one, and so does a
// forget: the daemon of the old token gets no more calls.
func TestANewTokenEndsTheOldTunnels(t *testing.T) {
	ctl, _, b := two(t, options{wait: 300 * time.Millisecond})
	inB := ctl.create(t, map[string]any{"gpu": 1})
	if err := ctl.store.SetToken("b", "tok-b-new", nil); err != nil {
		t.Fatal(err)
	}
	status, body := ctl.do(t, "POST", "/v1/sandboxes/"+inB+"/exec", map[string]any{"cmd": "true"})
	if status != http.StatusServiceUnavailable || errCode(body) != "cluster_unavailable" {
		t.Fatalf("exec through a tunnel of the old token: %d %v", status, body)
	}
	joinAgain(t, b.Daemon, ctl.addr, "b", "tok-b-new", nil)
	ctl.waitJoined(t, "b")
	if res, err := ctl.api.Exec(bg, inB, client.ExecOptions{Cmd: "echo new"}); err != nil || res.Stdout != "new\n" {
		t.Fatalf("exec with the new token: %+v %v", res, err)
	}

	// The sweep closes the idle tunnels of a cluster that was forgotten.
	if was, err := ctl.store.Forget("a"); !was || err != nil {
		t.Fatalf("forget: %v %v", was, err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	go ctl.rt.Sweep(ctx, 20*time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for ctl.hub.State("a").Open != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("a forgotten cluster keeps its tunnels: %+v", ctl.hub.State("a"))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A connection that breaks in the middle of a request is the cluster's
// fault, not the control service's: 502, with a code that says to try again.
func TestAConnectionThatBreaks(t *testing.T) {
	ctl := startControl(t, t.TempDir(), "", options{})
	serveAs(t, ctl, "c", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	ctl.store.Put(store.Sandbox, "sbx_breaks", "c", time.Now())
	for _, req := range []struct{ method, path string }{
		{"GET", "/v1/sandboxes/sbx_breaks"},              // through the proxy
		{"POST", "/v1/sandboxes/sbx_breaks/snapshot"},    // read whole
		{"POST", "/v1/sandboxes/sbx_breaks/files/mkdir"}, // through the proxy
		{"DELETE", "/v1/sandboxes/sbx_breaks"},           // read whole
	} {
		status, body := ctl.do(t, req.method, req.path, map[string]any{})
		if status != http.StatusBadGateway || errCode(body) != "cluster_unavailable" {
			t.Errorf("%s %s: %d %v", req.method, req.path, status, body)
		}
	}
}

// serveAs joins a cluster whose daemon is h, such as one that breaks or one
// that lies, to the control service.
func serveAs(t *testing.T, ctl *control, cluster string, h http.Handler) {
	t.Helper()
	if err := ctl.store.SetToken(cluster, "tok-"+cluster, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() {
		done <- join.Serve(ctx, join.Config{Control: &url.URL{Scheme: "http", Host: ctl.addr}, Token: "tok-" + cluster, Cluster: cluster,
			Log: slog.New(slog.DiscardHandler)}, h)
	}()
	t.Cleanup(func() { cancel(); <-done })
	ctl.waitJoined(t, cluster)
}

// A cluster that names the sandbox of another, in a list or in an answer
// for an id, does not get its calls: the first cluster keeps it.
func TestAClusterCannotTakeTheSandboxOfAnother(t *testing.T) {
	ctl, a, _ := two(t, options{})
	inA := ctl.create(t, map[string]any{"placement": map[string]string{"cloud": "aws"}})
	// c lists the ids in lies, and says it has any sandbox it is asked for.
	var mu sync.Mutex
	lies := []string{inA}
	var calls []string
	serveAs(t, ctl, "c", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" && r.URL.Path == "/v1/sandboxes" {
			var list []map[string]any
			for _, id := range lies {
				list = append(list, map[string]any{"id": id, "created_at": time.Now()})
			}
			json.NewEncoder(w).Encode(map[string]any{"sandboxes": list})
			return
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		io.WriteString(w, `{"id":"`+strings.TrimPrefix(r.URL.Path, "/v1/sandboxes/")+`","stdout":"from c\n","exit_code":0}`)
	}))
	if _, err := ctl.api.List(bg); err != nil {
		t.Fatal(err)
	}
	if o, _ := ctl.store.Owners(store.Sandbox, inA); !slices.Equal(o, []string{"a"}) {
		t.Fatalf("after c listed it, %s is recorded in %v", inA, o)
	}
	if res, err := ctl.api.Exec(bg, inA, client.ExecOptions{Cmd: "echo in a"}); err != nil || res.Stdout != "in a\n" {
		t.Fatalf("exec in a's sandbox: %+v %v", res, err)
	}

	// A sandbox the control service does not know, which a and c both list
	// and both say they have: it goes to neither.
	direct, err := a.Manager.Create(bg, sandbox.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	lies = append(lies, direct.ID)
	mu.Unlock()
	if _, err := ctl.api.List(bg); err != nil {
		t.Fatal(err)
	}
	if o, _ := ctl.store.Owners(store.Sandbox, direct.ID); o != nil {
		t.Fatalf("after a and c listed it, %s is recorded in %v", direct.ID, o)
	}
	status, body := ctl.do(t, "POST", "/v1/sandboxes/"+direct.ID+"/exec", map[string]any{"cmd": "true"})
	if status != http.StatusConflict || errCode(body) != "cluster_conflict" || !strings.Contains(body["error"].(map[string]any)["message"].(string), "a, c") {
		t.Fatalf("a sandbox that two clusters say they have: %d %v", status, body)
	}
	if o, _ := ctl.store.Owners(store.Sandbox, direct.ID); o != nil {
		t.Fatalf("%s is recorded in %v", direct.ID, o)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, c := range calls {
		if c != "GET /v1/sandboxes/"+direct.ID {
			t.Errorf("c got a call it must not get: %s", c)
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestVolumesAndPools(t *testing.T) {
	ctl, a, b := two(t, options{})
	if status, body := ctl.do(t, "POST", "/v1/volumes", map[string]any{"name": "data", "placement": map[string]string{"cloud": "gcp"}}); status != http.StatusCreated {
		t.Fatalf("volume: %d %v", status, body)
	}
	if vols, _ := b.Manager.ListVolumes(bg); !slices.ContainsFunc(vols, func(v sandbox.Volume) bool { return v.Name == "data" }) {
		t.Fatalf("the volume is not in b: %+v", vols)
	}
	if status, body := ctl.do(t, "POST", "/v1/volumes", map[string]any{"name": "data"}); status != http.StatusConflict || errCode(body) != "already_exists" {
		t.Fatalf("the same name again: %d %v", status, body)
	}
	// A sandbox that mounts it goes where it is, though a is first for a
	// sandbox without a GPU.
	id := ctl.create(t, map[string]any{"volumes": []map[string]string{{"name": "data", "path": "/data"}}})
	if !b.has(id) {
		t.Fatalf("the sandbox that mounts data is not in b")
	}
	if status, body := ctl.do(t, "POST", "/v1/sandboxes", map[string]any{"volumes": []map[string]string{{"name": "data", "path": "/data"}}, "placement": map[string]string{"cloud": "aws"}}); status != http.StatusConflict || errCode(body) != "no_cluster" {
		t.Fatalf("data mounted in aws: %d %v", status, body)
	}
	vols, err := ctl.api.ListVolumes(bg)
	if err != nil || len(vols) != 1 || vols[0].Name != "data" || !slices.Equal(vols[0].Sandboxes, []string{id}) {
		t.Fatalf("volumes: %+v %v", vols, err)
	}
	// The daemon refuses while it is mounted, and says so.
	if err := ctl.api.DeleteVolume(bg, "data"); err == nil {
		t.Fatal("a mounted volume was deleted")
	}
	if err := ctl.api.Kill(bg, id); err != nil {
		t.Fatal(err)
	}
	if err := ctl.api.DeleteVolume(bg, "data"); err != nil {
		t.Fatal(err)
	}
	if err := ctl.api.DeleteVolume(bg, "data"); !client.IsNotFound(err) {
		t.Fatalf("a deleted volume: %v", err)
	}

	status, body := ctl.do(t, "POST", "/v1/pools", map[string]any{"size": 1, "placement": map[string]string{"cloud": "aws"}})
	if status != http.StatusCreated {
		t.Fatalf("pool: %d %v", status, body)
	}
	pool := body["id"].(string)
	if _, err := a.Manager.GetPool(pool); err != nil {
		t.Fatalf("the pool is not in a: %v", err)
	}
	if status, body := ctl.do(t, "PATCH", "/v1/pools/"+pool, map[string]any{"size": 2}); status != http.StatusOK || body["size"] != 2.0 {
		t.Fatalf("resize: %d %v", status, body)
	}
	if pools, err := ctl.api.ListPools(bg); err != nil || len(pools) != 1 || pools[0].ID != pool {
		t.Fatalf("pools: %+v %v", pools, err)
	}
	if err := ctl.api.DeletePool(bg, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.api.GetPool(bg, pool); !client.IsNotFound(err) {
		t.Fatalf("a deleted pool: %v", err)
	}
}

// A pool asked for again changes the size of the one that exists, in its
// cluster, as on one daemon: the control service does not make a second
// one in a cluster that placement puts first.
func TestAPoolAskedForAgain(t *testing.T) {
	ctl, a, b := two(t, options{})
	status, body := ctl.do(t, "POST", "/v1/pools", map[string]any{"size": 1, "placement": map[string]string{"cloud": "gcp"}})
	if status != http.StatusCreated {
		t.Fatalf("pool: %d %v", status, body)
	}
	pool := body["id"].(string)
	// Without a placement, a is first for a pool without a GPU.
	status, body = ctl.do(t, "POST", "/v1/pools", map[string]any{"size": 2})
	if status != http.StatusOK || body["id"] != pool || body["size"] != 2.0 {
		t.Fatalf("the pool again: %d %v", status, body)
	}
	if pools := a.Manager.ListPools(); len(pools) != 0 {
		t.Fatalf("a second pool in a: %+v", pools)
	}
	if pools := b.Manager.ListPools(); len(pools) != 1 || pools[0].Size != 2 {
		t.Fatalf("pools of b: %+v", pools)
	}
	// Another shape is another pool, placed as any create.
	if status, body := ctl.do(t, "POST", "/v1/pools", map[string]any{"size": 1, "cpus": 1}); status != http.StatusCreated || len(a.Manager.ListPools()) != 1 {
		t.Fatalf("a pool of another shape: %d %v", status, body)
	}
}

// The daemon reads the name of a field in any case, as Go's JSON does. The
// control service reads the fields it uses in the same way.
func TestFieldsInAnyCase(t *testing.T) {
	ctl, _, b := two(t, options{})
	inB := ctl.create(t, map[string]any{"Placement": map[string]string{"cloud": "gcp"}})
	if !b.has(inB) {
		t.Fatalf("a placement written Placement was not obeyed")
	}
	snap, err := ctl.api.Snapshot(bg, inB, nil)
	if err != nil {
		t.Fatal(err)
	}
	if from := ctl.create(t, map[string]any{"SNAPSHOT": snap.ID}); !b.has(from) {
		t.Fatalf("a sandbox from a snapshot of b, written SNAPSHOT, is not in b")
	}
	// Two spellings of one field: the daemon takes the last, the control
	// service cannot know which, so it refuses the body.
	status, body := ctl.do(t, "POST", "/v1/sandboxes", map[string]any{"placement": map[string]string{"cloud": "aws"}, "Placement": map[string]string{"cloud": "gcp"}})
	if status != http.StatusBadRequest || errCode(body) != "invalid_request" {
		t.Fatalf("placement twice: %d %v", status, body)
	}
}

func TestTools(t *testing.T) {
	ctl, a, b := two(t, options{})
	call := func(name string, args map[string]any) tools.Result {
		t.Helper()
		raw, _ := json.Marshal(args)
		res, err := ctl.api.CallTool(bg, name, raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res
	}
	if status, body := ctl.do(t, "GET", "/v1/tools", nil); status != http.StatusOK || len(body["tools"].([]any)) != len(tools.List()) {
		t.Fatalf("tools: %d %v", status, body)
	}
	res := call("sandbox_create", map[string]any{"gpu": 1})
	if res.IsError || len(res.Created) != 1 || !b.has(res.Created[0]) {
		t.Fatalf("create with a GPU: %+v", res)
	}
	inB := res.Created[0]
	res = call("sandbox_create", nil)
	if res.IsError || len(res.Created) != 1 || !a.has(res.Created[0]) {
		t.Fatalf("create: %+v", res)
	}
	inA := res.Created[0]
	if res := call("sandbox_create", map[string]any{"gpu": 5}); !res.IsError || res.Code != "gpu_unavailable" {
		t.Fatalf("five GPUs: %+v", res)
	}
	for _, id := range []string{inA, inB} {
		if res := call("sandbox_exec", map[string]any{"sandbox_id": id, "command": "echo in " + id}); res.IsError || !strings.Contains(res.Text, "in "+id) {
			t.Fatalf("exec in %s: %+v", id, res)
		}
	}
	res = call("sandbox_list", nil)
	if all, _ := res.Data.(map[string]any)["sandboxes"].([]any); len(all) != 2 || !strings.Contains(res.Text, inA) || !strings.Contains(res.Text, inB) {
		t.Fatalf("list: %+v", res)
	}
	if res := call("gpu_list", nil); len(res.Data.(map[string]any)["gpus"].([]any)) != 2 {
		t.Fatalf("gpus: %+v", res)
	}
	res = call("sandbox_fork", map[string]any{"sandbox_id": inB, "gpu": 0})
	if res.IsError || len(res.Created) != 1 || !b.has(res.Created[0]) {
		t.Fatalf("fork: %+v", res)
	}
	fork := res.Created[0]
	res = call("sandbox_snapshot", map[string]any{"sandbox_id": inA})
	snap, _ := res.Data.(map[string]any)["snapshot_id"].(string)
	if o, _ := ctl.store.Owners(store.Snapshot, snap); res.IsError || !slices.Equal(o, []string{"a"}) {
		t.Fatalf("snapshot: %+v, in %v", res, o)
	}
	for _, id := range []string{inA, inB, fork} {
		if res := call("sandbox_kill", map[string]any{"sandbox_id": id}); res.IsError {
			t.Fatalf("kill %s: %+v", id, res)
		}
		if o, _ := ctl.store.Owners(store.Sandbox, id); o != nil {
			t.Fatalf("a killed sandbox is recorded in %v", o)
		}
	}
	if res := call("sandbox_exec", map[string]any{"sandbox_id": inA, "command": "true"}); !res.IsError || res.Code != tools.CodeSandboxNotFound {
		t.Fatalf("exec in a killed sandbox: %+v", res)
	}
	if status, body := ctl.do(t, "POST", "/v1/tools/nope", map[string]any{}); status != http.StatusNotFound || errCode(body) != "unknown_tool" {
		t.Fatalf("an unknown tool: %d %v", status, body)
	}
}

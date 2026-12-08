package engine

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI is a stand-in Docker Engine API on a unix socket. It records what
// the driver sends so tests can check the requests an engine would receive.
type fakeAPI struct {
	t  *testing.T
	mu sync.Mutex

	product string // what /version calls the engine; empty means no such page
	// network is the options of the sandbox network; nil until it exists.
	network             map[string]string
	dropsNetworkOptions bool            // as Podman does with options it does not know
	images              map[string]bool // refs present locally
	pullErr             string
	pulls               []string
	created             map[string]any
	createName          string
	archive             []byte
	execBody            map[string]any
	// execResizes are the sizes the driver asked for, each as "hxw".
	execResizes []string
	// execResizeFails makes the engine refuse each resize of an exec, as it
	// does while the process has not started yet.
	execResizeFails bool
	// execRunning is whether exec inspect still reports the process running.
	// It counts down: the first inspect while it is above zero says running.
	execRunning int
	requests    []string
	// volumes are the engine's volumes by name, with their labels, and
	// volumeInUse names one a container has mounted.
	volumes     map[string]map[string]string
	volumeInUse string
	// ignoresFilters makes the volume list ignore its label filter.
	ignoresFilters bool
	// ipam is the sandbox network's address configuration, as the engine
	// reports it.
	ipam []map[string]string
}

func startFakeAPI(t *testing.T) (*fakeAPI, *Docker) {
	t.Helper()
	// Unix socket paths are short on macOS; the test's temp dir is too deep.
	dir, err := os.MkdirTemp("/tmp", "abx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeAPI{t: t, images: map[string]bool{}}
	srv := &http.Server{Handler: f}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	d, err := NewDocker("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	return f, d
}

func (f *fakeAPI) fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

func muxFrame(typ byte, p []byte) []byte {
	h := make([]byte, 8)
	h[0] = typ
	binary.BigEndian.PutUint32(h[4:], uint32(len(p)))
	return append(h, p...)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	f.mu.Unlock()
	p := r.URL.Path
	switch {
	case p == "/version":
		f.mu.Lock()
		product := f.product
		f.mu.Unlock()
		if product == "" {
			f.fail(w, 404, "page not found")
			return
		}
		fmt.Fprintf(w, `{"Version":"1","Components":[{"Name":%q},{"Name":"Conmon"}]}`, product)

	case p == "/info":
		io.WriteString(w, `{"Name":"fake","ServerVersion":"29.1.0","Architecture":"aarch64","OSType":"linux",
			"DefaultRuntime":"runc","Runtimes":{"runc":{},"runsc":{"path":"/usr/bin/runsc"}},
			"DiscoveredDevices":[{"Source":"cdi","ID":"nvidia.com/gpu=0"},{"Source":"other","ID":"x"}]}`)

	case strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json"):
		// Like a real engine, a reference without a tag means :latest.
		name, tag := splitRef(strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json"))
		ref := name + ":" + tag
		f.mu.Lock()
		present := f.images[ref]
		f.mu.Unlock()
		if !present {
			f.fail(w, 404, "No such image: "+ref)
			return
		}
		io.WriteString(w, `{"Id":"sha256:abc","Architecture":"arm64","Os":"linux"}`)

	case p == "/images/create":
		q := r.URL.Query()
		ref := q.Get("fromImage") + ":" + q.Get("tag")
		f.mu.Lock()
		f.pulls = append(f.pulls, ref)
		pullErr := f.pullErr
		if pullErr == "" {
			f.images[ref] = true
		}
		f.mu.Unlock()
		io.WriteString(w, `{"status":"Pulling from library"}`+"\n")
		if pullErr != "" {
			io.WriteString(w, `{"error":"`+pullErr+`"}`+"\n")
		}

	case strings.HasPrefix(p, "/images/") && r.Method == "DELETE":
		switch strings.TrimPrefix(p, "/images/") {
		case "busy:1":
			f.fail(w, 409, "conflict: image is being used by running container")
		case "gone:1":
			f.fail(w, 404, "No such image")
		default:
			io.WriteString(w, `[]`)
		}

	case p == "/containers/create":
		f.mu.Lock()
		f.createName = r.URL.Query().Get("name")
		json.NewDecoder(r.Body).Decode(&f.created)
		f.mu.Unlock()
		w.WriteHeader(201)
		io.WriteString(w, `{"Id":"c1"}`)

	case p == "/containers/c1/archive" && r.Method == "PUT":
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.archive = b
		f.mu.Unlock()

	case p == "/containers/c1/start", p == "/containers/c1/pause", p == "/containers/c1/unpause":
		w.WriteHeader(204)

	case p == "/containers/c1/kill" && r.Method == "POST" && r.URL.Query().Get("signal") == "KILL":
		w.WriteHeader(204)

	case p == "/containers/c1/json":
		io.WriteString(w, `{"Id":"c1","Name":"/boxfork-s1","Config":{"Labels":{"boxfork.id":"s1"}},"HostConfig":{"Runtime":"runsc"},"State":{"Running":true,"Paused":true,"OOMKilled":false,"ExitCode":0}}`)

	case p == "/containers/json":
		if got := r.URL.Query().Get("filters"); got != `{"label":["boxfork.managed=true"]}` {
			f.fail(w, 400, "unexpected filters "+got)
			return
		}
		// The last three are what an engine that ignored the filter would
		// also return: containers that are not boxfork's.
		io.WriteString(w, `[{"Id":"c1","Names":["/boxfork-s1"],"Labels":{"boxfork.managed":"true","boxfork.id":"s1"},"State":"running"},
			{"Id":"c2","Labels":{"boxfork.managed":"true","boxfork.id":"s2"},"State":"paused"},
			{"Id":"c3","Labels":{"boxfork.managed":"true","boxfork.id":"s3"},"State":"exited"},
			{"Id":"other1","Labels":{"app":"db"},"State":"running"},
			{"Id":"other2","Labels":null,"State":"running"},
			{"Id":"other3","Labels":{"boxfork.managed":"false"},"State":"running"}]`)

	case strings.HasPrefix(p, "/containers/") && r.Method == "DELETE":
		if p == "/containers/c1" {
			w.WriteHeader(204)
			return
		}
		f.fail(w, 404, "No such container")

	case p == "/commit":
		q := r.URL.Query()
		if q.Get("container") != "c1" || q.Get("pause") != "true" {
			f.fail(w, 400, "bad commit "+r.URL.RawQuery)
			return
		}
		f.mu.Lock()
		f.images[q.Get("repo")+":"+q.Get("tag")] = true
		f.mu.Unlock()
		w.WriteHeader(201)
		io.WriteString(w, `{"Id":"sha256:snap"}`)

	case p == "/volumes/create":
		var body struct {
			Name   string
			Labels map[string]string
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.volumes == nil {
			f.volumes = map[string]map[string]string{}
		}
		// As the real engine: a name it has is answered with the volume that
		// is there, and the labels sent are dropped.
		if _, ok := f.volumes[body.Name]; !ok {
			f.volumes[body.Name] = body.Labels
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"Name": body.Name, "Labels": f.volumes[body.Name], "CreatedAt": "2026-12-05T10:00:00.123456789Z"})
	case p == "/volumes" && r.Method == "GET":
		var filters map[string][]string
		json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
		key, val, _ := strings.Cut(strings.Join(filters["label"], ""), "=")
		f.mu.Lock()
		defer f.mu.Unlock()
		list := []any{}
		for name, labels := range f.volumes {
			if f.ignoresFilters || labels[key] == val {
				list = append(list, map[string]any{"Name": name, "Labels": labels, "CreatedAt": "2026-12-05T10:00:00Z"})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"Volumes": list})
	case strings.HasPrefix(p, "/volumes/"):
		name := strings.TrimPrefix(p, "/volumes/")
		f.mu.Lock()
		defer f.mu.Unlock()
		labels, ok := f.volumes[name]
		switch {
		case !ok:
			f.fail(w, 404, "get "+name+": no such volume")
		case r.Method == "DELETE" && name == f.volumeInUse:
			f.fail(w, 409, "remove "+name+": volume is in use - [c1]")
		case r.Method == "DELETE":
			delete(f.volumes, name)
			w.WriteHeader(204)
		default:
			json.NewEncoder(w).Encode(map[string]any{"Name": name, "Labels": labels, "CreatedAt": "2026-12-05T10:00:00Z"})
		}

	case p == "/networks/boxfork":
		f.mu.Lock()
		opts, ok := f.network, f.network != nil
		f.mu.Unlock()
		if !ok {
			f.fail(w, 404, "network boxfork not found")
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"Name": "boxfork", "Options": opts, "IPAM": map[string]any{"Config": f.ipam}})
	case p == "/networks/create":
		var body struct {
			Name    string
			Options map[string]string
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.Name != "boxfork" || body.Options["com.docker.network.bridge.enable_icc"] != "false" {
			f.fail(w, 400, "bad network request")
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.network != nil {
			f.fail(w, 409, "network with name boxfork already exists")
			return
		}
		f.network = map[string]string{}
		if !f.dropsNetworkOptions {
			f.network = body.Options
		}
		w.WriteHeader(201)
		io.WriteString(w, `{"Id":"n1"}`)

	case p == "/containers/c1/exec":
		f.mu.Lock()
		json.NewDecoder(r.Body).Decode(&f.execBody)
		f.mu.Unlock()
		w.WriteHeader(201)
		io.WriteString(w, `{"Id":"e1"}`)
	case p == "/containers/dead/exec":
		f.fail(w, 409, "container dead is not running")

	case p == "/exec/e1/resize" && r.Method == "POST":
		q := r.URL.Query()
		f.mu.Lock()
		f.execResizes = append(f.execResizes, q.Get("h")+"x"+q.Get("w"))
		refuse := f.execResizeFails
		f.mu.Unlock()
		if refuse {
			f.fail(w, 409, "exec e1 is not running")
			return
		}
		w.WriteHeader(200)

	case p == "/exec/e1/json":
		f.mu.Lock()
		running := f.execRunning > 0
		if running {
			f.execRunning--
		}
		f.mu.Unlock()
		// A process that still runs has no exit code yet, as the engine has it.
		if running {
			io.WriteString(w, `{"ID":"e1","Running":true}`)
			return
		}
		io.WriteString(w, `{"ID":"e1","Running":false,"ExitCode":7}`)

	case p == "/exec/e1/start":
		if r.Header.Get("Upgrade") != "tcp" {
			f.fail(w, 400, "no upgrade requested")
			return
		}
		// A real engine reads the start options before taking over the stream.
		io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		tty := f.execBody["Tty"] == true
		f.mu.Unlock()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			f.t.Error(err)
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		if tty {
			// With a terminal the engine sends the bytes as they are: no
			// header says which output they came from.
			rw.WriteString("$ ")
			rw.Flush()
			raw := make([]byte, 4096)
			for {
				n, err := rw.Read(raw)
				if n > 0 {
					rw.Write(raw[:n])
					rw.Flush()
				}
				if err != nil {
					return
				}
			}
		}
		// A stderr chunk first, then echo stdin back as stdout, with one
		// reply deliberately split across two frames.
		rw.Write(muxFrame(2, []byte("warning: from stderr\n")))
		rw.Flush()
		buf := make([]byte, 4096)
		for {
			n, err := rw.Read(buf)
			if n > 0 {
				half := n / 2
				rw.Write(muxFrame(1, buf[:half]))
				rw.Write(muxFrame(1, buf[half:n]))
				rw.Flush()
			}
			if err != nil {
				return
			}
		}

	default:
		f.fail(w, 404, "page not found: "+p)
	}
}

func TestNewDockerAddress(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.1:2375")
	d, err := NewDocker("")
	if err != nil || d.network != "tcp" || d.address != "10.0.0.1:2375" {
		t.Fatalf("from env: %+v %v", d, err)
	}
	d, _ = NewDocker("unix:///run/x.sock")
	if d.network != "unix" || d.address != "/run/x.sock" {
		t.Fatalf("explicit: %+v", d)
	}
	t.Setenv("DOCKER_HOST", "")
	d, _ = NewDocker("")
	if d.address != "/var/run/docker.sock" {
		t.Fatalf("default: %+v", d)
	}
	if _, err := NewDocker("ssh://host"); err == nil {
		t.Fatal("unsupported scheme accepted")
	}
}

func TestSplitRef(t *testing.T) {
	cases := map[string][2]string{
		"ubuntu":                              {"ubuntu", "latest"},
		"ubuntu:24.04":                        {"ubuntu", "24.04"},
		"ghcr.io/org/img":                     {"ghcr.io/org/img", "latest"},
		"localhost:5000/img":                  {"localhost:5000/img", "latest"},
		"localhost:5000/img:v2":               {"localhost:5000/img", "v2"},
		"img@sha256:abcd":                     {"img", "sha256:abcd"},
		"localhost:5000/org/img@sha256:abcd1": {"localhost:5000/org/img", "sha256:abcd1"},
	}
	for ref, want := range cases {
		if name, tag := splitRef(ref); name != want[0] || tag != want[1] {
			t.Errorf("splitRef(%q) = %q, %q; want %q, %q", ref, name, tag, want[0], want[1])
		}
	}
}

func TestInfo(t *testing.T) {
	f, d := startFakeAPI(t)
	info, err := d.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// An engine without a version page is taken to be Docker.
	if info.Version != "29.1.0" || info.Arch != "aarch64" || info.DefaultRuntime != "runc" || info.Product != "docker" {
		t.Fatalf("info = %+v", info)
	}
	for product, want := range map[string]string{"Engine": "docker", "Podman Engine": "podman"} {
		f.mu.Lock()
		f.product = product
		f.mu.Unlock()
		if got, err := d.Info(context.Background()); err != nil || got.Product != want {
			t.Fatalf("component %q: product %q, %v; want %q", product, got.Product, err, want)
		}
	}
	if !info.HasRuntime("runsc") || info.HasRuntime("kata") {
		t.Fatalf("runtimes = %v", info.Runtimes)
	}
	if !reflect.DeepEqual(info.CDIDevices, []string{"nvidia.com/gpu=0"}) {
		t.Fatalf("cdi devices = %v", info.CDIDevices)
	}
}

func TestEnsureImagePullsOnlyWhenMissing(t *testing.T) {
	f, d := startFakeAPI(t)
	ctx := context.Background()
	f.images["local:1"] = true

	img, err := d.EnsureImage(ctx, "local:1")
	if err != nil || img.Arch != "arm64" || len(f.pulls) != 0 {
		t.Fatalf("local image: %+v %v pulls=%v", img, err, f.pulls)
	}
	// No tag given: the pull must still name one, or the engine pulls them all.
	if _, err := d.EnsureImage(ctx, "ghcr.io/org/tool"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.pulls, []string{"ghcr.io/org/tool:latest"}) {
		t.Fatalf("pulls = %v", f.pulls)
	}
}

func TestEnsureImageReportsAPullThatFailsMidStream(t *testing.T) {
	f, d := startFakeAPI(t)
	f.pullErr = "manifest unknown"
	_, err := d.EnsureImage(context.Background(), "nope:1")
	if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateSendsLimitsHardeningAndGPUs(t *testing.T) {
	f, d := startFakeAPI(t)
	id, err := d.Create(context.Background(), CreateSpec{
		Name: "boxfork-s1", Image: "ubuntu:24.04",
		Entrypoint: []string{"/.boxfork/guest", "init"},
		Env:        map[string]string{"B": "2", "A": "1"},
		Labels:     map[string]string{"boxfork.id": "s1"},
		CPUs:       1.5, MemoryMB: 2048, ShmMB: 512, PidsLimit: 4096,
		Runtime: "runsc", Network: "boxfork",
		GPU: &GPURequest{Driver: "nvidia", DeviceIDs: []string{"GPU-aaaa", "GPU-bbbb"}},
	})
	if err != nil || id != "c1" || f.createName != "boxfork-s1" {
		t.Fatalf("id=%q name=%q err=%v", id, f.createName, err)
	}
	want := map[string]any{
		"Image":      "ubuntu:24.04",
		"Entrypoint": []any{"/.boxfork/guest", "init"},
		"Cmd":        []any{},
		"Env":        []any{"A=1", "B=2"},
		"Labels":     map[string]any{"boxfork.id": "s1"},
		"HostConfig": map[string]any{
			"SecurityOpt": []any{"no-new-privileges"},
			"CapDrop":     []any{"NET_RAW", "MKNOD", "AUDIT_WRITE"},
			"NanoCpus":    float64(1_500_000_000),
			"Memory":      float64(2048 << 20),
			"MemorySwap":  float64(2048 << 20),
			"ShmSize":     float64(512 << 20),
			"PidsLimit":   float64(4096),
			"Runtime":     "runsc",
			"NetworkMode": "boxfork",
			"DeviceRequests": []any{map[string]any{
				"Driver":       "nvidia",
				"DeviceIDs":    []any{"GPU-aaaa", "GPU-bbbb"},
				"Capabilities": []any{[]any{"gpu"}},
			}},
		},
	}
	if !reflect.DeepEqual(f.created, want) {
		got, _ := json.MarshalIndent(f.created, "", " ")
		t.Fatalf("create body:\n%s", got)
	}
}

func TestCreateWithCDIAndWithoutOptionalSettings(t *testing.T) {
	f, d := startFakeAPI(t)
	ctx := context.Background()
	d.Create(ctx, CreateSpec{Image: "x", GPU: &GPURequest{Driver: "cdi", DeviceIDs: []string{"nvidia.com/gpu=0"}}})
	host := f.created["HostConfig"].(map[string]any)
	wantReq := []any{map[string]any{"Driver": "cdi", "DeviceIDs": []any{"nvidia.com/gpu=0"}}}
	if !reflect.DeepEqual(host["DeviceRequests"], wantReq) {
		t.Fatalf("cdi request = %v", host["DeviceRequests"])
	}

	d.Create(ctx, CreateSpec{Image: "x"})
	host = f.created["HostConfig"].(map[string]any)
	for _, key := range []string{"DeviceRequests", "Runtime", "NetworkMode", "NanoCpus", "Memory", "ShmSize", "PidsLimit"} {
		if _, set := host[key]; set {
			t.Errorf("%s sent for a spec that did not ask for it", key)
		}
	}
	if len(host["CapDrop"].([]any)) == 0 || len(host["SecurityOpt"].([]any)) == 0 {
		t.Fatal("hardening missing from a default create")
	}
}

func TestCopyInBuildsATarWithParentDirectories(t *testing.T) {
	f, d := startFakeAPI(t)
	err := d.CopyIn(context.Background(), "c1", []File{
		{Path: "/.boxfork/guest", Mode: 0o755, Data: []byte("binary")},
		{Path: "/.boxfork/etc/conf", Mode: 0o600, Data: []byte("c")},
	})
	if err != nil {
		t.Fatal(err)
	}
	type ent struct {
		name string
		mode int64
		body string
	}
	var got []ent
	tr := tar.NewReader(bytes.NewReader(f.archive))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got = append(got, ent{h.Name, h.Mode, string(b)})
	}
	want := []ent{
		{".boxfork/", 0o755, ""},
		{".boxfork/guest", 0o755, "binary"},
		{".boxfork/etc/", 0o755, ""},
		{".boxfork/etc/conf", 0o600, "c"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tar = %+v", got)
	}
}

func TestExecStreamsStdoutAndKeepsStderrAside(t *testing.T) {
	f, d := startFakeAPI(t)
	s, err := d.Exec(context.Background(), "c1", ExecSpec{
		Argv: []string{"/.boxfork/guest", "run"}, Env: []string{"K=V"}, User: "1000", WorkingDir: "/work",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wantBody := map[string]any{
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": false,
		"Cmd": []any{"/.boxfork/guest", "run"}, "Env": []any{"K=V"}, "User": "1000", "WorkingDir": "/work",
	}
	if !reflect.DeepEqual(f.execBody, wantBody) {
		t.Fatalf("exec body = %v", f.execBody)
	}

	for _, msg := range []string{"hello world", "second message"} {
		if _, err := io.WriteString(s.Stdin, msg); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(s.Stdout, got); err != nil || string(got) != msg {
			t.Fatalf("echo = %q, %v", got, err)
		}
	}
	if s.Stderr() != "warning: from stderr" {
		t.Fatalf("stderr = %q", s.Stderr())
	}
}

// A terminal has one stream in each direction, with no header on the bytes,
// a size that can change, and an exit status the engine keeps for the exec.
func TestExecTTYAsksForATerminalAndReadsItRaw(t *testing.T) {
	f, d := startFakeAPI(t)
	// The engine says the process still runs the first two times it is asked.
	f.mu.Lock()
	f.execRunning = 2
	f.mu.Unlock()
	s, err := d.ExecTTY(context.Background(), "c1", ExecSpec{
		Argv: []string{"/bin/bash"}, Env: []string{"TERM=xterm"}, WorkingDir: "/work",
	}, 100, 40)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wantBody := map[string]any{
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": true,
		"Cmd": []any{"/bin/bash"}, "Env": []any{"TERM=xterm"}, "User": "", "WorkingDir": "/work",
		"ConsoleSize": []any{float64(40), float64(100)},
	}
	if !reflect.DeepEqual(f.execBody, wantBody) {
		t.Fatalf("exec body = %v, want %v", f.execBody, wantBody)
	}

	// The first bytes are what the terminal shows, not a multiplexed frame.
	got := make([]byte, 2)
	if _, err := io.ReadFull(s.Stdout, got); err != nil || string(got) != "$ " {
		t.Fatalf("first output = %q, %v; want %q", got, err, "$ ")
	}
	if _, err := io.WriteString(s.Stdin, "echo hi\r"); err != nil {
		t.Fatal(err)
	}
	back := make([]byte, len("echo hi\r"))
	if _, err := io.ReadFull(s.Stdout, back); err != nil || string(back) != "echo hi\r" {
		t.Fatalf("echo = %q, %v", back, err)
	}
	if s.Stderr() != "" {
		t.Fatalf("stderr = %q, want nothing: a terminal joins the two outputs", s.Stderr())
	}

	if err := s.Resize(context.Background(), 120, 48); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	resizes := append([]string(nil), f.execResizes...)
	f.mu.Unlock()
	// The first is the size of the new terminal, which the engine does not
	// take from the exec alone; the second is the change.
	if !reflect.DeepEqual(resizes, []string{"40x100", "48x120"}) {
		t.Fatalf("resizes = %v, want [40x100 48x120] as h then w", resizes)
	}

	// Wait keeps asking while the process runs, and gives its exit code.
	code, err := s.Wait(context.Background())
	if err != nil || code != 7 {
		t.Fatalf("wait = %d, %v; want 7", code, err)
	}
}

func TestErrorsAreMappedToSentinels(t *testing.T) {
	_, d := startFakeAPI(t)
	ctx := context.Background()

	_, err := d.Exec(ctx, "dead", ExecSpec{Argv: []string{"x"}})
	var api *APIError
	if !errors.As(err, &api) || api.Status != 409 || !strings.Contains(err.Error(), "is not running") {
		t.Fatalf("exec on a stopped container: %v", err)
	}
	if _, err := d.Inspect(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inspect missing: %v", err)
	}
	if err := d.Remove(ctx, "missing"); err != nil {
		t.Fatalf("removing a container that is already gone: %v", err)
	}
	if err := d.Remove(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveImage(ctx, "gone:1"); err != nil {
		t.Fatalf("removing an image that is already gone: %v", err)
	}
	if err := d.RemoveImage(ctx, "busy:1"); !errors.Is(err, ErrInUse) {
		t.Fatalf("removing an image in use: %v", err)
	}
}

func TestListInspectCommitAndNetwork(t *testing.T) {
	f, d := startFakeAPI(t)
	ctx := context.Background()

	list, err := d.List(ctx, "boxfork.managed=true")
	if err != nil || len(list) != 3 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	for _, c := range list {
		if strings.HasPrefix(c.ID, "other") {
			t.Fatalf("a container without the label was returned: %+v", c)
		}
	}
	if !list[0].Running || list[0].Paused || !list[1].Running || !list[1].Paused || list[2].Running {
		t.Fatalf("states = %+v", list)
	}
	c, err := d.Inspect(ctx, "c1")
	if err != nil || !c.Running || !c.Paused || c.Labels["boxfork.id"] != "s1" || c.Runtime != "runsc" {
		t.Fatalf("inspect = %+v, %v", c, err)
	}
	if err := d.Commit(ctx, "c1", "boxfork-snapshot:abc"); err != nil {
		t.Fatal(err)
	}
	if !f.images["boxfork-snapshot:abc"] {
		t.Fatalf("commit did not create the image: %v", f.images)
	}
	// Created with the setting, and found with it the second time.
	for i := 0; i < 2; i++ {
		if isolated, err := d.EnsureNetwork(ctx, "boxfork"); err != nil || !isolated {
			t.Fatalf("call %d: isolated=%v, %v", i, isolated, err)
		}
	}
	for _, call := range []func() error{
		func() error { return d.Start(ctx, "c1") },
		func() error { return d.Pause(ctx, "c1") },
		func() error { return d.Unpause(ctx, "c1") },
		// SIGKILL: a reset stops every process of a container it could
		// not remove.
		func() error { return d.Kill(ctx, "c1") },
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnreachableEngineSaysSo(t *testing.T) {
	d, _ := NewDocker("unix:///nonexistent/boxfork.sock")
	_, err := d.Info(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cannot reach the container engine") {
		t.Fatalf("err = %v", err)
	}
}

func TestANetworkThatDoesNotIsolateIsReported(t *testing.T) {
	ctx := context.Background()

	// An engine that creates the network but drops the setting.
	f, d := startFakeAPI(t)
	f.dropsNetworkOptions = true
	for i := 0; i < 2; i++ {
		if isolated, err := d.EnsureNetwork(ctx, "boxfork"); err != nil || isolated {
			t.Fatalf("dropped setting, call %d: isolated=%v, %v", i, isolated, err)
		}
	}

	// A network of that name that somebody else made, without the setting.
	f, d = startFakeAPI(t)
	f.network = map[string]string{"com.docker.network.bridge.enable_icc": "true"}
	if isolated, err := d.EnsureNetwork(ctx, "boxfork"); err != nil || isolated {
		t.Fatalf("existing open network: isolated=%v, %v", isolated, err)
	}
}

// A snapshot is on this machine or nowhere: looking for it must never turn
// into a pull from a registry.
func TestLocalImageNeverPulls(t *testing.T) {
	f, d := startFakeAPI(t)
	f.images["ubuntu:24.04"] = true
	ctx := context.Background()
	if img, err := d.LocalImage(ctx, "ubuntu:24.04"); err != nil || img.Arch != "arm64" {
		t.Fatalf("an image that is here: %+v, %v", img, err)
	}
	if _, err := d.LocalImage(ctx, "boxfork-snapshot:gone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an image that is not here: %v", err)
	}
	if len(f.pulls) != 0 {
		t.Fatalf("a pull was attempted: %v", f.pulls)
	}
}

func TestCreateSendsMountsAsVolumesNeverAsHostPaths(t *testing.T) {
	f, d := startFakeAPI(t)
	_, err := d.Create(context.Background(), CreateSpec{
		Name: "boxfork-s1", Image: "ubuntu:24.04",
		Mounts: []Mount{{Volume: "boxfork-vol-data", Path: "/data"}, {Volume: "boxfork-vol-models", Path: "/models", ReadOnly: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	host := f.created["HostConfig"].(map[string]any)
	want := []any{
		map[string]any{"Type": "volume", "Source": "boxfork-vol-data", "Target": "/data", "ReadOnly": false, "VolumeOptions": map[string]any{"NoCopy": true}},
		map[string]any{"Type": "volume", "Source": "boxfork-vol-models", "Target": "/models", "ReadOnly": true, "VolumeOptions": map[string]any{"NoCopy": true}},
	}
	if !reflect.DeepEqual(host["Mounts"], want) {
		got, _ := json.MarshalIndent(host["Mounts"], "", " ")
		t.Fatalf("mounts:\n%s", got)
	}
	// The older way of naming mounts, which takes host paths, is not used.
	if _, ok := host["Binds"]; ok {
		t.Fatal("the create body has Binds")
	}
	// Without mounts the key is left out.
	if _, err := d.Create(context.Background(), CreateSpec{Name: "s2", Image: "ubuntu:24.04"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.created["HostConfig"].(map[string]any)["Mounts"]; ok {
		t.Fatal("a container without mounts was sent some")
	}
}

func TestVolumes(t *testing.T) {
	ctx := context.Background()
	f, d := startFakeAPI(t)
	if _, err := d.Volume(ctx, "v1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a volume that is not there: %v", err)
	}
	if err := d.RemoveVolume(ctx, "v1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing a volume that is not there: %v", err)
	}
	v, err := d.CreateVolume(ctx, "v1", map[string]string{"boxfork.managed": "true"})
	if err != nil || v.Name != "v1" || v.Labels["boxfork.managed"] != "true" {
		t.Fatalf("created: %+v, %v", v, err)
	}
	if want := time.Date(2026, 12, 5, 10, 0, 0, 123456789, time.UTC); !v.CreatedAt.Equal(want) {
		t.Fatalf("created at %v", v.CreatedAt)
	}
	// The engine would answer a second create with the first volume. The
	// driver says the name is taken, and the first one's labels stand.
	if _, err := d.CreateVolume(ctx, "v1", map[string]string{"other": "labels"}); !errors.Is(err, ErrExists) {
		t.Fatalf("creating it twice: %v", err)
	}
	if got, err := d.Volume(ctx, "v1"); err != nil || got.Labels["boxfork.managed"] != "true" || got.Labels["other"] != "" || got.CreatedAt.IsZero() {
		t.Fatalf("looked up: %+v, %v", got, err)
	}

	if _, err := d.CreateVolume(ctx, "theirs", map[string]string{"app": "db"}); err != nil {
		t.Fatal(err)
	}
	list, err := d.Volumes(ctx, "boxfork.managed=true")
	if err != nil || len(list) != 1 || list[0].Name != "v1" {
		t.Fatalf("listed: %+v, %v", list, err)
	}
	// The engine is asked for those only: on a machine with thousands of
	// other volumes, the answer is not all of them.
	asked := f.requests[len(f.requests)-1]
	if q, _ := url.QueryUnescape(asked); !strings.HasPrefix(asked, "GET /volumes?filters=") || !strings.Contains(q, `{"label":["boxfork.managed=true"]}`) {
		t.Fatalf("the list request: %s", asked)
	}
	// An engine that ignores the filter does not get its other volumes
	// passed on.
	f.ignoresFilters = true
	if list, err = d.Volumes(ctx, "boxfork.managed=true"); err != nil || len(list) != 1 || list[0].Name != "v1" {
		t.Fatalf("listed with the filter ignored: %+v, %v", list, err)
	}

	f.volumeInUse = "v1"
	if err := d.RemoveVolume(ctx, "v1"); !errors.Is(err, ErrInUse) {
		t.Fatalf("removing a mounted volume: %v", err)
	}
	f.volumeInUse = ""
	if err := d.RemoveVolume(ctx, "v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Volume(ctx, "v1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after removal: %v", err)
	}
	// A name is one path segment, whatever is in it.
	if _, err := d.Volume(ctx, "a/../../containers/c1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a name with slashes: %v", err)
	}
	if err := d.RemoveVolume(ctx, "a/../../containers/c1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing a name with slashes: %v", err)
	}
	for _, r := range f.requests {
		if strings.Contains(r, "/containers/c1") {
			t.Fatalf("a volume name reached another endpoint: %s", r)
		}
	}
}

func TestNetworkSubnets(t *testing.T) {
	ctx := context.Background()
	f, d := startFakeAPI(t)
	if _, err := d.NetworkSubnets(ctx, "boxfork"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a network that is not there: %v", err)
	}
	if _, err := d.EnsureNetwork(ctx, "boxfork"); err != nil {
		t.Fatal(err)
	}
	// As Docker reports them: one entry per address family, and an entry
	// may come without a subnet.
	f.ipam = []map[string]string{{"Subnet": "172.18.0.0/16", "Gateway": "172.18.0.1"}, {"Gateway": "fe80::1"}, {"Subnet": "fd00:abcd::/64"}}
	got, err := d.NetworkSubnets(ctx, "boxfork")
	if err != nil || !reflect.DeepEqual(got, []string{"172.18.0.0/16", "fd00:abcd::/64"}) {
		t.Fatalf("subnets: %v, %v", got, err)
	}
	f.ipam = nil
	if got, err = d.NetworkSubnets(ctx, "boxfork"); err != nil || len(got) != 0 {
		t.Fatalf("a network with no address range: %v, %v", got, err)
	}
	// An engine reached over the network is on another machine.
	if d.Remote() {
		t.Fatal("an engine on a local socket was called remote")
	}
	for host, remote := range map[string]bool{
		"tcp://10.0.0.9:2375":           true,
		"tcp://docker.example.com:2376": true,
		"tcp://[2001:db8::9]:2375":      true,
		// Over the network, but to this machine itself.
		"tcp://127.0.0.1:2375": false,
		"tcp://127.8.8.8:2375": false,
		"tcp://localhost:2375": false,
		"tcp://[::1]:2375":     false,
	} {
		e, err := NewDocker(host)
		if err != nil || e.Remote() != remote {
			t.Errorf("an engine at %s: remote %v, want %v (%v)", host, e != nil && e.Remote(), remote, err)
		}
	}
}

// A terminal the engine will not give a size is a session whose process
// started all the same. This engine has no call that ends an exec, so the
// error says that the caller must end what started.
func TestExecTTYThatCannotBeSizedSaysTheProcessStarted(t *testing.T) {
	f, d := startFakeAPI(t)
	f.mu.Lock()
	// The engine refuses each resize, and the process keeps running: it is
	// not a short command that ended before the size was asked for.
	f.execResizeFails = true
	f.execRunning = 1 << 20
	f.mu.Unlock()
	_, err := d.ExecTTY(context.Background(), "c1", ExecSpec{Argv: []string{"/bin/bash"}}, 100, 40)
	if !errors.Is(err, ErrSessionStarted) {
		t.Fatalf("ExecTTY gave %v, want an error that wraps ErrSessionStarted", err)
	}
	if !strings.Contains(err.Error(), "size") {
		t.Fatalf("the reason %q does not say what failed", err)
	}
}

// A session without a terminal keeps the two outputs of the program apart,
// gives it an end of file when its input ends, and keeps an exit status for
// the exec.
func TestExecPipesKeepsTheTwoOutputsApart(t *testing.T) {
	f, d := startFakeAPI(t)
	s, err := d.ExecPipes(context.Background(), "c1", ExecSpec{Argv: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wantBody := map[string]any{
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": false,
		"Cmd": []any{"/bin/cat"}, "Env": nil, "User": "", "WorkingDir": "",
	}
	if !reflect.DeepEqual(f.execBody, wantBody) {
		t.Fatalf("exec body = %v, want %v", f.execBody, wantBody)
	}
	if s.Resize != nil {
		t.Fatal("a session without a terminal has a size")
	}
	if s.Stdout != nil {
		t.Fatal("a session without a terminal has one stream, and Next is it")
	}

	// One stream, and each piece of it says which output it came from. The
	// error output comes first here, as the program wrote it first.
	if got, stderr := take(t, s, len("warning: from stderr\n")); !stderr || got != "warning: from stderr\n" {
		t.Fatalf("the first piece is %q, from the error output: %v", got, stderr)
	}
	if _, err := io.WriteString(s.Stdin, "hello"); err != nil {
		t.Fatal(err)
	}
	// The engine sent the echo as two chunks, and each read stays inside
	// the chunk it is in, so both pieces come from the output.
	if got, stderr := take(t, s, 2); stderr || got != "he" {
		t.Fatalf("the echo starts with %q, from the error output: %v", got, stderr)
	}
	if got, stderr := take(t, s, 3); stderr || got != "llo" {
		t.Fatalf("the rest of the echo is %q, from the error output: %v", got, stderr)
	}

	// The end of the input is the end of the program's input.
	if s.EndInput == nil {
		t.Fatal("a session without a terminal cannot be told that its input ended")
	}
	if err := s.EndInput(); err != nil {
		t.Fatal(err)
	}
	// Reading to the end of the stream, with a deadline: a stream that does
	// not end must fail this test by name and not time the whole package
	// out.
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			p := make([]byte, 4096)
			if _, _, err := s.Next(p); err != nil {
				return
			}
		}
	}()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the stream of the exec did not end in 20s after the end of its input")
	}
	code, err := s.Wait(context.Background())
	if err != nil || code != 7 {
		t.Fatalf("the exec ended with %d, %v; want 7", code, err)
	}
}

// take reads up to n bytes of the one stream of a session, with a deadline:
// a stream that gives nothing must fail the test that waits for it and not
// time the whole package out.
func take(t *testing.T, s *ExecStream, n int) (string, bool) {
	t.Helper()
	type piece struct {
		p      []byte
		stderr bool
		err    error
	}
	got := make(chan piece, 1)
	go func() {
		p := make([]byte, n)
		k, stderr, err := s.Next(p)
		got <- piece{p[:k], stderr, err}
	}()
	select {
	case g := <-got:
		if g.err != nil {
			t.Fatalf("reading the stream of the session: %v", g.err)
		}
		return string(g.p), g.stderr
	case <-time.After(20 * time.Second):
		t.Fatal("the stream of the session gave nothing in 20s")
		return "", false
	}
}

// A program that ended before the engine was asked for the size of its
// terminal is no failure: a short command is over before the exec runs. The
// session opens, and its exit status is the program's own.
func TestExecTTYWhoseProgramEndedBeforeTheSizeIsNoFailure(t *testing.T) {
	f, d := startFakeAPI(t)
	f.mu.Lock()
	// The engine refuses the resize, as it does for an exec that is not
	// running, and it reports the process as ended.
	f.execResizeFails = true
	f.execRunning = 0
	f.mu.Unlock()
	s, err := d.ExecTTY(context.Background(), "c1", ExecSpec{Argv: []string{"/bin/true"}}, 100, 40)
	if err != nil {
		t.Fatalf("a session whose program ended before the size: %v", err)
	}
	defer s.Close()
	code, err := s.Wait(context.Background())
	if err != nil || code != 7 {
		t.Fatalf("the exec ended with %d, %v; want 7", code, err)
	}
}

// One read of the stream of a session stays inside the chunk it is in, also
// when the reader's buffer is larger than that chunk. The header of a chunk
// says which output of the program it came from, so a read that ran on would
// give the error output of a program as its output.
func TestOneReadOfTheStreamOfASessionStaysInsideItsChunk(t *testing.T) {
	var stream []byte
	stream = append(stream, muxFrame(2, []byte("warning: from stderr\n"))...)
	stream = append(stream, muxFrame(1, []byte("hello"))...)
	c := &chunks{r: bufio.NewReader(bytes.NewReader(stream))}

	// A buffer large enough for the whole stream, and every byte of it is
	// there to be read.
	p := make([]byte, 4096)
	n, stderr, err := c.next(p)
	if err != nil || !stderr || string(p[:n]) != "warning: from stderr\n" {
		t.Fatalf("the first read gave %q from the error output %v (%v); want the one chunk of the error output", p[:n], stderr, err)
	}
	n, stderr, err = c.next(p)
	if err != nil || stderr || string(p[:n]) != "hello" {
		t.Fatalf("the second read gave %q from the error output %v (%v); want %q from the output", p[:n], stderr, err, "hello")
	}
}

// A stream that ends with bytes of a chunk still owed, or inside a header,
// is a connection to the engine that broke. It is not the end of the
// program, and the reader must not take it for one: the caller would then
// ask the engine for an exit status and report it as the program's own.
func TestAStreamOfASessionThatIsCutSaysSo(t *testing.T) {
	whole := muxFrame(1, []byte("this chunk says it is longer than what follows"))
	for _, tc := range []struct {
		what string
		cut  int
		want string
	}{
		{what: "inside the payload of a chunk", cut: 8 + 10, want: "this chun"},
		{what: "inside the header of a chunk", cut: 3},
	} {
		t.Run(tc.what, func(t *testing.T) {
			c := &chunks{r: bufio.NewReader(bytes.NewReader(whole[:tc.cut]))}
			var got []byte
			var err error
			for err == nil {
				p := make([]byte, 4096)
				var n int
				n, _, err = c.next(p)
				got = append(got, p[:n]...)
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("a stream cut %s gave %v after %q; want io.ErrUnexpectedEOF", tc.what, err, got)
			}
			if !strings.HasPrefix(string(got), tc.want) {
				t.Fatalf("the reader gave %q, want it to start with %q", got, tc.want)
			}
		})
	}
}

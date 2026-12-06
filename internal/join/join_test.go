package join_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
	"boxfork/internal/join"
)

// control is a control service's half on a real listener: it takes the
// tunnels of clusters whose token is in tokens.
type control struct {
	hub  *join.Hub
	srv  *httptest.Server
	addr string
}

func startControl(t *testing.T, addr string, tokens map[string]string) *control {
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
	hub := join.NewHub(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+join.Path, func(w http.ResponseWriter, r *http.Request) {
		hub.Accept(w, r, func(h join.Hello, token string) error {
			if want, ok := tokens[h.Cluster]; !ok || token != want {
				return errors.New("wrong join token")
			}
			return nil
		})
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	c := &control{hub: hub, srv: srv, addr: ln.Addr().String()}
	t.Cleanup(c.stop)
	return c
}

func (c *control) stop() {
	c.hub.Close()
	c.srv.Close()
}

// client returns a client of the cluster's API through the hub. Its key is
// not the daemon's: a request through the tunnel needs none.
func (c *control) client(cluster string) *client.Client {
	return &client.Client{URL: "http://" + cluster, Key: "not-the-daemons-key", HTTP: &http.Client{Transport: c.hub.Transport()}}
}

// waitIdle waits until the cluster has n idle tunnels.
func (c *control) waitIdle(t *testing.T, cluster string, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.hub.State(cluster).Idle != n {
		if time.Now().After(deadline) {
			t.Fatalf("cluster %s has %+v, want %d idle tunnels", cluster, c.hub.State(cluster), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// joinDaemon starts a daemon on the test engine and joins it to the control
// service at addr. Cancelling the returned function stops the join and
// waits for it.
func joinDaemon(t *testing.T, addr, cluster, token string, gpus int, labels map[string]string) (*apitest.Daemon, *logBuffer, func()) {
	t.Helper()
	d, err := apitest.New(t.TempDir(), gpus)
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	conf := join.Config{
		Control: &url.URL{Scheme: "http", Host: addr},
		Token:   token, Cluster: cluster, Labels: labels, Version: "test",
		Log: slog.New(slog.NewTextHandler(logs, nil)),
	}
	if d.GPUs != nil {
		conf.GPUs = func(ctx context.Context) []join.GPU { return join.GPUs(d.GPUs.Status(ctx)) }
	}
	ctx, cancel := context.WithCancel(context.Background())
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
	return d, logs, stop
}

var bg = context.Background()

func TestCallsGoThroughTheTunnel(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok-a"})
	_, _, _ = joinDaemon(t, ctl.addr, "a", "tok-a", 0, nil)
	c := ctl.client("a")

	sb, err := c.Create(bg, client.CreateOptions{Metadata: map[string]string{"job": "7"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Exec(bg, sb.ID, client.ExecOptions{Cmd: "echo out; echo err >&2; exit 3"})
	if err != nil || res.Stdout != "out\n" || res.Stderr != "err\n" || res.ExitCode != 3 {
		t.Fatalf("exec: %+v %v", res, err)
	}

	// A file of 1 MiB up and down, which takes many packets each way.
	data := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	path := filepath.Join(t.TempDir(), "big")
	if n, err := c.WriteFile(bg, sb.ID, path, 0o644, bytes.NewReader(data)); err != nil || n != int64(len(data)) {
		t.Fatalf("upload: %d %v", n, err)
	}
	f, err := c.ReadFile(bg, sb.ID, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("download: %d bytes, %v", len(got), err)
	}

	list, err := c.List(bg)
	if err != nil || len(list) != 1 || list[0].ID != sb.ID || list[0].Metadata["job"] != "7" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := c.Kill(bg, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(bg, sb.ID); !client.IsNotFound(err) {
		t.Fatalf("a killed sandbox: %v", err)
	}

	// Each request used a tunnel of its own, and the daemon dialled a new
	// one for each: the hub has its four idle tunnels again.
	ctl.waitIdle(t, "a", join.DefaultIdle)
}

func TestStreamedOutputArrivesWhileTheCommandRuns(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok-a"})
	joinDaemon(t, ctl.addr, "a", "tok-a", 0, nil)
	c := ctl.client("a")
	sb, err := c.Create(bg, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	var first time.Duration
	var out strings.Builder
	exit, err := c.ExecStream(bg, sb.ID, client.ExecOptions{Cmd: "echo one; sleep 1; echo two"}, func(ev client.Event) {
		if ev.Type == "stdout" {
			if first == 0 {
				first = time.Since(began)
			}
			out.Write(ev.Data)
		}
	})
	total := time.Since(began)
	if err != nil || exit.ExitCode == nil || *exit.ExitCode != 0 || out.String() != "one\ntwo\n" {
		t.Fatalf("stream: %+v %q %v", exit, out.String(), err)
	}
	// "one" came a second before the command ended, not with its end.
	if first == 0 || total-first < 800*time.Millisecond {
		t.Fatalf("the first output came %v after the start and the end %v after: it was not streamed", first, total)
	}
}

func TestAClientThatHangsUpStopsTheCommand(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok-a"})
	joinDaemon(t, ctl.addr, "a", "tok-a", 0, nil)
	c := ctl.client("a")
	sb, err := c.Create(bg, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	ctx, cancel := context.WithCancel(bg)
	_, err = c.ExecStream(ctx, sb.ID, client.ExecOptions{Argv: []string{"sh", "-c", "sleep 1.5; touch " + marker}}, func(ev client.Event) {
		if ev.Type == "started" {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the stream ended with %v", err)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command ran on after its caller hung up: %v", err)
	}
}

// openTunnel joins by hand: it opens one tunnel of the cluster, which then
// waits idle at the hub, as a tunnel of a daemon does.
func openTunnel(t *testing.T, addr, cluster, token string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	hello := base64.RawURLEncoding.EncodeToString([]byte(`{"cluster":"` + cluster + `"}`))
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: %s\r\nAuthorization: Bearer %s\r\n%s: %s\r\n\r\n",
		join.Path, addr, join.Protocol, token, join.HelloHeader, hello)
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the join: %v %v", res, err)
	}
	return conn
}

// A request whose client hangs up while it waits for a tunnel stops
// waiting. The transport dials with a context that the end of the request
// does not cancel; had the wait gone on, it would take the next tunnel and
// the transport would close it unused.
func TestAClientThatHangsUpWhileItWaitsTakesNoTunnel(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok-a"})
	ctx, cancel := context.WithTimeout(join.WithWait(bg, 10*time.Second), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := ctl.client("a").List(ctx); err == nil || time.Since(began) > 2*time.Second {
		t.Fatalf("a request with no tunnel: %v after %v", err, time.Since(began))
	}
	conn := openTunnel(t, ctl.addr, "a", "tok-a")
	time.Sleep(300 * time.Millisecond)
	if s := ctl.hub.State("a"); s.Open != 1 || s.Idle != 1 {
		t.Fatalf("the request that hung up took the tunnel: %+v", s)
	}
	conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the hub closed the tunnel: %v", err)
	}
}

// An upgraded connection, such as a terminal would use, goes through as on a
// direct connection: after the 101 the two ends talk as they like.
func TestAnUpgradedConnectionGoesThrough(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok-a"})
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		rw.Flush()
		line, _ := rw.ReadString('\n')
		rw.WriteString("echo: " + line)
		rw.Flush()
	})
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	go join.Serve(ctx, join.Config{Control: &url.URL{Scheme: "http", Host: ctl.addr}, Token: "tok-a", Cluster: "a"}, echo)

	req, _ := http.NewRequest("GET", "http://a/echo", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "echo")
	res, err := (&http.Client{Transport: ctl.hub.Transport()}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	rwc, ok := res.Body.(io.ReadWriteCloser)
	if res.StatusCode != http.StatusSwitchingProtocols || !ok {
		t.Fatalf("answer %d, a body that can be written to: %v", res.StatusCode, ok)
	}
	io.WriteString(rwc, "ping\n")
	line, err := bufio.NewReader(rwc).ReadString('\n')
	if err != nil || line != "echo: ping\n" {
		t.Fatalf("got %q %v", line, err)
	}
}

func TestAWrongTokenIsRefused(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok-a"})
	_, logs, _ := joinDaemon(t, ctl.addr, "a", "not-the-token", 0, nil)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "wrong join token") {
		if time.Now().After(deadline) {
			t.Fatalf("the daemon's log does not say why: %s", logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s := ctl.hub.State("a"); s.Open != 0 {
		t.Fatalf("the hub took a tunnel: %+v", s)
	}
	// The daemon says it once, not once for each attempt of each loop.
	time.Sleep(time.Second)
	if n := strings.Count(logs.String(), "cannot join"); n != 1 {
		t.Fatalf("the refusal is in the log %d times:\n%s", n, logs)
	}
}

// A daemon that joins at its first try says so in its log, once: not once
// for each connection that it opens. The log is where a person looks to see
// that it joined.
func TestTheFirstJoinIsInTheLogOnce(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok-a"})
	_, logs, _ := joinDaemon(t, ctl.addr, "a", "tok-a", 0, nil)
	ctl.waitIdle(t, "a", join.DefaultIdle)
	c := ctl.client("a")
	for range 3 {
		if _, err := c.List(bg); err != nil {
			t.Fatal(err)
		}
	}
	ctl.waitIdle(t, "a", join.DefaultIdle)
	if n := strings.Count(logs.String(), "joined the control service"); n != 1 {
		t.Fatalf("the join is in the log %d times:\n%s", n, logs)
	}
}

// When the control service stops and starts again, the daemon comes back by
// itself, and a call made meanwhile waits for it.
func TestTheDaemonComesBackAfterTheControlServiceRestarts(t *testing.T) {
	tokens := map[string]string{"a": "tok-a"}
	ctl := startControl(t, "", tokens)
	joinDaemon(t, ctl.addr, "a", "tok-a", 0, nil)
	sb, err := ctl.client("a").Create(bg, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctl.stop()
	time.Sleep(600 * time.Millisecond)

	again := startControl(t, ctl.addr, tokens)
	// At once, before the daemon is back: the call waits for it.
	if s := again.hub.State("a"); s.Open != 0 {
		t.Fatalf("a new hub has tunnels before anything dialled: %+v", s)
	}
	res, err := again.client("a").Exec(bg, sb.ID, client.ExecOptions{Cmd: "echo back"})
	if err != nil || res.Stdout != "back\n" {
		t.Fatalf("after the restart: %+v %v", res, err)
	}
}

// A cluster that has been gone for longer than the wait fails at once; one
// that went a moment ago is waited for.
func TestACallForALostClusterFailsAfterTheWait(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok-a"})
	_, _, stop := joinDaemon(t, ctl.addr, "a", "tok-a", 0, nil)
	ctl.waitIdle(t, "a", join.DefaultIdle)
	stop()
	deadline := time.Now().Add(5 * time.Second)
	for ctl.hub.State("a").Open != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the hub still counts tunnels of a stopped daemon: %+v", ctl.hub.State("a"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	c := ctl.client("a")
	const wait = 400 * time.Millisecond
	began := time.Now()
	_, err := c.List(join.WithWait(bg, wait))
	var gone *join.UnavailableError
	if !errors.As(err, &gone) || !gone.Lost || gone.Cluster != "a" || time.Since(began) > wait+200*time.Millisecond {
		t.Fatalf("the first call: %v after %v", err, time.Since(began))
	}
	began = time.Now()
	_, err = c.List(join.WithWait(bg, wait))
	if !errors.As(err, &gone) || time.Since(began) > 100*time.Millisecond {
		t.Fatalf("a call after the wait ran out: %v after %v", err, time.Since(began))
	}
}

func TestTheHelloCarriesTheLabelsAndTheGPUs(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"gpu-1": "tok"})
	joinDaemon(t, ctl.addr, "gpu-1", "tok", 2, map[string]string{"cloud": "gcp", "region": "europe-west4"})
	ctl.waitIdle(t, "gpu-1", join.DefaultIdle)
	links := ctl.hub.Links()
	if len(links) != 1 {
		t.Fatalf("links %+v", links)
	}
	h := links[0].Hello
	if h.Cluster != "gpu-1" || h.Labels["cloud"] != "gcp" || h.Labels["region"] != "europe-west4" || h.Version != "test" {
		t.Fatalf("hello %+v", h)
	}
	if len(h.GPUs) != 2 || h.GPUs[0].Name != "NVIDIA A100" || h.GPUs[0].MemoryMB != 40960 || !h.GPUs[0].Free || !h.GPUs[1].Free {
		t.Fatalf("gpus %+v", h.GPUs)
	}
}

func TestTheHubRefusesWhatIsNotAJoin(t *testing.T) {
	ctl := startControl(t, "", map[string]string{"a": "tok"})
	for name, set := range map[string]func(*http.Request){
		"no upgrade": func(r *http.Request) {},
		"no hello": func(r *http.Request) {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", join.Protocol)
		},
		"a name that is not a DNS label": func(r *http.Request) {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", join.Protocol)
			r.Header.Set(join.HelloHeader, "eyJjbHVzdGVyIjoiQV9CIn0") // {"cluster":"A_B"}
		},
	} {
		req, _ := http.NewRequest("GET", ctl.srv.URL+join.Path, nil)
		set(req)
		req.Header.Set("Authorization", "Bearer tok")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
	}
}

func TestFlags(t *testing.T) {
	parse := func(args ...string) (*join.Config, error) {
		fl := flag.NewFlagSet("serve", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		f := join.AddFlags(fl)
		if err := fl.Parse(args); err != nil {
			return nil, err
		}
		return f.Config("1.0")
	}
	if c, err := parse(); c != nil || err != nil {
		t.Fatalf("no flags: %+v %v", c, err)
	}
	c, err := parse("--join", "https://ctl.example.com:7443", "--join-token", "t", "--cluster-name", "gpu-eu", "--cluster-label", "cloud=gcp", "--cluster-label", "region=europe-west4")
	if err != nil || c.Control.Host != "ctl.example.com:7443" || c.Token != "t" || c.Cluster != "gpu-eu" || c.Version != "1.0" ||
		len(c.Labels) != 2 || c.Labels["cloud"] != "gcp" {
		t.Fatalf("config %+v %v", c, err)
	}
	t.Setenv(join.TokenEnv, "from-env")
	if c, err := parse("--join", "https://ctl", "--cluster-name", "a"); err != nil || c.Token != "from-env" {
		t.Fatalf("the token from the environment: %+v %v", c, err)
	}
	// http sends the join token as plain text: only to this machine, or
	// when asked for by name.
	for _, args := range [][]string{
		{"--join", "http://127.0.0.1:7080"},
		{"--join", "http://localhost:7080"},
		{"--join", "http://[::1]:7080"},
		{"--join", "http://ctl.example.com:7080", "--join-insecure"},
		{"--join", "http://10.0.0.2:7080", "--join-insecure"},
	} {
		if c, err := parse(append(args, "--cluster-name", "a")...); err != nil || c.Control.Scheme != "http" {
			t.Errorf("%v: %+v %v", args, c, err)
		}
	}
	for _, addr := range []string{"http://ctl.example.com:7080", "http://10.0.0.2:7080", "http://0.0.0.0:7080", "http://localhost.example.com"} {
		if c, err := parse("--join", addr, "--cluster-name", "a"); err == nil || !strings.Contains(err.Error(), "--join-insecure") {
			t.Errorf("%s was accepted: %+v %v", addr, c, err)
		}
	}
	t.Setenv(join.TokenEnv, "")
	for _, args := range [][]string{
		{"--join-insecure", "--join-token", "t", "--cluster-name", "a"},              // no --join
		{"--join", "https://ctl", "--cluster-name", "a"},                             // no token
		{"--join", "https://ctl", "--join-token", "t"},                               // no name
		{"--join", "https://ctl", "--join-token", "t", "--cluster-name", "Big_Name"}, // not a DNS label
		{"--join", "ftp://ctl", "--join-token", "t", "--cluster-name", "a"},          // not http
		{"--join-token", "t", "--cluster-name", "a"},                                 // no --join
		{"--join", "https://ctl", "--join-token", "t", "--cluster-name", "a", "--cluster-label", "novalue"},
		{"--join", "https://ctl", "--join-token", "t", "--cluster-name", "a", "--cluster-label", "a b=c"},
		{"--join", "https://ctl", "--join-token", "t", "--cluster-name", "a", "--join-ca", "/no/such/file"},
	} {
		if c, err := parse(args...); err == nil {
			t.Errorf("%v was accepted: %+v", args, c)
		}
	}
}

// Over https the tunnels are TLS connections: the upgrade, the idle wait
// that a deadline interrupts, and the request after it all go through TLS.
// A daemon that does not trust the certificate does not join.
func TestTheTunnelsWorkOverTLS(t *testing.T) {
	hub := join.NewHub(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+join.Path, func(w http.ResponseWriter, r *http.Request) {
		hub.Accept(w, r, func(h join.Hello, token string) error {
			if token != "tok-"+h.Cluster {
				return errors.New("wrong join token")
			}
			return nil
		})
	})
	srv := httptest.NewUnstartedServer(mux)
	// The daemon that refuses the certificate makes the server log.
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	srv.StartTLS()
	t.Cleanup(func() { hub.Close(); srv.Close() })
	addr, _ := url.Parse(srv.URL)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	serve := func(cluster string, conf *tls.Config, logs io.Writer) {
		d, err := apitest.New(t.TempDir(), 0)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(bg)
		done := make(chan error, 1)
		go func() {
			done <- join.Serve(ctx, join.Config{Control: addr, Token: "tok-" + cluster, Cluster: cluster, TLS: conf,
				Log: slog.New(slog.NewTextHandler(logs, nil))}, d.Server.TrustedHandler())
		}()
		t.Cleanup(func() { cancel(); <-done })
	}
	serve("a", &tls.Config{RootCAs: roots}, io.Discard)
	ctl := &control{hub: hub}
	ctl.waitIdle(t, "a", join.DefaultIdle)
	c := ctl.client("a")
	sb, err := c.Create(bg, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The idle tunnels sat in a read that the take interrupts with a
	// deadline; on a TLS connection that read must leave it usable.
	time.Sleep(100 * time.Millisecond)
	for i := range 2 * join.DefaultIdle {
		res, err := c.Exec(bg, sb.ID, client.ExecOptions{Cmd: fmt.Sprintf("echo %d", i)})
		if err != nil || res.Stdout != fmt.Sprintf("%d\n", i) {
			t.Fatalf("exec %d over TLS: %+v %v", i, res, err)
		}
	}

	logs := &logBuffer{}
	serve("b", nil, logs)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "certificate") {
		if time.Now().After(deadline) {
			t.Fatalf("a daemon that does not trust the certificate: %s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s := hub.State("b"); s.Open != 0 {
		t.Fatalf("a daemon that does not trust the certificate joined: %+v", s)
	}
}

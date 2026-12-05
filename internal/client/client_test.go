package client_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentbox/internal/apitest"
	"agentbox/internal/client"
)

func start(t *testing.T, gpus int) (*client.Client, string) {
	t.Helper()
	dir := t.TempDir()
	d, err := apitest.New(dir, gpus)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(d.Server.Handler())
	t.Cleanup(ts.Close)
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	return c, dir
}

var ctx = context.Background()

func TestSandboxLifecycle(t *testing.T) {
	c, dir := start(t, 1)
	info, err := c.Info(ctx)
	if err != nil || info.GPUs != 1 || !info.Snapshots {
		t.Fatalf("info %+v %v", info, err)
	}
	secs := 600.0
	off := false
	sb, err := c.Create(ctx, client.CreateOptions{GPU: 1, TimeoutSeconds: &secs, Network: &off, Env: map[string]string{"GREETING": "hi"}, Metadata: map[string]string{"job": "7"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(sb.GPUs) != 1 || sb.Network || sb.Metadata["job"] != "7" || sb.ExpiresAt == nil || time.Until(*sb.ExpiresAt) > 601*time.Second {
		t.Fatalf("created %+v", sb)
	}
	gpus, err := c.GPUs(ctx)
	if err != nil || len(gpus) != 1 || gpus[0].SandboxID != sb.ID {
		t.Fatalf("gpus %+v %v", gpus, err)
	}
	if list, err := c.List(ctx); err != nil || len(list) != 1 || list[0].ID != sb.ID {
		t.Fatalf("list %+v %v", list, err)
	}

	// (The sandbox's own environment is not checked here: the in-memory
	// engine has no containers to carry it.)
	res, err := c.Exec(ctx, sb.ID, client.ExecOptions{Cmd: `echo "hi $WHO"; echo err >&2; exit 4`, Env: map[string]string{"WHO": "there"}})
	if err != nil || res.Stdout != "hi there\n" || res.Stderr != "err\n" || res.ExitCode != 4 {
		t.Fatalf("exec %+v %v", res, err)
	}
	in := "from stdin"
	if res, err = c.Exec(ctx, sb.ID, client.ExecOptions{Argv: []string{"cat"}, Stdin: &in}); err != nil || res.Stdout != in {
		t.Fatalf("exec with stdin %+v %v", res, err)
	}

	path := filepath.Join(dir, "sub", "f.bin")
	body := strings.Repeat("0123456789", 100000) // 1 MB: more than one read
	n, err := c.WriteFile(ctx, sb.ID, path, 0o640, strings.NewReader(body))
	if err != nil || n != int64(len(body)) {
		t.Fatalf("write %d %v", n, err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("the file's mode is %v (%v)", st.Mode().Perm(), err)
	}
	r, err := c.ReadFile(ctx, sb.ID, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	r.Close()
	if err != nil || r.Size != int64(len(body)) || string(got) != body {
		t.Fatalf("read back %d of %d bytes (%v)", len(got), r.Size, err)
	}
	// A download says what the file's permission bits are.
	if r.Mode != 0o640 {
		t.Fatalf("the download gave the mode as %o", r.Mode)
	}
	entries, err := c.ListDir(ctx, sb.ID, filepath.Dir(path))
	if err != nil || len(entries) != 1 || entries[0].Name != "f.bin" || entries[0].Size != int64(len(body)) || entries[0].Type != "file" {
		t.Fatalf("list dir %+v %v", entries, err)
	}
	if err := c.Remove(ctx, sb.ID, path); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadFile(ctx, sb.ID, path); !client.IsNotFound(err) {
		t.Fatalf("reading a removed file gave %v", err)
	}

	paused, err := c.Pause(ctx, sb.ID)
	if err != nil || paused.State != "paused" {
		t.Fatalf("pause %+v %v", paused, err)
	}
	if _, err := c.Exec(ctx, sb.ID, client.ExecOptions{Cmd: "true"}); err == nil {
		t.Fatal("a paused sandbox ran a command")
	}
	if resumed, err := c.Resume(ctx, sb.ID); err != nil || resumed.State != "running" {
		t.Fatalf("resume %+v %v", resumed, err)
	}
	later, err := c.SetTimeout(ctx, sb.ID, time.Hour)
	if err != nil || later.ExpiresAt == nil || time.Until(*later.ExpiresAt) < 59*time.Minute {
		t.Fatalf("set timeout %+v %v", later, err)
	}

	snap, err := c.Snapshot(ctx, sb.ID, map[string]string{"why": "test"})
	if err != nil || snap.SandboxID != sb.ID || snap.Metadata["why"] != "test" {
		t.Fatalf("snapshot %+v %v", snap, err)
	}
	if snaps, err := c.ListSnapshots(ctx); err != nil || len(snaps) != 1 || snaps[0].ID != snap.ID {
		t.Fatalf("snapshots %+v %v", snaps, err)
	}
	none := 0
	fork, err := c.Fork(ctx, sb.ID, client.ForkOptions{Count: 2, GPU: &none})
	if err != nil || len(fork.Sandboxes) != 2 || len(fork.Sandboxes[0].GPUs) != 0 {
		t.Fatalf("fork %+v %v", fork, err)
	}
	// Left to inherit, each copy wants a GPU and the host has no more.
	var apiErr *client.Error
	if _, err := c.Fork(ctx, sb.ID, client.ForkOptions{}); !errors.As(err, &apiErr) || apiErr.Code != "gpu_unavailable" {
		t.Fatalf("a fork with no GPU left gave %v", err)
	}
	if err := c.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatal(err)
	}

	if err := c.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, sb.ID); !client.IsNotFound(err) {
		t.Fatalf("a killed sandbox gave %v", err)
	}
	if err := c.Kill(ctx, sb.ID); !client.IsNotFound(err) {
		t.Fatalf("killing twice gave %v", err)
	}
}

func TestExecStream(t *testing.T) {
	c, _ := start(t, 0)
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	var first time.Duration
	begin := time.Now()
	exit, err := c.ExecStream(ctx, sb.ID, client.ExecOptions{Cmd: "echo one; echo two >&2; sleep 1; echo three; exit 9"}, func(ev client.Event) {
		switch ev.Type {
		case "stdout":
			if out.Len() == 0 {
				first = time.Since(begin)
			}
			out.Write(ev.Data)
		case "stderr":
			errOut.Write(ev.Data)
		}
	})
	if err != nil || exit.ExitCode == nil || *exit.ExitCode != 9 || out.String() != "one\nthree\n" || errOut.String() != "two\n" {
		t.Fatalf("stream: exit=%+v err=%v stdout=%q stderr=%q", exit, err, out.String(), errOut.String())
	}
	// Output arrives while the command still runs, not all at the end.
	if first > 700*time.Millisecond {
		t.Fatalf("the first output came after %v", first)
	}

	exit, err = c.ExecStream(ctx, sb.ID, client.ExecOptions{Cmd: "sleep 30", TimeoutSeconds: 0.3}, nil)
	if err != nil || !exit.TimedOut {
		t.Fatalf("a command past its timeout gave %+v %v", exit, err)
	}

	// Giving up on the call stops the command.
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	begin = time.Now()
	if _, err := c.ExecStream(cctx, sb.ID, client.ExecOptions{Cmd: "sleep 30"}, nil); !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > 5*time.Second {
		t.Fatalf("a cancelled stream gave %v after %v", err, time.Since(begin))
	}
}

func TestErrorsSayWhatHappened(t *testing.T) {
	c, _ := start(t, 0)
	var apiErr *client.Error

	wrong := *c
	wrong.Key = "abx_not_the_key_0000000000"
	if _, err := wrong.List(ctx); !errors.As(err, &apiErr) || apiErr.Status != 401 || apiErr.Code != "unauthorized" {
		t.Fatalf("a wrong key gave %v", err)
	}
	if _, err := c.Create(ctx, client.CreateOptions{GPU: 1}); !errors.As(err, &apiErr) || apiErr.Code != "gpu_unavailable" || apiErr.Message == "" {
		t.Fatalf("no GPU gave %v", err)
	}
	if _, err := c.Exec(ctx, "sbx_nope", client.ExecOptions{Cmd: "true"}); !client.IsNotFound(err) {
		t.Fatalf("an unknown sandbox gave %v", err)
	}

	down, err := client.New("http://127.0.0.1:1", "abx_some_key_0000000000000")
	if err != nil {
		t.Fatal(err)
	}
	_, err = down.List(ctx)
	if err == nil || !strings.Contains(err.Error(), "http://127.0.0.1:1 could not be reached") || !strings.Contains(err.Error(), "agentbox serve") {
		t.Fatalf("no daemon gave %v", err)
	}
	if errors.As(err, &apiErr) && apiErr.Status == 0 {
		t.Fatal("no answer was reported as an answer")
	}
}

func TestToolsOverTheAPI(t *testing.T) {
	c, _ := start(t, 0)
	res, err := c.CallTool(ctx, "sandbox_create", nil)
	if err != nil || res.IsError || len(res.Created) != 1 {
		t.Fatalf("create %+v %v", res, err)
	}
	res, err = c.CallTool(ctx, "sandbox_exec", []byte(`{"sandbox_id":"`+res.Created[0]+`","command":"echo over the api"}`))
	if err != nil || res.IsError || !strings.Contains(res.Text, "over the api") {
		t.Fatalf("exec %+v %v", res, err)
	}
	// A call that fails is still an answer.
	res, err = c.CallTool(ctx, "sandbox_exec", []byte(`{"sandbox_id":"sbx_nope","command":"true"}`))
	if err != nil || !res.IsError || res.Code != "sandbox_not_found" {
		t.Fatalf("a failed call gave %+v %v", res, err)
	}
	// A tool that does not exist is not.
	var apiErr *client.Error
	if _, err := c.CallTool(ctx, "sandbox_teleport", nil); !errors.As(err, &apiErr) || apiErr.Code != "unknown_tool" {
		t.Fatalf("an unknown tool gave %v", err)
	}
}

func TestWhereTheClientLooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENTBOX_DATA_DIR", home)
	t.Setenv("AGENTBOX_URL", "")
	t.Setenv("AGENTBOX_API_KEY", "")

	// Nothing given, no key file: a clear refusal, not a request with no key.
	if _, err := client.New("", ""); err == nil || !strings.Contains(err.Error(), "AGENTBOX_API_KEY") {
		t.Fatalf("no key anywhere gave %v", err)
	}
	// A local daemon's key file is found on its own.
	if err := os.WriteFile(filepath.Join(home, "api-key"), []byte("abx_from_the_file_00000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := client.New("", "")
	if err != nil || c.URL != client.DefaultURL || c.Key != "abx_from_the_file_00000000" {
		t.Fatalf("defaults gave %+v %v", c, err)
	}
	// That file is this machine's daemon's key: it is never sent elsewhere.
	if _, err := client.New("https://sandboxes.example.com", ""); err == nil {
		t.Fatal("the local key file was used for a remote daemon")
	}
	// The environment is used when nothing is passed, and what is passed wins.
	t.Setenv("AGENTBOX_URL", "https://sandboxes.example.com/")
	t.Setenv("AGENTBOX_API_KEY", "abx_from_the_environment_0")
	if c, err = client.New("", ""); err != nil || c.URL != "https://sandboxes.example.com" || c.Key != "abx_from_the_environment_0" {
		t.Fatalf("the environment gave %+v %v", c, err)
	}
	if c, err = client.New("10.0.0.5:7070", "abx_passed_in_000000000000"); err != nil || c.URL != "http://10.0.0.5:7070" || c.Key != "abx_passed_in_000000000000" {
		t.Fatalf("explicit values gave %+v %v", c, err)
	}
	for _, bad := range []string{"ftp://host", "http://", "://x"} {
		if _, err := client.New(bad, "abx_passed_in_000000000000"); err == nil {
			t.Errorf("%q was accepted as an address", bad)
		}
	}
}

// The daemon never redirects. Whatever answers with one is not the daemon,
// and the key must not follow it to wherever it points, not even to another
// port of the same machine.
func TestTheKeyDoesNotFollowARedirect(t *testing.T) {
	var heard atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the key arrived at %s %s", r.Method, r.URL)
		}
		w.Write([]byte(`{"sandboxes": []}`))
	}))
	defer elsewhere.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		notTheDaemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+r.URL.Path, status)
		}))
		c, err := client.New(notTheDaemon.URL, apitest.Key)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		_, err = c.List(ctx)
		if err == nil || !strings.Contains(err.Error(), "redirect") || !strings.Contains(err.Error(), elsewhere.URL) {
			t.Errorf("%d on a GET gave %v", status, err)
		}
		if _, err = c.CallTool(ctx, "sandbox_list", nil); err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Errorf("%d on a POST gave %v", status, err)
		}
		if _, err = c.WriteFile(ctx, "sbx_1", "/f", 0, strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Errorf("%d on an upload gave %v", status, err)
		}
		notTheDaemon.Close()
	}
	if n := heard.Load(); n != 0 {
		t.Fatalf("%d requests followed a redirect", n)
	}
}

// certFile writes a test server's certificate where a pin can name it.
func certFile(t *testing.T, ts *httptest.Server, before string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cert.pem")
	data := before + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// anotherCert writes a certificate no server here presents. (Every test
// server of the standard library presents the same one.)
func anotherCert(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "another"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "another.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAPinnedCertificate(t *testing.T) {
	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(d.Server.Handler())
	defer ts.Close()

	// Without a pin the daemon's certificate, which nothing here vouches
	// for, is refused.
	t.Setenv(client.PinEnv, "")
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Info(ctx); err == nil {
		t.Fatal("a certificate nobody vouches for was accepted")
	}

	// Pinned, it is accepted at an address it does not name.
	t.Setenv(client.PinEnv, certFile(t, ts, ""))
	if c, err = client.New(ts.URL, apitest.Key); err != nil {
		t.Fatal(err)
	}
	if info, err := c.Info(ctx); err != nil || info.Version == "" {
		t.Fatalf("with its certificate pinned: %+v, %v", info, err)
	}
	// A key in the same file, before the certificate, is passed over.
	t.Setenv(client.PinEnv, certFile(t, ts, "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"))
	if c, err = client.New(ts.URL, apitest.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Info(ctx); err != nil {
		t.Fatalf("a file with more than the certificate: %v", err)
	}

	// The certificate file a server is given holds its chain after its own
	// certificate: the first one is the server's.
	other, err := os.ReadFile(anotherCert(t))
	if err != nil {
		t.Fatal(err)
	}
	own := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	chain := filepath.Join(t.TempDir(), "fullchain.pem")
	if err := os.WriteFile(chain, append(append([]byte{}, own...), other...), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(client.PinEnv, chain)
	if c, err = client.New(ts.URL, apitest.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Info(ctx); err != nil {
		t.Fatalf("with its certificate first in a chain file: %v", err)
	}
	if err := os.WriteFile(chain, append(append([]byte{}, other...), own...), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err = client.New(ts.URL, apitest.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Info(ctx); err == nil {
		t.Fatal("a certificate that is only further down the file was accepted")
	}

	// Another certificate pinned: this daemon is refused, and so is every
	// other server, however valid its own certificate.
	t.Setenv(client.PinEnv, anotherCert(t))
	if c, err = client.New(ts.URL, apitest.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Info(ctx); err == nil || !strings.Contains(err.Error(), "is not the one in") {
		t.Fatalf("with another certificate pinned: %v", err)
	}

	// A pin that cannot be read is an error, not no pin.
	for name, path := range map[string]string{"a file that is not there": filepath.Join(t.TempDir(), "none.pem"), "a file with no certificate": filepath.Join(t.TempDir(), "empty.pem")} {
		if strings.Contains(name, "no certificate") {
			os.WriteFile(path, []byte("not a certificate\n"), 0o600)
		}
		saying := "reading the certificate named in " + client.PinEnv
		if strings.Contains(name, "no certificate") {
			saying = "holds no certificate"
		}
		t.Setenv(client.PinEnv, path)
		if _, err := client.New(ts.URL, apitest.Key); err == nil || !strings.Contains(err.Error(), saying) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

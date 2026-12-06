package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
	"boxfork/internal/join"
)

// controlService is a stand-in for boxfork-control that takes the joins of
// the cluster k8s-a with the token tok-a.
func controlService(t *testing.T) (*join.Hub, *url.URL) {
	t.Helper()
	hub := join.NewHub(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+join.Path, func(w http.ResponseWriter, r *http.Request) {
		hub.Accept(w, r, func(h join.Hello, token string) error {
			if h.Cluster != "k8s-a" || token != "tok-a" {
				return errors.New("wrong join token")
			}
			return nil
		})
	})
	ctl := httptest.NewServer(mux)
	t.Cleanup(ctl.Close)
	t.Cleanup(hub.Close)
	u, err := url.Parse(ctl.URL)
	if err != nil {
		t.Fatal(err)
	}
	return hub, u
}

// The API service joins a control service as a daemon does: the control
// service reaches its API through the connections that it opens, with no
// API key of its own, while a direct call still needs the key. It reports
// the name and the labels of its flags, and no GPUs. When it stops, its
// connections close.
func TestTheAPIServiceServesItsAPIThroughTheControlService(t *testing.T) {
	hub, u := controlService(t)
	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"cloud": "kind", "region": "eu-west-1"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, slog.New(slog.DiscardHandler), d.Server, ln,
			&join.Config{Control: u, Token: "tok-a", Cluster: "k8s-a", Labels: labels, Version: "test"})
	}()

	through := &client.Client{URL: "http://k8s-a", Key: "not-the-api-services-key", HTTP: &http.Client{Transport: hub.Transport()}}
	sb, err := through.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatalf("a create through the control service: %v", err)
	}
	res, err := through.Exec(ctx, sb.ID, client.ExecOptions{Cmd: "echo through the tunnel"})
	if err != nil || res.Stdout != "through the tunnel\n" {
		t.Fatalf("an exec through the control service: %+v %v", res, err)
	}
	hello := hub.State("k8s-a").Hello
	if hello.Cluster != "k8s-a" || !maps.Equal(hello.Labels, labels) || len(hello.GPUs) != 0 {
		t.Errorf("the Hello is %+v, want the cluster k8s-a, the labels %v and no GPUs", hello, labels)
	}

	direct := &client.Client{URL: "http://" + ln.Addr().String(), Key: "not-the-api-services-key", HTTP: http.DefaultClient}
	var refused *client.Error
	if _, err := direct.List(ctx); !errors.As(err, &refused) || refused.Status != http.StatusUnauthorized {
		t.Errorf("a direct call with a wrong key: %v, want 401", err)
	}
	direct.Key = apitest.Key
	if list, err := direct.List(ctx); err != nil || len(list) != 1 || list[0].ID != sb.ID {
		t.Errorf("a direct call with the key: %+v %v, want the sandbox made through the control service", list, err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not return after its context ended")
	}
	// serve returned after the join did: the control service sees each
	// connection close, at the latest when it reads from it.
	deadline := time.Now().Add(10 * time.Second)
	for hub.State("k8s-a").Open != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("after the stop, the cluster has %d connections open", hub.State("k8s-a").Open)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A join over plain HTTP to another machine is refused before the API
// service does anything: here, before it calls the Kubernetes API. The
// kubeconfig names a stand-in for that API, which refuses each call and
// counts it. So the test reaches no real cluster, also inside a pod, where a
// kubeconfig with no cluster would fall back to the pod's own cluster.
func TestTheAPIServiceRefusesAJoinOverPlainHTTP(t *testing.T) {
	var calls atomic.Int32
	kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
	}))
	t.Cleanup(kube.Close)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters: [{name: stand-in, cluster: {server: %q}}]
contexts: [{name: stand-in, context: {cluster: stand-in}}]
current-context: stand-in
`, kube.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kubeconfig)
	t.Setenv("BOXFORK_API_KEY", apitest.Key)
	base := []string{"--namespace=boxfork", "--release=bf", "--join-token=tok-a", "--cluster-name=k8s-a",
		"--state-dir=" + t.TempDir(), "--join=http://192.0.2.10:7443"}

	err := runAPI(base)
	if err == nil || !strings.Contains(err.Error(), "plain text") || calls.Load() != 0 {
		t.Errorf("a join to http://192.0.2.10: %v after %d calls to the Kubernetes API, want a refusal of plain text before any call", err, calls.Load())
	}
	// With --join-insecure, the join is permitted: the start goes on to
	// the Kubernetes API, which refuses it.
	err = runAPI(append(base, "--join-insecure"))
	if err == nil || strings.Contains(err.Error(), "plain text") || calls.Load() == 0 {
		t.Errorf("with --join-insecure: %v after %d calls to the Kubernetes API, want the start to go on to that API", err, calls.Load())
	}
}

// When the join cannot start, the log says why. A Config that the flags
// made is checked at the start, so here the test gives one without a token.
func TestTheLogSaysWhyTheJoinStopped(t *testing.T) {
	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	log := slog.New(slog.NewJSONHandler(&logged, nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	u := &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	if err := serve(ctx, log, d.Server, ln, &join.Config{Control: u, Cluster: "k8s-a", Version: "test"}); err != nil {
		t.Fatalf("serve: %v", err)
	}
	// serve returns after the join did, so its line is in the log.
	for line := range strings.Lines(logged.String()) {
		var rec struct{ Level, Error string }
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Level == "ERROR" && strings.Contains(rec.Error, "needs the join token") {
			return
		}
	}
	t.Errorf("no error line with the reason of the join in the log:\n%s", logged.String())
}

// serve returns only after the join stopped: a request that came through
// the control service ends before serve returns, and then no connection to
// the control service stays open. This is so when the context ends, and
// also when the HTTP server fails while the context goes on: then serve
// stops the join itself.
func TestServeReturnsAfterTheJoinStopped(t *testing.T) {
	for _, c := range []struct {
		name string
		stop func(cancel context.CancelFunc, ln net.Listener)
		want string
	}{
		{"the context ends", func(cancel context.CancelFunc, _ net.Listener) { cancel() }, ""},
		{"the HTTP server fails", func(_ context.CancelFunc, ln net.Listener) { ln.Close() }, "use of closed network connection"},
	} {
		t.Run(c.name, func(t *testing.T) {
			hub, u := controlService(t)
			d, err := apitest.New(t.TempDir(), 0)
			if err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- serve(ctx, slog.New(slog.DiscardHandler), d.Server, ln,
					&join.Config{Control: u, Token: "tok-a", Cluster: "k8s-a", Version: "test"})
			}()

			through := &client.Client{URL: "http://k8s-a", HTTP: &http.Client{Transport: hub.Transport()}}
			sb, err := through.Create(context.Background(), client.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			started, finished := filepath.Join(dir, "started"), filepath.Join(dir, "finished")
			execErr := make(chan error, 1)
			go func() {
				_, err := through.Exec(context.Background(), sb.ID, client.ExecOptions{
					Cmd: fmt.Sprintf("touch %s; sleep 1; touch %s", started, finished)})
				execErr <- err
			}()
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the command through the control service did not start")
				}
			}

			c.stop(cancel, ln)
			select {
			case err := <-done:
				if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
					t.Errorf("serve: %v, want %q", err, c.want)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("serve did not return: the join did not stop")
			}
			if _, err := os.Stat(finished); err != nil {
				t.Errorf("serve returned while a request through the control service was still running: %v", err)
			}
			if err := <-execErr; err != nil {
				t.Errorf("the request under way when serve stopped: %v", err)
			}
			for deadline := time.Now().Add(10 * time.Second); hub.State("k8s-a").Open != 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("after serve returned, the cluster has %d connections open", hub.State("k8s-a").Open)
				}
			}
		})
	}
}

// With --leader-elect, an operator reconciles only while it holds the lease
// of its release: in a rollout, the new operator waits until the old one
// stops, and two releases in one namespace each have a lease of their own.
func TestTheOperatorWaitsForTheLeaseOfItsRelease(t *testing.T) {
	o := operatorOptions(nil, "boxfork", ":8081", "bf", true)
	if !o.LeaderElection || o.LeaderElectionID != "bf-boxfork-operator" || o.LeaderElectionNamespace != "boxfork" || !o.LeaderElectionReleaseOnCancel {
		t.Errorf("with --leader-elect: election %v, lease %s/%s, released at the stop %v",
			o.LeaderElection, o.LeaderElectionNamespace, o.LeaderElectionID, o.LeaderElectionReleaseOnCancel)
	}
	if other := operatorOptions(nil, "boxfork", ":8081", "bf2", true); other.LeaderElectionID == o.LeaderElectionID {
		t.Errorf("two releases share the lease %s", o.LeaderElectionID)
	}
	if off := operatorOptions(nil, "boxfork", ":8081", "bf", false); off.LeaderElection {
		t.Error("without --leader-elect the operator waits for a lease")
	}
}

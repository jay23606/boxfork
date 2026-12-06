package main

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
	"boxfork/internal/join"
)

// The API service joins a control service as a daemon does: the control
// service reaches its API through the connections that it opens, with no
// API key of its own, while a direct call still needs the key. It reports
// the name and the labels of its flags, and no GPUs. When it stops, its
// connections close.
func TestTheAPIServiceServesItsAPIThroughTheControlService(t *testing.T) {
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

	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(ctl.URL)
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
// service does anything: here, before it looks for the Kubernetes API.
func TestTheAPIServiceRefusesAJoinOverPlainHTTP(t *testing.T) {
	t.Setenv("BOXFORK_API_KEY", apitest.Key)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "no-kubeconfig"))
	base := []string{"--namespace=boxfork", "--release=bf", "--join-token=tok-a", "--cluster-name=k8s-a"}
	err := runAPI(append(base, "--join=http://192.0.2.10:7443"))
	if err == nil || !strings.Contains(err.Error(), "plain text") {
		t.Errorf("a join to http://192.0.2.10: %v, want a refusal of plain text", err)
	}
	// With --join-insecure, the join is permitted: the start goes on, and
	// fails only where the Kubernetes API is looked for.
	err = runAPI(append(base, "--join=http://192.0.2.10:7443", "--join-insecure"))
	if err == nil || strings.Contains(err.Error(), "plain text") {
		t.Errorf("with --join-insecure: %v, want an error of the next step", err)
	}
}

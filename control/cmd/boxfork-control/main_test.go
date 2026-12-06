package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boxfork/control/internal/store"
	"boxfork/internal/join"
)

func TestTokens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	first, err := newToken(dir, "gpu-eu", nil)
	if err != nil || !strings.HasPrefix(first, "bfj_") || len(first) != 52 {
		t.Fatalf("token %q: %v", first, err)
	}
	second, err := newToken(dir, "gpu-eu", nil)
	if err != nil || second == first {
		t.Fatalf("a second token: %q %v", second, err)
	}
	if _, err := newToken(dir, "Not A Name", nil); err == nil {
		t.Fatal("a name that is not a DNS label was taken")
	}
	st, err := store.Open(filepath.Join(dir, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(st.CheckToken("gpu-eu", first), store.ErrRefused) || st.CheckToken("gpu-eu", second) != nil {
		t.Fatal("the new token did not replace the old one")
	}
	st.Close()

	if err := forget([]string{"--data-dir", dir, "gpu-eu"}); err != nil {
		t.Fatal(err)
	}
	if err := forget([]string{"--data-dir", dir, "gpu-eu"}); err == nil || !strings.Contains(err.Error(), "no cluster is named gpu-eu") {
		t.Fatalf("forget twice: %v", err)
	}
}

// --label fixes the labels the cluster may report. It can come before or
// after the name.
func TestTokenLabels(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	for _, args := range [][]string{
		{"--data-dir", dir, "--label", "region=eu", "--label", "cloud=aws", "eu"},
		{"--data-dir", dir, "eu", "--label", "region=eu", "--label", "cloud=aws"},
	} {
		if err := token(args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		st, err := store.Open(filepath.Join(dir, "control.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Seen(join.Hello{Cluster: "eu", Labels: map[string]string{"region": "eu"}}, time.Now()); !errors.Is(err, store.ErrLabels) {
			t.Errorf("%v: a Hello without cloud=aws: %v", args, err)
		}
		if err := st.Seen(join.Hello{Cluster: "eu", Labels: map[string]string{"region": "eu", "cloud": "aws"}}, time.Now()); err != nil {
			t.Errorf("%v: the labels of the token: %v", args, err)
		}
		st.Close()
	}
	for _, args := range [][]string{
		{"--data-dir", dir, "eu", "--label", "novalue"},
		{"--data-dir", dir, "eu", "--label", "a b=c"},
		{"--data-dir", dir, "eu", "extra"},
		{"--data-dir", dir},
	} {
		if err := token(args); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}

func TestServeFlags(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"extra"}, "takes flags only"},
		{[]string{"--wait", "0s"}, "--wait must be more than zero"},
		{[]string{"--tls-cert", "c.pem"}, "go together"},
		{[]string{"--tls-cert", "nope.pem", "--tls-key", "nope.key"}, "reading the TLS certificate"},
	} {
		if err := serve(append(c.args, "--data-dir", t.TempDir())); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
	for addr, want := range map[string]bool{"127.0.0.1:7080": true, "[::1]:7080": true, "localhost:1": true, "0.0.0.0:7080": false, "10.0.0.2:7080": false} {
		if isLoopback(addr) != want {
			t.Errorf("isLoopback(%s) is not %v", addr, want)
		}
	}
}

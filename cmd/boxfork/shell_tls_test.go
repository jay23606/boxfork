package main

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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
)

// certFiles writes a certificate and its key for 127.0.0.1, and gives the
// two paths.
func certFiles(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "boxfork test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// A terminal session on a daemon that serves HTTPS. The daemon serves TLS
// with http.Server.ServeTLS, which offers HTTP/2, and HTTP/2 has no upgrade
// of a connection: its own code refuses the header before the request goes
// out. So the one request that becomes a session goes over HTTP/1.1, while
// every other call of the same client keeps HTTP/2.
func TestAShellSessionOnADaemonThatServesHTTPS(t *testing.T) {
	certPath, keyPath := certFiles(t)
	conf, err := tlsConfig(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	// What each call arrived as, so that the test sees HTTP/2 is really
	// offered and that the session is the one call that leaves it.
	var mu sync.Mutex
	proto := map[string]string{}
	api := d.Server.Handler()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proto[r.Method+" "+r.URL.Path] = r.Proto
		mu.Unlock()
		api.ServeHTTP(w, r)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Served as cmd/boxfork serves it: ServeTLS with the daemon's own
	// configuration.
	srv := &http.Server{Handler: handler, TLSConfig: conf}
	go serveOn(srv, ln)
	t.Cleanup(func() { srv.Close() })

	t.Setenv(client.PinEnv, certPath)
	c, err := client.New("https://"+ln.Addr().String(), apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sb, err := c.Create(ctx, client.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := proto["POST /v1/sandboxes"]
	mu.Unlock()
	if got != "HTTP/2.0" {
		t.Fatalf("the client created the sandbox over %s; this test needs a daemon that offers HTTP/2", got)
	}

	sh, err := c.Shell(ctx, sb.ID, client.ShellOptions{Cols: 100, Rows: 40})
	if err != nil {
		t.Fatalf("a session over HTTPS: %v", err)
	}
	defer sh.Close()
	if _, err := io.WriteString(sh, "exit 7\n"); err != nil {
		t.Fatal(err)
	}
	for {
		_, _, err := sh.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("reading to the end of the session: %v", err)
		}
	}
	if code, ok := sh.ExitCode(); !ok || code != 7 {
		t.Fatalf("the session ended with %d (given: %v), want 7", code, ok)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := proto["POST /v1/sandboxes/"+sb.ID+"/shell"]; !strings.HasPrefix(got, "HTTP/1.") {
		t.Fatalf("the session arrived as %s, want HTTP/1.1", got)
	}
}

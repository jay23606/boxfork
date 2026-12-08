package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:7070": true, "[::1]:7070": true, "localhost:7070": true,
		"0.0.0.0:7070": false, "[::]:7070": false, "10.0.0.5:7070": false, ":7070": false,
	} {
		if got := isLoopback(addr); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

// selfSigned writes a certificate for 127.0.0.1 and its key, and returns the
// two paths and the certificate.
func selfSigned(t *testing.T) (certFile, keyFile string, cert *x509.Certificate) {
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
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, cert
}

func TestTLSConfig(t *testing.T) {
	// Neither file: plain HTTP, and that is not an error.
	if conf, err := tlsConfig("", ""); conf != nil || err != nil {
		t.Fatalf("neither: %v, %v", conf, err)
	}
	certFile, keyFile, cert := selfSigned(t)
	// One without the other is a mistake, not plain HTTP.
	for _, pair := range [][2]string{{certFile, ""}, {"", keyFile}} {
		if conf, err := tlsConfig(pair[0], pair[1]); conf != nil || err == nil || !strings.Contains(err.Error(), "go together") {
			t.Errorf("%q and %q: %v, %v", pair[0], pair[1], conf, err)
		}
	}
	// Nor is a file that cannot be read, or the two the wrong way round.
	if conf, err := tlsConfig(filepath.Join(t.TempDir(), "none.pem"), keyFile); conf != nil || err == nil {
		t.Errorf("a certificate that is not there: %v, %v", conf, err)
	}
	if conf, err := tlsConfig(keyFile, certFile); conf != nil || err == nil {
		t.Errorf("the two swapped: %v, %v", conf, err)
	}

	conf, err := tlsConfig(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if conf.MinVersion < tls.VersionTLS12 {
		t.Errorf("accepts TLS older than 1.2: %x", conf.MinVersion)
	}
	// A server with it is reached over HTTPS by a client that trusts the
	// certificate, and not at all over plain HTTP.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{TLSConfig: conf, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })}
	go serveOn(srv, ln)
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	trusting := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	res, err := trusting.Get("https://" + ln.Addr().String())
	if err != nil {
		t.Fatalf("over HTTPS: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "ok" {
		t.Errorf("over HTTPS: %q", body)
	}
	if res, err := http.Get("http://" + ln.Addr().String()); err == nil {
		if res.StatusCode == http.StatusOK {
			t.Error("the API answered over plain HTTP")
		}
		res.Body.Close()
	}
	// A client that does not know the certificate refuses it.
	if _, err := (&http.Client{Transport: &http.Transport{}}).Get("https://" + ln.Addr().String()); err == nil {
		t.Error("a client accepted a certificate it has no reason to trust")
	}
}

// Without a certificate the same call serves plain HTTP.
func TestServeOnWithoutACertificate(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })}
	go serveOn(srv, ln)
	defer srv.Close()
	res, err := http.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); string(body) != "ok" {
		t.Errorf("over HTTP: %q", body)
	}
}

// The stop ends the sessions first and then the API, and each step gets the
// whole grace. A hangup is a command in a sandbox: a sandbox that answers
// slowly must not take the time that Shutdown gives the requests which are
// still running.
func TestTheStopGivesTheSessionsAndTheRequestsEachTheWholeGrace(t *testing.T) {
	const grace = 200 * time.Millisecond
	// A sandbox that never answers: the hangups take the whole grace of the
	// sessions, as they do when a sandbox is wedged.
	var order []string
	var left time.Duration
	err := stopServing(grace, func(ctx context.Context) {
		order = append(order, "sessions")
		<-ctx.Done()
	}, func(ctx context.Context) error {
		order = append(order, "shutdown")
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("Shutdown was given no deadline")
		}
		left = time.Until(deadline)
		return nil
	})
	if err != nil {
		t.Fatalf("the stop gave %v", err)
	}
	if want := []string{"sessions", "shutdown"}; !slices.Equal(order, want) {
		t.Fatalf("the stop did %v, want %v", order, want)
	}
	if left <= grace/2 {
		t.Fatalf("Shutdown had %v of its %v left; the hangups spent the grace of the requests", left, grace)
	}
}

// Flag parsing stops at the first word that is not a flag. The daemon must
// not start without the flags after it: with HTTPS among them it would
// serve plain HTTP and nobody would be told.
func TestServeRefusesAWordThatIsNotAFlag(t *testing.T) {
	certFile, keyFile, _ := selfSigned(t)
	nowhere := "unix://" + filepath.Join(t.TempDir(), "no-engine.sock")
	for _, args := range [][]string{
		{"--max-sandboxes", "50", "oops", "--tls-cert", certFile, "--tls-key", keyFile},
		{"--", "--tls-cert", certFile, "--tls-key", keyFile},
		{"serve"},
	} {
		args = append([]string{"--docker-host", nowhere, "--data-dir", t.TempDir()}, args...)
		err := serve(args)
		if err == nil || !strings.Contains(err.Error(), "unexpected argument") {
			t.Errorf("serve %v: %v", args, err)
		}
	}
	// With nothing stray it gets as far as looking for the engine, which
	// is not there: the flags themselves were accepted.
	err := serve([]string{"--docker-host", nowhere, "--data-dir", t.TempDir(), "--tls-cert", certFile, "--tls-key", keyFile})
	if err == nil || strings.Contains(err.Error(), "unexpected argument") || !strings.Contains(err.Error(), "container engine") {
		t.Errorf("serve with flags only: %v", err)
	}
}

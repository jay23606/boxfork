package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
)

// A port bridge on a daemon that serves HTTPS. The daemon serves TLS with
// http.Server.ServeTLS, which offers HTTP/2, and HTTP/2 has no upgrade of a
// connection. So the request that becomes a bridge goes over HTTP/1.1,
// while every other call of the same client keeps HTTP/2.
//
// The transport of a bridge is one of its own, because the connection under
// the answer is what EndInput needs. This check is that the transport still
// speaks TLS and still leaves HTTP/2.
func TestAPortBridgeOnADaemonThatServesHTTPS(t *testing.T) {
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
	// offered and that the bridge is the one call that leaves it.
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

	// A program on a port of this machine, which the helper of a sandbox of
	// the test daemon reaches: that daemon runs the helper in this process.
	port := servePort(t, func(conn net.Conn) { io.Copy(conn, conn); conn.Close() })
	b, err := c.Bridge(ctx, sb.ID, port)
	if err != nil {
		t.Fatalf("a bridge over HTTPS: %v", err)
	}
	defer b.Close()
	if _, err := io.WriteString(b, "over tls"); err != nil {
		t.Fatal(err)
	}
	answer := make([]byte, 8)
	if _, err := io.ReadFull(b, answer); err != nil || string(answer) != "over tls" {
		t.Fatalf("the port answered %q, %v; want \"over tls\"", answer, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := proto["POST /v1/sandboxes/"+sb.ID+"/ports/"+strconv.Itoa(port)]; !strings.HasPrefix(got, "HTTP/1.") {
		t.Fatalf("the bridge arrived as %q, want HTTP/1.1", got)
	}
}

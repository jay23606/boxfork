// Command boxfork-testserver serves the daemon's real API on an in-memory
// engine, for testing SDKs and other clients without a container engine. It
// prints one line of JSON with its address and key, and stops when its
// standard input is closed. With --join it also joins a control service, as
// boxfork serve does. With --tls-cert and --tls-key it serves HTTPS exactly
// as the daemon does, so that a client's TLS is tested against the TLS of
// the daemon and not against a stand-in.
//
// Its sandboxes are NOT isolated: commands run as ordinary processes of this
// machine. Never point anything but a test at it.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"

	"boxfork/internal/apitest"
	"boxfork/internal/join"
)

func main() {
	gpus := flag.Int("gpus", 1, "how many pretend GPUs the host has")
	tlsCert := flag.String("tls-cert", "", "certificate file (PEM) to serve the API over HTTPS; needs --tls-key")
	tlsKey := flag.String("tls-key", "", "private key file (PEM) for --tls-cert")
	joinFlags := join.AddFlags(flag.CommandLine)
	flag.Parse()
	joinConf, err := joinFlags.Config("test")
	if err != nil {
		fail(err)
	}
	dir, err := os.MkdirTemp("", "boxfork-testserver-")
	if err != nil {
		fail(err)
	}
	defer os.RemoveAll(dir)
	d, err := apitest.New(dir, *gpus)
	if err != nil {
		fail(err)
	}
	tlsConf, err := tlsConfig(*tlsCert, *tlsKey)
	if err != nil {
		fail(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fail(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	// Pools are filled in the background, as in the daemon itself.
	go d.Manager.WatchPools(ctx)
	scheme := "http://"
	if tlsConf == nil {
		go http.Serve(ln, d.Server.Handler())
	} else {
		scheme = "https://"
		srv := &http.Server{Handler: d.Server.Handler(), TLSConfig: tlsConf}
		go srv.ServeTLS(ln, "", "")
	}
	joined := make(chan struct{})
	if joinConf != nil {
		joinConf.Log = slog.New(slog.NewTextHandler(os.Stderr, nil))
		if d.GPUs != nil {
			joinConf.GPUs = func(ctx context.Context) []join.GPU { return join.GPUs(d.GPUs.Status(ctx)) }
		}
		go func() {
			defer close(joined)
			if err := join.Serve(ctx, *joinConf, d.Server.TrustedHandler()); err != nil {
				joinConf.Log.Error("the join to the control service stopped", "error", err)
			}
		}()
	} else {
		close(joined)
	}
	json.NewEncoder(os.Stdout).Encode(map[string]string{"url": scheme + ln.Addr().String(), "key": apitest.Key, "dir": dir})
	io.Copy(io.Discard, os.Stdin)
	stop()
	<-joined
}

// tlsConfig reads the certificate the API is served with, as the daemon's
// own tlsConfig does: both files or neither, and TLS 1.2 at the least.
func tlsConfig(certFile, keyFile string) (*tls.Config, error) {
	if certFile == "" && keyFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, errors.New("--tls-cert and --tls-key go together: give both, or neither for plain HTTP")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("reading the TLS certificate: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "boxfork-testserver:", err)
	os.Exit(1)
}

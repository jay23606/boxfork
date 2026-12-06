// Command boxfork-testserver serves the daemon's real API on an in-memory
// engine, for testing SDKs and other clients without a container engine. It
// prints one line of JSON with its address and key, and stops when its
// standard input is closed. With --join it also joins a control service, as
// boxfork serve does.
//
// Its sandboxes are NOT isolated: commands run as ordinary processes of this
// machine. Never point anything but a test at it.
package main

import (
	"context"
	"encoding/json"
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fail(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	// Pools are filled in the background, as in the daemon itself.
	go d.Manager.WatchPools(ctx)
	go http.Serve(ln, d.Server.Handler())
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
	json.NewEncoder(os.Stdout).Encode(map[string]string{"url": "http://" + ln.Addr().String(), "key": apitest.Key, "dir": dir})
	io.Copy(io.Discard, os.Stdin)
	stop()
	<-joined
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "boxfork-testserver:", err)
	os.Exit(1)
}

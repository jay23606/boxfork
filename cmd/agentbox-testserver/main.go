// Command agentbox-testserver serves the daemon's real API on an in-memory
// engine, for testing SDKs and other clients without a container engine. It
// prints one line of JSON with its address and key, and stops when its
// standard input is closed.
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
	"net"
	"net/http"
	"os"

	"agentbox/internal/apitest"
)

func main() {
	gpus := flag.Int("gpus", 1, "how many pretend GPUs the host has")
	flag.Parse()
	dir, err := os.MkdirTemp("", "agentbox-testserver-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentbox-testserver:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)
	d, err := apitest.New(dir, *gpus)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentbox-testserver:", err)
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentbox-testserver:", err)
		os.Exit(1)
	}
	// Pools are filled in the background, as in the daemon itself.
	go d.Manager.WatchPools(context.Background())
	go http.Serve(ln, d.Server.Handler())
	json.NewEncoder(os.Stdout).Encode(map[string]string{"url": "http://" + ln.Addr().String(), "key": apitest.Key, "dir": dir})
	io.Copy(io.Discard, os.Stdin)
}

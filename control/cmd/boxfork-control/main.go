// Command boxfork-control is the control service: one address for the API of
// many boxfork daemons, each in a cluster or on a machine of its own. The
// daemons dial out to it, so none needs an open port. It keeps its state in
// one SQLite file.
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"boxfork/control/internal/router"
	"boxfork/control/internal/store"
	"boxfork/internal/apikey"
	"boxfork/internal/join"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `boxfork-control serves the API of many boxfork daemons at one address.

Usage:
  boxfork-control serve [flags]           run the control service
  boxfork-control token [flags] <name>    make a join token for a cluster and print it;
                                          --label key=value fixes the labels it may report
  boxfork-control forget [flags] <name>   remove a cluster; its daemon can no longer join
  boxfork-control version                 print the version

A daemon joins with:
  boxfork serve --join https://<control address> --cluster-name <name> --join-token <token>
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch name, args := os.Args[1], os.Args[2:]; name {
	case "serve":
		err = serve(args)
	case "token":
		err = token(args)
	case "forget":
		err = forget(args)
	case "version", "-v", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "boxfork-control: unknown command %q\n\n%s", name, usage)
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "boxfork-control:", err)
		os.Exit(1)
	}
}

func defaultDataDir() string {
	if d := os.Getenv("BOXFORK_CONTROL_DATA_DIR"); d != "" {
		return d
	}
	if os.Geteuid() == 0 {
		return "/var/lib/boxfork-control"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".boxfork-control"
	}
	return filepath.Join(home, ".boxfork-control")
}

// openStore opens the state file in the data directory, making both if
// they do not exist.
func openStore(dir string) (*store.Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return store.Open(filepath.Join(dir, "control.db"))
}

func serve(args []string) error {
	fl := flag.NewFlagSet("boxfork-control serve", flag.ContinueOnError)
	listen := fl.String("listen", "127.0.0.1:7080", "address to serve the API and to take the daemons' connections on")
	dataDir := fl.String("data-dir", defaultDataDir(), "where the API key and the state file control.db are kept (default: $BOXFORK_CONTROL_DATA_DIR, then a folder of this user)")
	tlsCert := fl.String("tls-cert", "", "certificate file (PEM, with its chain) to serve over HTTPS; needs --tls-key")
	tlsKey := fl.String("tls-key", "", "private key file (PEM) for --tls-cert")
	wait := fl.Duration("wait", join.DefaultWait, "how long a call waits for a cluster that has no connection open, such as just after a restart; a cluster gone for longer fails at once")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q: boxfork-control serve takes flags only", fl.Arg(0))
	}
	if *wait <= 0 {
		return errors.New("--wait must be more than zero")
	}
	tlsConf, err := tlsConfig(*tlsCert, *tlsKey)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := openStore(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	keyPath := filepath.Join(*dataDir, "api-key")
	key, created, err := apikey.Load(keyPath)
	if err != nil {
		return err
	}
	hub := join.NewHub(log)
	rt := &router.Server{Store: st, Hub: hub, Key: key, Version: version, Log: log, Wait: *wait}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: rt.Handler(), TLSConfig: tlsConf, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go rt.Sweep(ctx, 5*time.Minute)
	clusters, _ := st.Clusters()
	log.Info("boxfork-control is serving", "address", ln.Addr().String(), "https", tlsConf != nil, "clusters", len(clusters), "data_dir", *dataDir)
	if tlsConf == nil && !isLoopback(ln.Addr().String()) {
		log.Warn("the control service is reachable from other machines over plain HTTP: keys, join tokens and everything sent travel unencrypted. Use --tls-cert and --tls-key, or listen on 127.0.0.1.")
	}
	if created {
		if st, err := os.Stderr.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprintf(os.Stderr, "\nA new API key was created. It is shown this once and kept in %s\n\n    %s\n\n", keyPath, key)
		} else {
			log.Info("a new API key was created; read it from its file", "file", keyPath)
		}
	}

	errc := make(chan error, 1)
	go func() {
		if tlsConf != nil {
			errc <- srv.ServeTLS(ln, "", "")
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// The sandboxes are not here: they run on in their clusters, and the
	// daemons dial again until a control service takes them.
	log.Info("shutting down; the sandboxes keep running in their clusters")
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hub.Close()
	if err := srv.Shutdown(shut); err != nil {
		srv.Close()
	}
	return nil
}

func token(args []string) error {
	fl := flag.NewFlagSet("boxfork-control token", flag.ContinueOnError)
	dataDir := fl.String("data-dir", defaultDataDir(), "the data directory of the control service")
	var labels map[string]string
	fl.Func("label", "a label the cluster must report, as key=value, such as region=eu-west-1; may be repeated. With none, the daemon of the cluster reports the labels it likes", func(v string) error {
		k, val, err := join.ParseLabel(v)
		if err != nil {
			return err
		}
		if labels == nil {
			labels = map[string]string{}
		}
		labels[k] = val
		return nil
	})
	if err := fl.Parse(args); err != nil {
		return err
	}
	// The flags can also come after the name.
	name := fl.Arg(0)
	if err := fl.Parse(fl.Args()[min(1, fl.NArg()):]); err != nil {
		return err
	}
	if name == "" || fl.NArg() > 0 {
		return errors.New("give the name of the cluster, and flags only besides: boxfork-control token [--label key=value]... <name>")
	}
	tok, err := newToken(*dataDir, name, labels)
	if err != nil {
		return err
	}
	// The file keeps only its hash: this is the one time it is shown.
	fmt.Println(tok)
	return nil
}

// newToken makes a join token for the cluster, adding the cluster if it is
// new, and records its hash and the labels it permits (nil: any) in the
// state file of dir.
func newToken(dir, cluster string, labels map[string]string) (string, error) {
	st, err := openStore(dir)
	if err != nil {
		return "", err
	}
	defer st.Close()
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := "bfj_" + hex.EncodeToString(raw[:])
	return tok, st.SetToken(cluster, tok, labels)
}

func forget(args []string) error {
	fl := flag.NewFlagSet("boxfork-control forget", flag.ContinueOnError)
	dataDir := fl.String("data-dir", defaultDataDir(), "the data directory of the control service")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() != 1 {
		return errors.New("give the name of the cluster: boxfork-control forget <name>")
	}
	st, err := openStore(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	was, err := st.Forget(fl.Arg(0))
	if err == nil && !was {
		err = fmt.Errorf("no cluster is named %s", fl.Arg(0))
	}
	return err
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// tlsConfig reads the certificate the API is served with. Both files or
// neither: neither means plain HTTP.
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

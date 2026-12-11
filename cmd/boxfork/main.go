// Command boxfork is the sandbox daemon.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"boxfork/internal/api"
	"boxfork/internal/apikey"
	"boxfork/internal/client"
	"boxfork/internal/engine"
	"boxfork/internal/engine/process"
	"boxfork/internal/gpu"
	"boxfork/internal/guestbin"
	"boxfork/internal/hostfw"
	"boxfork/internal/join"
	"boxfork/internal/sandbox"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usageHead = `boxfork runs isolated CPU and GPU sandboxes for AI agents.

Usage:
  boxfork serve [flags]   run the daemon
  boxfork mcp [flags]     serve the sandbox tools to an agent over MCP (stdio)
  boxfork version         print the version

Commands that talk to a running daemon:
`

const usageTail = `
Every command takes -h. Commands that talk to a daemon take --url, --key and
--json, and read BOXFORK_URL and BOXFORK_API_KEY.
`

func usage() string {
	var b strings.Builder
	b.WriteString(usageHead)
	for _, name := range order {
		fmt.Fprintf(&b, "  boxfork %-43s %s\n", commands[name].usage, commands[name].about)
	}
	b.WriteString(usageTail)
	return b.String()
}

func fatal(err error) {
	var status exitError
	if errors.As(err, &status) {
		os.Exit(int(status))
	}
	// The text of an error can come from a sandbox: a path in the message of
	// the helper, or a name of a file. plain shows what such text would
	// otherwise do to the terminal of the person.
	fmt.Fprintln(os.Stderr, "boxfork:", plainText(err.Error()))
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage())
		os.Exit(2)
	}
	name, args := os.Args[1], os.Args[2:]
	switch name {
	case "serve":
		if err := serve(args); err != nil {
			fatal(err)
		}
	case "mcp":
		if err := runMCP(args); err != nil {
			fatal(err)
		}
	case "version", "-v", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Print(usage())
	default:
		if _, ok := commands[name]; !ok {
			fmt.Fprintf(os.Stderr, "boxfork: unknown command %q\n\n%s", name, usage())
			os.Exit(2)
		}
		if err := runCommand(name, args); err != nil {
			fatal(err)
		}
	}
}

func defaultDataDir() string { return client.DefaultDataDir() }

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

func serve(args []string) error {
	fl := flag.NewFlagSet("boxfork serve", flag.ContinueOnError)
	listen := fl.String("listen", "127.0.0.1:7070", "address to serve the API on")
	dataDir := fl.String("data-dir", defaultDataDir(), "where the API key and sandbox state are kept")
	dockerHost := fl.String("docker-host", "", "container engine address (default: $DOCKER_HOST, then "+engine.DefaultDockerHost+")")
	isolation := fl.String("isolation", "auto", "auto (gVisor if installed), gvisor (required), container (shared kernel, trusted code only), or process (no container at all: a sandbox is a folder and a Linux user of its own, for a machine where boxfork cannot make containers; your own code only)")
	image := fl.String("default-image", "ubuntu:24.04", "image for sandboxes that do not name one")
	timeout := fl.Duration("default-timeout", 5*time.Minute, "lifetime of sandboxes that do not set one")
	maxTimeout := fl.Duration("max-timeout", 0, "longest lifetime a sandbox may ask for (0 = no limit)")
	maxSandboxes := fl.Int("max-sandboxes", 0, "most sandboxes at once (0 = no limit)")
	maxSnapshots := fl.Int("max-snapshots", 0, "most kept snapshots at once (0 = no limit)")
	gpuDriver := fl.String("gpu-driver", "nvidia", "how GPUs are attached: nvidia (NVIDIA Container Toolkit) or cdi")
	gpuBusyMB := fl.Int("gpu-busy-mb", 512, "treat a free GPU as taken by another program at or above this much used memory, in MiB (0 = off)")
	gpuIdle := fl.Duration("gpu-idle-suspend", 0, "suspend a GPU sandbox that has sat idle this long, such as 15m: its files are kept, its GPUs freed, and its next use brings it back; a sandbox can set its own time (0 = never)")
	maxVolumes := fl.Int("max-volumes", 0, "most volumes at once (0 = no limit)")
	pidsLimit := fl.Int64("pids-limit", 4096, "most processes one sandbox may have at once")
	maxPooled := fl.Int("max-pooled", sandbox.DefaultMaxPooled, "most sandboxes kept ready in all pools together; they are not counted by --max-sandboxes (0 = keep none ready)")
	connectionIdle := fl.Duration("connection-idle", sandbox.DefaultConnectionIdle, "how long a sandbox's connection for commands is kept after its last command, which is what makes the commands that follow fast (0 = every command gets a connection of its own)")
	var defaultVolumes mountFlag
	fl.Var(&defaultVolumes, "volume", "volume to mount into every new sandbox, as name:/path, or name:/path:ro for read-only, such as models:/models:ro for a model cache all sandboxes share; made if it does not exist; may be repeated")
	tlsCert := fl.String("tls-cert", "", "certificate file (PEM, with its chain) to serve the API over HTTPS; needs --tls-key")
	tlsKey := fl.String("tls-key", "", "private key file (PEM) for --tls-cert")
	var dns addrFlag
	fl.Var(&dns, "dns", "name server for sandboxes, as an IP address; may be repeated (default: the ones the container engine uses)")
	var passEnv nameFlag
	fl.Var(&passEnv, "pass-env", "with --isolation process: the name of a variable of this daemon's environment that every sandbox gets as well, beside PATH, LD_LIBRARY_PATH, LANG, LC_ALL, TZ and the NVIDIA_* and CUDA_* variables; may be repeated")
	blockMetadata := fl.String("block-metadata", metaAuto, "keep sandboxes from the cloud's metadata service, which hands out the machine's credentials: auto (where the daemon can set the machine's firewall, with a warning where it cannot), require (do not start where it cannot), or off")
	gpuCheck := fl.String("gpu-check", sandbox.GPUCheckAuto, "ask each new GPU sandbox which GPUs it sees: auto (remove it on a wrong answer, accept one that cannot look), require (remove that one too), or off")
	joinFlags := join.AddFlags(fl)
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	// Flag parsing stops at the first word that is not a flag and drops the
	// rest. A daemon that carried on would run without the settings after
	// that word, HTTPS among them.
	if fl.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q: boxfork serve takes flags only, and every flag after this word would have been ignored", fl.Arg(0))
	}
	// Read before anything is started: a daemon told to use HTTPS must not
	// come up on plain HTTP because of a wrong path.
	tlsConf, err := tlsConfig(*tlsCert, *tlsKey)
	if err != nil {
		return err
	}
	if *gpuDriver != "nvidia" && *gpuDriver != "cdi" {
		return fmt.Errorf("unknown --gpu-driver %q: use nvidia or cdi", *gpuDriver)
	}
	if *gpuCheck != sandbox.GPUCheckAuto && *gpuCheck != sandbox.GPUCheckRequire && *gpuCheck != sandbox.GPUCheckOff {
		return fmt.Errorf("unknown --gpu-check %q: use auto, require or off", *gpuCheck)
	}
	if *blockMetadata != metaAuto && *blockMetadata != metaRequire && *blockMetadata != metaOff {
		return fmt.Errorf("unknown --block-metadata %q: use auto, require or off", *blockMetadata)
	}
	if *gpuIdle != 0 && *gpuIdle < sandbox.MinSuspendAfter {
		return fmt.Errorf("--gpu-idle-suspend must be 0 or at least %s", sandbox.MinSuspendAfter)
	}
	if *timeout <= 0 {
		return errors.New("--default-timeout must be more than zero; a sandbox that should never expire asks for that itself, with a timeout of 0")
	}
	if *maxTimeout < 0 {
		return errors.New("--max-timeout cannot be negative")
	}
	joinConf, err := joinFlags.Config(version)
	if err != nil {
		return err
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var (
		eng      engine.Engine
		einfo    engine.Info
		runtime  string
		iso      = *isolation
		remote   bool
		facts    *process.Facts
		imageRef = *image
	)
	if len(passEnv) > 0 && iso != sandbox.IsolationProcess {
		return fmt.Errorf("--pass-env needs --isolation process: a sandbox of another mode is a container of an image, and its environment is the image's, not this daemon's")
	}
	if iso == sandbox.IsolationProcess {
		// No container engine at all: the mode is for a machine where
		// boxfork cannot make one.
		set := map[string]bool{}
		fl.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if err := processFlags(set, *blockMetadata, *gpuCheck, *gpuDriver, *pidsLimit); err != nil {
			return err
		}
		// A sandbox of this mode has no image: it runs the programs of this
		// container. The name says so, and it is the only one a create
		// request may give.
		imageRef = sandbox.ProcessImage
		if !set["gpu-check"] {
			// The engine checks the GPUs itself: it refuses a GPU whose
			// device file it cannot find, and Landlock, not what a sandbox
			// sees, keeps the sandbox to its own. Asked from inside, a
			// sandbox without nvidia-smi has no way to look, as it may not
			// list /dev.
			*gpuCheck = sandbox.GPUCheckOff
		}
		root := filepath.Join(*dataDir, "process")
		// The helper of this build is put on the machine before any process
		// of a sandbox starts: an earlier build's launcher would not read
		// the spec this build gives it.
		helper, err := guestbin.For(goruntime.GOARCH)
		if err != nil {
			return err
		}
		peng, err := process.New(process.Config{
			Root: root, Image: imageRef, MaxProcs: int(*pidsLimit), MaxFiles: processMaxFiles,
			Inherit: process.Inherited(os.Environ(), passEnv), Helper: helper, Log: log,
		})
		if err != nil {
			return err
		}
		eng = peng
		if einfo, err = eng.Info(ctx); err != nil {
			return err
		}
		f := peng.Facts()
		facts = &f
		log.Warn("sandboxes are not containers in this mode: each one is a folder and a Linux user of its own, and its programs are processes of this container. The kernel of this machine is open to every sandbox, there is no limit on memory or CPU, and all sandboxes share one network. Run only code you trust. See docs/security.md.",
			"landlock_abi", f.LandlockABI, "ports_enforced", f.Ports, "kernel", f.Kernel, "root", root)
		if !f.Ports {
			log.Warn("this kernel does not hold a sandbox to its own range of TCP ports, so a sandbox can listen on a port of another sandbox's range, and a sandbox with its network off cannot be made at all. The port bridge is still held to the range by the daemon. It needs Landlock ABI 4 and a kernel that enforces it.",
				"landlock_abi", f.LandlockABI, "measured", f.PortsWhy)
		}
	} else {
		dockerEng, err := engine.NewDocker(*dockerHost)
		if err != nil {
			return err
		}
		if einfo, err = dockerEng.Info(ctx); err != nil {
			return fmt.Errorf("%w\nboxfork needs a running container engine such as Docker", err)
		}
		det, err := sandbox.Detect(ctx, dockerEng, *isolation, *image, guestbin.For)
		if err != nil {
			return err
		}
		runtime, iso, remote = det.Runtime, det.Isolation, dockerEng.Remote()
		if det.Note != "" {
			log.Warn(det.Note)
		}
		if iso == sandbox.IsolationContainer {
			log.Warn("gVisor is not in use: sandboxes share the host kernel. Run only code you trust, or install gVisor (runsc).")
		}
		eng = dockerEng
	}

	// Which name servers sandboxes get, and where they come from. The
	// resolver files of the machine are read once, here: a change to them
	// needs a restart of the daemon, which also replaces the sandboxes that
	// wait in pools, because they hold the servers of before.
	servers, from := nameServers(dns, iso == sandbox.IsolationGVisor, hostResolv, stubResolv)
	if facts != nil {
		// No engine named them: a sandbox of this mode is a process of this
		// container and reads this container's own resolver file.
		servers, from = nil, fromContainer
	}
	// Only what the machine named is a fallback. What --dns named is given
	// to every sandbox, through Config.DNS.
	var hostDNS []string
	if from != fromFlag {
		hostDNS = servers
	}
	switch from {
	case fromFlag:
		log.Info("sandboxes get the name servers of --dns", "name_servers", strings.Join(servers, " "))
	case fromEngine:
		log.Info("sandboxes keep the name servers the container engine gives them")
	case fromContainer:
		log.Info("sandboxes read the name servers of the container the daemon runs in, which is one file for all of them")
	case fromNone:
		log.Warn("names will not resolve in sandboxes unless the container engine names a name server a sandbox can reach: the resolver files of this machine name none. Start the daemon with --dns <address> for each name server sandboxes should use.")
	default:
		log.Info("sandboxes get the name servers the container engine forwards to, and these of this machine where it forwards to none a sandbox can reach", "name_servers", strings.Join(servers, " "), "source", from)
	}

	alloc, err := gpu.NewAllocator(ctx, gpu.NvidiaSMI{}, *gpuBusyMB)
	if err != nil {
		return fmt.Errorf("reading this host's GPUs: %w", err)
	}
	if alloc.Count() == 0 {
		alloc = nil
	}

	key, created, err := apikey.Load(filepath.Join(*dataDir, "api-key"))
	if err != nil {
		return err
	}

	guard := &metadataGuard{
		mode:    *blockMetadata,
		subnets: func(ctx context.Context) ([]string, error) { return eng.NetworkSubnets(ctx, sandbox.NetworkName) },
		run:     hostfw.Exec,
		remote:  remote,
		linux:   goruntime.GOOS == "linux",
		log:     log,
	}
	// To the manager zero means "the default", so none is said as -1.
	connIdle := *connectionIdle
	if connIdle <= 0 {
		connIdle = -1
	}
	pooled := *maxPooled
	if pooled <= 0 {
		pooled = -1
	}
	// The process isolation mode holds a sandbox to no number of CPUs and
	// no amount of memory, so a sandbox there reports neither.
	noLimits := ""
	if facts != nil {
		noLimits = processNoLimits
	}
	mgr, err := sandbox.New(ctx, sandbox.Config{
		Engine:         eng,
		NetworkReady:   guard.ensure,
		GPUs:           alloc,
		Helper:         guestbin.For,
		StatePath:      filepath.Join(*dataDir, "state.json"),
		Runtime:        runtime,
		Isolation:      iso,
		PidsLimit:      *pidsLimit,
		GPUDriver:      *gpuDriver,
		GPUCheck:       *gpuCheck,
		GPUIdleSuspend: *gpuIdle,
		DefaultImage:   imageRef,
		DefaultTimeout: *timeout,
		MaxTimeout:     *maxTimeout,
		MaxSandboxes:   *maxSandboxes,
		MaxSnapshots:   *maxSnapshots,
		MaxVolumes:     *maxVolumes,
		MaxPooled:      pooled,
		ConnectionIdle: connIdle,
		Version:        version,
		DefaultVolumes: defaultVolumes,
		DNS:            dns,
		HostDNS:        hostDNS,
		NoLimits:       noLimits,
		Log:            log,
	})
	if err != nil {
		return err
	}
	netIsolated, err := mgr.CheckNetwork(ctx)
	if err != nil {
		return err
	}
	if !netIsolated {
		log.Warn("this container engine does not block traffic between sandboxes: a sandbox with networking on can connect to the others. Docker supports the setting; Podman does not. Create sandboxes with the network off where that matters.")
	}
	// After the network check: the rules are for the network's own range.
	if err := guard.start(ctx); err != nil {
		return err
	}
	go guard.watch(ctx, 30*time.Second)
	noSnapshots := mgr.CheckSnapshots(ctx)
	if noSnapshots != "" {
		log.Warn("snapshot and fork are switched off: " + noSnapshots)
		if *gpuIdle > 0 {
			log.Warn("--gpu-idle-suspend has no effect on this host: suspending a sandbox rests on saving its files, which does not work here")
		}
	}
	go mgr.Watch(ctx)

	gpus := 0
	if alloc != nil {
		gpus = alloc.Count()
	}
	srv := &api.Server{
		Manager: mgr, GPUs: alloc, Key: key, Log: log, MetadataBlocked: guard.Blocked,
		Info: api.Info{Version: version, Isolation: iso, Kernel: landlockInfo(facts), NetworkIsolated: netIsolated, Snapshots: noSnapshots == "", Engine: einfo.Product, EngineVersion: einfo.Version, GPUs: gpus, NameServers: servers, NameServersFrom: from},
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{Handler: srv.Handler(), TLSConfig: tlsConf, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}

	log.Info("boxfork is serving", "address", ln.Addr().String(), "https", tlsConf != nil, "isolation", iso, "network_isolated", netIsolated, "metadata_blocked", guard.Blocked(), "snapshots", noSnapshots == "", "gpus", gpus, "sandboxes", len(mgr.List()), "data_dir", *dataDir)
	if tlsConf == nil && !isLoopback(ln.Addr().String()) {
		log.Warn("the API is reachable from other machines over plain HTTP: the key and everything sent travel unencrypted. Put it behind TLS or listen on 127.0.0.1.")
	}
	if created {
		keyPath := filepath.Join(*dataDir, "api-key")
		// The key itself is shown only to a person at a terminal. Output
		// that goes to a file or a log collector gets the path instead.
		if st, err := os.Stderr.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprintf(os.Stderr, "\nA new API key was created. It is shown this once and kept in %s\n\n    %s\n\n", keyPath, key)
		} else {
			log.Info("a new API key was created; read it from its file", "file", keyPath)
		}
	}

	joined := make(chan struct{})
	if joinConf != nil {
		joinConf.Log = log
		if alloc != nil {
			joinConf.GPUs = func(ctx context.Context) []join.GPU { return join.GPUs(alloc.Status(ctx)) }
		}
		log.Info("joining a control service", "control", joinConf.Control.Redacted(), "cluster", joinConf.Cluster, "labels", joinConf.Labels)
		go func() {
			defer close(joined)
			if err := join.Serve(ctx, *joinConf, srv.TrustedHandler()); err != nil {
				log.Error("the join to the control service stopped", "error", err)
			}
		}()
	} else {
		close(joined)
	}

	errc := make(chan error, 1)
	go func() { errc <- serveOn(httpSrv, ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	defer func() { <-joined }()
	// Sandboxes are left running: they are recorded and picked up again on
	// the next start. Only the API stops.
	log.Info("shutting down; sandboxes keep running")
	if err := stopServing(stopGrace, mgr.EndSessions, httpSrv.Shutdown); err != nil {
		httpSrv.Close()
	}
	return nil
}

// stopGrace is how long the stop waits for the sessions to end, and then how
// long it waits for the requests that are still running.
const stopGrace = 5 * time.Second

// stopServing ends the terminal sessions of the daemon and then stops the
// API. Each step gets the whole grace, and the one for the requests starts
// once the sessions are ended.
//
// A terminal session has an upgraded connection, which Shutdown does not
// end: it waits for requests to finish and a session is not a request. Its
// client loses the connection with this daemon all the same, so the program
// of each session is ended first. The engine keeps the terminal of the exec
// open, so nothing in the sandbox sees a hangup otherwise, and such a
// program keeps its sandbox from being suspended.
//
// The two budgets are apart because each hangup is a command in a sandbox: a
// sandbox that answers slowly must not take the time that the requests get.
func stopServing(grace time.Duration, endSessions func(context.Context), shutdown func(context.Context) error) error {
	sessCtx, cancelSessions := context.WithTimeout(context.Background(), grace)
	endSessions(sessCtx)
	cancelSessions()
	shutCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	return shutdown(shutCtx)
}

// serveOn serves over HTTPS when the server was given a certificate, and
// over plain HTTP otherwise.
func serveOn(srv *http.Server, ln net.Listener) error {
	if srv.TLSConfig != nil {
		return srv.ServeTLS(ln, "", "")
	}
	return srv.Serve(ln)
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

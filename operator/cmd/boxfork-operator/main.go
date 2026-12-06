// Command boxfork-operator runs boxfork on Kubernetes. It is one binary with
// two modes, which the Helm chart runs as two Deployments from one image:
//
//	boxfork-operator operator   reconciles each Sandbox into a pod
//	boxfork-operator api        serves boxfork's HTTP API on Sandboxes
//	boxfork-operator agent      saves the files of the sandboxes of its node
//
// Each mode has a service account of its own, with only the rights it needs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"boxfork/internal/api"
	"boxfork/internal/join"
	"boxfork/internal/sandbox"
	"boxfork/operator/api/v1alpha1"
	"boxfork/operator/internal/controller"
	"boxfork/operator/internal/kubeengine"
)

// version is set at build time: -ldflags "-X main.version=..."
var version = "dev"

const usage = `usage: boxfork-operator <mode> [flags]

modes:
  operator   reconcile each Sandbox into a pod
  api        serve boxfork's HTTP API on Sandboxes
  agent      save the files of the sandboxes of this node (SandboxSnapshot)
  version    print the version`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "operator":
		err = runOperator(os.Args[2:])
	case "api":
		err = runAPI(os.Args[2:])
	case "agent":
		err = runAgent(os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "boxfork-operator:", err)
		os.Exit(1)
	}
}

// newLog is the JSON log of either mode. controller-runtime and client-go
// write to it too, so that every line has one form.
func newLog() *slog.Logger {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	l := logr.FromSlogHandler(log.Handler())
	ctrl.SetLogger(l)
	klog.SetLogger(l)
	return log
}

func newScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, v1alpha1.AddToScheme(s)
}

func parse(fl *flag.FlagSet, args []string) error {
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q: the flags after it would have been ignored", fl.Arg(0))
	}
	return nil
}

func runOperator(args []string) error {
	fl := flag.NewFlagSet("boxfork-operator operator", flag.ContinueOnError)
	namespace := fl.String("namespace", os.Getenv("POD_NAMESPACE"), "the namespace whose Sandboxes are reconciled")
	release := fl.String("release", "", "the release of the chart: Sandboxes labelled "+v1alpha1.LabelRelease+" for another release are left to its operator")
	helperImage := fl.String("helper-image", "", "the image that puts the boxfork helper in each sandbox pod")
	health := fl.String("health-address", ":8081", "address of the /healthz and /readyz endpoints")
	policyCheck := fl.Bool("network-policy-check", false, "check that the network policy of sandboxes applies to each running pod (condition NetworkPolicy); the API service waits for it")
	probeTimeout := fl.Duration("network-probe-timeout", 500*time.Millisecond, "how long a pod has to answer the network policy check")
	pullSecret := fl.String("image-pull-secret", "", "the secret each sandbox pod logs in to the registry of snapshots with")
	podSecurity := fl.Bool("pod-security-check", true, "at the start, show that the namespace admits the pod of a sandbox and refuses the same pod with a hostPath (dry runs); do not start if it admits a hostPath")
	disk := fl.String("sandbox-ephemeral-storage", "", "the most disk each sandbox writes, its files and its logs, such as 10Gi; the kubelet evicts a sandbox that writes more (empty: no limit)")
	moves := fl.Bool("move-on-drain", false, "move each running sandbox off a node that is cordoned or that an autoscaler marks to be removed: the node agent saves its files, and its next pod starts from them on another node; each Sandbox gets a PodDisruptionBudget that refuses the eviction of its pod meanwhile (needs the node agent). Off, the operator deletes the budgets it made and ends each move under way")
	saveTimeout := fl.Duration("move-save-timeout", 5*time.Minute, "the longest a move waits for the node agent to save the files of a sandbox; then the move fails and the sandbox stays")
	startTimeout := fl.Duration("move-start-timeout", 5*time.Minute, "the longest a move waits for the next pod of a sandbox to run; then the next pod is deleted, the move fails and the sandbox stays")
	leaderElect := fl.Bool("leader-elect", false, "reconcile only while this operator holds the lease <release>-boxfork-operator in the namespace: one operator runs at a time, also in a rollout")
	agentNamespace := fl.String("agent-namespace", "", "the namespace of the node agents: a move off a node where no agent runs fails at once, and says so (empty: no check)")
	if err := parse(fl, args); err != nil {
		return err
	}
	var ephemeral resource.Quantity
	if *disk != "" {
		q, err := resource.ParseQuantity(*disk)
		if err != nil {
			return fmt.Errorf("--sandbox-ephemeral-storage: %w", err)
		}
		ephemeral = q
	}
	if *namespace == "" || *helperImage == "" {
		return errors.New("--namespace and --helper-image are required")
	}
	log := newLog()

	scheme, err := newScheme()
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, operatorOptions(scheme, *namespace, *health, *release, *leaderElect))
	if err != nil {
		return err
	}
	ctx := ctrl.SetupSignalHandler()
	r := &controller.SandboxReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: scheme, HelperImage: *helperImage, Release: *release, PullSecret: *pullSecret,
		EphemeralStorage: ephemeral, Moves: *moves, SaveTimeout: *saveTimeout, StartTimeout: *startTimeout}
	if *moves && *agentNamespace != "" {
		r.AgentOn = controller.AgentOn(mgr.GetAPIReader(), *agentNamespace, *release)
	}
	if *podSecurity {
		// A write goes to the API server: the cache is not needed yet.
		if err := r.CheckPodSecurity(ctx, *namespace); err != nil {
			return err
		}
	}
	if *policyCheck {
		own := types.NamespacedName{Namespace: *namespace, Name: os.Getenv("POD_NAME")}
		if own.Name == "" {
			return errors.New("--network-policy-check needs the operator's own pod name in $POD_NAME")
		}
		direct, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			return err
		}
		d := net.Dialer{Timeout: *probeTimeout}
		if err := controller.ProveProbe(ctx, direct, d.DialContext, own, *helperImage, 3*time.Minute, time.Second); err != nil {
			*policyCheck = false
			log.Error("the network policy check is OFF: the operator could not show that a pod no network policy covers answers it, "+
				"so a sandbox's pod that does not answer would not show that its policy applies. The API service gets no NetworkPolicy "+
				"condition: it reports sandboxes as not kept apart, and makes a sandbox without network only with the gVisor "+
				"RuntimeClass that has no network.", "error", err)
		} else {
			r.ProbeNetwork = controller.PolicyProbe(d.DialContext)
		}
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	log.Info("boxfork-operator is reconciling Sandboxes", "namespace", *namespace, "helper_image", *helperImage,
		"network_policy_check", *policyCheck, "pod_security_check", *podSecurity, "move_on_drain", *moves, "version", version)
	return mgr.Start(ctx)
}

// operatorOptions are the options of the operator's manager. With
// leaderElect, it reconciles only while it holds the lease of its release,
// and lets the lease go when it stops, so that the next operator need not
// wait for the lease to expire.
func operatorOptions(scheme *runtime.Scheme, namespace, health, release string, leaderElect bool) ctrl.Options {
	return ctrl.Options{
		Scheme:                        scheme,
		Cache:                         cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
		HealthProbeBindAddress:        health,
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		LeaderElection:                leaderElect,
		LeaderElectionID:              strings.TrimPrefix(release+"-boxfork-operator", "-"),
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
	}
}

// hostPort is the host:port of a server's address, such as the API server's
// https://10.96.0.1:443.
func hostPort(raw string) (string, error) {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Port() != "" {
		return u.Host, nil
	}
	port := "443"
	if u.Scheme == "http" {
		port = "80"
	}
	return net.JoinHostPort(u.Hostname(), port), nil
}

func runAPI(args []string) error {
	fl := flag.NewFlagSet("boxfork-operator api", flag.ContinueOnError)
	listen := fl.String("listen", "0.0.0.0:7070", "address to serve the API on")
	namespace := fl.String("namespace", os.Getenv("POD_NAMESPACE"), "the namespace sandboxes are made in")
	release := fl.String("release", "", "the release of the chart: the Sandboxes and claims made carry it in the label "+v1alpha1.LabelRelease+", and only those are seen and removed")
	stateDir := fl.String("state-dir", "/var/lib/boxfork", "where the sandbox state is kept: a PersistentVolumeClaim")
	isolation := fl.String("isolation", sandbox.IsolationGVisor, "gvisor (required), auto (gVisor if its RuntimeClass works) or container (the node's runtime, trusted code only)")
	runtimeClass := fl.String("runtime-class", v1alpha1.DefaultRuntimeClass, "the RuntimeClass that runs pods under gVisor")
	offlineClass := fl.String("offline-runtime-class", v1alpha1.OfflineRuntimeClass, "the RuntimeClass that runs pods under gVisor with no network, for sandboxes without network")
	image := fl.String("default-image", "ubuntu:24.04", "image for sandboxes that do not name one")
	timeout := fl.Duration("default-timeout", 5*time.Minute, "lifetime of sandboxes that do not set one")
	maxTimeout := fl.Duration("max-timeout", 0, "longest lifetime a sandbox may ask for (0 = no limit)")
	maxSandboxes := fl.Int("max-sandboxes", 0, "most sandboxes at once (0 = no limit)")
	cpus := fl.Float64("default-cpus", 1, "CPUs of sandboxes that do not set them")
	memory := fl.Int("default-memory-mb", 1024, "memory of sandboxes that do not set it, in MiB")
	policy := fl.String("network-policy", "", "the network policy that keeps sandboxes apart; empty: none")
	startTimeout := fl.Duration("start-timeout", 3*time.Minute, "longest wait for a sandbox's pod to run")
	volumeSize := fl.String("volume-size", "1Gi", "size of the claim of each volume")
	storageClass := fl.String("storage-class", "", "storage class of volumes (empty: the cluster's default)")
	volumeAccess := fl.String("volume-access-mode", "ReadWriteOnce", "access mode of volumes: ReadWriteOnce, or ReadWriteMany where sandboxes on many nodes share one")
	adoptEvery := fl.Duration("adopt-every", 5*time.Second, "how often Sandboxes made with kubectl are looked for")
	snapshots := fl.Bool("snapshots", false, "save sandboxes' files as SandboxSnapshots, which the node agent puts in a registry (snapshot, fork and suspend)")
	saveTimeout := fl.Duration("save-timeout", 10*time.Minute, "longest wait for the node agent to save a sandbox's files")
	joinFlags := join.AddFlags(fl)
	if err := parse(fl, args); err != nil {
		return err
	}
	if *namespace == "" || *release == "" {
		return errors.New("--namespace and --release are required")
	}
	key := strings.TrimSpace(os.Getenv("BOXFORK_API_KEY"))
	if len(key) < 16 {
		return errors.New("the API key must be in $BOXFORK_API_KEY, from a Secret, and have at least 16 characters")
	}
	// Read before anything starts: an API service told to join a control
	// service must not come up without it, or over plain HTTP to another
	// machine, because of a wrong value.
	joinConf, err := joinFlags.Config(version)
	if err != nil {
		return err
	}
	size, err := resource.ParseQuantity(*volumeSize)
	if err != nil {
		return fmt.Errorf("--volume-size: %w", err)
	}
	if *timeout <= 0 {
		return errors.New("--default-timeout must be more than zero")
	}

	log := newLog()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	scheme, err := newScheme()
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	// Each open command looks at its Sandbox each poll, for a move: in a
	// cache that a watch keeps, not on the API server.
	sandboxes, err := cache.New(cfg, cache.Options{Scheme: scheme, DefaultNamespaces: map[string]cache.Config{*namespace: {}}})
	if err != nil {
		return err
	}
	go func() {
		if err := sandboxes.Start(ctx); err != nil {
			log.Error("the watch of the Sandboxes stopped", "error", err)
		}
	}()
	watchCtx, cancelWatch := context.WithTimeout(ctx, time.Minute)
	_, err = sandboxes.GetInformer(watchCtx, &v1alpha1.Sandbox{})
	if err == nil && !sandboxes.WaitForCacheSync(watchCtx) {
		err = errors.New("the watch did not start in a minute")
	}
	cancelWatch()
	if err != nil {
		return fmt.Errorf("watching the Sandboxes of namespace %s: %w", *namespace, err)
	}
	kubeVersion := ""
	if v, err := clientset.Discovery().ServerVersion(); err == nil {
		kubeVersion = v.GitVersion
	}
	apiServer, err := hostPort(cfg.Host)
	if err != nil {
		return fmt.Errorf("the address of the Kubernetes API server: %w", err)
	}
	eng, err := kubeengine.New(kubeengine.Config{
		Client: c, Sandboxes: sandboxes, Namespace: *namespace, Release: *release,
		Exec:        kubeengine.RemoteExec{Config: cfg, REST: clientset.CoreV1().RESTClient()},
		GVisorClass: *runtimeClass, OfflineClass: *offlineClass, NetworkPolicy: *policy, ProbeImage: *image, APIServer: apiServer,
		ServerVersion: kubeVersion, StartTimeout: *startTimeout,
		VolumeSize: size, StorageClass: *storageClass, VolumeAccess: *volumeAccess,
		Snapshots: *snapshots, SaveTimeout: *saveTimeout,
		Log: log,
	})
	if err != nil {
		return err
	}
	// The helper reaches each pod from the helper image, by the pod's init
	// container: the engine copies nothing, so it is given nothing to copy.
	helper := func(string) ([]byte, error) { return []byte{}, nil }

	det, err := sandbox.Detect(ctx, kubeengine.Trial{Engine: eng}, *isolation, *image, helper)
	if err != nil {
		return err
	}
	if det.Isolation == sandbox.IsolationContainer {
		log.Warn("gVisor is not in use: sandboxes run under the node's runtime and share its kernel. Run only code you trust, or install gVisor and its RuntimeClass.", "runtime_class", *runtimeClass)
	}
	mgr, err := sandbox.New(ctx, sandbox.Config{
		Engine: eng, Helper: helper,
		StatePath: filepath.Join(*stateDir, "state.json"),
		Runtime:   det.Runtime, Isolation: det.Isolation,
		DefaultImage: *image, DefaultTimeout: *timeout, MaxTimeout: *maxTimeout,
		MaxSandboxes: *maxSandboxes, DefaultCPUs: *cpus, DefaultMemoryMB: *memory,
		Version: version, Log: log,
	})
	if err != nil {
		return err
	}
	isolated, err := mgr.CheckNetwork(ctx)
	if err != nil {
		return err
	}
	if !isolated {
		log.Warn("sandboxes are not kept apart on the network, nor from the cloud's metadata service: install the chart's network policy and a network plugin that enforces it")
	}
	noSnapshots := mgr.CheckSnapshots(ctx)
	if noSnapshots != "" {
		log.Info("snapshot, fork and suspend are switched off: " + noSnapshots)
	}
	adopt := func() {
		found, err := eng.Found(ctx)
		if err != nil {
			log.Error("could not list the Sandboxes made with kubectl", "error", err)
			return
		}
		mgr.Adopt(ctx, found)
	}
	adopt()
	go func() {
		tick := time.NewTicker(*adoptEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				adopt()
			}
		}
	}()
	go mgr.Watch(ctx)

	srv := &api.Server{
		Manager: mgr, Key: key, Log: log,
		// The same policy keeps sandboxes from each other and from the
		// metadata service's addresses, and the network was seen to enforce
		// both what comes in and what goes out.
		MetadataBlocked: func() bool { return isolated },
		Info: api.Info{
			Version: version, Isolation: det.Isolation, NetworkIsolated: isolated, Snapshots: noSnapshots == "",
			Engine: "kubernetes", EngineVersion: kubeVersion,
		},
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	log.Info("boxfork API service is serving", "address", ln.Addr().String(), "namespace", *namespace,
		"isolation", det.Isolation, "network_isolated", isolated, "snapshots", noSnapshots == "",
		"sandboxes", len(mgr.List()), "version", version)
	return serve(ctx, log, srv, ln, joinConf)
}

// serve serves the API on ln until ctx ends. With control set, it also joins
// that control service, as a daemon does, and serves the same routes through
// the connections it opens there. Those routes do not ask for the API key:
// the join token made the connections trusted.
//
// The Hello reports no GPUs. The API service has no GPU allocator, so it
// makes no GPU sandbox, and the control service sends a GPU sandbox only to a
// cluster that reports GPUs.
func serve(ctx context.Context, log *slog.Logger, srv *api.Server, ln net.Listener, control *join.Config) error {
	// Both handlers are made before either serves: making one fills in the
	// defaults of srv.
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	trusted := srv.TrustedHandler()
	ctx, stop := context.WithCancel(ctx)
	joined := make(chan struct{})
	if control != nil {
		c := *control
		c.Log = log
		log.Info("joining a control service", "control", c.Control.Redacted(), "cluster", c.Cluster, "labels", c.Labels)
		go func() {
			defer close(joined)
			if err := join.Serve(ctx, c, trusted); err != nil {
				log.Error("the join to the control service stopped", "error", err)
			}
		}()
	} else {
		close(joined)
	}
	defer func() {
		stop()
		<-joined
	}()

	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// The sandboxes keep running: they are recorded and taken up again on
	// the next start.
	log.Info("shutting down; sandboxes keep running")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		httpSrv.Close()
	}
	return nil
}

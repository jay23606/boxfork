package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"boxfork/operator/api/v1alpha1"
	"boxfork/operator/internal/agent"
	"boxfork/operator/internal/registry"
)

// runAgent is the node agent: one on each node, from a DaemonSet. It is the
// one part with the socket of the node's containerd, so it opens no port.
func runAgent(args []string) error {
	fl := flag.NewFlagSet("boxfork-operator agent", flag.ContinueOnError)
	namespace := fl.String("namespace", os.Getenv("POD_NAMESPACE"), "the namespace whose SandboxSnapshots are saved")
	release := fl.String("release", "", "the release of the chart: SandboxSnapshots labelled "+v1alpha1.LabelRelease+" for another release are left to its agents")
	node := fl.String("node", os.Getenv("NODE_NAME"), "the node the agent runs on")
	socket := fl.String("containerd", "/run/containerd/containerd.sock", "the socket of the node's containerd")
	pull := fl.String("registry", "", "the registry, and a path in it, as the nodes pull from it, such as localhost:30500 or registry.example.com/boxfork")
	endpoint := fl.String("registry-endpoint", "", "the address the agent pushes to, such as http://registry.boxfork.svc:5000 (default: https:// and the host of --registry)")
	tempDir := fl.String("temp-dir", os.TempDir(), "where each saved layer waits until it is in the registry")
	maxSize := fl.String("max-size", "4Gi", "the most bytes a snapshot holds, its new layer compressed; a larger one fails (0: no limit)")
	allow := fl.String("origin-allow", "", "hosts, by name and comma-separated, of the registries of images the agent fetches layers from at any address, such as a registry inside the network")
	deny := fl.String("origin-deny", "", "address ranges, comma-separated, the agent fetches no layer from, besides loopback, private, link-local and shared ones: the cluster's and the metadata services'")
	grace := fl.Duration("grace", 2*time.Minute, "how long the agent waits before it deletes the image of a SandboxSnapshot another node's agent saved, in case that agent is gone")
	stopGrace := fl.Duration("stop-grace", 30*time.Second, "the grace period of the agent's pod: a stopped agent has until shortly before its end to end the saves it is in")
	if err := parse(fl, args); err != nil {
		return err
	}
	if *namespace == "" || *node == "" || *pull == "" {
		return errors.New("--namespace, --node and --registry are required")
	}
	limit, err := resource.ParseQuantity(*maxSize)
	if err != nil {
		return fmt.Errorf("--max-size: %w", err)
	}
	var denied []netip.Prefix
	for _, c := range strings.Split(*deny, ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return fmt.Errorf("--origin-deny: %w", err)
		}
		denied = append(denied, p)
	}
	var allowed []string
	for _, h := range strings.Split(*allow, ",") {
		if h = strings.TrimSpace(h); h != "" {
			allowed = append(allowed, h)
		}
	}
	host, _, _ := strings.Cut(*pull, "/")
	if *endpoint == "" {
		*endpoint = "https://" + host
	}
	// The login, from a Secret, through the environment.
	reg, err := registry.New(*endpoint, os.Getenv("BOXFORK_REGISTRY_USERNAME"), os.Getenv("BOXFORK_REGISTRY_PASSWORD"))
	if err != nil {
		return err
	}
	log := newLog()

	cd, err := containerd.New(*socket, containerd.WithDefaultNamespace(agent.Namespace), containerd.WithTimeout(30*time.Second))
	if err != nil {
		return fmt.Errorf("connecting to containerd at %s: %w", *socket, err)
	}
	defer cd.Close()

	scheme, err := newScheme()
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		// The cache holds the SandboxSnapshots of the namespace and nothing
		// else: Sandboxes and pods are read one at a time.
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{*namespace: {}}},
		HealthProbeBindAddress: "0",
		Metrics:                metricsserver.Options{BindAddress: "0"},
		// A save under way ends when the agent is told to stop. The kubelet
		// kills the agent at the end of the grace period: the manager gives
		// up a little before, so that its log says so.
		GracefulShutdownTimeout: ptr.To(max(*stopGrace-5*time.Second, time.Second)),
	})
	if err != nil {
		return err
	}
	saver := &agent.Containerd{Client: cd, TempDir: *tempDir, Origin: agent.NewOrigin(allowed, denied), MaxSize: limit.Value()}
	// An agent that died in a save left its sandbox paused. This one
	// resumes it before it saves anything.
	resumed, err := saver.ResumeSandboxes(context.Background(), *namespace)
	if len(resumed) > 0 {
		log.Warn("resumed sandboxes that an earlier agent left paused in a save", "containers", resumed)
	}
	if err != nil {
		// The agent still saves: a sandbox it could not look at stays as it is.
		log.Error("could not resume each sandbox an earlier agent left paused", "error", err)
	}
	a := &agent.Agent{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Node: *node, Release: *release,
		Saver: saver, Remote: reg, Pull: *pull, Grace: *grace, Log: log,
	}
	if err := a.SetupWithManager(mgr); err != nil {
		return err
	}
	log.Info("boxfork node agent is saving the sandboxes of its node", "node", *node, "namespace", *namespace,
		"registry", *pull, "registry_endpoint", *endpoint, "version", version)
	return mgr.Start(ctrl.SetupSignalHandler())
}

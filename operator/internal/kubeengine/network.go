package kubeengine

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
	"boxfork/operator/api/v1alpha1"
)

// EnsureNetwork reports whether sandboxes are kept apart: the network policy
// is there and limits what reaches sandbox pods, and the cluster's network
// was seen to enforce it. The engine does not make the policy; the Helm
// chart does. Whether the network enforces it is checked once, with two
// sandboxes, and remembered.
func (e *Engine) EnsureNetwork(ctx context.Context, name string) (bool, error) {
	if e.cfg.NetworkPolicy == "" {
		return false, nil
	}
	var np networkingv1.NetworkPolicy
	err := e.cfg.Client.Get(ctx, e.key(e.cfg.NetworkPolicy), &np)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the network policy %s: %w", e.cfg.NetworkPolicy, err)
	}
	if !slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
		return false, nil
	}
	e.netMu.Lock()
	defer e.netMu.Unlock()
	if e.enforced == nil {
		ok, why := e.proveEnforced(ctx)
		if !ok {
			e.log().Warn("the cluster's network does not keep sandboxes apart", "why", why)
		}
		e.enforced = &ok
		e.guarded.Store(ok)
	}
	return *e.enforced, nil
}

func (e *Engine) log() *slog.Logger {
	if e.cfg.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return e.cfg.Log
}

// proveEnforced starts two sandboxes, a and b, and waits until the operator
// sees the network policy in effect on both pods. The helper in a listens on
// a port, and this process connects to it before and after b tries the same
// through the helper: so a can be reached all through. Under a network policy
// the network enforces, b gets no answer, or a refusal from a network that
// rejects what it denies. That shows what comes in. For what goes out, this
// process and b do the same with the Kubernetes API server: the policy keeps
// sandboxes from it, so b must not connect either. It reports whether all
// that is so, and if not, why.
func (e *Engine) proveEnforced(ctx context.Context) (bool, string) {
	var suffix [4]byte
	rand.Read(suffix[:])
	base := "boxfork-netcheck-" + hex.EncodeToString(suffix[:])
	runtime := ""
	if info, err := e.Info(ctx); err == nil && info.HasRuntime(RuntimeGVisor) {
		runtime = RuntimeGVisor
	}
	start := func(name string) (string, error) {
		id, err := e.Create(ctx, engine.CreateSpec{
			Name:       name,
			Image:      e.cfg.ProbeImage,
			Entrypoint: []string{guest.Path, "init"},
			// The sandbox labels: a check cut short leaves sandboxes the
			// next start removes as leftovers.
			Labels:   map[string]string{"boxfork.managed": "true", "boxfork.id": "netcheck"},
			CPUs:     0.1,
			MemoryMB: 128,
			Runtime:  runtime,
		})
		if err != nil {
			return "", err
		}
		return id, e.Start(ctx, id)
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.cfg.RemoveTimeout)
		defer cancel()
		for _, n := range []string{base + "-a", base + "-b"} {
			if err := e.Remove(rctx, n); err != nil {
				e.log().Warn("could not remove a sandbox of the network check", "sandbox", n, "error", err)
			}
		}
	}()
	type started struct {
		id  string
		err error
	}
	done := make(chan started, 2)
	for _, n := range []string{base + "-a", base + "-b"} {
		go func() {
			id, err := start(n)
			done <- started{id, err}
		}()
	}
	for range 2 {
		if s := <-done; s.err != nil {
			return false, "the check could not start its sandboxes: " + s.err.Error()
		}
	}
	if why := e.awaitPolicy(ctx, base+"-a", base+"-b"); why != "" {
		return false, why
	}
	a, err := e.get(ctx, base+"-a")
	if err != nil || a.Status.PodIP == "" {
		return false, fmt.Sprintf("the check could not read the address of its sandbox (%v)", err)
	}
	listener, err := e.Exec(ctx, base+"-a", engine.ExecSpec{Argv: []string{guest.Path, "listen", probePort}})
	if err != nil {
		return false, "the check could not start its listener: " + err.Error()
	}
	defer listener.Close()
	if line, err := firstLine(ctx, listener, 20*time.Second); err != nil || line != "OK" {
		return false, fmt.Sprintf("the check's listener did not start (%q, %v)", line, err)
	}
	line, why := e.probe(ctx, base+"-b", "a sandbox's pod", net.JoinHostPort(a.Status.PodIP, probePort))
	switch {
	case why != "":
		return false, why
	case line == "OK":
		return false, "one sandbox reached another (" + line + "): the cluster's network does not enforce network policies. Install a network plugin that does, such as Calico or Cilium"
	case !kept(line):
		return false, "the probe gave an answer that does not show the policy: " + line
	}

	if e.cfg.APIServer == "" {
		return false, "the check has no address of the Kubernetes API server, so it cannot see the policy keep sandboxes from anything"
	}
	line, why = e.probe(ctx, base+"-b", "the Kubernetes API server", e.cfg.APIServer)
	switch {
	case why != "":
		return false, why
	case line == "OK":
		return false, "a sandbox reached the Kubernetes API server at " + e.cfg.APIServer + " (" + line + "), which the network policy keeps sandboxes from: " +
			"the network plugin does not enforce what goes out of a pod, or the chart's networkPolicy.serviceCIDRs and nodeCIDRs do not hold that address"
	case !kept(line):
		return false, "the probe gave an answer that does not show the policy: " + line
	}
	return true, ""
}

// probePort is the port of the check's listener in sandbox a.
const probePort = "2"

// probe has the helper in sandbox b dial target, the address of what. This
// process connects to target before and after that, so a refusal that b gets
// is the network's: the address took connections all through. probe returns
// b's answer, or why the check cannot use it.
func (e *Engine) probe(ctx context.Context, b, what, target string) (line, why string) {
	if !outsideThePod(target) {
		return "", "the address of " + what + ", " + target + ", is a loopback, link-local or unspecified address, or a name: " +
			"in a sandbox it can be the sandbox's own pod, so the check cannot prove that the policy keeps sandboxes from it"
	}
	if err := e.connect(ctx, target); err != nil {
		return "", "the API service could not connect to " + what + " at " + target + ", so the check cannot tell whether a sandbox can: " + err.Error()
	}
	line, err := e.ask(ctx, b, 20*time.Second, guest.Path, "dial", target)
	if err != nil {
		return "", "the check could not run its probe: " + err.Error()
	}
	if !kept(line) {
		return line, ""
	}
	if err := e.connect(ctx, target); err != nil {
		return "", "the API service could not connect to " + what + " at " + target + " after the probe, so the probe's answer can be from the address, not from the network: " + err.Error()
	}
	return line, ""
}

// outsideThePod reports whether target, a host and port, has an IP address
// that names the same place in every pod. A loopback, link-local or
// unspecified address names a place in the pod that dials it: the API
// service outside the cluster reaches the API server at 127.0.0.1, where a
// sandbox reaches only its own pod, which refuses. A name can stand for such
// an address, and the two can look it up apart. In the cluster, the address
// of the API server comes from KUBERNETES_SERVICE_HOST, an IP address.
func outsideThePod(target string) bool {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsGlobalUnicast()
}

// connect makes a connection from this process to addr and closes it.
func (e *Engine) connect(ctx context.Context, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := e.cfg.Dial(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	conn.Close()
	return nil
}

// kept reports whether the helper's dial to an address that this process
// reached before and after was kept from it. No answer in time shows the
// policy, where the network drops what it denies. So does "connection
// refused", where the network rejects it with an error, as kube-router in
// k3s does: the address took connections, so the refusal is the network's.
// No route to an address, say, shows nothing about the policy.
func kept(line string) bool {
	return strings.HasPrefix(line, "ERR ") && (strings.HasSuffix(line, "i/o timeout") || strings.HasSuffix(line, "connection refused"))
}

// ask runs a command in a sandbox and returns the first line it writes.
func (e *Engine) ask(ctx context.Context, id string, wait time.Duration, argv ...string) (string, error) {
	stream, err := e.Exec(ctx, id, engine.ExecSpec{Argv: argv})
	if err != nil {
		return "", err
	}
	defer stream.Close()
	return firstLine(ctx, stream, wait)
}

// firstLine returns the first line that a process writes, within wait.
func firstLine(ctx context.Context, stream *engine.ExecStream, wait time.Duration) (string, error) {
	got := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(io.LimitReader(stream.Stdout, 4<<10)).ReadString('\n')
		got <- strings.TrimSpace(line)
	}()
	select {
	case line := <-got:
		if line == "" {
			return "", fmt.Errorf("no answer (%s)", stream.Stderr())
		}
		return line, nil
	case <-time.After(wait):
		return "", errors.New("no answer in time")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// awaitPolicy waits, at most PolicyWait, until the operator sees the network
// policy in effect on the pods of the Sandboxes. If it does not, it says why.
func (e *Engine) awaitPolicy(ctx context.Context, names ...string) string {
	ctx, cancel := context.WithTimeout(ctx, e.cfg.PolicyWait)
	defer cancel()
	tick := time.NewTicker(e.cfg.Poll)
	defer tick.Stop()
	for {
		missing := ""
		for _, n := range names {
			sb, err := e.get(ctx, n)
			if err != nil {
				return "the check could not read its sandbox: " + err.Error()
			}
			if policyApplies(sb.Status) {
				continue
			}
			missing = "the operator reached the pod of a sandbox for " + e.cfg.PolicyWait.String() +
				": the cluster's network does not enforce network policies. Install a network plugin that does, such as Calico or Cilium"
			if meta.FindStatusCondition(sb.Status.Conditions, v1alpha1.ConditionNetworkPolicy) == nil {
				missing = "the operator does not report whether the network policy applies to a pod: run it with --network-policy-check, as the Helm chart does"
			}
		}
		if missing == "" {
			return ""
		}
		select {
		case <-ctx.Done():
			return missing
		case <-tick.C:
		}
	}
}

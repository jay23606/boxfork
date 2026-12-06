package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
)

// ErrRefusedAddress is a connection the origin does not make: to an address
// inside the cluster, the node or a private network.
var ErrRefusedAddress = errors.New("the agent does not connect to this address")

// shared is the range of carrier-grade NAT (RFC 6598). Some clouds keep
// their metadata service in it.
var shared = netip.MustParsePrefix("100.64.0.0/10")

// NewOrigin is a resolver of the registries the images of sandboxes come
// from, without a login. A sandbox's image names its registry, and that
// registry names the realm of its login, so the two are not to be trusted:
// the resolver connects only to public addresses. It refuses loopback,
// private, link-local, shared, multicast and unspecified addresses, and
// those in deny, such as the cluster's own ranges, after the name of the
// host resolves and before it connects. A host in allow, by name as the
// image or the realm gives it, is reached at any address: a registry
// inside the network. As containerd does, it speaks HTTP to localhost.
func NewOrigin(allow []string, deny []netip.Prefix) remotes.Resolver {
	g := &egress{allow: map[string]bool{}, deny: deny, dialer: &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}}
	for _, h := range allow {
		g.allow[strings.ToLower(strings.Trim(h, "[]"))] = true
	}
	client := &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           g.dial,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 5 * time.Second,
	}}
	return docker.NewResolver(docker.ResolverOptions{Hosts: docker.ConfigureDefaultRegistries(
		docker.WithAuthorizer(docker.NewDockerAuthorizer(docker.WithAuthClient(client))),
		docker.WithClient(client),
		docker.WithPlainHTTP(docker.MatchLocalhost),
	)})
}

// egress dials only the addresses the origin may reach.
type egress struct {
	allow  map[string]bool
	deny   []netip.Prefix
	dialer *net.Dialer
}

func (g *egress) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if g.allow[strings.ToLower(host)] {
		return g.dialer.DialContext(ctx, network, addr)
	}
	d := *g.dialer
	// Control sees the address the name resolved to, just before the
	// connection: a name that resolves to another address the second time
	// is checked the second time too.
	d.Control = func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if why := g.refused(ap.Addr()); why != "" {
			return fmt.Errorf("%w: %s (for %s) is %s; name the host in the chart's snapshots.agent.originAllow to allow it", ErrRefusedAddress, ap.Addr(), host, why)
		}
		return nil
	}
	return d.DialContext(ctx, network, addr)
}

// refused says why the origin does not connect to ip, or "" if it does.
func (g *egress) refused(ip netip.Addr) string {
	ip = ip.Unmap()
	switch {
	case ip.IsLoopback():
		return "a loopback address"
	case ip.IsPrivate():
		return "a private address"
	case ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast():
		return "a link-local address"
	case ip.IsUnspecified(), ip.IsMulticast(), ip.IsInterfaceLocalMulticast():
		return "not an address of one host"
	case shared.Contains(ip):
		return "a shared address (100.64.0.0/10)"
	}
	for _, p := range g.deny {
		if p.Contains(ip) {
			return "in " + p.String() + ", a range of the cluster or a metadata service"
		}
	}
	return ""
}

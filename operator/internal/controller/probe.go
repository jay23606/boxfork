package controller

import (
	"context"
	"errors"
	"net"
	"syscall"
)

// Dial connects to an address, as net.Dialer.DialContext does.
type Dial func(ctx context.Context, network, addr string) (net.Conn, error)

// PolicyProbe returns a check of whether the network policy is in effect on
// the pod at an address. The policy of sandboxes lets nothing in but the API
// service, so the operator connects to port 1 of the pod, where nothing
// listens. An answer, a connection or "connection refused" from the pod's
// network stack, means the policy does not apply to the pod yet. No answer
// means it does. dial must give up after a short time.
func PolicyProbe(dial Dial) func(ctx context.Context, ip string) bool {
	return func(ctx context.Context, ip string) bool {
		conn, err := dial(ctx, "tcp", net.JoinHostPort(ip, "1"))
		if err == nil {
			conn.Close()
			return false
		}
		return !errors.Is(err, syscall.ECONNREFUSED)
	}
}

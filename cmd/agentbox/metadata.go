package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"agentbox/internal/hostfw"
)

// What --block-metadata can be.
const (
	metaAuto    = "auto"    // block where it can be done, and say so where it cannot
	metaRequire = "require" // do not start where it cannot be done
	metaOff     = "off"
)

// metadataGuard keeps sandboxes away from the cloud's metadata service: on
// a cloud machine it hands whoever asks the machine's start-up script and,
// where the machine has a role or service account, credentials for it.
type metadataGuard struct {
	mode string
	// subnets returns the sandbox network's address ranges.
	subnets func(context.Context) ([]string, error)
	run     hostfw.Run
	// remote is set when the container engine is on another machine.
	remote bool
	// linux is whether this machine could have the firewall in question.
	linux bool
	log   *slog.Logger

	blocked atomic.Bool
	// mu keeps one pass over the rules from running into another: they
	// are changed by position, which two at once would get wrong.
	mu sync.Mutex
	// tried is the address ranges of the last pass, whatever came of it.
	tried []string
}

// Blocked reports whether the rules were in place when last set.
func (g *metadataGuard) Blocked() bool { return g.blocked.Load() }

// apply sets the rules for the network's ranges as they are now. Callers
// hold mu.
func (g *metadataGuard) apply(ctx context.Context) error {
	if g.remote {
		return fmt.Errorf("%w: the container engine is on another machine, and its firewall is not this daemon's to set", hostfw.ErrUnavailable)
	}
	subnets, err := g.ranges(ctx)
	if err != nil {
		return err
	}
	return g.set(ctx, subnets)
}

// set sets the rules for these ranges. Callers hold mu.
func (g *metadataGuard) set(ctx context.Context, subnets []string) error {
	g.tried = subnets
	return hostfw.Block(ctx, g.run, subnets)
}

func (g *metadataGuard) ranges(ctx context.Context) ([]string, error) {
	subnets, err := g.subnets(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the sandbox network's address range: %w", err)
	}
	subnets = slices.Clone(subnets)
	slices.Sort(subnets)
	return subnets, nil
}

// ensure is called before a sandbox is put on the sandbox network. The
// network may have been made again a moment ago, with another address
// range than the rules are for: the engine makes it anew when something
// removed it. The rules are then set for the new range before anything
// runs on it, not at the next pass of watch.
//
// A daemon told to require the rules sets them again before every such
// sandbox, whatever the range, and refuses the sandbox where it cannot:
// what cleared them since the last pass of watch is then noticed here, at
// the price of a few commands for each sandbox.
func (g *metadataGuard) ensure(ctx context.Context) error {
	if g.mode == metaOff || g.remote || !g.linux {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	subnets, err := g.ranges(ctx)
	if err == nil {
		if g.mode != metaRequire && slices.Equal(subnets, g.tried) {
			return nil // the range the rules are for, or were last tried for
		}
		err = g.set(ctx, subnets)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	was := g.blocked.Swap(err == nil)
	switch {
	case err != nil && g.mode == metaRequire:
		return fmt.Errorf("sandboxes cannot be kept from the cloud metadata service, which --block-metadata require asks for, so none is put on the network: %w", err)
	case err != nil && was:
		g.log.Error("the sandbox network has a new address range, and the rules that keep sandboxes from the cloud metadata service could not be set for it; sandboxes can reach it", "error", err)
	case err == nil && !was:
		g.log.Info("sandboxes are now kept from the cloud metadata service")
	}
	return nil
}

// start sets the rules for the first time. Where that cannot be done it
// says so, or, when the daemon was told to require them, refuses to go on.
func (g *metadataGuard) start(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.mode == metaOff {
		g.log.Info("sandboxes are not kept from the cloud metadata service (--block-metadata off)")
		// What an earlier run of the daemon set would otherwise stay in
		// force, with this run saying nothing is blocked.
		if g.linux && !g.remote {
			switch removed, err := hostfw.Unblock(ctx, g.run); {
			case err != nil:
				g.log.Warn("the rules an earlier run of the daemon set to keep sandboxes from the cloud metadata service could not all be taken away; some may still be in force", "error", err)
			case removed:
				g.log.Info("the rules an earlier run of the daemon set to keep sandboxes from the cloud metadata service were taken away")
			}
		}
		return nil
	}
	err := g.apply(ctx)
	g.blocked.Store(err == nil)
	switch {
	case err == nil:
		return nil
	case g.mode == metaRequire:
		return fmt.Errorf("sandboxes cannot be kept from the cloud metadata service, which --block-metadata require asks for: %w", err)
	case g.linux:
		g.log.Warn("sandboxes can reach this machine's cloud metadata service (169.254.169.254). On a cloud machine it hands out the machine's start-up script and, where the machine has a role or service account, credentials for it. Run the daemon as root on the machine Docker runs on, or block that address for the sandbox network in the machine's firewall, or give the machine no role.", "reason", err)
	default:
		g.log.Info("sandboxes are not kept from a cloud metadata service: this machine has no firewall of the kind the daemon sets", "reason", err)
	}
	return nil
}

// watch sets the rules again from time to time: something else on the
// machine may have cleared them, and the sandbox network may be a new one.
func (g *metadataGuard) watch(ctx context.Context, every time.Duration) {
	if g.mode == metaOff || g.remote || !g.linux {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.again(ctx)
		}
	}
}

func (g *metadataGuard) again(ctx context.Context) {
	g.mu.Lock()
	defer g.mu.Unlock()
	err := g.apply(ctx)
	if ctx.Err() != nil {
		return
	}
	was := g.blocked.Swap(err == nil)
	switch {
	case was && err != nil:
		g.log.Error("the rules that keep sandboxes from the cloud metadata service could not be set again; if something cleared them, sandboxes can reach it", "error", err)
	case !was && err == nil:
		g.log.Info("sandboxes are now kept from the cloud metadata service")
	}
}

// addrFlag collects IP addresses given one per flag.
type addrFlag []string

func (a *addrFlag) String() string { return "" }
func (a *addrFlag) Set(v string) error {
	addr, err := netip.ParseAddr(v)
	if err != nil {
		return errors.New("give a name server as an IP address, such as 10.0.0.2")
	}
	if addr.IsLoopback() || addr.IsUnspecified() {
		return fmt.Errorf("%s is this machine as a sandbox sees itself, not a name server it can reach", v)
	}
	*a = append(*a, addr.String())
	return nil
}

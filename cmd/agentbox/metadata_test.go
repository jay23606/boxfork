package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"agentbox/internal/hostfw"
)

// firewall stands in for iptables: it records what was run and can refuse.
// What the rules come to is hostfw's to test; here it is which commands a
// guard runs, and when.
type firewall struct {
	missing bool
	// listing is what Docker's chain is said to hold.
	listing string
	// chain is whether the chain of rules exists.
	chain bool
	ran   []string
}

func (f *firewall) run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	f.ran = append(f.ran, name+" "+strings.Join(args, " "))
	if err := ctx.Err(); err != nil {
		return "", err // as a command does that is cut short
	}
	if f.missing {
		return "", errors.New(`exec: "` + name + `": executable file not found in $PATH`)
	}
	if name == "ip6tables" {
		return "", errors.New("ip6tables: No chain/target/match by that name.")
	}
	switch {
	case strings.HasSuffix(name, "-restore"):
		f.chain = true
	case len(args) > 2 && args[2] == "-S":
		return f.listing, nil
	case len(args) > 2 && (args[2] == "-F" || args[2] == "-X"):
		if !f.chain {
			return "", errors.New("iptables: No chain/target/match by that name.")
		}
		f.chain = args[2] != "-X"
	}
	return "", nil
}

// ran reports how many of the commands run had the words in them.
func (f *firewall) count(words string) int {
	n := 0
	for _, c := range f.ran {
		if strings.Contains(c, words) {
			n++
		}
	}
	return n
}

func guardWith(mode string, fw *firewall, logged *bytes.Buffer) *metadataGuard {
	return &metadataGuard{
		mode:    mode,
		subnets: func(context.Context) ([]string, error) { return []string{"172.18.0.0/16"}, nil },
		run:     fw.run,
		linux:   true,
		log:     slog.New(slog.NewTextHandler(logged, nil)),
	}
}

func TestMetadataGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("the rules are set for the sandbox network", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		if err := g.start(ctx); err != nil || !g.Blocked() {
			t.Fatalf("start: %v, blocked %v", err, g.Blocked())
		}
		if fw.count("iptables -w 5 -I DOCKER-USER -s 172.18.0.0/16 -j "+hostfw.Chain) != 1 || fw.count("iptables-restore") != 1 {
			t.Fatalf("commands: %q", fw.ran)
		}
		if logged.Len() != 0 {
			t.Fatalf("logged: %s", logged)
		}
	})

	t.Run("where they cannot be set, a warning says what that means", func(t *testing.T) {
		fw, logged := &firewall{missing: true}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		if err := g.start(ctx); err != nil || g.Blocked() {
			t.Fatalf("start: %v, blocked %v", err, g.Blocked())
		}
		out := logged.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "169.254.169.254") || !strings.Contains(out, "credentials") || !strings.Contains(out, "executable file not found") {
			t.Fatalf("logged: %s", out)
		}
	})

	t.Run("on a machine with no such firewall it is a note, not a warning", func(t *testing.T) {
		fw, logged := &firewall{missing: true}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		g.linux = false
		if err := g.start(ctx); err != nil || g.Blocked() {
			t.Fatalf("start: %v, blocked %v", err, g.Blocked())
		}
		if out := logged.String(); !strings.Contains(out, "level=INFO") || strings.Contains(out, "level=WARN") {
			t.Fatalf("logged: %s", out)
		}
		g.watch(ctx, 0) // returns at once: there is nothing to set again
		if before := len(fw.ran); before == 0 {
			t.Fatal("the rules were never tried")
		}
	})

	t.Run("a pass cut short by the daemon stopping concludes nothing", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		if err := g.start(ctx); err != nil || !g.Blocked() {
			t.Fatalf("start: %v", err)
		}
		stopping, stop := context.WithCancel(ctx)
		stop()
		g.again(stopping)
		if !g.Blocked() || logged.Len() != 0 {
			t.Fatalf("after a pass that was cut short: blocked %v, logged %q", g.Blocked(), logged)
		}
		// The same the other way round: rules that could not be set are
		// not said to be there.
		fw.missing = true
		g.again(ctx)
		fw.missing = false
		logged.Reset()
		g.again(stopping)
		if g.Blocked() || logged.Len() != 0 {
			t.Fatalf("after a pass that was cut short: blocked %v, logged %q", g.Blocked(), logged)
		}
	})

	t.Run("required, the daemon does not start without them", func(t *testing.T) {
		fw, logged := &firewall{missing: true}, &bytes.Buffer{}
		g := guardWith(metaRequire, fw, logged)
		err := g.start(ctx)
		if err == nil || !errors.Is(err, hostfw.ErrUnavailable) || !strings.Contains(err.Error(), "--block-metadata require") {
			t.Fatalf("start: %v", err)
		}
		// And starts with them.
		g = guardWith(metaRequire, &firewall{}, logged)
		if err := g.start(ctx); err != nil || !g.Blocked() {
			t.Fatalf("start with a firewall: %v", err)
		}
	})

	t.Run("off, nothing is set", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaOff, fw, logged)
		if err := g.start(ctx); err != nil || g.Blocked() || fw.count("-restore") != 0 || fw.count(" -I ") != 0 {
			t.Fatalf("start: %v, blocked %v, ran %v", err, g.Blocked(), fw.ran)
		}
		if out := logged.String(); !strings.Contains(out, "--block-metadata off") || strings.Contains(out, "taken away") {
			t.Fatalf("logged: %s", out)
		}
		g.watch(ctx, 0) // returns at once: there is nothing to watch
		before := len(fw.ran)
		if err := g.ensure(ctx); err != nil || len(fw.ran) != before {
			t.Fatalf("before a sandbox: %v, ran %v", err, fw.ran[before:])
		}
	})

	t.Run("off, what an earlier run set is taken away", func(t *testing.T) {
		jump := "-s 172.18.0.0/16 -j " + hostfw.Chain
		fw, logged := &firewall{chain: true, listing: "-N DOCKER-USER\n-A DOCKER-USER " + jump + "\n"}, &bytes.Buffer{}
		g := guardWith(metaOff, fw, logged)
		if err := g.start(ctx); err != nil || g.Blocked() {
			t.Fatalf("start: %v, blocked %v", err, g.Blocked())
		}
		if fw.count("-D DOCKER-USER 1") != 1 || fw.count("-X "+hostfw.Chain) != 1 || fw.chain {
			t.Fatalf("commands: %q", fw.ran)
		}
		if out := logged.String(); !strings.Contains(out, "were taken away") || strings.Contains(out, "level=WARN") {
			t.Fatalf("logged: %s", out)
		}
		// Not on a machine that has no such firewall, nor for an engine
		// that is elsewhere.
		for _, elsewhere := range []func(*metadataGuard){func(g *metadataGuard) { g.linux = false }, func(g *metadataGuard) { g.remote = true }} {
			fw := &firewall{chain: true}
			g := guardWith(metaOff, fw, &bytes.Buffer{})
			elsewhere(g)
			if err := g.start(ctx); err != nil || len(fw.ran) != 0 {
				t.Fatalf("start: %v, ran %q", err, fw.ran)
			}
		}
	})

	t.Run("off, rules that will not go are warned of", func(t *testing.T) {
		fw, logged := &firewall{chain: true, listing: "-A DOCKER-USER -s 172.18.0.0/16 -j " + hostfw.Chain + "\n"}, &bytes.Buffer{}
		g := guardWith(metaOff, fw, logged)
		g.run = func(ctx context.Context, stdin, name string, args ...string) (string, error) {
			if len(args) > 2 && args[2] == "-D" {
				return "iptables: Resource temporarily unavailable.", errors.New("exit status 4")
			}
			return fw.run(ctx, stdin, name, args...)
		}
		if err := g.start(ctx); err != nil {
			t.Fatalf("start: %v", err)
		}
		if out := logged.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "may still be in force") {
			t.Fatalf("logged: %s", out)
		}
	})

	// The engine makes the sandbox network again when something removed
	// it, and then it may have another address range. A sandbox is not put
	// on it before the rules are for that range.
	t.Run("before a sandbox joins a network that was made again", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		subnet := "172.18.0.0/16"
		g.subnets = func(context.Context) ([]string, error) { return []string{subnet}, nil }
		if err := g.start(ctx); err != nil {
			t.Fatal(err)
		}
		// The same range as the rules are for: nothing to do, and nothing
		// is run for it, sandbox after sandbox.
		before := len(fw.ran)
		for range 3 {
			if err := g.ensure(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if len(fw.ran) != before {
			t.Fatalf("with nothing changed, ran %q", fw.ran[before:])
		}
		subnet = "172.19.0.0/16"
		if err := g.ensure(ctx); err != nil || !g.Blocked() {
			t.Fatalf("after the range changed: %v, blocked %v", err, g.Blocked())
		}
		if fw.count("-I DOCKER-USER -s 172.19.0.0/16 -j "+hostfw.Chain) != 1 {
			t.Fatalf("the new range got no rule: %q", fw.ran[before:])
		}
		if logged.Len() != 0 {
			t.Fatalf("logged: %s", logged)
		}
		// Where the rules cannot be set for the new range, it is said
		// once, the sandbox is still made, and nothing is called blocked.
		subnet = "172.20.0.0/16"
		fw.missing = true
		for range 2 {
			if err := g.ensure(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if out := logged.String(); strings.Count(out, "new address range") != 1 || !strings.Contains(out, "level=ERROR") || g.Blocked() {
			t.Fatalf("blocked %v, logged: %s", g.Blocked(), out)
		}
		// Nor again for yet another range: that sandboxes can reach the
		// service was said.
		subnet = "172.21.0.0/16"
		if err := g.ensure(ctx); err != nil || strings.Count(logged.String(), "new address range") != 1 {
			t.Fatalf("%v, logged: %s", err, logged)
		}
		// The watch puts it right when it can, and says so.
		fw.missing = false
		g.again(ctx)
		if !g.Blocked() || !strings.Contains(logged.String(), "are now kept from") {
			t.Fatalf("blocked %v, logged: %s", g.Blocked(), logged)
		}
	})

	t.Run("before a sandbox, nothing is run where the firewall is not this daemon's", func(t *testing.T) {
		for name, elsewhere := range map[string]func(*metadataGuard){
			"another machine's": func(g *metadataGuard) { g.remote = true },
			"no such firewall":  func(g *metadataGuard) { g.linux = false },
		} {
			fw := &firewall{}
			g := guardWith(metaAuto, fw, &bytes.Buffer{})
			elsewhere(g)
			asked := 0
			g.subnets = func(context.Context) ([]string, error) { asked++; return []string{"172.18.0.0/16"}, nil }
			if err := g.ensure(ctx); err != nil || len(fw.ran) != 0 || asked != 0 {
				t.Errorf("%s: %v, ran %q, asked for the range %d times", name, err, fw.ran, asked)
			}
		}
	})

	t.Run("the same ranges in another order are the same ranges", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		ranges := []string{"172.18.0.0/16", "10.77.0.0/24"}
		g.subnets = func(context.Context) ([]string, error) { return ranges, nil }
		if err := g.start(ctx); err != nil {
			t.Fatal(err)
		}
		// The list that was handed over is not put in order for it.
		if ranges[0] != "172.18.0.0/16" {
			t.Fatalf("the list that was handed over was changed: %q", ranges)
		}
		before := len(fw.ran)
		ranges = []string{"10.77.0.0/24", "172.18.0.0/16"}
		if err := g.ensure(ctx); err != nil || len(fw.ran) != before {
			t.Fatalf("%v, ran %q", err, fw.ran[before:])
		}
	})

	t.Run("required, no sandbox joins a network the rules cannot be set for", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaRequire, fw, logged)
		subnet := "172.18.0.0/16"
		g.subnets = func(context.Context) ([]string, error) { return []string{subnet}, nil }
		if err := g.start(ctx); err != nil {
			t.Fatal(err)
		}
		// The rules are set again before each sandbox, though the range is
		// the one they are for: what cleared them since is noticed here.
		before := fw.count("-restore")
		for range 2 {
			if err := g.ensure(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if got := fw.count("-restore") - before; got != 2 {
			t.Fatalf("the rules were set %d times for two sandboxes", got)
		}
		// With the range unchanged and the firewall gone: no sandbox.
		fw.missing = true
		err := g.ensure(ctx)
		if err == nil || !errors.Is(err, hostfw.ErrUnavailable) || !strings.Contains(err.Error(), "--block-metadata require") || g.Blocked() {
			t.Fatalf("with the firewall gone and the range unchanged: %v, blocked %v", err, g.Blocked())
		}
		fw.missing = false
		if err := g.ensure(ctx); err != nil || !g.Blocked() {
			t.Fatalf("with it back: %v, blocked %v", err, g.Blocked())
		}
		subnet = "172.19.0.0/16"
		fw.missing = true
		err = g.ensure(ctx)
		if err == nil || !errors.Is(err, hostfw.ErrUnavailable) || !strings.Contains(err.Error(), "--block-metadata require") || g.Blocked() {
			t.Fatalf("with the firewall gone: %v, blocked %v", err, g.Blocked())
		}
		// Nor the next one, though the range is the one last tried.
		if err := g.ensure(ctx); err == nil {
			t.Fatal("a second sandbox was let on")
		}
		// Nor after a pass of the watch failed with the range unchanged.
		g.again(ctx)
		if err := g.ensure(ctx); err == nil {
			t.Fatal("a sandbox was let on after the watch could not set the rules")
		}
		// A network whose range cannot be read is not one to join either.
		g.subnets = func(context.Context) ([]string, error) { return nil, errors.New("engine gone") }
		if err := g.ensure(ctx); err == nil || !strings.Contains(err.Error(), "engine gone") {
			t.Fatalf("with the range unreadable: %v", err)
		}
		// With the firewall back, sandboxes are let on again.
		fw.missing = false
		g.subnets = func(context.Context) ([]string, error) { return []string{subnet}, nil }
		if err := g.ensure(ctx); err != nil || !g.Blocked() {
			t.Fatalf("with the firewall back: %v, blocked %v", err, g.Blocked())
		}
	})

	t.Run("a sandbox whose making is cut short concludes nothing", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		subnet := "172.18.0.0/16"
		g.subnets = func(context.Context) ([]string, error) { return []string{subnet}, nil }
		if err := g.start(ctx); err != nil {
			t.Fatal(err)
		}
		subnet = "172.19.0.0/16"
		stopping, stop := context.WithCancel(ctx)
		stop()
		if err := g.ensure(stopping); !errors.Is(err, context.Canceled) || !g.Blocked() || logged.Len() != 0 {
			t.Fatalf("%v, blocked %v, logged %q", err, g.Blocked(), logged)
		}
	})

	t.Run("the watch sets the rules again and again, until the daemon stops", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		if err := g.start(ctx); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		passes := 0
		stopping, stop := context.WithCancel(ctx)
		g.run = func(ctx context.Context, stdin, name string, args ...string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if strings.HasSuffix(name, "-restore") {
				if passes++; passes == 3 {
					stop()
				}
			}
			return fw.run(ctx, stdin, name, args...)
		}
		done := make(chan struct{})
		go func() { g.watch(stopping, time.Millisecond); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the watch did not stop with the daemon")
		}
		mu.Lock()
		defer mu.Unlock()
		if passes < 3 {
			t.Fatalf("%d passes before it stopped", passes)
		}
	})

	// Two passes at once would each change rules by their position.
	t.Run("one pass at a time", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		var mu sync.Mutex
		inside, most := 0, 0
		g.run = func(ctx context.Context, stdin, name string, args ...string) (string, error) {
			mu.Lock()
			inside++
			most = max(most, inside)
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			inside--
			out, err := fw.run(ctx, stdin, name, args...)
			mu.Unlock()
			return out, err
		}
		n := 0
		g.subnets = func(context.Context) ([]string, error) {
			mu.Lock()
			defer mu.Unlock()
			n++
			return []string{fmt.Sprintf("172.%d.0.0/16", 18+n%3)}, nil
		}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if i%2 == 0 {
					g.again(ctx)
				} else if err := g.ensure(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if most != 1 {
			t.Fatalf("%d commands ran at once", most)
		}
	})

	t.Run("an engine on another machine has another machine's firewall", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		g.remote = true
		if err := g.start(ctx); err != nil || g.Blocked() || len(fw.ran) != 0 {
			t.Fatalf("start: %v, blocked %v, ran %v", err, g.Blocked(), fw.ran)
		}
		if !strings.Contains(logged.String(), "another machine") {
			t.Fatalf("logged: %s", logged)
		}
		g.watch(ctx, 0)
	})

	t.Run("a network whose range cannot be read", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaRequire, fw, logged)
		g.subnets = func(context.Context) ([]string, error) { return nil, errors.New("engine gone") }
		if err := g.start(ctx); err == nil || !strings.Contains(err.Error(), "engine gone") || len(fw.ran) != 0 {
			t.Fatalf("start: %v, ran %v", err, fw.ran)
		}
	})

	t.Run("set again later: a change either way is said once", func(t *testing.T) {
		fw, logged := &firewall{}, &bytes.Buffer{}
		g := guardWith(metaAuto, fw, logged)
		if err := g.start(ctx); err != nil {
			t.Fatal(err)
		}
		before := len(fw.ran)
		g.again(ctx)
		if len(fw.ran) == before || logged.Len() != 0 || !g.Blocked() {
			t.Fatalf("a second pass: ran %d more, logged %q", len(fw.ran)-before, logged)
		}
		fw.missing = true
		g.again(ctx)
		g.again(ctx)
		if n := strings.Count(logged.String(), "could not be set again"); n != 1 || g.Blocked() || !strings.Contains(logged.String(), "level=ERROR") {
			t.Fatalf("after the firewall went: said %d times, blocked %v: %s", n, g.Blocked(), logged)
		}
		fw.missing = false
		g.again(ctx)
		g.again(ctx)
		if n := strings.Count(logged.String(), "are now kept from"); n != 1 || !g.Blocked() {
			t.Fatalf("after it came back: said %d times, blocked %v: %s", n, g.Blocked(), logged)
		}
	})
}

func TestNameServerFlag(t *testing.T) {
	var a addrFlag
	for _, good := range []string{"10.0.0.2", "1.1.1.1", "2606:4700:4700::1111"} {
		if err := a.Set(good); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
	if !reflect.DeepEqual([]string(a), []string{"10.0.0.2", "1.1.1.1", "2606:4700:4700::1111"}) {
		t.Fatalf("kept: %v", a)
	}
	for _, bad := range []string{"", "dns.example.com", "10.0.0", "10.0.0.2:53", "127.0.0.1", "127.0.0.11", "::1", "0.0.0.0"} {
		if err := a.Set(bad); err == nil {
			t.Errorf("%q was accepted as a name server", bad)
		}
	}
	if len(a) != 3 {
		t.Fatalf("a refused value was kept: %v", a)
	}
}

func TestServeRefusesAnUnknownMetadataSetting(t *testing.T) {
	err := serve([]string{"--block-metadata", "maybe"})
	if err == nil || !strings.Contains(err.Error(), "use auto, require or off") {
		t.Fatalf("serve: %v", err)
	}
	if err := serve([]string{"--dns", "localhost"}); err == nil || !strings.Contains(err.Error(), "IP address") {
		t.Fatalf("serve with a name for a name server: %v", err)
	}
}

package guest

import (
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
	"syscall"
)

// The first word of the one line "guest dns" answers with.
const (
	// DNSSet is followed by the name servers now in the sandbox's resolver
	// file, separated by commas.
	DNSSet = "OK"
	// DNSKept means the file was left alone: it does not point at the
	// container engine's own resolver, so there is nothing to put right.
	DNSKept = "KEPT"
	// DNSNone means the file points at the engine's resolver and no other
	// name server is known to put in its place.
	DNSNone = "NONE"
	// DNSErr is followed by why the file could not be read or written.
	DNSErr = "ERR"
)

// ResolvPath is the sandbox's resolver file.
const ResolvPath = "/etc/resolv.conf"

// resolvPath is the file "guest dns" works on: the sandbox's, except in the
// tests of this package, which run on a machine with a file of its own.
var resolvPath = ResolvPath

// EngineResolver is where a container engine puts its own name server on a
// network it made. It answers through packet rules in the container's
// network namespace. A sandbox whose runtime has a network stack of its own,
// as gVisor does, never meets those rules, so nothing answers there and no
// name resolves.
const EngineResolver = "127.0.0.11"

// maxNameServers is as many as the C library's resolver reads.
const maxNameServers = 3

var broadcast = netip.AddrFrom4([4]byte{255, 255, 255, 255})

// runDNS points the sandbox's resolver file at name servers the sandbox can
// reach: the ones named in args, or, when there are none, the ones the
// engine wrote down as its own resolver's upstream.
func runDNS(args []string, out io.Writer) int {
	fmt.Fprintln(out, fixResolv(resolvPath, args))
	return 0
}

// maxResolv is far more than a resolver file holds. What is in a sandbox's
// files is the sandbox's to write, so no more is read on its word.
const maxResolv = 64 << 10

// readResolv reads the resolver file if it is a plain file: not a link,
// which would have root write wherever it points, and not a pipe or a
// device, which reading would wait on for ever.
func readResolv(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a plain file (%s), so it is left alone", path, st.Mode().Type())
	}
	// Opened without waiting, in case it was swapped for a pipe since.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err = f.Stat(); err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a plain file (%s), so it is left alone", path, st.Mode().Type())
	}
	return io.ReadAll(io.LimitReader(f, maxResolv))
}

func fixResolv(path string, servers []string) string {
	raw, err := readResolv(path)
	if err != nil && !(os.IsNotExist(err) && len(servers) > 0) {
		return DNSErr + " " + oneLine(err.Error())
	}
	var keep, upstream []string
	engine := false
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 2 && f[0] == "nameserver":
			if f[1] == EngineResolver {
				engine = true
			}
		case len(f) >= 1 && (f[0] == "search" || f[0] == "options" || f[0] == "domain" || f[0] == "sortlist"):
			keep = append(keep, strings.Join(f, " "))
		case strings.HasPrefix(line, "# ExtServers:"):
			upstream = extServers(line)
		}
	}
	if len(servers) == 0 {
		if !engine {
			return DNSKept
		}
		servers = upstream
	}
	servers = Usable(servers)
	if len(servers) == 0 {
		return DNSNone
	}
	var b strings.Builder
	b.WriteString("# Written by boxfork. This sandbox cannot reach the container engine's own\n# resolver (" + EngineResolver + "), so it asks these name servers itself.\n")
	for _, s := range servers {
		b.WriteString("nameserver " + s + "\n")
	}
	for _, line := range keep {
		b.WriteString(line + "\n")
	}
	// Written in place: the file is a mount of its own, which cannot be
	// replaced by renaming another over it. Never through a link.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o644)
	if err == nil {
		_, err = f.WriteString(b.String())
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		return DNSErr + " " + oneLine(err.Error())
	}
	return DNSSet + " " + strings.Join(servers, ",")
}

// extServers reads the engine's note of which servers its resolver asks:
// "# ExtServers: [10.0.0.2 host(192.168.1.1)]". A server it reaches from the
// host's side is written host(...).
func extServers(line string) []string {
	_, list, ok := strings.Cut(line, "[")
	if !ok {
		return nil
	}
	list, _, _ = strings.Cut(list, "]")
	var out []string
	for _, f := range strings.Fields(list) {
		out = append(out, strings.TrimSuffix(strings.TrimPrefix(f, "host("), ")"))
	}
	return out
}

// Usable keeps the addresses a sandbox can ask: real addresses that are not
// a loopback, which in a sandbox is the sandbox itself. IPv4 comes first,
// since a sandbox's network may carry nothing else, and no more are kept
// than a resolver reads.
//
// The daemon reads the machine's own resolver files with it, so that what it
// offers a sandbox meets the same bar as what the helper finds for itself.
func Usable(servers []string) []string {
	var v4, v6 []string
	seen := map[netip.Addr]bool{}
	for _, s := range servers {
		a, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil {
			continue
		}
		// An IPv4 address written the IPv6 way is that IPv4 address. One
		// tied to a network interface by name ("fe80::1%eth0") means
		// nothing in the sandbox, whose interfaces are its own.
		a = a.Unmap()
		if a.Zone() != "" || a.IsLoopback() || a.IsUnspecified() || a.IsMulticast() || a == broadcast || seen[a] {
			continue
		}
		seen[a] = true
		if a.Is4() {
			v4 = append(v4, a.String())
		} else {
			v6 = append(v6, a.String())
		}
	}
	out := append(v4, v6...)
	if len(out) > maxNameServers {
		out = out[:maxNameServers]
	}
	return out
}

package main

import (
	"os"
	"strings"

	"boxfork/internal/api"
	"boxfork/internal/guest"
)

// The resolver files of the machine the daemon runs on.
const (
	// hostResolv is the resolver file every program on the machine reads. On
	// a machine with systemd-resolved it names only the stub at 127.0.0.53,
	// which for a sandbox is the sandbox itself.
	hostResolv = "/etc/resolv.conf"
	// stubResolv is where systemd-resolved writes the name servers that its
	// stub asks. These are the ones a sandbox can ask too.
	stubResolv = "/run/systemd/resolve/resolv.conf"
)

// Where the name servers of a sandbox come from. The other value is the path
// of the resolver file they were read from.
const (
	fromFlag   = "--dns"
	fromEngine = "the container engine"
	// fromContainer is the process isolation mode: a sandbox reads the
	// resolver file of the container the daemon runs in, which is the same
	// file the daemon reads, and no engine gave it to the sandbox.
	fromContainer = "the container the daemon runs in"
	fromNone      = "none"
)

// nameServerLine is what boxfork info shows for the name servers a sandbox
// is given. A daemon of a build before those two fields says nothing, and
// then neither does the line.
func nameServerLine(info api.Info) string {
	switch {
	case len(info.NameServers) > 0:
		return strings.Join(info.NameServers, " ") + " (from " + info.NameServersFrom + ")"
	case info.NameServersFrom == "":
		return "unknown (the daemon is of an earlier build)"
	}
	return info.NameServersFrom
}

// nameServers says which name servers sandboxes are given, and where they
// come from. The order of preference is the flag, then the servers the
// engine forwards to, then the machine's own:
//
//   - With --dns, every sandbox gets those addresses.
//   - Without gVisor the engine's own resolver answers in the sandbox, so the
//     sandbox keeps the file the engine wrote.
//   - Under gVisor the sandbox cannot reach that resolver, so the helper
//     writes the servers the engine forwards to. The servers that come back
//     here are for the sandboxes the engine forwards to none of: the helper
//     cannot know them, because they are on the machine and not in the
//     sandbox.
func nameServers(dns []string, gvisor bool, resolvPath, stubPath string) (servers []string, from string) {
	switch {
	case len(dns) > 0:
		return dns, fromFlag
	case !gvisor:
		return nil, fromEngine
	}
	return hostNameServers(resolvPath, stubPath)
}

// hostNameServers reads the name servers of this machine that a sandbox can
// ask, and gives the file they came from. The machine's own file comes first,
// because those are the servers the machine itself asks. Where it names none
// a sandbox can ask, the file of systemd-resolved holds the servers behind
// the stub.
func hostNameServers(resolvPath, stubPath string) (servers []string, from string) {
	for _, path := range []string{resolvPath, stubPath} {
		if s := guest.Usable(readNameServers(path)); len(s) > 0 {
			return s, path
		}
	}
	return nil, fromNone
}

// readNameServers gives the addresses of the "nameserver" lines of a
// resolver file. A file that is not there, or that cannot be read, names
// none: the daemon then says so, and a sandbox still reaches the network by
// address.
//
// A link is followed, unlike in a sandbox: Ubuntu makes the resolver file of
// the machine a link to the file of systemd-resolved.
func readNameServers(path string) []string {
	// The files of the machine are the machine's own, so what they hold is
	// read without a limit on the size.
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		// A comment starts the line with "#" or ";", so the first word of a
		// comment is never "nameserver".
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "nameserver" {
			out = append(out, f[1])
		}
	}
	return out
}

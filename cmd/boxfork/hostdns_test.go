package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"boxfork/internal/api"
)

// The resolver files of a machine with systemd-resolved, as a GitHub-hosted
// runner on Azure has them: the stub on a loopback address in front, and the
// server the stub asks behind it.
const stubbedResolv = `# This is /run/systemd/resolve/stub-resolv.conf managed by man:systemd-resolved(8).
# Do not edit.
#
# This is a dynamic resolv.conf file for connecting local clients to the
# internal DNS stub resolver of systemd-resolved.
nameserver 127.0.0.53
options edns0 trust-ad
search .
`

const behindTheStub = `# This is /run/systemd/resolve/resolv.conf managed by man:systemd-resolved(8).
# Do not edit.
nameserver 168.63.129.16
search reddog.microsoft.com
`

// What the test puts at a path, in place of the text of a file.
const (
	noFile     = "\x00 the file is not there"
	aDirectory = "\x00 a directory, which no read of a file can read"
)

// put makes what a case asks for at a path and gives the path.
func put(t *testing.T, dir, name, what string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	switch what {
	case noFile:
	case aDirectory:
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	default:
		if err := os.WriteFile(path, []byte(what), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// The daemon reads the machine's own name servers to give them to a sandbox
// that the container engine leaves without one. A loopback address is the
// sandbox itself, so the file behind the stub of systemd-resolved is where
// such a machine names a server a sandbox can ask.
func TestTheNameServersOfTheMachine(t *testing.T) {
	// from is which path the servers must come from.
	const (
		ownFile  = "the file of the machine"
		stubFile = "the file behind the stub"
	)
	for _, tc := range []struct {
		name   string
		resolv string
		stub   string
		want   []string
		from   string
	}{{
		name:   "a machine with systemd-resolved: the server behind the stub",
		resolv: stubbedResolv,
		stub:   behindTheStub,
		want:   []string{"168.63.129.16"},
		from:   stubFile,
	}, {
		name:   "a machine that names a server of its own: that server",
		resolv: "nameserver 192.168.127.1\n",
		stub:   behindTheStub,
		want:   []string{"192.168.127.1"},
		from:   ownFile,
	}, {
		name:   "only a loopback address, and no file behind the stub",
		resolv: stubbedResolv,
		stub:   noFile,
		want:   nil,
		from:   fromNone,
	}, {
		name:   "only loopback addresses in both files",
		resolv: "nameserver 127.0.0.53\n",
		stub:   "nameserver 127.0.0.1\nnameserver ::1\n",
		want:   nil,
		from:   fromNone,
	}, {
		name:   "an address of IPv6 as well, with IPv4 first",
		resolv: "nameserver 127.0.0.53\n",
		stub:   "nameserver 2001:4860:4860::8888\nnameserver 9.9.9.9\n",
		want:   []string{"9.9.9.9", "2001:4860:4860::8888"},
		from:   stubFile,
	}, {
		name:   "a comment that holds the word nameserver",
		resolv: "# nameserver 10.9.9.9\n; nameserver 10.9.9.8\nnameserver 10.0.0.5\n",
		stub:   noFile,
		want:   []string{"10.0.0.5"},
		from:   ownFile,
	}, {
		name:   "neither file is there",
		resolv: noFile,
		stub:   noFile,
		want:   nil,
		from:   fromNone,
	}, {
		name:   "the file of the machine cannot be read",
		resolv: aDirectory,
		stub:   behindTheStub,
		want:   []string{"168.63.129.16"},
		from:   stubFile,
	}, {
		name:   "more name servers than a resolver reads",
		resolv: "nameserver 1.1.1.1\nnameserver 1.0.0.1\nnameserver 8.8.8.8\nnameserver 9.9.9.9\n",
		stub:   noFile,
		want:   []string{"1.1.1.1", "1.0.0.1", "8.8.8.8"},
		from:   ownFile,
	}, {
		name:   "the unspecified address, which is no server either",
		resolv: "nameserver 0.0.0.0\n",
		stub:   "nameserver 10.1.2.3\n",
		want:   []string{"10.1.2.3"},
		from:   stubFile,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			resolvPath := put(t, dir, "resolv.conf", tc.resolv)
			stubPath := put(t, dir, "stub-upstream.conf", tc.stub)
			wantFrom := tc.from
			switch tc.from {
			case ownFile:
				wantFrom = resolvPath
			case stubFile:
				wantFrom = stubPath
			}
			servers, from := hostNameServers(resolvPath, stubPath)
			if !slices.Equal(servers, tc.want) {
				t.Errorf("name servers %q, want %q", servers, tc.want)
			}
			if from != wantFrom {
				t.Errorf("from %q, want %q", from, wantFrom)
			}
		})
	}
}

// What `boxfork info` says about the name servers of a sandbox.
func TestWhatInfoSaysAboutNameServers(t *testing.T) {
	for _, tc := range []struct {
		name string
		info api.Info
		want string
	}{{
		name: "the addresses and the file they come from",
		info: api.Info{NameServers: []string{"168.63.129.16", "9.9.9.9"}, NameServersFrom: "/run/systemd/resolve/resolv.conf"},
		want: "168.63.129.16 9.9.9.9 (from /run/systemd/resolve/resolv.conf)",
	}, {
		name: "the addresses of the flag",
		info: api.Info{NameServers: []string{"1.1.1.1"}, NameServersFrom: fromFlag},
		want: "1.1.1.1 (from --dns)",
	}, {
		name: "the sandbox keeps what the engine gave it",
		info: api.Info{NameServersFrom: fromEngine},
		want: fromEngine,
	}, {
		name: "nothing names one",
		info: api.Info{NameServersFrom: fromNone},
		want: fromNone,
	}, {
		name: "a daemon of an earlier build, which does not say",
		info: api.Info{},
		want: "unknown (the daemon is of an earlier build)",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nameServerLine(tc.info); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The order of preference: the flag, then what the engine forwards to, then
// the machine's own name servers.
func TestWhereTheNameServersOfASandboxComeFrom(t *testing.T) {
	dir := t.TempDir()
	resolvPath := put(t, dir, "resolv.conf", stubbedResolv)
	stubPath := put(t, dir, "stub-upstream.conf", behindTheStub)
	gone := filepath.Join(dir, "no-such-file")

	// The flag comes first: the files of the machine do not change it.
	servers, from := nameServers([]string{"1.1.1.1"}, true, resolvPath, stubPath)
	if !slices.Equal(servers, []string{"1.1.1.1"}) || from != fromFlag {
		t.Errorf("with --dns: %q from %q", servers, from)
	}
	// Without gVisor the engine's own resolver answers in the sandbox, so
	// the sandbox keeps the file the engine wrote.
	if servers, from = nameServers(nil, false, resolvPath, stubPath); servers != nil || from != fromEngine {
		t.Errorf("without gVisor: %q from %q", servers, from)
	}
	// Under gVisor with no flag, the machine's own server is what is left
	// for a sandbox the engine forwards to nothing it can reach.
	servers, from = nameServers(nil, true, resolvPath, stubPath)
	if !slices.Equal(servers, []string{"168.63.129.16"}) || from != stubPath {
		t.Errorf("under gVisor: %q from %q", servers, from)
	}
	// And nothing where the machine names nothing a sandbox can ask.
	if servers, from = nameServers(nil, true, resolvPath, gone); servers != nil || from != fromNone {
		t.Errorf("under gVisor with no server on the machine: %q from %q", servers, from)
	}
}

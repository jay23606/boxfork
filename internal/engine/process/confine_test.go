package process

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

func box() *Box {
	return &Box{
		ID: "abc", Name: "boxfork-sbx_1", Dir: "/var/lib/boxfork/process/sandboxes/abc",
		UID: 500001, GID: 500001, User: "boxfork500001",
		PortLo: 20032, PortHi: 20063, Network: true,
	}
}

func envOf(t *testing.T, env []string, name string) string {
	t.Helper()
	for _, e := range env {
		if k, v, _ := strings.Cut(e, "="); k == name {
			return v
		}
	}
	t.Fatalf("the sandbox was given no %s; it has %v", name, env)
	return ""
}

func TestBaseEnvTellsTheSandboxItsPorts(t *testing.T) {
	env := box().baseEnv()
	if got := envOf(t, env, EnvPort); got != "20032" {
		t.Fatalf("%s is %q, want the first port of the range", EnvPort, got)
	}
	if got := envOf(t, env, EnvPortMin); got != "20032" {
		t.Fatalf("%s is %q", EnvPortMin, got)
	}
	if got := envOf(t, env, EnvPortMax); got != "20063" {
		t.Fatalf("%s is %q", EnvPortMax, got)
	}
}

func TestBaseEnvPutsTheSandboxInItsFolder(t *testing.T) {
	b := box()
	env := b.baseEnv()
	if got := envOf(t, env, "HOME"); got != b.Dir {
		t.Fatalf("HOME is %q, want the sandbox's folder %q", got, b.Dir)
	}
	// Nothing may write to the machine's /tmp, which every sandbox would
	// share, so the sandbox is pointed at one of its own.
	if got := envOf(t, env, "TMPDIR"); got != b.Dir+"/.tmp" {
		t.Fatalf("TMPDIR is %q, want a folder inside the sandbox's own", got)
	}
}

func TestBaseEnvKeepsTheSandboxFromMovingItself(t *testing.T) {
	b := box()
	b.Env = map[string]string{"HOME": "/root", "TMPDIR": "/tmp", EnvPort: "443", "LANG": "C"}
	env := b.baseEnv()
	if got := envOf(t, env, "HOME"); got != b.Dir {
		t.Fatalf("a create request moved HOME to %q", got)
	}
	if got := envOf(t, env, "TMPDIR"); got != b.tmpDir() {
		t.Fatalf("a create request moved TMPDIR to %q", got)
	}
	if got := envOf(t, env, EnvPort); got != "20032" {
		t.Fatalf("a create request said the sandbox's port is %q", got)
	}
	// What it may set, it sets.
	if got := envOf(t, env, "LANG"); got != "C" {
		t.Fatalf("LANG is %q, want what the create request asked for", got)
	}
}

func TestConfineWritesOnlyItsOwnFolderAndItsWritableVolumes(t *testing.T) {
	b := box()
	b.Mounts = []engine.Mount{{Volume: "models", Path: "/models", ReadOnly: true}, {Volume: "work", Path: "/work"}}
	spec := b.confine(nil, false)
	// The rule of a volume is for the volume's folder; see
	// TestARuleOfAVolumeIsForItsFolderAndNotForThePathItIsMountedAt.
	models, work := "/var/lib/boxfork/process/volumes/models", "/var/lib/boxfork/process/volumes/work"
	want := []string{b.Dir, work}
	if !slices.Equal(spec.Write, want) {
		t.Fatalf("the sandbox may write %v, want %v", spec.Write, want)
	}
	// It reads its own folder and every volume it mounts, and nothing of the
	// engine's folder besides; see TestASandboxReadsTheMachineButTheWayToTheEnginesFolder.
	for _, p := range []string{b.Dir, models, work} {
		if !slices.Contains(spec.Read, p) {
			t.Errorf("the sandbox may not read %s; it may read %v", p, spec.Read)
		}
	}
	for _, p := range spec.Read {
		if p == "/" || (strings.HasPrefix(p, "/var/lib/boxfork/process") && p != b.Dir && p != models && p != work) {
			t.Errorf("the sandbox may read %s, which holds the folders of other sandboxes", p)
		}
	}
	if slices.Contains(spec.Write, models) {
		t.Fatal("a read-only volume is among the paths the sandbox may write")
	}
	if slices.Contains(spec.Devices, "/dev/shm") {
		t.Fatal("/dev/shm is writable, which is one directory for every sandbox")
	}
}

// TestARuleOfAVolumeIsForItsFolderAndNotForThePathItIsMountedAt holds the
// rules to paths the daemon made. The launcher opens each path of its rules
// as root, before it becomes the sandbox's user, and the kernel follows
// every link on the way. The path a volume is mounted at is the client's,
// and it can lead through a folder that a sandbox owns, such as one that a
// sandbox made in a volume that it shares: that sandbox can put a link of
// its own in the place of the volume's link, and a rule for the path would
// then be a rule for wherever its link leads, / as well. The rule for the
// volume's folder holds the same files, as the kernel looks at the file a
// path reaches and not at the path.
func TestARuleOfAVolumeIsForItsFolderAndNotForThePathItIsMountedAt(t *testing.T) {
	b := box()
	b.Mounts = []engine.Mount{{Volume: "in", Path: "/mnt/n/sub/in"}, {Volume: "ro", Path: "/mnt/n/sub/ro", ReadOnly: true}}
	for name, spec := range map[string]guest.ConfineSpec{
		"a command": b.confine(nil, false), "the first command": b.confine(nil, true), "a port bridge": b.confineBridge(nil),
	} {
		for _, rules := range [][]string{spec.Read, spec.Write} {
			for _, p := range rules {
				if p == "/mnt/n/sub/in" || p == "/mnt/n/sub/ro" || strings.HasPrefix(p, "/mnt/n/") {
					t.Errorf("%s has a rule for %s, the path a client mounts a volume at", name, p)
				}
			}
		}
		if !slices.Contains(spec.Write, "/var/lib/boxfork/process/volumes/in") || !slices.Contains(spec.Read, "/var/lib/boxfork/process/volumes/ro") {
			t.Errorf("%s has no rule for the folders of its volumes: it may read %v and write %v", name, spec.Read, spec.Write)
		}
	}
	// What a client is told it may write is still where it mounted them.
	if got := b.outsideFolder(guest.EncodeFSSpec(guest.FSSpec{Op: "write", Path: "/etc/x"})); !strings.Contains(got, "/mnt/n/sub/in") {
		t.Errorf("a refused write does not name the path the volume is mounted at: %s", got)
	}
	if got := b.outsideFolder(guest.EncodeFSSpec(guest.FSSpec{Op: "write", Path: "/mnt/n/sub/in/x"})); got != "" {
		t.Errorf("a write in a writable volume is refused: %s", got)
	}
}

func TestConfineHoldsASandboxToItsOwnPorts(t *testing.T) {
	b := box()
	spec := b.confine(nil, false)
	if !slices.Equal(spec.Bind, []guest.PortRange{{Lo: 20032, Hi: 20063}}) {
		t.Fatalf("the sandbox may listen on %v, want its own range", spec.Bind)
	}
	// With a network it reaches what this container reaches, so the ports
	// it connects to are not held to a range.
	if !spec.AnyPort || len(spec.Connect) != 0 {
		t.Fatalf("a sandbox with a network is held to ports %v (any: %v)", spec.Connect, spec.AnyPort)
	}
	if !spec.Network {
		t.Fatal("a sandbox with a network gets the filter of one without, which refuses it UDP")
	}
	if !spec.EphemeralBind {
		t.Fatal("a program of a sandbox with a network cannot ask the kernel for a free port")
	}
}

// TestConfineWithoutANetworkConnectsToNothing is what "no network" means in
// this mode. A rule of Landlock names a port and no address, so a rule for
// the sandbox's own ports would let it reach those port numbers on any host
// at all.
func TestConfineWithoutANetworkConnectsToNothing(t *testing.T) {
	b := box()
	b.Network = false
	spec := b.confine(nil, false)
	if spec.AnyPort {
		t.Fatal("a sandbox with no network may connect to every port")
	}
	if len(spec.Connect) != 0 {
		t.Fatalf("a sandbox with no network may connect to %v, and a port rule holds for that port on every host", spec.Connect)
	}
	if spec.Network {
		t.Fatal("a sandbox with no network gets the filter of one with a network, which lets it make UDP sockets")
	}
	if spec.EphemeralBind {
		t.Fatal("a sandbox with no network may ask the kernel for a free port, outside its own range")
	}
	if !slices.Equal(spec.Bind, []guest.PortRange{{Lo: 20032, Hi: 20063}}) {
		t.Fatalf("a sandbox with no network may listen on %v, want its own range, where its port bridge reaches it", spec.Bind)
	}
}

func TestConfineBridgeReachesOnlyTheSandboxsOwnPorts(t *testing.T) {
	b := box()
	spec := b.confineBridge(nil)
	if len(spec.Bind) != 0 {
		t.Fatalf("a port bridge may listen on %v; it listens on nothing", spec.Bind)
	}
	if spec.AnyPort {
		t.Fatal("a port bridge may connect to every port, so it would reach another sandbox")
	}
	if !slices.Equal(spec.Connect, []guest.PortRange{{Lo: 20032, Hi: 20063}}) {
		t.Fatalf("a port bridge may connect to %v, want the sandbox's own range", spec.Connect)
	}
	if spec.Network || spec.EphemeralBind {
		t.Fatal("a port bridge carries a stream of TCP and may make a UDP socket or listen on a port")
	}
}

// TestABridgeIsConfinedAsABridge is what puts the bridge's own rule on the
// process that carries a bridge. A bridge confined as the sandbox would
// reach every port where the sandbox has a network, and none of its own
// where it has not.
func TestABridgeIsConfinedAsABridge(t *testing.T) {
	for _, network := range []bool{true, false} {
		b := box()
		b.Network = network
		spec := b.confineFor([]string{guest.Path, "bridge", "20040"}, nil)
		if spec.AnyPort || len(spec.Bind) != 0 || !slices.Equal(spec.Connect, []guest.PortRange{{Lo: 20032, Hi: 20063}}) {
			t.Errorf("with network=%v the bridge is confined to listen on %v and connect to %v (any port: %v), want to connect to its sandbox's range alone", network, spec.Bind, spec.Connect, spec.AnyPort)
		}
		other := b.confineFor([]string{"/bin/sh", "-c", "true"}, nil)
		if other.Network != network || len(other.Bind) == 0 {
			t.Errorf("with network=%v a command of the sandbox is confined as %+v, want the sandbox's own confinement", network, other)
		}
	}
}

// TestAFileWrittenOutsideTheFolderIsRefusedWithTheFolderNamed is what a
// client is told where it would write outside the sandbox's folder: where
// it may write instead. A read is the helper's own business, and so is a
// write in the folder or in a writable volume.
func TestAFileWrittenOutsideTheFolderIsRefusedWithTheFolderNamed(t *testing.T) {
	b := box()
	b.Mounts = []engine.Mount{{Volume: "v", Path: "/mnt/v"}, {Volume: "r", Path: "/mnt/r", ReadOnly: true}}
	for _, c := range []struct {
		spec    guest.FSSpec
		refused bool
	}{
		{guest.FSSpec{Op: "write", Path: "/tmp/x"}, true},
		{guest.FSSpec{Op: "mkdir", Path: "/work"}, true},
		{guest.FSSpec{Op: "remove", Path: "/etc/passwd"}, true},
		{guest.FSSpec{Op: "rename", Path: b.Dir + "/a", To: "/tmp/a"}, true},
		{guest.FSSpec{Op: "write", Path: "/mnt/r/x"}, true},
		{guest.FSSpec{Op: "write", Path: b.Dir + "/../x"}, true},
		{guest.FSSpec{Op: "write", Path: b.Dir + "x"}, true},
		{guest.FSSpec{Op: "write", Path: b.Dir + "/x"}, false},
		{guest.FSSpec{Op: "write", Path: "x"}, false},
		{guest.FSSpec{Op: "rename", Path: b.Dir + "/a", To: b.Dir + "/b"}, false},
		{guest.FSSpec{Op: "mkdir", Path: "/mnt/v/d"}, false},
		{guest.FSSpec{Op: "read", Path: "/etc/passwd"}, false},
		{guest.FSSpec{Op: "list", Path: "/"}, false},
	} {
		got := b.outsideFolder(guest.EncodeFSSpec(c.spec))
		if c.refused != (got != "") {
			t.Errorf("%s of %s (to %q): refused=%v, want %v (%s)", c.spec.Op, c.spec.Path, c.spec.To, got != "", c.refused, got)
			continue
		}
		if !c.refused {
			continue
		}
		var h guest.FSHeader
		if err := json.Unmarshal([]byte(got), &h); err != nil {
			t.Fatalf("the refusal is not a header of the helper: %q", got)
		}
		if h.OK || h.Code != guest.CodePermission || !strings.Contains(h.Message, b.Dir) || !strings.Contains(h.Message, "/mnt/v") {
			t.Errorf("%s of %s is refused with %+v, want a refusal that names the folder %s and the writable volume", c.spec.Op, c.spec.Path, h, b.Dir)
		}
	}
}

// TestASandboxReadsTheMachineButTheWayToTheEnginesFolder holds readPaths to
// what it gives at each level of a machine: every entry of /, and of each
// directory on the way, but the one that leads to the engine's folder; no
// link, since a link could lead there; and nothing inside that folder.
func TestASandboxReadsTheMachineButTheWayToTheEnginesFolder(t *testing.T) {
	tree := map[string][]os.DirEntry{
		"/":     {dirEntry("bin", 0), dirEntry("data", os.ModeDir), dirEntry("etc", os.ModeDir), dirEntry("app", os.ModeDir), dirEntry("lib", os.ModeSymlink), dirEntry("into-data", os.ModeSymlink)},
		"/data": {dirEntry("api-key", 0), dirEntry("process", os.ModeDir), dirEntry("cache", os.ModeDir)},
	}
	list := func(dir string) ([]os.DirEntry, error) {
		entries, ok := tree[dir]
		if !ok {
			t.Fatalf("readPaths listed %s, which is not on the way to the engine's folder", dir)
		}
		return entries, nil
	}
	got, err := readPaths([]string{"/data/process"}, list)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/bin", "/etc", "/app", "/data/api-key", "/data/cache"}
	if !slices.Equal(got, want) {
		t.Fatalf("a sandbox may read %v, want %v", got, want)
	}
	for _, root := range []string{"/", "", "relative/path"} {
		if _, err := readPaths([]string{root}, list); err == nil {
			t.Errorf("an engine folder of %q was taken, and no way to it can be left out", root)
		}
	}
}

// dirEntry is a stand-in for an entry of a directory, of a type.
func dirEntry(name string, typ os.FileMode) os.DirEntry { return fakeEntry{name, typ} }

type fakeEntry struct {
	name string
	typ  os.FileMode
}

func (f fakeEntry) Name() string               { return f.name }
func (f fakeEntry) IsDir() bool                { return f.typ.IsDir() }
func (f fakeEntry) Type() os.FileMode          { return f.typ }
func (f fakeEntry) Info() (os.FileInfo, error) { return nil, os.ErrNotExist }

func TestConfineOnlyTheFirstProcessCollectsOrphans(t *testing.T) {
	b := box()
	if !b.confine(nil, true).Subreaper {
		t.Fatal("the sandbox's first process does not collect its orphaned processes")
	}
	if b.confine(nil, false).Subreaper {
		t.Fatal("a later process of the sandbox collects orphaned processes")
	}
}

func TestCheckBridgeRefusesAPortOfAnotherSandbox(t *testing.T) {
	b := box()
	for _, port := range []int{1, 80, 20031, 20064, 65535} {
		err := b.checkBridge(port)
		if err == nil {
			t.Fatalf("a bridge to port %d, which is not the sandbox's, was allowed", port)
		}
		if !strings.Contains(err.Error(), EnvPortMin) {
			t.Fatalf("the refusal does not say how a sandbox learns its ports: %v", err)
		}
	}
	for _, port := range []int{20032, 20050, 20063} {
		if err := b.checkBridge(port); err != nil {
			t.Fatalf("a bridge to the sandbox's own port %d was refused: %v", port, err)
		}
	}
}

func TestBridgePortReadsTheHelpersCommandLine(t *testing.T) {
	if port, ok := bridgePort([]string{guest.Path, "bridge", "20040"}); !ok || port != 20040 {
		t.Fatalf("the bridge's port came out as %d, %v", port, ok)
	}
	for _, argv := range [][]string{
		{guest.Path, "run"},
		{guest.Path, "bridge"},
		{guest.Path, "bridge", "no"},
		{"/bin/sh", "bridge", "80"},
	} {
		if _, ok := bridgePort(argv); ok {
			t.Fatalf("%v was read as a port bridge", argv)
		}
	}
}

func TestMergeEnvLetsOneCommandReplaceAnEntry(t *testing.T) {
	got := mergeEnv([]string{"A=1", "B=2"}, []string{"B=3", "C=4"})
	want := []string{"A=1", "B=3", "C=4"}
	if !slices.Equal(got, want) {
		t.Fatalf("the environment is %v, want %v", got, want)
	}
}

// TestASandboxInheritsTheSearchPathsOfTheContainerAndNoSecret is what a
// sandbox of this mode takes from the daemon's own environment: the search
// paths, the language and the time zone, and the variables of the GPU
// stack, and nothing else unless the daemon names it. A rented container's
// environment often holds a token, which must not reach a sandbox.
func TestASandboxInheritsTheSearchPathsOfTheContainerAndNoSecret(t *testing.T) {
	daemon := []string{
		"PATH=/opt/conda/bin:/usr/bin:/bin", "LD_LIBRARY_PATH=/usr/local/cuda/lib64",
		"LANG=C.UTF-8", "LC_ALL=C.UTF-8", "TZ=UTC",
		"NVIDIA_VISIBLE_DEVICES=all", "NVIDIA_DRIVER_CAPABILITIES=compute,utility", "CUDA_VERSION=12.4.0",
		"HF_TOKEN=hf_abcdefghijklmnop", "AWS_SECRET_ACCESS_KEY=abc", "OPENAI_API_KEY=sk-x",
		"PYTHONPATH=/app/src", "HOME=/root", "BOXFORK_API_KEY=abx_x", "MY_CUDA_THING=1", "NOEQUALS",
	}
	got := Inherited(daemon, nil)
	for _, name := range []string{"PATH", "LD_LIBRARY_PATH", "LANG", "LC_ALL", "TZ", "NVIDIA_VISIBLE_DEVICES", "NVIDIA_DRIVER_CAPABILITIES", "CUDA_VERSION"} {
		if _, ok := got[name]; !ok {
			t.Errorf("a sandbox does not inherit %s from the daemon", name)
		}
	}
	for _, name := range []string{"HF_TOKEN", "AWS_SECRET_ACCESS_KEY", "OPENAI_API_KEY", "PYTHONPATH", "HOME", "BOXFORK_API_KEY", "MY_CUDA_THING", "NOEQUALS"} {
		if v, ok := got[name]; ok {
			t.Errorf("a sandbox inherits %s=%q from the daemon, which is on no list", name, v)
		}
	}
	if got["PATH"] != "/opt/conda/bin:/usr/bin:/bin" {
		t.Errorf("PATH came over as %q", got["PATH"])
	}
	// A name the daemon was told to give.
	added := Inherited(daemon, []string{"PYTHONPATH", "NOT_SET"})
	if added["PYTHONPATH"] != "/app/src" {
		t.Errorf("a name given to the daemon was not inherited: %v", added)
	}
	if _, ok := added["NOT_SET"]; ok {
		t.Error("a name the daemon's environment does not have was inherited as empty")
	}

	// The creator's own value wins over what the sandbox inherits, and
	// the daemon still says where the sandbox is and which ports are its.
	b := box()
	b.Env = withInherited(Inherited(daemon, nil), map[string]string{"PATH": "/creator/bin", "HOME": "/elsewhere"})
	env := b.confine(nil, false).Env
	if got := envOf(t, env, "PATH"); got != "/creator/bin" {
		t.Errorf("the creator's PATH lost to the daemon's: %q", got)
	}
	if got := envOf(t, env, "LD_LIBRARY_PATH"); got != "/usr/local/cuda/lib64" {
		t.Errorf("the sandbox did not get the daemon's LD_LIBRARY_PATH: %q", got)
	}
	if got := envOf(t, env, "HOME"); got != b.Dir {
		t.Errorf("HOME is %q, want the sandbox's folder", got)
	}
	for _, e := range env {
		if strings.HasPrefix(e, "HF_TOKEN=") {
			t.Errorf("the sandbox has %s", e)
		}
	}
}

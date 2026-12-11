//go:build linux && (amd64 || arm64)

package process

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/gpu"
	"boxfork/internal/guest"
)

// Config is how an Engine is set up.
type Config struct {
	// Root is the engine's own folder: the sandboxes' folders, their
	// records, the snapshots and the volumes. It must outlive the daemon,
	// because it is where a restarted daemon finds its sandboxes again.
	Root string
	// Image is the one image a sandbox may name. A sandbox of this engine
	// uses the programs of the container the daemon runs in, so there is no
	// image to start from and no other to accept.
	Image string
	// MaxProcs is the most processes one sandbox's user may have at once,
	// and MaxFiles the most open files one of its processes may have.
	MaxProcs int
	MaxFiles int
	// Inherit is what every sandbox takes from the daemon's own environment;
	// see Inherited. A creator's own value of a name wins.
	Inherit map[string]string
	// Helper is the sandbox helper of this daemon. It is put on the machine
	// when the engine starts, before any process of any sandbox, so that a
	// daemon that was upgraded and found its sandboxes again starts their
	// processes through its own launcher and not through the one an
	// earlier build left there. Nil leaves the machine's copy as it is.
	Helper []byte
	Log    *slog.Logger
	// Now is the clock; tests replace it.
	Now func() time.Time
}

// Engine runs sandboxes as plain processes of this container. It
// implements engine.Engine.
type Engine struct {
	cfg   Config
	root  root
	facts Facts

	mu sync.Mutex
	// boxes is every sandbox this engine has, by its identifier. The
	// records on disk are what a later daemon reads; this is the same thing
	// while the daemon runs.
	boxes map[string]*Box
	// uidLo and uidHi are the users this machine lets the engine give out.
	uidLo, uidHi int
	// ports is the window the sandboxes' ranges of ports come from.
	ports portWindow
	// claimed are the users that creates have picked and not yet given to
	// a box.
	claimed map[int]bool
	// busy reports whether a process of the machine runs as a user; see
	// userBusy, which tests replace.
	busy func(uid int) (bool, error)
	// stopReaper ends the collecting of stray processes.
	stopReaper func()
}

var _ Mode = (*Engine)(nil)
var _ engine.Killer = (*Engine)(nil)

// New makes the engine and finds the sandboxes of an earlier daemon again.
// It refuses, and says what is missing, where this machine cannot keep
// sandboxes apart this way.
func New(cfg Config) (Mode, error) {
	if cfg.Root == "" {
		return nil, errors.New("the process isolation mode needs a folder of its own")
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	facts, err := check()
	if err != nil {
		return nil, err
	}
	m, err := uidMap()
	if err != nil {
		return nil, err
	}
	lo, hi, err := uidWindow(m)
	if err != nil {
		return nil, err
	}
	ports, err := machinePortWindow()
	if err != nil {
		return nil, err
	}
	facts.PortsFrom, facts.PortsTo = ports.lo, ports.hi
	e := &Engine{cfg: cfg, root: root(cfg.Root), facts: facts, boxes: map[string]*Box{}, uidLo: lo, uidHi: hi, ports: ports, claimed: map[int]bool{}, busy: userBusy}
	if err := e.root.dirs(); err != nil {
		return nil, fmt.Errorf("making the folder of the process isolation mode: %w", err)
	}
	opened, err := e.root.openWay()
	if err != nil {
		return nil, err
	}
	if len(opened) > 0 {
		cfg.Log.Info("these directories now let anyone walk through them, which a sandbox needs to reach its own folder; what is in them is still root's alone", "directories", strings.Join(opened, " "))
	}
	if cfg.Helper != nil {
		if err := installHelper(cfg.Helper, 0o755); err != nil {
			return nil, err
		}
	}
	saved, err := e.root.load()
	if err != nil {
		return nil, err
	}
	for _, b := range saved {
		e.boxes[b.ID] = b
		if n := b.now(); n.alive(b.UID) {
			cfg.Log.Info("found a sandbox of an earlier daemon still running", "sandbox", b.Name, "user", b.UID, "pid", n.pid, "paused", n.paused)
			if !n.paused {
				// A daemon that was killed between the stop and the continue of
				// a snapshot left the sandbox's processes stopped, and nothing
				// else would ever continue them. The record says whether the
				// user paused the sandbox; one that was not paused carries on.
				if _, err := signalUser(b.UID, syscall.SIGCONT); err != nil {
					cfg.Log.Warn("could not let a sandbox of an earlier daemon carry on", "sandbox", b.Name, "error", err)
				}
			}
			continue
		}
		// Its first process is gone. The record is kept until the daemon
		// asks for the sandbox to be removed, as it does for a container
		// that is gone: that is where the user and the folder go.
		cfg.Log.Info("a sandbox of an earlier daemon is no longer running", "sandbox", b.Name, "user", b.UID)
	}
	if err := e.sweep(); err != nil {
		return nil, err
	}
	if err := e.root.sweepPartial(cfg.Log); err != nil {
		return nil, err
	}
	if err := becomeSubreaper(); err != nil {
		// Without it the processes a sandbox leaves running are given to
		// the first process of the container, which may not collect them,
		// and each one then counts against its sandbox's limit of
		// processes for as long as the container lives.
		cfg.Log.Warn("this kernel will not give this daemon the processes of a sandbox that lose their parent, so they are collected by the first process of this container; run the daemon as that process, or under one that collects them", "error", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	e.stopReaper = stop
	go e.reap(ctx)
	return e, nil
}

// machinePortWindow is the window of ports below the ephemeral ports of
// this container's network; see windowBelow.
func machinePortWindow() (portWindow, error) {
	b, err := os.ReadFile(localPortRange)
	if err != nil {
		return portWindow{}, fmt.Errorf("the process isolation mode reads which ports the kernel picks for itself from %s: %w", localPortRange, err)
	}
	lo, err := ephemeralStart(string(b))
	if err != nil {
		return portWindow{}, err
	}
	return windowBelow(lo)
}

// Facts says what the kernel of this machine enforces.
func (e *Engine) Facts() Facts { return e.facts }

// sweep deletes the folders under the engine's own that no record names.
// One is left behind by a daemon that was killed while it was making a
// sandbox: the folder and the user are made before the record is written,
// so a daemon that never wrote it has nobody to delete them. Nothing of
// the sandbox ran, because its first process is started after the record
// is written.
//
// It runs at the start of the daemon, where no sandbox of this daemon
// exists yet, so a folder the records do not name is nobody's.
func (e *Engine) sweep() error {
	entries, err := os.ReadDir(filepath.Join(string(e.root), fsDir))
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(e.boxes))
	for id := range e.boxes {
		known[id] = true
	}
	for _, entry := range entries {
		if known[entry.Name()] {
			continue
		}
		dir := e.root.fsPath(entry.Name())
		uid := -1
		if st, err := os.Stat(dir); err == nil {
			if sys, ok := st.Sys().(*syscall.Stat_t); ok {
				uid = int(sys.Uid)
			}
		}
		e.cfg.Log.Warn("deleting the folder of a sandbox that was never recorded; a daemon was killed while it was being made", "folder", dir, "user", uid)
		if uid > 0 {
			if err := killUser(uid, 30*time.Second, tick); err != nil {
				return fmt.Errorf("ending the processes left over from a sandbox that was never recorded: %w", err)
			}
			if err := delUser(userName(uid)); err != nil {
				e.cfg.Log.Warn("could not take back the user of a sandbox that was never recorded", "user", uid, "error", err)
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("deleting the folder of a sandbox that was never recorded: %w", err)
		}
	}
	return nil
}

// Close ends the engine's own work. The sandboxes keep running.
func (e *Engine) Close() error {
	if e.stopReaper != nil {
		e.stopReaper()
	}
	return nil
}

// reapEvery is how often the strays are collected.
const reapEvery = 2 * time.Second

// reap collects the processes of sandboxes that lost their parent and were
// given to this daemon, which happens where the daemon is the first
// process of its container. Without it such a process would wait to be
// collected for as long as the daemon runs, and count against the
// sandbox's limit of processes.
func (e *Engine) reap(ctx context.Context) {
	t := time.NewTicker(reapEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			reapStrays()
		}
	}
}

func (e *Engine) Info(context.Context) (engine.Info, error) {
	name, err := os.Hostname()
	if err != nil {
		name = "unknown"
	}
	return engine.Info{
		Product: Product, Name: name, Version: e.facts.Kernel,
		Arch: machineArch(), OS: "linux",
		Runtimes: []string{Runtime}, DefaultRuntime: Runtime,
	}, nil
}

// CheckSnapshots says why a snapshot would not hold what a sandbox wrote.
// It never does: a snapshot of this engine is a copy of the sandbox's
// folder, which the daemon makes itself. So the daemon does not have to
// try it with a pair of trial sandboxes at every start.
func (e *Engine) CheckSnapshots() string { return "" }

// EnsureImage answers for the one image a sandbox may name, and for the
// snapshots this engine has taken. It never fetches anything: a sandbox
// uses the programs of the container the daemon runs in.
func (e *Engine) EnsureImage(ctx context.Context, ref string) (engine.Image, error) {
	return e.LocalImage(ctx, ref)
}

func (e *Engine) LocalImage(_ context.Context, ref string) (engine.Image, error) {
	img := engine.Image{ID: "process:" + ref, Arch: machineArch(), OS: "linux"}
	if ref == e.cfg.Image {
		return img, nil
	}
	if st, err := os.Stat(e.root.imagePath(ref)); err == nil && st.IsDir() {
		return img, nil
	}
	if strings.HasPrefix(ref, SnapshotPrefix) {
		// A snapshot of this engine whose files are gone. The daemon drops
		// such a snapshot at its start and answers a sandbox made from it
		// as one whose files are gone, and both need to be told that it is
		// not here at all.
		return engine.Image{}, fmt.Errorf("%w: the saved files of %s are not in %s", engine.ErrNotFound, ref, e.root.imagePath(ref))
	}
	// Not ErrNotFound: an image this mode does not have is not an image
	// that could be fetched, and the caller is told why rather than being
	// sent to look for it.
	return engine.Image{}, fmt.Errorf("%w: a sandbox of the process isolation mode has no image of its own. It runs the programs of the container the daemon runs in, so the only image it takes is %q, and %q cannot be given to it. Put what a sandbox needs in the container the daemon runs in", engine.ErrUnsupported, e.cfg.Image, ref)
}

// EnsureNetwork reports that this engine keeps no sandbox from another on
// the network. There is one network for all of them: the container's own.
func (e *Engine) EnsureNetwork(context.Context, string) (bool, error) { return false, nil }

// NetworkSubnets names no address range. The sandboxes are on the
// container's own network, whose range is not this daemon's to speak for.
func (e *Engine) NetworkSubnets(context.Context, string) ([]string, error) { return nil, nil }

func (e *Engine) Create(_ context.Context, spec engine.CreateSpec) (string, error) {
	if _, err := e.LocalImage(context.Background(), spec.Image); err != nil {
		return "", err
	}
	if spec.Network == "none" && !e.facts.Ports {
		// A sandbox of this mode has the container's own network. What
		// keeps the network from it is Landlock, which refuses every TCP
		// connect and every listen outside the sandbox's own ports, and the
		// seccomp filter, which refuses every other kind of socket of the
		// internet; a kernel that does not hold a process to its port rules
		// cannot do the first at all, and a sandbox must not be handed over
		// with a network it asked not to have.
		why := e.facts.PortsWhy
		if why == "" {
			why = "the measurement said nothing more"
		}
		return "", fmt.Errorf("%w: a sandbox with its network off cannot be made on this kernel. In the process isolation mode a sandbox is on this container's own network, and what keeps it off the network is Landlock refusing every TCP connection and every port but the sandbox's own; this kernel does not hold a process to those rules (Landlock ABI %d: %s). Create the sandbox with its network on, or run the daemon on a kernel whose Landlock governs ports", engine.ErrUnsupported, e.facts.LandlockABI, why)
	}
	if e.named(spec.Name) {
		return "", fmt.Errorf("a sandbox named %q is already here", spec.Name)
	}
	var gpus []string
	if spec.GPU != nil {
		// The GPUs are given by their device files, so a GPU whose file
		// cannot be found is refused here, before anything is made.
		if _, err := machineGPUFiles.of(spec.GPU.DeviceIDs); err != nil {
			return "", &gpu.ErrUnavailable{Reason: err.Error()}
		}
		gpus = spec.GPU.DeviceIDs
	}
	uid, err := e.claimUser()
	if err != nil {
		return "", err
	}
	// The claim is let go when this create returns: by then the box holds
	// the user, or there is no box.
	defer func() {
		e.mu.Lock()
		delete(e.claimed, uid)
		e.mu.Unlock()
	}()
	// The name again, the ports and the entry in the list, under one lock:
	// another create may have taken the name meanwhile.
	e.mu.Lock()
	for _, b := range e.boxes {
		if b.Name == spec.Name {
			e.mu.Unlock()
			return "", fmt.Errorf("a sandbox named %q is already here", spec.Name)
		}
	}
	lo, hi, err := nextPorts(e.list(), e.ports)
	if err != nil {
		e.mu.Unlock()
		return "", err
	}
	b := &Box{
		ID: newID(), Name: spec.Name, Image: spec.Image, Labels: spec.Labels,
		UID: uid, GID: uid, User: userName(uid), PortLo: lo, PortHi: hi,
		Network: spec.Network != "none", Env: withInherited(e.cfg.Inherit, spec.Env), Mounts: spec.Mounts,
		MaxProcs: e.cfg.MaxProcs, MaxFiles: e.cfg.MaxFiles, GPUs: gpus,
	}
	if spec.PidsLimit > 0 {
		b.MaxProcs = int(spec.PidsLimit)
	}
	b.Dir = e.root.fsPath(b.ID)
	// Put in the list before anything is made, so that no other create
	// takes the same user or the same ports.
	e.boxes[b.ID] = b
	e.mu.Unlock()

	if err := e.make(b); err != nil {
		e.mu.Lock()
		delete(e.boxes, b.ID)
		e.mu.Unlock()
		e.unmake(b)
		return "", err
	}
	if err := e.root.save(b); err != nil {
		e.mu.Lock()
		delete(e.boxes, b.ID)
		e.mu.Unlock()
		e.unmake(b)
		return "", fmt.Errorf("recording the sandbox: %w", err)
	}
	return b.ID, nil
}

// named reports whether a sandbox has this name already.
func (e *Engine) named(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, b := range e.boxes {
		if b.Name == name {
			return true
		}
	}
	return false
}

// claimUser picks the user of a sandbox that is being made and claims it,
// so that no other create picks it too; the caller lets the claim go once
// the box holds the user. Whether a process of the machine still runs as a
// user is a read of the whole process table, so it is asked without the
// engine's lock: a create would otherwise hold every other call of the
// engine for that long. The machine's lists of users and groups are read
// at each create, without the lock as well: an account can be added to
// the container while the daemon runs.
func (e *Engine) claimUser() (int, error) {
	known, err := machineAccounts()
	if err != nil {
		return 0, err
	}
	tried := map[int]bool{}
	for {
		e.mu.Lock()
		uid, err := nextUID(e.uidLo, e.uidHi, e.list(), known, func(uid int) (bool, error) { return e.claimed[uid] || tried[uid], nil })
		if err == nil {
			e.claimed[uid] = true
		}
		e.mu.Unlock()
		if err != nil {
			return 0, err
		}
		busy, err := e.busy(uid)
		if err == nil && !busy {
			return uid, nil
		}
		e.mu.Lock()
		delete(e.claimed, uid)
		e.mu.Unlock()
		if err != nil {
			return 0, err
		}
		tried[uid] = true
	}
}

// make gives a box its user, its folder and its volumes.
func (e *Engine) make(b *Box) error {
	if err := addUser(b.User, b.UID, b.GID, b.Dir); err != nil {
		// A container whose lists cannot be written still runs sandboxes:
		// the kernel takes a number, not a name. Only a program that asks
		// the machine who it is goes without an answer.
		e.cfg.Log.Warn("a sandbox's user is not in this container's list of users, so a program that asks who it is gets no answer", "sandbox", b.Name, "error", err)
	}
	// Nobody but the sandbox may enter its folder, and nothing of the
	// machine's may be written through it.
	if err := os.MkdirAll(b.Dir, 0o700); err != nil {
		return fmt.Errorf("making the sandbox's folder: %w", err)
	}
	if b.Image != e.cfg.Image {
		// Made from a snapshot: the snapshot is a copy of a folder, and
		// this is the copy back.
		if err := copyTree(e.root.imagePath(b.Image), b.Dir, b.UID, b.GID); err != nil {
			return fmt.Errorf("copying the saved files into the sandbox's folder: %w", err)
		}
	}
	// Nothing may write to the machine's /tmp, which every sandbox would
	// share, so each sandbox is given one of its own and told about it.
	if err := os.MkdirAll(b.tmpDir(), 0o700); err != nil {
		return fmt.Errorf("making the sandbox's folder for temporary files: %w", err)
	}
	if err := chownTree(b.Dir, b.UID, b.GID); err != nil {
		return fmt.Errorf("giving the sandbox its folder: %w", err)
	}
	if err := os.Chmod(b.Dir, 0o700); err != nil {
		return err
	}
	for _, m := range b.Mounts {
		if err := e.mount(m); err != nil {
			return err
		}
	}
	return nil
}

// unmake takes back what make gave, for a box that is not to be used. It
// reports nothing: it is the second half of a failure that is already
// being reported.
func (e *Engine) unmake(b *Box) {
	if err := killUser(b.UID, 10*time.Second, tick); err != nil {
		e.cfg.Log.Error("could not end the processes of a sandbox that was not made", "sandbox", b.Name, "error", err)
		return
	}
	if err := os.RemoveAll(b.Dir); err != nil {
		e.cfg.Log.Error("could not delete the folder of a sandbox that was not made", "sandbox", b.Name, "error", err)
	}
	if err := delUser(b.User); err != nil {
		e.cfg.Log.Warn("could not take back the user of a sandbox that was not made", "sandbox", b.Name, "error", err)
	}
	e.root.forget(b.ID)
}

func tick() <-chan time.Time { return time.After(20 * time.Millisecond) }

// mount makes a volume reachable at the path a sandbox asked for. There is
// one filesystem and no way to mount anything in it, so the path is a link
// to the volume's folder, and every sandbox that mounts that volume at
// that path reaches the same folder. Landlock decides which of them may
// write there, not the folder's own permissions.
//
// The link goes only in a folder of root's that no other user may change,
// and in the folder that was looked at; see mountFolder.
func (e *Engine) mount(m engine.Mount) error {
	vol := e.root.volumePath(m.Volume)
	if st, err := os.Stat(vol); err != nil || !st.IsDir() {
		return fmt.Errorf("mounting %s: volume %q does not exist", m.Path, m.Volume)
	}
	// Open permissions, and a sticky bit so that one sandbox cannot delete
	// what another wrote: which sandbox may write at all is Landlock's
	// answer, and a read-only mount is refused by it.
	if err := sticky(vol); err != nil {
		return fmt.Errorf("mounting %s: %w", m.Path, err)
	}
	dir, err := mountFolder(m)
	if err != nil {
		return err
	}
	defer dir.Close()
	// The link by the folder that was opened and looked at, and not by the
	// path again: a link put on the path since would not move it.
	at := fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), path.Base(m.Path))
	switch dest, err := os.Readlink(at); {
	case err == nil && dest == vol:
		return nil
	case err == nil:
		return fmt.Errorf("%w: %s already leads to %s on this machine, so volume %q cannot be mounted there. In the process isolation mode a volume is a folder of the machine, and two volumes cannot share a path", engine.ErrUnsupported, m.Path, dest, m.Volume)
	}
	if _, err := os.Lstat(at); err == nil {
		return fmt.Errorf("%w: %s is already there on this machine, so volume %q cannot be mounted over it. In the process isolation mode the sandboxes and the daemon have one filesystem, and a volume is a folder in it", engine.ErrUnsupported, m.Path, m.Volume)
	}
	if err := os.Symlink(vol, at); err != nil {
		return fmt.Errorf("mounting volume %q at %s: %w", m.Volume, m.Path, err)
	}
	return nil
}

// mountFolder opens the folder the link of a mount goes in, and refuses one
// that a user other than root may change. The daemon makes the link as
// root, and the path is the client's: a folder on it can be a sandbox's
// own, such as one that a sandbox made in a volume it shares. That sandbox
// could put a link to any folder of the machine in the place of its folder,
// and root would make the link there, under a name that the client chose;
// or it could put a link of its own in the place of the volume's link. So
// the folder must be root's, and only root may write it, unless it has the
// sticky bit, which keeps every user from the links of root's in it: the
// folder of a volume and /tmp are such folders.
func mountFolder(m engine.Mount) (*os.File, error) {
	parent := path.Dir(m.Path)
	dir, err := os.Open(parent)
	if err != nil {
		return nil, fmt.Errorf("%w: %s cannot be mounted at %s, because %s is not a directory of this machine. In the process isolation mode a volume's path is a real path of the container the daemon runs in", engine.ErrUnsupported, m.Volume, m.Path, parent)
	}
	st, err := dir.Stat()
	if err != nil {
		dir.Close()
		return nil, fmt.Errorf("mounting volume %q at %s: looking at %s: %w", m.Volume, m.Path, parent, err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	switch {
	case !st.IsDir():
		dir.Close()
		return nil, fmt.Errorf("%w: %s cannot be mounted at %s, because %s is not a directory of this machine. In the process isolation mode a volume's path is a real path of the container the daemon runs in", engine.ErrUnsupported, m.Volume, m.Path, parent)
	case !ok || sys.Uid != 0:
		dir.Close()
		return nil, fmt.Errorf("%w: %s cannot be mounted at %s, because the folder %s is not root's: a program of the user it belongs to could put a link of its own where the daemon puts the volume's. In the process isolation mode a volume is mounted in a folder that only root changes", engine.ErrUnsupported, m.Volume, m.Path, parent)
	case st.Mode().Perm()&0o022 != 0 && st.Mode()&os.ModeSticky == 0:
		dir.Close()
		return nil, fmt.Errorf("%w: %s cannot be mounted at %s, because users other than root may write the folder %s, which has no sticky bit: a program of a sandbox could put a link of its own where the daemon puts the volume's. In the process isolation mode a volume is mounted in a folder that only root changes", engine.ErrUnsupported, m.Volume, m.Path, parent)
	}
	return dir, nil
}

// unmount takes away the links that mount made, where no other sandbox has
// the volume at that path.
func (e *Engine) unmount(b *Box) {
	for _, m := range b.Mounts {
		e.mu.Lock()
		shared := false
		for _, other := range e.boxes {
			if other.ID == b.ID {
				continue
			}
			for _, om := range other.Mounts {
				if om.Path == m.Path && om.Volume == m.Volume {
					shared = true
				}
			}
		}
		e.mu.Unlock()
		if shared {
			continue
		}
		if dest, err := os.Readlink(m.Path); err == nil && dest == e.root.volumePath(m.Volume) {
			os.Remove(m.Path)
		}
	}
}

// CopyIn puts the sandbox helper on the machine. It is the only file this
// engine takes: a sandbox's own files go in through the helper, and the
// helper itself is the one program the daemon puts there.
//
// There is one copy of it for the whole machine, at the path the daemon
// knows it by, and it belongs to root: no sandbox can write to it, so no
// sandbox can change what confines the next one. It is written to a new
// file and moved into place, so the copy that a sandbox is running at the
// time is left alone.
func (e *Engine) CopyIn(_ context.Context, id string, files []engine.File) error {
	if _, err := e.box(id); err != nil {
		return err
	}
	for _, f := range files {
		if f.Path != guest.Path {
			return fmt.Errorf("%w: the process isolation mode takes only the sandbox helper at %s, and not %s. A sandbox's own files are written through the helper", engine.ErrUnsupported, guest.Path, f.Path)
		}
		if err := installHelper(f.Data, os.FileMode(f.Mode)); err != nil {
			return err
		}
	}
	return nil
}

// installHelper puts the sandbox helper at guest.Path, unless the copy
// there is already the same.
func installHelper(data []byte, mode os.FileMode) error {
	return installHelperAt(guest.Path, data, mode)
}

// installHelperAt is installHelper to any path. The new copy is written to a
// file of its own and moved into place, so two creates that put the helper
// there at once each move a whole file, and the copy a sandbox runs at the
// time is left alone.
func installHelperAt(dest string, data []byte, mode os.FileMode) error {
	dir := path.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if old, err := os.ReadFile(dest); err == nil && bytes.Equal(old, data) {
		return nil
	}
	f, err := os.CreateTemp(dir, path.Base(dest)+".new-*")
	if err != nil {
		return fmt.Errorf("writing the sandbox helper: %w", err)
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp)
		return fmt.Errorf("writing the sandbox helper: %w", werr)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("putting the sandbox helper in place: %w", err)
	}
	return nil
}

// Start starts the sandbox's first process: the helper's init, confined as
// everything of the sandbox is. It is in a session of its own and has no
// tie to the life of the daemon, so a daemon that is killed leaves the
// sandbox running and finds it again at its next start.
func (e *Engine) Start(_ context.Context, id string) error {
	b, err := e.box(id)
	if err != nil {
		return err
	}
	if b.alive() {
		return nil
	}
	p, err := e.startInit(b)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.PID, b.Started, b.Paused, b.ExitCode = p.pid, p.started, false, 0
	b.mu.Unlock()
	return e.root.save(b)
}

func (e *Engine) Remove(_ context.Context, id string) error {
	b, err := e.box(id)
	if errors.Is(err, engine.ErrNotFound) {
		// Removing what is not there is done, as it is for a container.
		return nil
	}
	if err != nil {
		return err
	}
	// Every process of the user first, and only then the folder: a process
	// that ran on would write into the folder of a later sandbox.
	if err := killUser(b.UID, 30*time.Second, tick); err != nil {
		return fmt.Errorf("removing sandbox %s: %w", b.Name, err)
	}
	e.unmount(b)
	if err := os.RemoveAll(b.Dir); err != nil {
		return fmt.Errorf("deleting the folder of sandbox %s: %w", b.Name, err)
	}
	if err := delUser(b.User); err != nil {
		e.cfg.Log.Warn("could not take back a sandbox's user", "sandbox", b.Name, "error", err)
	}
	// Last: while the record is there, the user and the ports are not given
	// to another sandbox.
	if err := e.root.forget(b.ID); err != nil {
		return fmt.Errorf("forgetting sandbox %s: %w", b.Name, err)
	}
	e.mu.Lock()
	delete(e.boxes, b.ID)
	e.mu.Unlock()
	return nil
}

// Kill ends every process of a sandbox and leaves the sandbox where it is,
// which is what a reset needs: no process of the sandbox as it was may run
// on into the sandbox as it becomes.
func (e *Engine) Kill(_ context.Context, id string) error {
	b, err := e.box(id)
	if err != nil {
		return err
	}
	if err := killUser(b.UID, 30*time.Second, tick); err != nil {
		return err
	}
	b.mu.Lock()
	b.PID, b.Started, b.Paused = 0, 0, false
	b.mu.Unlock()
	return e.root.save(b)
}

func (e *Engine) Pause(_ context.Context, id string) error   { return e.setPaused(id, true) }
func (e *Engine) Unpause(_ context.Context, id string) error { return e.setPaused(id, false) }

func (e *Engine) setPaused(id string, pause bool) error {
	b, err := e.box(id)
	if err != nil {
		return err
	}
	n := b.now()
	if !n.alive(b.UID) {
		return fmt.Errorf("sandbox %s is not running", b.Name)
	}
	if n.frozen {
		// The snapshot stops the processes and lets them carry on again
		// when it is done, which would undo a pause made meanwhile.
		return fmt.Errorf("sandbox %s cannot be paused or resumed while its files are being saved", b.Name)
	}
	sig := syscall.SIGCONT
	if pause {
		sig = syscall.SIGSTOP
	}
	if _, err := signalUser(b.UID, sig); err != nil {
		return err
	}
	b.mu.Lock()
	b.Paused = pause
	b.mu.Unlock()
	return e.root.save(b)
}

func (e *Engine) Inspect(_ context.Context, id string) (engine.Container, error) {
	b, err := e.box(id)
	if err != nil {
		return engine.Container{}, err
	}
	return b.container(b.alive()), nil
}

func (e *Engine) List(_ context.Context, label string) ([]engine.Container, error) {
	key, val, _ := strings.Cut(label, "=")
	e.mu.Lock()
	boxes := e.list()
	e.mu.Unlock()
	var out []engine.Container
	for _, b := range boxes {
		if b.Labels[key] != val {
			continue
		}
		out = append(out, b.container(b.alive()))
	}
	return out, nil
}

// list is every box, by identifier. The caller holds e.mu.
func (e *Engine) list() []*Box {
	out := make([]*Box, 0, len(e.boxes))
	for _, b := range e.boxes {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// box finds a sandbox by its identifier or by its name, as a container
// engine does.
func (e *Engine) box(id string) (*Box, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if b, ok := e.boxes[id]; ok {
		return b, nil
	}
	for _, b := range e.list() {
		if id != "" && b.Name == id {
			return b, nil
		}
	}
	return nil, fmt.Errorf("no such sandbox %s: %w", id, engine.ErrNotFound)
}

// Commit saves a sandbox's folder as a snapshot: a copy of it, which a
// later sandbox is made from. The sandbox's processes are stopped while
// the copy is read, so the copy holds one moment of its work and not two
// halves of two.
func (e *Engine) Commit(_ context.Context, id, ref string) error {
	b, err := e.box(id)
	if err != nil {
		return err
	}
	// The copy is made beside the snapshot's place and moved there whole,
	// so that a daemon killed in the middle of it leaves no snapshot that
	// holds half the files; New deletes what such a daemon left.
	dest := e.root.imagePath(ref)
	part := dest + partialSuffix
	if err := os.RemoveAll(part); err != nil {
		return err
	}
	if err := os.MkdirAll(part, 0o700); err != nil {
		return err
	}
	// From here the sandbox takes no command: one would start a process
	// that the freeze below does not catch. A start takes the box's lock
	// around its check of frozen and the start itself (see spawn), so every
	// process started before this moment is in procs, and none after it.
	b.mu.Lock()
	b.frozen = true
	n := boxNow{pid: b.PID, started: b.Started, paused: b.Paused}
	launched := make([]*os.Process, 0, len(b.procs))
	for _, p := range b.procs {
		launched = append(launched, p)
	}
	b.mu.Unlock()
	thaw := func() {
		b.mu.Lock()
		b.frozen = false
		b.mu.Unlock()
	}
	frozen := false
	if n.alive(b.UID) && !n.paused {
		// The processes this daemon started first, by their own handle: a
		// launcher that has not yet given up root is not one of the user's
		// processes, and would run its program in the middle of the copy.
		for _, p := range launched {
			p.Signal(syscall.SIGSTOP)
		}
		if _, err := signalUser(b.UID, syscall.SIGSTOP); err != nil {
			for _, p := range launched {
				p.Signal(syscall.SIGCONT)
			}
			thaw()
			return fmt.Errorf("holding sandbox %s still to save its files: %w", b.Name, err)
		}
		frozen = true
	}
	err = copyTree(b.Dir, part, 0, 0)
	if frozen {
		// Whatever came of the copy, the sandbox carries on.
		if _, cerr := signalUser(b.UID, syscall.SIGCONT); cerr != nil {
			e.cfg.Log.Error("could not let a sandbox carry on after its files were saved", "sandbox", b.Name, "error", cerr)
		}
		for _, p := range launched {
			p.Signal(syscall.SIGCONT)
		}
	}
	thaw()
	if err == nil {
		if err = os.RemoveAll(dest); err == nil {
			err = os.Rename(part, dest)
		}
	}
	if err != nil {
		os.RemoveAll(part)
		return fmt.Errorf("saving the files of sandbox %s: %w", b.Name, err)
	}
	return nil
}

// RemoveImage deletes a snapshot's files. The one image a sandbox may name
// is the container the daemon runs in and is not this engine's to delete.
func (e *Engine) RemoveImage(_ context.Context, ref string) error {
	if ref == e.cfg.Image {
		return fmt.Errorf("%w: %q is the container the daemon runs in, which the process isolation mode does not delete", engine.ErrUnsupported, ref)
	}
	if err := os.RemoveAll(e.root.imagePath(ref)); err != nil {
		return fmt.Errorf("deleting the saved files %s: %w", ref, err)
	}
	return nil
}

// volumeMeta is what is kept beside a volume's folder.
type volumeMeta struct {
	Name      string            `json:"name"`
	Labels    map[string]string `json:"labels,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

func (e *Engine) metaPath(name string) string { return e.root.volumePath(name) + ".json" }

func (e *Engine) CreateVolume(_ context.Context, name string, labels map[string]string) (engine.Volume, error) {
	if strings.ContainsAny(name, "/\\") || name == "" || name == "." || name == ".." {
		return engine.Volume{}, fmt.Errorf("%q is not a name a volume can have", name)
	}
	if _, err := os.Stat(e.metaPath(name)); err == nil {
		return engine.Volume{}, engine.ErrExists
	}
	meta := volumeMeta{Name: name, Labels: labels, CreatedAt: e.cfg.Now().UTC()}
	// The mode is set after the folder is made and not with it: a mode given
	// to MkdirAll goes through this process's umask, which takes the write
	// of the group and of the others away again.
	if err := os.MkdirAll(e.root.volumePath(name), 0o700); err != nil {
		return engine.Volume{}, err
	}
	if err := sticky(e.root.volumePath(name)); err != nil {
		return engine.Volume{}, err
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return engine.Volume{}, err
	}
	if err := os.WriteFile(e.metaPath(name), data, 0o600); err != nil {
		return engine.Volume{}, err
	}
	return engine.Volume{Name: name, Labels: labels, CreatedAt: meta.CreatedAt}, nil
}

func (e *Engine) Volume(_ context.Context, name string) (engine.Volume, error) {
	data, err := os.ReadFile(e.metaPath(name))
	if os.IsNotExist(err) {
		return engine.Volume{}, engine.ErrNotFound
	}
	if err != nil {
		return engine.Volume{}, err
	}
	var meta volumeMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return engine.Volume{}, err
	}
	return engine.Volume{Name: meta.Name, Labels: meta.Labels, CreatedAt: meta.CreatedAt}, nil
}

func (e *Engine) Volumes(ctx context.Context, label string) ([]engine.Volume, error) {
	entries, err := os.ReadDir(filepath.Join(string(e.root), volsDir))
	if err != nil {
		return nil, err
	}
	key, val, _ := strings.Cut(label, "=")
	var out []engine.Volume
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		v, err := e.Volume(ctx, name)
		if err != nil {
			continue
		}
		if v.Labels[key] != val {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (e *Engine) RemoveVolume(ctx context.Context, name string) error {
	if _, err := e.Volume(ctx, name); err != nil {
		return err
	}
	e.mu.Lock()
	for _, b := range e.boxes {
		for _, m := range b.Mounts {
			if m.Volume == name {
				e.mu.Unlock()
				return fmt.Errorf("%w: sandbox %s has it mounted", engine.ErrInUse, b.Name)
			}
		}
	}
	e.mu.Unlock()
	if err := os.RemoveAll(e.root.volumePath(name)); err != nil {
		return err
	}
	return os.Remove(e.metaPath(name))
}

// Package process is a container engine whose sandboxes are not containers.
//
// A sandbox of this engine is a folder and a Linux user of its own, and its
// programs are plain processes of the container the daemon runs in. It is
// for a machine where the daemon cannot make namespaces: a container rented
// from a cloud, an unprivileged pod, a runner of a build service. Docker
// and gVisor need namespaces, so boxfork cannot make a container there; it
// can still make a user, a folder and a process.
//
// What keeps two sandboxes apart is a Linux user for each, Landlock, a
// seccomp filter, no new privileges, and limits. Every one of those is
// applied by the launcher of the sandbox helper (guest confine), which this
// engine starts in place of the program that was asked for. The engine
// starts no process in a sandbox any other way, so nothing of a sandbox
// runs unconfined.
//
// It is not a wall against code that attacks the kernel: the kernel of the
// machine is open to each sandbox. See docs/security.md.
package process

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"boxfork/internal/engine"
)

// Mode is the engine of the process isolation mode: a container engine
// that also says what the kernel of the machine enforces. The daemon
// reports that, and no other engine has it to report.
type Mode interface {
	engine.Engine
	Facts() Facts
}

// Facts are what the kernel of this machine enforces. The daemon reports
// them as they are: what a sandbox is held to here is the kernel's answer
// and not this engine's intention.
type Facts struct {
	// LandlockABI is the Landlock ABI of this kernel; see guest.LandlockABI.
	LandlockABI int `json:"landlock_abi"`
	// Ports is whether the kernel holds a sandbox to its own range of TCP
	// ports, as it answered when it was asked to. It needs Landlock ABI 4,
	// and a kernel that reports that ABI may still not hold a process to
	// it: this is what was measured, not what the ABI says.
	Ports bool `json:"ports"`
	// PortsWhy says what stood in the way of the measurement, where
	// something did.
	PortsWhy string `json:"ports_why,omitempty"`
	// PortsFrom and PortsTo are the window the sandboxes' ranges of ports
	// come from: below the ports the kernel picks for itself, so that no
	// port the kernel picks is in a sandbox's range.
	PortsFrom int `json:"ports_from"`
	PortsTo   int `json:"ports_to"`
	// Kernel is the kernel's release.
	Kernel string `json:"kernel"`
}

// Box is one sandbox of this engine, as it is kept on disk. It is what the
// daemon needs to find the sandbox again after a restart: the folder, the
// user, and the first process.
type Box struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Image  string            `json:"image"`
	Labels map[string]string `json:"labels,omitempty"`
	// Dir is the sandbox's folder: the working directory and the home of
	// everything that runs in it.
	Dir string `json:"dir"`
	// UID and GID are the sandbox's own user and group. No two sandboxes
	// share them, and neither is given to a later sandbox while a process
	// of this one may still run.
	UID int `json:"uid"`
	GID int `json:"gid"`
	// User is the name the user carries in the machine's own list of users.
	User string `json:"user"`
	// PortLo and PortHi are the range of TCP ports this sandbox may listen
	// on, both ends included. The sandbox is told them in its environment,
	// and a port bridge reaches no port outside them.
	PortLo int `json:"port_lo"`
	PortHi int `json:"port_hi"`
	// Network is whether the sandbox may reach anything but its own ports.
	Network bool              `json:"network"`
	Env     map[string]string `json:"env,omitempty"`
	Mounts  []engine.Mount    `json:"mounts,omitempty"`
	// MaxProcs is the most processes the sandbox's user may have at once,
	// and MaxFiles the most open files one of its processes may have.
	MaxProcs int `json:"max_procs,omitempty"`
	MaxFiles int `json:"max_files,omitempty"`
	// GPUs are the UUIDs of the GPUs the sandbox was given. Landlock lets
	// it open their device files and the file of no other GPU; see
	// gpuFiles.
	GPUs []string `json:"gpus,omitempty"`
	// mu guards the fields below, which change while the daemon runs: PID,
	// Started, Paused, ExitCode, frozen and procs. Everything above them is
	// set when the box is made and never changes.
	mu sync.Mutex
	// PID is the sandbox's first process and Started the moment the kernel
	// says it started, counted in the kernel's own ticks. The two together
	// name that one process: after a restart of the daemon a number on its
	// own could be a process another program started meanwhile.
	PID     int    `json:"pid,omitempty"`
	Started uint64 `json:"started,omitempty"`
	// Paused is whether the sandbox's processes were stopped.
	Paused bool `json:"paused,omitempty"`
	// ExitCode is what the first process ended with, once it has.
	ExitCode int `json:"exit_code,omitempty"`
	// frozen is set while the sandbox's files are being saved. Its
	// processes are stopped for that moment, and it takes no command
	// meanwhile: one would start a process the freeze did not catch, and
	// what it wrote would be half in the copy and half not. A container
	// engine refuses a command in a frozen container for the same reason.
	// It does not outlive the daemon: a daemon that was killed in the
	// middle of saving the files saved nothing.
	frozen bool
	// procs are the processes this daemon started in the sandbox and has
	// not yet seen end, by pid. A process is in it from the moment it is
	// started, while the launcher is still root and the kernel does not yet
	// say it is the sandbox's, so that a snapshot can hold it still too.
	procs map[int]*os.Process
}

// boxNow is what changes of a box, read at one moment.
type boxNow struct {
	pid      int
	started  uint64
	paused   bool
	frozen   bool
	exitCode int
}

// now reads what changes of a box, under its lock.
func (b *Box) now() boxNow {
	b.mu.Lock()
	defer b.mu.Unlock()
	return boxNow{pid: b.PID, started: b.Started, paused: b.Paused, frozen: b.frozen, exitCode: b.ExitCode}
}

// container is the box as the rest of the daemon sees it.
func (b *Box) container(running bool) engine.Container {
	n := b.now()
	return engine.Container{
		ID: b.ID, Name: b.Name, Labels: b.Labels,
		Running: running, Paused: running && n.paused,
		ExitCode: n.exitCode, Runtime: Runtime, WorkDir: b.Dir,
	}
}

// SnapshotPrefix begins the name of every snapshot the daemon takes (see
// snapshotRef in internal/sandbox). A name of that kind whose files are not
// here is a snapshot that is gone, and not an image this mode cannot take.
const SnapshotPrefix = "boxfork-snapshot:"

// Runtime is what this engine reports as the runtime of its sandboxes. It
// is not an OCI runtime: there is no container to run.
const Runtime = "process"

// Product is what this engine calls itself in the daemon's own reports.
const Product = "process"

// newID returns an identifier for a box. It is the engine's own name for
// the sandbox and holds nothing a caller chose.
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("process: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// The layout of the engine's own folder. Everything it keeps is under one
// root, so a machine it is switched off on has one directory to delete.
const (
	boxesDir  = "boxes"
	fsDir     = "sandboxes"
	imagesDir = "images"
	volsDir   = "volumes"
)

// root is the engine's folder and the paths under it.
type root string

func (r root) boxPath(id string) string { return filepath.Join(string(r), boxesDir, id+".json") }
func (r root) fsPath(id string) string  { return filepath.Join(string(r), fsDir, id) }
func (r root) imagePath(ref string) string {
	return filepath.Join(string(r), imagesDir, safeName(ref))
}
func (r root) volumePath(name string) string { return filepath.Join(string(r), volsDir, name) }

// safeName turns an image reference into one path element. A reference
// holds a colon and may hold a slash, and neither belongs in a file name.
func safeName(ref string) string {
	var b strings.Builder
	for _, c := range ref {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
			b.WriteRune(c)
		default:
			fmt.Fprintf(&b, "_%02x", c)
		}
	}
	return b.String()
}

// partialSuffix ends the name of a snapshot's copy while it is being made.
// safeName never writes a comma, so no snapshot's own name ends so.
const partialSuffix = ",partial"

// sweepPartial deletes the copies of snapshots that a daemon killed while it
// was making them left behind. It runs at the start of the daemon, where no
// snapshot is being made.
func (r root) sweepPartial(log *slog.Logger) error {
	entries, err := os.ReadDir(filepath.Join(string(r), imagesDir))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), partialSuffix) {
			continue
		}
		path := filepath.Join(string(r), imagesDir, e.Name())
		log.Warn("deleting a half-made snapshot; a daemon was killed while it was saving a sandbox's files", "folder", path)
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("deleting a half-made snapshot: %w", err)
		}
	}
	return nil
}

// dirModes is how open each of the engine's own directories is.
//
// A sandbox must be able to walk to its own folder, so the directories
// above it let anyone through them (0711: a known name can be walked
// through, and nothing can be listed or written). The directories a
// sandbox has no business in are root's alone (0700): the records hold
// what each sandbox was given, the environment of its creator among it,
// and a snapshot holds the files of the sandbox it was taken from.
var dirModes = map[string]os.FileMode{
	boxesDir:  0o700,
	imagesDir: 0o700,
	fsDir:     0o711,
	volsDir:   0o711,
}

// volumeMode is how open the folder of a volume is: every sandbox that
// mounts it may write there, and the sticky bit keeps each one from a
// delete of the files of the others. Which sandbox may write at all is
// Landlock's answer; the mode is what holds two sandboxes that both may.
//
// The sticky bit is os.ModeSticky and not a raw 0o1000. Go takes the
// permission bits of a mode through FileMode.Perm(), which is mode & 0o777,
// and reads the set-user-id, set-group-id and sticky bits only off its own
// flags. A raw 0o1000 is dropped without a word, and the folder then ends
// up 0777 with no sticky bit at all.
const volumeMode = os.FileMode(0o777) | os.ModeSticky

// sticky makes a volume's folder open to every sandbox and then asks the
// kernel whether the sticky bit really took. It is read back and not taken
// on trust, because a mode that silently lost that bit is a volume where
// one sandbox deletes and replaces the files of another.
func sticky(dir string) error {
	if err := os.Chmod(dir, volumeMode); err != nil {
		return err
	}
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSticky == 0 || st.Mode().Perm() != volumeMode.Perm() {
		return fmt.Errorf("the folder %s is mode %v and not %v, so one sandbox could delete or replace what another wrote in it", dir, st.Mode(), volumeMode)
	}
	return nil
}

// dirs makes the engine's own directories and opens the way to them.
func (r root) dirs() error {
	if err := os.MkdirAll(string(r), 0o711); err != nil {
		return err
	}
	if err := os.Chmod(string(r), 0o711); err != nil {
		return err
	}
	for d, mode := range dirModes {
		p := filepath.Join(string(r), d)
		if err := os.MkdirAll(p, mode); err != nil {
			return err
		}
		if err := os.Chmod(p, mode); err != nil {
			return err
		}
	}
	return nil
}

// openWay lets anyone walk through the directories above the engine's own,
// so that a sandbox can reach its folder. Walking through a directory is
// not reading it: what is in these directories stays root's, and the
// daemon's own files in them stay unreadable. It reports the directories
// it changed, for the daemon to say so.
func (r root) openWay() ([]string, error) {
	var changed []string
	dir := string(r)
	for {
		dir = filepath.Dir(dir)
		if dir == "/" || dir == "." {
			return changed, nil
		}
		st, err := os.Stat(dir)
		if err != nil {
			return changed, fmt.Errorf("looking at %s, which a sandbox must be able to walk through: %w", dir, err)
		}
		if st.Mode().Perm()&0o011 == 0o011 {
			continue
		}
		if err := os.Chmod(dir, st.Mode().Perm()|0o011); err != nil {
			return changed, fmt.Errorf("letting a sandbox walk through %s to its own folder: %w", dir, err)
		}
		changed = append(changed, dir)
	}
}

// save writes a box's record where a later daemon will find it. It is
// written to a new file and moved into place, so a daemon that is killed
// in the middle of it leaves either the record it had or the new one.
func (r root) save(b *Box) error {
	b.mu.Lock()
	data, err := json.Marshal(b)
	b.mu.Unlock()
	if err != nil {
		return err
	}
	path := r.boxPath(b.ID)
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// load reads every box's record, oldest identifier first. A file that
// cannot be read is reported: a record that is there and unreadable must
// not be taken for a sandbox that was never made, because its user may
// still have processes running.
func (r root) load() ([]*Box, error) {
	entries, err := os.ReadDir(filepath.Join(string(r), boxesDir))
	if err != nil {
		return nil, err
	}
	var out []*Box
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(string(r), boxesDir, name))
		if err != nil {
			return nil, fmt.Errorf("reading the record of sandbox %s: %w", strings.TrimSuffix(name, ".json"), err)
		}
		var b Box
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, fmt.Errorf("reading the record of sandbox %s: %w", strings.TrimSuffix(name, ".json"), err)
		}
		if b.ID == "" {
			return nil, fmt.Errorf("the record in %s names no sandbox", name)
		}
		out = append(out, &b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// forget deletes a box's record. A record that is not there is not an
// error: the removal of a sandbox is asked for again when it did not
// finish.
func (r root) forget(id string) error {
	err := os.Remove(r.boxPath(id))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

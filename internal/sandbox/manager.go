// Package sandbox owns the sandboxes: their lifecycle, their timeouts, the
// GPUs they hold, and the commands and file operations that run in them.
package sandbox

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/gpu"
	"boxfork/internal/guest"
)

const (
	// LabelManaged marks every container boxfork created.
	LabelManaged = "boxfork.managed"
	// LabelID carries the sandbox id on its container.
	LabelID = "boxfork.id"
	// LabelGPUs carries the UUIDs of the GPUs a sandbox's container was
	// given, so they are known even when the record of the sandbox is lost.
	LabelGPUs = "boxfork.gpus"
	// NetworkName is the bridge sandboxes share without reaching each other.
	NetworkName = "boxfork"

	// gpuEnv is the variable the NVIDIA runtime reads to decide which GPUs a
	// container sees. On a host where that runtime is the default, a
	// container that sets it to "all" gets every GPU, so boxfork always
	// sets it itself and callers may not.
	gpuEnv = "NVIDIA_VISIBLE_DEVICES"
)

// imageRef is what an image reference may consist of. It ends up in a URL of
// the engine's API.
var imageRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]*$`)

// State is what a sandbox is doing.
type State string

const (
	StateRunning State = "running"
	StatePaused  State = "paused"
	// StateSuspended is a sandbox that sat idle for as long as it allows. Its
	// files are kept; its container and its GPUs were given up. It comes
	// back, without the processes it had, the next time it is used.
	StateSuspended State = "suspended"
)

// Isolation says what stands between a sandbox and the host kernel.
const (
	IsolationGVisor    = "gvisor"
	IsolationContainer = "container" // shared kernel: trusted code only
	// IsolationProcess is the mode for a machine where the daemon cannot
	// make a container at all: a sandbox is a folder and a Linux user of
	// its own, and its programs are processes of the container the daemon
	// runs in. It is never chosen by "auto" and is for your own code; see
	// internal/engine/process and docs/security.md.
	IsolationProcess = "process"
)

// ProcessImage is the image a sandbox of the process isolation mode has: a
// name that says there is none. A sandbox of that mode runs the programs
// of the container the daemon runs in, so there is nothing to start from,
// and a create request naming another image is refused.
const ProcessImage = "process:local"

// What a new sandbox with GPUs is asked, from inside, before it is handed
// over. Whatever the mode, a sandbox that can look and sees other GPUs than
// it was given, or whose driver fails, is removed.
const (
	// GPUCheckAuto accepts a sandbox that has no way to look (its image
	// leaves out nvidia-smi), unverified.
	GPUCheckAuto = "auto"
	// GPUCheckRequire removes a sandbox that has no way to look.
	GPUCheckRequire = "require"
	// GPUCheckOff asks nothing.
	GPUCheckOff = "off"
)

// Sandbox is the public description of one sandbox.
type Sandbox struct {
	ID        string            `json:"id"`
	Image     string            `json:"image"`
	State     State             `json:"state"`
	Isolation string            `json:"isolation"`
	CPUs      float64           `json:"cpus"`
	MemoryMB  int               `json:"memory_mb"`
	GPUs      []gpu.Device      `json:"gpus,omitempty"`
	Network   bool              `json:"network"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	// GPUVerified is true when the sandbox itself was asked which GPUs it
	// sees and it named exactly the ones above.
	GPUVerified bool `json:"gpu_verified,omitempty"`
	// SuspendAfterSeconds is how long the sandbox may sit idle, with no
	// command or file operation and no process left running in it, before it
	// is suspended. Zero: it never is.
	SuspendAfterSeconds int `json:"suspend_after_seconds,omitempty"`
	// UnsavedPaths are the directories the sandbox's image keeps in volumes
	// of their own. What is written there is not in a snapshot or a copy of
	// the sandbox, and a sandbox that has any is never suspended.
	UnsavedPaths []string `json:"unsaved_paths,omitempty"`
	// Volumes are the volumes the sandbox has mounted, its own and the
	// host's defaults.
	Volumes []Mount `json:"volumes,omitempty"`
	// Snapshot is the snapshot the sandbox was created from, if any.
	Snapshot string `json:"snapshot,omitempty"`
	// WorkDir is the directory a command starts in when it names none: the
	// working directory of the sandbox's image. In the process isolation
	// mode it is the sandbox's own folder, which is also the one place
	// besides its writable volumes where it may write, and it changes when
	// the sandbox is reset or comes back from being suspended.
	WorkDir string `json:"workdir,omitempty"`
	// ExpiresAt is when the sandbox is killed. It is absent for a sandbox with
	// no timeout, and while a sandbox is paused: the clock stops with it.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// record is a sandbox plus what only the daemon needs to know.
type record struct {
	Sandbox
	// dying is set while the container is being removed. Nothing may be
	// started in the sandbox or changed about it from then on.
	dying bool
	// opMu is held while the engine pauses, resumes or snapshots the
	// container. A snapshot freezes the container for a moment; without
	// this, that freeze could be taken for a pause, or undo one.
	opMu        sync.Mutex
	ContainerID string `json:"container_id"`
	// Fork is set on a copy while the fork that makes it has not finished.
	// Such a copy is nobody's yet: it is not listed, and it is removed if
	// the fork fails or the daemon stops before the fork is done.
	Fork string `json:"fork,omitempty"`
	// Pool is set on a sandbox that waits in a pool to be handed out. Like
	// an unfinished copy it is nobody's yet and is not listed.
	Pool string `json:"pool,omitempty"`
	// Adopted is set on a sandbox the daemon did not make but took in; see
	// Adopt. Adopt alone decides when the daemon lets go of it.
	Adopted bool `json:"adopted,omitempty"`
	// draining is set on a waiting sandbox its pool no longer keeps, from
	// the moment that is decided until it is removed: it is not handed out
	// in between.
	draining bool
	// claimed is set on a waiting sandbox while a request that is to be
	// given it asks the engine whether it still runs. Nothing else hands it
	// out or removes it meanwhile.
	claimed bool
	// Setup is the daemon's mark (setupOf) a sandbox was started under when
	// it was started for a pool.
	Setup string `json:"setup,omitempty"`
	// RemainingNS is the time a paused sandbox had left.
	RemainingNS int64 `json:"remaining_ns,omitempty"`
	// Disk is the temporary snapshot that holds a suspended sandbox's files,
	// and that its container is built on once it has come back.
	Disk string `json:"disk,omitempty"`
	// Want is the GPUs the sandbox was created with, to give it the same
	// again when it comes back from being suspended.
	Want *gpu.Request `json:"gpu_request,omitempty"`
	// Layers is how many layers the sandbox's container is built on. Each
	// suspension adds one, and an engine refuses to stack them without end.
	Layers int `json:"layers,omitempty"`
	// suspendAsked is set while a sandbox is created whose creator named an
	// idle time, as opposed to getting the host's.
	suspendAsked bool
	// tooDeep is set once it has been said that the sandbox can no longer be
	// suspended, so that it is said once.
	tooDeep bool
	// leases are the commands and file operations under way in the sandbox,
	// and lastUsed is when one last started or ended. Neither outlives the
	// daemon: after a restart every sandbox counts as just used.
	leases   map[*lease]struct{}
	lastUsed time.Time
	// resetDone is set while the sandbox is being reset, and closed when
	// that is over. A command that arrives meanwhile waits for it.
	resetDone chan struct{}
	// hangUps are the marks of terminal sessions whose processes are still
	// to be ended in this sandbox. No command runs in a paused sandbox, so
	// a hangup for a session that lost its client waits here until the
	// sandbox resumes. Each mark names one session of this daemon, and the
	// list does not outlive the daemon.
	hangUps []string
	// conn is the connection commands are sent down while they follow one
	// another; see kept.go. connGate is held while it is opened. noConnIn is
	// the container whose helper cannot keep one, and openFailed when the
	// last attempt to open one failed.
	conn       *cmdConn
	connGate   chan struct{}
	noConnIn   string
	openFailed time.Time
	// frozen counts what has the engine freeze the sandbox's container
	// while its state stays running: a snapshot, and a pause until it is
	// marked. thawedAt is when the container last came out of a freeze.
	// Both are in the daemon's own time, not the clock of Config.
	frozen   int
	thawedAt time.Time
}

// heldLocked reports whether the sandbox's processes are frozen, or came out
// of a freeze less than d ago. A helper that does not answer then is not one
// that something in the sandbox stopped. The caller holds m.mu.
func (r *record) heldLocked(d time.Duration) bool {
	return r.frozen > 0 || r.State == StatePaused || time.Since(r.thawedAt) < d
}

// thawLocked notes that a freeze of the sandbox's container is over. The
// caller holds m.mu.
func (r *record) thawLocked() {
	r.frozen--
	r.thawedAt = time.Now()
}

// wantsGPUs is how many GPUs the sandbox has, or will ask for when it comes
// back from being suspended.
func (r *record) wantsGPUs() int {
	if r.State == StateSuspended && r.Want != nil {
		return r.Want.Count
	}
	return len(r.GPUs)
}

// hidden reports whether the sandbox must look as if it did not exist.
func (r *record) hidden() bool { return r.dying || r.unowned() }

// unowned reports whether the sandbox has not been given to anyone yet: a
// copy in a fork that has not finished, or one waiting in a pool.
func (r *record) unowned() bool { return r.Fork != "" || r.Pool != "" }

// ErrNotFound means no sandbox has that id.
var ErrNotFound = errors.New("sandbox not found")

// ErrPaused means the sandbox must be resumed first.
var ErrPaused = errors.New("sandbox is paused")

// ErrGPUCheck means a container's GPU check failed because it does not see the
// GPUs it was given, or its GPU driver fails. The engine or the driver is at
// fault, not the request and not the daemon. The caller keeps its earlier
// sandbox when this happens during a reset or a wake.
var ErrGPUCheck = errors.New("GPU check failed")

// ErrStopping means the daemon is stopping. It ends the terminal sessions
// it has, so it takes no new one: the client of one would get a connection
// that the daemon ends in the same moment.
var ErrStopping = errors.New("the daemon is stopping, so it opens no terminal session; the sandboxes keep running and a session can be opened again once the daemon runs")

// InvalidError is a request the caller got wrong.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &InvalidError{fmt.Sprintf(format, a...)} }

// LimitError means the host is at a configured limit.
type LimitError struct{ Msg string }

func (e *LimitError) Error() string { return e.Msg }

// Config is how a Manager is set up.
type Config struct {
	Engine engine.Engine
	// GPUs hands out the host's GPUs; nil means the host has none.
	GPUs *gpu.Allocator
	// Helper returns the in-sandbox helper for an image architecture.
	Helper func(arch string) ([]byte, error)
	// StatePath is the file sandboxes are remembered in across restarts.
	StatePath string

	// Runtime is the OCI runtime sandboxes run under: "runsc" for gVisor, or
	// empty for the engine's default.
	Runtime string
	// Isolation is reported on every sandbox; see Detect.
	Isolation string
	// GPUDriver is "nvidia" or "cdi".
	GPUDriver string
	// GPUCheck says what happens after a sandbox with GPUs has started and
	// before anyone is told it exists; see the GPUCheck constants.
	GPUCheck string
	// GPUIdleSuspend is how long a sandbox with GPUs may sit idle before it
	// is suspended, unless the sandbox was created with its own setting.
	// Zero: never.
	GPUIdleSuspend time.Duration

	DefaultImage   string
	DefaultTimeout time.Duration
	// MaxTimeout caps a sandbox's timeout; zero means no cap, which also
	// allows sandboxes that never expire.
	MaxTimeout      time.Duration
	DefaultCPUs     float64
	DefaultMemoryMB int
	// NoLimits says why the engine holds no sandbox to a number of CPUs or
	// to an amount of memory, where it holds none: then a request that asks
	// for either is refused with this reason, and a sandbox reports neither,
	// so that no number it shows is one that nothing holds. Empty where the
	// engine enforces both.
	NoLimits  string
	PidsLimit int64
	// MaxSandboxes caps how many exist at once; zero means no cap.
	MaxSandboxes int
	// MaxSnapshots caps how many kept snapshots exist at once; zero means no
	// cap. The temporary snapshots forks make are not counted.
	MaxSnapshots int
	// MaxPooled caps how many sandboxes all pools together keep ready; zero
	// takes DefaultMaxPooled, and a negative number means the host keeps
	// none. The sandboxes waiting in pools are the host's own and are not
	// counted against MaxSandboxes, so this is what bounds them.
	MaxPooled int
	// Version names the daemon's build. Sandboxes kept ready by another
	// build are replaced.
	Version string
	// ConnectionIdle is how long a sandbox's connection for commands is
	// kept after the last command that used it; zero takes
	// DefaultConnectionIdle, and a negative time means none is kept and
	// every command gets a connection of its own.
	ConnectionIdle time.Duration
	// NetworkReady, when set, is called each time a sandbox is about to be
	// put on the sandbox network, after the network is known to exist and
	// before the sandbox's container does. An error refuses the sandbox.
	NetworkReady func(context.Context) error
	// MaxVolumes caps how many volumes exist at once; zero means no cap.
	MaxVolumes int
	// DefaultVolumes are mounted into every new sandbox. They are made at
	// startup where they do not exist.
	DefaultVolumes []Mount
	// DNS are the name servers every sandbox with a network is given. Left
	// empty, a sandbox keeps the ones the engine gave it, except under
	// gVisor, where the engine's own resolver cannot be reached and the
	// servers it forwards to are used in its place.
	DNS []string
	// HostDNS are the name servers of the machine itself, which the daemon
	// reads from the machine's resolver files at its start. A sandbox is
	// given them when DNS names none and the engine forwards to none the
	// sandbox can reach: on a machine with systemd-resolved the engine
	// forwards to the stub at 127.0.0.53, which for a sandbox is the
	// sandbox itself. Such a sandbox asked these same servers through the
	// engine's own resolver before, so it reaches no further than it did.
	HostDNS []string

	Log *slog.Logger
	// Now is the clock; tests replace it.
	Now func() time.Time
}

func (c *Config) defaults() {
	if c.DefaultImage == "" {
		c.DefaultImage = "ubuntu:24.04"
	}
	if c.DefaultTimeout == 0 {
		c.DefaultTimeout = 5 * time.Minute
	}
	// A default over the limit would make every request that leaves the
	// timeout out fail.
	if c.MaxTimeout > 0 && c.DefaultTimeout > c.MaxTimeout {
		c.DefaultTimeout = c.MaxTimeout
	}
	if c.DefaultCPUs == 0 {
		c.DefaultCPUs = 2
	}
	if c.DefaultMemoryMB == 0 {
		c.DefaultMemoryMB = 1024
	}
	if c.PidsLimit == 0 {
		c.PidsLimit = 4096
	}
	if c.ConnectionIdle == 0 {
		c.ConnectionIdle = DefaultConnectionIdle
	}
	if c.MaxPooled == 0 {
		c.MaxPooled = DefaultMaxPooled
	}
	if c.GPUDriver == "" {
		c.GPUDriver = "nvidia"
	}
	if c.GPUCheck == "" {
		c.GPUCheck = GPUCheckAuto
	}
	if c.Isolation == "" {
		c.Isolation = IsolationContainer
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// Detection is the outcome of Detect.
type Detection struct {
	// Runtime is the engine runtime to create sandboxes with; empty means
	// the engine's default.
	Runtime   string
	Isolation string
	// Note says why gVisor is not in use although the engine lists it.
	Note string
}

// Detect picks the runtime for a requested isolation: "auto", "gvisor" or
// "container". Auto uses gVisor when it works and otherwise falls back to
// plain containers, which the caller should warn about.
//
// An engine listing a "runsc" runtime does not mean gVisor is installed: some
// engines list every runtime they know the name of. So gVisor is only reported
// after a container has really been started with it, from image.
func Detect(ctx context.Context, eng engine.Engine, want, image string, helper func(arch string) ([]byte, error)) (Detection, error) {
	plain := Detection{Isolation: IsolationContainer}
	switch want {
	case "", "auto", IsolationGVisor:
	case IsolationContainer:
		return plain, nil
	case IsolationProcess:
		// It makes no container at all, so there is no runtime to pick and
		// nothing to try. The daemon sets that mode up before it gets here.
		return Detection{}, fmt.Errorf("the %q isolation is not a container runtime; it is a mode of its own that the daemon sets up itself", IsolationProcess)
	default:
		return Detection{}, fmt.Errorf("unknown isolation %q: use auto, gvisor, container or process", want)
	}
	required := want == IsolationGVisor
	info, err := eng.Info(ctx)
	if err != nil {
		return Detection{}, err
	}
	if !info.HasRuntime("runsc") {
		if required {
			return Detection{}, fmt.Errorf("gVisor was required but the container engine has no \"runsc\" runtime (it offers: %s)", strings.Join(info.Runtimes, ", "))
		}
		return plain, nil
	}
	reason, err := tryRuntime(ctx, eng, "runsc", image, helper)
	if err != nil {
		return Detection{}, fmt.Errorf("could not check whether gVisor works: %w", err)
	}
	if reason != "" {
		if required {
			return Detection{}, fmt.Errorf("gVisor was required, and the container engine lists a \"runsc\" runtime, but it is not usable: %s", reason)
		}
		plain.Note = "the container engine lists a \"runsc\" runtime, but it is not usable: " + reason
		return plain, nil
	}
	return Detection{Runtime: "runsc", Isolation: IsolationGVisor}, nil
}

// tryRuntime starts and removes one container with the runtime. A reason means
// the runtime does not work; an error means the trial itself could not be run,
// so nothing is known.
func tryRuntime(ctx context.Context, eng engine.Engine, runtime, image string, helper func(arch string) ([]byte, error)) (reason string, err error) {
	img, err := eng.EnsureImage(ctx, image)
	if err != nil {
		return "", err
	}
	bin, err := helper(img.Arch)
	if err != nil {
		return "", err
	}
	// It carries the sandbox label, so a daemon that dies half-way through
	// has it cleaned up as a leftover on the next start.
	id, err := eng.Create(ctx, engine.CreateSpec{
		Name:       "boxfork-probe-" + newID(),
		Image:      image,
		Entrypoint: []string{guest.Path, "init"},
		Labels:     map[string]string{LabelManaged: "true", LabelID: "probe"},
		// No GPUs, whatever the image's own environment asks for.
		Env:       map[string]string{gpuEnv: "void"},
		CPUs:      1,
		MemoryMB:  256,
		PidsLimit: 64,
		Runtime:   runtime,
		Network:   "none",
	})
	if err != nil {
		return err.Error(), nil
	}
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if rmErr := eng.Remove(rmCtx, id); rmErr != nil && err == nil {
			reason, err = "", fmt.Errorf("removing the trial container: %w", rmErr)
		}
	}()
	if err := eng.CopyIn(ctx, id, []engine.File{{Path: guest.Path, Mode: 0o755, Data: bin}}); err != nil {
		return err.Error(), nil
	}
	if err := eng.Start(ctx, id); err != nil {
		return err.Error(), nil
	}
	c, err := eng.Inspect(ctx, id)
	if err != nil {
		return "", err
	}
	if !c.Running {
		return fmt.Sprintf("the container stopped at once (exit code %d)", c.ExitCode), nil
	}
	// A start that succeeded proves nothing by itself: an engine may accept
	// the runtime's name and run the container with another.
	if c.Runtime != runtime {
		return fmt.Sprintf("the engine ran it with the %q runtime instead", c.Runtime), nil
	}
	return "", nil
}

// Manager owns every sandbox on the host.
type Manager struct {
	cfg Config

	mu      sync.Mutex
	boxes   map[string]*record
	pending int // creates in flight, counted against MaxSandboxes
	// resetting are the sandboxes a reset runs for. The reset may have a
	// container on their GPUs, also once a kill has forgotten the sandbox.
	resetting map[string]bool
	// orphans are containers that should be gone but could not be removed,
	// by id or name, with the owner their GPUs are held under. The GPUs stay
	// held until the container is really gone.
	orphans map[string]string

	snaps        map[string]*snapRecord
	snapsPending int // snapshots being taken, counted against MaxSnapshots
	// trash holds snapshot ids whose files are to be deleted, with when they
	// were given up; committing marks those the engine is still working on.
	trash      map[string]time.Time
	committing map[string]bool
	// forks are the forks in progress, by their snapshot's id.
	forks map[string]bool
	// noSnapshots, when not empty, is why snapshots do not work on this host.
	noSnapshots string

	// volMu is held while a volume is created or deleted.
	volMu sync.Mutex
	// volPending counts, by volume, the sandboxes being made that will mount
	// it, and volDeleting marks volumes being deleted. Between them no
	// volume is deleted from under a sandbox that is starting.
	volPending  map[string]int
	volDeleting map[string]bool

	// shells are the terminal sessions that are open. A daemon that stops
	// ends each of them: see EndSessions.
	shells map[*Shell]struct{}
	// stopping is set once the daemon ends its sessions. It opens no new
	// one from then on, and a session it ends is cut short for its client.
	stopping bool

	// dnsWarned makes the warning about name servers that cannot be set for
	// any sandbox appear once, not once a sandbox.
	dnsWarned sync.Once
	// notGVisor are the sandboxes made outside the daemon that Adopt leaves
	// out for running without gVisor, so that it says so once for each.
	notGVisor map[string]bool
	// helloWait is how long a sandbox's helper has to answer when its
	// connection for commands is opened, stall how long it may leave
	// untaken what is sent down it, and openRetry how long after a failed
	// open the sandbox's commands each get a connection of their own.
	helloWait, stall, openRetry time.Duration
	// stopWait is how long a reset waits for the engine to say that the
	// processes of the old container have stopped, when the engine did not
	// remove that container.
	stopWait time.Duration
	// bridgeWait is how long the helper has to say whether a port is open.
	bridgeWait time.Duration

	// pools are the pools of sandboxes kept ready, and poolKick asks the
	// loop that fills them for a pass.
	pools    map[string]*poolRecord
	poolKick chan struct{}
	// setup is setupOf, worked out once.
	setup string
}

// RuntimeGVisor is the name container engines know gVisor's runtime by.
const RuntimeGVisor = "runsc"

// New loads the sandboxes that survived a restart and removes what no longer
// matches: records whose container is gone, and containers nobody remembers.
func New(ctx context.Context, cfg Config) (*Manager, error) {
	cfg.defaults()
	if cfg.Engine == nil || cfg.Helper == nil {
		return nil, errors.New("sandbox: an engine and a helper source are required")
	}
	m := &Manager{
		cfg: cfg, boxes: map[string]*record{}, orphans: map[string]string{}, resetting: map[string]bool{}, snaps: map[string]*snapRecord{},
		trash: map[string]time.Time{}, committing: map[string]bool{}, forks: map[string]bool{},
		volPending: map[string]int{}, volDeleting: map[string]bool{},
		pools: map[string]*poolRecord{}, poolKick: make(chan struct{}, 1),
		helloWait: keptHello, stall: keptStall, openRetry: keptRetry, stopWait: 10 * time.Second,
		bridgeWait: bridgeOpen,
	}
	m.setup = m.setupOf()
	if err := m.ensureDefaultVolumes(ctx); err != nil {
		return nil, err
	}

	state, err := loadState(cfg.StatePath)
	if err != nil {
		return nil, err
	}
	saved := state.Sandboxes
	for id, at := range state.Discarded {
		if at.IsZero() {
			// It was being saved when the daemon stopped. The engine may
			// still have finished, or finish yet.
			at = cfg.Now().UTC()
		}
		m.trash[id] = at
	}
	for _, snap := range state.Snapshots {
		if snap == nil || snap.ID == "" {
			continue
		}
		// A snapshot is only worth listing if its files are still here. An
		// engine that cannot say keeps the benefit of the doubt.
		if _, err := cfg.Engine.LocalImage(ctx, snapshotRef(snap.ID)); errors.Is(err, engine.ErrNotFound) {
			cfg.Log.Warn("dropping a snapshot whose files are gone", "id", snap.ID)
			continue
		}
		m.snaps[snap.ID] = snap
	}
	for _, pool := range state.Pools {
		if pool == nil || pool.ID == "" || pool.Size < 1 {
			continue
		}
		if _, ok := m.snaps[pool.Snapshot]; pool.Snapshot != "" && !ok {
			cfg.Log.Warn("dropping a pool whose snapshot is gone", "id", pool.ID, "snapshot", pool.Snapshot)
			continue
		}
		pool.Ready, pool.LastError = 0, ""
		m.pools[pool.ID] = pool
	}
	containers, err := cfg.Engine.List(ctx, LabelManaged+"=true")
	if err != nil {
		return nil, err
	}
	live := make(map[string]engine.Container, len(containers))
	for _, c := range containers {
		// Everything left in live is removed below. Only a container that
		// carries the label itself may be put there, whatever the engine
		// returned.
		if c.Labels[LabelManaged] != "true" {
			continue
		}
		// A snapshot's image carries the labels of the sandbox it was taken
		// from, so a container someone starts from it by hand has them too.
		// Only containers boxfork named are its own.
		if !strings.HasPrefix(c.Name, "boxfork-") {
			continue
		}
		live[c.ID] = c
	}
	now := cfg.Now()
	for _, rec := range saved {
		if rec == nil || rec.ID == "" {
			continue
		}
		rec.lastUsed = now
		if rec.Adopted {
			// Not the daemon's: the engine's list of the daemon's containers
			// never has it, and it is not removed for that. The next Adopt
			// takes it in again if it still runs.
			continue
		}
		if rec.ContainerID == "" {
			// Suspended: its files are in a snapshot, and it holds no GPUs.
			if rec.State != StateSuspended {
				continue
			}
			if _, ok := m.snaps[rec.Disk]; !ok {
				cfg.Log.Warn("dropping a suspended sandbox whose files are gone", "id", rec.ID)
				continue
			}
			rec.GPUs, rec.GPUVerified = nil, false
			m.boxes[rec.ID] = rec
			m.snaps[rec.Disk].refs++
			if snap, ok := m.snaps[rec.Snapshot]; ok {
				snap.refs++
			}
			continue
		}
		if rec.State == StateSuspended {
			// It was being suspended when the daemon stopped and still has
			// its container: it never stopped running.
			rec.State = StateRunning
		}
		c, ok := live[rec.ContainerID]
		if !ok || !c.Running {
			cfg.Log.Warn("dropping a sandbox whose container is gone", "id", rec.ID)
			continue
		}
		if len(rec.GPUs) > 0 && cfg.GPUs == nil {
			// Its container runs and its files are in it: dropping the
			// sandbox would delete both because nvidia-smi is not found or
			// lists nothing now. With no allocator, no other sandbox can be
			// given its GPUs either.
			cfg.Log.Warn("this host lists no GPUs now; a GPU sandbox that still runs is kept, without its GPUs to count on", "id", rec.ID)
		} else if len(rec.GPUs) > 0 {
			uuids := make([]string, len(rec.GPUs))
			for i, d := range rec.GPUs {
				uuids[i] = d.UUID
			}
			gone, err := cfg.GPUs.Restore(rec.ID, uuids)
			if err != nil {
				cfg.Log.Warn("dropping a GPU sandbox", "id", rec.ID, "reason", err)
				continue
			}
			if len(gone) > 0 {
				// Its container runs and its files are in it. Dropping the
				// sandbox would delete both because a device failed.
				cfg.Log.Warn("a sandbox's GPU is no longer listed by the driver; the sandbox is kept, without that GPU to count on", "id", rec.ID, "gpus", strings.Join(gone, ","))
			}
		}
		// The engine is the authority on whether it is paused.
		if c.Paused && rec.State != StatePaused {
			m.markPaused(rec)
		} else if !c.Paused && rec.State == StatePaused {
			m.markResumed(rec)
		}
		delete(live, rec.ContainerID)
		m.boxes[rec.ID] = rec
		if snap, ok := m.snaps[rec.Snapshot]; ok {
			snap.refs++
		}
		if snap, ok := m.snaps[rec.Disk]; ok {
			snap.refs++
		}
	}
	for id, c := range live {
		cfg.Log.Warn("removing a leftover sandbox container", "container", id)
		if err := cfg.Engine.Remove(ctx, id); err != nil {
			cfg.Log.Error("could not remove a leftover container; will retry", "container", id, "error", err)
			// It may still be running on its GPUs: keep them out of reach
			// until it is gone.
			owner := "leftover-" + id
			if uuids := c.Labels[LabelGPUs]; uuids != "" && cfg.GPUs != nil {
				gpus := strings.Split(uuids, ",")
				if rec, ok := m.boxes[c.Labels[LabelID]]; ok && runsOn(rec, gpus) {
					// A reset replaced it, and the sandbox runs on the same
					// GPUs: they are held under the sandbox until both its
					// containers are gone, a kill included.
					owner = rec.ID
				} else if _, err := cfg.GPUs.Restore(owner, gpus); err != nil {
					cfg.Log.Error("could not hold a leftover container's GPUs", "container", id, "error", err)
				}
			}
			m.orphans[id] = owner
		}
	}
	if err := m.save(); err != nil {
		return nil, err
	}
	// Temporary snapshots whose last sandbox went while the daemon was down.
	m.sweepSnapshots(ctx)
	return m, nil
}

// runsOn reports whether a sandbox holds each of the GPUs.
func runsOn(rec *record, uuids []string) bool {
	for _, uuid := range uuids {
		if !slices.ContainsFunc(rec.GPUs, func(d gpu.Device) bool { return d.UUID == uuid }) {
			return false
		}
	}
	return true
}

// CheckNetwork sets up the sandbox network and reports whether the engine
// really blocks traffic between the sandboxes on it. Sandboxes created with
// the network off are separate either way.
func (m *Manager) CheckNetwork(ctx context.Context) (isolated bool, err error) {
	isolated, err = m.cfg.Engine.EnsureNetwork(ctx, NetworkName)
	if err != nil {
		return false, fmt.Errorf("setting up the sandbox network: %w", err)
	}
	return isolated, nil
}

// Isolation reports what sandboxes on this host are isolated by.
func (m *Manager) Isolation() string { return m.cfg.Isolation }

func newID() string { return randID("sbx_") }

func randID(prefix string) string {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return prefix + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
}

// CreateRequest describes a sandbox to create. Zero values take the defaults.
type CreateRequest struct {
	// Image is the image to start from; empty takes the default.
	Image string
	// Snapshot is a snapshot to start from instead of an image.
	Snapshot string
	CPUs     float64
	MemoryMB int
	GPU      *gpu.Request
	// Timeout is how long the sandbox lives. Nil takes the default; zero
	// means it never expires.
	Timeout  *time.Duration
	Env      map[string]string
	Metadata map[string]string
	// Network is whether the sandbox can reach the internet; nil means yes.
	Network *bool
	// SuspendAfter is how long the sandbox may sit idle before it is
	// suspended; zero means never, and nil the host's default, which is
	// never for a sandbox without GPUs.
	SuspendAfter *time.Duration
	// Volumes are volumes to mount, on top of the host's defaults.
	Volumes []Mount
	// volumesFinal leaves the host's defaults out: Volumes is all of them.
	volumesFinal bool
	// fork is the id of the fork this sandbox is a copy in, while it runs.
	fork string
	// pool is the id of the pool this sandbox is started for, to wait in.
	pool string
}

// MinSuspendAfter is the shortest idle time a sandbox can be suspended
// after. Suspending saves the sandbox's files, which is not free.
const MinSuspendAfter = 10 * time.Second

func (m *Manager) timeout(d *time.Duration) (time.Duration, error) {
	t := m.cfg.DefaultTimeout
	if d != nil {
		t = *d
	}
	if t < 0 {
		return 0, invalid("timeout cannot be negative")
	}
	if max := m.cfg.MaxTimeout; max > 0 {
		if t == 0 {
			return 0, invalid("this host does not allow sandboxes without a timeout; the most is %s", max)
		}
		if t > max {
			return 0, invalid("timeout %s is over this host's limit of %s", t, max)
		}
	}
	return t, nil
}

// Create starts a sandbox. If any step fails, nothing is left behind.
// limitsHeld refuses a number of CPUs or an amount of memory the engine
// would not hold a sandbox to. A sandbox that asked for a limit and got
// none would be told a number that nothing keeps.
func (m *Manager) limitsHeld(cpus float64, memoryMB int) error {
	if m.cfg.NoLimits == "" || (cpus == 0 && memoryMB == 0) {
		return nil
	}
	return invalid("cpus and memory_mb cannot be given to this daemon: %s. Leave both out; the sandbox reports 0 for each, which means no limit", m.cfg.NoLimits)
}

func (m *Manager) Create(ctx context.Context, req CreateRequest) (Sandbox, error) {
	var timeout time.Duration
	// A sandbox that waits in a pool has no timeout, whatever the host's
	// limit: its time starts when it is handed out.
	if req.pool == "" {
		var err error
		if timeout, err = m.timeout(req.Timeout); err != nil {
			return Sandbox{}, err
		}
	}
	if req.CPUs < 0 || req.MemoryMB < 0 {
		return Sandbox{}, invalid("cpus and memory_mb cannot be negative")
	}
	if err := m.limitsHeld(req.CPUs, req.MemoryMB); err != nil {
		return Sandbox{}, err
	}
	if err := checkEnv(req.Env); err != nil {
		return Sandbox{}, err
	}
	if req.Image != "" && (!imageRef.MatchString(req.Image) || strings.Contains(req.Image, "..")) {
		return Sandbox{}, invalid("%q is not an image reference", req.Image)
	}
	if isSnapshotImage(req.Image) {
		// Started that way it would not count as a user of the snapshot,
		// and the snapshot could be deleted from under it.
		return Sandbox{}, invalid("%q holds a snapshot's files; start from it with the snapshot option", req.Image)
	}
	if req.Image != "" && req.Snapshot != "" {
		return Sandbox{}, invalid("give an image or a snapshot to start from, not both")
	}
	if req.GPU != nil && req.GPU.Count <= 0 {
		req.GPU = nil
	}
	if req.GPU != nil && m.cfg.GPUs == nil {
		return Sandbox{}, &gpu.ErrUnavailable{Reason: "this host has no GPUs"}
	}
	// Its own mounts and the host's defaults are checked as the one set
	// they become.
	if len(req.Volumes) > MaxMounts {
		return Sandbox{}, invalid("a sandbox mounts at most %d volumes", MaxMounts)
	}
	all := req.Volumes
	if !req.volumesFinal {
		all = m.withDefaults(req.Volumes)
	}
	mounts, err := checkMounts(all)
	if err != nil {
		var inv *InvalidError
		if len(all) > MaxMounts && errors.As(err, &inv) {
			return Sandbox{}, invalid("a sandbox mounts at most %d volumes, and this host mounts %d of its own in every sandbox, which leaves room for %d", MaxMounts, len(all)-len(req.Volumes), MaxMounts-(len(all)-len(req.Volumes)))
		}
		return Sandbox{}, err
	}
	// Suspending rests on saving files; where that does not work, the host's
	// default is not applied, and a sandbox that asks for it is told.
	m.mu.Lock()
	cannotSave := m.noSnapshots
	m.mu.Unlock()
	idle := time.Duration(0)
	if req.GPU != nil && cannotSave == "" {
		idle = m.cfg.GPUIdleSuspend
	}
	if req.SuspendAfter != nil {
		idle = *req.SuspendAfter
		if idle < 0 || (idle > 0 && idle < MinSuspendAfter) {
			return Sandbox{}, invalid("suspend_after_seconds must be 0 (never) or at least %d", int(MinSuspendAfter/time.Second))
		}
		if idle > 0 && cannotSave != "" {
			return Sandbox{}, &UnsupportedError{"a sandbox cannot be suspended on this host, because its files cannot be saved: " + cannotSave}
		}
	}

	rec := &record{Sandbox: Sandbox{
		ID:        newID(),
		Image:     req.Image,
		State:     StateRunning,
		Isolation: m.cfg.Isolation,
		CPUs:      req.CPUs,
		MemoryMB:  req.MemoryMB,
		Network:   req.Network == nil || *req.Network,
		Metadata:  req.Metadata,
		Snapshot:  req.Snapshot,
		Volumes:   mounts,
		// Rounded up: a sandbox is never suspended sooner than it was told.
		SuspendAfterSeconds: int((idle + time.Second - 1) / time.Second),
	}, Fork: req.fork, Pool: req.pool, Want: req.GPU, suspendAsked: req.SuspendAfter != nil && idle > 0}
	if req.pool != "" {
		rec.Setup = m.setup
	}
	if rec.Image == "" {
		rec.Image = m.cfg.DefaultImage
	}
	if m.cfg.NoLimits == "" {
		if rec.CPUs == 0 {
			rec.CPUs = m.cfg.DefaultCPUs
		}
		if rec.MemoryMB == 0 {
			rec.MemoryMB = m.cfg.DefaultMemoryMB
			if req.GPU != nil && rec.MemoryMB < 8192 {
				// A model does not fit in a CPU sandbox's default memory.
				rec.MemoryMB = 8192
			}
		}
	}

	m.mu.Lock()
	// The sandboxes that wait in pools are the host's own: they are neither
	// counted against the limit nor held to it.
	atLimit := func() error {
		if max := m.cfg.MaxSandboxes; max > 0 && req.pool == "" && m.owned()+m.pending >= max {
			return &LimitError{fmt.Sprintf("this host is at its limit of %d sandboxes", max)}
		}
		return nil
	}
	if err := atLimit(); err != nil {
		m.mu.Unlock()
		return Sandbox{}, err
	}
	// One that is waiting for exactly this is handed out, and nothing has to
	// be started.
	if out, ok, err := m.fromPool(ctx, &req, rec, timeout); ok || err != nil {
		m.mu.Unlock()
		return out, err
	}
	// The lock may have been let go of meanwhile.
	if err := atLimit(); err != nil {
		m.mu.Unlock()
		return Sandbox{}, err
	}
	// Counted as a user of its volumes from here until it is recorded, so
	// that none is deleted from under it.
	if err := m.holdVolumes(mounts); err != nil {
		m.mu.Unlock()
		return Sandbox{}, err
	}
	// The image the container is made from: the one named, or the one that
	// holds the snapshot's files.
	source := rec.Image
	if req.Snapshot != "" {
		// Counted as a user from here on, so the snapshot cannot be deleted
		// from under a sandbox that is being created from it.
		snap, err := m.refSnapshot(req.Snapshot)
		if err != nil {
			m.releaseVolumes(mounts)
			m.mu.Unlock()
			return Sandbox{}, err
		}
		rec.Image = snap.Image
		source = snapshotRef(snap.ID)
	}
	if req.pool == "" {
		m.pending++
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if req.pool == "" {
			m.pending--
		}
		m.releaseVolumes(mounts)
		m.mu.Unlock()
	}()
	lost := false
	unref := func() {
		if req.Snapshot == "" {
			return
		}
		m.unrefSnapshot(req.Snapshot)
		if lost {
			m.forgetLostSnapshot(req.Snapshot)
		}
	}

	l, err := m.boot(ctx, rec, bootSpec{source: source, saved: req.Snapshot != "", env: req.Env, want: req.GPU})
	if err != nil {
		if errors.Is(err, errFilesGone) {
			lost = true
			err = fmt.Errorf("%w: the files of %s are no longer on this machine", ErrSnapshotNotFound, req.Snapshot)
		}
		unref()
		return Sandbox{}, err
	}
	rec.ContainerID, rec.GPUs, rec.GPUVerified, rec.WorkDir = l.containerID, l.gpus, l.verified, l.workDir
	rec.Layers, rec.UnsavedPaths = l.layers, l.unsaved
	if len(l.unsaved) > 0 {
		// The host's idle time is not for a sandbox whose files a suspension
		// would not all save.
		rec.SuspendAfterSeconds = 0
	}

	now := m.cfg.Now().UTC()
	rec.CreatedAt, rec.lastUsed = now, now
	if timeout > 0 {
		exp := now.Add(timeout)
		rec.ExpiresAt = &exp
	}
	m.mu.Lock()
	m.boxes[rec.ID] = rec
	err = m.save()
	if err != nil {
		// Taken back before anyone can see it.
		delete(m.boxes, rec.ID)
	}
	out := rec.Sandbox
	m.mu.Unlock()
	if err != nil {
		m.discard(ctx, rec.ID, l.containerID)
		unref()
		return Sandbox{}, fmt.Errorf("recording the sandbox: %w", err)
	}
	if rec.Pool != "" {
		m.cfg.Log.Debug("sandbox started for a pool", "id", rec.ID, "pool", rec.Pool)
		return out, nil
	}
	m.cfg.Log.Info("sandbox created", "id", rec.ID, "image", rec.Image, "gpus", len(rec.GPUs), "isolation", rec.Isolation)
	return out, nil
}

// owned counts the sandboxes the daemon made that are somebody's, or are
// being copied for somebody: all but those waiting in pools and those made
// outside the daemon and taken in, which the limit does not cover. The
// caller holds m.mu.
func (m *Manager) owned() int {
	n := 0
	for _, rec := range m.boxes {
		if rec.Pool == "" && !rec.Adopted {
			n++
		}
	}
	return n
}

// handOut gives a sandbox that waited in a pool to the caller who asked for
// one like it: from here on it is theirs, as if it had just been started.
// want is the sandbox as a fresh start would have made it. The caller holds
// m.mu.
func (m *Manager) handOut(rec, want *record, metadata map[string]string, timeout time.Duration) (Sandbox, error) {
	was := *rec.snapshotOfFields()
	now := m.cfg.Now().UTC()
	rec.Pool = ""
	rec.Metadata = metadata
	rec.CreatedAt, rec.lastUsed = now, now
	rec.ExpiresAt = nil
	if timeout > 0 {
		exp := now.Add(timeout)
		rec.ExpiresAt = &exp
	}
	rec.SuspendAfterSeconds = want.SuspendAfterSeconds
	if err := m.save(); err != nil {
		// It goes back to waiting, as it was.
		rec.restoreFields(&was)
		return Sandbox{}, fmt.Errorf("recording the sandbox: %w", err)
	}
	return rec.Sandbox, nil
}

// handedFields are the fields handOut changes, kept to undo it.
type handedFields struct {
	pool      string
	metadata  map[string]string
	created   time.Time
	lastUsed  time.Time
	expires   *time.Time
	suspendIn int
}

func (r *record) snapshotOfFields() *handedFields {
	return &handedFields{r.Pool, r.Metadata, r.CreatedAt, r.lastUsed, r.ExpiresAt, r.SuspendAfterSeconds}
}

func (r *record) restoreFields(f *handedFields) {
	r.Pool, r.Metadata, r.CreatedAt, r.lastUsed, r.ExpiresAt, r.SuspendAfterSeconds = f.pool, f.metadata, f.created, f.lastUsed, f.expires, f.suspendIn
}

// launch is a container started for a sandbox, and what it was given.
type launch struct {
	containerID string
	gpus        []gpu.Device
	verified    bool
	// workDir is where a command of the container starts; see
	// Sandbox.WorkDir.
	workDir string
	// unsaved are the paths the image keeps in volumes of its own that no
	// volume of the sandbox's covers, and layers how many layers the image
	// has.
	unsaved []string
	layers  int
}

// errFilesGone means the saved files a container was to be made from are no
// longer on this machine.
var errFilesGone = errors.New("the sandbox's saved files are no longer on this machine")

// bootSpec is what boot makes a sandbox's container from.
type bootSpec struct {
	// source is an image to fetch, or, with saved, the files of a snapshot,
	// which are on this machine or nowhere.
	source string
	saved  bool
	env    map[string]string
	// want is the GPUs to give the sandbox. held are instead GPUs the
	// sandbox holds already, in a container that runs until this one has
	// started: the new container gets the same devices, and they stay the
	// sandbox's if it fails.
	want *gpu.Request
	held []gpu.Device
	// name is the container's name. Empty: the sandbox's own, which a
	// container the sandbox still has would hold.
	name string
}

// boot gives a sandbox its GPUs and makes, starts and checks its container.
// Of rec it reads only what never changes while the caller holds rec.opMu,
// or what nobody else knows of yet. If it fails, nothing is left behind, as
// discard has it, but GPUs that were held before stay held.
func (m *Manager) boot(ctx context.Context, rec *record, b bootSpec) (launch, error) {
	want, source := b.want, b.source
	if (want != nil || len(b.held) > 0) && m.cfg.GPUs == nil {
		return launch{}, &gpu.ErrUnavailable{Reason: "this host has no GPUs"}
	}
	eng := m.cfg.Engine
	env := make(map[string]string, len(b.env)+1)
	maps.Copy(env, b.env)
	// No GPUs, whatever the image's own environment asks for.
	env[gpuEnv] = "void"
	name := b.name
	if name == "" {
		name = "boxfork-" + rec.ID
	}
	spec := engine.CreateSpec{
		Name:       name,
		Image:      source,
		Entrypoint: []string{guest.Path, "init"},
		Env:        env,
		// Every label is set on every container: a snapshot carries the
		// labels of the sandbox it was taken from, and a copy must not
		// inherit, say, that sandbox's GPUs.
		Labels:    map[string]string{LabelManaged: "true", LabelID: rec.ID, LabelGPUs: ""},
		CPUs:      rec.CPUs,
		MemoryMB:  rec.MemoryMB,
		ShmMB:     rec.MemoryMB / 2,
		PidsLimit: m.cfg.PidsLimit,
		Runtime:   m.cfg.Runtime,
		Network:   "none",
	}

	var l launch
	if want != nil || len(b.held) > 0 {
		devs := b.held
		if len(devs) == 0 {
			var err error
			if devs, err = m.cfg.GPUs.Allocate(ctx, rec.ID, *want); err != nil {
				return launch{}, err
			}
		}
		l.gpus = devs
		gr := &engine.GPURequest{Driver: m.cfg.GPUDriver}
		uuids := make([]string, len(devs))
		for i, d := range devs {
			uuids[i] = d.UUID
			if gr.Driver == "cdi" {
				gr.DeviceIDs = append(gr.DeviceIDs, fmt.Sprintf("nvidia.com/gpu=%d", d.Index))
			} else {
				gr.DeviceIDs = append(gr.DeviceIDs, d.UUID)
			}
		}
		spec.GPU = gr
		spec.Labels[LabelGPUs] = strings.Join(uuids, ",")
		if gr.Driver != "cdi" {
			// Exactly the GPUs it was given, not whatever the image names.
			env[gpuEnv] = strings.Join(uuids, ",")
		}
	}
	// From here on a failure must give back the GPUs and the container.
	createTried := false
	fail := func(err error) (launch, error) {
		// A container can exist without its id being known here: the engine
		// may create it and the answer be lost. Its name is known either way.
		target := l.containerID
		if target == "" && createTried {
			target = spec.Name
		}
		if len(b.held) > 0 {
			// The sandbox's other container still runs on them.
			m.removeOrKeep(ctx, rec.ID, target)
		} else {
			m.discard(ctx, rec.ID, target)
		}
		return launch{}, err
	}

	var (
		img engine.Image
		err error
	)
	if b.saved {
		if img, err = eng.LocalImage(ctx, source); err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				return fail(errFilesGone)
			}
			return fail(fmt.Errorf("reading the saved files in %s: %w", source, err))
		}
	} else if img, err = eng.EnsureImage(ctx, source); err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			return fail(invalid("image %q was not found", source))
		}
		return fail(fmt.Errorf("getting image %s: %w", source, err))
	}
	if img.OS != "" && img.OS != "linux" {
		return fail(invalid("image %q is for %s; sandboxes run Linux images", rec.Image, img.OS))
	}
	l.unsaved, l.layers = unsaved(img.Volumes, rec.Volumes), img.Layers
	if rec.suspendAsked && len(l.unsaved) > 0 {
		return fail(invalid("a sandbox from image %q cannot be suspended: the image keeps %s in a volume of its own, which is not among the files a suspension saves. Mount a volume there, leave suspend_after_seconds out, or set it to 0", rec.Image, strings.Join(l.unsaved, ", ")))
	}
	if spec.Mounts, err = m.engineMounts(ctx, rec.Volumes); err != nil {
		return fail(err)
	}
	helper, err := m.cfg.Helper(img.Arch)
	if err != nil {
		return fail(err)
	}
	if rec.Network {
		// Whether it isolates is reported once, by CheckNetwork at startup;
		// here it only has to exist.
		if _, err := eng.EnsureNetwork(ctx, NetworkName); err != nil {
			return fail(fmt.Errorf("setting up the sandbox network: %w", err))
		}
		// The network may have just been made again, with another address
		// range than the host's rules for it were written for.
		if m.cfg.NetworkReady != nil {
			if err := m.cfg.NetworkReady(ctx); err != nil {
				return fail(err)
			}
		}
		spec.Network = NetworkName
	}

	createTried = true
	if l.containerID, err = eng.Create(ctx, spec); err != nil {
		return fail(fmt.Errorf("creating the sandbox: %w", err))
	}
	if err := eng.CopyIn(ctx, l.containerID, []engine.File{{Path: guest.Path, Mode: 0o755, Data: helper}}); err != nil {
		return fail(fmt.Errorf("installing the sandbox helper: %w", err))
	}
	if err := eng.Start(ctx, l.containerID); err != nil {
		return fail(fmt.Errorf("starting the sandbox: %w", err))
	}
	c, err := eng.Inspect(ctx, l.containerID)
	if err != nil {
		return fail(fmt.Errorf("looking at the sandbox's container: %w", err))
	}
	// A sandbox is only reported as isolated by a runtime the engine says it
	// really used for this container.
	if m.cfg.Runtime != "" && c.Runtime != m.cfg.Runtime {
		return fail(fmt.Errorf("the sandbox's container was to run with the %q runtime but the container engine used %q, so it was removed", m.cfg.Runtime, c.Runtime))
	}
	l.workDir = c.WorkDir
	// Prove the helper answers before anyone is told the sandbox exists.
	if err := m.probe(ctx, l.containerID); err != nil {
		return fail(fmt.Errorf("the sandbox started but its helper does not answer: %w", err))
	}
	if rec.Network && (m.cfg.Runtime == RuntimeGVisor || len(m.cfg.DNS) > 0) {
		m.setDNS(ctx, rec.ID, l.containerID)
	}
	var writable []string
	for _, mt := range rec.Volumes {
		if !mt.ReadOnly {
			writable = append(writable, mt.Path)
		}
	}
	if len(writable) > 0 {
		m.giveVolumes(ctx, rec.ID, l.containerID, writable)
	}
	// And that the GPUs it was promised are the ones it has. An engine can
	// start a container without the devices it was asked for and say nothing.
	if len(l.gpus) > 0 && m.cfg.GPUCheck != GPUCheckOff {
		uuids := make([]string, len(l.gpus))
		for i, d := range l.gpus {
			uuids[i] = d.UUID
		}
		if l.verified, err = m.checkGPUs(ctx, l.containerID, l.gpus); err != nil {
			// The next sandbox gets another device first, if there is one.
			m.cfg.GPUs.Distrust(uuids...)
			return fail(fmt.Errorf("%w: %w", ErrGPUCheck, err))
		}
		if l.verified {
			m.cfg.GPUs.Trust(uuids...)
		}
	}
	return l, nil
}

// discard removes a container that is not to be used, by id or name, and
// gives back the GPUs held under owner. A container that cannot be removed
// may be running on those GPUs: they stay held until retryOrphans has
// removed it.
func (m *Manager) discard(ctx context.Context, owner, target string) {
	if m.removeOrKeep(ctx, owner, target) && m.cfg.GPUs != nil {
		m.cfg.GPUs.Release(owner)
	}
}

// removeOrKeep removes a container that is not to be used, by id or name,
// and reports whether it is gone. One that cannot be removed is kept as an
// orphan under owner, for retryOrphans. It gives back no GPUs.
func (m *Manager) removeOrKeep(ctx context.Context, owner, target string) bool {
	if target == "" {
		return true
	}
	// The request may already be cancelled; cleanup still has to run.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	err := m.cfg.Engine.Remove(cctx, target)
	cancel()
	if err != nil {
		m.cfg.Log.Error("could not remove a half-created sandbox; will retry", "container", target, "error", err)
		m.mu.Lock()
		m.orphans[target] = owner
		m.mu.Unlock()
		return false
	}
	return true
}

// probe runs the helper's version command in a container.
func (m *Manager) probe(ctx context.Context, containerID string) error {
	_, err := m.ask(ctx, containerID, "version", 30*time.Second)
	return err
}

// ask runs one of the helper's one-line commands in a container and returns
// the line. What answers runs inside the sandbox, so no more than a few
// kilobytes are read on its word, and it is not waited for beyond wait.
func (m *Manager) ask(ctx context.Context, containerID, command string, wait time.Duration) (string, error) {
	return m.askAs(ctx, containerID, "", wait, command)
}

// setDNS has a new sandbox's helper point its name lookups at servers the
// sandbox can reach. A sandbox this cannot be done for is still handed
// over: it reaches the network by address, and the log says what is wrong.
func (m *Manager) setDNS(ctx context.Context, id, containerID string) {
	// As root, whoever the image runs as: the file is root's.
	servers := m.cfg.DNS
	line, err := m.askAs(ctx, containerID, "0", 30*time.Second, append([]string{"dns"}, servers...)...)
	answer, detail, _ := strings.Cut(line, " ")
	// The engine named no server this sandbox can reach, so the machine's
	// own are given to it. The helper cannot find these itself: they are on
	// the machine and not in the sandbox.
	if err == nil && answer == guest.DNSNone && len(servers) == 0 && len(m.cfg.HostDNS) > 0 {
		servers = m.cfg.HostDNS
		line, err = m.askAs(ctx, containerID, "0", 30*time.Second, append([]string{"dns"}, servers...)...)
		answer, detail, _ = strings.Cut(line, " ")
	}
	switch {
	case err != nil:
		m.cfg.Log.Warn("could not set a sandbox's name servers; names may not resolve in it", "sandbox", id, "error", err)
	case answer == guest.DNSSet || answer == guest.DNSKept:
	case answer == guest.DNSNone:
		m.dnsWarned.Do(func() {
			m.cfg.Log.Warn("names will not resolve in sandboxes: under gVisor the container engine's own name server cannot be reached, the engine names no other, and this machine names none a sandbox can reach either. Start the daemon with --dns <address> for each name server sandboxes should use.")
		})
	default:
		m.cfg.Log.Warn("could not set a sandbox's name servers; names may not resolve in it", "sandbox", id, "error", detail)
	}
}

// giveVolumes has a new sandbox's helper hand the volumes that are still
// empty and nobody's to the user the sandbox's commands run as: a new
// volume is root's, and an image that runs as another user could not write
// to it. A sandbox this cannot be done for is still handed over, and the
// log says what is wrong.
func (m *Manager) giveVolumes(ctx context.Context, id, containerID string, paths []string) {
	// As root: only root can give a directory away.
	line, err := m.askAs(ctx, containerID, "0", 30*time.Second, append([]string{"own"}, paths...)...)
	answer, detail, _ := strings.Cut(line, " ")
	switch {
	case err != nil:
		m.cfg.Log.Warn("could not hand a sandbox its new volumes; if its commands do not run as root they may not be able to write to them", "sandbox", id, "error", err)
	case answer == guest.OwnDone || answer == guest.OwnKept:
	default:
		m.cfg.Log.Warn("could not hand a sandbox its new volumes; if its commands do not run as root they may not be able to write to them", "sandbox", id, "error", detail)
	}
}

// errAskTimedOut is what askAs gives when the sandbox answered nothing
// within the wait. A caller tells it from an answer it did not understand: a
// sandbox that is slow is not a sandbox with a helper of an earlier build.
var errAskTimedOut = errors.New("timed out")

// askAs runs the helper with arguments in a container, as a user ("" for
// the image's own), and returns the one line it answers with.
func (m *Manager) askAs(ctx context.Context, containerID, user string, wait time.Duration, argv ...string) (string, error) {
	stream, err := m.cfg.Engine.Exec(ctx, containerID, engine.ExecSpec{Argv: append([]string{guest.Path}, argv...), User: user})
	if err != nil {
		return "", err
	}
	defer stream.Close()
	type result struct {
		line string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// An answer cut off by the end of the output is still read: what
		// arrived is in the reader's buffer.
		r := bufio.NewReaderSize(io.LimitReader(stream.Stdout, 16<<10), 16<<10)
		line, err := r.ReadString('\n')
		done <- result{strings.TrimSpace(line), err}
	}()
	select {
	case r := <-done:
		if r.line == "" {
			if msg := stream.Stderr(); msg != "" {
				return "", errors.New(msg)
			}
			if r.err != nil && r.err != io.EOF {
				return "", r.err
			}
			return "", errors.New("no answer")
		}
		return r.line, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(wait):
		return "", errAskTimedOut
	}
}

// checkGPUs asks a new sandbox which GPUs it sees. It reports whether those
// are exactly the ones it was given, and returns an error for a sandbox that
// must not be handed over.
func (m *Manager) checkGPUs(ctx context.Context, containerID string, given []gpu.Device) (verified bool, err error) {
	want := make([]string, len(given))
	for i, d := range given {
		want[i] = d.UUID
	}
	sort.Strings(want)
	gave := strings.Join(want, ", ")

	line, err := m.ask(ctx, containerID, "gpus", 45*time.Second)
	if err != nil {
		return false, fmt.Errorf("the sandbox's container was given GPU %s but could not be asked whether it sees it (%w), so it was removed", gave, err)
	}
	word, rest, _ := strings.Cut(line, " ")
	switch word {
	case guest.GPUsOK:
		var sees []string
		for _, u := range strings.Split(rest, ",") {
			if u = strings.TrimSpace(u); u != "" {
				sees = append(sees, u)
			}
		}
		sort.Strings(sees)
		if slices.Equal(sees, want) {
			return true, nil
		}
		saw := "no GPU"
		if len(sees) > 0 {
			saw = strings.Join(sees, ", ")
		}
		return false, fmt.Errorf("the sandbox's container was given GPU %s but sees %s, so it was removed. Check the container engine's GPU setup (--gpu-driver)", gave, saw)
	case guest.GPUsErr:
		return false, fmt.Errorf("the sandbox's container was given GPU %s but the GPU driver fails inside it (%s), so it was removed", gave, rest)
	case guest.GPUsCount:
		// Which GPUs cannot be read there, but how many can.
		n, err := strconv.Atoi(strings.TrimSpace(rest))
		if err != nil {
			break
		}
		if n != len(given) {
			return false, fmt.Errorf("the sandbox's container was given %d GPU(s) (%s) but has %d, so it was removed. Check the container engine's GPU setup (--gpu-driver)", len(given), gave, n)
		}
		rest = "nvidia-smi is not in this sandbox, so which GPUs it has cannot be read; it has the right number"
		fallthrough
	case guest.GPUsUnknown:
		if m.cfg.GPUCheck == GPUCheckRequire {
			return false, fmt.Errorf("the sandbox's container was given GPU %s but cannot be asked whether it sees it (%s), so it was removed (--gpu-check=require)", gave, rest)
		}
		m.cfg.Log.Warn("a sandbox's GPUs could not be verified from inside it", "gpus", gave, "why", rest)
		return false, nil
	}
	return false, fmt.Errorf("the sandbox's container was given GPU %s but its helper gave an answer that is not understood (%.80q), so it was removed", gave, line)
}

// Get returns one sandbox.
func (m *Manager) Get(id string) (Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.boxes[id]
	if !ok || rec.unowned() {
		return Sandbox{}, ErrNotFound
	}
	return rec.Sandbox, nil
}

// List returns every sandbox, oldest first.
func (m *Manager) List() []Sandbox {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Sandbox, 0, len(m.boxes))
	for _, rec := range m.boxes {
		if !rec.unowned() {
			out = append(out, rec.Sandbox)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Kill removes a sandbox and frees its GPUs. The GPUs are freed only once the
// container is really gone: a GPU handed to a second sandbox while the first
// still runs would be shared.
func (m *Manager) Kill(ctx context.Context, id string) error {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	unfinished := ok && rec.unowned()
	m.mu.Unlock()
	if unfinished {
		return ErrNotFound
	}
	if _, err := m.remove(ctx, id, false); err != nil {
		return err
	}
	m.cfg.Log.Info("sandbox removed", "id", id)
	return nil
}

// remove takes a sandbox's container away and forgets the sandbox. With
// onlyExpired it does nothing unless the sandbox is past its timeout at this
// moment, which is decided under the lock: a timeout extended or a pause
// granted a moment earlier is honoured. From that decision until the
// container is gone the sandbox is marked dying, so nothing is promised about
// it in between.
func (m *Manager) remove(ctx context.Context, id string, onlyExpired bool) (removed bool, err error) {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	if !ok || rec.dying {
		m.mu.Unlock()
		return false, ErrNotFound
	}
	if onlyExpired && (rec.ExpiresAt == nil || m.cfg.Now().Before(*rec.ExpiresAt)) {
		m.mu.Unlock()
		return false, nil
	}
	if rec.State == StateSuspended {
		// Its container is going, gone or coming back. Whichever it is has
		// to be over first, or the container would be missed.
		m.mu.Unlock()
		if onlyExpired {
			if !rec.opMu.TryLock() {
				return false, nil // the next sweep tries again
			}
		} else {
			rec.opMu.Lock()
		}
		defer rec.opMu.Unlock()
		m.mu.Lock()
		if cur, ok := m.boxes[id]; !ok || cur != rec || rec.dying {
			m.mu.Unlock()
			return false, ErrNotFound
		}
		if onlyExpired && (rec.ExpiresAt == nil || m.cfg.Now().Before(*rec.ExpiresAt)) {
			m.mu.Unlock()
			return false, nil
		}
	}
	rec.dying = true
	containerID := rec.ContainerID
	m.mu.Unlock()

	// A suspended sandbox has no container to remove.
	if containerID != "" {
		if err := m.cfg.Engine.Remove(ctx, containerID); err != nil {
			m.mu.Lock()
			rec.dying = false
			m.mu.Unlock()
			return false, fmt.Errorf("removing the sandbox: %w", err)
		}
	}
	m.forget(id)
	return true, nil
}

// forget drops a sandbox whose container no longer exists.
func (m *Manager) forget(id string) {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	delete(m.boxes, id)
	if ok {
		m.dropConn(rec)
	}
	// A container of its that could not be removed may still run on its
	// GPUs. They are freed when that container is gone, by retryOrphans. A
	// reset under way may have a second container on them: the reset frees
	// them once that one is gone.
	leftover := m.hasOrphan(id) || (ok && rec.resetDone != nil)
	err := m.save()
	m.mu.Unlock()
	if ok && m.cfg.GPUs != nil && !leftover {
		m.cfg.GPUs.Release(id)
	}
	if ok && rec.Snapshot != "" {
		m.unrefSnapshot(rec.Snapshot)
	}
	if ok && rec.Disk != "" {
		m.unrefSnapshot(rec.Disk)
	}
	if err != nil {
		m.cfg.Log.Error("could not save sandbox state", "error", err)
	}
}

// hasOrphan reports whether a container that could not be removed is still
// held under owner. The caller holds m.mu.
func (m *Manager) hasOrphan(owner string) bool {
	for _, o := range m.orphans {
		if o == owner {
			return true
		}
	}
	return false
}

func (m *Manager) markPaused(rec *record) {
	rec.State = StatePaused
	if rec.ExpiresAt != nil {
		left := rec.ExpiresAt.Sub(m.cfg.Now())
		if left < time.Second {
			left = time.Second
		}
		rec.RemainingNS = int64(left)
		rec.ExpiresAt = nil
	}
}

func (m *Manager) markResumed(rec *record) {
	rec.State = StateRunning
	rec.thawedAt = time.Now()
	if rec.RemainingNS > 0 {
		exp := m.cfg.Now().UTC().Add(time.Duration(rec.RemainingNS))
		rec.ExpiresAt = &exp
		rec.RemainingNS = 0
	}
}

// Pause freezes a sandbox's processes. Its timeout clock stops until Resume.
func (m *Manager) Pause(ctx context.Context, id string) (Sandbox, error) {
	return m.setPaused(ctx, id, true)
}

// Resume continues a paused sandbox.
func (m *Manager) Resume(ctx context.Context, id string) (Sandbox, error) {
	return m.setPaused(ctx, id, false)
}

func (m *Manager) setPaused(ctx context.Context, id string, pause bool) (Sandbox, error) {
	// Not tied to the request: a caller that hangs up half-way must not
	// leave the record saying one thing and the container another.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()

	m.mu.Lock()
	rec, ok := m.boxes[id]
	if !ok || rec.hidden() {
		m.mu.Unlock()
		return Sandbox{}, ErrNotFound
	}
	m.mu.Unlock()

	if !pause {
		// Last of all, with no lock held: a hangup that waited for the
		// sandbox to be able to take one. A command does not run in a
		// paused sandbox, and a process of a session whose client is gone
		// would otherwise keep the sandbox from being suspended.
		defer func() { m.sendPendingHangUps(ctx, id) }()
	}
	// One such change at a time per sandbox, and none while a snapshot has
	// the container frozen: this waits for the snapshot to be done.
	rec.opMu.Lock()
	defer rec.opMu.Unlock()
	// A suspended sandbox comes back first: resuming one is how to have it
	// ready ahead of time, and only a sandbox that is there can be frozen.
	if err := m.wakeLocked(ctx, rec); err != nil {
		return Sandbox{}, err
	}

	m.mu.Lock()
	if cur, ok := m.boxes[id]; !ok || cur != rec || rec.hidden() {
		m.mu.Unlock()
		return Sandbox{}, ErrNotFound
	}
	rec.lastUsed = m.cfg.Now()
	if (rec.State == StatePaused) == pause {
		out := rec.Sandbox
		m.mu.Unlock()
		return out, nil
	}
	containerID := rec.ContainerID
	if pause {
		// From now until it is marked paused, the container may be frozen
		// with its state still running.
		rec.frozen++
		defer func() {
			m.mu.Lock()
			rec.thawLocked()
			m.mu.Unlock()
		}()
	}
	m.mu.Unlock()

	var err error
	if pause {
		err = m.cfg.Engine.Pause(ctx, containerID)
	} else {
		err = m.cfg.Engine.Unpause(ctx, containerID)
	}
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			return Sandbox{}, m.engineErr(id, err)
		}
		// The engine may have done it and the answer been lost, or the
		// container may already have been that way. What it is now decides.
		c, ierr := m.cfg.Engine.Inspect(ctx, containerID)
		if ierr != nil || !c.Running || c.Paused != pause {
			return Sandbox{}, err
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.boxes[id]; !ok || cur != rec {
		return Sandbox{}, ErrNotFound
	}
	m.mark(rec, pause)
	if err := m.save(); err != nil {
		m.cfg.Log.Error("could not save sandbox state", "error", err)
	}
	return rec.Sandbox, nil
}

// mark records a sandbox as paused or running. Marking it what it already is
// changes nothing.
func (m *Manager) mark(rec *record, paused bool) {
	switch {
	case paused && rec.State != StatePaused:
		m.markPaused(rec)
	case !paused && rec.State == StatePaused:
		m.markResumed(rec)
	}
}

// SetTimeout restarts a sandbox's clock: it now expires d from now, or never
// when d is zero.
func (m *Manager) SetTimeout(id string, d time.Duration) (Sandbox, error) {
	t, err := m.timeout(&d)
	if err != nil {
		return Sandbox{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.boxes[id]
	if !ok || rec.hidden() {
		return Sandbox{}, ErrNotFound
	}
	switch {
	case rec.State == StatePaused:
		rec.RemainingNS = int64(t)
	case t == 0:
		rec.ExpiresAt = nil
	default:
		exp := m.cfg.Now().UTC().Add(t)
		rec.ExpiresAt = &exp
	}
	if err := m.save(); err != nil {
		m.cfg.Log.Error("could not save sandbox state", "error", err)
	}
	return rec.Sandbox, nil
}

// engineErr translates an engine error for a sandbox. A container that has
// vanished takes its sandbox record with it.
func (m *Manager) engineErr(id string, err error) error {
	if errors.Is(err, engine.ErrNotFound) {
		m.forget(id)
		return ErrNotFound
	}
	return err
}

// Sweep kills sandboxes past their timeout and forgets those whose container
// has died. It returns the ids it removed.
func (m *Manager) Sweep(ctx context.Context) []string {
	m.closeIdleConns()
	now := m.cfg.Now()
	m.mu.Lock()
	var expired, unfinished []string
	for id, rec := range m.boxes {
		switch {
		case rec.Fork != "":
			// A copy from a fork that failed, or that was under way when
			// the daemon stopped. Nobody was ever told about it.
			if !m.forks[rec.Fork] {
				unfinished = append(unfinished, id)
			}
		case rec.ExpiresAt != nil && !now.Before(*rec.ExpiresAt):
			expired = append(expired, id)
		}
	}
	m.mu.Unlock()
	for _, id := range unfinished {
		if _, err := m.remove(ctx, id, false); err != nil && !errors.Is(err, ErrNotFound) {
			m.cfg.Log.Error("could not remove a copy from a fork that did not finish; will retry", "id", id, "error", err)
		}
	}
	sort.Strings(expired)
	var removed []string
	for _, id := range expired {
		// The list above is already old by the time each one's turn comes.
		gone, err := m.remove(ctx, id, true)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				m.cfg.Log.Error("could not remove an expired sandbox; will retry", "id", id, "error", err)
			}
			continue
		}
		if !gone {
			continue
		}
		m.cfg.Log.Info("sandbox timed out", "id", id)
		removed = append(removed, id)
	}
	return removed
}

// Reconcile brings the records back in line with the engine: it forgets
// sandboxes whose container stopped or disappeared behind the daemon's back,
// so their GPUs are not held forever; corrects a record that disagrees with
// its container about being paused; and tries again to remove containers that
// could not be removed earlier. It returns the ids of the sandboxes it forgot.
func (m *Manager) Reconcile(ctx context.Context) []string {
	m.retryOrphans(ctx)
	m.sweepSnapshots(ctx)
	containers, err := m.cfg.Engine.List(ctx, LabelManaged+"=true")
	if err != nil {
		m.cfg.Log.Error("could not list sandbox containers", "error", err)
		return nil
	}
	alive := make(map[string]bool, len(containers))
	paused := make(map[string]bool, len(containers))
	for _, c := range containers {
		if c.Running {
			alive[c.ID] = true
			paused[c.ID] = c.Paused
		}
	}
	m.mu.Lock()
	type lost struct {
		rec         *record
		containerID string
	}
	var dead []lost
	var drifted []string
	for _, rec := range m.boxes {
		switch {
		case rec.dying, rec.ContainerID == "", rec.Adopted:
			// Being removed, or suspended: no container to compare with.
			// Or not the daemon's: Adopt follows it, and its container is
			// not the daemon's to remove when it ends.
		case !alive[rec.ContainerID]:
			dead = append(dead, lost{rec, rec.ContainerID})
		case paused[rec.ContainerID] != (rec.State == StatePaused):
			drifted = append(drifted, rec.ID)
		}
	}
	m.mu.Unlock()

	for _, id := range drifted {
		m.syncPaused(ctx, id)
	}
	var removed []string
	for _, d := range dead {
		if m.reap(ctx, d.rec, d.containerID) {
			removed = append(removed, d.rec.ID)
		}
	}
	return removed
}

// reap forgets a sandbox whose container, seen missing from a list, really
// has ended. It reports whether it did.
func (m *Manager) reap(ctx context.Context, rec *record, containerID string) bool {
	// A suspension, a wake or a snapshot under way has the container in
	// hand, and what it decides stands. The next round looks again.
	if !rec.opMu.TryLock() {
		return false
	}
	defer rec.opMu.Unlock()
	// The list is old by now: the sandbox may have been suspended, brought
	// back in another container, or killed since.
	m.mu.Lock()
	cur, ok := m.boxes[rec.ID]
	same := ok && cur == rec && !rec.dying && rec.ContainerID == containerID
	m.mu.Unlock()
	if !same {
		return false
	}
	// It may have been created after the list was taken: ask about it alone.
	c, err := m.cfg.Engine.Inspect(ctx, containerID)
	if err == nil && c.Running {
		return false
	}
	if err != nil && !errors.Is(err, engine.ErrNotFound) {
		return false
	}
	if err := m.cfg.Engine.Remove(ctx, containerID); err != nil {
		m.cfg.Log.Error("could not remove a dead sandbox container", "id", rec.ID, "error", err)
		return false
	}
	m.cfg.Log.Warn("sandbox ended on its own", "id", rec.ID, "oom_killed", c.OOMKilled)
	m.forget(rec.ID)
	return true
}

// syncPaused makes a record agree with its container about being paused. The
// list that raised the doubt may be older than a pause or resume that has
// since finished, so the container is asked again first.
func (m *Manager) syncPaused(ctx context.Context, id string) {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	if !ok || rec.dying {
		m.mu.Unlock()
		return
	}
	containerID := rec.ContainerID
	m.mu.Unlock()
	// A snapshot being taken freezes the container, which looks like a
	// pause from outside. If one is, or a pause is on its way, leave it.
	if !rec.opMu.TryLock() {
		return
	}
	defer rec.opMu.Unlock()
	c, err := m.cfg.Engine.Inspect(ctx, containerID)
	if err != nil || !c.Running {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.boxes[id]; !ok || cur != rec || rec.dying || c.Paused == (rec.State == StatePaused) {
		return
	}
	m.cfg.Log.Warn("a sandbox's record disagreed with its container; corrected", "id", id, "paused", c.Paused)
	m.mark(rec, c.Paused)
	if err := m.save(); err != nil {
		m.cfg.Log.Error("could not save sandbox state", "error", err)
	}
}

// retryOrphans tries again to remove containers that could not be removed
// when they should have been, and only then frees the GPUs held for them.
func (m *Manager) retryOrphans(ctx context.Context) {
	m.mu.Lock()
	pending := maps.Clone(m.orphans)
	m.mu.Unlock()
	for target := range pending {
		if err := m.cfg.Engine.Remove(ctx, target); err != nil {
			m.cfg.Log.Error("still could not remove a container", "container", target, "error", err)
			continue
		}
		m.orphanGone(target)
		m.cfg.Log.Info("removed a container left from a failed removal", "container", target)
	}
}

// orphanGone forgets a container that could not be removed before and now
// is, and frees the GPUs held for it unless something still runs on them.
func (m *Manager) orphanGone(target string) {
	m.mu.Lock()
	owner, ok := m.orphans[target]
	delete(m.orphans, target)
	// Another container held under the same owner may still run on them,
	// and so may the owner itself: a sandbox that has come back since, or
	// one that a reset gives a container now, killed or not.
	rec, live := m.boxes[owner]
	keep := !ok || m.hasOrphan(owner) || m.resetting[owner] || (live && rec.ContainerID != "")
	m.mu.Unlock()
	if m.cfg.GPUs != nil && !keep {
		m.cfg.GPUs.Release(owner)
	}
}

// WatchPools keeps the pools filled until ctx ends: a pass when a pool is
// made or changed or a sandbox is handed out, and one every ten seconds for
// whatever else has changed. Watch runs it.
func (m *Manager) WatchPools(ctx context.Context) {
	refill := time.NewTicker(10 * time.Second)
	defer refill.Stop()
	for {
		m.FillPools(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.poolKick:
		case <-refill.C:
		}
	}
}

// Watch sweeps and reconciles until ctx ends.
func (m *Manager) Watch(ctx context.Context) {
	// Suspending saves files, which can take a while; timeouts must not
	// wait for it.
	go func() {
		reclaim := time.NewTicker(2 * time.Second)
		defer reclaim.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-reclaim.C:
				m.Reclaim(ctx)
			}
		}
	}()
	// Starting sandboxes for the pools takes as long as starting sandboxes
	// does; the rest must not wait for that either.
	go m.WatchPools(ctx)
	sweep := time.NewTicker(time.Second)
	defer sweep.Stop()
	reconcile := time.NewTicker(20 * time.Second)
	defer reconcile.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			m.Sweep(ctx)
		case <-reconcile.C:
			m.Reconcile(ctx)
		}
	}
}

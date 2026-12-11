// Package engine is the boundary between boxfork and whatever actually runs
// a sandbox. The rest of the daemon needs only what is here: make a container,
// put a file in it, and run a process in it with its stdio attached.
package engine

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound reports a container or image the engine does not have.
var ErrNotFound = errors.New("not found")

// Info describes the engine.
type Info struct {
	// Product is the kind of engine: "docker" or "podman".
	Product string
	// Name is the engine host's name.
	Name           string
	Version        string
	Arch           string
	OS             string
	Runtimes       []string
	DefaultRuntime string
	// CDIDevices are the device names the engine can inject through the
	// Container Device Interface, such as "nvidia.com/gpu=0".
	CDIDevices []string
}

// HasRuntime reports whether the engine offers an OCI runtime by that name.
func (i Info) HasRuntime(name string) bool {
	for _, r := range i.Runtimes {
		if r == name {
			return true
		}
	}
	return false
}

// Image is a local image.
type Image struct {
	ID   string
	Arch string
	OS   string
	// Volumes are the paths the image keeps in volumes of their own. What a
	// container writes there is not among its own files: a commit leaves it
	// out, and it goes when the container does.
	Volumes []string
	// Layers is how many layers the image is made of. An engine refuses to
	// stack them without end.
	Layers int
}

// Volume is storage the engine keeps apart from any container: it is there
// before a container mounts it and after that container is gone.
type Volume struct {
	Name      string
	Labels    map[string]string
	CreatedAt time.Time
}

// Mount puts a volume at a path inside a container.
type Mount struct {
	// Volume is the engine's name for it. It is never a path on the host.
	Volume   string
	Path     string
	ReadOnly bool
}

// GPURequest attaches specific GPUs to a container.
type GPURequest struct {
	// Driver is "nvidia" (the NVIDIA Container Toolkit's own hook) or "cdi".
	Driver string
	// DeviceIDs are GPU UUIDs for "nvidia" and CDI device names for "cdi".
	DeviceIDs []string
}

// CreateSpec describes a container to create.
type CreateSpec struct {
	Name       string
	Image      string
	Entrypoint []string
	Env        map[string]string
	Labels     map[string]string
	CPUs       float64
	MemoryMB   int
	ShmMB      int
	PidsLimit  int64
	// Runtime is the OCI runtime, such as "runsc"; empty is the engine default.
	Runtime string
	// Network is "none" or a network name; empty is the engine default.
	Network string
	GPU     *GPURequest
	// Mounts are volumes that must already exist.
	Mounts []Mount
}

// File is a file to place in a container.
type File struct {
	Path string // absolute path inside the container
	Mode int64
	Data []byte
}

// ExecSpec describes a process to run in a container.
type ExecSpec struct {
	Argv       []string
	Env        []string
	User       string
	WorkingDir string
}

// Container is a container's current state.
type Container struct {
	ID string
	// Name is the container's name, without a leading slash.
	Name      string
	Labels    map[string]string
	Running   bool
	Paused    bool
	OOMKilled bool
	ExitCode  int
	// Runtime is the runtime the engine says it ran the container with. Only
	// Inspect fills it in.
	Runtime string
	// WorkDir is the directory a process of the container starts in when it
	// names none: the image's working directory, or the folder of a sandbox
	// of the process isolation mode, which is also the one place such a
	// sandbox may write. Only Inspect fills it in.
	WorkDir string
}

// ExecStream is a running process's stdio. The process outlives the call that
// started it and ends when it exits or the stream is closed.
type ExecStream struct {
	Stdin  io.Writer
	Stdout io.Reader
	// Stderr returns what the process has written to stderr so far. The
	// sandbox helper writes there only to explain a failure.
	Stderr func() string
	// Next reads the next piece of what the process wrote into p and says
	// whether the process wrote it to its error output. The pieces come in
	// the order the engine sent them.
	//
	// It is one stream with one reader, so neither output can hold the
	// other up, and a stream that is closed frees the reader. Only
	// ExecPipes fills it in, and it fills in no Stdout: a terminal joins
	// the two outputs into Stdout, and Exec keeps stderr aside for an
	// error message instead.
	Next func(p []byte) (n int, stderr bool, err error)
	// EndInput says that the process gets no more input, so that a program
	// that reads its input sees an end of file. Only ExecPipes fills it in:
	// a terminal has no second stream to close, and the end of the input of
	// one is a character.
	EndInput func() error
	// Resize sets the size of the process's terminal. Only ExecTTY fills it
	// in: a process without a terminal has no size.
	Resize func(ctx context.Context, cols, rows uint16) error
	// Wait returns the process's exit code. It is for a caller that read the
	// stream to its end, because only ExecTTY fills it in and a terminal
	// carries no exit status of its own.
	Wait func(ctx context.Context) (int, error)
	io.Closer
}

// Engine runs containers.
type Engine interface {
	Info(ctx context.Context) (Info, error)
	// EnsureImage returns the image, pulling it first if it is not local.
	EnsureImage(ctx context.Context, ref string) (Image, error)
	// LocalImage returns an image that is already on this machine, and
	// ErrNotFound otherwise. It never pulls.
	LocalImage(ctx context.Context, ref string) (Image, error)
	// EnsureNetwork creates the sandbox network if it does not exist. It
	// reports whether the network blocks traffic between the containers on
	// it, read back from the engine: an engine may drop the setting, and a
	// network of that name may already exist without it.
	EnsureNetwork(ctx context.Context, name string) (isolated bool, err error)
	// NetworkSubnets returns the address ranges of a network, such as
	// "172.18.0.0/16": what its containers' traffic comes from.
	NetworkSubnets(ctx context.Context, name string) ([]string, error)
	Create(ctx context.Context, spec CreateSpec) (id string, err error)
	// CopyIn places files in a container, which need not be running.
	CopyIn(ctx context.Context, id string, files []File) error
	Start(ctx context.Context, id string) error
	// Remove kills and deletes a container. A missing container is not an error.
	Remove(ctx context.Context, id string) error
	Pause(ctx context.Context, id string) error
	Unpause(ctx context.Context, id string) error
	Inspect(ctx context.Context, id string) (Container, error)
	// List returns every container carrying the label, running or not.
	List(ctx context.Context, label string) ([]Container, error)
	// Exec starts a process in a container. ctx bounds the start only: the
	// stream it returns lives until it is closed, whatever becomes of ctx.
	Exec(ctx context.Context, id string, spec ExecSpec) (*ExecStream, error)
	// ExecTTY starts a process on a terminal of cols by rows characters, for
	// a person who types to it. The stream it returns is raw in both
	// directions: the terminal joins the two outputs, so Stderr is empty and
	// Stdout is every byte the terminal shows. Resize and Wait are set. As
	// Exec, ctx bounds the start only.
	//
	// An engine that cannot give a process a terminal returns an error that
	// wraps ErrUnsupported and says so in words for the client.
	ExecTTY(ctx context.Context, id string, spec ExecSpec, cols, rows uint16) (*ExecStream, error)
	// ExecPipes starts a process without a terminal, for a session whose
	// client has no terminal either: its input is a pipe or a file. The
	// stream it returns gives both outputs in Next, each piece with the
	// output it came from, and EndInput gives the process an end of file.
	// Wait is set and Resize is not: a process without a terminal has no
	// size. As Exec, ctx bounds the start only.
	//
	// An engine that cannot hold a session returns an error that wraps
	// ErrUnsupported, as ExecTTY does.
	ExecPipes(ctx context.Context, id string, spec ExecSpec) (*ExecStream, error)
	// Commit saves a container's filesystem as a local image named ref. The
	// container is frozen while its files are read, so the image is consistent.
	Commit(ctx context.Context, id, ref string) error
	// RemoveImage deletes a local image. A missing image is not an error; an
	// image still used by a container is ErrInUse.
	RemoveImage(ctx context.Context, ref string) error

	// CreateVolume makes an empty volume. One of that name already there is
	// ErrExists.
	CreateVolume(ctx context.Context, name string, labels map[string]string) (Volume, error)
	// Volume returns a volume, and ErrNotFound if there is none of that name.
	Volume(ctx context.Context, name string) (Volume, error)
	// Volumes returns every volume carrying the label.
	Volumes(ctx context.Context, label string) ([]Volume, error)
	// RemoveVolume deletes a volume and what is in it. A missing volume is
	// ErrNotFound; one a container still has mounted is ErrInUse.
	RemoveVolume(ctx context.Context, name string) error
}

// NoReset is an engine on which a sandbox cannot be reset to a snapshot. A
// reset starts a second container for the sandbox, under a name of its own,
// and the sandbox then lives in it. An engine whose container is the
// sandbox, under the sandbox's name, has no place for the second one.
type NoReset interface {
	// NoReset says why, in words for the client.
	NoReset() string
}

// NoSessions is an engine that can hold no terminal session at all. The
// caller asks before it touches the sandbox: a suspended sandbox must not
// be woken only to be told this.
//
// ExecTTY and ExecPipes of such an engine answer the same thing, for a
// caller that does not ask first.
type NoSessions interface {
	// NoSessions says why, in words for the client. An empty answer means
	// that this engine does hold sessions.
	NoSessions() string
}

// SnapshotCheck is an engine that can say for itself whether a snapshot of
// a sandbox holds what the sandbox wrote. An engine whose snapshot is a
// copy it makes itself knows; one that hands the work to another program
// does not, and the daemon then tries it with a pair of trial sandboxes
// (Manager.CheckSnapshots).
type SnapshotCheck interface {
	// CheckSnapshots says why a snapshot would not hold a sandbox's files,
	// in words for the client, or nothing at all when it would.
	CheckSnapshots() string
}

// Killer is an engine that can stop every process of a container at once and
// leave the container where it is. A reset uses it when the engine does not
// remove the container that the sandbox had: no process of that container
// may run on after the reset.
type Killer interface {
	// Kill stops every process of the container. A container that does not
	// run, or does not exist, may give an error.
	Kill(ctx context.Context, id string) error
}

// ErrExists reports a volume whose name is taken.
var ErrExists = errors.New("already exists")

// ErrInUse reports an image or a volume that containers still depend on.
var ErrInUse = errors.New("in use")

// ErrSessionStarted reports a session whose process started in the
// container and whose stream the engine could not hand back. The engine has
// no call that ends an exec, so the caller must end what the session left:
// the daemon sends it the hangup.
var ErrSessionStarted = errors.New("the session's process started in the sandbox")

// ErrInvalid reports a request the caller got wrong, which the engine can
// say before it touches the sandbox: a port that is not the sandbox's, for
// one. An error that wraps it says what is wrong, and the API answers it as
// the caller's mistake and not as a failure of the daemon.
var ErrInvalid = errors.New("invalid request")

// ErrNoRoom reports that the engine has nothing left to give a new sandbox:
// no user, no range of ports. An error that wraps it says what ran out; the
// API answers it as a limit the caller reached, not as a failure of the
// daemon.
var ErrNoRoom = errors.New("no room for another sandbox")

// ErrUnsupported reports an operation this engine cannot do. An error that
// wraps it says what cannot be done; the API answers it as such, not as a
// failure of the daemon.
var ErrUnsupported = errors.New("not supported by this engine")

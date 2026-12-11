// Package enginetest is a container engine that exists only in memory, for
// tests. Its containers are not isolated at all: a process "in" one is the
// real sandbox helper running in the test process, so commands and file
// operations exercise the true protocol against the host.
package enginetest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// Container is a fake container, readable by tests.
type Container struct {
	ID      string
	Spec    engine.CreateSpec
	Files   map[string]engine.File
	Running bool
	Paused  bool
}

// Fake implements engine.Engine.
type Fake struct {
	mu         sync.Mutex
	next       int
	containers map[string]*Container
	networks   map[string]bool
	images     map[string]engine.Image
	commits    map[string]string // image ref -> container id
	volumes    map[string]*FakeVolume
	// streams end the helpers running for a container, by container id. A
	// container that goes takes its processes with it.
	streams map[string][]func()

	// Runtimes is what Info reports.
	Runtimes []string
	// Fail makes the named operation return an error: "Create", "CopyIn",
	// "Start", "Remove", "Exec", "ExecTTY", "ExecPipes", "EnsureImage",
	// "EnsureNetwork", "Pause", "Commit", "RemoveImage", "Kill".
	Fail map[string]error
	// RefuseRemove, when set, is asked before each removal; an error it
	// returns is the removal's answer, and the container stays.
	RefuseRemove func(id string) error
	// BrokenRuntimes are runtimes the engine lists but cannot start a
	// container with.
	BrokenRuntimes map[string]bool
	// Lose makes the named operation take effect and then fail, as when the
	// engine does the work and its answer is lost: "Create", "Pause",
	// "Unpause", "Commit", "Remove".
	Lose map[string]bool
	// RemovesImagesInUse makes RemoveImage delete an image even while a
	// container was created from it, for tests of what the caller itself
	// keeps track of.
	RemovesImagesInUse bool
	// OnCommit, when set, is called with the container id in the middle of
	// each commit, while the container is frozen as the real engine has it.
	OnCommit func(id string)
	// OnRemove, when set, is called with the id before each removal.
	OnRemove func(id string)
	// ExecHook, when it returns a stream, stands in for the helper.
	ExecHook func(spec engine.ExecSpec) *engine.ExecStream
	// BeforeExec, when set, is called with the request's context at the
	// start of each exec, as the engine's own work; an error it returns is
	// the exec's answer.
	BeforeExec func(ctx context.Context, spec engine.ExecSpec) error
	// ExecIn is ExecHook for tests that need to know which container.
	ExecIn func(id string, spec engine.ExecSpec) *engine.ExecStream
	// NoSessionsWhy, when set, is why this engine can hold no session at
	// all, as engine.NoSessions has it. Unset, the engine holds sessions.
	NoSessionsWhy string
	// HangUpAnswer, when set and when it returns a line, is what the
	// helper's hangup command answers with; no terminal is ended then.
	HangUpAnswer func(id, mark string) string
	// hangUps are the hangups the daemon sent, oldest first.
	hangUps []HangUpCall
	// TTYHook, when it returns a stream, stands in for the one process of a
	// session: the terminal of a shell session, or the helper of a port
	// bridge. Unset, or when it returns nothing, the engine starts the
	// scripted terminal of tty.go, and runs the helper itself for a port
	// bridge.
	TTYHook func(id string, spec engine.ExecSpec, cols, rows uint16) *engine.ExecStream
	// ttys are the terminals that were started, oldest first.
	ttys []*fakeTTY
	// bridges are the port bridges that were started, oldest first.
	bridges []*bridge
	// GPUsSeen, when set, is the line a container's helper answers with when
	// asked which GPUs it sees ("guest gpus"). Unset, a container sees
	// exactly the devices it was created with when they are named by UUID,
	// and cannot tell otherwise.
	GPUsSeen func(id string) string
	// Procs, when set, is how many processes a container has running besides
	// its first ("guest procs"). Unset, none.
	Procs func(id string) (int, error)

	execs atomic.Int64
	// OpenNetwork makes the sandbox network one whose containers can reach
	// each other, as on an engine that drops the setting against it.
	OpenNetwork bool
	// IgnoreRuntime makes the engine accept any runtime name and run the
	// container with its default, as Podman's Docker-compatible API does.
	IgnoreRuntime bool
	// IgnoreFilter makes List return every container, as an engine that did
	// not understand the label filter would.
	IgnoreFilter bool
	// Pulled lists the images EnsureImage was asked for, in order.
	Pulled []string
	// Subnets is what NetworkSubnets reports.
	Subnets []string
	// DNSAnswer, when set, is the line a container's helper answers with
	// when told to set its name servers ("guest dns"). Unset, it says it
	// set them.
	DNSAnswer func(id string) string
	dnsCalls  []DNSCall
	// OwnAnswer, when set, is the line a container's helper answers with
	// when told to hand over volumes ("guest own"). Unset, it says the
	// sandbox runs as root and keeps them.
	OwnAnswer func(id string) string
	ownCalls  []OwnCall
}

// OwnCall is one time a container's helper was told to hand volumes to the
// sandbox's user.
type OwnCall struct {
	ID    string
	User  string
	Paths []string
}

// OwnCalls returns those calls, oldest first.
func (f *Fake) OwnCalls() []OwnCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ownCalls)
}

// DNSCall is one time a container's helper was told to set its name servers.
type DNSCall struct {
	ID      string
	User    string
	Servers []string
}

// DNSCalls returns those calls, oldest first.
func (f *Fake) DNSCalls() []DNSCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.dnsCalls)
}

// New returns an engine that knows the given images, all linux/arm64.
func New(images ...string) *Fake {
	f := &Fake{
		containers: map[string]*Container{},
		networks:   map[string]bool{},
		images:     map[string]engine.Image{},
		commits:    map[string]string{},
		volumes:    map[string]*FakeVolume{},
		Fail:       map[string]error{},
		Subnets:    []string{"172.18.0.0/16"},
	}
	for _, ref := range images {
		f.images[ref] = engine.Image{ID: "sha256:" + ref, Arch: "arm64", OS: "linux"}
	}
	return f
}

func (f *Fake) fail(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Fail[op]
}

// SetFail makes an operation fail, or succeed again when err is nil.
func (f *Fake) SetFail(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.Fail, op)
	} else {
		f.Fail[op] = err
	}
}

// Containers returns a snapshot of every container, by creation order.
func (f *Fake) Containers() []Container {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Container, 0, len(f.containers))
	for _, c := range f.containers {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Stop makes a container look like it died on its own.
func (f *Fake) Stop(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.containers[id]; c != nil {
		c.Running = false
		f.endStreams(id)
	}
}

// endStreams ends the helpers running for a container. The caller holds f.mu.
func (f *Fake) endStreams(id string) {
	for _, end := range f.streams[id] {
		end()
	}
	delete(f.streams, id)
}

// Networks returns the networks that were created.
func (f *Fake) Networks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n := range f.networks {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (f *Fake) Info(context.Context) (engine.Info, error) {
	return engine.Info{Name: "fake", Version: "0", Arch: "aarch64", OS: "linux", Runtimes: f.Runtimes, DefaultRuntime: "runc"}, nil
}

func (f *Fake) EnsureImage(_ context.Context, ref string) (engine.Image, error) {
	if err := f.fail("EnsureImage"); err != nil {
		return engine.Image{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Pulled = append(f.Pulled, ref)
	img, ok := f.images[ref]
	if !ok {
		return engine.Image{}, fmt.Errorf("pulling %s: %w", ref, engine.ErrNotFound)
	}
	return img, nil
}

func (f *Fake) LocalImage(_ context.Context, ref string) (engine.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img, ok := f.images[ref]
	if !ok {
		return engine.Image{}, fmt.Errorf("no such image %s: %w", ref, engine.ErrNotFound)
	}
	return img, nil
}

// SetImage puts an image on the engine, or replaces one.
func (f *Fake) SetImage(ref string, img engine.Image) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if img.ID == "" {
		img.ID = "sha256:" + ref
	}
	if img.Arch == "" {
		img.Arch = "arm64"
	}
	if img.OS == "" {
		img.OS = "linux"
	}
	f.images[ref] = img
}

// Images returns the names of the images on the engine, sorted.
func (f *Fake) Images() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.images))
	for ref := range f.images {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

func (f *Fake) EnsureNetwork(_ context.Context, name string) (bool, error) {
	if err := f.fail("EnsureNetwork"); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networks[name] = true
	return !f.OpenNetwork, nil
}

func (f *Fake) NetworkSubnets(_ context.Context, name string) ([]string, error) {
	if err := f.fail("NetworkSubnets"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.networks[name] {
		return nil, engine.ErrNotFound
	}
	return slices.Clone(f.Subnets), nil
}

func (f *Fake) Create(_ context.Context, spec engine.CreateSpec) (string, error) {
	if err := f.fail("Create"); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range spec.Mounts {
		if _, ok := f.volumes[m.Volume]; !ok {
			// The real engine would quietly make an empty volume of that
			// name. Callers are expected never to let it come to that.
			return "", fmt.Errorf("create: volume %q does not exist", m.Volume)
		}
	}
	f.next++
	id := fmt.Sprintf("c%04d", f.next)
	f.containers[id] = &Container{ID: id, Spec: spec, Files: map[string]engine.File{}}
	if f.Lose["Create"] {
		return "", errLost
	}
	return id, nil
}

var errLost = fmt.Errorf("the answer was lost: %w", context.Canceled)

func (f *Fake) get(id string) (*Container, error) {
	c, ok := f.containers[id]
	if !ok {
		return nil, fmt.Errorf("no such container %s: %w", id, engine.ErrNotFound)
	}
	return c, nil
}

func (f *Fake) CopyIn(_ context.Context, id string, files []engine.File) error {
	if err := f.fail("CopyIn"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.get(id)
	if err != nil {
		return err
	}
	for _, file := range files {
		c.Files[file.Path] = file
	}
	return nil
}

func (f *Fake) Start(_ context.Context, id string) error {
	if err := f.fail("Start"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.get(id)
	if err != nil {
		return err
	}
	if f.BrokenRuntimes[c.Spec.Runtime] {
		return fmt.Errorf("OCI runtime %q not found in $PATH", c.Spec.Runtime)
	}
	c.Running = true
	return nil
}

// Remove takes an id or a name, as the real engine does.
func (f *Fake) Remove(ctx context.Context, id string) error {
	if err := f.fail("Remove"); err != nil {
		return err
	}
	f.mu.Lock()
	refuse := f.RefuseRemove
	f.mu.Unlock()
	if refuse != nil {
		if err := refuse(id); err != nil {
			return err
		}
	}
	// As a real engine: a request that was given up is not carried out.
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	hook := f.OnRemove
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var answer error
	if f.Lose["Remove"] {
		answer = errLost
	}
	if _, ok := f.containers[id]; ok {
		delete(f.containers, id)
		f.endStreams(id)
		return answer
	}
	for cid, c := range f.containers {
		if id != "" && c.Spec.Name == id {
			delete(f.containers, cid)
			f.endStreams(cid)
		}
	}
	return answer
}

// Kill stops every process of a container and leaves the container, as the
// real engine's kill does.
func (f *Fake) Kill(_ context.Context, id string) error {
	if err := f.fail("Kill"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.get(id)
	if err != nil {
		return err
	}
	c.Running = false
	f.endStreams(id)
	return nil
}

var _ engine.Killer = (*Fake)(nil)

func (f *Fake) setPaused(id string, paused bool) error {
	if err := f.fail("Pause"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.get(id)
	if err != nil {
		return err
	}
	c.Paused = paused
	if (paused && f.Lose["Pause"]) || (!paused && f.Lose["Unpause"]) {
		return errLost
	}
	return nil
}

func (f *Fake) Pause(_ context.Context, id string) error   { return f.setPaused(id, true) }
func (f *Fake) Unpause(_ context.Context, id string) error { return f.setPaused(id, false) }

func (f *Fake) Inspect(_ context.Context, id string) (engine.Container, error) {
	if err := f.fail("Inspect"); err != nil {
		return engine.Container{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.get(id)
	if err != nil {
		return engine.Container{}, err
	}
	runtime := c.Spec.Runtime
	if runtime == "" {
		runtime = "runc"
	}
	if f.IgnoreRuntime {
		runtime = "oci"
	}
	return engine.Container{ID: c.ID, Name: c.Spec.Name, Labels: c.Spec.Labels, Running: c.Running, Paused: c.Paused, Runtime: runtime, WorkDir: "/"}, nil
}

func (f *Fake) List(_ context.Context, label string) ([]engine.Container, error) {
	key, val, _ := strings.Cut(label, "=")
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []engine.Container
	for _, c := range f.containers {
		if f.IgnoreFilter || c.Spec.Labels[key] == val {
			out = append(out, engine.Container{ID: c.ID, Name: c.Spec.Name, Labels: c.Spec.Labels, Running: c.Running, Paused: c.Paused})
		}
	}
	return out, nil
}

func (f *Fake) Commit(_ context.Context, id, ref string) error {
	if err := f.fail("Commit"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.get(id)
	if err != nil {
		return err
	}
	if hook := f.OnCommit; hook != nil {
		was := c.Paused
		c.Paused = true
		f.mu.Unlock()
		hook(id)
		f.mu.Lock()
		// The engine unfreezes what it froze, whatever happened meanwhile.
		c.Paused = was
	}
	f.commits[ref] = c.ID
	// What is saved is the image the container came from and one layer more.
	from := f.images[c.Spec.Image]
	f.images[ref] = engine.Image{ID: "sha256:" + ref, Arch: "arm64", OS: "linux", Volumes: from.Volumes, Layers: from.Layers + 1}
	if f.Lose["Commit"] {
		return errLost
	}
	return nil
}

// RemoveImage refuses, like the real engine, while a container was created
// from the image.
func (f *Fake) RemoveImage(_ context.Context, ref string) error {
	if err := f.fail("RemoveImage"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.containers {
		if c.Spec.Image == ref && !f.RemovesImagesInUse {
			return fmt.Errorf("image %s is being used by container %s: %w", ref, c.ID, engine.ErrInUse)
		}
	}
	delete(f.images, ref)
	delete(f.commits, ref)
	return nil
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(s.b.String())
}

// ask answers one of the helper's one-line commands for a container.
func (f *Fake) ask(id, command string) *engine.ExecStream {
	f.mu.Lock()
	c, _ := f.get(id)
	var gpuSpec *engine.GPURequest
	if c != nil {
		gpuSpec = c.Spec.GPU
	}
	seen, procs := f.GPUsSeen, f.Procs
	f.mu.Unlock()

	out, errOut := "", ""
	switch command {
	case "gpus":
		switch {
		case seen != nil:
			out = seen(id)
		case gpuSpec != nil && gpuSpec.Driver != "cdi":
			out = strings.TrimSpace(guest.GPUsOK + " " + strings.Join(gpuSpec.DeviceIDs, ","))
		default:
			out = guest.GPUsUnknown + " nvidia-smi is not in this sandbox"
		}
	case "procs":
		n, err := 0, error(nil)
		if procs != nil {
			n, err = procs(id)
		}
		if err != nil {
			errOut = "guest: counting processes: " + err.Error()
		} else {
			out = strconv.Itoa(n)
		}
	}
	if out != "" {
		out += "\n"
	}
	return &engine.ExecStream{
		Stdin:  io.Discard,
		Stdout: strings.NewReader(out),
		Stderr: func() string { return errOut },
		Closer: closer(func() error { return nil }),
	}
}

type closer func() error

func (c closer) Close() error { return c() }

// Execs is how many times something was asked to run in a container,
// whether or not it could.
func (f *Fake) Execs() int { return int(f.execs.Load()) }

func errNotRunning(id string) error { return fmt.Errorf("container %s is not running", id) }
func errPaused(id string) error     { return fmt.Errorf("container %s is paused", id) }

// Exec runs the sandbox helper in this process, wired to pipes the way the
// real engine wires it to an exec's stdio.
func (f *Fake) Exec(ctx context.Context, id string, spec engine.ExecSpec) (*engine.ExecStream, error) {
	f.execs.Add(1)
	if err := f.fail("Exec"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	before := f.BeforeExec
	f.mu.Unlock()
	if before != nil {
		if err := before(ctx, spec); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	c, err := f.get(id)
	if err == nil && !c.Running {
		err = errNotRunning(id)
	}
	if err == nil && c.Paused {
		err = errPaused(id)
	}
	if err == nil {
		if _, ok := c.Files[guest.Path]; !ok {
			err = fmt.Errorf("exec %s: no such file", guest.Path)
		}
	}
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	hook, hookIn := f.ExecHook, f.ExecIn
	f.mu.Unlock()
	if hook != nil {
		if stream := hook(spec); stream != nil {
			return stream, nil
		}
	}
	if hookIn != nil {
		if stream := hookIn(id, spec); stream != nil {
			return stream, nil
		}
	}
	if len(spec.Argv) == 0 || spec.Argv[0] != guest.Path {
		return nil, fmt.Errorf("the fake engine only runs the sandbox helper, not %v", spec.Argv)
	}
	// What the helper would have to ask the machine it runs on is answered
	// here: there is no container, and this machine is not the sandbox.
	if len(spec.Argv) == 2 && (spec.Argv[1] == "gpus" || spec.Argv[1] == "procs") {
		return f.ask(id, spec.Argv[1]), nil
	}
	// Above all these two, which would otherwise look at the processes of
	// the machine the tests run on. This one would signal them.
	if len(spec.Argv) == 3 && spec.Argv[1] == "hangup" {
		mark := spec.Argv[2]
		f.mu.Lock()
		f.hangUps = append(f.hangUps, HangUpCall{Container: id, Mark: mark})
		answer := f.HangUpAnswer
		f.mu.Unlock()
		if answer != nil {
			if line := answer(id, mark); line != "" {
				return oneLine(line), nil
			}
		}
		return oneLine(fmt.Sprintf("%s %d", guest.HangUpOK, f.HangUp(id, mark))), nil
	}
	// Above all this one, which would otherwise rewrite the resolver file
	// of the machine the tests run on.
	if len(spec.Argv) >= 2 && spec.Argv[1] == "dns" {
		f.mu.Lock()
		f.dnsCalls = append(f.dnsCalls, DNSCall{ID: id, User: spec.User, Servers: slices.Clone(spec.Argv[2:])})
		answer := f.DNSAnswer
		f.mu.Unlock()
		line := guest.DNSSet + " 10.0.0.2"
		if answer != nil {
			line = answer(id)
		}
		if line != "" {
			line += "\n"
		}
		return &engine.ExecStream{Stdin: io.Discard, Stdout: strings.NewReader(line), Stderr: func() string { return "" }, Closer: closer(func() error { return nil })}, nil
	}
	// And this one, which would look at directories of that machine.
	if len(spec.Argv) >= 2 && spec.Argv[1] == "own" {
		f.mu.Lock()
		f.ownCalls = append(f.ownCalls, OwnCall{ID: id, User: spec.User, Paths: slices.Clone(spec.Argv[2:])})
		answer := f.OwnAnswer
		f.mu.Unlock()
		line := guest.OwnKept
		if answer != nil {
			line = answer(id)
		}
		if line != "" {
			line += "\n"
		}
		return &engine.ExecStream{Stdin: io.Discard, Stdout: strings.NewReader(line), Stderr: func() string { return "" }, Closer: closer(func() error { return nil })}, nil
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	stderr := &syncBuffer{}
	go func() {
		guest.Main(spec.Argv[1:], inR, outW, stderr)
		outW.Close()
		inR.Close()
	}()
	// The helper sees its input end, as a process that is killed with its
	// container would, and what it was writing ends with it.
	f.mu.Lock()
	if f.streams == nil {
		f.streams = map[string][]func(){}
	}
	f.streams[id] = append(f.streams[id], func() { inW.Close() })
	f.mu.Unlock()
	return &engine.ExecStream{
		Stdin:  inW,
		Stdout: outR,
		Stderr: stderr.text,
		Closer: closer(func() error {
			inW.Close()
			outR.Close()
			return nil
		}),
	}, nil
}

// FakeVolume is a fake volume, readable by tests.
type FakeVolume struct {
	engine.Volume
	// Files is what containers wrote to it, by path inside the volume.
	Files map[string]string
}

func (f *Fake) CreateVolume(_ context.Context, name string, labels map[string]string) (engine.Volume, error) {
	if err := f.fail("CreateVolume"); err != nil {
		return engine.Volume{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.volumes[name]; ok {
		return engine.Volume{}, engine.ErrExists
	}
	f.next++
	v := &FakeVolume{Volume: engine.Volume{Name: name, Labels: maps.Clone(labels), CreatedAt: time.Unix(1_800_000_000+int64(f.next), 0).UTC()}, Files: map[string]string{}}
	f.volumes[name] = v
	return v.Volume, nil
}

func (f *Fake) Volume(_ context.Context, name string) (engine.Volume, error) {
	if err := f.fail("Volume"); err != nil {
		return engine.Volume{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.volumes[name]
	if !ok {
		return engine.Volume{}, engine.ErrNotFound
	}
	return v.Volume, nil
}

func (f *Fake) Volumes(_ context.Context, label string) ([]engine.Volume, error) {
	if err := f.fail("Volumes"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key, val, _ := strings.Cut(label, "=")
	var out []engine.Volume
	for _, v := range f.volumes {
		if v.Labels[key] == val || f.IgnoreFilter {
			out = append(out, v.Volume)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// RemoveVolume refuses, as the real engine does, while a container has the
// volume mounted.
func (f *Fake) RemoveVolume(_ context.Context, name string) error {
	if err := f.fail("RemoveVolume"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.volumes[name]; !ok {
		return engine.ErrNotFound
	}
	for _, c := range f.containers {
		for _, m := range c.Spec.Mounts {
			if m.Volume == name {
				return fmt.Errorf("%w: container %s has it mounted", engine.ErrInUse, c.ID)
			}
		}
	}
	delete(f.volumes, name)
	return nil
}

// AddVolume puts a volume on the engine that boxfork did not make.
func (f *Fake) AddVolume(name string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes[name] = &FakeVolume{Volume: engine.Volume{Name: name, Labels: labels}, Files: map[string]string{}}
}

// DropVolume deletes a volume behind boxfork's back, mounted or not.
func (f *Fake) DropVolume(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.volumes, name)
}

// VolumeNames lists the engine's volumes.
func (f *Fake) VolumeNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.volumes))
	for name := range f.volumes {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

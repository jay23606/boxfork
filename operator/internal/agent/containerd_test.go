package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"boxfork/operator/internal/registry"
)

// fakeNode is the containerd of a node in memory, as the agent sees it: the
// containers and their tasks, the images, a real content store on disk, the
// snapshot of each container and the difference the differ gives for it.
type fakeNode struct {
	t          *testing.T
	store      content.Store
	mu         sync.Mutex
	images     map[string]images.Image
	containers map[string]*fakeContainer
	// during runs in each diff, for the container whose files it reads.
	during func(c *fakeContainer)
}

func newFakeNode(t *testing.T) *fakeNode {
	store, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &fakeNode{t: t, store: store, images: map[string]images.Image{}, containers: map[string]*fakeContainer{}}
}

func (n *fakeNode) saver() *Containerd {
	return &Containerd{Client: n, TempDir: n.t.TempDir(), MaxSize: 1 << 20}
}

func (n *fakeNode) WithLease(ctx context.Context, _ ...leases.Opt) (context.Context, func(context.Context) error, error) {
	return ctx, func(context.Context) error { return nil }, nil
}

func (n *fakeNode) LoadContainer(_ context.Context, id string) (containerd.Container, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.containers[id]
	if !ok {
		return nil, fmt.Errorf("container %q: %w", id, errdefs.ErrNotFound)
	}
	return c, nil
}

func (n *fakeNode) Containers(context.Context, ...string) ([]containerd.Container, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []containerd.Container
	for _, c := range n.containers {
		out = append(out, c)
	}
	return out, nil
}

func (n *fakeNode) ContentStore() content.Store                  { return n.store }
func (n *fakeNode) ImageService() images.Store                   { return fakeImages{n: n} }
func (n *fakeNode) SnapshotService(string) snapshots.Snapshotter { return fakeSnapshots{n: n} }
func (n *fakeNode) DiffService() containerd.DiffService          { return fakeDiffer{n: n} }

// bySnapshot is the container whose snapshot has the key.
func (n *fakeNode) bySnapshot(key string) (*fakeContainer, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.containers {
		if c.info.SnapshotKey == key {
			return c, nil
		}
	}
	return nil, fmt.Errorf("snapshot %q: %w", key, errdefs.ErrNotFound)
}

// addImage puts an image of the layers (tars) in the node, under name, for
// the platform the test runs on. It returns the chain ID of its layers: the
// parent of the snapshot of each container of the image.
func (n *fakeNode) addImage(name string, layers ...[]byte) (images.Image, string) {
	t := n.t
	ctx := context.Background()
	var descs []ocispec.Descriptor
	var diffIDs []digest.Digest
	for _, l := range layers {
		var z bytes.Buffer
		gz := gzip.NewWriter(&z)
		gz.Write(l)
		gz.Close()
		descs = append(descs, n.blob(ctx, ocispec.MediaTypeImageLayerGzip, z.Bytes()))
		diffIDs = append(diffIDs, digest.FromBytes(l))
	}
	config, err := json.Marshal(ocispec.Image{
		Platform: platforms.DefaultSpec(),
		Config:   ocispec.ImageConfig{Cmd: []string{"/bin/sh"}},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: diffIDs},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: n.blob(ctx, ocispec.MediaTypeImageConfig, config), Layers: descs}
	m.SchemaVersion = 2
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	img := images.Image{Name: name, Target: n.blob(ctx, ocispec.MediaTypeImageManifest, raw)}
	n.mu.Lock()
	// As the CRI does: the image under its name, which a later pull can move
	// to another image, and under its digest, which stays.
	n.images[name] = img
	n.images[n.imageID(img)] = images.Image{Name: n.imageID(img), Target: img.Target}
	n.mu.Unlock()
	return img, identity.ChainID(diffIDs).String()
}

// imageID is the image as the kubelet reports it in a pod's status: its
// repository and the digest of what was pulled.
func (n *fakeNode) imageID(img images.Image) string {
	repo := img.Name
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	return repo + "@" + img.Target.Digest.String()
}

func (n *fakeNode) blob(ctx context.Context, mediaType string, b []byte) ocispec.Descriptor {
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
	if err := content.WriteBlob(ctx, n.store, desc.Digest.String(), bytes.NewReader(b), desc); err != nil {
		n.t.Fatal(err)
	}
	return desc
}

// addContainer puts a running container of the image in the node, in the
// namespace boxfork, as the container sandbox of a pod. parent is the parent
// of its snapshot, and diff the tar of the files it changed.
func (n *fakeNode) addContainer(id, image, parent string, diff []byte, mounts ...string) *fakeContainer {
	c := &fakeContainer{
		info: containers.Container{ID: id, Image: image, Snapshotter: "overlayfs", SnapshotKey: id, Labels: map[string]string{
			"io.kubernetes.container.name": "sandbox", "io.kubernetes.pod.namespace": ns,
		}},
		mounts: mounts, parent: parent, diff: diff, task: &fakeTask{status: containerd.Running},
	}
	n.mu.Lock()
	n.containers[id] = c
	n.mu.Unlock()
	return c
}

type fakeContainer struct {
	// The methods a save does not use panic.
	containerd.Container
	info   containers.Container
	mounts []string
	parent string
	diff   []byte
	task   *fakeTask
}

func (c *fakeContainer) ID() string { return c.info.ID }
func (c *fakeContainer) Info(context.Context, ...containerd.InfoOpts) (containers.Container, error) {
	return c.info, nil
}
func (c *fakeContainer) Spec(context.Context) (*oci.Spec, error) {
	s := &oci.Spec{}
	for _, m := range c.mounts {
		s.Mounts = append(s.Mounts, specs.Mount{Destination: m})
	}
	return s, nil
}
func (c *fakeContainer) Task(context.Context, cio.Attach) (containerd.Task, error) {
	if c.task == nil {
		return nil, fmt.Errorf("no task: %w", errdefs.ErrNotFound)
	}
	return c.task, nil
}

// fakeTask is the task of a container. As containerd's, it refuses to pause
// a task that does not run and to resume one that is not paused.
type fakeTask struct {
	containerd.Task
	mu     sync.Mutex
	status containerd.ProcessStatus
	calls  []string
	// refuseKillPaused is runsc's way: a paused container takes no signal.
	refuseKillPaused bool
}

func (t *fakeTask) Kill(_ context.Context, _ syscall.Signal, _ ...containerd.KillOpts) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, "kill")
	if t.status == containerd.Paused && t.refuseKillPaused {
		return errPaused
	}
	t.status = containerd.Stopped
	return nil
}

func (t *fakeTask) Status(context.Context) (containerd.Status, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return containerd.Status{Status: t.status}, nil
}

func (t *fakeTask) Pause(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, "pause")
	if t.status != containerd.Running {
		return fmt.Errorf("the task is %s: %w", t.status, errdefs.ErrFailedPrecondition)
	}
	t.status = containerd.Paused
	return nil
}

func (t *fakeTask) Resume(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, "resume")
	if t.status != containerd.Paused {
		return fmt.Errorf("the task is %s: %w", t.status, errdefs.ErrFailedPrecondition)
	}
	t.status = containerd.Running
	return nil
}

func (t *fakeTask) state() (containerd.ProcessStatus, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status, append([]string(nil), t.calls...)
}

type fakeImages struct {
	images.Store
	n *fakeNode
}

// List knows one filter, the one the agent uses: target.digest==<digest>.
func (s fakeImages) List(_ context.Context, filters ...string) ([]images.Image, error) {
	s.n.mu.Lock()
	defer s.n.mu.Unlock()
	var out []images.Image
	for _, img := range s.n.images {
		ok := true
		for _, f := range filters {
			d, known := strings.CutPrefix(f, "target.digest==")
			if !known {
				s.n.t.Fatalf("the fake knows no filter %q", f)
			}
			ok = ok && img.Target.Digest.String() == d
		}
		if ok {
			out = append(out, img)
		}
	}
	return out, nil
}

func (s fakeImages) Get(_ context.Context, name string) (images.Image, error) {
	s.n.mu.Lock()
	defer s.n.mu.Unlock()
	img, ok := s.n.images[name]
	if !ok {
		return images.Image{}, fmt.Errorf("image %q: %w", name, errdefs.ErrNotFound)
	}
	return img, nil
}

type fakeSnapshots struct {
	snapshots.Snapshotter
	n *fakeNode
}

func (s fakeSnapshots) Stat(_ context.Context, key string) (snapshots.Info, error) {
	c, err := s.n.bySnapshot(key)
	if err != nil {
		return snapshots.Info{}, err
	}
	return snapshots.Info{Kind: snapshots.KindActive, Name: key, Parent: c.parent}, nil
}

func (s fakeSnapshots) View(_ context.Context, _, parent string, _ ...snapshots.Opt) ([]mount.Mount, error) {
	return []mount.Mount{{Type: "view", Source: parent}}, nil
}

func (s fakeSnapshots) Mounts(_ context.Context, key string) ([]mount.Mount, error) {
	return []mount.Mount{{Type: "active", Source: key}}, nil
}

func (s fakeSnapshots) Remove(context.Context, string) error { return nil }

// fakeDiffer gives the diff of the container whose snapshot is the upper
// mount, and writes it to the content store, as containerd's differ does.
type fakeDiffer struct {
	containerd.DiffService
	n *fakeNode
}

func (d fakeDiffer) Compare(ctx context.Context, _, upper []mount.Mount, opts ...diff.Opt) (ocispec.Descriptor, error) {
	c, err := d.n.bySnapshot(upper[0].Source)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	if d.n.during != nil {
		d.n.during(c)
	}
	var cfg diff.Config
	for _, o := range opts {
		if err := o(&cfg); err != nil {
			return ocispec.Descriptor{}, err
		}
	}
	return d.n.blob(ctx, cfg.MediaType, c.diff), nil
}

// filesOf is what a container of the image in the registry sees: its
// layers applied in order, each checked against its diff ID in the config.
func filesOf(t *testing.T, reg *memRegistry, repo string, manifest []byte) map[string]string {
	t.Helper()
	var m ocispec.Manifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		t.Fatal(err)
	}
	var cfg ocispec.Image
	if err := json.Unmarshal(reg.blobs[repo+"@"+m.Config.Digest.String()], &cfg); err != nil {
		t.Fatalf("the config of the image: %v", err)
	}
	if len(cfg.RootFS.DiffIDs) != len(m.Layers) {
		t.Fatalf("%d diff IDs for %d layers", len(cfg.RootFS.DiffIDs), len(m.Layers))
	}
	files := map[string]string{}
	for i, l := range m.Layers {
		z, ok := reg.blobs[repo+"@"+l.Digest.String()]
		if !ok || digest.FromBytes(z) != l.Digest {
			t.Fatalf("layer %d %s is not in the registry", i, l.Digest)
		}
		gz, err := gzip.NewReader(bytes.NewReader(z))
		if err != nil {
			t.Fatal(err)
		}
		plain, err := io.ReadAll(gz)
		if err != nil {
			t.Fatal(err)
		}
		if digest.FromBytes(plain) != cfg.RootFS.DiffIDs[i] {
			t.Fatalf("layer %d is not the one its diff ID names", i)
		}
		tr := tar.NewReader(bytes.NewReader(plain))
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			p := strings.TrimPrefix(path.Clean("/"+hdr.Name), "/")
			dir, base := path.Split(p)
			if name, ok := strings.CutPrefix(base, ".wh."); ok {
				delete(files, dir+name)
				continue
			}
			if hdr.Typeflag == tar.TypeReg {
				body, _ := io.ReadAll(tr)
				files[p] = string(body)
			}
		}
	}
	return files
}

func TestASaveIsTheImageWithTheSandboxsChangesOnTop(t *testing.T) {
	n := newFakeNode(t)
	base, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{
		{name: "etc/os-release", body: "base 1"}, {name: "etc/issue", body: "welcome"},
	}))
	c := n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{
		{name: "etc/hosts", body: "the kubelet's"}, {name: "etc/.wh.issue"}, {name: "work/a.txt", body: "from-A"},
	}), "/etc/hosts", "/.boxfork")

	img, err := n.saver().Save(context.Background(), Request{Container: "c1", ImageID: n.imageID(base)})
	if err != nil {
		t.Fatal(err)
	}
	defer img.Release()
	reg := newMem()
	if _, err := push(context.Background(), reg, "boxfork/boxfork-snapshot", "snap-a", img); err != nil {
		t.Fatal(err)
	}
	files := filesOf(t, reg, "boxfork/boxfork-snapshot", img.Manifest)
	if len(files) != 2 || files["etc/os-release"] != "base 1" || files["work/a.txt"] != "from-A" {
		t.Fatalf("a sandbox from the snapshot sees %v", files)
	}
	if st, calls := c.task.state(); st != containerd.Running || strings.Join(calls, ",") != "pause,resume" {
		t.Fatalf("the task is %s after %v", st, calls)
	}
}

// An agent that dies in a save, between the pause and the resume, leaves the
// sandbox paused. The agent that starts in its place resumes it, and only
// the sandboxes of its namespace.
func TestASandboxAKilledAgentLeftPausedRunsWhenTheAgentStarts(t *testing.T) {
	n := newFakeNode(t)
	base, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	c := n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "work/a.txt", body: "from-A"}}))
	req := Request{Container: "c1", ImageID: n.imageID(base)}
	elsewhere := n.addContainer("c2", "docker.io/library/base:1", chain, nil)
	elsewhere.info.Labels["io.kubernetes.pod.namespace"] = "other"
	elsewhere.task.status = containerd.Paused
	notSandbox := n.addContainer("c3", "docker.io/library/base:1", chain, nil)
	notSandbox.info.Labels["io.kubernetes.container.name"] = "api"
	notSandbox.task.status = containerd.Paused

	// The agent stops for good in the diff, with c1 paused: it never gets
	// to the resume. (Its goroutine goes on only when the test ends.)
	inDiff, never, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	n.during = func(*fakeContainer) { close(inDiff); <-never }
	dead := n.saver()
	go func() {
		defer close(ended)
		dead.Save(context.Background(), req)
	}()
	t.Cleanup(func() { close(never); <-ended })
	<-inDiff
	n.during = nil
	if st, _ := c.task.state(); st != containerd.Paused {
		t.Fatalf("the task is %s in the diff", st)
	}

	// The agent starts again.
	restarted := n.saver()
	resumed, err := restarted.Thaw(context.Background(), ns, func(context.Context, PodRef) (Fate, error) { return Resume, nil })
	if err != nil || strings.Join(resumed, ",") != "c1" {
		t.Fatalf("resumed %v: %v", resumed, err)
	}
	if st, _ := c.task.state(); st != containerd.Running {
		t.Fatalf("the sandbox is %s after the agent started again", st)
	}
	for _, other := range []*fakeContainer{elsewhere, notSandbox} {
		if st, _ := other.task.state(); st != containerd.Paused {
			t.Errorf("%s, not a sandbox of the namespace, is %s", other.info.ID, st)
		}
	}
	// A save after that ends with the sandbox running too.
	img, err := restarted.Save(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	img.Release()
	if st, _ := c.task.state(); st != containerd.Running {
		t.Fatalf("the sandbox is %s after a save", st)
	}
}

// The tag of the sandbox's image can name another image on the node by the
// time of the save, as after a pull of a newer one. The save puts the
// sandbox's changes on the image it started from.
func TestASaveIsOnTheImageTheSandboxStartedFromAfterItsTagMoved(t *testing.T) {
	n := newFakeNode(t)
	first, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "work/a.txt", body: "from-A"}}))
	n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 2"}, {name: "etc/new", body: "new"}}))

	img, err := n.saver().Save(context.Background(), Request{Container: "c1", ImageID: n.imageID(first)})
	if err != nil {
		t.Fatal(err)
	}
	defer img.Release()
	reg := newMem()
	if _, err := push(context.Background(), reg, "boxfork/boxfork-snapshot", "snap-a", img); err != nil {
		t.Fatal(err)
	}
	files := filesOf(t, reg, "boxfork/boxfork-snapshot", img.Manifest)
	if len(files) != 2 || files["etc/os-release"] != "base 1" || files["work/a.txt"] != "from-A" {
		t.Fatalf("a sandbox from the snapshot sees %v", files)
	}
}

// An image whose layers are not those under the container's files fails
// the save, and says why: a snapshot on it would mix two images' files.
func TestASaveOnAnImageThatIsNotTheContainersFails(t *testing.T) {
	n := newFakeNode(t)
	_, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	other, _ := n.addImage("docker.io/library/other:1", tarOf(t, []entry{{name: "etc/os-release", body: "other"}}))
	c := n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "work/a.txt", body: "from-A"}}))

	img, err := n.saver().Save(context.Background(), Request{Container: "c1", ImageID: n.imageID(other)})
	if err == nil {
		img.Release()
		t.Fatal("saved on an image that is not the container's")
	}
	if !strings.Contains(err.Error(), n.imageID(other)) {
		t.Errorf("the reason does not name the image: %v", err)
	}
	if st, _ := c.task.state(); st != containerd.Running {
		t.Errorf("the sandbox is %s", st)
	}
}

// Two SandboxSnapshots of one sandbox at once: each diff reads the
// container paused for all its length, and the container runs after both.
func TestTwoSavesOfOneSandboxAtOnceEachReadItPaused(t *testing.T) {
	n := newFakeNode(t)
	base, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	c := n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "work/a.txt", body: "from-A"}}))
	req := Request{Container: "c1", ImageID: n.imageID(base)}

	// The first diff waits for the second to start, or for a while where the
	// second waits for it; each notes what it saw of the task.
	var mu sync.Mutex
	var diffs int
	var seen []string
	firstIn, secondIn := make(chan struct{}), make(chan struct{})
	n.during = func(c *fakeContainer) {
		mu.Lock()
		diffs++
		i := diffs
		mu.Unlock()
		at := func(when string) {
			st, _ := c.task.state()
			mu.Lock()
			seen = append(seen, fmt.Sprintf("diff %d %s: %s", i, when, st))
			mu.Unlock()
		}
		at("start")
		if i == 1 {
			close(firstIn)
			select {
			case <-secondIn:
			case <-time.After(300 * time.Millisecond):
			}
		} else {
			close(secondIn)
		}
		at("end")
	}
	saver := n.saver()
	errs := make(chan error, 2)
	save := func() {
		img, err := saver.Save(context.Background(), req)
		if err == nil {
			img.Release()
		}
		errs <- err
	}
	go save()
	<-firstIn
	go save()
	for range 2 {
		if err := <-errs; err != nil {
			t.Errorf("a save failed: %v", err)
		}
	}
	for _, s := range seen {
		if !strings.HasSuffix(s, string(containerd.Paused)) {
			t.Errorf("the container ran in a diff: %v", seen)
			break
		}
	}
	if st, calls := c.task.state(); st != containerd.Running {
		t.Errorf("the sandbox is %s after both saves (%v)", st, calls)
	}
}

// Two saves of the same files for one SandboxSnapshot, as after an agent
// restarted in the push, give one image, by digest. The image says it was
// made when its SandboxSnapshot was, so the registry keeps no manifest of
// the first save that no tag names.
func TestTwoSavesOfTheSameFilesGiveOneImage(t *testing.T) {
	n := newFakeNode(t)
	base, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "work/a.txt", body: "from-A"}}))
	when := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	req := Request{Container: "c1", ImageID: n.imageID(base), Created: when}

	saver := n.saver()
	var digests []string
	for range 2 {
		img, err := saver.Save(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		digests = append(digests, registry.Digest(img.Manifest))
		rc, err := img.Blobs[len(img.Blobs)-1].Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var cfg ocispec.Image
		err = json.NewDecoder(rc).Decode(&cfg)
		rc.Close()
		img.Release()
		if err != nil || cfg.Created == nil || !cfg.Created.Equal(when) {
			t.Fatalf("the image says it was made at %v (%v), want %v", cfg.Created, err, when)
		}
	}
	if digests[0] != digests[1] {
		t.Fatalf("two images of the same files: %v", digests)
	}
}

// A sandbox that wrote more than a snapshot may hold, compressed, fails its
// save with why, leaves nothing in the agent's temporary folder, and runs on.
func TestASaveLargerThanTheLimitFails(t *testing.T) {
	n := newFakeNode(t)
	base, chain := n.addImage("docker.io/library/base:1", tarOf(t, []entry{{name: "etc/os-release", body: "base 1"}}))
	noise := make([]byte, 256<<10)
	rand.NewChaCha8([32]byte{3}).Read(noise)
	c := n.addContainer("c1", "docker.io/library/base:1", chain, tarOf(t, []entry{{name: "big.bin", body: string(noise)}}))

	saver := n.saver()
	saver.MaxSize = 64 << 10
	img, err := saver.Save(context.Background(), Request{Container: "c1", ImageID: n.imageID(base)})
	if !errors.Is(err, ErrTooLarge) {
		if err == nil {
			img.Release()
		}
		t.Fatalf("a save of %d bytes of noise with a limit of %d: %v", len(noise), saver.MaxSize, err)
	}
	if !strings.Contains(err.Error(), "64Ki") {
		t.Errorf("the reason does not give the limit: %v", err)
	}
	if left, _ := os.ReadDir(saver.TempDir); len(left) != 0 {
		t.Errorf("left in the temporary folder: %v", left)
	}
	if st, _ := c.task.state(); st != containerd.Running {
		t.Errorf("the sandbox is %s", st)
	}
}

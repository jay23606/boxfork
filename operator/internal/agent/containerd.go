package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/rootfs"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"k8s.io/apimachinery/pkg/types"

	"boxfork/operator/api/v1alpha1"
)

// Namespace is containerd's namespace of the containers of Kubernetes.
const Namespace = "k8s.io"

// Client is what the agent uses of the node's containerd.
// *containerd.Client is one.
type Client interface {
	WithLease(ctx context.Context, opts ...leases.Opt) (context.Context, func(context.Context) error, error)
	LoadContainer(ctx context.Context, id string) (containerd.Container, error)
	Containers(ctx context.Context, filters ...string) ([]containerd.Container, error)
	ContentStore() content.Store
	ImageService() images.Store
	SnapshotService(snapshotter string) snapshots.Snapshotter
	DiffService() containerd.DiffService
}

var _ Client = (*containerd.Client)(nil)

// Containerd saves the containers of the node's containerd, through its
// socket. containerd itself reads the files and writes their difference; the
// agent mounts nothing.
type Containerd struct {
	Client Client
	// TempDir holds each new layer until it is in the registry.
	TempDir string
	// Origin fetches the layers of an image from the registry the image came
	// from, for the layers the node no longer keeps: containerd can drop a
	// layer once it is unpacked (discard_unpacked_layers).
	Origin remotes.Resolver
	// MaxSize is the most bytes the new layer of a save may have,
	// compressed; zero for no limit. It keeps a save from filling TempDir,
	// for which the kubelet would evict the agent in each save of it.
	MaxSize int64

	// diffing holds a lock for each container in a diff, or in a look of
	// Thaw: two saves of one container at once would each resume it in the
	// other's diff.
	diffing locks

	mu sync.Mutex
	// held are the containers that saves for moves left frozen, with their
	// pods: Thaw looks at them again.
	held map[string]PodRef
	// scanned is set once Thaw looked at each container of the node, as it
	// does first: an agent that died left some frozen.
	scanned bool
}

// locks holds one lock for each key in use.
type locks struct {
	mu   sync.Mutex
	held map[string]*keyLock
}

type keyLock struct {
	sync.Mutex
	users int
}

// lock waits for the lock of key, and returns what lets it go.
func (l *locks) lock(key string) (unlock func()) {
	l.mu.Lock()
	if l.held == nil {
		l.held = map[string]*keyLock{}
	}
	k := l.held[key]
	if k == nil {
		k = &keyLock{}
		l.held[key] = k
	}
	k.users++
	l.mu.Unlock()
	k.Lock()
	return func() {
		k.Unlock()
		l.mu.Lock()
		if k.users--; k.users == 0 {
			delete(l.held, key)
		}
		l.mu.Unlock()
	}
}

// Save freezes the container while containerd writes the difference
// between its files and its image's, then makes that difference the top
// layer of a new image, without the container's mount points.
func (c *Containerd) Save(ctx context.Context, req Request) (_ *Image, err error) {
	ctx = namespaces.WithNamespace(ctx, Namespace)
	// What the save writes into containerd lives as long as the lease, and
	// no longer: the agent keeps no images on the node.
	ctx, done, err := c.Client.WithLease(ctx, leases.WithRandomID(), leases.WithExpiration(time.Hour))
	if err != nil {
		return nil, fmt.Errorf("taking a lease of containerd: %w", err)
	}
	var file *os.File
	release := func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		done(dctx)
		if file != nil {
			file.Close()
			os.Remove(file.Name())
		}
	}
	defer func() {
		if err != nil {
			release()
		}
	}()

	cont, err := c.Client.LoadContainer(ctx, req.Container)
	if err != nil {
		return nil, fmt.Errorf("finding the container %s: %w", req.Container, err)
	}
	info, err := cont.Info(ctx)
	if err != nil {
		return nil, err
	}
	spec, err := cont.Spec(ctx)
	if err != nil {
		return nil, err
	}
	manifest, config, err := c.base(ctx, info, req.ImageID)
	if err != nil {
		return nil, err
	}
	cs := c.Client.ContentStore()

	unlock := c.diffing.lock(req.Container)
	// A container that a move holds stays frozen, also after the save of
	// another snapshot.
	hold := req.Hold || c.isHeld(req.Container)
	if hold {
		c.setHeld(req.Container, podOf(info.Labels))
	}
	diffDesc, err := c.diff(ctx, cont, info.Snapshotter, info.SnapshotKey, hold)
	unlock()
	if err != nil {
		return nil, err
	}
	ra, err := cs.ReaderAt(ctx, diffDesc)
	if err != nil {
		return nil, err
	}
	defer ra.Close()
	if file, err = os.CreateTemp(c.TempDir, "layer-*.tar.gz"); err != nil {
		return nil, err
	}
	var drop []string
	for _, m := range spec.Mounts {
		drop = append(drop, m.Destination)
	}
	diffID, sum, size, err := compress(content.NewReader(ra), file, drop, c.MaxSize)
	if err != nil {
		return nil, err
	}
	layer := ocispec.Descriptor{Digest: sum, Size: size}
	out, mediaType, cfg, err := stack(manifest, config, layer, diffID, req.Created)
	if err != nil {
		return nil, err
	}
	img := &Image{Manifest: out, MediaType: mediaType, Base: info.Image, Size: size, Release: release}
	for _, l := range manifest.Layers {
		img.Blobs = append(img.Blobs, Blob{Descriptor: l, Open: c.opener(info.Image, l)})
	}
	name := file.Name()
	img.Blobs = append(img.Blobs, Blob{Descriptor: layer, Open: func(context.Context) (io.ReadCloser, error) { return os.Open(name) }}, cfg)
	return img, nil
}

// base reads the manifest and config of the image the container started
// from. It finds the image by the ID the kubelet reports, not by its name,
// whose tag can name another image on the node by now. It checks that the
// image's layers are those under the container's files: a new layer on
// others would give a snapshot with the files of two images.
func (c *Containerd) base(ctx context.Context, info containers.Container, imageID string) (ocispec.Manifest, []byte, error) {
	img, err := c.image(ctx, imageID)
	if err != nil {
		return ocispec.Manifest{}, nil, fmt.Errorf("finding the image %s the container started from: %w", imageID, err)
	}
	cs := c.Client.ContentStore()
	manifest, err := images.Manifest(ctx, cs, img.Target, platforms.Default())
	if err != nil {
		return ocispec.Manifest{}, nil, fmt.Errorf("reading the manifest of %s: %w", imageID, err)
	}
	config, err := content.ReadBlob(ctx, cs, manifest.Config)
	if err != nil {
		return ocispec.Manifest{}, nil, fmt.Errorf("reading the config of %s: %w", imageID, err)
	}
	var layers struct {
		RootFS ocispec.RootFS `json:"rootfs"`
	}
	if err := json.Unmarshal(config, &layers); err != nil {
		return ocispec.Manifest{}, nil, fmt.Errorf("reading the config of %s: %w", imageID, err)
	}
	sn, err := c.Client.SnapshotService(info.Snapshotter).Stat(ctx, info.SnapshotKey)
	if err != nil {
		return ocispec.Manifest{}, nil, fmt.Errorf("reading the snapshot of the container's files: %w", err)
	}
	// containerd names the snapshot of an image's layers by their chain ID.
	if chain := identity.ChainID(layers.RootFS.DiffIDs).String(); chain != sn.Parent {
		return ocispec.Manifest{}, nil, fmt.Errorf("the image %s is not the one under the container's files: its layers are %s, and the container's files are on %s",
			imageID, chain, sn.Parent)
	}
	return manifest, config, nil
}

// image finds an image of the node by the ID the kubelet reports for it:
// name@digest, the digest of what was pulled, or the digest of its config
// alone, a name the CRI also gives each image.
func (c *Containerd) image(ctx context.Context, id string) (images.Image, error) {
	_, d, ok := strings.Cut(id, "@")
	if !ok {
		return c.Client.ImageService().Get(ctx, id)
	}
	list, err := c.Client.ImageService().List(ctx, "target.digest=="+d)
	if err != nil {
		return images.Image{}, err
	}
	if len(list) == 0 {
		return images.Image{}, fmt.Errorf("no image of the node has the digest %s: %w", d, errdefs.ErrNotFound)
	}
	return list[0], nil
}

// diff has containerd write the difference between the container's files
// and its image's, uncompressed, while the container is frozen. With hold
// it stays frozen after.
func (c *Containerd) diff(ctx context.Context, cont containerd.Container, snapshotter, key string, hold bool) (ocispec.Descriptor, error) {
	task, err := cont.Task(ctx, nil)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("the container does not run: %w", err)
	}
	return frozen(ctx, task, hold, func() (ocispec.Descriptor, error) {
		return rootfs.CreateDiff(ctx, key, c.Client.SnapshotService(snapshotter), c.Client.DiffService(),
			diff.WithMediaType(ocispec.MediaTypeImageLayer))
	})
}

// pausable is what frozen needs of a task.
type pausable interface {
	Status(context.Context) (containerd.Status, error)
	Pause(context.Context) error
	Resume(context.Context) error
}

// frozen runs read with the task paused, and resumes it after, whatever
// read did and whatever became of ctx. A task paused already is resumed
// too: nothing on Kubernetes pauses a sandbox but a save, so a paused one
// was left so by an agent that died in a save. With hold the task stays
// paused, whatever read did: Thaw decides when it runs again.
func frozen[T any](ctx context.Context, task pausable, hold bool, read func() (T, error)) (out T, err error) {
	st, err := task.Status(ctx)
	if err != nil {
		return out, err
	}
	if st.Status != containerd.Paused {
		if err := task.Pause(ctx); err != nil {
			return out, fmt.Errorf("freezing the container: %w", err)
		}
	}
	if hold {
		return read()
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if rerr := task.Resume(rctx); rerr != nil {
			err = errors.Join(err, fmt.Errorf("resuming the container: %w", rerr))
		}
	}()
	return read()
}

// The labels the kubelet gives each container, through the CRI.
const (
	labelContainer    = "io.kubernetes.container.name"
	labelPodNamespace = "io.kubernetes.pod.namespace"
	labelPodName      = "io.kubernetes.pod.name"
	labelPodUID       = "io.kubernetes.pod.uid"
)

func podOf(labels map[string]string) PodRef {
	return PodRef{Namespace: labels[labelPodNamespace], Name: labels[labelPodName], UID: types.UID(labels[labelPodUID])}
}

func (c *Containerd) isHeld(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.held[id]
	return ok
}

func (c *Containerd) setHeld(id string, p PodRef) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held == nil {
		c.held = map[string]PodRef{}
	}
	c.held[id] = p
}

func (c *Containerd) unhold(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.held, id)
}

// Thaw asks fate what becomes of each paused sandbox container of the
// namespace, and does it: it stays paused, it runs on, or it ends. Its first
// run looks at each container of the node: an agent that died in a save
// left its sandbox paused. Later runs look at those that this agent's saves
// left frozen for a move. It returns the IDs of those it resumed or ended.
func (c *Containerd) Thaw(ctx context.Context, namespace string, fate func(context.Context, PodRef) (Fate, error)) ([]string, error) {
	ctx = namespaces.WithNamespace(ctx, Namespace)
	c.mu.Lock()
	ids := make([]string, 0, len(c.held))
	for id := range c.held {
		ids = append(ids, id)
	}
	scan := !c.scanned
	c.mu.Unlock()
	var errs []error
	if scan {
		list, err := c.Client.Containers(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing the containers of the node: %w", err)
		}
		for _, cont := range list {
			info, err := cont.Info(ctx, containerd.WithoutRefreshedMetadata)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if info.Labels[labelContainer] == v1alpha1.ContainerName && info.Labels[labelPodNamespace] == namespace && !c.isHeld(cont.ID()) {
				ids = append(ids, cont.ID())
			}
		}
	}
	var done []string
	for _, id := range ids {
		ended, err := c.thaw(ctx, id, fate)
		if err != nil {
			errs = append(errs, fmt.Errorf("the sandbox container %s: %w", id, err))
		}
		if ended {
			done = append(done, id)
		}
	}
	if scan && len(errs) == 0 {
		c.mu.Lock()
		c.scanned = true
		c.mu.Unlock()
	}
	return done, errors.Join(errs...)
}

// thaw does the fate of one paused container, and reports whether it
// resumed or ended it. It holds the container's lock: a save does not
// pause or resume it meanwhile.
func (c *Containerd) thaw(ctx context.Context, id string, fate func(context.Context, PodRef) (Fate, error)) (bool, error) {
	unlock := c.diffing.lock(id)
	defer unlock()
	cont, err := c.Client.LoadContainer(ctx, id)
	if errdefs.IsNotFound(err) {
		c.unhold(id)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	info, err := cont.Info(ctx, containerd.WithoutRefreshedMetadata)
	if err != nil {
		return false, err
	}
	task, err := cont.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		c.unhold(id)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	st, err := task.Status(ctx)
	if err != nil {
		return false, err
	}
	if st.Status != containerd.Paused {
		c.unhold(id)
		return false, nil
	}
	pod := podOf(info.Labels)
	f, err := fate(ctx, pod)
	if err != nil {
		return false, err
	}
	switch f {
	case Keep:
		c.setHeld(id, pod)
		return false, nil
	case Resume:
		if err := task.Resume(ctx); err != nil {
			return false, fmt.Errorf("resuming it: %w", err)
		}
	case End:
		// runc kills a paused container. runsc takes no signal for one: it
		// is resumed and killed at once. What runs in between cannot reach
		// a client: the API service cut each command of a pod that a move
		// holds.
		if err := task.Kill(ctx, syscall.SIGKILL); err != nil {
			if rerr := task.Resume(ctx); rerr != nil {
				return false, fmt.Errorf("ending it: %w; resuming it to kill it: %w", err, rerr)
			}
			if err := task.Kill(ctx, syscall.SIGKILL); err != nil {
				return false, fmt.Errorf("killing it: %w", err)
			}
		}
	}
	c.unhold(id)
	return true, nil
}

// opener reads a layer of the image from the node, or, where the node no
// longer keeps it, from the registry the image came from.
func (c *Containerd) opener(ref string, desc ocispec.Descriptor) func(context.Context) (io.ReadCloser, error) {
	return func(ctx context.Context) (io.ReadCloser, error) {
		ctx = namespaces.WithNamespace(ctx, Namespace)
		ra, err := c.Client.ContentStore().ReaderAt(ctx, desc)
		if err == nil {
			return readCloser{content.NewReader(ra), ra}, nil
		}
		if !errdefs.IsNotFound(err) || c.Origin == nil {
			return nil, err
		}
		f, err := c.Origin.Fetcher(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("the node no longer has the layer %s, and %s cannot be reached for it: %w", desc.Digest, ref, err)
		}
		rc, err := f.Fetch(ctx, desc)
		if err != nil {
			return nil, fmt.Errorf("the node no longer has the layer %s, and fetching it from %s failed: %w", desc.Digest, ref, err)
		}
		return rc, nil
	}
}

type readCloser struct {
	io.Reader
	io.Closer
}

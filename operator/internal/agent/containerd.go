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
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/rootfs"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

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

	// diffing holds a lock for each container in a diff: two saves of one
	// container at once would each resume it in the other's diff.
	diffing locks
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

// NewOrigin is a resolver of public registries, without a login.
func NewOrigin() remotes.Resolver {
	return docker.NewResolver(docker.ResolverOptions{Hosts: docker.ConfigureDefaultRegistries(
		docker.WithAuthorizer(docker.NewDockerAuthorizer()),
	)})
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
	diffDesc, err := c.diff(ctx, cont, info.Snapshotter, info.SnapshotKey)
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
// and its image's, uncompressed, while the container is frozen.
func (c *Containerd) diff(ctx context.Context, cont containerd.Container, snapshotter, key string) (ocispec.Descriptor, error) {
	task, err := cont.Task(ctx, nil)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("the container does not run: %w", err)
	}
	return frozen(ctx, task, func() (ocispec.Descriptor, error) {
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
// was left so by an agent that died in a save.
func frozen[T any](ctx context.Context, task pausable, read func() (T, error)) (out T, err error) {
	st, err := task.Status(ctx)
	if err != nil {
		return out, err
	}
	if st.Status != containerd.Paused {
		if err := task.Pause(ctx); err != nil {
			return out, fmt.Errorf("freezing the container: %w", err)
		}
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
)

// ResumeSandboxes resumes each paused sandbox container of the namespace
// on this node, and returns their IDs. Nothing on Kubernetes pauses a
// sandbox but a save, so a paused one was left so by an agent that died
// between the pause and the resume. The agent calls it when it starts,
// before any save.
func (c *Containerd) ResumeSandboxes(ctx context.Context, namespace string) ([]string, error) {
	ctx = namespaces.WithNamespace(ctx, Namespace)
	list, err := c.Client.Containers(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the containers of the node: %w", err)
	}
	var resumed []string
	var errs []error
	for _, cont := range list {
		info, err := cont.Info(ctx, containerd.WithoutRefreshedMetadata)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if info.Labels[labelContainer] != v1alpha1.ContainerName || info.Labels[labelPodNamespace] != namespace {
			continue
		}
		task, err := cont.Task(ctx, nil)
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		st, err := task.Status(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if st.Status != containerd.Paused {
			continue
		}
		if err := task.Resume(ctx); err != nil {
			errs = append(errs, fmt.Errorf("resuming the sandbox container %s: %w", cont.ID(), err))
			continue
		}
		resumed = append(resumed, cont.ID())
	}
	return resumed, errors.Join(errs...)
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

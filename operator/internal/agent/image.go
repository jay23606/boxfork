package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"boxfork/operator/internal/registry"
)

// The media types of images in the form Docker gave them, which many images
// still have. A saved image keeps the form of the image it was made on.
const (
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	dockerConfig   = "application/vnd.docker.container.image.v1+json"
	dockerLayer    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
)

// ErrTooLarge is a save of more files than a snapshot may hold.
var ErrTooLarge = errors.New("the files of the sandbox are more than a snapshot may hold")

// Blob is one blob of an image: a layer or its config.
type Blob struct {
	ocispec.Descriptor
	// Open reads the blob, from the node or from where the image came from.
	Open func(ctx context.Context) (io.ReadCloser, error)
}

// Image is the files of a container, saved as an image: the image it ran,
// and one layer more that holds what changed.
type Image struct {
	Manifest  []byte
	MediaType string
	// Blobs are the layers, in order, and then the config.
	Blobs []Blob
	// Base is the image the container ran.
	Base string
	// Size is the size of the new layer, compressed.
	Size int64
	// Release lets go of what the image holds on the node.
	Release func()
}

// Layers is how many layers the image has.
func (img *Image) Layers() int { return len(img.Blobs) - 1 }

// stack makes the config and manifest of the image that is base, of which
// manifest and config are given, with one layer more on top, made at
// created. The config keeps every field it has, also those the image spec
// does not name.
func stack(manifest ocispec.Manifest, config []byte, layer ocispec.Descriptor, diffID digest.Digest, created time.Time) (out []byte, mediaType string, cfg Blob, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(config, &fields); err != nil {
		return nil, "", Blob{}, fmt.Errorf("reading the config of the image: %w", err)
	}
	var rootfs ocispec.RootFS
	if raw, ok := fields["rootfs"]; ok {
		if err := json.Unmarshal(raw, &rootfs); err != nil {
			return nil, "", Blob{}, fmt.Errorf("reading the layers of the image's config: %w", err)
		}
	}
	if len(rootfs.DiffIDs) != len(manifest.Layers) {
		return nil, "", Blob{}, fmt.Errorf("the image's config names %d layers and its manifest %d", len(rootfs.DiffIDs), len(manifest.Layers))
	}
	rootfs.Type = "layers"
	rootfs.DiffIDs = append(rootfs.DiffIDs, diffID)
	created = created.UTC()
	set := func(key string, v any) error {
		b, err := json.Marshal(v)
		fields[key] = b
		return err
	}
	if err := set("rootfs", rootfs); err != nil {
		return nil, "", Blob{}, err
	}
	if err := set("created", created); err != nil {
		return nil, "", Blob{}, err
	}
	// The history has one entry for each layer and for each step that made
	// none. An image without one stays without.
	if raw, ok := fields["history"]; ok {
		var history []ocispec.History
		if err := json.Unmarshal(raw, &history); err != nil {
			return nil, "", Blob{}, fmt.Errorf("reading the history of the image: %w", err)
		}
		history = append(history, ocispec.History{Created: &created, CreatedBy: "boxfork snapshot", Comment: "the files of a sandbox"})
		if err := set("history", history); err != nil {
			return nil, "", Blob{}, err
		}
	}
	configBytes, err := json.Marshal(fields)
	if err != nil {
		return nil, "", Blob{}, err
	}

	mediaType = ocispec.MediaTypeImageManifest
	configType := ocispec.MediaTypeImageConfig
	layer.MediaType = ocispec.MediaTypeImageLayerGzip
	if manifest.Config.MediaType == dockerConfig {
		mediaType, configType, layer.MediaType = dockerManifest, dockerConfig, dockerLayer
	}
	cfg = Blob{
		Descriptor: ocispec.Descriptor{MediaType: configType, Digest: digest.Digest(registry.Digest(configBytes)), Size: int64(len(configBytes))},
		Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(string(configBytes))), nil
		},
	}
	m := ocispec.Manifest{
		MediaType: mediaType,
		Config:    cfg.Descriptor,
		Layers:    append(append([]ocispec.Descriptor{}, manifest.Layers...), layer),
	}
	m.SchemaVersion = 2
	out, err = json.Marshal(m)
	return out, mediaType, cfg, err
}

// compress writes the layer of saved files, a tar, as gzip to w, without the
// entries under the paths that drop names. It returns the digest of the
// tar it wrote (the layer's diff ID), and the digest and size of what went
// to w. With max above zero, it stops with ErrTooLarge before w gets more
// than max bytes.
func compress(r io.Reader, w io.Writer, drop []string, max int64) (diffID, sum digest.Digest, size int64, err error) {
	zipped := sha256.New()
	count := &counter{max: max}
	gz := gzip.NewWriter(io.MultiWriter(count, w, zipped))
	plain := sha256.New()
	if err := filterLayer(r, io.MultiWriter(gz, plain), drop); err != nil {
		return "", "", 0, err
	}
	if err := gz.Close(); err != nil {
		return "", "", 0, err
	}
	return digest.NewDigest(digest.SHA256, plain), digest.NewDigest(digest.SHA256, zipped), count.n, nil
}

// counter counts what goes through it, and refuses what would take it past
// max, when max is above zero.
type counter struct{ n, max int64 }

func (c *counter) Write(p []byte) (int, error) {
	if c.max > 0 && c.n+int64(len(p)) > c.max {
		return 0, fmt.Errorf("%w: more than %s compressed", ErrTooLarge, resource.NewQuantity(c.max, resource.BinarySI))
	}
	c.n += int64(len(p))
	return len(p), nil
}

// filterLayer copies a layer's tar from r to w, without the entries at or
// under the paths in drop. A container's mount points are such paths: the
// runtime makes an empty file or directory in the container's files for
// each, and what is mounted there is not the container's own.
func filterLayer(r io.Reader, w io.Writer, drop []string) error {
	dropped := func(p string) bool {
		for _, d := range drop {
			d = path.Clean("/" + d)
			if d != "/" && (p == d || strings.HasPrefix(p, d+"/")) {
				return true
			}
		}
		return false
	}
	tr := tar.NewReader(r)
	tw := tar.NewWriter(w)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the saved files: %w", err)
		}
		p := path.Clean("/" + hdr.Name)
		// A whiteout deletes the file it names, and an opaque one the
		// contents of its directory: they are about that path.
		dir, base := path.Split(p)
		if strings.HasPrefix(base, ".wh.") {
			p = path.Clean(dir + strings.TrimPrefix(base, ".wh."))
			if base == ".wh..wh..opq" {
				p = path.Clean(dir)
			}
		}
		if dropped(p) {
			continue
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
	return tw.Close()
}

// push puts an image in a repository under a tag, and returns the digest
// of its manifest. A blob the repository has already is not sent again.
func push(ctx context.Context, reg Registry, repo, tag string, img *Image) (string, error) {
	for _, b := range img.Blobs {
		d := b.Digest.String()
		has, err := reg.HasBlob(ctx, repo, d)
		if err != nil {
			return "", err
		}
		if has {
			continue
		}
		rc, err := b.Open(ctx)
		if err != nil {
			return "", fmt.Errorf("reading the blob %s: %w", d, err)
		}
		err = reg.PushBlob(ctx, repo, d, b.Size, rc)
		rc.Close()
		if err != nil {
			return "", err
		}
	}
	return reg.PutManifest(ctx, repo, tag, img.MediaType, img.Manifest)
}

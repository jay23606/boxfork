package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"boxfork/operator/internal/registry"
)

type entry struct {
	name string
	dir  bool
	body string
}

func tarOf(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.dir {
			hdr.Typeflag, hdr.Mode, hdr.Size = tar.TypeDir, 0o755, 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	return buf.Bytes()
}

func namesIn(t *testing.T, b []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[hdr.Name] = string(body)
	}
}

// The runtime makes an empty file or directory for each mount point of the
// container among its files. Those are not the sandbox's work and stay out
// of the snapshot; what the sandbox wrote and deleted stays in.
func TestTheSavedLayerLeavesOutTheMountPoints(t *testing.T) {
	layer := tarOf(t, []entry{
		{name: "etc/", dir: true},
		{name: "etc/hosts"},
		{name: "./etc/resolv.conf"},
		{name: "etc/.wh.issue"},
		{name: "etc/.wh.hostname"},
		{name: ".boxfork/", dir: true},
		{name: ".boxfork/guest", body: "not the sandbox's"},
		{name: "data/", dir: true},
		{name: "data/vol/", dir: true},
		{name: "data/vol/.wh..wh..opq"},
		{name: "data/keep.txt", body: "kept"},
		{name: "work/state.txt", body: "forked-state-42"},
	})
	var out bytes.Buffer
	mounts := []string{"/", "/proc", "/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/.boxfork", "/data/vol/", "/dev/shm"}
	if err := filterLayer(bytes.NewReader(layer), &out, mounts); err != nil {
		t.Fatal(err)
	}
	got := namesIn(t, out.Bytes())
	var names []string
	for n := range got {
		names = append(names, n)
	}
	slices.Sort(names)
	want := []string{"data/", "data/keep.txt", "etc/", "etc/.wh.issue", "work/state.txt"}
	if !slices.Equal(names, want) {
		t.Fatalf("kept %v, want %v", names, want)
	}
	if got["work/state.txt"] != "forked-state-42" || got["data/keep.txt"] != "kept" {
		t.Fatalf("contents: %v", got)
	}
}

func TestCompressGivesTheDigestsOfWhatItWrote(t *testing.T) {
	layer := tarOf(t, []entry{{name: "etc/hosts"}, {name: "a.txt", body: "a"}})
	var zipped bytes.Buffer
	diffID, sum, size, err := compress(bytes.NewReader(layer), &zipped, []string{"/etc/hosts"}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(zipped.Len()) || sum != digest.FromBytes(zipped.Bytes()) {
		t.Fatalf("size %d digest %s for %d bytes", size, sum, zipped.Len())
	}
	gz, err := gzip.NewReader(&zipped)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(gz)
	if diffID != digest.FromBytes(plain) {
		t.Fatal("the diff ID is not the digest of the tar")
	}
	if names := namesIn(t, plain); len(names) != 1 || names["a.txt"] != "a" {
		t.Fatalf("the tar holds %v", names)
	}
}

// A layer larger than the limit of a snapshot, compressed, stops the save
// while it compresses: the file it writes to never grows past the limit
// by much, so the agent's disk does not fill and the kubelet does not
// evict it.
func TestCompressStopsAtTheLimit(t *testing.T) {
	noise := make([]byte, 256<<10)
	rand.NewChaCha8([32]byte{1}).Read(noise)
	layer := tarOf(t, []entry{{name: "big.bin", body: string(noise)}})
	var out bytes.Buffer
	_, _, _, err := compress(bytes.NewReader(layer), &out, nil, 64<<10)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("compress of %d bytes of noise with a limit of %d: %v", len(noise), 64<<10, err)
	}
	if out.Len() > 64<<10 {
		t.Fatalf("wrote %d bytes, past the limit", out.Len())
	}
	// Under the limit it is a layer as before.
	if _, _, size, err := compress(bytes.NewReader(layer), io.Discard, nil, 1<<20); err != nil || size < 256<<10 {
		t.Fatalf("size %d: %v", size, err)
	}
}

func TestStackPutsOneLayerOnTheImage(t *testing.T) {
	now := time.Date(2026, 12, 6, 1, 2, 3, 0, time.UTC)
	l1 := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("l1"), Size: 10}
	l2 := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("l2"), Size: 20}
	base := `{"architecture":"arm64","os":"linux","config":{"Env":["PATH=/usr/bin"],"Cmd":["/bin/bash"]},` +
		`"rootfs":{"type":"layers","diff_ids":["` + digest.FromString("d1").String() + `","` + digest.FromString("d2").String() + `"]},` +
		`"history":[{"created_by":"one"},{"created_by":"env","empty_layer":true},{"created_by":"two"}],"x-extra":{"kept":true}}`
	layer := ocispec.Descriptor{Digest: digest.FromString("new"), Size: 30}
	diffID := digest.FromString("new-plain")

	for _, form := range []struct{ config, manifest, layer string }{
		{ocispec.MediaTypeImageConfig, ocispec.MediaTypeImageManifest, ocispec.MediaTypeImageLayerGzip},
		{dockerConfig, dockerManifest, dockerLayer},
	} {
		m := ocispec.Manifest{Config: ocispec.Descriptor{MediaType: form.config}, Layers: []ocispec.Descriptor{l1, l2}}
		out, mediaType, cfg, err := stack(m, []byte(base), layer, diffID, now)
		if err != nil {
			t.Fatal(err)
		}
		var got ocispec.Manifest
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatal(err)
		}
		if mediaType != form.manifest || got.MediaType != form.manifest || got.SchemaVersion != 2 || got.Config.MediaType != form.config {
			t.Fatalf("media types: %s %+v", mediaType, got)
		}
		if len(got.Layers) != 3 || got.Layers[0].Digest != l1.Digest || got.Layers[1].Digest != l2.Digest ||
			got.Layers[2].Digest != layer.Digest || got.Layers[2].Size != 30 || got.Layers[2].MediaType != form.layer {
			t.Fatalf("layers: %+v", got.Layers)
		}
		rc, _ := cfg.Open(context.Background())
		raw, _ := io.ReadAll(rc)
		if got.Config.Digest != digest.FromBytes(raw) || got.Config.Size != int64(len(raw)) {
			t.Fatal("the manifest does not name the config")
		}
		var c ocispec.Image
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		if len(c.RootFS.DiffIDs) != 3 || c.RootFS.DiffIDs[2] != diffID || len(c.History) != 4 || c.History[3].CreatedBy != "boxfork snapshot" ||
			c.Created == nil || !c.Created.Equal(now) || c.Config.Cmd[0] != "/bin/bash" {
			t.Fatalf("config: %s", raw)
		}
		if !strings.Contains(string(raw), `"x-extra":{"kept":true}`) {
			t.Fatalf("a field of the config was lost: %s", raw)
		}
	}

	m := ocispec.Manifest{Layers: []ocispec.Descriptor{l1}}
	if _, _, _, err := stack(m, []byte(base), layer, diffID, now); err == nil {
		t.Fatal("a config that names other layers than its manifest was taken")
	}
}

// memRegistry is a registry in memory, as the agent sees one.
type memRegistry struct {
	blobs     map[string][]byte
	manifests map[string]string // repo:tag -> digest
	deleted   []string
}

func newMem() *memRegistry {
	return &memRegistry{blobs: map[string][]byte{}, manifests: map[string]string{}}
}

func (r *memRegistry) HasBlob(_ context.Context, repo, d string) (bool, error) {
	_, ok := r.blobs[repo+"@"+d]
	return ok, nil
}

func (r *memRegistry) PushBlob(_ context.Context, repo, d string, size int64, body io.Reader) error {
	b, _ := io.ReadAll(body)
	if registry.Digest(b) != d || int64(len(b)) != size {
		return io.ErrUnexpectedEOF
	}
	r.blobs[repo+"@"+d] = b
	return nil
}

func (r *memRegistry) PutManifest(_ context.Context, repo, tag, _ string, body []byte) (string, error) {
	r.manifests[repo+":"+tag] = registry.Digest(body)
	return registry.Digest(body), nil
}

func (r *memRegistry) ManifestDigest(_ context.Context, repo, ref string, _ ...string) (string, error) {
	if d, ok := r.manifests[repo+":"+ref]; ok {
		return d, nil
	}
	return "", registry.ErrNotFound
}

func (r *memRegistry) DeleteManifest(_ context.Context, repo, d string) error {
	for k, v := range r.manifests {
		if v == d && strings.HasPrefix(k, repo+":") {
			delete(r.manifests, k)
		}
	}
	r.deleted = append(r.deleted, repo+"@"+d)
	return nil
}

func blobOf(content string, opened *[]string) Blob {
	return Blob{
		Descriptor: ocispec.Descriptor{Digest: digest.FromString(content), Size: int64(len(content))},
		Open: func(context.Context) (io.ReadCloser, error) {
			*opened = append(*opened, content)
			return io.NopCloser(strings.NewReader(content)), nil
		},
	}
}

func TestPushSendsOnlyTheBlobsTheRegistryLacks(t *testing.T) {
	reg := newMem()
	reg.blobs["ns/boxfork-snapshot@"+digest.FromString("base").String()] = []byte("base")
	var opened []string
	img := &Image{
		Manifest: []byte(`{"m":1}`), MediaType: ocispec.MediaTypeImageManifest,
		Blobs: []Blob{blobOf("base", &opened), blobOf("new", &opened), blobOf("config", &opened)},
	}
	d, err := push(context.Background(), reg, "ns/boxfork-snapshot", "snap-a", img)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(opened, []string{"new", "config"}) {
		t.Fatalf("read %v", opened)
	}
	if d != registry.Digest(img.Manifest) || reg.manifests["ns/boxfork-snapshot:snap-a"] != d {
		t.Fatalf("manifest %s: %v", d, reg.manifests)
	}
}

package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// originRegistry serves one blob, as a registry an image came from, and
// counts the requests it gets.
func originRegistry(t *testing.T, blob string, challenge string) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if challenge != "" && r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/blobs/"+digest.FromString(blob).String()) {
			io.WriteString(w, blob)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// fetch reads a blob of the image ref through the origin, as the save does
// for a layer the node no longer keeps.
func fetch(t *testing.T, allow []string, deny []netip.Prefix, ref, blob string) (string, error) {
	t.Helper()
	// An address refused is refused at once; one reached through the
	// network would take its time.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	f, err := NewOrigin(allow, deny).Fetcher(ctx, ref)
	if err != nil {
		return "", err
	}
	desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString(blob), Size: int64(len(blob))}
	rc, err := f.Fetch(ctx, desc)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	return string(b), err
}

// The agent fetches a missing layer from the registry an image names. That
// name, or the realm of its login, can point at an address inside the
// cluster or the node: the agent does not connect there.
func TestTheOriginReachesNoPrivateAddress(t *testing.T) {
	srv, hits := originRegistry(t, "layer", "")
	host := strings.TrimPrefix(srv.URL, "http://")
	if _, err := fetch(t, nil, nil, host+"/lib/img:1", "layer"); !errors.Is(err, ErrRefusedAddress) {
		t.Fatalf("a registry on loopback: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the registry on loopback got %d requests", hits.Load())
	}
	// A host the chart allows is reached at any address.
	got, err := fetch(t, []string{"127.0.0.1"}, nil, host+"/lib/img:1", "layer")
	if err != nil || got != "layer" {
		t.Fatalf("an allowed registry: %q, %v", got, err)
	}
}

func TestTheRealmOfALoginReachesNoPrivateAddress(t *testing.T) {
	token, tokenHits := originRegistry(t, "", "")
	realm := strings.Replace(token.URL, "localhost", "127.0.0.1", 1) + "/token"
	srv, _ := originRegistry(t, "layer", `Bearer realm="`+realm+`",service="registry"`)
	// The registry is allowed by its name; the realm is at an address
	// that is not.
	host := strings.Replace(strings.TrimPrefix(srv.URL, "http://"), "127.0.0.1", "localhost", 1)
	if _, err := fetch(t, []string{"localhost"}, nil, host+"/lib/img:1", "layer"); err == nil {
		t.Fatal("fetched through a realm on loopback")
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("the realm on loopback got %d requests", tokenHits.Load())
	}
}

// Nor at the metadata services of the clouds, the shared range and the
// cluster's own ranges the chart gives. The check is on the address the
// name resolves to, before the connection, so these need no network.
func TestTheOriginReachesNoAddressOfTheCluster(t *testing.T) {
	deny := []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32")}
	for _, host := range []string{"169.254.169.254", "100.100.100.200", "10.96.0.1", "203.0.113.7", "[2001:db8::1]", "[::1]", "[fd00:ec2::254]"} {
		if _, err := fetch(t, nil, deny, host+"/lib/img:1", "layer"); !errors.Is(err, ErrRefusedAddress) {
			t.Errorf("%s: %v", host, err)
		}
	}
}

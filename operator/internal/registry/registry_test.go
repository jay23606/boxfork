package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fake is a registry in memory. It checks what a real one checks: the
// digest of each upload, and the login.
type fake struct {
	mu        sync.Mutex
	blobs     map[string][]byte            // repo@digest -> content
	manifests map[string]map[string][]byte // repo -> tag or digest -> manifest
	uploads   int
	// auth is "", "basic" or "bearer".
	auth, user, pass string
	tokenURL         string
}

const token = "a-token"

func newFake(t *testing.T, auth string) (*fake, *httptest.Server) {
	f := &fake{blobs: map[string][]byte{}, manifests: map[string]map[string][]byte{}, auth: auth, user: "agent", pass: "secret"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.tokenURL = srv.URL + "/token"
	return f, srv
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/token" {
		if u, p, ok := r.BasicAuth(); !ok || u != f.user || p != f.pass || !strings.HasPrefix(r.URL.Query().Get("scope"), "repository:") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"token":%q}`, token)
		return
	}
	switch f.auth {
	case "basic":
		if u, p, ok := r.BasicAuth(); !ok || u != f.user || p != f.pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	case "bearer":
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+f.tokenURL+`",service="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	path := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case strings.Contains(path, "/blobs/uploads/"):
		repo, _, _ := strings.Cut(path, "/blobs/uploads/")
		switch r.Method {
		case http.MethodPost:
			f.uploads++
			w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/u%d?_state=x", repo, f.uploads))
			w.WriteHeader(http.StatusAccepted)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			d := r.URL.Query().Get("digest")
			if Digest(body) != d || r.URL.Query().Get("_state") != "x" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"errors":[{"code":"DIGEST_INVALID"}]}`)
				return
			}
			f.blobs[repo+"@"+d] = body
			w.WriteHeader(http.StatusCreated)
		}
	case strings.Contains(path, "/blobs/"):
		repo, d, _ := strings.Cut(path, "/blobs/")
		if _, ok := f.blobs[repo+"@"+d]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	case strings.Contains(path, "/manifests/"):
		repo, ref, _ := strings.Cut(path, "/manifests/")
		m := f.manifests[repo]
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			if m == nil {
				m = map[string][]byte{}
				f.manifests[repo] = m
			}
			m[ref], m[Digest(body)] = body, body
			w.WriteHeader(http.StatusCreated)
		case http.MethodHead:
			body, ok := m[ref]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Docker-Content-Digest", Digest(body))
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			body, ok := m[ref]
			if !ok || !strings.HasPrefix(ref, "sha256:") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			for k, v := range m {
				if bytes.Equal(v, body) {
					delete(m, k)
				}
			}
			w.WriteHeader(http.StatusAccepted)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func client(t *testing.T, srv *httptest.Server, user, pass string) *Client {
	c, err := New(srv.URL, user, pass)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPushAndDeleteAnImage(t *testing.T) {
	for _, auth := range []string{"", "basic", "bearer"} {
		t.Run("login "+auth, func(t *testing.T) {
			ctx := context.Background()
			f, srv := newFake(t, auth)
			c := client(t, srv, "agent", "secret")
			const repo = "ns/boxfork-snapshot"
			layer := []byte("the saved files")
			d := Digest(layer)
			if ok, err := c.HasBlob(ctx, repo, d); err != nil || ok {
				t.Fatalf("a blob not pushed: %v %v", ok, err)
			}
			if err := c.PushBlob(ctx, repo, d, int64(len(layer)), bytes.NewReader(layer)); err != nil {
				t.Fatal(err)
			}
			if ok, err := c.HasBlob(ctx, repo, d); err != nil || !ok {
				t.Fatalf("the blob pushed: %v %v", ok, err)
			}
			manifest := []byte(`{"schemaVersion":2}`)
			got, err := c.PutManifest(ctx, repo, "snap-a", "application/vnd.oci.image.manifest.v1+json", manifest)
			if err != nil || got != Digest(manifest) {
				t.Fatalf("put manifest: %q %v", got, err)
			}
			if got, err := c.ManifestDigest(ctx, repo, "snap-a"); err != nil || got != Digest(manifest) {
				t.Fatalf("the tag names %q, %v", got, err)
			}
			if err := c.DeleteManifest(ctx, repo, Digest(manifest)); err != nil {
				t.Fatal(err)
			}
			if _, err := c.ManifestDigest(ctx, repo, "snap-a"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the tag after the delete: %v", err)
			}
			// Deleting what is gone is no error.
			if err := c.DeleteManifest(ctx, repo, Digest(manifest)); err != nil {
				t.Fatal(err)
			}
			if len(f.blobs) != 1 {
				t.Fatalf("blobs: %d", len(f.blobs))
			}
		})
	}
}

func TestTheRegistryChecksEachBlob(t *testing.T) {
	_, srv := newFake(t, "basic")
	c := client(t, srv, "agent", "secret")
	err := c.PushBlob(context.Background(), "r", Digest([]byte("one")), 3, strings.NewReader("two"))
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("a blob that is not its digest: %v", err)
	}
}

func TestALoginTheRegistryRefusesFails(t *testing.T) {
	for _, auth := range []string{"basic", "bearer"} {
		_, srv := newFake(t, auth)
		for _, c := range []*Client{client(t, srv, "agent", "wrong"), client(t, srv, "", "")} {
			if _, err := c.HasBlob(context.Background(), "r", Digest(nil)); err == nil {
				t.Errorf("%s: a wrong or no login was accepted", auth)
			}
		}
	}
}

func TestParseChallenge(t *testing.T) {
	scheme, p := parseChallenge(`Bearer realm="https://auth.example.com/token",service="registry.example.com",scope="repository:a/b:pull"`)
	if scheme != "Bearer" || p["realm"] != "https://auth.example.com/token" || p["service"] != "registry.example.com" || p["scope"] != "repository:a/b:pull" {
		t.Fatalf("%s %v", scheme, p)
	}
	scheme, p = parseChallenge(`Basic realm=registry`)
	if scheme != "Basic" || p["realm"] != "registry" {
		t.Fatalf("%s %v", scheme, p)
	}
}

func TestNewRefusesAnAddressThatIsNotHTTP(t *testing.T) {
	for _, bad := range []string{"registry:5000", "ftp://x", "http://"} {
		if _, err := New(bad, "", ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

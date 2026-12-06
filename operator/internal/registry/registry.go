// Package registry pushes images to an OCI registry and deletes them, over
// the distribution API (https://github.com/opencontainers/distribution-spec):
// what the node agent needs, and no more. It speaks the registry's two kinds
// of login, basic and bearer tokens.
package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// ErrNotFound reports a blob or manifest the registry does not have.
var ErrNotFound = errors.New("not in the registry")

// Client talks to one registry.
type Client struct {
	// Endpoint is the registry's base address, such as
	// http://registry.boxfork.svc:5000.
	Endpoint *url.URL
	// Username and Password log in, when the registry asks.
	Username, Password string
	// HTTP sends the requests; nil is http.DefaultClient.
	HTTP *http.Client

	mu sync.Mutex
	// auth is the Authorization header that worked last, by repository.
	auth map[string]string
}

// New returns a client of the registry at endpoint.
func New(endpoint, username, password string) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("the address of the registry: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("the address of the registry %q is not http://host[:port] or https://host[:port]", endpoint)
	}
	return &Client{Endpoint: u, Username: username, Password: password}, nil
}

// Digest is the digest of content, as the registry names it.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (c *Client) url(path string) string {
	u := *c.Endpoint
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	return u.String()
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// do sends a request for a repository. A request the registry refuses for
// want of a login is sent again once, logged in as it asks; body makes the
// request again for that.
func (c *Client) do(ctx context.Context, repo, method, target string, header http.Header, body []byte) (*http.Response, error) {
	send := func(auth string) (*http.Response, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, r)
		if err != nil {
			return nil, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		if body != nil {
			req.ContentLength = int64(len(body))
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return c.client().Do(req)
	}
	c.mu.Lock()
	auth := c.auth[repo]
	c.mu.Unlock()
	resp, err := send(auth)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	drain(resp)
	if auth, err = c.login(ctx, repo, challenge); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.auth == nil {
		c.auth = map[string]string{}
	}
	c.auth[repo] = auth
	c.mu.Unlock()
	return send(auth)
}

// login answers a challenge of the registry with the Authorization header to
// send.
func (c *Client) login(ctx context.Context, repo, challenge string) (string, error) {
	scheme, params := parseChallenge(challenge)
	switch strings.ToLower(scheme) {
	case "basic":
		if c.Username == "" {
			return "", errors.New("the registry asks for a login, and none was given")
		}
		req, _ := http.NewRequest(http.MethodGet, "/", nil)
		req.SetBasicAuth(c.Username, c.Password)
		return req.Header.Get("Authorization"), nil
	case "bearer":
		realm := params["realm"]
		if realm == "" {
			return "", fmt.Errorf("the registry asks for a token and names no place to get one: %q", challenge)
		}
		u, err := url.Parse(realm)
		if err != nil {
			return "", fmt.Errorf("the registry's token address: %w", err)
		}
		q := u.Query()
		if s := params["service"]; s != "" {
			q.Set("service", s)
		}
		// What the agent does in the repository: push, and delete what it
		// pushed.
		q.Set("scope", "repository:"+repo+":pull,push,delete")
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", err
		}
		if c.Username != "" {
			req.SetBasicAuth(c.Username, c.Password)
		}
		resp, err := c.client().Do(req)
		if err != nil {
			return "", fmt.Errorf("getting a token of the registry: %w", err)
		}
		defer drain(resp)
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("getting a token of the registry: %s", resp.Status)
		}
		var tok struct {
			Token       string `json:"token"`
			AccessToken string `json:"access_token"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok); err != nil {
			return "", fmt.Errorf("reading the token of the registry: %w", err)
		}
		if tok.Token == "" {
			tok.Token = tok.AccessToken
		}
		if tok.Token == "" {
			return "", errors.New("the registry gave an empty token")
		}
		return "Bearer " + tok.Token, nil
	}
	return "", fmt.Errorf("the registry refused the request and asks for a login of an unknown kind: %q", challenge)
}

// parseChallenge splits a WWW-Authenticate header such as
// `Bearer realm="https://auth.example.com/token",service="registry"`.
func parseChallenge(h string) (string, map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	params := map[string]string{}
	for rest != "" {
		rest = strings.TrimLeft(rest, " ,")
		key, after, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		key = strings.ToLower(strings.TrimSpace(key))
		var val string
		if strings.HasPrefix(after, `"`) {
			end := strings.Index(after[1:], `"`)
			if end < 0 {
				val, rest = after[1:], ""
			} else {
				val, rest = after[1:1+end], after[2+end:]
			}
		} else {
			val, rest, _ = strings.Cut(after, ",")
		}
		params[key] = val
	}
	return scheme, params
}

func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// failure turns an answer the caller did not want into an error.
func failure(what string, resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return fmt.Errorf("%s: the registry answered %s: %s", what, resp.Status, strings.TrimSpace(string(msg)))
}

// HasBlob reports whether the repository has the blob.
func (c *Client) HasBlob(ctx context.Context, repo, digest string) (bool, error) {
	resp, err := c.do(ctx, repo, http.MethodHead, c.url("/v2/"+repo+"/blobs/"+digest), nil, nil)
	if err != nil {
		return false, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		drain(resp)
		return true, nil
	case http.StatusNotFound:
		drain(resp)
		return false, nil
	}
	return false, failure("looking for a blob", resp)
}

// PushBlob uploads a blob of size bytes, in one piece. The registry checks
// it against its digest.
func (c *Client) PushBlob(ctx context.Context, repo, digest string, size int64, r io.Reader) error {
	// The upload is opened first: a request without a body can be sent
	// again after a login, and the blob then goes up logged in.
	resp, err := c.do(ctx, repo, http.MethodPost, c.url("/v2/"+repo+"/blobs/uploads/"), nil, []byte{})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusAccepted {
		return failure("starting an upload", resp)
	}
	loc := resp.Header.Get("Location")
	drain(resp)
	if loc == "" {
		return errors.New("the registry started an upload and gave no address for it")
	}
	target, err := c.Endpoint.Parse(loc)
	if err != nil {
		return fmt.Errorf("the address of the upload: %w", err)
	}
	q := target.Query()
	q.Set("digest", digest)
	target.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), r)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	c.mu.Lock()
	if auth := c.auth[repo]; auth != "" {
		req.Header.Set("Authorization", auth)
	}
	c.mu.Unlock()
	if resp, err = c.client().Do(req); err != nil {
		return fmt.Errorf("uploading %s: %w", digest, err)
	}
	if resp.StatusCode != http.StatusCreated {
		return failure("uploading "+digest, resp)
	}
	drain(resp)
	return nil
}

// PutManifest stores a manifest under a tag and returns its digest.
func (c *Client) PutManifest(ctx context.Context, repo, tag, mediaType string, body []byte) (string, error) {
	h := http.Header{"Content-Type": {mediaType}}
	resp, err := c.do(ctx, repo, http.MethodPut, c.url("/v2/"+repo+"/manifests/"+tag), h, body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusCreated {
		return "", failure("storing the manifest "+repo+":"+tag, resp)
	}
	drain(resp)
	return Digest(body), nil
}

// ManifestDigest returns the digest of the manifest a tag or digest names,
// and ErrNotFound if there is none.
func (c *Client) ManifestDigest(ctx context.Context, repo, ref string, accept ...string) (string, error) {
	h := http.Header{"Accept": accept}
	resp, err := c.do(ctx, repo, http.MethodHead, c.url("/v2/"+repo+"/manifests/"+ref), h, nil)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", failure("looking for the manifest "+repo+":"+ref, resp)
	}
	drain(resp)
	d := resp.Header.Get("Docker-Content-Digest")
	if d == "" {
		return "", fmt.Errorf("the registry gave no digest of the manifest %s:%s", repo, ref)
	}
	return d, nil
}

// DeleteManifest deletes a manifest, and with it each tag that names it. A
// manifest that is not there is no error.
func (c *Client) DeleteManifest(ctx context.Context, repo, digest string) error {
	resp, err := c.do(ctx, repo, http.MethodDelete, c.url("/v2/"+repo+"/manifests/"+digest), nil, nil)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusOK, http.StatusNotFound:
		drain(resp)
		return nil
	}
	return failure("deleting the manifest "+repo+"@"+digest, resp)
}

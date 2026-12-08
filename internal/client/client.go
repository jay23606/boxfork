// Package client talks to an boxfork daemon over its HTTP API. The CLI and
// the MCP server are built on it.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"boxfork/internal/api"
	"boxfork/internal/gpu"
	"boxfork/internal/sandbox"
	"boxfork/internal/tools"
)

// DefaultURL is where a daemon started with no flags listens.
const DefaultURL = "http://127.0.0.1:7070"

// Client is a connection to one daemon.
type Client struct {
	URL  string
	Key  string
	HTTP *http.Client

	// upgrade is HTTP for the one request that becomes a terminal session.
	// New makes it, so that every session of this client shares one pool of
	// connections as the other calls do. A Client that was not made by New
	// gets one for each session.
	upgrade *http.Client
}

// upgrading is HTTP for a request that upgrades the connection.
func (c *Client) upgrading() *http.Client {
	if c.upgrade != nil {
		return c.upgrade
	}
	return upgradeHTTP(c.HTTP)
}

// upgradeHTTP makes HTTP for a request that upgrades the connection. HTTP/2
// carries no upgrade of a connection: its own code refuses the header
// before the request goes out, and a daemon that serves TLS offers HTTP/2.
// So that one request goes over HTTP/1.1, and every other call of the same
// client keeps whatever it negotiates.
func upgradeHTTP(hc *http.Client) *http.Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	tr, ok := hc.Transport.(*http.Transport)
	if !ok {
		if hc.Transport != nil {
			// A transport of somebody else's: whoever set it decides what
			// it speaks.
			return hc
		}
		tr = http.DefaultTransport.(*http.Transport)
	}
	up := tr.Clone()
	// Both of these turn HTTP/2 off: the documented way is a TLSNextProto
	// that is not nil, and the list of protocols the handshake offers must
	// not name it either.
	up.ForceAttemptHTTP2 = false
	up.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	conf := up.TLSClientConfig
	if conf == nil {
		conf = &tls.Config{}
	} else {
		conf = conf.Clone()
	}
	conf.NextProtos = []string{"http/1.1"}
	up.TLSClientConfig = conf
	// No timeout of its own: a session lasts as long as the person at the
	// terminal does.
	return &http.Client{Transport: up, CheckRedirect: hc.CheckRedirect}
}

// Error is an error the daemon answered with.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// ErrorCode is the API's name for the kind of failure, such as "too_large".
func (e *Error) ErrorCode() string { return e.Code }

// NotFound reports whether the daemon said the thing does not exist.
func (e *Error) NotFound() bool { return e.Status == http.StatusNotFound }

// IsNotFound reports whether err says the sandbox or snapshot does not exist.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.NotFound()
}

// DefaultDataDir is where a daemon run by this user keeps its key.
func DefaultDataDir() string {
	if d := os.Getenv("BOXFORK_DATA_DIR"); d != "" {
		return d
	}
	if os.Geteuid() == 0 {
		return "/var/lib/boxfork"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".boxfork"
	}
	return filepath.Join(home, ".boxfork")
}

func isLocal(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// New makes a client. An empty address falls back to $BOXFORK_URL and then
// to a daemon on this machine; an empty key to $BOXFORK_API_KEY and then,
// for a daemon on this machine, to the key file that daemon wrote.
func New(addr, key string) (*Client, error) {
	if addr == "" {
		addr = os.Getenv("BOXFORK_URL")
	}
	if addr == "" {
		addr = DefaultURL
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("%q is not a daemon address; it should look like %s", addr, DefaultURL)
	}
	addr = strings.TrimRight(addr, "/")
	if key == "" {
		key = os.Getenv("BOXFORK_API_KEY")
	}
	if key == "" && isLocal(addr) {
		path := filepath.Join(DefaultDataDir(), "api-key")
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			key = strings.TrimSpace(string(b))
		case !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("reading the API key: %w", err)
		}
	}
	if key == "" {
		return nil, errors.New("no API key: set BOXFORK_API_KEY, or pass --key (the daemon keeps its key in the api-key file of its data directory)")
	}
	hc := &http.Client{CheckRedirect: noRedirect}
	if pin := os.Getenv(PinEnv); pin != "" {
		conf, err := pinned(pin)
		if err != nil {
			return nil, err
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = conf
		hc.Transport = tr
	}
	return &Client{URL: addr, Key: key, HTTP: hc, upgrade: upgradeHTTP(hc)}, nil
}

// PinEnv names a certificate file. With it set, a daemon reached over HTTPS
// is trusted when it presents exactly that certificate, under whatever name
// it was reached by, and not otherwise. It is how a daemon is asked on its
// own machine, at 127.0.0.1, although its certificate is for its public
// name: the installer does that to see the service really answers over
// HTTPS.
const PinEnv = "BOXFORK_PIN_CERT"

func pinned(file string) (*tls.Config, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("reading the certificate named in %s: %w", PinEnv, err)
	}
	// The first certificate in the file is the server's own; any after it
	// are its chain.
	var want []byte
	for block, rest := pem.Decode(raw); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == "CERTIFICATE" {
			want = block.Bytes
			break
		}
	}
	if want == nil {
		return nil, fmt.Errorf("%s holds no certificate (%s)", file, PinEnv)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The usual check, of the name and the chain, is replaced by a
		// stricter one below: this certificate and no other.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, want) {
				return fmt.Errorf("the daemon's certificate is not the one in %s", file)
			}
			return nil
		},
	}, nil
}

// The daemon never redirects. Whatever does is not the daemon, and following
// it would hand the API key to wherever it points.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (c *Client) request(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	u := c.URL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the boxfork daemon at %s could not be reached (%w); is \"boxfork serve\" running?", c.URL, unwrapURL(err))
	}
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		res.Body.Close()
		return nil, &Error{Status: res.StatusCode, Code: "http_error", Message: fmt.Sprintf(
			"%s answered with a redirect to %q, which the boxfork daemon never does; it was not followed, so that the API key goes nowhere else. Check the address.",
			c.URL, res.Header.Get("Location"))}
	}
	if res.StatusCode >= 400 {
		defer res.Body.Close()
		return nil, answerErr(res)
	}
	return res, nil
}

// answerErr reads the daemon's error body. An answer that is not one of
// those still becomes an Error, so a caller always gets a code.
func answerErr(res *http.Response) *Error {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Error.Message == "" {
		e.Error.Code, e.Error.Message = "http_error", fmt.Sprintf("the daemon answered %s", res.Status)
	}
	return &Error{Status: res.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
}

func unwrapURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// call sends in as JSON, if it is not nil, and reads the answer into out, if
// that is not nil.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		raw, ok := in.(json.RawMessage)
		if !ok {
			var err error
			if raw, err = json.Marshal(in); err != nil {
				return err
			}
		}
		body, contentType = bytes.NewReader(raw), "application/json"
	}
	res, err := c.request(ctx, method, path, query, body, contentType)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		io.Copy(io.Discard, res.Body)
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return fmt.Errorf("the daemon's answer could not be read: %w", err)
	}
	return nil
}

func (c *Client) Info(ctx context.Context) (api.Info, error) {
	var out api.Info
	return out, c.call(ctx, "GET", "/v1/info", nil, nil, &out)
}

func (c *Client) GPUs(ctx context.Context) ([]gpu.Status, error) {
	var out struct {
		GPUs []gpu.Status `json:"gpus"`
	}
	return out.GPUs, c.call(ctx, "GET", "/v1/gpus", nil, nil, &out)
}

// CreateOptions describes a sandbox to start. The zero value starts one from
// the host's default image with its default timeout.
type CreateOptions struct {
	Image          string            `json:"image,omitempty"`
	Snapshot       string            `json:"snapshot,omitempty"`
	CPUs           float64           `json:"cpus,omitempty"`
	MemoryMB       int               `json:"memory_mb,omitempty"`
	GPU            int               `json:"gpu,omitempty"`
	TimeoutSeconds *float64          `json:"timeout_seconds,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Network        *bool             `json:"network,omitempty"`
	// SuspendAfterSeconds is how long the sandbox may sit idle before it is
	// suspended: 0 never; nil, the host's default.
	SuspendAfterSeconds *float64 `json:"suspend_after_seconds,omitempty"`
	// Volumes are volumes to mount, which must exist.
	Volumes []sandbox.Mount `json:"volumes,omitempty"`
	// Placement, through a control service, is the labels of the cluster to
	// start it in, such as {"region": "eu-west-1"}. A daemon ignores it.
	Placement map[string]string `json:"placement,omitempty"`
}

func (c *Client) Create(ctx context.Context, opts CreateOptions) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", "/v1/sandboxes", nil, opts, &out)
}

func (c *Client) List(ctx context.Context) ([]sandbox.Sandbox, error) {
	var out struct {
		Sandboxes []sandbox.Sandbox `json:"sandboxes"`
	}
	return out.Sandboxes, c.call(ctx, "GET", "/v1/sandboxes", nil, nil, &out)
}

func sb(id string) string { return "/v1/sandboxes/" + url.PathEscape(id) }

func (c *Client) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "GET", sb(id), nil, nil, &out)
}

func (c *Client) Kill(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", sb(id), nil, nil, nil)
}

func (c *Client) Pause(ctx context.Context, id string) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", sb(id)+"/pause", nil, nil, &out)
}

func (c *Client) Resume(ctx context.Context, id string) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", sb(id)+"/resume", nil, nil, &out)
}

// SetTimeout makes the sandbox expire d from now; zero means never.
func (c *Client) SetTimeout(ctx context.Context, id string, d time.Duration) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", sb(id)+"/timeout", nil, map[string]float64{"timeout_seconds": d.Seconds()}, &out)
}

// ExecOptions describes a command. Cmd runs under sh -c; Argv runs as is.
type ExecOptions struct {
	Cmd            string            `json:"cmd,omitempty"`
	Argv           []string          `json:"argv,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSeconds float64           `json:"timeout_seconds,omitempty"`
	// Stdin is sent to the command as its input. StdinBytes is the same for
	// input that is not text; give one or the other.
	Stdin      *string `json:"stdin,omitempty"`
	StdinBytes []byte  `json:"stdin_base64,omitempty"`
	Stream     bool    `json:"stream,omitempty"`
}

// Exec runs a command and returns once it has ended.
func (c *Client) Exec(ctx context.Context, id string, opts ExecOptions) (sandbox.Result, error) {
	opts.Stream = false
	var out sandbox.Result
	return out, c.call(ctx, "POST", sb(id)+"/exec", nil, opts, &out)
}

// Event is one step of a streamed command: "started", "stdout", "stderr",
// "exit" or "error".
type Event struct {
	Type     string `json:"type"`
	PID      int    `json:"pid"`
	Data     []byte `json:"data"`
	ExitCode *int   `json:"exit_code"`
	Signal   string `json:"signal"`
	TimedOut bool   `json:"timed_out"`
	Error    string `json:"error"`
	Message  string `json:"message"`
	// Code is the API's error code of an "error" event, where it has one.
	Code string `json:"code"`
}

// ErrCutShort means a streamed command's connection ended before the
// command's exit was reported.
var ErrCutShort = errors.New("the connection ended before the command did; whether it finished is not known")

// ExecStream runs a command, calling on for each event as it happens, and
// returns the exit event.
func (c *Client) ExecStream(ctx context.Context, id string, opts ExecOptions, on func(Event)) (Event, error) {
	opts.Stream = true
	raw, err := json.Marshal(opts)
	if err != nil {
		return Event{}, err
	}
	res, err := c.request(ctx, "POST", sb(id)+"/exec", nil, bytes.NewReader(raw), "application/json")
	if err != nil {
		return Event{}, err
	}
	defer res.Body.Close()
	r := bufio.NewReaderSize(res.Body, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var ev Event
			if jerr := json.Unmarshal(line, &ev); jerr != nil {
				return Event{}, fmt.Errorf("the daemon's answer could not be read: %w", jerr)
			}
			switch ev.Type {
			case "exit":
				return ev, nil
			case "error":
				if ev.Code != "" {
					// The status line said 200; the code says what happened.
					return Event{}, &Error{Status: res.StatusCode, Code: ev.Code, Message: ev.Message}
				}
				return Event{}, errors.New(ev.Message)
			}
			if on != nil {
				on(ev)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return Event{}, ctx.Err()
			}
			return Event{}, ErrCutShort
		}
	}
}

func (c *Client) Snapshot(ctx context.Context, id string, metadata map[string]string) (sandbox.Snapshot, error) {
	var out sandbox.Snapshot
	return out, c.call(ctx, "POST", sb(id)+"/snapshot", nil, map[string]any{"metadata": metadata}, &out)
}

// ForkOptions describes copies to make. GPU nil gives each copy as many GPUs
// as the original has.
type ForkOptions struct {
	Count          int               `json:"count,omitempty"`
	TimeoutSeconds *float64          `json:"timeout_seconds,omitempty"`
	GPU            *int              `json:"gpu,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

func (c *Client) Fork(ctx context.Context, id string, opts ForkOptions) (sandbox.Fork, error) {
	var out sandbox.Fork
	return out, c.call(ctx, "POST", sb(id)+"/fork", nil, opts, &out)
}

// ResetOptions describes a reset: the snapshot whose files the sandbox
// gets, and environment variables for its new container.
type ResetOptions struct {
	Snapshot string            `json:"snapshot"`
	Env      map[string]string `json:"env,omitempty"`
}

// Reset gives a sandbox the files of a snapshot under the same id.
func (c *Client) Reset(ctx context.Context, id string, opts ResetOptions) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", sb(id)+"/reset", nil, opts, &out)
}

func (c *Client) ListSnapshots(ctx context.Context) ([]sandbox.Snapshot, error) {
	var out struct {
		Snapshots []sandbox.Snapshot `json:"snapshots"`
	}
	return out.Snapshots, c.call(ctx, "GET", "/v1/snapshots", nil, nil, &out)
}

func (c *Client) DeleteSnapshot(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/v1/snapshots/"+url.PathEscape(id), nil, nil, nil)
}

// CreateVolume makes an empty volume: storage that outlives the sandboxes
// that mount it.
func (c *Client) CreateVolume(ctx context.Context, name string) (sandbox.Volume, error) {
	var out sandbox.Volume
	return out, c.call(ctx, "POST", "/v1/volumes", nil, map[string]string{"name": name}, &out)
}

func (c *Client) ListVolumes(ctx context.Context) ([]sandbox.Volume, error) {
	var out struct {
		Volumes []sandbox.Volume `json:"volumes"`
	}
	return out.Volumes, c.call(ctx, "GET", "/v1/volumes", nil, nil, &out)
}

// DeleteVolume deletes a volume and what is in it. The daemon refuses while
// a sandbox has it mounted.
func (c *Client) DeleteVolume(ctx context.Context, name string) error {
	return c.call(ctx, "DELETE", "/v1/volumes/"+url.PathEscape(name), nil, nil, nil)
}

// PoolOptions describe a pool of sandboxes kept ready. A pool is known by
// what its sandboxes start from and by their shape.
type PoolOptions struct {
	Image    string  `json:"image,omitempty"`
	Snapshot string  `json:"snapshot,omitempty"`
	Size     int     `json:"size"`
	CPUs     float64 `json:"cpus,omitempty"`
	MemoryMB int     `json:"memory_mb,omitempty"`
	Network  *bool   `json:"network,omitempty"`
	// Placement is as for CreateOptions.
	Placement map[string]string `json:"placement,omitempty"`
}

// SetPool makes a pool, or changes the size of the one that exists for the
// same start and shape. The daemon starts the sandboxes in the background.
func (c *Client) SetPool(ctx context.Context, o PoolOptions) (sandbox.Pool, error) {
	var out sandbox.Pool
	return out, c.call(ctx, "POST", "/v1/pools", nil, o, &out)
}

func (c *Client) ListPools(ctx context.Context) ([]sandbox.Pool, error) {
	var out struct {
		Pools []sandbox.Pool `json:"pools"`
	}
	return out.Pools, c.call(ctx, "GET", "/v1/pools", nil, nil, &out)
}

func (c *Client) GetPool(ctx context.Context, id string) (sandbox.Pool, error) {
	var out sandbox.Pool
	return out, c.call(ctx, "GET", "/v1/pools/"+url.PathEscape(id), nil, nil, &out)
}

// DeletePool deletes a pool and the sandboxes waiting in it. Sandboxes that
// were handed out from it stay.
func (c *Client) DeletePool(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/v1/pools/"+url.PathEscape(id), nil, nil, nil)
}

// File is a file of a sandbox, being downloaded.
type File struct {
	io.ReadCloser
	// Size is how many bytes the file has. A read that ends sooner means
	// the download was cut short.
	Size int64
	// Mode is the file's permission bits, or zero if the daemon did not say.
	Mode uint32
}

// ReadFile opens a file of a sandbox. The caller closes it.
func (c *Client) ReadFile(ctx context.Context, id, path string) (*File, error) {
	res, err := c.request(ctx, "GET", sb(id)+"/files", url.Values{"path": {path}}, nil, "")
	if err != nil {
		return nil, err
	}
	f := &File{ReadCloser: res.Body, Size: res.ContentLength}
	if mode, err := strconv.ParseUint(res.Header.Get(api.ModeHeader), 8, 32); err == nil {
		f.Mode = uint32(mode) & 0o777
	}
	return f, nil
}

// WriteFile creates or replaces a file. mode is permission bits such as
// 0o644; zero leaves the choice to the daemon.
func (c *Client) WriteFile(ctx context.Context, id, path string, mode uint32, body io.Reader) (int64, error) {
	q := url.Values{"path": {path}}
	if mode != 0 {
		q.Set("mode", fmt.Sprintf("%o", mode))
	}
	res, err := c.request(ctx, "PUT", sb(id)+"/files", q, body, "application/octet-stream")
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	var out struct {
		Size int64 `json:"size"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("the daemon's answer could not be read: %w", err)
	}
	return out.Size, nil
}

// Entry is a file or directory in a sandbox.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Type    string    `json:"type"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"mtime"`
}

func (c *Client) ListDir(ctx context.Context, id, path string) ([]Entry, error) {
	var out struct {
		Entries []Entry `json:"entries"`
	}
	return out.Entries, c.call(ctx, "GET", sb(id)+"/files/list", url.Values{"path": {path}}, nil, &out)
}

// Stat is one entry of a sandbox, by its path. A link is not followed: the
// answer is of the link itself.
func (c *Client) Stat(ctx context.Context, id, path string) (Entry, error) {
	var out Entry
	return out, c.call(ctx, "GET", sb(id)+"/files/stat", url.Values{"path": {path}}, nil, &out)
}

// Mkdir makes a directory of a sandbox, with the directories above it.
func (c *Client) Mkdir(ctx context.Context, id, path string) error {
	return c.call(ctx, "POST", sb(id)+"/files/mkdir", nil, map[string]string{"path": path}, nil)
}

func (c *Client) Remove(ctx context.Context, id, path string) error {
	return c.call(ctx, "DELETE", sb(id)+"/files", url.Values{"path": {path}}, nil, nil)
}

// CallTool carries out one tool call. A call that did not do what was asked
// is a Result with IsError set, not an error.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (tools.Result, error) {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	var out tools.Result
	return out, c.call(ctx, "POST", "/v1/tools/"+url.PathEscape(name), nil, args, &out)
}

package engine

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultDockerHost is used when neither a flag nor DOCKER_HOST names one.
const DefaultDockerHost = "unix:///var/run/docker.sock"

// Docker talks to a Docker Engine API endpoint. Podman and other engines that
// serve the same API work too. It uses only the standard library: the daemon
// stays one small binary.
type Docker struct {
	network, address string
	http             *http.Client
}

// NewDocker connects to host, which is "unix:///path" or "tcp://host:port".
// An empty host means DOCKER_HOST, then the default socket.
func NewDocker(host string) (*Docker, error) {
	if host == "" {
		host = os.Getenv("DOCKER_HOST")
	}
	if host == "" {
		host = DefaultDockerHost
	}
	d := &Docker{}
	switch {
	case strings.HasPrefix(host, "unix://"):
		d.network, d.address = "unix", strings.TrimPrefix(host, "unix://")
	case strings.HasPrefix(host, "tcp://"):
		d.network, d.address = "tcp", strings.TrimPrefix(host, "tcp://")
	default:
		return nil, fmt.Errorf("unsupported engine address %q: use unix:///path or tcp://host:port", host)
	}
	d.http = &http.Client{Transport: &http.Transport{
		DialContext:         func(ctx context.Context, _, _ string) (net.Conn, error) { return d.dial(ctx) },
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
	}}
	return d, nil
}

func (d *Docker) dial(ctx context.Context) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, d.network, d.address)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the container engine at %s: %w", d.address, err)
	}
	return conn, nil
}

// APIError is an error response from the engine.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return "container engine: " + e.Message }

func (e *APIError) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.Status == http.StatusNotFound
	case ErrInUse:
		return e.Status == http.StatusConflict
	}
	return false
}

func apiError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var parsed struct {
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		msg = parsed.Message
	}
	if msg == "" {
		msg = resp.Status
	}
	return &APIError{Status: resp.StatusCode, Message: msg}
}

func (d *Docker) do(ctx context.Context, method, p string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	u := "http://engine" + p
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, apiError(resp)
	}
	return resp, nil
}

// call sends in as JSON and decodes the reply into out; either may be nil.
func (d *Docker) call(ctx context.Context, method, p string, query url.Values, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(b), "application/json"
	}
	resp, err := d.do(ctx, method, p, query, body, contentType)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (d *Docker) Info(ctx context.Context) (Info, error) {
	var raw struct {
		Name              string
		ServerVersion     string
		Architecture      string
		OSType            string
		DefaultRuntime    string
		Runtimes          map[string]json.RawMessage
		DiscoveredDevices []struct{ Source, ID string }
	}
	if err := d.call(ctx, "GET", "/info", nil, nil, &raw); err != nil {
		return Info{}, err
	}
	info := Info{
		Name: raw.Name, Version: raw.ServerVersion, Arch: raw.Architecture,
		OS: raw.OSType, DefaultRuntime: raw.DefaultRuntime,
	}
	for name := range raw.Runtimes {
		info.Runtimes = append(info.Runtimes, name)
	}
	sort.Strings(info.Runtimes)
	// Podman answers the same API; which one this is matters to a person
	// reading the daemon's status, not to how it is driven.
	info.Product = "docker"
	var ver struct{ Components []struct{ Name string } }
	if err := d.call(ctx, "GET", "/version", nil, nil, &ver); err == nil {
		for _, c := range ver.Components {
			if strings.Contains(strings.ToLower(c.Name), "podman") {
				info.Product = "podman"
			}
		}
	}
	for _, dev := range raw.DiscoveredDevices {
		if dev.Source == "cdi" {
			info.CDIDevices = append(info.CDIDevices, dev.ID)
		}
	}
	return info, nil
}

// splitRef separates an image reference into the name and the tag or digest
// the pull API wants as two parameters.
func splitRef(ref string) (name, tag string) {
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:]
	}
	return ref, "latest"
}

func (d *Docker) inspectImage(ctx context.Context, ref string) (Image, error) {
	var raw struct {
		Id, Architecture, Os string
		Config               struct{ Volumes map[string]struct{} }
		RootFS               struct{ Layers []string }
	}
	if err := d.call(ctx, "GET", "/images/"+ref+"/json", nil, nil, &raw); err != nil {
		return Image{}, err
	}
	img := Image{ID: raw.Id, Arch: raw.Architecture, OS: raw.Os, Layers: len(raw.RootFS.Layers)}
	for path := range raw.Config.Volumes {
		img.Volumes = append(img.Volumes, path)
	}
	sort.Strings(img.Volumes)
	return img, nil
}

func (d *Docker) LocalImage(ctx context.Context, ref string) (Image, error) {
	return d.inspectImage(ctx, ref)
}

func (d *Docker) EnsureImage(ctx context.Context, ref string) (Image, error) {
	img, err := d.inspectImage(ctx, ref)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return img, err
	}
	name, tag := splitRef(ref)
	// The tag is always sent: without it the engine pulls every tag.
	resp, err := d.do(ctx, "POST", "/images/create", url.Values{"fromImage": {name}, "tag": {tag}}, nil, "")
	if err != nil {
		return Image{}, fmt.Errorf("pulling %s: %w", ref, err)
	}
	defer resp.Body.Close()
	// The pull reports progress as a stream of JSON objects, and a failure
	// part-way through arrives as one of them, after a 200 status.
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return Image{}, fmt.Errorf("pulling %s: %w", ref, err)
		}
		if msg.Error != "" {
			return Image{}, fmt.Errorf("pulling %s: %s", ref, msg.Error)
		}
	}
	return d.inspectImage(ctx, ref)
}

// iccOption is the bridge setting that decides whether containers on one
// network can reach each other.
const iccOption = "com.docker.network.bridge.enable_icc"

func (d *Docker) EnsureNetwork(ctx context.Context, name string) (bool, error) {
	isolated, err := d.networkIsolated(ctx, name)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return isolated, err
	}
	err = d.call(ctx, "POST", "/networks/create", nil, map[string]any{
		"Name":   name,
		"Driver": "bridge",
		// Sandboxes reach the internet but not each other.
		"Options": map[string]string{iccOption: "false"},
		"Labels":  map[string]string{"boxfork.managed": "true"},
	}, nil)
	var api *APIError
	if err != nil && !(errors.As(err, &api) && api.Status == http.StatusConflict) {
		return false, err
	}
	// A conflict means another daemon created it first. Either way, what the
	// engine kept is what counts.
	return d.networkIsolated(ctx, name)
}

func (d *Docker) NetworkSubnets(ctx context.Context, name string) ([]string, error) {
	var raw struct {
		IPAM struct {
			Config []struct{ Subnet string }
		}
	}
	if err := d.call(ctx, "GET", "/networks/"+url.PathEscape(name), nil, nil, &raw); err != nil {
		return nil, err
	}
	var out []string
	for _, c := range raw.IPAM.Config {
		if c.Subnet != "" {
			out = append(out, c.Subnet)
		}
	}
	return out, nil
}

// Remote reports whether the engine is on another machine, with another
// machine's firewall: it is reached over the network, and not at an address
// of this machine's own.
func (d *Docker) Remote() bool {
	if d.network != "tcp" {
		return false
	}
	host, _, err := net.SplitHostPort(d.address)
	if err != nil {
		host = d.address
	}
	if host == "localhost" {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err != nil || !ip.IsLoopback()
}

func (d *Docker) networkIsolated(ctx context.Context, name string) (bool, error) {
	var raw struct{ Options map[string]string }
	if err := d.call(ctx, "GET", "/networks/"+name, nil, nil, &raw); err != nil {
		return false, err
	}
	return raw.Options[iccOption] == "false", nil
}

func (d *Docker) Create(ctx context.Context, spec CreateSpec) (string, error) {
	env := make([]string, 0, len(spec.Env))
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)

	host := map[string]any{
		// A process in the sandbox cannot gain privileges it did not start with.
		"SecurityOpt": []string{"no-new-privileges"},
		// Raw sockets allow spoofing on the shared bridge; device nodes and
		// audit records are nothing a sandbox needs to create.
		"CapDrop": []string{"NET_RAW", "MKNOD", "AUDIT_WRITE"},
	}
	if spec.CPUs > 0 {
		host["NanoCpus"] = int64(spec.CPUs * 1e9)
	}
	if spec.MemoryMB > 0 {
		host["Memory"] = int64(spec.MemoryMB) << 20
		host["MemorySwap"] = int64(spec.MemoryMB) << 20 // no swap on top
	}
	if spec.ShmMB > 0 {
		host["ShmSize"] = int64(spec.ShmMB) << 20
	}
	if spec.PidsLimit > 0 {
		host["PidsLimit"] = spec.PidsLimit
	}
	if spec.Runtime != "" {
		host["Runtime"] = spec.Runtime
	}
	if spec.Network != "" {
		host["NetworkMode"] = spec.Network
	}
	if len(spec.Mounts) > 0 {
		mounts := make([]any, len(spec.Mounts))
		for i, m := range spec.Mounts {
			mounts[i] = map[string]any{
				// "volume", never "bind": the source is a volume's name and
				// cannot reach a path on the host.
				"Type": "volume", "Source": m.Volume, "Target": m.Path, "ReadOnly": m.ReadOnly,
				// What the image has at the path is not copied into the
				// volume: a volume holds what was written to it and no more.
				"VolumeOptions": map[string]any{"NoCopy": true},
			}
		}
		host["Mounts"] = mounts
	}
	if spec.GPU != nil {
		req := map[string]any{"Driver": spec.GPU.Driver, "DeviceIDs": spec.GPU.DeviceIDs}
		if spec.GPU.Driver != "cdi" {
			req["Capabilities"] = [][]string{{"gpu"}}
		}
		host["DeviceRequests"] = []any{req}
	}

	body := map[string]any{
		"Image":      spec.Image,
		"Entrypoint": spec.Entrypoint,
		"Cmd":        []string{},
		"Env":        env,
		"Labels":     spec.Labels,
		"HostConfig": host,
	}
	var out struct{ Id string }
	query := url.Values{}
	if spec.Name != "" {
		query.Set("name", spec.Name)
	}
	if err := d.call(ctx, "POST", "/containers/create", query, body, &out); err != nil {
		return "", err
	}
	return out.Id, nil
}

func (d *Docker) CopyIn(ctx context.Context, id string, files []File) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, f := range files {
		name := strings.TrimPrefix(path.Clean(f.Path), "/")
		// Parent directories go in first, each once.
		var parents []string
		for dir := path.Dir(name); dir != "." && dir != "/"; dir = path.Dir(dir) {
			parents = append([]string{dir}, parents...)
		}
		for _, dir := range parents {
			if dirs[dir] {
				continue
			}
			dirs[dir] = true
			if err := tw.WriteHeader(&tar.Header{Name: dir + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				return err
			}
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: f.Mode, Size: int64(len(f.Data))}); err != nil {
			return err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	resp, err := d.do(ctx, "PUT", "/containers/"+id+"/archive", url.Values{"path": {"/"}}, &buf, "application/x-tar")
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (d *Docker) Start(ctx context.Context, id string) error {
	return d.call(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil)
}

func (d *Docker) Remove(ctx context.Context, id string) error {
	err := d.call(ctx, "DELETE", "/containers/"+id, url.Values{"force": {"true"}, "v": {"true"}}, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (d *Docker) Kill(ctx context.Context, id string) error {
	return d.call(ctx, "POST", "/containers/"+id+"/kill", url.Values{"signal": {"KILL"}}, nil, nil)
}

var _ Killer = (*Docker)(nil)

func (d *Docker) Pause(ctx context.Context, id string) error {
	return d.call(ctx, "POST", "/containers/"+id+"/pause", nil, nil, nil)
}

func (d *Docker) Unpause(ctx context.Context, id string) error {
	return d.call(ctx, "POST", "/containers/"+id+"/unpause", nil, nil, nil)
}

func (d *Docker) Inspect(ctx context.Context, id string) (Container, error) {
	var raw struct {
		Id, Name string
		Config   struct {
			Labels     map[string]string
			WorkingDir string
		}
		HostConfig struct{ Runtime string }
		State      struct {
			Running, Paused, OOMKilled bool
			ExitCode                   int
		}
	}
	if err := d.call(ctx, "GET", "/containers/"+id+"/json", nil, nil, &raw); err != nil {
		return Container{}, err
	}
	// An image that names no working directory starts its processes in /.
	workDir := raw.Config.WorkingDir
	if workDir == "" {
		workDir = "/"
	}
	return Container{
		ID: raw.Id, Name: strings.TrimPrefix(raw.Name, "/"), Labels: raw.Config.Labels,
		Running: raw.State.Running, Paused: raw.State.Paused,
		OOMKilled: raw.State.OOMKilled, ExitCode: raw.State.ExitCode,
		Runtime: raw.HostConfig.Runtime, WorkDir: workDir,
	}, nil
}

func (d *Docker) List(ctx context.Context, label string) ([]Container, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {label}})
	var raw []struct {
		Id     string
		Names  []string
		Labels map[string]string
		State  string
	}
	err := d.call(ctx, "GET", "/containers/json", url.Values{"all": {"true"}, "filters": {string(filters)}}, nil, &raw)
	if err != nil {
		return nil, err
	}
	key, val, _ := strings.Cut(label, "=")
	out := make([]Container, 0, len(raw))
	for _, c := range raw {
		// Callers remove what this returns, so the engine's filtering is not
		// taken on trust: an engine that ignored the filter would otherwise
		// hand over every container on the host.
		if got, ok := c.Labels[key]; !ok || got != val {
			continue
		}
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out = append(out, Container{
			ID: c.Id, Name: name, Labels: c.Labels,
			Running: c.State == "running" || c.State == "paused",
			Paused:  c.State == "paused",
		})
	}
	return out, nil
}

func (d *Docker) Commit(ctx context.Context, id, ref string) error {
	repo, tag := splitRef(ref)
	query := url.Values{"container": {id}, "repo": {repo}, "tag": {tag}, "pause": {"true"}}
	return d.call(ctx, "POST", "/commit", query, map[string]any{}, nil)
}

func (d *Docker) RemoveImage(ctx context.Context, ref string) error {
	err := d.call(ctx, "DELETE", "/images/"+ref, nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

type rawVolume struct {
	Name      string
	Labels    map[string]string
	CreatedAt string
}

func (v rawVolume) volume() Volume {
	// Engines write the time with or without fractions of a second.
	at, _ := time.Parse(time.RFC3339Nano, v.CreatedAt)
	return Volume{Name: v.Name, Labels: v.Labels, CreatedAt: at}
}

func (d *Docker) CreateVolume(ctx context.Context, name string, labels map[string]string) (Volume, error) {
	// The engine answers a create for a name it has with the volume that is
	// there, as if it had made it. So the name is looked up first; two
	// creates at once are kept apart by the caller.
	if _, err := d.Volume(ctx, name); err == nil {
		return Volume{}, ErrExists
	} else if !errors.Is(err, ErrNotFound) {
		return Volume{}, err
	}
	var raw rawVolume
	if err := d.call(ctx, "POST", "/volumes/create", nil, map[string]any{"Name": name, "Labels": labels}, &raw); err != nil {
		return Volume{}, err
	}
	return raw.volume(), nil
}

func (d *Docker) Volume(ctx context.Context, name string) (Volume, error) {
	var raw rawVolume
	if err := d.call(ctx, "GET", "/volumes/"+url.PathEscape(name), nil, nil, &raw); err != nil {
		return Volume{}, err
	}
	return raw.volume(), nil
}

func (d *Docker) Volumes(ctx context.Context, label string) ([]Volume, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {label}})
	var raw struct{ Volumes []rawVolume }
	if err := d.call(ctx, "GET", "/volumes", url.Values{"filters": {string(filters)}}, nil, &raw); err != nil {
		return nil, err
	}
	key, val, _ := strings.Cut(label, "=")
	out := make([]Volume, 0, len(raw.Volumes))
	for _, v := range raw.Volumes {
		// As in List: the engine's filtering is not taken on trust.
		if got, ok := v.Labels[key]; !ok || got != val {
			continue
		}
		out = append(out, v.volume())
	}
	return out, nil
}

func (d *Docker) RemoveVolume(ctx context.Context, name string) error {
	// The engine's "no such volume" is ErrNotFound and its "in use" is
	// ErrInUse, as APIError has it.
	return d.call(ctx, "DELETE", "/volumes/"+url.PathEscape(name), nil, nil, nil)
}

// Exec starts a process and takes over the connection for its stdio. ctx
// bounds only the setup: afterwards the stream lives until it is closed.
func (d *Docker) Exec(ctx context.Context, id string, spec ExecSpec) (*ExecStream, error) {
	execID, err := d.execCreate(ctx, id, spec, nil)
	if err != nil {
		return nil, err
	}
	conn, br, err := d.execStart(ctx, execID, `{"Detach":false,"Tty":false}`)
	if err != nil {
		return nil, err
	}
	dm := &demux{r: br}
	return &ExecStream{Stdin: conn, Stdout: dm, Stderr: dm.stderrText, Closer: conn}, nil
}

// ExecTTY starts a process on a terminal and takes over the connection for
// it. With a terminal the engine sends the bytes as they are, with no header
// to say which output they came from, so the stream is read raw.
func (d *Docker) ExecTTY(ctx context.Context, id string, spec ExecSpec, cols, rows uint16) (*ExecStream, error) {
	// The engine writes the size as the height and then the width.
	size := []uint16{rows, cols}
	execID, err := d.execCreate(ctx, id, spec, size)
	if err != nil {
		return nil, err
	}
	start, err := json.Marshal(map[string]any{"Detach": false, "Tty": true, "ConsoleSize": size})
	if err != nil {
		return nil, err
	}
	conn, br, err := d.execStart(ctx, execID, string(start))
	if err != nil {
		return nil, err
	}
	// The size in the exec is not enough. Docker under gVisor gave the
	// terminal no size at all from it: "stty size" in the sandbox said
	// "0 0". So the size is asked for again here, as the engine's own client
	// does right after it attaches. The exec can take a moment to run, and
	// the engine refuses a resize until it does, so this is asked again for
	// a short while.
	if err := d.resizeSoon(ctx, execID, cols, rows); err != nil {
		// The process is running on a terminal of the wrong size, and this
		// engine has no call that ends an exec. Closing the connection does
		// not end it either: the engine keeps the terminal open. So the
		// caller is told that it must end what started.
		conn.Close()
		return nil, fmt.Errorf("%w: %w", ErrSessionStarted, err)
	}
	return &ExecStream{
		Stdin: conn, Stdout: br,
		// A terminal joins the two outputs, so there is no stderr to keep.
		Stderr: func() string { return "" },
		Resize: func(ctx context.Context, cols, rows uint16) error {
			return d.execResize(ctx, execID, cols, rows)
		},
		Wait:   func(ctx context.Context) (int, error) { return d.execWait(ctx, execID) },
		Closer: conn,
	}, nil
}

// ExecPipes starts a process without a terminal and takes over the
// connection for its stdio. Without a terminal the engine puts the two
// outputs on one stream, with a header on each chunk that says which one it
// came from. The stream stays one stream here, and Next gives each chunk
// with the output it came from: a session carries the two apart, as the two
// of a program are, and one reader carries both.
func (d *Docker) ExecPipes(ctx context.Context, id string, spec ExecSpec) (*ExecStream, error) {
	execID, err := d.execCreate(ctx, id, spec, nil)
	if err != nil {
		return nil, err
	}
	conn, br, err := d.execStart(ctx, execID, `{"Detach":false,"Tty":false}`)
	if err != nil {
		return nil, err
	}
	out := &chunks{r: br}
	return &ExecStream{
		Stdin: conn,
		Next:  out.next,
		// Nothing is kept aside: the error output of a session goes to its
		// client as it comes.
		Stderr: func() string { return "" },
		EndInput: func() error {
			// Half of the connection, which the engine passes on as the end
			// of the process's input. The other half stays open: what the
			// process writes after that still comes back.
			cw, ok := conn.(interface{ CloseWrite() error })
			if !ok {
				return fmt.Errorf("the connection to the container engine (%s) cannot be closed one way, so a program cannot be told that its input ended", d.network)
			}
			return cw.CloseWrite()
		},
		Wait:   func(ctx context.Context) (int, error) { return d.execWait(ctx, execID) },
		Closer: conn,
	}, nil
}

// chunks reads the engine's multiplexed stream: an 8-byte header, and then
// a chunk of one of the two outputs. It gives one chunk at a time, in the
// order the engine sent them, so that one reader carries both outputs of a
// process.
type chunks struct {
	r *bufio.Reader
	// remain is what is left of the chunk being read, and stderr says which
	// output that chunk came from.
	remain int
	stderr bool
}

// next reads the next piece of a chunk into p. A read is never longer than
// the chunk it is in, so what it gives came from one output.
func (c *chunks) next(p []byte) (int, bool, error) {
	for c.remain == 0 {
		var h [8]byte
		if _, err := io.ReadFull(c.r, h[:]); err != nil {
			return 0, false, err
		}
		// The engine marks the output of the process with 1 and its error
		// output with 2.
		c.remain, c.stderr = int(binary.BigEndian.Uint32(h[4:])), h[0] != 1
	}
	if len(p) > c.remain {
		p = p[:c.remain]
	}
	n, err := c.r.Read(p)
	c.remain -= n
	if err == io.EOF && c.remain > 0 {
		// The stream ended with bytes of this chunk still owed, so the
		// connection to the engine broke. It is not the end of the program,
		// and a caller that took it for one would ask the engine for an exit
		// status and report it as the status the program chose.
		err = io.ErrUnexpectedEOF
	}
	return n, c.stderr, err
}

// execCreate makes an exec of a container and returns its id. size, when not
// nil, gives the process a terminal of that height and width: it is set here,
// before the process starts, so that the first thing the process draws
// already fits the terminal.
func (d *Docker) execCreate(ctx context.Context, id string, spec ExecSpec, size []uint16) (string, error) {
	body := map[string]any{
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": size != nil,
		"Cmd": spec.Argv, "Env": spec.Env, "User": spec.User, "WorkingDir": spec.WorkingDir,
	}
	if size != nil {
		body["ConsoleSize"] = size
	}
	var created struct{ Id string }
	if err := d.call(ctx, "POST", "/containers/"+id+"/exec", nil, body, &created); err != nil {
		return "", err
	}
	return created.Id, nil
}

// execStart starts an exec and hands back the connection the engine gave to
// its stdio. ctx bounds only the start.
func (d *Docker) execStart(ctx context.Context, execID, body string) (net.Conn, *bufio.Reader, error) {
	conn, err := d.dial(ctx)
	if err != nil {
		return nil, nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	} else {
		conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	req := "POST /exec/" + execID + "/start HTTP/1.1\r\n" +
		"Host: engine\r\n" +
		"Content-Type: application/json\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: tcp\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
	if err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("starting exec: %w", err)
	}
	// 101 is the upgrade; older engines answer 200 and then stream the same way.
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		err := apiError(resp)
		conn.Close()
		return nil, nil, err
	}
	conn.SetDeadline(time.Time{})
	return conn, br, nil
}

// resizeSoon sets the size of a terminal that has just started. It asks
// again until the engine takes it, because an exec is not running the
// instant it is started.
func (d *Docker) resizeSoon(ctx context.Context, execID string, cols, rows uint16) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		err := d.execResize(ctx, execID, cols, rows)
		if err == nil {
			return nil
		}
		// A process that has already ended has no terminal left to size, and
		// that is no failure: a short command is over before this is asked.
		if running, _, ierr := d.execState(ctx, execID); ierr == nil && !running {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("setting the size of the terminal: %w", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// execResize tells an exec's terminal its new size.
func (d *Docker) execResize(ctx context.Context, execID string, cols, rows uint16) error {
	q := url.Values{"h": {strconv.Itoa(int(rows))}, "w": {strconv.Itoa(int(cols))}}
	return d.call(ctx, "POST", "/exec/"+execID+"/resize", q, nil, nil)
}

// execState reports whether an exec's process still runs, and its exit code
// where it has one.
func (d *Docker) execState(ctx context.Context, execID string) (running bool, code *int, err error) {
	var raw struct {
		Running  bool
		ExitCode *int
	}
	if err := d.call(ctx, "GET", "/exec/"+execID+"/json", nil, nil, &raw); err != nil {
		return false, nil, err
	}
	return raw.Running, raw.ExitCode, nil
}

// execWait returns an exec's exit code. The stream of a terminal carries no
// exit status, so the engine is asked for it; it can still report the process
// as running for a moment after the stream ended.
func (d *Docker) execWait(ctx context.Context, execID string) (int, error) {
	for {
		running, code, err := d.execState(ctx, execID)
		if err != nil {
			return 0, err
		}
		if !running {
			if code == nil {
				return 0, fmt.Errorf("the container engine gave no exit status for exec %s", execID)
			}
			return *code, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// demux reads the engine's multiplexed stream: 8-byte headers, each followed
// by a chunk of stdout or stderr. Stdout is returned to the reader; stderr is
// kept, up to a limit, for error messages.
type demux struct {
	r      *bufio.Reader
	remain int

	mu     sync.Mutex
	stderr bytes.Buffer
}

const maxStderr = 16 << 10

func (d *demux) stderrText() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.TrimSpace(d.stderr.String())
}

func (d *demux) Read(p []byte) (int, error) {
	for d.remain == 0 {
		var h [8]byte
		if _, err := io.ReadFull(d.r, h[:]); err != nil {
			return 0, err
		}
		n := int(binary.BigEndian.Uint32(h[4:]))
		if h[0] == 1 {
			d.remain = n
			continue
		}
		keep := io.LimitReader(d.r, int64(n))
		d.mu.Lock()
		if room := maxStderr - d.stderr.Len(); room > 0 {
			io.CopyN(&d.stderr, keep, int64(room))
		}
		d.mu.Unlock()
		if _, err := io.Copy(io.Discard, keep); err != nil {
			return 0, err
		}
	}
	if len(p) > d.remain {
		p = p[:d.remain]
	}
	n, err := d.r.Read(p)
	d.remain -= n
	return n, err
}

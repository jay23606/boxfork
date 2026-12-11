// Package api is the daemon's HTTP interface. Every client, whether SDK, CLI
// or MCP server, goes through it.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/gpu"
	"boxfork/internal/guest"
	"boxfork/internal/sandbox"
	"boxfork/internal/tools"
)

// Info describes the daemon to its clients.
type Info struct {
	Version   string `json:"version"`
	Isolation string `json:"isolation"`
	// NetworkIsolated is whether the engine blocks traffic between sandboxes
	// that have networking on.
	NetworkIsolated bool `json:"network_isolated"`
	// MetadataBlocked is whether the machine's firewall keeps sandboxes from
	// the cloud's metadata service.
	MetadataBlocked bool `json:"metadata_blocked"`
	// Snapshots is whether snapshot and fork work on this host: whether a
	// snapshot taken here was seen to hold what a sandbox wrote.
	Snapshots     bool   `json:"snapshots"`
	Engine        string `json:"engine"`
	EngineVersion string `json:"engine_version"`
	GPUs          int    `json:"gpus"`
	Sandboxes     int    `json:"sandboxes"`
	// NameServers are the name servers a new sandbox is given where the
	// container engine names none it can reach. It is empty where every
	// sandbox keeps the ones the engine gave it.
	NameServers []string `json:"name_servers,omitempty"`
	// Kernel says what the kernel of this machine enforces for sandboxes.
	// It is there only in the process isolation mode, where the kernel's
	// own Landlock keeps each sandbox to its folder and to its ports; in
	// every other mode a container keeps a sandbox apart and this is
	// absent. A daemon of a build before this field leaves it out.
	Kernel *KernelInfo `json:"kernel,omitempty"`
	// NameServersFrom says where NameServers came from: the flag "--dns",
	// the path of a resolver file of the machine, "the container engine"
	// where a sandbox keeps what the engine gave it, or "none". A daemon of
	// a build before this field leaves it out.
	NameServersFrom string `json:"name_servers_from,omitempty"`
}

// KernelInfo is what the kernel of the machine enforces, as it answered
// when the daemon started. It is reported as it is: what holds a sandbox
// here is the kernel's answer and not what the daemon meant to apply.
type KernelInfo struct {
	// Release is the kernel's release.
	Release string `json:"release"`
	// LandlockABI is how much Landlock this kernel has: files from 1,
	// moving a file between directories from 2, shortening a file from 3,
	// TCP ports from 4, an ioctl on a device from 5.
	LandlockABI int `json:"landlock_abi"`
	// Ports is whether the kernel holds each sandbox to its own range of
	// TCP ports, which needs Landlock ABI 4. Where it is false a sandbox
	// can listen on a port of another sandbox's range, and only the port
	// bridge is still held to the range, by the daemon. It is measured
	// when the daemon starts, and not read off the ABI: a kernel can
	// report the ABI, take the rules without a word and hold nothing to
	// them.
	Ports bool `json:"ports"`
	// PortsWhy says what stood in the way of that measurement, where
	// something did.
	PortsWhy string `json:"ports_why,omitempty"`
	// PortsFrom and PortsTo are the window that each sandbox's range of
	// ports comes from, both ends included. It lies below the ports the
	// kernel picks for itself, so a port the kernel picks is in no
	// sandbox's range, and its size is the most sandboxes at once.
	PortsFrom int `json:"ports_from"`
	PortsTo   int `json:"ports_to"`
}

// Server serves the API.
type Server struct {
	Manager *sandbox.Manager
	// GPUs is nil on a host without any.
	GPUs *gpu.Allocator
	// Key is the API key every request except the health check must carry.
	Key  string
	Info Info
	// MetadataBlocked, when set, answers Info's field of that name anew for
	// each request: the rules behind it are checked as the daemon runs.
	MetadataBlocked func() bool
	Log             *slog.Logger
	// MaxOutput caps each of stdout and stderr in a non-streaming exec.
	MaxOutput int
	// MaxUpload caps one file upload, in bytes.
	MaxUpload int64
}

const maxJSONBody = 8 << 20

// Handler returns the API's routes. Every route but the health check needs
// the API key.
func (s *Server) Handler() http.Handler { return s.routes(s.auth) }

// TrustedHandler returns the same routes for requests whose sender is known
// already: those that come through the tunnel from a control service, which
// checked its own API key and the tunnel's join token. They carry no key of
// this daemon.
func (s *Server) TrustedHandler() http.Handler {
	return s.routes(func(next http.HandlerFunc) http.Handler { return next })
}

func (s *Server) routes(auth func(http.HandlerFunc) http.Handler) http.Handler {
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	if s.MaxOutput == 0 {
		s.MaxOutput = 4 << 20
	}
	if s.MaxUpload == 0 {
		s.MaxUpload = 4 << 30
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	route := func(pattern string, h func(http.ResponseWriter, *http.Request) error) {
		mux.Handle(pattern, auth(func(w http.ResponseWriter, r *http.Request) {
			if err := h(w, r); err != nil {
				s.writeErr(w, r, err)
			}
		}))
	}
	route("GET /v1/info", s.info)
	route("GET /v1/gpus", s.gpus)
	route("POST /v1/sandboxes", s.create)
	route("GET /v1/sandboxes", s.list)
	route("GET /v1/sandboxes/{id}", s.get)
	route("DELETE /v1/sandboxes/{id}", s.kill)
	route("POST /v1/sandboxes/{id}/pause", s.pause)
	route("POST /v1/sandboxes/{id}/resume", s.resume)
	route("POST /v1/sandboxes/{id}/timeout", s.setTimeout)
	route("POST /v1/sandboxes/{id}/exec", s.exec)
	route("POST /v1/sandboxes/{id}/shell", s.shell)
	route("POST /v1/sandboxes/{id}/ports/{port}", s.port)
	route("POST /v1/sandboxes/{id}/snapshot", s.snapshot)
	route("POST /v1/sandboxes/{id}/fork", s.fork)
	route("POST /v1/sandboxes/{id}/reset", s.reset)
	route("GET /v1/snapshots", s.listSnapshots)
	route("GET /v1/snapshots/{id}", s.getSnapshot)
	route("DELETE /v1/snapshots/{id}", s.deleteSnapshot)
	route("POST /v1/volumes", s.createVolume)
	route("GET /v1/volumes", s.listVolumes)
	route("DELETE /v1/volumes/{name}", s.deleteVolume)
	route("POST /v1/pools", s.setPool)
	route("GET /v1/pools", s.listPools)
	route("GET /v1/pools/{id}", s.getPool)
	route("PATCH /v1/pools/{id}", s.resizePool)
	route("DELETE /v1/pools/{id}", s.deletePool)
	route("GET /v1/sandboxes/{id}/files", s.readFile)
	route("PUT /v1/sandboxes/{id}/files", s.writeFile)
	route("DELETE /v1/sandboxes/{id}/files", s.removeFile)
	route("GET /v1/sandboxes/{id}/files/stat", s.stat)
	route("GET /v1/sandboxes/{id}/files/list", s.listDir)
	route("POST /v1/sandboxes/{id}/files/mkdir", s.mkdir)
	route("POST /v1/sandboxes/{id}/files/rename", s.rename)
	route("GET /v1/tools", s.listTools)
	route("POST /v1/tools/{name}", s.callTool)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+r.URL.Path)
	})
	return mux
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// WriteError answers with the API's error body: a stable code for a program
// and a message for a person.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	var body errorBody
	body.Error.Code, body.Error.Message = code, msg
	writeJSON(w, status, body)
}

// bridgeStatus gives each code of a port bridge that the sandbox did not
// open its status. A port with nothing on it is a gateway that answered
// nothing, which is what 502 says; a sandbox whose helper is of an earlier
// build is a state of that sandbox that the request asks against, which is
// what 409 says.
var bridgeStatus = map[string]int{
	sandbox.CodePortClosed:   http.StatusBadGateway,
	sandbox.CodeHelperTooOld: http.StatusConflict,
}

var fsStatus = map[string]int{
	guest.CodeNotFound:   http.StatusNotFound,
	guest.CodePermission: http.StatusForbidden,
	guest.CodeIsDir:      http.StatusBadRequest,
	guest.CodeNotDir:     http.StatusBadRequest,
	guest.CodeInvalid:    http.StatusBadRequest,
	guest.CodeIO:         http.StatusInternalServerError,
	sandbox.CodeTooLarge: http.StatusUnprocessableEntity,
}

func (s *Server) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	var (
		inv    *sandbox.InvalidError
		limit  *sandbox.LimitError
		noGPU  *gpu.ErrUnavailable
		fsErr  *sandbox.FSError
		big    *http.MaxBytesError
		inUse  *sandbox.InUseError
		stuck  *sandbox.StuckError
		exists *sandbox.ExistsError
		unsup  *sandbox.UnsupportedError
		bridge *sandbox.BridgeError
	)
	switch {
	case errors.As(err, &bridge):
		// Before the "not found" answers: the sandbox is there, and a
		// caller that asked for a port of it must not read this as "no such
		// sandbox".
		status, ok := bridgeStatus[bridge.Code]
		if !ok {
			status = http.StatusInternalServerError
		}
		WriteError(w, status, bridge.Code, bridge.Message)
	case errors.As(err, &unsup):
		WriteError(w, http.StatusNotImplemented, "unsupported", unsup.Msg)
	case errors.Is(err, engine.ErrUnsupported):
		WriteError(w, http.StatusNotImplemented, "unsupported", err.Error())
	case errors.Is(err, engine.ErrInvalid):
		WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, engine.ErrNoRoom):
		WriteError(w, http.StatusTooManyRequests, "limit_reached", err.Error())
	case errors.As(err, &stuck):
		// Before the "not found" answers: the sandbox is there, and a
		// caller asking about a file in it must not read this as "no such
		// file".
		WriteError(w, http.StatusConflict, "sandbox_stuck", stuck.Msg)
	case errors.Is(err, sandbox.ErrVolumeNotFound):
		WriteError(w, http.StatusNotFound, "volume_not_found", err.Error()+". A volume is made before it is mounted; the list of volumes shows which exist")
	case errors.As(err, &exists):
		WriteError(w, http.StatusConflict, "already_exists", exists.Msg)
	case errors.Is(err, sandbox.ErrSnapshotNotFound):
		msg := "no snapshot with that id; it may have been deleted"
		if err != sandbox.ErrSnapshotNotFound {
			// It says more: that the snapshot is known but its files are gone.
			msg = err.Error()
		}
		WriteError(w, http.StatusNotFound, "snapshot_not_found", msg)
	case errors.Is(err, sandbox.ErrPoolNotFound):
		WriteError(w, http.StatusNotFound, "pool_not_found", "no pool with that id; it may have been deleted")
	case errors.As(err, &inUse):
		WriteError(w, http.StatusConflict, "in_use", inUse.Msg)
	case errors.Is(err, sandbox.ErrNotFound):
		WriteError(w, http.StatusNotFound, "sandbox_not_found", "no sandbox with that id; it may have timed out or been killed")
	case errors.Is(err, sandbox.ErrPaused):
		WriteError(w, http.StatusConflict, "sandbox_paused", "the sandbox is paused; resume it first")
	case errors.Is(err, sandbox.ErrReset):
		WriteError(w, http.StatusConflict, "sandbox_reset", err.Error())
	case errors.Is(err, sandbox.ErrStopping):
		WriteError(w, http.StatusServiceUnavailable, "daemon_stopping", err.Error())
	case errors.As(err, &inv):
		WriteError(w, http.StatusBadRequest, "invalid_request", inv.Msg)
	case errors.As(err, &limit):
		WriteError(w, http.StatusTooManyRequests, "limit_reached", limit.Msg)
	case errors.As(err, &noGPU):
		WriteError(w, http.StatusConflict, "gpu_unavailable", noGPU.Reason)
	case errors.Is(err, sandbox.ErrGPUCheck):
		// The engine gave the sandbox other GPUs, or its driver fails: an
		// upstream failure, not a defect of the daemon.
		WriteError(w, http.StatusBadGateway, "gpu_check_failed", err.Error())
	case errors.As(err, &fsErr):
		status, ok := fsStatus[fsErr.Code]
		if !ok {
			status = http.StatusInternalServerError
		}
		WriteError(w, status, fsErr.Code, fsErr.Message)
	case errors.As(err, &big):
		WriteError(w, http.StatusRequestEntityTooLarge, "too_large", "the request body is too large")
	case r.Context().Err() != nil:
		// The client has gone; there is nobody to answer.
	default:
		s.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

func (s *Server) auth(next http.HandlerFunc) http.Handler { return RequireKey(s.Key, next) }

// RequireKey lets a request through only if it carries the API key. An empty
// key lets nothing through.
func RequireKey(key string, next http.HandlerFunc) http.Handler {
	want := sha256.Sum256([]byte(key))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Hashing first makes the comparison take the same time whatever the
		// length of what was sent.
		got := sha256.Sum256([]byte(KeyOf(r)))
		if key == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="boxfork"`)
			WriteError(w, http.StatusUnauthorized, "unauthorized", "send the API key as \"Authorization: Bearer <key>\"")
			return
		}
		next(w, r)
	})
}

// KeyOf returns the key a request carries: the one in "Authorization:
// Bearer" if there is one, else the one in X-API-Key.
func KeyOf(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		if scheme, rest, ok := strings.Cut(h, " "); ok && strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(rest)
		}
	}
	return r.Header.Get("X-API-Key")
}

// decode reads a JSON body. A field the API does not know is an error: a
// misspelt option should not be silently ignored.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &sandbox.InvalidError{Msg: "invalid JSON body: " + strings.TrimPrefix(err.Error(), "json: ")}
	}
	if dec.More() {
		return &sandbox.InvalidError{Msg: "invalid JSON body: more than one value"}
	}
	return nil
}

// seconds turns a JSON number into a duration. A positive value never comes
// out as zero, which would mean "no timeout", and never overflows.
func seconds(v float64) time.Duration {
	const most = 100 * 365 * 24 * time.Hour
	switch {
	case v >= most.Seconds():
		return most
	case v <= -most.Seconds():
		return -most
	}
	d := time.Duration(v * float64(time.Second))
	if v > 0 && d < time.Millisecond {
		d = time.Millisecond
	}
	return d
}

// gpuField accepts a count, true, or an object with filters.
type gpuField struct{ req *gpu.Request }

func (g *gpuField) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case bytes.Equal(b, []byte("null")), bytes.Equal(b, []byte("false")):
		return nil
	case bytes.Equal(b, []byte("true")):
		g.req = &gpu.Request{Count: 1}
		return nil
	case len(b) > 0 && b[0] == '{':
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		var req gpu.Request
		if err := dec.Decode(&req); err != nil {
			return err
		}
		// A count left out means one; a count of 0 written out means none.
		var given struct{ Count *int }
		if err := json.Unmarshal(b, &given); err == nil && given.Count != nil && *given.Count == 0 {
			return nil
		}
		if req.Count == 0 {
			req.Count = 1
		}
		g.req = &req
		return nil
	}
	n, err := strconv.Atoi(string(b))
	if err != nil || n < 0 {
		return fmt.Errorf("gpu must be a count, true, or an object like {\"count\": 1, \"model\": \"A100\"}")
	}
	if n > 0 {
		g.req = &gpu.Request{Count: n}
	}
	return nil
}

// DecodeGPU reads the gpu field of a request in any of its forms: a count,
// true, or an object with filters. Nil means no GPU.
func DecodeGPU(raw json.RawMessage) (*gpu.Request, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var g gpuField
	if err := g.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return g.req, nil
}

type createBody struct {
	Image          string            `json:"image"`
	Snapshot       string            `json:"snapshot"`
	CPUs           float64           `json:"cpus"`
	MemoryMB       int               `json:"memory_mb"`
	GPU            gpuField          `json:"gpu"`
	TimeoutSeconds *float64          `json:"timeout_seconds"`
	Env            map[string]string `json:"env"`
	Metadata       map[string]string `json:"metadata"`
	Network        *bool             `json:"network"`
	// SuspendAfterSeconds: 0 never; left out, the host's default.
	SuspendAfterSeconds *float64 `json:"suspend_after_seconds"`
	// Volumes to mount, each {"name": ..., "path": ..., "read_only": ...}.
	Volumes []sandbox.Mount `json:"volumes"`
	// Placement is for a control service in front of many daemons: the
	// labels of the cluster to start the sandbox in. A daemon takes it and
	// does nothing with it, so that one client works with both.
	Placement map[string]string `json:"placement"`
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) error {
	var body createBody
	if err := decode(w, r, &body); err != nil {
		return err
	}
	req := sandbox.CreateRequest{
		Image: body.Image, Snapshot: body.Snapshot, CPUs: body.CPUs, MemoryMB: body.MemoryMB, GPU: body.GPU.req,
		Env: body.Env, Metadata: body.Metadata, Network: body.Network, Volumes: body.Volumes,
	}
	if body.TimeoutSeconds != nil {
		d := seconds(*body.TimeoutSeconds)
		req.Timeout = &d
	}
	if body.SuspendAfterSeconds != nil {
		d := seconds(*body.SuspendAfterSeconds)
		req.SuspendAfter = &d
	}
	sb, err := s.Manager.Create(r.Context(), req)
	if err != nil {
		return err
	}
	if s.unheard(r, sb.ID) {
		return r.Context().Err()
	}
	writeJSON(w, http.StatusCreated, sb)
	return nil
}

func (s *Server) list(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{"sandboxes": s.Manager.List()})
	return nil
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) error {
	sb, err := s.Manager.Get(r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, sb)
	return nil
}

func (s *Server) kill(w http.ResponseWriter, r *http.Request) error {
	// A client that hangs up must not stop a kill half-way.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
	defer cancel()
	if err := s.Manager.Kill(ctx, r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) pause(w http.ResponseWriter, r *http.Request) error {
	sb, err := s.Manager.Pause(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, sb)
	return nil
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request) error {
	sb, err := s.Manager.Resume(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, sb)
	return nil
}

func (s *Server) setTimeout(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		TimeoutSeconds *float64 `json:"timeout_seconds"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	if body.TimeoutSeconds == nil {
		return &sandbox.InvalidError{Msg: "timeout_seconds is required; 0 means the sandbox never expires"}
	}
	sb, err := s.Manager.SetTimeout(r.PathValue("id"), seconds(*body.TimeoutSeconds))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, sb)
	return nil
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	snap, err := s.Manager.Snapshot(r.Context(), r.PathValue("id"), body.Metadata)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, snap)
	return nil
}

func (s *Server) fork(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Count          int      `json:"count"`
		TimeoutSeconds *float64 `json:"timeout_seconds"`
		// GPU left out gives each copy as many GPUs as the original has;
		// 0 or false gives copies without one.
		GPU      *gpuField         `json:"gpu"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	req := sandbox.ForkRequest{Count: body.Count, Metadata: body.Metadata}
	if body.TimeoutSeconds != nil {
		d := seconds(*body.TimeoutSeconds)
		req.Timeout = &d
	}
	if body.GPU != nil {
		req.GPU = body.GPU.req
		if req.GPU == nil {
			req.GPU = &gpu.Request{}
		}
	}
	fork, err := s.Manager.Fork(r.Context(), r.PathValue("id"), req)
	if err != nil {
		return err
	}
	ids := make([]string, len(fork.Sandboxes))
	for i, sb := range fork.Sandboxes {
		ids[i] = sb.ID
	}
	if s.unheard(r, ids...) {
		return r.Context().Err()
	}
	writeJSON(w, http.StatusCreated, fork)
	return nil
}

// reset gives a sandbox the files of a snapshot under the same id.
func (s *Server) reset(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Snapshot string            `json:"snapshot"`
		Env      map[string]string `json:"env"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	// A client that hangs up must not stop a reset half-way; the manager
	// sees to that once the reset has started.
	sb, err := s.Manager.Reset(r.Context(), r.PathValue("id"), sandbox.ResetRequest{Snapshot: body.Snapshot, Env: body.Env})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, sb)
	return nil
}

func (s *Server) listSnapshots(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": s.Manager.ListSnapshots()})
	return nil
}

func (s *Server) getSnapshot(w http.ResponseWriter, r *http.Request) error {
	snap, err := s.Manager.GetSnapshot(r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, snap)
	return nil
}

func (s *Server) deleteSnapshot(w http.ResponseWriter, r *http.Request) error {
	if err := s.Manager.DeleteSnapshot(r.Context(), r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// setPool makes a pool of sandboxes kept ready, or changes the size of the
// one that exists for the same start and shape.
func (s *Server) setPool(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Image    string  `json:"image"`
		Snapshot string  `json:"snapshot"`
		Size     int     `json:"size"`
		CPUs     float64 `json:"cpus"`
		MemoryMB int     `json:"memory_mb"`
		Network  *bool   `json:"network"`
		// Placement is for a control service; see createBody.
		Placement map[string]string `json:"placement"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	pool, created, err := s.Manager.SetPool(r.Context(), sandbox.PoolRequest{
		Image: body.Image, Snapshot: body.Snapshot, Size: body.Size, CPUs: body.CPUs, MemoryMB: body.MemoryMB, Network: body.Network,
	})
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, pool)
	return nil
}

func (s *Server) listPools(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{"pools": s.Manager.ListPools()})
	return nil
}

func (s *Server) getPool(w http.ResponseWriter, r *http.Request) error {
	pool, err := s.Manager.GetPool(r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, pool)
	return nil
}

func (s *Server) resizePool(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Size int `json:"size"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	pool, err := s.Manager.ResizePool(r.Context(), r.PathValue("id"), body.Size)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, pool)
	return nil
}

func (s *Server) deletePool(w http.ResponseWriter, r *http.Request) error {
	// A client that hangs up must not leave half the pool's sandboxes.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	if err := s.Manager.DeletePool(ctx, r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) createVolume(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Name string `json:"name"`
		// Placement is for a control service; see createBody.
		Placement map[string]string `json:"placement"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	v, err := s.Manager.CreateVolume(r.Context(), body.Name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, v)
	return nil
}

func (s *Server) listVolumes(w http.ResponseWriter, r *http.Request) error {
	list, err := s.Manager.ListVolumes(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"volumes": list})
	return nil
}

func (s *Server) deleteVolume(w http.ResponseWriter, r *http.Request) error {
	if err := s.Manager.DeleteVolume(r.Context(), r.PathValue("name")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) info(w http.ResponseWriter, _ *http.Request) error {
	info := s.Info
	info.Sandboxes = len(s.Manager.List())
	if s.MetadataBlocked != nil {
		info.MetadataBlocked = s.MetadataBlocked()
	}
	writeJSON(w, http.StatusOK, info)
	return nil
}

func (s *Server) gpus(w http.ResponseWriter, r *http.Request) error {
	status := []gpu.Status{}
	if s.GPUs != nil {
		status = s.GPUs.Status(r.Context())
	}
	writeJSON(w, http.StatusOK, map[string]any{"gpus": status})
	return nil
}

type execBody struct {
	Cmd            string            `json:"cmd"`
	Argv           []string          `json:"argv"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	TimeoutSeconds float64           `json:"timeout_seconds"`
	// Stdin is sent to the command and then closed. StdinBase64 is the
	// same for input that is not text; only one of the two may be given.
	Stdin       *string `json:"stdin"`
	StdinBase64 *string `json:"stdin_base64"`
	// Stream asks for events as they happen, one JSON object per line.
	Stream bool `json:"stream"`
}

// event is one line of a streamed exec. Output is base64: it need not be text,
// and a chunk can end in the middle of a character.
type event struct {
	Type     string `json:"type"`
	PID      int    `json:"pid,omitempty"`
	Data     []byte `json:"data,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   string `json:"signal,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Error    string `json:"error,omitempty"`
	Message  string `json:"message,omitempty"`
	// Code is the API's error code of an "error" event, where it has one.
	Code string `json:"code,omitempty"`
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request) error {
	var body execBody
	if err := decode(w, r, &body); err != nil {
		return err
	}
	spec := guest.RunSpec{
		Cmd: body.Cmd, Argv: body.Argv, Cwd: body.Cwd, Env: body.Env,
		TimeoutMS: seconds(body.TimeoutSeconds).Milliseconds(),
	}
	var stdin []byte
	switch {
	case body.Stdin != nil && body.StdinBase64 != nil:
		return &sandbox.InvalidError{Msg: "give stdin or stdin_base64, not both"}
	case body.Stdin != nil:
		stdin = []byte(*body.Stdin)
	case body.StdinBase64 != nil:
		var err error
		if stdin, err = base64.StdEncoding.DecodeString(*body.StdinBase64); err != nil {
			return &sandbox.InvalidError{Msg: "stdin_base64 is not valid base64"}
		}
		if stdin == nil {
			stdin = []byte{} // empty input is still input: the command's stdin is closed
		}
	}
	id := r.PathValue("id")
	ctx := r.Context()

	if !body.Stream {
		res, err := s.Manager.Run(ctx, id, spec, stdin, s.MaxOutput)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, res)
		return nil
	}

	spec.Stdin = stdin != nil
	p, err := s.Manager.Exec(ctx, id, spec)
	if err != nil {
		return err
	}
	defer p.Close()
	stop := context.AfterFunc(ctx, func() { p.Close() })
	defer stop()
	if stdin != nil {
		go func() {
			if p.Write(stdin) == nil {
				p.CloseStdin()
			}
		}()
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no") // ask proxies not to hold lines back
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	send := func(ev event) bool {
		if enc.Encode(ev) != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	for {
		ev, err := p.Next()
		if err != nil {
			if ctx.Err() == nil {
				// The status line is already sent, so the failure is an event.
				ev := event{Type: "error", Message: err.Error()}
				if errors.Is(err, sandbox.ErrReset) {
					ev.Code = "sandbox_reset"
				}
				send(ev)
			}
			return nil
		}
		out := event{Type: ev.Type, PID: ev.PID, Data: ev.Data}
		if ev.Exit != nil {
			code := ev.Exit.ExitCode
			out.ExitCode, out.Signal, out.TimedOut, out.Error = &code, ev.Exit.Signal, ev.Exit.TimedOut, ev.Exit.Error
		}
		if !send(out) || ev.Type == "exit" {
			return nil
		}
	}
}

// entry is a file or directory as the API shows it. The mode is octal text,
// the form an upload's mode parameter takes and the one people read.
type entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Type    string    `json:"type"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"mtime"`
}

func entryOf(e guest.Entry) entry {
	return entry{Name: e.Name, Path: e.Path, Type: e.Type, Size: e.Size, Mode: fmt.Sprintf("%04o", e.Mode), ModTime: e.ModTime}
}

// ModeHeader carries a downloaded file's permission bits.
const ModeHeader = "X-Boxfork-Mode"

func queryPath(r *http.Request) (string, error) {
	p := r.URL.Query().Get("path")
	if p == "" {
		return "", &sandbox.InvalidError{Msg: "the path query parameter is required"}
	}
	return p, nil
}

func (s *Server) readFile(w http.ResponseWriter, r *http.Request) error {
	path, err := queryPath(r)
	if err != nil {
		return err
	}
	body, size, err := s.Manager.ReadFile(r.Context(), r.PathValue("id"), path)
	if err != nil {
		return err
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	// Octal, the form an upload's mode parameter takes.
	w.Header().Set(ModeHeader, fmt.Sprintf("%04o", body.Mode))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, body); err != nil {
		// Too late for an error response; cutting the connection short of
		// Content-Length is how the client learns the file is incomplete.
		s.Log.Warn("file download ended early", "error", err)
	}
	return nil
}

func (s *Server) writeFile(w http.ResponseWriter, r *http.Request) error {
	path, err := queryPath(r)
	if err != nil {
		return err
	}
	var mode uint32
	if m := r.URL.Query().Get("mode"); m != "" {
		v, err := strconv.ParseUint(m, 8, 32)
		if err != nil || v == 0 || v > 0o7777 {
			return &sandbox.InvalidError{Msg: "mode must be octal permission bits, such as 644 or 755"}
		}
		mode = uint32(v)
	}
	size, err := s.Manager.WriteFile(r.Context(), r.PathValue("id"), path, mode, http.MaxBytesReader(w, r.Body, s.MaxUpload))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "size": size})
	return nil
}

func (s *Server) removeFile(w http.ResponseWriter, r *http.Request) error {
	path, err := queryPath(r)
	if err != nil {
		return err
	}
	if err := s.Manager.Remove(r.Context(), r.PathValue("id"), path); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) stat(w http.ResponseWriter, r *http.Request) error {
	path, err := queryPath(r)
	if err != nil {
		return err
	}
	e, err := s.Manager.Stat(r.Context(), r.PathValue("id"), path)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, entryOf(e))
	return nil
}

func (s *Server) listDir(w http.ResponseWriter, r *http.Request) error {
	path, err := queryPath(r)
	if err != nil {
		return err
	}
	entries, err := s.Manager.ListDir(r.Context(), r.PathValue("id"), path)
	if err != nil {
		return err
	}
	out := make([]entry, len(entries))
	for i, e := range entries {
		out[i] = entryOf(e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out})
	return nil
}

func (s *Server) mkdir(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Path string `json:"path"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	if err := s.Manager.Mkdir(r.Context(), r.PathValue("id"), body.Path); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) rename(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := decode(w, r, &body); err != nil {
		return err
	}
	if err := s.Manager.Rename(r.Context(), r.PathValue("id"), body.From, body.To); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// unheard deals with sandboxes that were just started for a caller who has
// since hung up. Nobody will ever learn their ids, so they would sit there,
// GPUs and all, until they timed out, or for ever if they have no timeout.
// They are removed, and unheard reports that the caller is gone.
func (s *Server) unheard(r *http.Request, ids ...string) bool {
	if r.Context().Err() == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
	defer cancel()
	for _, id := range ids {
		if err := s.Manager.Kill(ctx, id); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			s.Log.Error("a sandbox whose caller hung up could not be removed", "id", id, "error", err)
			continue
		}
		s.Log.Info("removed a sandbox whose caller hung up before hearing of it", "id", id)
	}
	return true
}

// listTools returns the tools a model can be given, as plain JSON Schema.
func (s *Server) listTools(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{"tools": tools.List()})
	return nil
}

// callTool carries out one tool call. The body is the call's arguments. A
// call that fails is still a 200: the answer is a result for a model to read,
// and is_error says how it went.
func (s *Server) callTool(w http.ResponseWriter, r *http.Request) error {
	args, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
	if err != nil {
		return err
	}
	kit := &tools.Kit{Manager: s.Manager, GPUs: s.GPUs}
	res, err := kit.Call(r.Context(), r.PathValue("name"), args)
	if err == nil && s.unheard(r, res.Created...) {
		return r.Context().Err()
	}
	if errors.Is(err, tools.ErrUnknownTool) {
		WriteError(w, http.StatusNotFound, "unknown_tool", err.Error()+"; GET /v1/tools lists the tools")
		return nil
	}
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

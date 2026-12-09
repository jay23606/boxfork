// Package router is the control service's HTTP API. It is the API of a
// daemon (docs/reference/http-api.md), so that every client works with it
// unchanged. It puts each new sandbox, pool and volume in a cluster, sends
// each call for one that exists to its cluster, and asks every cluster for
// a list.
//
// The cluster of each object is in the store. An object the store does not
// know, such as one made on a daemon before it joined, is looked for in
// every cluster and then recorded.
package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"boxfork/control/internal/store"
	"boxfork/internal/api"
	"boxfork/internal/join"
	"boxfork/internal/sandbox"
	"boxfork/internal/tools"
)

// Server serves the control service's API.
type Server struct {
	Store *store.Store
	// Hub takes the daemons' tunnels. The server sets its Valid, so that a
	// tunnel opened with a token the store no longer has is not used.
	Hub     *join.Hub
	Key     string
	Version string
	Log     *slog.Logger
	// Wait is how long a call waits for a tunnel of its cluster; zero is
	// join.DefaultWait.
	Wait time.Duration
	// ListWait is how long a call to every cluster, such as a list, waits
	// for each; zero is DefaultListWait.
	ListWait time.Duration

	once   sync.Once
	client *http.Client
	proxy  *httputil.ReverseProxy
}

// DefaultListWait is how long a list waits for each cluster. It is short: a
// list shows what the clusters that answer have, and names the others.
const DefaultListWait = 3 * time.Second

const (
	maxJSONBody = 8 << 20
	// maxAnswer caps an answer the control service reads whole, such as a
	// list of a cluster.
	maxAnswer = 64 << 20
)

func (s *Server) init() {
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	if s.Wait == 0 {
		s.Wait = join.DefaultWait
	}
	if s.ListWait == 0 {
		s.ListWait = DefaultListWait
	}
	s.Hub.Valid = func(cluster string, sum [32]byte) bool {
		ok, err := s.Store.IsToken(cluster, sum)
		if err != nil {
			s.Log.Error("could not read the join token of a cluster; its tunnel is not used", "cluster", cluster, "error", err)
		}
		return ok
	}
	tr := s.Hub.Transport()
	s.client = &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	s.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			t := pr.In.Context().Value(targetKey{}).(target)
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", t.cluster, t.cluster
			// The control service's key is not the daemon's business.
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-API-Key")
		},
		Transport: tr,
		// Each line of a streamed command goes on at once.
		FlushInterval:  -1,
		ModifyResponse: s.forgetGone,
		// The proxy gives the error of the transport as it is; as a
		// url.Error, as a client gives it, a broken connection is a 502.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.fail(w, r, &url.Error{Op: r.Method, URL: r.URL.String(), Err: err})
		},
		ErrorLog: slog.NewLogLogger(s.Log.Handler(), slog.LevelWarn),
	}
}

// Handler returns the routes. Every route but the health check and the
// join needs the control service's API key; the join needs a join token.
func (s *Server) Handler() http.Handler {
	s.once.Do(s.init)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET "+join.Path, s.join)
	route := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, api.RequireKey(s.Key, h)) }
	route("GET /v1/clusters", s.clusters)
	route("GET /v1/info", s.info)
	route("GET /v1/gpus", s.gpus)
	route("POST /v1/sandboxes", s.createSandbox)
	route("GET /v1/sandboxes", s.list(store.Sandbox))
	route("GET /v1/sandboxes/{id}", s.forward(store.Sandbox))
	route("DELETE /v1/sandboxes/{id}", s.remove(store.Sandbox))
	route("POST /v1/sandboxes/{id}/snapshot", s.snapshot)
	route("POST /v1/sandboxes/{id}/fork", s.fork)
	route("POST /v1/sandboxes/{id}/shell", s.noShell)
	route("POST /v1/sandboxes/{id}/ports/{port}", s.noPort)
	// Commands, files, pause, resume and timeout.
	route("/v1/sandboxes/{id}/{rest...}", s.forward(store.Sandbox))
	route("GET /v1/snapshots", s.list(store.Snapshot))
	route("GET /v1/snapshots/{id}", s.forward(store.Snapshot))
	route("DELETE /v1/snapshots/{id}", s.remove(store.Snapshot))
	route("POST /v1/pools", s.createPool)
	route("GET /v1/pools", s.list(store.Pool))
	route("GET /v1/pools/{id}", s.forward(store.Pool))
	route("PATCH /v1/pools/{id}", s.forward(store.Pool))
	route("DELETE /v1/pools/{id}", s.remove(store.Pool))
	route("POST /v1/volumes", s.createVolume)
	route("GET /v1/volumes", s.listVolumes)
	route("DELETE /v1/volumes/{name}", s.deleteVolume)
	route("GET /v1/tools", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"tools": tools.List()})
	})
	route("POST /v1/tools/{name}", s.callTool)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		api.WriteError(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+r.URL.Path)
	})
	return mux
}

// join takes the tunnel of a daemon whose join token is right, and records
// what the daemon reported.
func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	s.Hub.Accept(w, r, func(h join.Hello, token string) error {
		err := s.Store.CheckToken(h.Cluster, token)
		if err == nil {
			err = s.Store.Seen(h, time.Now())
		}
		if err != nil {
			s.Log.Warn("a daemon was refused", "cluster", h.Cluster, "from", r.RemoteAddr, "error", err)
		}
		return err
	})
}

// apiError is an answer the control service gives itself.
type apiError struct {
	status    int
	code, msg string
}

func (e *apiError) Error() string { return e.msg }

func invalid(format string, a ...any) error {
	return &apiError{http.StatusBadRequest, "invalid_request", fmt.Sprintf(format, a...)}
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var (
		ae   *apiError
		pe   *placeError
		gone *join.UnavailableError
		big  *http.MaxBytesError
		ue   *url.Error
	)
	switch {
	case errors.As(err, &ae):
		api.WriteError(w, ae.status, ae.code, ae.msg)
	case errors.As(err, &pe):
		api.WriteError(w, http.StatusConflict, pe.Code, pe.Msg)
	case errors.As(err, &gone):
		api.WriteError(w, http.StatusServiceUnavailable, "cluster_unavailable", gone.Error()+"; make the call again when it is back")
	case errors.As(err, &big):
		api.WriteError(w, http.StatusRequestEntityTooLarge, "too_large", "the request body is too large")
	case errors.Is(err, store.ErrClaimed):
		s.fail(w, r, conflict(err.Error()))
	case r.Context().Err() != nil:
		// The client has gone; there is nobody to answer.
	case errors.As(err, &ue):
		s.Log.Warn("the connection to a cluster broke", "method", r.Method, "path", r.URL.Path, "error", err)
		api.WriteError(w, http.StatusBadGateway, "cluster_unavailable", "the connection to the cluster broke: "+ue.Err.Error())
	default:
		s.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// answer is a cluster's answer, read whole.
type answer struct {
	status int
	body   []byte
}

// code returns the error code of an error answer.
func (a answer) code() string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	json.Unmarshal(a.body, &e)
	return e.Error.Code
}

// relay sends a cluster's answer on to the client.
func relay(w http.ResponseWriter, a answer) {
	if len(a.body) > 0 {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(a.status)
	w.Write(a.body)
}

// exchange sends one request to a cluster and reads its answer whole.
func (s *Server) exchange(ctx context.Context, cluster, method, path string, body []byte, wait time.Duration) (answer, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(join.WithWait(ctx, wait), method, "http://"+cluster+path, rd)
	if err != nil {
		return answer{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err != nil {
		return answer{}, err
	}
	return answer{res.StatusCode, raw}, nil
}

type reply struct {
	cluster string
	answer
	err error
}

// ok is true for an answer with that status, from a cluster that answered.
func (r reply) ok(status int) bool { return r.err == nil && r.status == status }

// each sends the same request to every cluster that joined, all at once,
// and returns the answers in the order of the clusters' names.
func (s *Server) each(ctx context.Context, method, path string, body []byte) ([]reply, error) {
	clusters, err := s.joined()
	if err != nil {
		return nil, err
	}
	out := make([]reply, len(clusters))
	var wg sync.WaitGroup
	for i, c := range clusters {
		wg.Go(func() {
			a, err := s.exchange(ctx, c.Name, method, path, body, s.ListWait)
			out[i] = reply{c.Name, a, err}
		})
	}
	wg.Wait()
	return out, nil
}

// joined returns the clusters that joined at least once.
func (s *Server) joined() ([]store.Cluster, error) {
	all, err := s.Store.Clusters()
	return slices.DeleteFunc(all, func(c store.Cluster) bool { return c.LastSeen.IsZero() }), err
}

var idPath = map[store.Kind]string{
	store.Sandbox:  "/v1/sandboxes/",
	store.Snapshot: "/v1/snapshots/",
	store.Pool:     "/v1/pools/",
	store.Volume:   "/v1/volumes/",
}

var notFound = map[store.Kind]*apiError{
	store.Sandbox:  {http.StatusNotFound, "sandbox_not_found", "no sandbox with that id; it may have timed out or been killed"},
	store.Snapshot: {http.StatusNotFound, "snapshot_not_found", "no snapshot with that id; it may have been deleted"},
	store.Pool:     {http.StatusNotFound, "pool_not_found", "no pool with that id; it may have been deleted"},
	store.Volume:   {http.StatusNotFound, "volume_not_found", "no volume with that name"},
}

// owner returns the cluster of a sandbox, snapshot or pool. One the store
// does not know is looked for in every cluster, and recorded only when
// every cluster answered and exactly one has it: a cluster that says it has
// the object of another must not get its calls.
func (s *Server) owner(ctx context.Context, kind store.Kind, id string) (string, error) {
	owners, err := s.Store.Owners(kind, id)
	if err != nil || len(owners) > 0 {
		return first(owners), err
	}
	replies, err := s.each(ctx, http.MethodGet, idPath[kind]+url.PathEscape(id), nil)
	if err != nil {
		return "", err
	}
	var found, silent []string
	for _, r := range replies {
		switch {
		case r.ok(http.StatusOK):
			found = append(found, r.cluster)
		case r.err != nil || r.status != http.StatusNotFound:
			silent = append(silent, r.cluster)
		}
	}
	switch {
	case len(found) > 1:
		s.Log.Warn("more than one cluster says it has an object the control service does not know; its calls go to none", "kind", kind, "id", id, "clusters", found)
		return "", conflict(fmt.Sprintf("the clusters %s each say that they have the %s %s; the control service sends its calls to none of them", strings.Join(found, ", "), kind, id))
	case len(silent) > 0:
		return "", &apiError{http.StatusServiceUnavailable, "cluster_unavailable",
			fmt.Sprintf("the control service does not know the %s, and these clusters did not answer: %s; it finds an object only when every cluster answers", kind, strings.Join(silent, ", "))}
	case len(found) == 1:
		s.Log.Info("found an object the control service did not know", "kind", kind, "id", id, "cluster", found[0])
		return found[0], s.Store.Put(kind, id, found[0], time.Now())
	}
	return "", notFound[kind]
}

func conflict(msg string) error { return &apiError{http.StatusConflict, "cluster_conflict", msg} }

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// put records that a cluster made an object. The cluster did the work, so a
// failure to record it does not fail the call: it is logged, and a later
// call that does not find the object in the store looks for it in every
// cluster.
func (s *Server) put(kind store.Kind, id, cluster string) {
	if id == "" {
		return
	}
	err := s.Store.Put(kind, id, cluster, time.Now())
	switch {
	case errors.Is(err, store.ErrClaimed):
		s.Log.Warn("a cluster named an object of another cluster as its own; the first keeps it", "kind", kind, "id", id, "cluster", cluster, "error", err)
	case err != nil:
		s.Log.Error("could not record an object; a call for it looks in every cluster", "kind", kind, "id", id, "cluster", cluster, "error", err)
	}
}

// drop forgets an object its cluster removed. A failure is logged: the
// next call for it, or the next list, forgets it.
func (s *Server) drop(kind store.Kind, id, cluster string) {
	if err := s.Store.Drop(kind, id, cluster); err != nil {
		s.Log.Error("could not forget an object", "kind", kind, "id", id, "cluster", cluster, "error", err)
	}
}

type target struct {
	kind        store.Kind
	id, cluster string
}

type targetKey struct{}

// forward sends a call on an object to its cluster as it is, and the answer
// back as it comes: a streamed command streams, a file of any size goes
// through.
func (s *Server) forward(kind store.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		cluster, err := s.owner(r.Context(), kind, id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		ctx := context.WithValue(join.WithWait(r.Context(), s.Wait), targetKey{}, target{kind, id, cluster})
		s.proxy.ServeHTTP(w, r.WithContext(ctx))
	}
}

// noShell refuses a terminal session. Each other call is one request and
// one answer, which the service forwards or reads whole. A session is an
// upgraded connection that lasts as long as the person types, and nothing
// proves that the tunnel of a cluster keeps one open that long. So the
// refusal is plain, and it says where a session can be opened.
//
// It does not say at which address: GET /v1/clusters gives the name of a
// cluster and its state, and the service knows no address of a daemon. A
// cluster opens the tunnel to the service, and not the other way round.
func (s *Server) noShell(w http.ResponseWriter, _ *http.Request) {
	api.WriteError(w, http.StatusNotImplemented, "unsupported",
		"a terminal session is not available through a control service; open it on the daemon of the sandbox's own cluster. "+
			"GET /v1/clusters gives the name of that cluster; the address of its daemon is not known here, because a cluster opens the connection to this service")
}

// noPort refuses a connection to a port of a sandbox, for the reasons of
// noShell: it is an upgraded connection that lasts as long as its client
// needs the port, and nothing proves that the tunnel of a cluster keeps one
// open that long.
func (s *Server) noPort(w http.ResponseWriter, _ *http.Request) {
	api.WriteError(w, http.StatusNotImplemented, "unsupported",
		"a connection to a port of a sandbox is not available through a control service; open it on the daemon of the sandbox's own cluster. "+
			"GET /v1/clusters gives the name of that cluster; the address of its daemon is not known here, because a cluster opens the connection to this service")
}

// forgetGone forgets an object its cluster says it does not have.
func (s *Server) forgetGone(res *http.Response) error {
	t, _ := res.Request.Context().Value(targetKey{}).(target)
	if res.StatusCode != http.StatusNotFound || t.kind == "" {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	if err != nil {
		return err
	}
	res.Body = io.NopCloser(bytes.NewReader(raw))
	res.ContentLength = int64(len(raw))
	res.Header.Set("Content-Length", strconv.Itoa(len(raw)))
	if (answer{body: raw}).code() == notFound[t.kind].code {
		return s.Store.Drop(t.kind, t.id, t.cluster)
	}
	return nil
}

// remove kills a sandbox, or deletes a snapshot or a pool, and forgets it.
func (s *Server) remove(kind store.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		cluster, err := s.owner(r.Context(), kind, id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		// A client that hangs up must not stop a removal half-way, nor keep
		// the control service from knowing that it was done.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
		defer cancel()
		a, err := s.exchange(ctx, cluster, http.MethodDelete, idPath[kind]+url.PathEscape(id), nil, s.Wait)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if a.status == http.StatusNoContent || a.code() == notFound[kind].code {
			s.drop(kind, id, cluster)
		}
		relay(w, a)
	}
}

// ownFields are the fields of a create that the control service reads.
var ownFields = []string{"placement", "gpu", "volumes", "snapshot", "name"}

// readBody reads a JSON object body into its fields. An empty body is {}.
// The daemon matches the name of a field in any case, as encoding/json
// does, so readBody gives each of ownFields the name it is looked up by. A
// body with two names for one of them is refused: the daemon takes the
// last, which a map does not keep.
func readBody(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
	if err != nil {
		return nil, err
	}
	fields := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return fields, nil
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, invalid("invalid JSON body: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	for _, name := range ownFields {
		var names []string
		for k := range fields {
			if strings.EqualFold(k, name) {
				names = append(names, k)
			}
		}
		switch {
		case len(names) > 1:
			slices.Sort(names)
			return nil, invalid("the body has the field %s more than one time: %s", name, strings.Join(names, ", "))
		case len(names) == 1 && names[0] != name:
			fields[name] = fields[names[0]]
			delete(fields, names[0])
		}
	}
	return fields, nil
}

// takePlacement removes the placement from a create's fields and returns
// it. The daemon gets the rest: a daemon too old to know the field still
// takes the request.
func takePlacement(fields map[string]json.RawMessage) (map[string]string, error) {
	raw, ok := fields["placement"]
	delete(fields, "placement")
	var p map[string]string
	if ok && json.Unmarshal(raw, &p) != nil {
		return nil, invalid(`placement must be an object of labels, such as {"region": "eu-west-1"}`)
	}
	return p, nil
}

func stringField(fields map[string]json.RawMessage, name string) string {
	var v string
	json.Unmarshal(fields[name], &v)
	return v
}

// candidates returns the clusters that joined, as placement sees them.
func (s *Server) candidates() ([]candidate, error) {
	all, err := s.joined()
	if err != nil {
		return nil, err
	}
	out := make([]candidate, len(all))
	for i, c := range all {
		out[i] = candidate{Name: c.Name, Labels: c.Labels, GPUs: c.GPUs, Connected: s.Hub.State(c.Name).Open > 0, Sandboxes: c.Sandboxes}
	}
	return out, nil
}

// tryEach sends a create to the clusters in order, until one takes it. A
// cluster that is not connected, or has not the GPUs, passes it on to the
// next. busy reads that from an answer.
func (s *Server) tryEach(ctx context.Context, order []string, path string, body []byte, busy func(answer) bool) (string, answer, error) {
	var lastErr error
	var last answer
	for _, c := range order {
		a, err := s.exchange(ctx, c, http.MethodPost, path, body, s.Wait)
		var gone *join.UnavailableError
		switch {
		case errors.As(err, &gone):
			lastErr = err
		case err != nil:
			return c, a, err
		case busy(a):
			last, lastErr = a, nil
		default:
			return c, a, nil
		}
	}
	return "", last, lastErr
}

func gpuBusy(a answer) bool { return a.status == http.StatusConflict && a.code() == "gpu_unavailable" }

func (s *Server) createSandbox(w http.ResponseWriter, r *http.Request) {
	fields, err := readBody(w, r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	n, err := s.need(r.Context(), fields)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if n.GPU, err = api.DecodeGPU(fields["gpu"]); err != nil {
		s.fail(w, r, invalid("invalid JSON body: %s", err))
		return
	}
	if raw, ok := fields["volumes"]; ok {
		var mounts []struct {
			Name string `json:"name"`
		}
		// A malformed list sets no limit here; the daemon refuses it.
		if json.Unmarshal(raw, &mounts) == nil {
			if n.Volumes, err = s.volumeOwners(r.Context(), mounts); err != nil {
				s.fail(w, r, err)
				return
			}
		}
	}
	order, err := s.order(n)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	body, _ := json.Marshal(fields)
	cluster, a, err := s.tryEach(r.Context(), order, "/v1/sandboxes", body, gpuBusy)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if a.status == http.StatusCreated {
		var sb struct {
			ID string `json:"id"`
		}
		json.Unmarshal(a.body, &sb)
		s.put(store.Sandbox, sb.ID, cluster)
		if s.unheard(r, cluster, sb.ID) {
			return
		}
	}
	relay(w, a)
}

// need reads what a create asks of its cluster: the placement, and the
// cluster of the snapshot it starts from.
func (s *Server) need(ctx context.Context, fields map[string]json.RawMessage) (need, error) {
	var n need
	var err error
	if n.Labels, err = takePlacement(fields); err != nil {
		return n, err
	}
	if snap := stringField(fields, "snapshot"); snap != "" {
		if n.Pin, err = s.owner(ctx, store.Snapshot, snap); err != nil {
			return n, err
		}
	}
	return n, nil
}

func (s *Server) order(n need) ([]string, error) {
	all, err := s.candidates()
	if err != nil {
		return nil, err
	}
	return place(n, all)
}

// volumeOwners returns the clusters each volume is in. If the store knows
// one in none, the clusters are asked for their volumes first.
func (s *Server) volumeOwners(ctx context.Context, mounts []struct {
	Name string `json:"name"`
}) (map[string][]string, error) {
	out := map[string][]string{}
	asked := false
	for _, m := range mounts {
		owners, err := s.Store.Owners(store.Volume, m.Name)
		if err != nil {
			return nil, err
		}
		if len(owners) == 0 && !asked {
			asked = true
			if _, _, err := s.gather(ctx, store.Volume); err != nil {
				return nil, err
			}
			if owners, err = s.Store.Owners(store.Volume, m.Name); err != nil {
				return nil, err
			}
		}
		out[m.Name] = owners
	}
	return out, nil
}

// unheard removes sandboxes made for a client that hung up before it heard
// of them, as a daemon does: nobody would ever learn their ids. It reports
// whether the client is gone.
func (s *Server) unheard(r *http.Request, cluster string, ids ...string) bool {
	if r.Context().Err() == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
	defer cancel()
	for _, id := range ids {
		a, err := s.exchange(ctx, cluster, http.MethodDelete, idPath[store.Sandbox]+url.PathEscape(id), nil, s.Wait)
		if err != nil || (a.status != http.StatusNoContent && a.code() != "sandbox_not_found") {
			s.Log.Error("a sandbox whose caller hung up could not be removed", "id", id, "cluster", cluster, "error", err, "status", a.status)
			continue
		}
		s.drop(store.Sandbox, id, cluster)
		s.Log.Info("removed a sandbox whose caller hung up before hearing of it", "id", id, "cluster", cluster)
	}
	return true
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	s.onSandbox(w, r, func(cluster string, a answer) bool {
		var snap struct {
			ID string `json:"id"`
		}
		json.Unmarshal(a.body, &snap)
		s.put(store.Snapshot, snap.ID, cluster)
		return false
	})
}

// fork makes the copies in the cluster of the sandbox: they start from a
// snapshot of its files, which is in that cluster only.
func (s *Server) fork(w http.ResponseWriter, r *http.Request) {
	s.onSandbox(w, r, func(cluster string, a answer) bool {
		var f sandbox.Fork
		json.Unmarshal(a.body, &f)
		s.put(store.Snapshot, f.SnapshotID, cluster)
		ids := make([]string, len(f.Sandboxes))
		for i, sb := range f.Sandboxes {
			ids[i] = sb.ID
			s.put(store.Sandbox, sb.ID, cluster)
		}
		return s.unheard(r, cluster, ids...)
	})
}

// onSandbox sends a POST with a JSON body to the cluster of the sandbox and
// gives a 201 answer to created, which records what it made and reports
// whether the client is gone.
func (s *Server) onSandbox(w http.ResponseWriter, r *http.Request, created func(cluster string, a answer) (gone bool)) {
	id := r.PathValue("id")
	cluster, err := s.owner(r.Context(), store.Sandbox, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	a, err := s.exchange(r.Context(), cluster, http.MethodPost, r.URL.Path, body, s.Wait)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	switch {
	case a.status == http.StatusCreated:
		if created(cluster, a) {
			return
		}
	case a.code() == "sandbox_not_found":
		s.drop(store.Sandbox, id, cluster)
	}
	relay(w, a)
}

func (s *Server) createPool(w http.ResponseWriter, r *http.Request) {
	fields, err := readBody(w, r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	n, err := s.need(r.Context(), fields)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	order, err := s.order(n)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	body, _ := json.Marshal(fields)
	// Asked for again, a pool changes its size in the daemon that has it.
	// The control service must send it there, not make a second one.
	pools, _, err := s.gather(r.Context(), store.Pool)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	order = poolFirst(order, body, pools)
	cluster, a, err := s.tryEach(r.Context(), order, "/v1/pools", body, func(answer) bool { return false })
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if a.status == http.StatusCreated || a.status == http.StatusOK {
		var p struct {
			ID string `json:"id"`
		}
		json.Unmarshal(a.body, &p)
		s.put(store.Pool, p.ID, cluster)
	}
	relay(w, a)
}

// poolFirst moves to the front of order the first cluster in it that has a
// pool of the start and shape that body asks for. A field body leaves out
// is the default of the daemon, which the control service does not know:
// a pool with any value of it matches.
func poolFirst(order []string, body []byte, pools []item) []string {
	var want struct {
		Image    string  `json:"image"`
		Snapshot string  `json:"snapshot"`
		CPUs     float64 `json:"cpus"`
		MemoryMB int     `json:"memory_mb"`
		Network  *bool   `json:"network"`
	}
	json.Unmarshal(body, &want)
	same := func(p sandbox.Pool) bool {
		start := p.Snapshot == want.Snapshot && (want.Snapshot != "" || want.Image == "" || p.Image == want.Image)
		return start && (want.CPUs == 0 || p.CPUs == want.CPUs) && (want.MemoryMB == 0 || p.MemoryMB == want.MemoryMB) &&
			p.Network == (want.Network == nil || *want.Network)
	}
	for _, c := range order {
		for _, it := range pools {
			var p sandbox.Pool
			if it.cluster == c && json.Unmarshal(it.raw, &p) == nil && same(p) {
				return append([]string{c}, slices.DeleteFunc(slices.Clone(order), func(o string) bool { return o == c })...)
			}
		}
	}
	return order
}

func (s *Server) createVolume(w http.ResponseWriter, r *http.Request) {
	fields, err := readBody(w, r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	labels, err := takePlacement(fields)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	name := stringField(fields, "name")
	// Through the control service a name is one volume: a second one of
	// the name in another cluster would make it two.
	owners, err := s.volumeOwners(r.Context(), []struct {
		Name string `json:"name"`
	}{{name}})
	if err == nil && len(owners[name]) > 0 {
		err = &apiError{http.StatusConflict, "already_exists", fmt.Sprintf("a volume named %s exists in the cluster %s", name, owners[name][0])}
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	order, err := s.order(need{Labels: labels})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	body, _ := json.Marshal(fields)
	cluster, a, err := s.tryEach(r.Context(), order, "/v1/volumes", body, func(answer) bool { return false })
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if a.status == http.StatusCreated {
		s.put(store.Volume, name, cluster)
	}
	relay(w, a)
}

// deleteVolume deletes the volume in each cluster it is in.
func (s *Server) deleteVolume(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	owners, err := s.volumeOwners(r.Context(), []struct {
		Name string `json:"name"`
	}{{name}})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if len(owners[name]) == 0 {
		s.fail(w, r, notFound[store.Volume])
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	var refused *answer
	deleted := false
	for _, c := range owners[name] {
		a, err := s.exchange(ctx, c, http.MethodDelete, idPath[store.Volume]+url.PathEscape(name), nil, s.Wait)
		switch {
		case err != nil:
			s.fail(w, r, err)
			return
		case a.status == http.StatusNoContent || a.code() == "volume_not_found":
			deleted = deleted || a.status == http.StatusNoContent
			s.drop(store.Volume, name, c)
		case refused == nil:
			refused = &a
		}
	}
	switch {
	case refused != nil:
		relay(w, *refused)
	case deleted:
		w.WriteHeader(http.StatusNoContent)
	default:
		s.fail(w, r, notFound[store.Volume])
	}
}

// item is one object of a cluster's list.
type item struct {
	cluster, key string
	created      time.Time
	raw          json.RawMessage
}

var lists = map[store.Kind]struct{ path, field, key string }{
	store.Sandbox:  {"/v1/sandboxes", "sandboxes", "id"},
	store.Snapshot: {"/v1/snapshots", "snapshots", "id"},
	store.Pool:     {"/v1/pools", "pools", "id"},
	store.Volume:   {"/v1/volumes", "volumes", "name"},
}

// gather asks every cluster for its list of one kind and records what each
// has. It returns the objects of all, and the clusters that did not answer.
func (s *Server) gather(ctx context.Context, kind store.Kind) ([]item, []string, error) {
	l := lists[kind]
	asked := time.Now()
	replies, err := s.each(ctx, http.MethodGet, l.path, nil)
	if err != nil {
		return nil, nil, err
	}
	var items []item
	var silent, answered []string
	keys := map[string][]string{}
	listedBy := map[string][]string{}
	for _, r := range replies {
		var body map[string][]json.RawMessage
		if !r.ok(http.StatusOK) || json.Unmarshal(r.body, &body) != nil {
			silent = append(silent, r.cluster)
			continue
		}
		answered = append(answered, r.cluster)
		for _, raw := range body[l.field] {
			var o map[string]any
			json.Unmarshal(raw, &o)
			key, _ := o[l.key].(string)
			created, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(o["created_at"]))
			items = append(items, item{r.cluster, key, created, raw})
			keys[r.cluster] = append(keys[r.cluster], key)
			listedBy[key] = append(listedBy[key], r.cluster)
		}
	}
	// An id that two clusters list, and that the file puts in none, goes to
	// neither: which of them has it is not known.
	unknown := map[string]bool{}
	for id, by := range listedBy {
		if kind == store.Volume || len(by) < 2 {
			continue
		}
		owners, err := s.Store.Owners(kind, id)
		if err != nil {
			return nil, nil, err
		}
		if len(owners) == 0 {
			unknown[id] = true
			s.Log.Warn("more than one cluster lists an object the control service does not know; it goes to none", "kind", kind, "id", id, "clusters", by)
		}
	}
	for _, c := range answered {
		ids := slices.DeleteFunc(keys[c], func(id string) bool { return unknown[id] })
		claimed, err := s.Store.Reconcile(kind, c, ids, asked)
		if err != nil {
			return nil, nil, err
		}
		if len(claimed) > 0 {
			s.Log.Warn("a cluster lists objects that another cluster has; the first keeps them", "kind", kind, "cluster", c, "ids", claimed)
		}
	}
	return items, silent, nil
}

// list merges the lists of all clusters, the oldest first, as a daemon
// orders its own. A cluster that did not answer is named in "unreachable".
func (s *Server) list(kind store.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, silent, err := s.gather(r.Context(), kind)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		slices.SortStableFunc(items, func(a, b item) int { return a.created.Compare(b.created) })
		out := make([]json.RawMessage, len(items))
		for i, it := range items {
			out[i] = it.raw
		}
		body := map[string]any{lists[kind].field: out}
		if len(silent) > 0 {
			body["unreachable"] = silent
		}
		writeJSON(w, http.StatusOK, body)
	}
}

// listVolumes shows a name that is in more than one cluster as one volume,
// mounted by the sandboxes of all of them.
func (s *Server) listVolumes(w http.ResponseWriter, r *http.Request) {
	items, silent, err := s.gather(r.Context(), store.Volume)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	byName := map[string]*sandbox.Volume{}
	for _, it := range items {
		var v sandbox.Volume
		json.Unmarshal(it.raw, &v)
		have := byName[v.Name]
		if have == nil {
			v.Sandboxes = append([]string{}, v.Sandboxes...)
			byName[v.Name] = &v
			continue
		}
		have.Sandboxes = append(have.Sandboxes, v.Sandboxes...)
		if v.CreatedAt.Before(have.CreatedAt) {
			have.CreatedAt = v.CreatedAt
		}
		if have.DefaultPath == "" {
			have.DefaultPath = v.DefaultPath
		}
	}
	out := []sandbox.Volume{}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		out = append(out, *byName[name])
	}
	body := map[string]any{"volumes": out}
	if len(silent) > 0 {
		body["unreachable"] = silent
	}
	writeJSON(w, http.StatusOK, body)
}

// info describes the clusters together. Each guarantee holds only if it
// holds in every cluster that answered, because a new sandbox can go to any
// of them.
func (s *Server) info(w http.ResponseWriter, r *http.Request) {
	replies, err := s.each(r.Context(), http.MethodGet, "/v1/info", nil)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := api.Info{Version: s.Version, Engine: "boxfork-control", EngineVersion: s.Version}
	answered := 0
	for _, rp := range replies {
		var i api.Info
		if !rp.ok(http.StatusOK) || json.Unmarshal(rp.body, &i) != nil {
			continue
		}
		if answered == 0 {
			out.NetworkIsolated, out.MetadataBlocked, out.Snapshots = true, true, true
		}
		answered++
		if out.Isolation != sandbox.IsolationContainer {
			out.Isolation = i.Isolation
		}
		out.NetworkIsolated = out.NetworkIsolated && i.NetworkIsolated
		out.MetadataBlocked = out.MetadataBlocked && i.MetadataBlocked
		out.Snapshots = out.Snapshots && i.Snapshots
		out.GPUs += i.GPUs
		out.Sandboxes += i.Sandboxes
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) gpus(w http.ResponseWriter, r *http.Request) {
	replies, err := s.each(r.Context(), http.MethodGet, "/v1/gpus", nil)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	all := []json.RawMessage{}
	var silent []string
	for _, rp := range replies {
		var body struct {
			GPUs []json.RawMessage `json:"gpus"`
		}
		if !rp.ok(http.StatusOK) || json.Unmarshal(rp.body, &body) != nil {
			silent = append(silent, rp.cluster)
			continue
		}
		all = append(all, body.GPUs...)
	}
	body := map[string]any{"gpus": all}
	if len(silent) > 0 {
		body["unreachable"] = silent
	}
	writeJSON(w, http.StatusOK, body)
}

// ClusterView is a cluster as GET /v1/clusters shows it.
type ClusterView struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
	// Connected is true while the cluster has a tunnel open.
	Connected bool `json:"connected"`
	// Tunnels counts its open tunnels: idle ones and those that carry a
	// request.
	Tunnels  int        `json:"tunnels"`
	LastSeen *time.Time `json:"last_seen,omitempty"`
	Version  string     `json:"version,omitempty"`
	// GPUs are as its daemon reported them when its last tunnel opened.
	GPUs []join.GPU `json:"gpus,omitempty"`
	// Sandboxes counts the sandboxes the control service puts in it.
	Sandboxes int `json:"sandboxes"`
}

func (s *Server) clusters(w http.ResponseWriter, r *http.Request) {
	all, err := s.Store.Clusters()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]ClusterView, len(all))
	for i, c := range all {
		state := s.Hub.State(c.Name)
		out[i] = ClusterView{Name: c.Name, Labels: c.Labels, Connected: state.Open > 0, Tunnels: state.Open, Version: c.Version, GPUs: c.GPUs, Sandboxes: c.Sandboxes}
		if !c.LastSeen.IsZero() {
			out[i].LastSeen = &c.LastSeen
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"clusters": out})
}

// Sweep asks every cluster for its lists now and then, so that the store
// forgets what ended by itself, such as a sandbox whose timeout ran out.
func (s *Server) Sweep(ctx context.Context, every time.Duration) {
	s.once.Do(s.init)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.Hub.Prune()
		for _, kind := range []store.Kind{store.Sandbox, store.Snapshot, store.Pool, store.Volume} {
			if _, _, err := s.gather(ctx, kind); err != nil && ctx.Err() == nil {
				s.Log.Warn("the sweep could not read the lists of the clusters", "kind", kind, "error", err)
			}
		}
	}
}

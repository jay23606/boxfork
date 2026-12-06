package router

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"boxfork/control/internal/store"
	"boxfork/internal/api"
	"boxfork/internal/gpu"
	"boxfork/internal/tools"
)

// callTool does a tool call in the cluster it is about. The daemon there
// does the call itself, so a result reads as it does from one daemon.
func (s *Server) callTool(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, ok := tools.Find(name); !ok {
		api.WriteError(w, http.StatusNotFound, "unknown_tool", tools.ErrUnknownTool.Error()+": "+name+"; GET /v1/tools lists the tools")
		return
	}
	args, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	path := "/v1/tools/" + url.PathEscape(name)
	switch name {
	case "sandbox_list":
		s.toolEverywhere(w, r, path, args, "sandboxes", "There are no sandboxes.")
	case "gpu_list":
		s.toolEverywhere(w, r, path, args, "gpus", "No cluster has a GPU.")
	case "sandbox_create":
		s.toolCreate(w, r, path, args)
	default:
		s.toolOnSandbox(w, r, path, args)
	}
}

func result(a answer) tools.Result {
	var res tools.Result
	json.Unmarshal(a.body, &res)
	return res
}

func (s *Server) toolCreate(w http.ResponseWriter, r *http.Request, path string, args []byte) {
	// Arguments that are wrong set no limit here; the daemon that gets the
	// call says what is wrong with them.
	var a struct {
		GPU      int    `json:"gpu"`
		Snapshot string `json:"snapshot"`
	}
	json.Unmarshal(args, &a)
	var n need
	if a.GPU > 0 {
		n.GPU = &gpu.Request{Count: a.GPU}
	}
	if a.Snapshot != "" {
		pin, err := s.owner(r.Context(), store.Snapshot, a.Snapshot)
		var ae *apiError
		if err != nil && !(errors.As(err, &ae) && ae.status == http.StatusNotFound) {
			s.fail(w, r, err)
			return
		}
		n.Pin = pin
	}
	order, err := s.order(n)
	var pe *placeError
	if errors.As(err, &pe) {
		// A result the model reads, as for any call that cannot be done.
		writeJSON(w, http.StatusOK, tools.Result{Text: "No sandbox was created: " + pe.Msg + ".", IsError: true, Code: pe.Code})
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	cluster, ans, err := s.tryEach(r.Context(), order, path, args, func(a answer) bool {
		res := result(a)
		return a.status == http.StatusOK && res.IsError && res.Code == "gpu_unavailable"
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if s.recordTool(r, cluster, "", ans) {
		return
	}
	relay(w, ans)
}

func (s *Server) toolOnSandbox(w http.ResponseWriter, r *http.Request, path string, args []byte) {
	var a struct {
		SandboxID string `json:"sandbox_id"`
	}
	json.Unmarshal(args, &a)
	cluster := ""
	if a.SandboxID != "" {
		var err error
		cluster, err = s.owner(r.Context(), store.Sandbox, a.SandboxID)
		var ae *apiError
		if err != nil && !(errors.As(err, &ae) && ae.status == http.StatusNotFound) {
			s.fail(w, r, err)
			return
		}
	}
	if cluster == "" {
		// No sandbox, or one no cluster has: any daemon says so in the
		// words of a result.
		var err error
		if cluster, err = s.anyCluster(); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	ans, err := s.exchange(r.Context(), cluster, http.MethodPost, path, args, s.Wait)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if s.recordTool(r, cluster, a.SandboxID, ans) {
		return
	}
	relay(w, ans)
}

// recordTool records what a tool call made and removed in its cluster. It
// reports whether the client is gone, after it removed the sandboxes the
// call made for it.
func (s *Server) recordTool(r *http.Request, cluster, sandboxID string, a answer) bool {
	if a.status != http.StatusOK {
		return false
	}
	res := result(a)
	for _, id := range res.Created {
		s.put(store.Sandbox, id, cluster)
	}
	for _, id := range res.Removed {
		s.drop(store.Sandbox, id, cluster)
	}
	if res.Code == tools.CodeSandboxNotFound && sandboxID != "" {
		s.drop(store.Sandbox, sandboxID, cluster)
	}
	if data, ok := res.Data.(map[string]any); ok && !res.IsError {
		if snap, ok := data["snapshot_id"].(string); ok {
			s.put(store.Snapshot, snap, cluster)
		}
	}
	return len(res.Created) > 0 && s.unheard(r, cluster, res.Created...)
}

// anyCluster returns a connected cluster, or one that joined if none is.
func (s *Server) anyCluster() (string, error) {
	all, err := s.candidates()
	if err != nil {
		return "", err
	}
	if len(all) == 0 {
		return "", &apiError{http.StatusServiceUnavailable, "cluster_unavailable", "no cluster has joined the control service"}
	}
	for _, c := range all {
		if c.Connected {
			return c.Name, nil
		}
	}
	return all[0].Name, nil
}

// toolEverywhere does a list call in every cluster and joins the results.
func (s *Server) toolEverywhere(w http.ResponseWriter, r *http.Request, path string, args []byte, field, none string) {
	replies, err := s.each(r.Context(), http.MethodPost, path, args)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var texts, silent []string
	items := []any{}
	for _, rp := range replies {
		if !rp.ok(http.StatusOK) {
			silent = append(silent, rp.cluster)
			continue
		}
		res := result(rp.answer)
		if res.IsError {
			// Arguments that one daemon refuses, all refuse.
			relay(w, rp.answer)
			return
		}
		data, _ := res.Data.(map[string]any)
		if list, _ := data[field].([]any); len(list) > 0 {
			texts = append(texts, res.Text)
			items = append(items, list...)
		}
	}
	out := tools.Result{Text: strings.Join(texts, "\n"), Data: map[string]any{field: items}}
	if len(texts) == 0 {
		out.Text = none
	}
	if len(silent) > 0 {
		out.Text += "\nThese clusters did not answer, and what they have is not in this list: " + strings.Join(silent, ", ") + "."
	}
	writeJSON(w, http.StatusOK, out)
}

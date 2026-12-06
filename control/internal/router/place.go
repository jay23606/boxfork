package router

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"boxfork/internal/gpu"
	"boxfork/internal/join"
)

// need is what a new object asks of the cluster it goes to.
type need struct {
	// Labels must all be labels of the cluster, with the same values.
	Labels map[string]string
	// GPU, if set, needs that many GPUs of the model in the cluster.
	GPU *gpu.Request
	// Pin, if set, is the one cluster it can go to: the one of the snapshot
	// it starts from.
	Pin string
	// Volumes are the clusters each mounted volume is in. A volume the
	// control service knows in no cluster sets no limit; the daemon that
	// gets the sandbox answers for it.
	Volumes map[string][]string
}

// candidate is a cluster as placement sees it.
type candidate struct {
	Name      string
	Labels    map[string]string
	GPUs      []join.GPU
	Connected bool
	Sandboxes int
}

// placeError means no cluster can take the object. Code is the API's code:
// no_cluster, or gpu_unavailable.
type placeError struct{ Code, Msg string }

func (e *placeError) Error() string { return e.Msg }

// place returns the clusters that can take the object, the best first. The
// caller tries them in turn: the daemon of each has the last word.
//
// Connected clusters come first. A GPU request goes first where most GPUs
// of the model are free. Other requests go first where there are no GPUs,
// to keep GPU machines for GPU work, then where fewest sandboxes are.
func place(n need, all []candidate) ([]string, error) {
	var fit []candidate
	for _, c := range all {
		if matches(c.Labels, n.Labels) && (n.Pin == "" || c.Name == n.Pin) && holds(c.Name, n.Volumes) {
			fit = append(fit, c)
		}
	}
	if len(fit) == 0 {
		return nil, &placeError{Code: "no_cluster", Msg: noFit(n, all)}
	}
	if n.GPU != nil {
		fit = slices.DeleteFunc(fit, func(c candidate) bool { total, _ := count(c.GPUs, *n.GPU); return total < n.GPU.Count })
		if len(fit) == 0 {
			return nil, &placeError{Code: "gpu_unavailable", Msg: fmt.Sprintf("no cluster that matches has %s; GET /v1/clusters lists the GPUs of each", gpuWords(*n.GPU))}
		}
	}
	slices.SortStableFunc(fit, func(a, b candidate) int {
		if a.Connected != b.Connected {
			if a.Connected {
				return -1
			}
			return 1
		}
		if n.GPU != nil {
			_, fa := count(a.GPUs, *n.GPU)
			_, fb := count(b.GPUs, *n.GPU)
			if fa != fb {
				return fb - fa
			}
		} else {
			if d := len(a.GPUs) - len(b.GPUs); d != 0 {
				return d
			}
			if d := a.Sandboxes - b.Sandboxes; d != 0 {
				return d
			}
		}
		return strings.Compare(a.Name, b.Name)
	})
	out := make([]string, len(fit))
	for i, c := range fit {
		out[i] = c.Name
	}
	return out, nil
}

func matches(labels, want map[string]string) bool {
	for k, v := range want {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func holds(cluster string, volumes map[string][]string) bool {
	for _, in := range volumes {
		if len(in) > 0 && !slices.Contains(in, cluster) {
			return false
		}
	}
	return true
}

// count returns how many of the GPUs are of the model asked for, and how
// many of those are free. The test is the GPU allocator's: the model is a
// part of the name, in any case, and each has the memory asked for.
func count(gpus []join.GPU, req gpu.Request) (total, free int) {
	for _, g := range gpus {
		if (req.Model == "" || strings.Contains(strings.ToLower(g.Name), strings.ToLower(req.Model))) && g.MemoryMB >= req.MinMemoryMB {
			total++
			if g.Free {
				free++
			}
		}
	}
	return total, free
}

func gpuWords(req gpu.Request) string {
	s := fmt.Sprintf("%d GPU", req.Count)
	if req.Count != 1 {
		s += "s"
	}
	if req.Model != "" {
		s += " of the model " + req.Model
	}
	if req.MinMemoryMB > 0 {
		s += fmt.Sprintf(" with %d MiB or more", req.MinMemoryMB)
	}
	return s
}

func noFit(n need, all []candidate) string {
	if len(all) == 0 {
		return "no cluster has joined the control service yet"
	}
	var asked []string
	for _, k := range slices.Sorted(maps.Keys(n.Labels)) {
		asked = append(asked, k+"="+n.Labels[k])
	}
	if n.Pin != "" {
		asked = append(asked, "the cluster "+n.Pin+", where its snapshot is")
	}
	for _, v := range slices.Sorted(maps.Keys(n.Volumes)) {
		if len(n.Volumes[v]) > 0 {
			asked = append(asked, "the volume "+v+" (in "+strings.Join(n.Volumes[v], ", ")+")")
		}
	}
	var have []string
	for _, c := range all {
		var labels []string
		for _, k := range slices.Sorted(maps.Keys(c.Labels)) {
			labels = append(labels, k+"="+c.Labels[k])
		}
		have = append(have, c.Name+" ("+strings.Join(labels, ", ")+")")
	}
	return "no cluster has " + strings.Join(asked, " and ") + "; the clusters are: " + strings.Join(have, "; ")
}

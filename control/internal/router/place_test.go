package router

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"boxfork/internal/gpu"
	"boxfork/internal/join"
)

func gpus(name string, total, free int) []join.GPU {
	out := make([]join.GPU, total)
	for i := range out {
		out[i] = join.GPU{Name: name, MemoryMB: 40960, Free: i < free}
	}
	return out
}

func TestPlace(t *testing.T) {
	all := []candidate{
		{Name: "a-gpu", Labels: map[string]string{"cloud": "aws", "region": "eu"}, GPUs: gpus("NVIDIA A100", 4, 1), Connected: true},
		{Name: "b-gpu", Labels: map[string]string{"cloud": "gcp", "region": "us"}, GPUs: gpus("NVIDIA H100 80GB", 2, 2), Connected: true},
		{Name: "c-cpu", Labels: map[string]string{"cloud": "aws", "region": "eu"}, Connected: true, Sandboxes: 7},
		{Name: "d-cpu", Labels: map[string]string{"cloud": "gcp", "region": "eu"}, Connected: true, Sandboxes: 3},
		{Name: "e-cpu", Labels: map[string]string{"cloud": "aws", "region": "eu"}, Sandboxes: 0},
	}
	for _, c := range []struct {
		name string
		need need
		want []string
		code string
	}{
		// Without a GPU: the fewest GPUs first, then the fewest sandboxes; one not
		// connected last.
		{"cpu", need{}, []string{"d-cpu", "c-cpu", "b-gpu", "a-gpu", "e-cpu"}, ""},
		{"labels", need{Labels: map[string]string{"cloud": "aws"}}, []string{"c-cpu", "a-gpu", "e-cpu"}, ""},
		{"two labels", need{Labels: map[string]string{"cloud": "gcp", "region": "eu"}}, []string{"d-cpu"}, ""},
		{"a label no cluster has", need{Labels: map[string]string{"zone": "x"}}, nil, "no_cluster"},
		{"a value no cluster has", need{Labels: map[string]string{"cloud": "azure"}}, nil, "no_cluster"},
		// With a GPU: only clusters that have the model, the most free first.
		{"gpu", need{GPU: &gpu.Request{Count: 1}}, []string{"b-gpu", "a-gpu"}, ""},
		{"gpu model", need{GPU: &gpu.Request{Count: 1, Model: "a100"}}, []string{"a-gpu"}, ""},
		{"gpu memory", need{GPU: &gpu.Request{Count: 1, MinMemoryMB: 50000}}, nil, "gpu_unavailable"},
		// Four in total: a-gpu has them, though one only is free now. Its
		// daemon has the last word.
		{"gpu count", need{GPU: &gpu.Request{Count: 4}}, []string{"a-gpu"}, ""},
		{"too many gpus", need{GPU: &gpu.Request{Count: 5}}, nil, "gpu_unavailable"},
		{"gpu where there is none", need{GPU: &gpu.Request{Count: 1}, Labels: map[string]string{"region": "eu", "cloud": "gcp"}}, nil, "gpu_unavailable"},
		// A snapshot pins the cluster; so do volumes.
		{"pin", need{Pin: "c-cpu"}, []string{"c-cpu"}, ""},
		{"pin against labels", need{Pin: "c-cpu", Labels: map[string]string{"cloud": "gcp"}}, nil, "no_cluster"},
		{"volume", need{Volumes: map[string][]string{"data": {"e-cpu", "a-gpu"}}}, []string{"a-gpu", "e-cpu"}, ""},
		{"two volumes", need{Volumes: map[string][]string{"data": {"e-cpu", "a-gpu"}, "models": {"a-gpu"}}}, []string{"a-gpu"}, ""},
		{"a volume nobody knows", need{Volumes: map[string][]string{"new": nil}}, []string{"d-cpu", "c-cpu", "b-gpu", "a-gpu", "e-cpu"}, ""},
	} {
		got, err := place(c.need, all)
		var pe *placeError
		switch {
		case c.code != "" && (!errors.As(err, &pe) || pe.Code != c.code):
			t.Errorf("%s: %v %v, want the code %s", c.name, got, err, c.code)
		case c.code == "" && (err != nil || !slices.Equal(got, c.want)):
			t.Errorf("%s: %v %v, want %v", c.name, got, err, c.want)
		}
	}
	if _, err := place(need{}, nil); err == nil || !strings.Contains(err.Error(), "no cluster has joined") {
		t.Errorf("no clusters: %v", err)
	}
	_, err := place(need{Labels: map[string]string{"cloud": "azure"}, Pin: "c-cpu"}, all)
	if err == nil || !strings.Contains(err.Error(), "cloud=azure and the cluster c-cpu") || !strings.Contains(err.Error(), "d-cpu (cloud=gcp, region=eu)") {
		t.Errorf("the words of no_cluster: %v", err)
	}
}

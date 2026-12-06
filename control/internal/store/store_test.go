package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"boxfork/internal/join"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestTokens(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "control.db"))
	if err := s.SetToken("gpu-eu", "first", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckToken("gpu-eu", "first"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ cluster, token string }{{"gpu-eu", "wrong"}, {"gpu-eu", ""}, {"nobody", "first"}} {
		if err := s.CheckToken(c.cluster, c.token); !errors.Is(err, ErrRefused) {
			t.Errorf("%s with %q: %v", c.cluster, c.token, err)
		}
	}
	// A new token replaces the old one; done twice it is the same.
	for range 2 {
		if err := s.SetToken("gpu-eu", "second", nil); err != nil {
			t.Fatal(err)
		}
	}
	if s.CheckToken("gpu-eu", "first") == nil || s.CheckToken("gpu-eu", "second") != nil {
		t.Fatal("the new token did not replace the old one")
	}
	if err := s.SetToken("Not_A_Name", "t", nil); err == nil {
		t.Fatal("a name that is not a DNS label was taken")
	}
}

func TestSeen(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "control.db"))
	if err := s.Seen(join.Hello{Cluster: "cpu"}, time.Now()); !errors.Is(err, ErrRefused) {
		t.Fatalf("a cluster without a token: %v", err)
	}
	s.SetToken("cpu", "t", nil)
	s.SetToken("gpu", "t", nil)
	at := time.UnixMilli(1_700_000_000_000)
	hello := join.Hello{Cluster: "gpu", Labels: map[string]string{"cloud": "gcp"}, Version: "1.2", GPUs: []join.GPU{{Name: "NVIDIA A100", MemoryMB: 40960, Free: true}}}
	if err := s.Seen(hello, at); err != nil {
		t.Fatal(err)
	}
	s.Put(Sandbox, "sbx_1", "gpu", at)
	got, err := s.Clusters()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "cpu" || !got[0].LastSeen.IsZero() || len(got[0].Labels) != 0 {
		t.Fatalf("clusters %+v", got)
	}
	g := got[1]
	if g.Name != "gpu" || g.Labels["cloud"] != "gcp" || g.Version != "1.2" || !g.LastSeen.Equal(at) || g.Sandboxes != 1 ||
		len(g.GPUs) != 1 || g.GPUs[0] != hello.GPUs[0] {
		t.Fatalf("gpu cluster %+v", g)
	}
	// A new token keeps what the cluster reported.
	s.SetToken("gpu", "new", nil)
	got, _ = s.Clusters()
	if got[1].Labels["cloud"] != "gcp" {
		t.Fatalf("after a new token: %+v", got[1])
	}
}

// Labels given with the token are the only labels the cluster may report.
// Without them, it reports what it likes.
func TestFixedLabels(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "control.db"))
	if err := s.SetToken("eu", "t", map[string]string{"region": "eu"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToken("free", "t", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, labels := range []map[string]string{nil, {"region": "us"}, {"region": "eu", "cloud": "aws"}} {
		if err := s.Seen(join.Hello{Cluster: "eu", Labels: labels}, now); !errors.Is(err, ErrLabels) {
			t.Errorf("eu reported %v: %v", labels, err)
		}
	}
	if c, _ := s.Clusters(); !c[0].LastSeen.IsZero() || len(c[0].Labels) != 0 {
		t.Fatalf("a refused Hello was recorded: %+v", c[0])
	}
	if err := s.Seen(join.Hello{Cluster: "eu", Labels: map[string]string{"region": "eu"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Seen(join.Hello{Cluster: "free", Labels: map[string]string{"region": "us"}}, now); err != nil {
		t.Fatal(err)
	}
	// A new token sets the labels again: none frees them, some fix them.
	s.SetToken("eu", "t", nil)
	s.SetToken("free", "t", map[string]string{"cloud": "aws"})
	if err := s.Seen(join.Hello{Cluster: "eu", Labels: map[string]string{"region": "us"}}, now); err != nil {
		t.Fatalf("eu after a token without labels: %v", err)
	}
	if err := s.Seen(join.Hello{Cluster: "free", Labels: map[string]string{"region": "us"}}, now); !errors.Is(err, ErrLabels) {
		t.Fatalf("free after a token with labels: %v", err)
	}
	if err := s.SetToken("eu", "t", map[string]string{"a b": "c"}); err == nil {
		t.Fatal("a label that is not permitted was taken")
	}
}

func TestObjects(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "control.db"))
	s.SetToken("a", "t", nil)
	s.SetToken("b", "t", nil)
	now := time.Now()
	owners := func(kind Kind, id string) []string {
		t.Helper()
		o, err := s.Owners(kind, id)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	// The same write twice is one row.
	for range 2 {
		if err := s.Put(Sandbox, "sbx_1", "a", now); err != nil {
			t.Fatal(err)
		}
	}
	if o := owners(Sandbox, "sbx_1"); !slices.Equal(o, []string{"a"}) {
		t.Fatalf("owners %v", o)
	}
	// A sandbox is in one cluster, the first that had it: another cluster
	// that names its id does not take it.
	if err := s.Put(Sandbox, "sbx_1", "b", now.Add(time.Second)); !errors.Is(err, ErrClaimed) {
		t.Fatalf("b took a's sandbox: %v", err)
	}
	if o := owners(Sandbox, "sbx_1"); !slices.Equal(o, []string{"a"}) {
		t.Fatalf("after b named it: %v", o)
	}
	// A volume name can be in two, the one seen last first.
	s.Put(Volume, "models", "a", now)
	s.Put(Volume, "models", "b", now.Add(time.Second))
	if o := owners(Volume, "models"); !slices.Equal(o, []string{"b", "a"}) {
		t.Fatalf("volume owners %v", o)
	}
	// Kinds do not mix.
	if o := owners(Snapshot, "sbx_1"); o != nil {
		t.Fatalf("a snapshot with a sandbox's id: %v", o)
	}
	if err := s.Put(Sandbox, "sbx_2", "nowhere", now); err == nil {
		t.Fatal("an object in a cluster that does not exist was taken")
	}
	s.Drop(Sandbox, "sbx_1", "a")
	s.Drop(Sandbox, "sbx_1", "a")
	if o := owners(Sandbox, "sbx_1"); o != nil {
		t.Fatalf("after a drop: %v", o)
	}

	// A forgotten cluster takes its objects with it, and cannot join.
	s.Put(Sandbox, "sbx_3", "a", now)
	if was, err := s.Forget("a"); !was || err != nil {
		t.Fatalf("forget: %v %v", was, err)
	}
	if was, _ := s.Forget("a"); was {
		t.Fatal("a cluster was forgotten twice")
	}
	if o := owners(Sandbox, "sbx_3"); o != nil {
		t.Fatalf("an object of a forgotten cluster: %v", o)
	}
	if o := owners(Volume, "models"); !slices.Equal(o, []string{"b"}) {
		t.Fatalf("volume owners after a forget: %v", o)
	}
	if err := s.CheckToken("a", "t"); !errors.Is(err, ErrRefused) {
		t.Fatalf("the token of a forgotten cluster: %v", err)
	}
}

func TestReconcile(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "control.db"))
	s.SetToken("a", "t", nil)
	s.SetToken("b", "t", nil)
	long := time.Now().Add(-time.Hour)
	s.Put(Sandbox, "gone", "a", long)
	s.Put(Sandbox, "kept", "a", long)
	s.Put(Sandbox, "other", "b", long)
	asked := time.Now()
	// Made after the list was asked for, so not in it: it stays.
	s.Put(Sandbox, "fresh", "a", asked.Add(time.Millisecond))
	if claimed, err := s.Reconcile(Sandbox, "a", []string{"kept", "new"}, asked); err != nil || claimed != nil {
		t.Fatalf("claimed %v, %v", claimed, err)
	}
	for id, want := range map[string][]string{"gone": nil, "kept": {"a"}, "new": {"a"}, "fresh": {"a"}, "other": {"b"}} {
		if o, _ := s.Owners(Sandbox, id); !slices.Equal(o, want) {
			t.Errorf("%s: %v, want %v", id, o, want)
		}
	}
	// An empty list forgets all of the cluster's older ones.
	if _, err := s.Reconcile(Sandbox, "b", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if o, _ := s.Owners(Sandbox, "other"); o != nil {
		t.Fatalf("after an empty list: %v", o)
	}
	// b lists a's sandbox: a keeps it, and the list says so.
	if claimed, err := s.Reconcile(Sandbox, "b", []string{"kept"}, time.Now()); err != nil || !slices.Equal(claimed, []string{"kept"}) {
		t.Fatalf("claimed %v, %v", claimed, err)
	}
	if o, _ := s.Owners(Sandbox, "kept"); !slices.Equal(o, []string{"a"}) {
		t.Fatalf("b took a's sandbox by listing it: %v", o)
	}
	// A volume name can be in more than one cluster.
	s.Reconcile(Volume, "a", []string{"models"}, time.Now())
	if claimed, _ := s.Reconcile(Volume, "b", []string{"models"}, time.Now()); claimed != nil {
		t.Fatalf("a volume of two clusters: %v", claimed)
	}
	if o, _ := s.Owners(Volume, "models"); len(o) != 2 {
		t.Fatalf("volume owners %v", o)
	}
}

// What one process wrote, the next one reads: the file is the state.
func TestTheFileOutlivesTheProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.SetToken("a", "tok", nil)
	s.Seen(join.Hello{Cluster: "a", Labels: map[string]string{"region": "eu"}}, time.Now())
	s.Put(Sandbox, "sbx_1", "a", time.Now())
	s.Close()

	again := open(t, path)
	if err := again.CheckToken("a", "tok"); err != nil {
		t.Fatal(err)
	}
	if o, _ := again.Owners(Sandbox, "sbx_1"); !slices.Equal(o, []string{"a"}) {
		t.Fatalf("owners after a reopen: %v", o)
	}
	if c, _ := again.Clusters(); len(c) != 1 || c[0].Labels["region"] != "eu" {
		t.Fatalf("clusters after a reopen: %+v", c)
	}
}

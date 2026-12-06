package kubeengine

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"boxfork/internal/sandbox"
	"boxfork/operator/api/v1alpha1"
)

func TestFoundListsRunningSandboxesMadeOutsideTheEngine(t *testing.T) {
	cpu := resource.MustParse("500m")
	made := metav1.NewTime(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	byHand := func(name string, f func(*v1alpha1.Sandbox)) *v1alpha1.Sandbox {
		sb := &v1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, CreationTimestamp: made},
			Spec:       v1alpha1.SandboxSpec{Image: "python:3.12", CPU: &cpu, MemoryMB: 512},
			Status:     v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, Runtime: "gvisor"},
		}
		if f != nil {
			f(sb)
		}
		return sb
	}
	b := newBed(t, nil,
		byHand("demo", nil),
		byHand("plain", func(sb *v1alpha1.Sandbox) {
			sb.Status.Runtime = ""
			sb.Spec.Network = v1alpha1.NetworkNone
			sb.Labels = map[string]string{v1alpha1.LabelCreatedBy: "someone-else"}
		}),
		byHand("waiting", func(sb *v1alpha1.Sandbox) { sb.Status.Phase = v1alpha1.PhasePending }),
		byHand("ended", func(sb *v1alpha1.Sandbox) { sb.Status.Phase = v1alpha1.PhaseSucceeded }),
		byHand("going", func(sb *v1alpha1.Sandbox) {
			now := metav1.Now()
			sb.DeletionTimestamp, sb.Finalizers = &now, []string{"test/hold"}
		}),
	)
	own, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}

	found, err := b.e.Found(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]sandbox.Found{}
	for _, f := range found {
		got[f.ContainerID] = f
	}
	if len(got) != 2 {
		t.Fatalf("found %+v, want demo and plain", found)
	}
	demo := got["demo"]
	if demo.Image != "python:3.12" || demo.CPUs != 0.5 || demo.MemoryMB != 512 || !demo.Network ||
		demo.Isolation != sandbox.IsolationGVisor || !demo.CreatedAt.Equal(made.Time) {
		t.Errorf("demo: %+v", demo)
	}
	// It asks for no network, but nothing keeps it off: no gVisor without
	// network, and no network policy seen enforced.
	if plain := got["plain"]; plain.Isolation != sandbox.IsolationContainer || !plain.Network {
		t.Errorf("plain: %+v", plain)
	}
	if _, ok := got[own]; ok {
		t.Error("the engine's own Sandbox is among those found")
	}
}

func TestFoundWaitsForThePolicyOnceTheNetworkEnforcesIt(t *testing.T) {
	byHand := func(name string, applies *bool) *v1alpha1.Sandbox {
		sb := &v1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       v1alpha1.SandboxSpec{Image: "python:3.12"},
			Status:     v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning},
		}
		if applies != nil {
			policy(sb, *applies)
		}
		return sb
	}
	yes, no := true, false
	b := newBed(t, nil, byHand("applies", &yes), byHand("not-yet", &no), byHand("unprobed", nil))
	names := func() string {
		t.Helper()
		found, err := b.e.Found(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var n []string
		for _, f := range found {
			n = append(n, f.ContainerID)
		}
		slices.Sort(n)
		return strings.Join(n, " ")
	}
	if got := names(); got != "applies not-yet unprobed" {
		t.Errorf("before the network was proven: %q", got)
	}
	b.e.guarded.Store(true)
	if got := names(); got != "applies" {
		t.Errorf("after: %q, want only the Sandbox the policy applies to", got)
	}
}

// A Sandbox made with kubectl that moves off a drained node has no network
// policy seen on its next pod until the move ends. It stays found meanwhile,
// so its ID keeps working: a command waits for the move, which ends only
// under the policy.
func TestFoundKeepsASandboxThatMoves(t *testing.T) {
	byHand := func(name string, step v1alpha1.MoveStep) *v1alpha1.Sandbox {
		sb := &v1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       v1alpha1.SandboxSpec{Image: "python:3.12"},
			Status: v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, Moves: 1,
				Move: &v1alpha1.SandboxMove{Step: step, From: "node-a"}},
		}
		policy(sb, false)
		return sb
	}
	b := newBed(t, nil, byHand("starting", v1alpha1.MoveStarting), byHand("saving", v1alpha1.MoveSaving),
		byHand("failed", v1alpha1.MoveFailed))
	b.e.guarded.Store(true)
	found, err := b.e.Found(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, f := range found {
		n = append(n, f.ContainerID)
	}
	slices.Sort(n)
	if got := strings.Join(n, " "); got != "saving starting" {
		t.Errorf("found %q, want the two that move, and not the one whose move failed without the policy", got)
	}
}

// A Sandbox made with kubectl is shown without network only where that holds:
// under gVisor without network, or under a network policy seen enforced.
func TestFoundSaysNoNetworkOnlyWhereItHolds(t *testing.T) {
	byHand := func(name, runtime string) *v1alpha1.Sandbox {
		return &v1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       v1alpha1.SandboxSpec{Image: "python:3.12", Network: v1alpha1.NetworkNone},
			Status:     v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, Runtime: runtime},
		}
	}
	b := newBed(t, nil, byHand("offline", "gvisor-offline"), byHand("policy", "gvisor"))
	got := func() map[string]sandbox.Found {
		t.Helper()
		found, err := b.e.Found(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]sandbox.Found{}
		for _, f := range found {
			m[f.ContainerID] = f
		}
		return m
	}
	f := got()
	if o := f["offline"]; o.Network || o.Isolation != sandbox.IsolationGVisor {
		t.Errorf("under gVisor without network: %+v", o)
	}
	if p := f["policy"]; !p.Network {
		t.Errorf("under a policy nobody saw enforced: %+v", p)
	}
	b.e.guarded.Store(true)
	for _, n := range []string{"offline", "policy"} {
		sb := b.sandbox(n)
		policy(sb, true)
		if err := b.c.Status().Update(ctx, sb); err != nil {
			t.Fatal(err)
		}
	}
	if p := got()["policy"]; p.Network {
		t.Errorf("under a policy seen enforced: %+v", p)
	}
}

// A Sandbox runs under gVisor only where its pod was made with a gVisor
// RuntimeClass and the Sandbox asks for one: its status alone, which others
// can write, does not make it so.
func TestFoundSaysGVisorOnlyWhereTheSandboxAsksForIt(t *testing.T) {
	runc := "runc"
	b := newBed(t, nil,
		running("gvisor", nil),
		running("offline", func(sb *v1alpha1.Sandbox) {
			sb.Spec.RuntimeClassName, sb.Status.Runtime = ptr(v1alpha1.OfflineRuntimeClass), v1alpha1.OfflineRuntimeClass
		}),
		running("says-gvisor", func(sb *v1alpha1.Sandbox) { sb.Spec.RuntimeClassName = &runc }),
		running("runc", func(sb *v1alpha1.Sandbox) { sb.Spec.RuntimeClassName, sb.Status.Runtime = &runc, runc }),
		running("node", func(sb *v1alpha1.Sandbox) { sb.Spec.RuntimeClassName, sb.Status.Runtime = ptr(""), "" }),
	)
	found, err := b.e.Found(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range found {
		got[f.ContainerID] = f.Isolation
	}
	want := map[string]string{
		"gvisor": sandbox.IsolationGVisor, "offline": sandbox.IsolationGVisor,
		"says-gvisor": sandbox.IsolationContainer, "runc": sandbox.IsolationContainer, "node": sandbox.IsolationContainer,
	}
	if !maps.Equal(got, want) {
		t.Errorf("isolation: %v, want %v", got, want)
	}
}

func running(name string, f func(*v1alpha1.Sandbox)) *v1alpha1.Sandbox {
	sb := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       v1alpha1.SandboxSpec{Image: "python:3.12"},
		Status:     v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, Runtime: v1alpha1.DefaultRuntimeClass},
	}
	if f != nil {
		f(sb)
	}
	return sb
}

func ptr(s string) *string { return &s }

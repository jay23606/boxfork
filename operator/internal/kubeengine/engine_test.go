package kubeengine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	utilexec "k8s.io/client-go/util/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
	"boxfork/operator/api/v1alpha1"
)

const (
	ns      = "boxfork"
	release = "bf"
)

// operator stands in for boxfork-operator: what it does to a Sandbox's
// status right after the Sandbox is made.
type operator func(*v1alpha1.Sandbox)

func runs(sb *v1alpha1.Sandbox) {
	sb.Status.Phase = v1alpha1.PhaseRunning
	sb.Status.PodName = sb.Name
	sb.Status.PodIP = "10.244.0.9"
	if rc := sb.RuntimeClass(); rc != nil {
		sb.Status.Runtime = *rc
	}
}

// policy sets the condition the operator gives a running pod it probed.
func policy(sb *v1alpha1.Sandbox, applies bool) {
	c := metav1.Condition{Type: v1alpha1.ConditionNetworkPolicy, Status: metav1.ConditionFalse, Reason: "NotYetEnforced", LastTransitionTime: metav1.Now()}
	if applies {
		c.Status, c.Reason = metav1.ConditionTrue, "Enforced"
	}
	meta.SetStatusCondition(&sb.Status.Conditions, c)
}

// guarded runs, and the operator saw the network policy in effect on the pod.
func guarded(sb *v1alpha1.Sandbox) {
	runs(sb)
	policy(sb, true)
}

// execFunc stands in for a process run in a pod.
type execFunc func(ctx context.Context, pod string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error

func (f execFunc) Stream(ctx context.Context, namespace, pod, container string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if namespace != ns || container != v1alpha1.ContainerName {
		return fmt.Errorf("exec in %s/%s container %s", namespace, pod, container)
	}
	return f(ctx, pod, argv, stdin, stdout, stderr)
}

type bed struct {
	t    *testing.T
	c    client.WithWatch
	e    *Engine
	mu   sync.Mutex
	op   operator
	nmk  int // Sandboxes made
	nuid int
	// For the network check: what a sandbox gets when it dials the
	// Kubernetes API server, and what this process gets.
	apiSees    string
	apiErr     error
	listenSays string
	// Whether the helper's listener in sandbox a takes connections. It
	// does from its "OK" until its input ends.
	listening bool
	// bindsLate: the listener says "OK" but takes no connections until
	// probing sets listening.
	bindsLate bool
	// probing, if set, runs when a sandbox dials addr, before it gets its
	// answer.
	probing func(addr string)
}

// setListening says whether the listener in sandbox a takes connections.
func (b *bed) setListening(up bool) {
	b.mu.Lock()
	b.listening = up
	b.mu.Unlock()
}

func (b *bed) isListening() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.listening
}

func newBed(t *testing.T, ex execFunc, objs ...client.Object) *bed {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	b := &bed{t: t, op: runs}
	b.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&v1alpha1.Sandbox{}, &v1alpha1.SandboxSnapshot{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			sb, ok := obj.(*v1alpha1.Sandbox)
			if ok && sb.UID == "" {
				b.mu.Lock()
				b.nuid++
				sb.UID = types.UID(fmt.Sprintf("uid-%d", b.nuid))
				b.mu.Unlock()
			}
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			if !ok {
				return nil
			}
			// The operator's pod for it, which the Sandbox controls.
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sb.Name, Namespace: sb.Namespace}}
			if err := c.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			yes := true
			pod.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(), Kind: "Sandbox", Name: sb.Name, UID: sb.UID, Controller: &yes,
			}}
			if err := c.Create(ctx, pod); err != nil {
				return err
			}
			b.mu.Lock()
			b.nmk++
			op := b.op
			b.mu.Unlock()
			if op == nil {
				return nil
			}
			cp := sb.DeepCopy()
			op(cp)
			return c.Status().Update(ctx, cp)
		}}).Build()
	if ex == nil {
		ex = func(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error { return nil }
	}
	e, err := New(Config{Client: b.c, Namespace: ns, Release: release, Exec: ex, ProbeImage: "ubuntu:24.04", NetworkPolicy: "boxfork-sandboxes", APIServer: apiServer, Poll: 5 * time.Millisecond, StartTimeout: 2 * time.Second, RemoveTimeout: 2 * time.Second, CloseGrace: 100 * time.Millisecond, PolicyWait: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	b.e = e
	return b
}

func (b *bed) sandbox(name string) *v1alpha1.Sandbox {
	b.t.Helper()
	var sb v1alpha1.Sandbox
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &sb); err != nil {
		b.t.Fatal(err)
	}
	return &sb
}

func (b *bed) setStatus(name string, f func(*v1alpha1.SandboxStatus)) {
	b.t.Helper()
	sb := b.sandbox(name)
	f(&sb.Status)
	if err := b.c.Status().Update(context.Background(), sb); err != nil {
		b.t.Fatal(err)
	}
}

func spec(name string) engine.CreateSpec {
	return engine.CreateSpec{
		Name: name, Image: "ubuntu:24.04", Entrypoint: []string{guest.Path, "init"},
		Env:    map[string]string{"NVIDIA_VISIBLE_DEVICES": "void"},
		Labels: map[string]string{"boxfork.managed": "true", "boxfork.id": "sbx_abc", "boxfork.gpus": ""},
		CPUs:   1.5, MemoryMB: 1024, ShmMB: 512, PidsLimit: 4096, Runtime: "runsc", Network: "boxfork",
		Mounts: []engine.Mount{{Volume: "boxfork-vol-data_1", Path: "/data", ReadOnly: true}},
	}
}

var ctx = context.Background()

func TestCreateMakesTheSandboxTheOperatorRuns(t *testing.T) {
	b := newBed(t, nil)
	id, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	if errs := validation.IsDNS1123Subdomain(id); len(errs) > 0 || len(id) > 63 || !strings.HasPrefix(id, "boxfork-sbx-abc-") {
		t.Fatalf("id %q: %v", id, errs)
	}
	sb := b.sandbox(id)
	if sb.Labels[v1alpha1.LabelCreatedBy] != v1alpha1.CreatedByAPI {
		t.Errorf("labels: %v", sb.Labels)
	}
	s := sb.Spec
	if s.Image != "ubuntu:24.04" || strings.Join(s.Command, " ") != guest.Path+" init" || s.Env["NVIDIA_VISIBLE_DEVICES"] != "void" {
		t.Errorf("spec: %+v", s)
	}
	if s.CPU.MilliValue() != 1500 || s.MemoryMB != 1024 || s.ShmMB != 512 || s.PidsLimit != 4096 {
		t.Errorf("resources: %+v", s)
	}
	if s.RuntimeClassName == nil || *s.RuntimeClassName != "gvisor" || s.Network != v1alpha1.NetworkDefault {
		t.Errorf("runtime %v network %q", s.RuntimeClassName, s.Network)
	}
	if s.Labels["boxfork.id"] != "sbx_abc" || s.Labels["boxfork.gpus"] != "" || len(s.Labels) != 3 {
		t.Errorf("boxfork labels: %v", s.Labels)
	}
	if len(s.Volumes) != 1 || s.Volumes[0].Name != objectName("boxfork-vol-data_1") || s.Volumes[0].MountPath != "/data" || !s.Volumes[0].ReadOnly {
		t.Errorf("volumes: %+v", s.Volumes)
	}

	plain := spec("boxfork-check-x")
	plain.Runtime, plain.Network, plain.GPU = "", "none", &engine.GPURequest{Driver: "nvidia", DeviceIDs: []string{"GPU-1", "GPU-2"}}
	// Without gVisor, only the network policy keeps it off the network.
	b.e.guarded.Store(true)
	id, err = b.e.Create(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	s = b.sandbox(id).Spec
	if id != "boxfork-check-x" || s.RuntimeClassName == nil || *s.RuntimeClassName != "" || s.Network != v1alpha1.NetworkNone || s.GPUs != 2 {
		t.Errorf("id %q runtime %v network %q gpus %d", id, s.RuntimeClassName, s.Network, s.GPUs)
	}
}

// A sandbox without network has no network device but loopback where the
// cluster has the RuntimeClass of gVisor without network. Where it has not,
// only the network policy keeps the sandbox off the network, so it is made
// only once the network was seen to enforce that policy.
func TestASandboxWithoutNetworkNeverRestsOnAPolicyNobodySawEnforced(t *testing.T) {
	none := func(runtime string) engine.CreateSpec {
		s := spec("boxfork-sbx_" + runtime + "off")
		s.Runtime, s.Network = runtime, "none"
		return s
	}
	class := func(b *bed, id string) string {
		t.Helper()
		if c := b.sandbox(id).Spec.RuntimeClassName; c != nil {
			return *c
		}
		return "<nil>"
	}

	b := newBed(t, nil)
	for _, rt := range []string{RuntimeGVisor, ""} {
		_, err := b.e.Create(ctx, none(rt))
		if !errors.Is(err, engine.ErrUnsupported) || !strings.Contains(err.Error(), "without network") {
			t.Errorf("runtime %q, no RuntimeClass and no policy seen: %v", rt, err)
		}
	}
	if b.nmk != 0 {
		t.Fatalf("%d Sandboxes made that would have had the network", b.nmk)
	}
	b.e.guarded.Store(true)
	for rt, want := range map[string]string{RuntimeGVisor: "gvisor", "": ""} {
		id, err := b.e.Create(ctx, none(rt))
		if err != nil || class(b, id) != want || b.sandbox(id).Spec.Network != v1alpha1.NetworkNone {
			t.Errorf("runtime %q, the policy seen enforced: %v, class %q", rt, err, class(b, id))
		}
	}

	b = newBed(t, nil, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "gvisor-offline"}, Handler: "runsc-offline"})
	id, err := b.e.Create(ctx, none(RuntimeGVisor))
	if err != nil || class(b, id) != "gvisor-offline" {
		t.Fatalf("with the RuntimeClass: %v, class %q", err, class(b, id))
	}
	if c, err := b.e.Inspect(ctx, id); err != nil || c.Runtime != RuntimeGVisor {
		t.Errorf("it runs under gVisor: %+v %v", c, err)
	}
	if id, err := b.e.Create(ctx, spec("boxfork-sbx_online")); err != nil || class(b, id) != "gvisor" {
		t.Errorf("a sandbox with network: %v, class %q", err, class(b, id))
	}
	if _, err := b.e.Create(ctx, none("")); !errors.Is(err, engine.ErrUnsupported) {
		t.Errorf("without gVisor that RuntimeClass is no help: %v", err)
	}
}

// The manager's check of gVisor at the start makes a container without
// network that runs only the helper. Where no network cannot be kept, it is
// given the pod network instead of being refused.
func TestTheCheckOfGVisorRunsWhereNoNetworkCannotBeKept(t *testing.T) {
	b := newBed(t, nil)
	s := spec("boxfork-probe-x")
	s.Network = "none"
	id, err := Trial{b.e}.Create(ctx, s)
	if err != nil || b.sandbox(id).Spec.Network != v1alpha1.NetworkDefault {
		t.Fatalf("got %q %v", id, err)
	}
	if _, err := b.e.Create(ctx, s); !errors.Is(err, engine.ErrUnsupported) {
		t.Errorf("the engine itself: %v", err)
	}
}

func TestCreateAgainOfTheSameSandboxIsThatSandbox(t *testing.T) {
	b := newBed(t, nil)
	first, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil || again != first {
		t.Fatalf("a create whose answer was lost, made again: %q %v", again, err)
	}
	other := spec("boxfork-sbx_abc")
	other.Labels = map[string]string{"boxfork.managed": "true", "boxfork.id": "sbx_other"}
	if _, err := b.e.Create(ctx, other); err == nil || !strings.Contains(err.Error(), "exists already") {
		t.Fatalf("another sandbox under the same name: %v", err)
	}
}

func TestNamesKubernetesRefusesAreMappedApart(t *testing.T) {
	for _, keep := range []string{"boxfork-check-abc", "demo", "a.b-c"} {
		if got := objectName(keep); got != keep {
			t.Errorf("%q became %q", keep, got)
		}
	}
	seen := map[string]string{}
	for _, n := range []string{"boxfork-sbx_abc", "boxfork-sbx-abc", "boxfork-vol-data_1", "boxfork-vol-data-1", "UPPER", "_", strings.Repeat("x", 80), strings.Repeat("x", 81)} {
		got := objectName(n)
		if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 || len(got) > 63 {
			t.Errorf("%q became %q, which Kubernetes refuses: %v", n, got, errs)
		}
		if other, ok := seen[got]; ok {
			t.Errorf("%q and %q both became %q", n, other, got)
		}
		seen[got] = n
		if objectName(n) != got {
			t.Errorf("%q maps to two names", n)
		}
	}
}

func TestStartWaitsForThePodToRun(t *testing.T) {
	b := newBed(t, nil)
	b.op = func(sb *v1alpha1.Sandbox) { sb.Status.Phase = v1alpha1.PhasePending }
	id, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		b.setStatus(id, func(st *v1alpha1.SandboxStatus) { st.Phase = v1alpha1.PhaseRunning })
	}()
	if err := b.e.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func TestStartGivesUpOnAPodThatCannotStart(t *testing.T) {
	b := newBed(t, nil)
	b.op = func(sb *v1alpha1.Sandbox) {
		sb.Status.Phase = v1alpha1.PhasePending
		sb.Status.Message = `container sandbox: ImagePullBackOff: Back-off pulling image "nope:1"`
		meta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "ImagePullBackOff", Message: "x"})
	}
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	began := time.Now()
	err := b.e.Start(ctx, id)
	if err == nil || !strings.Contains(err.Error(), `pulling image "nope:1"`) || time.Since(began) > time.Second {
		t.Fatalf("got %v after %s", err, time.Since(began))
	}
}

func TestStartThatTimesOutSaysWhy(t *testing.T) {
	b := newBed(t, nil)
	b.e.cfg.StartTimeout = 100 * time.Millisecond
	b.op = func(sb *v1alpha1.Sandbox) {
		sb.Status.Phase = v1alpha1.PhasePending
		sb.Status.Message = "not scheduled: 0/1 nodes are available: 1 Insufficient nvidia.com/gpu."
	}
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err := b.e.Start(ctx, id); err == nil || !strings.Contains(err.Error(), "Insufficient nvidia.com/gpu") {
		t.Fatalf("got %v", err)
	}

	b.op = nil
	id, _ = b.e.Create(ctx, spec("boxfork-sbx_nobody"))
	if err := b.e.Start(ctx, id); err == nil || !strings.Contains(err.Error(), "boxfork-operator") {
		t.Fatalf("no operator: got %v", err)
	}
}

func TestStartOfASandboxThatEnded(t *testing.T) {
	b := newBed(t, nil)
	b.op = func(sb *v1alpha1.Sandbox) {
		sb.Status.Phase, sb.Status.Message = v1alpha1.PhaseFailed, "the sandbox's process ended with exit code 1"
	}
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err := b.e.Start(ctx, id); err == nil || !strings.Contains(err.Error(), "exit code 1") {
		t.Fatalf("got %v", err)
	}
	if err := b.e.Start(ctx, "missing"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestRemoveWaitsUntilTheSandboxIsGone(t *testing.T) {
	held := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: ns, Finalizers: []string{"test/hold"}}}
	b := newBed(t, nil, held)
	go func() {
		time.Sleep(60 * time.Millisecond)
		sb := b.sandbox("held")
		sb.Finalizers = nil
		if err := b.c.Update(ctx, sb); err != nil {
			t.Error(err)
		}
	}()
	began := time.Now()
	if err := b.e.Remove(ctx, "held"); err != nil {
		t.Fatal(err)
	}
	if time.Since(began) < 50*time.Millisecond {
		t.Errorf("Remove returned before the Sandbox was gone")
	}
	if err := b.e.Remove(ctx, "held"); err != nil {
		t.Errorf("a missing sandbox: %v", err)
	}
	stuck := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "stuck", Namespace: ns, Finalizers: []string{"test/hold"}}}
	if err := b.c.Create(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	b.e.cfg.RemoveTimeout = 50 * time.Millisecond
	if err := b.e.Remove(ctx, "stuck"); err == nil || !strings.Contains(err.Error(), "still being deleted") {
		t.Errorf("got %v", err)
	}
}

func TestListShowsOnlyTheEnginesOwnSandboxes(t *testing.T) {
	// Made with kubectl, with boxfork's own labels: still not the engine's,
	// so never handed to the manager's cleanup.
	byHand := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "boxfork-by-hand", Namespace: ns},
		Spec:       v1alpha1.SandboxSpec{Image: "ubuntu", Labels: map[string]string{"boxfork.managed": "true"}},
	}
	b := newBed(t, nil, byHand)
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	other := spec("boxfork-sbx_def")
	other.Labels = map[string]string{"boxfork.managed": "false"}
	b.e.Create(ctx, other)

	got, err := b.e.List(ctx, "boxfork.managed=true")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != id || got[0].Name != id || !got[0].Running || got[0].Labels["boxfork.id"] != "sbx_abc" {
		t.Fatalf("list: %+v", got)
	}
	c, err := b.e.Inspect(ctx, id)
	if err != nil || c.Runtime != RuntimeGVisor || !c.Running {
		t.Fatalf("inspect: %+v %v", c, err)
	}
	if _, err := b.e.Inspect(ctx, "missing"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestCopyInTakesOnlyTheHelper(t *testing.T) {
	b := newBed(t, nil)
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err := b.e.CopyIn(ctx, id, []engine.File{{Path: guest.Path, Mode: 0o755, Data: []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	if err := b.e.CopyIn(ctx, id, []engine.File{{Path: "/etc/motd"}}); !errors.Is(err, engine.ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
	if err := b.e.CopyIn(ctx, "missing", []engine.File{{Path: guest.Path}}); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestWhatKubernetesCannotDoYetSaysSo(t *testing.T) {
	b := newBed(t, nil)
	for name, err := range map[string]error{
		"pause":   b.e.Pause(ctx, "x"),
		"unpause": b.e.Unpause(ctx, "x"),
		"commit":  b.e.Commit(ctx, "x", "boxfork-snapshot:1"),
	} {
		if !errors.Is(err, engine.ErrUnsupported) || !strings.Contains(err.Error(), "Kubernetes") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := b.e.NetworkSubnets(ctx, "boxfork"); !errors.Is(err, engine.ErrUnsupported) {
		t.Errorf("subnets: %v", err)
	}
	if err := b.e.RemoveImage(ctx, "boxfork-snapshot:1"); err != nil {
		t.Errorf("an image that is not there: %v", err)
	}
	if _, err := b.e.LocalImage(ctx, "boxfork-snapshot:1"); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("local image: %v", err)
	}
	img, err := b.e.EnsureImage(ctx, "ubuntu:24.04")
	if err != nil || img.OS != "linux" || img.Arch == "" {
		t.Errorf("image: %+v %v", img, err)
	}
}

func TestInfoListsGVisorWhenItsRuntimeClassIsThere(t *testing.T) {
	b := newBed(t, nil)
	info, err := b.e.Info(ctx)
	if err != nil || info.Product != "kubernetes" || info.HasRuntime(RuntimeGVisor) {
		t.Fatalf("no RuntimeClass: %+v %v", info, err)
	}
	b.c.Create(ctx, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "gvisor"}, Handler: "runsc"})
	if info, err = b.e.Info(ctx); err != nil || !info.HasRuntime(RuntimeGVisor) {
		t.Fatalf("with it: %+v %v", info, err)
	}
}

func TestExecAttachesTheProcessStdio(t *testing.T) {
	var gotPod string
	var gotArgv []string
	b := newBed(t, func(ctx context.Context, pod string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
		gotPod, gotArgv = pod, argv
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		fmt.Fprint(stdout, strings.ToUpper(line))
		fmt.Fprint(stderr, "said something\n")
		return utilexec.CodeExitError{Err: errors.New("command terminated with exit code 3"), Code: 3}
	})
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	s, err := b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{guest.Path, "run"}, User: "0"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	io.WriteString(s.Stdin, "hello\n")
	out, err := io.ReadAll(s.Stdout)
	if err != nil || string(out) != "HELLO\n" {
		t.Fatalf("stdout %q %v: an exit code is not a broken stream", out, err)
	}
	if s.Stderr() != "said something" || gotPod != id || strings.Join(gotArgv, " ") != guest.Path+" run" {
		t.Errorf("stderr %q pod %q argv %v", s.Stderr(), gotPod, gotArgv)
	}
}

func TestExecThatCannotConnectBreaksTheStream(t *testing.T) {
	b := newBed(t, func(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error {
		return errors.New("pods \"x\" is forbidden")
	})
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	s, err := b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(s.Stdout); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("got %v", err)
	}
}

func TestClosingAnExecEndsIt(t *testing.T) {
	ended := make(chan struct{})
	b := newBed(t, func(ctx context.Context, _ string, _ []string, _ io.Reader, _, _ io.Writer) error {
		<-ctx.Done()
		close(ended)
		return ctx.Err()
	})
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	short, cancel := context.WithCancel(ctx)
	s, err := b.e.Exec(short, id, engine.ExecSpec{Argv: []string{"sleep"}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-ended:
		t.Fatal("the end of the starting call's context ended the process")
	case <-time.After(30 * time.Millisecond):
	}
	s.Close()
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("Close did not end the process")
	}
}

func TestClosingAnExecEndsItsStdinBeforeItsStream(t *testing.T) {
	cut := make(chan error, 1)
	b := newBed(t, func(ctx context.Context, _ string, _ []string, stdin io.Reader, _, _ io.Writer) error {
		io.Copy(io.Discard, stdin)
		// Like a real process, it takes a moment to end once its stdin has.
		select {
		case <-ctx.Done():
			cut <- ctx.Err()
		case <-time.After(20 * time.Millisecond):
			cut <- nil
		}
		return nil
	})
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	s, err := b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	select {
	case err := <-cut:
		if err != nil {
			t.Fatalf("the stream was cut (%v) before the process could end by itself", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not end the process's stdin")
	}
	if _, err := io.ReadAll(s.Stdout); err != nil {
		t.Fatalf("a process that ended by itself broke its stream: %v", err)
	}
}

func TestExecRefusesWhatKubernetesCannotDo(t *testing.T) {
	b := newBed(t, nil)
	b.op = func(sb *v1alpha1.Sandbox) {
		sb.Status.Phase, sb.Status.Message = v1alpha1.PhasePending, "the pod is starting"
	}
	pending, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if _, err := b.e.Exec(ctx, pending, engine.ExecSpec{Argv: []string{"x"}}); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("pending: %v", err)
	}
	if _, err := b.e.Exec(ctx, "missing", engine.ExecSpec{Argv: []string{"x"}}); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	for _, sp := range []engine.ExecSpec{{Argv: []string{"x"}, Env: []string{"A=1"}}, {Argv: []string{"x"}, WorkingDir: "/tmp"}, {Argv: []string{"x"}, User: "1000"}} {
		if _, err := b.e.Exec(ctx, pending, sp); !errors.Is(err, engine.ErrUnsupported) {
			t.Errorf("%+v: %v", sp, err)
		}
	}
}

func TestVolumesAreClaims(t *testing.T) {
	stranger := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "boxfork-vol-theirs", Namespace: ns}}
	b := newBed(t, nil, stranger)
	labels := map[string]string{"boxfork.managed": "true", "boxfork.volume": "data_1"}
	v, err := b.e.CreateVolume(ctx, "boxfork-vol-data_1", labels)
	if err != nil || v.Name != "boxfork-vol-data_1" || v.Labels["boxfork.volume"] != "data_1" {
		t.Fatalf("create: %+v %v", v, err)
	}
	var pvc corev1.PersistentVolumeClaim
	if err := b.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: objectName("boxfork-vol-data_1")}, &pvc); err != nil {
		t.Fatal(err)
	}
	if q := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; q.String() != "1Gi" || pvc.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("claim: %+v", pvc.Spec)
	}
	if _, err := b.e.CreateVolume(ctx, "boxfork-vol-data_1", labels); !errors.Is(err, engine.ErrExists) {
		t.Errorf("again: %v", err)
	}
	if got, err := b.e.Volume(ctx, "boxfork-vol-data_1"); err != nil || got.Name != v.Name {
		t.Errorf("volume: %+v %v", got, err)
	}
	if list, err := b.e.Volumes(ctx, "boxfork.managed=true"); err != nil || len(list) != 1 || list[0].Name != v.Name {
		t.Errorf("volumes: %+v %v", list, err)
	}
	if _, err := b.e.Volume(ctx, "boxfork-vol-theirs"); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("a claim the engine did not make: %v", err)
	}

	id, _ := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err := b.e.RemoveVolume(ctx, "boxfork-vol-data_1"); !errors.Is(err, engine.ErrInUse) {
		t.Errorf("mounted: %v", err)
	}
	b.e.Remove(ctx, id)
	if err := b.e.RemoveVolume(ctx, "boxfork-vol-data_1"); err != nil {
		t.Errorf("remove: %v", err)
	}
	if err := b.e.RemoveVolume(ctx, "boxfork-vol-data_1"); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("again: %v", err)
	}
	if err := b.e.RemoveVolume(ctx, "boxfork-vol-theirs"); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("a stranger's claim: %v", err)
	}
}

// network is a cluster for the network check: the helper of a sandbox
// listens until its input ends, this process connects to it while it listens
// unless controlErr, and a sandbox gets sandboxSees when it tries the same.
// Once the listener is gone, the pod's kernel refuses a connection that the
// network lets through: a sandbox then gets "connection refused", unless
// the network drops what it got.
func network(t *testing.T, sandboxSees string, controlErr error) *bed {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "boxfork-sandboxes", Namespace: ns},
		Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}},
	}
	var b *bed
	b = newBed(t, func(_ context.Context, _ string, argv []string, stdin io.Reader, stdout, _ io.Writer) error {
		if len(argv) == 3 && argv[0] == guest.Path && argv[1] == "listen" && argv[2] == "2" {
			b.setListening(b.listenSays == "OK" && !b.bindsLate)
			fmt.Fprintln(stdout, b.listenSays)
			io.Copy(io.Discard, stdin)
			b.setListening(false)
			return nil
		}
		if len(argv) != 3 || argv[0] != guest.Path || argv[1] != "dial" {
			return fmt.Errorf("unexpected probe %v", argv)
		}
		if b.probing != nil {
			b.probing(argv[2])
		}
		switch argv[2] {
		case "10.244.0.9:2":
			if !b.isListening() && !strings.HasSuffix(sandboxSees, "i/o timeout") {
				fmt.Fprintln(stdout, "ERR dial tcp 10.244.0.9:2: connect: connection refused")
				return nil
			}
			fmt.Fprintln(stdout, sandboxSees)
		case b.e.cfg.APIServer:
			fmt.Fprintln(stdout, b.apiSees)
		default:
			return fmt.Errorf("unexpected probe %v", argv)
		}
		return nil
	}, np)
	b.op = guarded
	b.listenSays = "OK"
	b.apiSees = "ERR dial tcp " + apiServer + ": i/o timeout"
	b.e.cfg.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "10.244.0.9:2":
			if controlErr != nil {
				return nil, controlErr
			}
			if !b.isListening() {
				return nil, refused
			}
			ours, theirs := net.Pipe()
			theirs.Close()
			return ours, nil
		case b.e.cfg.APIServer:
			b.mu.Lock()
			err := b.apiErr
			b.mu.Unlock()
			if err != nil {
				return nil, err
			}
			ours, theirs := net.Pipe()
			theirs.Close()
			return ours, nil
		}
		return nil, fmt.Errorf("dialled %s", addr)
	}
	return b
}

const apiServer = "10.96.0.1:443"

// The policy keeps sandboxes from the Kubernetes API server, which this
// process reaches. A sandbox that does not connect to it shows that the
// network enforces what goes out of a sandbox, not only what comes in: only
// then are sandboxes kept from the metadata service.
func TestNetworkCheckProvesWhatGoesOutToo(t *testing.T) {
	for _, c := range []struct {
		name    string
		sees    string
		err     error
		apiAddr string
		why     string
	}{
		{"the sandbox reaches it", "OK", nil, apiServer, "reached the Kubernetes API server"},
		{"no route", "ERR dial tcp " + apiServer + ": connect: no route to host", nil, apiServer, "does not show the policy"},
		{"this process does not reach it", "ERR dial tcp " + apiServer + ": i/o timeout", errors.New("i/o timeout"), apiServer, "could not connect to the Kubernetes API server"},
		{"no address to check with", "", nil, "", "no address"},
	} {
		b := network(t, "ERR dial tcp 10.244.0.9:2: i/o timeout", nil)
		b.apiSees, b.apiErr, b.e.cfg.APIServer = c.sees, c.err, c.apiAddr
		ok, why := b.e.proveEnforced(ctx)
		if ok || !strings.Contains(why, c.why) {
			t.Errorf("%s: got %v %q, want %q", c.name, ok, why, c.why)
		}
	}
}

// Outside the cluster, the address of the API server can be a loopback
// address: the kubeconfig of k3s gives https://127.0.0.1:6443. The API
// service connects to it, but in a sandbox the same address is the
// sandbox's own pod, which refuses whatever the network does. So the check
// never takes a refusal from a loopback, link-local or unspecified address,
// or from a name, which can stand for one.
func TestNetworkCheckNeverProvesWhatGoesOutWithAnAddressInTheSandbox(t *testing.T) {
	for _, addr := range []string{
		"127.0.0.1:6443", "127.1.2.3:6443", "[::1]:6443", "[::ffff:127.0.0.1]:6443",
		"169.254.169.254:80", "[fe80::1]:6443",
		"0.0.0.0:6443", "[::]:6443",
		"localhost:6443",
	} {
		for _, sees := range []string{"connect: connection refused", "i/o timeout"} {
			b := network(t, "ERR dial tcp 10.244.0.9:2: i/o timeout", nil)
			b.e.cfg.APIServer = addr
			b.apiSees = "ERR dial tcp " + addr + ": " + sees
			if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, "cannot prove") {
				t.Errorf("%s, the sandbox gets %q: got %v %q", addr, sees, ok, why)
			}
		}
	}
}

var refused = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}

func TestNetworkCheckSeesAnEnforcedPolicy(t *testing.T) {
	b := network(t, "ERR dial tcp 10.244.0.9:2: i/o timeout", nil)
	ok, err := b.e.EnsureNetwork(ctx, "boxfork")
	if err != nil || !ok {
		t.Fatalf("got %v %v", ok, err)
	}
	var list v1alpha1.SandboxList
	b.c.List(ctx, &list)
	if len(list.Items) != 0 || b.nmk != 2 {
		t.Fatalf("the check made %d sandboxes and left %d", b.nmk, len(list.Items))
	}
	if ok, _ := b.e.EnsureNetwork(ctx, "boxfork"); !ok || b.nmk != 2 {
		t.Fatalf("the check ran again: %d sandboxes", b.nmk)
	}
}

// Some network plugins, such as kube-router in k3s, reject what a policy
// denies with an ICMP error. The sandbox then sees "connection refused"
// from an address that this process reached, so the refusal is the
// network's, not the target's.
func TestNetworkCheckCountsARejectAsKeptApart(t *testing.T) {
	b := network(t, "ERR dial tcp 10.244.0.9:2: connect: connection refused", nil)
	b.apiSees = "ERR dial tcp " + apiServer + ": connect: connection refused"
	if ok, why := b.e.proveEnforced(ctx); !ok {
		t.Fatalf("a policy that rejects: got %v %q", ok, why)
	}
}

// A refusal shows the policy only if the address took connections before the
// probe and still takes them after it. A listener that ends during the probe
// refuses by itself, also on a network that lets everything through. So does
// an API server that stops.
func TestNetworkCheckSeesTheAddressTakeConnectionsAfterTheProbe(t *testing.T) {
	b := network(t, "OK", nil)
	b.probing = func(addr string) {
		if addr == "10.244.0.9:2" {
			b.setListening(false)
		}
	}
	if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, "after the probe") {
		t.Errorf("the listener ended during the probe: got %v %q", ok, why)
	}

	b = network(t, "ERR dial tcp 10.244.0.9:2: connect: connection refused", nil)
	b.apiSees = "ERR dial tcp " + apiServer + ": connect: connection refused"
	b.probing = func(addr string) {
		if addr == apiServer {
			b.mu.Lock()
			b.apiErr = refused
			b.mu.Unlock()
		}
	}
	if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, "after the probe") {
		t.Errorf("the API server stopped during the probe: got %v %q", ok, why)
	}
}

// The same before the probe: an address that starts to take connections
// only after the probe refused the sandbox by itself.
func TestNetworkCheckSeesTheAddressTakeConnectionsBeforeTheProbe(t *testing.T) {
	b := network(t, "OK", nil)
	b.bindsLate = true
	b.probing = func(addr string) {
		if addr == "10.244.0.9:2" {
			b.setListening(true)
		}
	}
	if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, "could not connect to a sandbox's pod") {
		t.Errorf("the listener started after the probe: got %v %q", ok, why)
	}

	b = network(t, "ERR dial tcp 10.244.0.9:2: i/o timeout", nil)
	b.apiErr = refused
	b.apiSees = "ERR dial tcp " + apiServer + ": connect: connection refused"
	b.probing = func(addr string) {
		if addr == apiServer {
			b.mu.Lock()
			b.apiErr = nil
			b.mu.Unlock()
		}
	}
	if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, "could not connect to the Kubernetes API server") {
		t.Errorf("the API server started after the probe: got %v %q", ok, why)
	}
}

func TestNetworkCheckSeesAPolicyNotEnforced(t *testing.T) {
	b := network(t, "OK", nil)
	if ok, err := b.e.EnsureNetwork(ctx, "boxfork"); err != nil || ok {
		t.Fatalf("got %v %v", ok, err)
	}
	// The reason, which the API service logs, says what happened.
	b = network(t, "OK", nil)
	if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, "one sandbox reached another") {
		t.Fatalf("got %v %q", ok, why)
	}
}

// Only no answer in time or a refusal shows the policy. A sandbox with no
// route to the other has shown nothing about it.
func TestNetworkCheckCountsOnlyNoAnswerOrARefusal(t *testing.T) {
	for _, line := range []string{
		"ERR dial tcp 10.244.0.9:2: connect: no route to host",
		"ERR dial tcp 10.244.0.9:2: connect: network is unreachable",
	} {
		b := network(t, line, nil)
		if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, line) {
			t.Errorf("%s: got %v %q", line, ok, why)
		}
	}
}

func TestNetworkCheckThatCannotTellSaysNo(t *testing.T) {
	b := network(t, "ERR dial tcp 10.244.0.9:2: i/o timeout", errors.New("i/o timeout"))
	if ok, err := b.e.EnsureNetwork(ctx, "boxfork"); err != nil || ok {
		t.Fatalf("control unreachable: got %v %v", ok, err)
	}
	// A refusal to this process: the listener is not there, so a refusal to
	// the sandbox shows nothing.
	b = network(t, "ERR dial tcp 10.244.0.9:2: connect: connection refused", refused)
	if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, "could not connect to a sandbox's pod") {
		t.Fatalf("control refused: got %v %q", ok, why)
	}
	b = network(t, "ERR dial tcp 10.244.0.9:2: i/o timeout", nil)
	b.listenSays = "ERR listen tcp :2: bind: address already in use"
	if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, "listener did not start") {
		t.Fatalf("no listener: got %v %q", ok, why)
	}
	b = network(t, "", nil)
	b.op = func(sb *v1alpha1.Sandbox) { sb.Status.Phase, sb.Status.Message = v1alpha1.PhaseFailed, "gone" }
	if ok, err := b.e.EnsureNetwork(ctx, "boxfork"); err != nil || ok {
		t.Fatalf("sandboxes that do not start: got %v %v", ok, err)
	}
}

func TestNetworkCheckWaitsForThePolicyOnThePodsOfItsSandboxes(t *testing.T) {
	for _, c := range []struct {
		name string
		op   operator
		why  string
	}{
		{"the pods answer the operator", func(sb *v1alpha1.Sandbox) { runs(sb); policy(sb, false) }, "does not enforce network policies"},
		{"the operator does not probe", runs, "--network-policy-check"},
	} {
		b := network(t, "ERR dial tcp 10.244.0.9:2: i/o timeout", nil)
		b.op = c.op
		if ok, why := b.e.proveEnforced(ctx); ok || !strings.Contains(why, c.why) {
			t.Errorf("%s: got %v %q, want %q", c.name, ok, why, c.why)
		}
	}
}

func TestOnceThePolicyIsProvenASandboxWaitsForItOnItsPod(t *testing.T) {
	b := newBed(t, nil)
	id, _ := b.e.Create(ctx, spec("boxfork-sbx_before"))
	if err := b.e.Start(ctx, id); err != nil {
		t.Fatalf("before the network check, a running pod is enough: %v", err)
	}

	b = network(t, "ERR dial tcp 10.244.0.9:2: i/o timeout", nil)
	if ok, err := b.e.EnsureNetwork(ctx, "boxfork"); !ok || err != nil {
		t.Fatalf("network check: %v %v", ok, err)
	}
	b.e.cfg.StartTimeout = 100 * time.Millisecond
	b.op = func(sb *v1alpha1.Sandbox) { runs(sb); policy(sb, false) }
	id, _ = b.e.Create(ctx, spec("boxfork-sbx_window"))
	if err := b.e.Start(ctx, id); err == nil || !strings.Contains(err.Error(), "network policy does not apply") {
		t.Errorf("a pod the policy does not apply to yet: %v", err)
	}
	b.op = runs
	id, _ = b.e.Create(ctx, spec("boxfork-sbx_unprobed"))
	if err := b.e.Start(ctx, id); err == nil || !strings.Contains(err.Error(), "--network-policy-check") {
		t.Errorf("a pod the operator does not probe: %v", err)
	}
	b.op = guarded
	id, _ = b.e.Create(ctx, spec("boxfork-sbx_after"))
	if err := b.e.Start(ctx, id); err != nil {
		t.Errorf("a pod the policy applies to: %v", err)
	}
}

func TestNoPolicyIsNoIsolation(t *testing.T) {
	b := newBed(t, nil)
	if ok, err := b.e.EnsureNetwork(ctx, "boxfork"); err != nil || ok || b.nmk != 0 {
		t.Fatalf("got %v %v, %d sandboxes made", ok, err, b.nmk)
	}
}

// Two releases of the chart in one namespace: each API service sees, takes
// in and removes only what its own release made, so the second one's start
// does not remove the first one's sandboxes.
func TestEachReleaseSeesOnlyWhatItMade(t *testing.T) {
	b := newBed(t, nil,
		running("kubectl-theirs", func(sb *v1alpha1.Sandbox) { sb.Labels = map[string]string{v1alpha1.LabelRelease: "other"} }),
		running("kubectl-ours", func(sb *v1alpha1.Sandbox) { sb.Labels = map[string]string{v1alpha1.LabelRelease: release} }),
		running("kubectl-anyone", nil),
	)
	other, err := New(Config{Client: b.c, Namespace: ns, Release: "other", Exec: b.e.cfg.Exec, Poll: 5 * time.Millisecond, StartTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"boxfork.managed": "true", "boxfork.volume": "data_1"}
	if _, err := other.CreateVolume(ctx, "boxfork-vol-theirs_1", labels); err != nil {
		t.Fatal(err)
	}
	theirs, err := other.Create(ctx, spec("boxfork-sbx_theirs"))
	if err != nil {
		t.Fatal(err)
	}

	id, err := b.e.Create(ctx, spec("boxfork-sbx_ours"))
	if err != nil {
		t.Fatal(err)
	}
	if got := b.sandbox(id).Labels[v1alpha1.LabelRelease]; got != release {
		t.Errorf("our Sandbox's release label: %q", got)
	}
	if _, err := b.e.CreateVolume(ctx, "boxfork-vol-ours_1", labels); err != nil {
		t.Fatal(err)
	}
	var pvc corev1.PersistentVolumeClaim
	if err := b.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: objectName("boxfork-vol-ours_1")}, &pvc); err != nil || pvc.Labels[v1alpha1.LabelRelease] != release {
		t.Errorf("our claim's release label: %v %v", pvc.Labels, err)
	}

	list, err := b.e.List(ctx, "boxfork.managed=true")
	if err != nil || len(list) != 1 || list[0].ID != id {
		t.Errorf("list: %+v %v, want only %s", list, err, id)
	}
	vols, err := b.e.Volumes(ctx, "boxfork.managed=true")
	if err != nil || len(vols) != 1 || vols[0].Name != "boxfork-vol-ours_1" {
		t.Errorf("volumes: %+v %v", vols, err)
	}
	if _, err := b.e.Volume(ctx, "boxfork-vol-theirs_1"); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("the other release's volume: %v", err)
	}
	// A create whose answer was lost is this release's own, not the other's.
	sp := spec("boxfork-sbx_theirs")
	if got, err := b.e.Create(ctx, sp); err == nil {
		t.Errorf("create took the other release's Sandbox %s as its own", got)
	}
	found, err := b.e.Found(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range found {
		names = append(names, f.ContainerID)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"kubectl-anyone", "kubectl-ours"}) {
		t.Errorf("found %v, want the Sandboxes made with kubectl for this release or for none", names)
	}
	if _, err := other.Inspect(ctx, theirs); err != nil {
		t.Errorf("the other release's sandbox: %v", err)
	}
}

// Exec runs a command only in the pod the Sandbox controls, by its name, as
// the operator makes it: not in a pod its status names, which others can
// write.
func TestExecRunsOnlyInTheSandboxsOwnPod(t *testing.T) {
	var gotPod string
	b := newBed(t, func(_ context.Context, pod string, _ []string, _ io.Reader, _, _ io.Writer) error {
		gotPod = pod
		return nil
	})
	id, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	victim := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "someone-elses", Namespace: ns}}
	if err := b.c.Create(ctx, victim); err != nil {
		t.Fatal(err)
	}
	sb := b.sandbox(id)
	sb.Status.PodName = victim.Name
	if err := b.c.Status().Update(ctx, sb); err != nil {
		t.Fatal(err)
	}
	exec := func() error {
		gotPod = ""
		s, err := b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{"true"}})
		if err != nil {
			return err
		}
		io.ReadAll(s.Stdout)
		return s.Close()
	}
	if err := exec(); err != nil || gotPod != id {
		t.Errorf("ran in %q (%v), want the sandbox's own pod %s", gotPod, err, id)
	}

	// A pod of that name that the Sandbox does not control is not its pod.
	if err := b.c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: id, Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	if err := exec(); err == nil || gotPod != "" {
		t.Errorf("without its pod: ran in %q (%v)", gotPod, err)
	}
	if err := b.c.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: id, Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	if err := exec(); err == nil || gotPod != "" {
		t.Errorf("in a pod the Sandbox does not control: ran in %q (%v)", gotPod, err)
	}
}

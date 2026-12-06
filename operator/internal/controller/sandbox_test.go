package controller

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"boxfork/internal/guest"
	"boxfork/operator/api/v1alpha1"
)

const (
	ns     = "boxfork"
	helper = "boxfork-helper:test"
)

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

type bed struct {
	t *testing.T
	c client.Client
	r *SandboxReconciler
}

func newBed(t *testing.T, objs ...client.Object) *bed {
	s := newScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&v1alpha1.Sandbox{}).Build()
	return &bed{t: t, c: c, r: &SandboxReconciler{Client: c, Scheme: s, HelperImage: helper}}
}

func (b *bed) reconcile(name string) {
	b.t.Helper()
	if _, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}); err != nil {
		b.t.Fatalf("reconcile: %v", err)
	}
}

func (b *bed) sandbox(name string) *v1alpha1.Sandbox {
	b.t.Helper()
	var sb v1alpha1.Sandbox
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &sb); err != nil {
		b.t.Fatal(err)
	}
	return &sb
}

func (b *bed) pods() []corev1.Pod {
	b.t.Helper()
	var list corev1.PodList
	if err := b.c.List(context.Background(), &list, client.InNamespace(ns)); err != nil {
		b.t.Fatal(err)
	}
	return list.Items
}

// setPod changes the pod's status the way the kubelet and the scheduler would.
func (b *bed) setPod(name string, f func(*corev1.Pod)) {
	b.t.Helper()
	var pod corev1.Pod
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &pod); err != nil {
		b.t.Fatal(err)
	}
	f(&pod)
	status := pod.Status
	if err := b.c.Update(context.Background(), &pod); err != nil {
		b.t.Fatal(err)
	}
	pod.Status = status
	if err := b.c.Status().Update(context.Background(), &pod); err != nil {
		b.t.Fatal(err)
	}
}

func newSandbox(name string, f func(*v1alpha1.SandboxSpec)) *v1alpha1.Sandbox {
	sb := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
		Spec:       v1alpha1.SandboxSpec{Image: "ubuntu:24.04"},
	}
	if f != nil {
		f(&sb.Spec)
	}
	return sb
}

func running(p *corev1.Pod) {
	p.Spec.NodeName = "node-1"
	p.Status.Phase = corev1.PodRunning
	p.Status.PodIP = "10.244.0.7"
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  v1alpha1.ContainerName,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
}

func TestNewSandboxGetsOnePodWithTheHelperAndGVisor(t *testing.T) {
	cpu := resource.MustParse("1500m")
	b := newBed(t, newSandbox("box", func(s *v1alpha1.SandboxSpec) {
		s.CPU, s.MemoryMB, s.ShmMB, s.GPUs = &cpu, 2048, 512, 1
		s.Env = map[string]string{"B": "2", "A": "1"}
		s.Volumes = []v1alpha1.VolumeMount{{Name: "data", MountPath: "/data", ReadOnly: true}}
	}))
	b.reconcile("box")

	pods := b.pods()
	if len(pods) != 1 {
		t.Fatalf("got %d pods, want 1", len(pods))
	}
	p := pods[0]
	if p.Name != "box" || p.Labels[v1alpha1.LabelSandbox] != "box" || p.Labels[v1alpha1.LabelNetwork] != "default" {
		t.Errorf("name and labels: %s %v", p.Name, p.Labels)
	}
	if p.Spec.RuntimeClassName == nil || *p.Spec.RuntimeClassName != "gvisor" {
		t.Errorf("runtime class: %v, want gvisor", p.Spec.RuntimeClassName)
	}
	if len(p.OwnerReferences) != 1 || p.OwnerReferences[0].Name != "box" || p.OwnerReferences[0].Kind != "Sandbox" ||
		p.OwnerReferences[0].Controller == nil || !*p.OwnerReferences[0].Controller {
		t.Errorf("owner: %+v", p.OwnerReferences)
	}
	if p.Spec.AutomountServiceAccountToken == nil || *p.Spec.AutomountServiceAccountToken {
		t.Error("a sandbox must not get a service account token")
	}
	if len(p.Spec.InitContainers) != 1 || p.Spec.InitContainers[0].Image != helper ||
		p.Spec.InitContainers[0].VolumeMounts[0].MountPath != v1alpha1.HelperDir {
		t.Errorf("init container: %+v", p.Spec.InitContainers)
	}
	c := p.Spec.Containers[0]
	if strings.Join(c.Command, " ") != guest.Path+" init" || len(c.Args) != 0 {
		t.Errorf("command: %v %v", c.Command, c.Args)
	}
	if len(c.Env) != 2 || c.Env[0].Name != "A" || c.Env[1].Name != "B" {
		t.Errorf("env: %v", c.Env)
	}
	lim := c.Resources.Limits
	if lim.Cpu().MilliValue() != 1500 || lim.Memory().Value() != 2048<<20 {
		t.Errorf("limits: %v", lim)
	}
	if g := lim[v1alpha1.GPUResource]; g.Value() != 1 {
		t.Errorf("gpus: %v", lim)
	}
	if g := c.Resources.Requests[v1alpha1.GPUResource]; g.Value() != 1 {
		t.Errorf("gpu requests: %v", c.Resources.Requests)
	}
	if len(p.Spec.Tolerations) != 1 || p.Spec.Tolerations[0].Key != v1alpha1.GPUResource {
		t.Errorf("tolerations: %v", p.Spec.Tolerations)
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range c.VolumeMounts {
		mounts[m.MountPath] = m
	}
	if _, ok := mounts[v1alpha1.HelperDir]; !ok {
		t.Error("the helper is not mounted in the sandbox")
	}
	if _, ok := mounts["/dev/shm"]; !ok {
		t.Error("no /dev/shm of the size asked for")
	}
	if m, ok := mounts["/data"]; !ok || !m.ReadOnly {
		t.Errorf("volume: %+v", m)
	}
	var claim string
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			claim = v.PersistentVolumeClaim.ClaimName
		}
	}
	if claim != "data" {
		t.Errorf("claim: %q", claim)
	}

	sb := b.sandbox("box")
	if sb.Status.Phase != v1alpha1.PhasePending || sb.Status.PodName != "box" || sb.Status.Runtime != "gvisor" {
		t.Errorf("status: %+v", sb.Status)
	}
}

func TestReconcileTwiceChangesNothing(t *testing.T) {
	b := newBed(t, newSandbox("box", nil))
	b.reconcile("box")
	first := b.sandbox("box")
	b.reconcile("box")
	b.reconcile("box")
	if n := len(b.pods()); n != 1 {
		t.Fatalf("got %d pods, want 1", n)
	}
	if again := b.sandbox("box"); again.ResourceVersion != first.ResourceVersion {
		t.Errorf("a reconcile with nothing new wrote the status again")
	}
}

func TestPodThatExistsAlreadyIsNotMadeAgain(t *testing.T) {
	// A crash after the pod was made and before the status was written.
	sb := newSandbox("box", nil)
	pod := podFor(sb, helper, "", resource.Quantity{})
	tru := true
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "boxfork.dev/v1alpha1", Kind: "Sandbox", Name: "box", UID: sb.UID, Controller: &tru}}
	b := newBed(t, sb, pod)
	b.reconcile("box")
	if n := len(b.pods()); n != 1 {
		t.Fatalf("got %d pods", n)
	}
	if got := b.sandbox("box").Status.Phase; got != v1alpha1.PhasePending {
		t.Errorf("phase %q", got)
	}
}

func TestStatusFollowsThePod(t *testing.T) {
	b := newBed(t, newSandbox("box", nil))
	b.reconcile("box")
	b.setPod("box", running)
	b.reconcile("box")
	st := b.sandbox("box").Status
	if st.Phase != v1alpha1.PhaseRunning || st.PodIP != "10.244.0.7" || st.NodeName != "node-1" || st.Message != "" {
		t.Errorf("status: %+v", st)
	}
	if !meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionReady) || !meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionScheduled) {
		t.Errorf("conditions: %+v", st.Conditions)
	}

	b.setPod("box", func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodFailed
		p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}}
	})
	b.reconcile("box")
	st = b.sandbox("box").Status
	if st.Phase != v1alpha1.PhaseFailed || !strings.Contains(st.Message, "137") || !strings.Contains(st.Message, "OOMKilled") || st.PodIP != "" {
		t.Errorf("status: %+v", st)
	}
}

func TestUnschedulableGPUSandboxSaysWhy(t *testing.T) {
	b := newBed(t, newSandbox("gpu", func(s *v1alpha1.SandboxSpec) { s.GPUs = 1 }))
	b.reconcile("gpu")
	why := "0/1 nodes are available: 1 Insufficient nvidia.com/gpu. no new claims to deallocate, preemption: 0/1 nodes are available: 1 No preemption victims found for incoming pod."
	b.setPod("gpu", func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodPending
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: why}}
	})
	b.reconcile("gpu")
	st := b.sandbox("gpu").Status
	if st.Phase != v1alpha1.PhasePending || !strings.Contains(st.Message, "Insufficient nvidia.com/gpu") {
		t.Errorf("status: %+v", st)
	}
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionScheduled)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Unschedulable" {
		t.Errorf("scheduled: %+v", c)
	}
}

func TestImageThatCannotBePulledIsAStuckReason(t *testing.T) {
	b := newBed(t, newSandbox("box", func(s *v1alpha1.SandboxSpec) { s.Image = "nope/missing:1" }))
	b.reconcile("box")
	b.setPod("box", func(p *corev1.Pod) {
		p.Spec.NodeName = "node-1"
		p.Status.Phase = corev1.PodPending
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: v1alpha1.ContainerName, State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: `Back-off pulling image "nope/missing:1"`},
		}}}
	})
	b.reconcile("box")
	st := b.sandbox("box").Status
	ready := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReady)
	if st.Phase != v1alpha1.PhasePending || ready == nil || !v1alpha1.StuckReasons[ready.Reason] || !strings.Contains(st.Message, "nope/missing:1") {
		t.Errorf("status: %+v", st)
	}
}

func TestPodLostAfterRunningFailsAndIsNotMadeAgain(t *testing.T) {
	b := newBed(t, newSandbox("box", nil))
	b.reconcile("box")
	b.setPod("box", running)
	b.reconcile("box")
	if err := b.c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	b.reconcile("box")
	b.reconcile("box")
	if n := len(b.pods()); n != 0 {
		t.Fatalf("a sandbox that ran got a new pod: %d pods", n)
	}
	st := b.sandbox("box").Status
	if st.Phase != v1alpha1.PhaseFailed || !strings.Contains(st.Message, "deleted") {
		t.Errorf("status: %+v", st)
	}
}

func TestEndedSandboxStaysEnded(t *testing.T) {
	b := newBed(t, newSandbox("box", nil))
	b.reconcile("box")
	b.setPod("box", func(p *corev1.Pod) {
		running(p)
		p.Status.Phase = corev1.PodSucceeded
		p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
	})
	b.reconcile("box")
	if got := b.sandbox("box").Status.Phase; got != v1alpha1.PhaseSucceeded {
		t.Fatalf("phase %q", got)
	}
	if err := b.c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	b.reconcile("box")
	if n := len(b.pods()); n != 0 {
		t.Errorf("an ended sandbox got a new pod")
	}
	if got := b.sandbox("box").Status.Phase; got != v1alpha1.PhaseSucceeded {
		t.Errorf("phase %q, want it to stay Succeeded", got)
	}
}

func TestPodInTheWayIsNotTakenOver(t *testing.T) {
	stranger := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: ns},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "nginx"}}},
	}
	b := newBed(t, newSandbox("box", nil), stranger)
	b.reconcile("box")
	pods := b.pods()
	if len(pods) != 1 || pods[0].Spec.Containers[0].Name != "web" || len(pods[0].OwnerReferences) != 0 {
		t.Fatalf("the stranger's pod was changed: %+v", pods)
	}
	st := b.sandbox("box").Status
	if st.Phase != v1alpha1.PhasePending || !strings.Contains(st.Message, "in the way") {
		t.Errorf("status: %+v", st)
	}
}

func TestNoGVisorAndNoNetwork(t *testing.T) {
	empty := ""
	b := newBed(t, newSandbox("box", func(s *v1alpha1.SandboxSpec) {
		s.RuntimeClassName = &empty
		s.Network = v1alpha1.NetworkNone
		s.Command = []string{"sleep", "infinity"}
	}))
	b.reconcile("box")
	p := b.pods()[0]
	if p.Spec.RuntimeClassName != nil {
		t.Errorf("runtime class %q, want the node's default", *p.Spec.RuntimeClassName)
	}
	if p.Labels[v1alpha1.LabelNetwork] != "none" {
		t.Errorf("network label: %v", p.Labels)
	}
	if strings.Join(p.Spec.Containers[0].Command, " ") != "sleep infinity" {
		t.Errorf("command: %v", p.Spec.Containers[0].Command)
	}
}

func TestDeletedSandboxIsLeftToTheGarbageCollector(t *testing.T) {
	b := newBed(t)
	b.reconcile("gone")
	if n := len(b.pods()); n != 0 {
		t.Errorf("a pod was made for a Sandbox that is not there")
	}
}

func TestCreateErrorIsReturned(t *testing.T) {
	b := newBed(t, newSandbox("box", nil))
	b.r.Client = failingCreate{b.c}
	_, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "box"}})
	if err == nil || !strings.Contains(err.Error(), "quota") {
		t.Errorf("got %v, want the quota error", err)
	}
}

type failingCreate struct{ client.Client }

func (f failingCreate) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return apierrors.NewForbidden(corev1.Resource("pods"), obj.GetName(), errors.New("exceeded quota: pods"))
}

// Every container of a sandbox's pod runs under the runtime's default
// syscall filter, and the sandbox's own gains no privileges after its start.
func TestASandboxPodRunsUnderTheDefaultSyscallFilter(t *testing.T) {
	b := newBed(t, newSandbox("box", nil))
	b.reconcile("box")
	p := b.pods()[0]
	if sc := p.Spec.SecurityContext; sc == nil || sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod security context: %+v", sc)
	}
	for _, c := range append(p.Spec.InitContainers, p.Spec.Containers...) {
		if sc := c.SecurityContext; sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
			(sc.SeccompProfile != nil && sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault) {
			t.Errorf("container %s: %+v", c.Name, sc)
		}
	}
}

// A sandbox pod has a limit of disk: a sandbox that writes more is evicted,
// and not the node agent, whose save of it would fill the agent's disk. The
// node keeps that much for it, as for its CPUs and memory.
func TestASandboxPodHasALimitOfDisk(t *testing.T) {
	b := newBed(t, newSandbox("with", nil), newSandbox("without", nil))
	b.r.EphemeralStorage = resource.MustParse("10Gi")
	b.reconcile("with")
	b.r.EphemeralStorage = resource.Quantity{}
	b.reconcile("without")
	for _, p := range b.pods() {
		res := p.Spec.Containers[0].Resources
		lim, req := res.Limits[corev1.ResourceEphemeralStorage], res.Requests[corev1.ResourceEphemeralStorage]
		want := map[string]string{"with": "10Gi", "without": "0"}[p.Name]
		if lim.String() != want || req.String() != want {
			t.Errorf("%s: limit %s, request %s, want %s", p.Name, lim.String(), req.String(), want)
		}
	}
}

// The pods pull the images of snapshots from the cluster's registry with its
// secret, when the registry asks for a login.
func TestSandboxPodsPullWithTheRegistrysSecret(t *testing.T) {
	b := newBed(t, newSandbox("with", nil), newSandbox("without", nil))
	b.r.PullSecret = "bf-registry-pull"
	b.reconcile("with")
	b.r.PullSecret = ""
	b.reconcile("without")
	for _, p := range b.pods() {
		var got []string
		for _, s := range p.Spec.ImagePullSecrets {
			got = append(got, s.Name)
		}
		want := map[string]string{"with": "bf-registry-pull", "without": ""}[p.Name]
		if strings.Join(got, ",") != want {
			t.Errorf("%s pulls with %v, want %q", p.Name, got, want)
		}
	}
}

// The sandboxes of one image, such as the copies of a fork, go to different
// nodes where the scheduler can put them there: a node that fails then takes
// fewer of them with it.
func TestSandboxesOfOneImageSpreadOverTheNodes(t *testing.T) {
	b := newBed(t, newSandbox("a", nil), newSandbox("b", nil), newSandbox("c", func(s *v1alpha1.SandboxSpec) { s.Image = "python:3.12" }))
	for _, n := range []string{"a", "b", "c"} {
		b.reconcile(n)
	}
	hash := map[string]string{}
	for _, p := range b.pods() {
		h := p.Labels[v1alpha1.LabelImageHash]
		hash[p.Name] = h
		if len(p.Spec.TopologySpreadConstraints) != 1 {
			t.Fatalf("%s: %+v", p.Name, p.Spec.TopologySpreadConstraints)
		}
		c := p.Spec.TopologySpreadConstraints[0]
		if c.TopologyKey != corev1.LabelHostname || c.MaxSkew != 1 || c.WhenUnsatisfiable != corev1.ScheduleAnyway ||
			c.LabelSelector == nil || c.LabelSelector.MatchLabels[v1alpha1.LabelImageHash] != h {
			t.Errorf("%s: %+v", p.Name, c)
		}
	}
	if hash["a"] == "" || hash["a"] != hash["b"] || hash["a"] == hash["c"] {
		t.Fatalf("image labels: %v", hash)
	}
}

// An operator runs the Sandboxes of its own release, and those made with
// kubectl for no release in particular, but not another release's.
func TestTheOperatorRunsOnlyItsReleasesSandboxes(t *testing.T) {
	b := newBed(t,
		newSandbox("ours", func(*v1alpha1.SandboxSpec) {}),
		newSandbox("theirs", nil),
		newSandbox("anyone", nil),
	)
	b.r.Release = "bf"
	for name, rel := range map[string]string{"ours": "bf", "theirs": "other"} {
		sb := b.sandbox(name)
		sb.Labels = map[string]string{v1alpha1.LabelRelease: rel}
		if err := b.c.Update(context.Background(), sb); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"ours", "theirs", "anyone"} {
		b.reconcile(n)
	}
	got := map[string]string{}
	for _, p := range b.pods() {
		got[p.Name] = p.Labels[v1alpha1.LabelRelease]
	}
	if want := map[string]string{"ours": "bf", "anyone": ""}; !maps.Equal(got, want) {
		t.Errorf("pods and their release labels: %v, want %v", got, want)
	}
	if st := b.sandbox("theirs").Status; st.Phase != "" {
		t.Errorf("the other release's Sandbox was given a status: %+v", st)
	}
}

// The operator reads Sandboxes from its cache, which can lag behind what it
// wrote. A pod deleted after the operator wrote Running, before the cache
// had that, is a pod that ran: no second pod is made under its name.
func TestAPodThatRanIsNotMadeAgainWhileTheCacheLags(t *testing.T) {
	sb := newSandbox("box", nil)
	sb.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.PhaseRunning, PodName: "box", NodeName: "node-1", Runtime: "gvisor"}
	s := newScheme(t)
	server := fake.NewClientBuilder().WithScheme(s).WithObjects(sb).WithStatusSubresource(&v1alpha1.Sandbox{}).Build()
	cache := interceptor.NewClient(server, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if sb, ok := obj.(*v1alpha1.Sandbox); ok {
			// What the cache held before the operator's write of Running.
			sb.Status.Phase = v1alpha1.PhasePending
		}
		return nil
	}})
	b := &bed{t: t, c: server, r: &SandboxReconciler{Client: cache, APIReader: server, Scheme: s, HelperImage: helper}}
	b.reconcile("box")
	if pods := b.pods(); len(pods) != 0 {
		t.Fatalf("a second pod was made: %s", pods[0].Name)
	}
	if st := b.sandbox("box").Status; st.Phase != v1alpha1.PhaseFailed || !strings.Contains(st.Message, "deleted") {
		t.Errorf("status: %+v", st)
	}

	// A Sandbox that did not run yet gets its pod, as ever.
	pending := newSandbox("new", nil)
	if err := server.Create(context.Background(), pending); err != nil {
		t.Fatal(err)
	}
	b.reconcile("new")
	if pods := b.pods(); len(pods) != 1 || pods[0].Name != "new" {
		t.Errorf("pods: %v", pods)
	}
}

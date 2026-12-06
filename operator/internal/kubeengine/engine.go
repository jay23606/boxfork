// Package kubeengine runs boxfork's sandboxes on Kubernetes. It is an
// engine.Engine: the daemon's manager and HTTP API run on top of it as they
// do on Docker. Each container of the engine is one Sandbox resource, which
// the operator turns into a pod; its id is the Sandbox's name. Commands reach
// the pod through the exec API of Kubernetes.
package kubeengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
	"boxfork/operator/api/v1alpha1"
)

// RuntimeGVisor is what the manager calls gVisor's runtime. The engine maps
// it to the RuntimeClass of Config.GVisorClass and back.
const RuntimeGVisor = "runsc"

// Config is how an Engine is set up.
type Config struct {
	// Client reads and writes Sandboxes and PersistentVolumeClaims. Its
	// scheme knows v1alpha1 and the core and node APIs.
	Client client.Client
	// Namespace is where the engine's Sandboxes and volumes are.
	Namespace string
	// Exec runs processes in pods.
	Exec Execer
	// GVisorClass is the RuntimeClass that runs pods under gVisor.
	GVisorClass string
	// OfflineClass is the RuntimeClass that runs pods under gVisor with no
	// network device but loopback (runsc's network = "none"). Sandboxes
	// without network run with it where the cluster has it.
	OfflineClass string
	// Release is the release of the chart the API service is part of. Each
	// Sandbox and claim it makes carries it in the label LabelRelease, and
	// it sees and removes only those: two releases in one namespace leave
	// each other's sandboxes alone.
	Release string
	// NetworkPolicy is the network policy that keeps sandbox pods apart and
	// from the cloud's metadata service. EnsureNetwork checks that it is
	// there and that the cluster's network enforces it.
	NetworkPolicy string
	// ProbeImage is the image of the two sandboxes the network check starts.
	ProbeImage string
	// APIServer is the address, host:port, of the Kubernetes API server as
	// this process reaches it. The policy keeps sandboxes from it, so the
	// network check dials it from a sandbox to see the policy's egress rules
	// enforced.
	APIServer string
	// Dial connects from this process, for the network check.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// ServerVersion is the version of Kubernetes, for Info.
	ServerVersion string
	// StartTimeout is the longest Start waits for a pod to run.
	StartTimeout time.Duration
	// RemoveTimeout is the longest Remove waits for a pod to be gone.
	RemoveTimeout time.Duration
	// VolumeSize is the size of each volume's claim; StorageClass its
	// storage class, empty for the cluster's default; VolumeAccess its
	// access mode.
	VolumeSize   resource.Quantity
	StorageClass string
	VolumeAccess string
	// Poll is how often a wait looks again.
	Poll time.Duration
	// CloseGrace is how long a closed exec has to end by itself, its stdin
	// at an end, before its stream is cut.
	CloseGrace time.Duration
	// PolicyWait is the longest the network check waits for the operator to
	// see the network policy in effect on the pods of its sandboxes.
	PolicyWait time.Duration
	Log        *slog.Logger
}

// Engine is an engine.Engine on Kubernetes.
type Engine struct {
	cfg Config

	// netMu guards enforced: whether the cluster's network was seen to
	// enforce the network policy, nil until the check has been made.
	netMu    sync.Mutex
	enforced *bool
	// guarded is set once the network was seen to enforce the policy. From
	// then on a sandbox is handed out only after the operator saw the policy
	// in effect on its pod: a network plugin can apply a policy to a new pod
	// some time after the pod runs, and until then its traffic is not
	// limited.
	guarded atomic.Bool
}

var _ engine.Engine = (*Engine)(nil)

// New returns an engine with the defaults filled in.
func New(cfg Config) (*Engine, error) {
	if cfg.Client == nil || cfg.Namespace == "" || cfg.Release == "" || cfg.Exec == nil {
		return nil, errors.New("kubeengine: a client, a namespace, a release and an exec are required")
	}
	if cfg.GVisorClass == "" {
		cfg.GVisorClass = v1alpha1.DefaultRuntimeClass
	}
	if cfg.OfflineClass == "" {
		cfg.OfflineClass = v1alpha1.OfflineRuntimeClass
	}
	if cfg.Dial == nil {
		var d net.Dialer
		cfg.Dial = d.DialContext
	}
	if cfg.StartTimeout == 0 {
		cfg.StartTimeout = 3 * time.Minute
	}
	if cfg.RemoveTimeout == 0 {
		cfg.RemoveTimeout = time.Minute
	}
	if cfg.VolumeSize.IsZero() {
		cfg.VolumeSize = resource.MustParse("1Gi")
	}
	if cfg.VolumeAccess == "" {
		cfg.VolumeAccess = "ReadWriteOnce"
	}
	if cfg.Poll == 0 {
		cfg.Poll = 250 * time.Millisecond
	}
	if cfg.CloseGrace == 0 {
		cfg.CloseGrace = 2 * time.Second
	}
	if cfg.PolicyWait == 0 {
		cfg.PolicyWait = 30 * time.Second
	}
	return &Engine{cfg: cfg}, nil
}

// unsupported is an error for what Kubernetes cannot do here yet.
func unsupported(what string) error {
	return fmt.Errorf("%w: %s is not available on Kubernetes yet", engine.ErrUnsupported, what)
}

// objectName is the name of the Kubernetes object for an engine name. A name
// Kubernetes accepts is kept. Any other, such as the manager's
// "boxfork-sbx_…", has what Kubernetes does not accept changed to "-" and a
// hash of the whole name added, so two names never meet in one object.
func objectName(name string) string {
	if len(name) <= 63 && len(validation.IsDNS1123Subdomain(name)) == 0 {
		return name
	}
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	base := strings.Trim(b.String(), "-")
	if len(base) > 54 {
		base = strings.TrimRight(base[:54], "-")
	}
	sum := sha256.Sum256([]byte(name))
	if base == "" {
		return "x-" + hex.EncodeToString(sum[:4])
	}
	return base + "-" + hex.EncodeToString(sum[:4])
}

func (e *Engine) key(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: e.cfg.Namespace, Name: objectName(name)}
}

// notFound turns the API server's "not found" into the engine's.
func notFound(err error) error {
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: %s", engine.ErrNotFound, err.Error())
	}
	return err
}

func (e *Engine) get(ctx context.Context, id string) (*v1alpha1.Sandbox, error) {
	var sb v1alpha1.Sandbox
	if err := e.cfg.Client.Get(ctx, e.key(id), &sb); err != nil {
		return nil, notFound(err)
	}
	return &sb, nil
}

func (e *Engine) Info(ctx context.Context) (engine.Info, error) {
	info := engine.Info{
		Product: "kubernetes", Name: e.cfg.Namespace, Version: e.cfg.ServerVersion,
		Arch: runtime.GOARCH, OS: "linux",
	}
	var rc nodev1.RuntimeClass
	err := e.cfg.Client.Get(ctx, types.NamespacedName{Name: e.cfg.GVisorClass}, &rc)
	switch {
	case err == nil:
		info.Runtimes = []string{RuntimeGVisor}
	case !apierrors.IsNotFound(err):
		return engine.Info{}, fmt.Errorf("reading the RuntimeClass %s: %w", e.cfg.GVisorClass, err)
	}
	return info, nil
}

// EnsureImage answers for any image: the kubelet of the node a pod lands on
// pulls it, and an image that cannot be pulled is reported by Start. Images
// on Kubernetes are of any architecture the nodes run; the helper comes from
// the helper image, which has them all.
func (e *Engine) EnsureImage(ctx context.Context, ref string) (engine.Image, error) {
	return engine.Image{Arch: runtime.GOARCH, OS: "linux"}, nil
}

// LocalImage finds nothing: the engine keeps no images of its own.
func (e *Engine) LocalImage(ctx context.Context, ref string) (engine.Image, error) {
	return engine.Image{}, fmt.Errorf("%w: image %s: the Kubernetes engine keeps no images of its own", engine.ErrNotFound, ref)
}

func (e *Engine) NetworkSubnets(ctx context.Context, name string) ([]string, error) {
	return nil, unsupported("reading the address ranges of the sandbox network")
}

// runtimeClass is the RuntimeClass for an engine runtime: gVisor's for
// "runsc", none (the node's default) for "".
func (e *Engine) runtimeClass(rt string) *string {
	if rt == RuntimeGVisor {
		rt = e.cfg.GVisorClass
	}
	return &rt
}

// runtimeName is the engine runtime for a RuntimeClass.
func (e *Engine) runtimeName(class string) string {
	if e.isGVisor(class) {
		return RuntimeGVisor
	}
	return class
}

// isGVisor reports whether a RuntimeClass is one of gVisor's.
func (e *Engine) isGVisor(class string) bool {
	return class == e.cfg.GVisorClass || class == e.cfg.OfflineClass
}

// classFor is the RuntimeClass of a new sandbox's pod. A sandbox without
// network runs under gVisor without network where the cluster has that
// RuntimeClass: then it has no network device but loopback, whatever the
// network plugin does. Anywhere else only the network policy keeps it off
// the network, so it is made only once the network was seen to enforce the
// policy, and refused before.
func (e *Engine) classFor(ctx context.Context, spec engine.CreateSpec) (*string, error) {
	class := e.runtimeClass(spec.Runtime)
	if spec.Network != "none" {
		return class, nil
	}
	if spec.Runtime == RuntimeGVisor {
		var rc nodev1.RuntimeClass
		err := e.cfg.Client.Get(ctx, types.NamespacedName{Name: e.cfg.OfflineClass}, &rc)
		switch {
		case err == nil:
			offline := e.cfg.OfflineClass
			return &offline, nil
		case !apierrors.IsNotFound(err):
			return nil, fmt.Errorf("reading the RuntimeClass %s: %w", e.cfg.OfflineClass, err)
		}
	}
	if e.guarded.Load() {
		return class, nil
	}
	if spec.Runtime == RuntimeGVisor {
		return nil, fmt.Errorf("%w: a sandbox without network cannot be made here: the RuntimeClass %s (gVisor with no network) is not in the cluster, "+
			"and the cluster's network was not seen to enforce network policies, so the sandbox would have the network. "+
			"Install that RuntimeClass, or a network plugin that enforces network policies", engine.ErrUnsupported, e.cfg.OfflineClass)
	}
	return nil, fmt.Errorf("%w: a sandbox without network cannot be made here: without gVisor only a network policy keeps it off the network, "+
		"and the cluster's network was not seen to enforce network policies. Install a network plugin that does", engine.ErrUnsupported)
}

func (e *Engine) Create(ctx context.Context, spec engine.CreateSpec) (string, error) {
	if spec.Name == "" {
		return "", errors.New("kubeengine: a sandbox needs a name")
	}
	class, err := e.classFor(ctx, spec)
	if err != nil {
		return "", err
	}
	sb := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: objectName(spec.Name), Namespace: e.cfg.Namespace,
			Labels: e.ourLabels(),
		},
		Spec: v1alpha1.SandboxSpec{
			Image:            spec.Image,
			Command:          spec.Entrypoint,
			Env:              maps.Clone(spec.Env),
			MemoryMB:         int32(spec.MemoryMB),
			ShmMB:            int32(spec.ShmMB),
			PidsLimit:        spec.PidsLimit,
			RuntimeClassName: class,
			Network:          v1alpha1.NetworkDefault,
			Labels:           maps.Clone(spec.Labels),
		},
	}
	if spec.CPUs > 0 {
		sb.Spec.CPU = resource.NewMilliQuantity(int64(math.Round(spec.CPUs*1000)), resource.DecimalSI)
	}
	if spec.Network == "none" {
		sb.Spec.Network = v1alpha1.NetworkNone
	}
	if spec.GPU != nil {
		// Kubernetes picks the devices; only how many is asked for.
		sb.Spec.GPUs = int32(len(spec.GPU.DeviceIDs))
	}
	for _, m := range spec.Mounts {
		sb.Spec.Volumes = append(sb.Spec.Volumes, v1alpha1.VolumeMount{Name: objectName(m.Volume), MountPath: m.Path, ReadOnly: m.ReadOnly})
	}
	err = e.cfg.Client.Create(ctx, sb)
	if apierrors.IsAlreadyExists(err) {
		// The answer to an earlier create of this very sandbox may have been
		// lost. Anything else of that name is not this sandbox.
		old, gerr := e.get(ctx, spec.Name)
		if gerr == nil && e.ours(old.Labels) && maps.Equal(old.Spec.Labels, spec.Labels) && old.DeletionTimestamp.IsZero() {
			return old.Name, nil
		}
		return "", fmt.Errorf("a Sandbox named %s exists already", sb.Name)
	}
	if err != nil {
		return "", err
	}
	return sb.Name, nil
}

// CopyIn places nothing: the one file the manager puts in a sandbox, the
// helper, is in the pod already, put there by its init container.
func (e *Engine) CopyIn(ctx context.Context, id string, files []engine.File) error {
	for _, f := range files {
		if f.Path != guest.Path {
			return unsupported("copying " + f.Path + " into a sandbox")
		}
	}
	_, err := e.get(ctx, id)
	return err
}

// Start waits until the operator reports the Sandbox's pod running and, once
// the network was seen to enforce the network policy, the policy in effect
// on the pod.
func (e *Engine) Start(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, e.cfg.StartTimeout)
	defer cancel()
	tick := time.NewTicker(e.cfg.Poll)
	defer tick.Stop()
	for {
		sb, err := e.get(ctx, id)
		if err != nil {
			return err
		}
		st := sb.Status
		why := st.Message
		switch {
		case st.Phase == v1alpha1.PhaseRunning:
			if !e.guarded.Load() || policyApplies(st) {
				return nil
			}
			why = "the network policy does not apply to the pod yet"
			if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionNetworkPolicy); c == nil {
				why += "; the operator does not report on it: is it run with --network-policy-check, as the Helm chart does?"
			}
		case st.Phase.Terminal():
			return fmt.Errorf("the sandbox's pod ended before it ran: %s", st.Message)
		}
		if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReady); c != nil && v1alpha1.StuckReasons[c.Reason] {
			return fmt.Errorf("the sandbox's pod cannot start: %s", st.Message)
		}
		select {
		case <-ctx.Done():
			if why == "" {
				why = "the operator has not reported on it; is boxfork-operator running?"
			}
			return fmt.Errorf("the sandbox's pod did not start in time: %s", why)
		case <-tick.C:
		}
	}
}

// policyApplies reports whether the operator saw the network policy in
// effect on the pod.
func policyApplies(st v1alpha1.SandboxStatus) bool {
	return meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionNetworkPolicy)
}

// Remove deletes the Sandbox and waits until it is gone, which is after its
// pod is gone: the deletion is in the foreground.
func (e *Engine) Remove(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, e.cfg.RemoveTimeout)
	defer cancel()
	sb := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: objectName(id), Namespace: e.cfg.Namespace}}
	err := e.cfg.Client.Delete(ctx, sb, client.PropagationPolicy(metav1.DeletePropagationForeground))
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	tick := time.NewTicker(e.cfg.Poll)
	defer tick.Stop()
	for {
		if _, err := e.get(ctx, id); errors.Is(err, engine.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the Sandbox %s is still being deleted: %w", sb.Name, ctx.Err())
		case <-tick.C:
		}
	}
}

func (e *Engine) Pause(ctx context.Context, id string) error {
	return unsupported("pausing a sandbox")
}

func (e *Engine) Unpause(ctx context.Context, id string) error {
	return unsupported("resuming a paused sandbox")
}

func (e *Engine) Commit(ctx context.Context, id, ref string) error {
	return unsupported("saving a sandbox's files (snapshot, fork and suspend)")
}

// RemoveImage removes nothing, and that is no error: the engine never made
// an image, and a missing image is not an error. An error here would have
// the manager try again for ever to delete the image its snapshot check
// named.
func (e *Engine) RemoveImage(ctx context.Context, ref string) error {
	return nil
}

func (e *Engine) container(sb *v1alpha1.Sandbox) engine.Container {
	return engine.Container{
		ID: sb.Name, Name: sb.Name, Labels: sb.Spec.Labels,
		Running: sb.Status.Phase == v1alpha1.PhaseRunning,
		Runtime: e.runtimeName(sb.Status.Runtime),
	}
}

func (e *Engine) Inspect(ctx context.Context, id string) (engine.Container, error) {
	sb, err := e.get(ctx, id)
	if err != nil {
		return engine.Container{}, err
	}
	return e.container(sb), nil
}

// List returns the engine's own Sandboxes that carry the label among their
// boxfork labels. A Sandbox made some other way, such as with kubectl, or by
// the API service of another release, is never among them, whatever labels
// it has: the manager removes what List returns and does not remember.
func (e *Engine) List(ctx context.Context, label string) ([]engine.Container, error) {
	var list v1alpha1.SandboxList
	if err := e.cfg.Client.List(ctx, &list, client.InNamespace(e.cfg.Namespace), client.MatchingLabels(e.ourLabels())); err != nil {
		return nil, err
	}
	key, val, _ := strings.Cut(label, "=")
	out := make([]engine.Container, 0, len(list.Items))
	for i := range list.Items {
		sb := &list.Items[i]
		if !e.ours(sb.Labels) {
			continue
		}
		if got, ok := sb.Spec.Labels[key]; !ok || got != val {
			continue
		}
		out = append(out, e.container(sb))
	}
	return out, nil
}

// Trial is the engine as the manager's check of gVisor at the start sees it.
// That check's container runs only the boxfork helper and is removed at once,
// so it needs no promise of no network: a create without network gets the pod
// network, which works on any cluster.
type Trial struct{ *Engine }

func (t Trial) Create(ctx context.Context, spec engine.CreateSpec) (string, error) {
	if spec.Network == "none" {
		spec.Network = ""
	}
	return t.Engine.Create(ctx, spec)
}

// ourLabels are the labels of what this release's API service makes.
func (e *Engine) ourLabels() map[string]string {
	return map[string]string{v1alpha1.LabelCreatedBy: v1alpha1.CreatedByAPI, v1alpha1.LabelRelease: e.cfg.Release}
}

// ours tells whether an object with these labels is one this release's API
// service made.
func (e *Engine) ours(labels map[string]string) bool {
	return labels[v1alpha1.LabelCreatedBy] == v1alpha1.CreatedByAPI && labels[v1alpha1.LabelRelease] == e.cfg.Release
}

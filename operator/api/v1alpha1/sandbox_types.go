package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Labels and names the operator, the API service and the Helm chart agree on.
const (
	// LabelSandbox is on each sandbox pod, with the name of its Sandbox. The
	// chart's network policies select sandbox pods by it.
	LabelSandbox = "boxfork.dev/sandbox"
	// LabelNetwork is on each sandbox pod, with the Sandbox's network mode.
	LabelNetwork = "boxfork.dev/network"
	// LabelCreatedBy is on each Sandbox the API service made, with the value
	// CreatedByAPI. A Sandbox without it was made some other way, such as
	// with kubectl: the API service takes it into its care and never removes
	// it on its own.
	LabelCreatedBy = "boxfork.dev/created-by"
	CreatedByAPI   = "api"
	// CreatedByOperator is on each SandboxSnapshot that the operator made
	// to move a sandbox to another node.
	CreatedByOperator = "operator"
	// LabelRelease names the release of the chart a Sandbox is for: its
	// API service made it, or its operator runs it. A Sandbox made with
	// kubectl without it is run by any operator in its namespace.
	LabelRelease = "boxfork.dev/release"
	// LabelImageHash is on each sandbox pod, with a hash of its image. The
	// pods of one image, such as the copies of a fork, spread over the nodes
	// by it.
	LabelImageHash = "boxfork.dev/image-hash"
	// LabelMove is on the next pod of a move, with the name of the
	// SandboxSnapshot it starts from, until the move ends in it. A move
	// ends only in a next pod of its own snapshot, and the budget of the
	// Sandbox does not count a pod with this label.
	LabelMove = "boxfork.dev/move"

	// DefaultRuntimeClass is the RuntimeClass a Sandbox runs with when it
	// names none: gVisor's.
	DefaultRuntimeClass = "gvisor"
	// OfflineRuntimeClass is gVisor's RuntimeClass with no network: its
	// runsc has network = "none", so the sandbox has no network device but
	// loopback, whatever the network plugin does.
	OfflineRuntimeClass = "gvisor-offline"
	// ContainerName is the name of the sandbox's own container in its pod.
	ContainerName = "sandbox"
	// HelperDir is where the init container puts the boxfork helper in each
	// sandbox pod; the helper itself is guest.Path in it.
	HelperDir = "/.boxfork"
	// GPUResource is the extended resource a Sandbox's GPUs are counted in.
	GPUResource = "nvidia.com/gpu"
)

// NetworkMode is what a sandbox can reach.
// +kubebuilder:validation:Enum=default;none
type NetworkMode string

const (
	// NetworkDefault reaches the internet. The chart's network policies keep
	// it from the other sandboxes and from the cloud's metadata service.
	NetworkDefault NetworkMode = "default"
	// NetworkNone reaches nothing, and nothing reaches it. With the
	// RuntimeClass gvisor-offline the sandbox has no network device but
	// loopback. With any other RuntimeClass only the chart's network policy
	// keeps it off the network, which holds only where the network plugin
	// enforces network policies.
	NetworkNone NetworkMode = "none"
)

// VolumeMount puts a PersistentVolumeClaim at a path in the sandbox.
type VolumeMount struct {
	// Name is the name of a PersistentVolumeClaim in the Sandbox's namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// MountPath is the absolute path in the sandbox.
	// +kubebuilder:validation:Pattern=`^/`
	MountPath string `json:"mountPath"`
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
}

// SandboxSpec is the sandbox to run. It cannot change after the Sandbox is
// made: a pod cannot change that way either.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="the spec of a Sandbox cannot change; make a new Sandbox"
type SandboxSpec struct {
	// Image is the container image the sandbox starts from.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`
	// Command replaces the image's entrypoint. Left out, the sandbox runs the
	// boxfork helper's init, which waits for commands.
	// +optional
	Command []string `json:"command,omitempty"`
	// Env are the environment variables of the sandbox's first process.
	// +optional
	Env map[string]string `json:"env,omitempty"`
	// CPU is how much CPU the sandbox may use, such as 2 or 500m.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// MemoryMB is the most memory the sandbox may use, in MiB.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MemoryMB int32 `json:"memoryMB,omitempty"`
	// ShmMB is the size of /dev/shm, in MiB. Zero keeps the runtime's default.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ShmMB int32 `json:"shmMB,omitempty"`
	// PidsLimit is the most processes the sandbox may have. Kubernetes sets
	// this limit for each node (the kubelet setting podPidsLimit), not for
	// each pod, so the operator records it and does not apply it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	PidsLimit int64 `json:"pidsLimit,omitempty"`
	// GPUs is how many whole GPUs the sandbox gets, from the extended
	// resource nvidia.com/gpu.
	// +kubebuilder:validation:Minimum=0
	// +optional
	GPUs int32 `json:"gpus,omitempty"`
	// RuntimeClassName is the RuntimeClass of the sandbox's pod. Left out, it
	// is gvisor. An empty string uses the node's default runtime, which
	// shares the node's kernel: for trusted code only.
	// +kubebuilder:default=gvisor
	// +optional
	RuntimeClassName *string `json:"runtimeClassName,omitempty"`
	// Network is default (the internet, not the other sandboxes) or none.
	// +kubebuilder:default=default
	// +optional
	Network NetworkMode `json:"network,omitempty"`
	// Volumes are PersistentVolumeClaims to mount.
	// +optional
	Volumes []VolumeMount `json:"volumes,omitempty"`
	// Labels are boxfork's own labels of the sandbox, as the API service
	// reads them back. They are not Kubernetes labels and have no limits on
	// their form.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// SandboxStatus is what the operator last saw of the sandbox's pod.
type SandboxStatus struct {
	// Phase is where the sandbox is in its life; see Phase.
	// +optional
	Phase Phase `json:"phase,omitempty"`
	// +optional
	PodName string `json:"podName,omitempty"`
	// +optional
	NodeName string `json:"nodeName,omitempty"`
	// +optional
	PodIP string `json:"podIP,omitempty"`
	// Runtime is the RuntimeClass the pod runs with; empty is the node's
	// default runtime.
	// +optional
	Runtime string `json:"runtime,omitempty"`
	// Message says why the sandbox is not running, when it is not.
	// +optional
	Message string `json:"message,omitempty"`
	// Moves is how many times the sandbox moved to another node. Its pod
	// has a new name after each move: see PodName.
	// +optional
	Moves int32 `json:"moves,omitempty"`
	// Saves is how many SandboxSnapshots the operator made to move the
	// sandbox, the failed ones too. Each has a name of its own from it.
	// +optional
	Saves int32 `json:"saves,omitempty"`
	// Image is the image the pod runs in place of spec.image after a move:
	// the files the sandbox had when it last moved, as the image of a
	// SandboxSnapshot, by digest.
	// +optional
	Image string `json:"image,omitempty"`
	// Move is the move to another node that is under way, if one is.
	// +optional
	Move *SandboxMove `json:"move,omitempty"`
	// Conditions are Scheduled and Ready.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Condition types of a Sandbox.
const (
	// ConditionScheduled is true once the pod has a node.
	ConditionScheduled = "Scheduled"
	// ConditionReady is true while the sandbox's container runs.
	ConditionReady = "Ready"
	// ConditionNetworkPolicy is true once the operator saw the network
	// policy in effect on the pod: the pod no longer answered it. A network
	// plugin can start to apply a policy to a pod some time after the pod
	// runs, and until then the pod's traffic is not limited. It is there
	// only when the operator checks it (--network-policy-check).
	ConditionNetworkPolicy = "NetworkPolicy"
)

// Reasons of the Ready condition that mean the pod will not start without a
// change: an image that cannot be pulled or a container that cannot be
// made. The pod itself stays Pending, as Kubernetes keeps it, but a caller
// waiting for the sandbox can give up at once.
var StuckReasons = map[string]bool{
	"ErrImagePull":               true,
	"ImagePullBackOff":           true,
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
	"RunContainerError":          true,
}

// Sandbox is one boxfork sandbox: a pod under gVisor, with the boxfork
// helper in it.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="the name of a Sandbox has at most 63 characters: it is also its pod's host name and a label value"
// +kubebuilder:resource:shortName=sbx,categories=boxfork
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.nodeName`
// +kubebuilder:printcolumn:name="IP",type=string,JSONPath=`.status.podIP`
// +kubebuilder:printcolumn:name="Runtime",type=string,JSONPath=`.status.runtime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Moves",type=integer,JSONPath=`.status.moves`,priority=1
// +kubebuilder:printcolumn:name="Move",type=string,JSONPath=`.status.move.step`,priority=1
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
type Sandbox struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec SandboxSpec `json:"spec"`
	// +optional
	Status SandboxStatus `json:"status,omitempty"`
}

// RuntimeClass is the RuntimeClass the sandbox's pod is to run with, nil for
// the node's default.
func (s *Sandbox) RuntimeClass() *string {
	if s.Spec.RuntimeClassName == nil {
		c := DefaultRuntimeClass
		return &c
	}
	if *s.Spec.RuntimeClassName == "" {
		return nil
	}
	c := *s.Spec.RuntimeClassName
	return &c
}

// NetworkMode is the sandbox's network mode, default when left out.
func (s *Sandbox) NetworkMode() NetworkMode {
	if s.Spec.Network == "" {
		return NetworkDefault
	}
	return s.Spec.Network
}

// SandboxList is a list of Sandboxes.
//
// +kubebuilder:object:root=true
type SandboxList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Sandbox `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Sandbox{}, &SandboxList{})
}

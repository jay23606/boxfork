package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// SnapshotRepository is the last part of the repository of every
	// snapshot image, as on one machine: the manager knows a snapshot's
	// image by it.
	SnapshotRepository = "boxfork-snapshot"
	// FinalizerImage is on each SandboxSnapshot until a node agent has
	// deleted its image from the registry.
	FinalizerImage = "boxfork.dev/image"
)

// SnapshotPhase is where a SandboxSnapshot is in its life:
//
//	Pending -> Ready or Failed
//
// Both ends are ends: a snapshot that failed is not tried again, and one that
// is ready does not change. Make a new SandboxSnapshot for a new copy.
// +kubebuilder:validation:Enum=Pending;Ready;Failed
type SnapshotPhase string

const (
	// SnapshotPending waits for the node agent of the Sandbox's node to save
	// its files.
	SnapshotPending SnapshotPhase = "Pending"
	// SnapshotReady has its files in the registry, as Status.Image.
	SnapshotReady SnapshotPhase = "Ready"
	// SnapshotFailed could not be saved; Status.Message says why.
	SnapshotFailed SnapshotPhase = "Failed"
)

var snapshotMoves = map[SnapshotPhase][]SnapshotPhase{
	"":              {SnapshotPending, SnapshotReady, SnapshotFailed},
	SnapshotPending: {SnapshotReady, SnapshotFailed},
	SnapshotReady:   nil,
	SnapshotFailed:  nil,
}

// Done reports whether the phase is an end.
func (p SnapshotPhase) Done() bool { return p == SnapshotReady || p == SnapshotFailed }

// Next is the phase a SandboxSnapshot in phase p moves to when want is asked
// for: want if the machine allows the move, p otherwise.
func (p SnapshotPhase) Next(want SnapshotPhase) SnapshotPhase {
	for _, to := range snapshotMoves[p] {
		if to == want {
			return want
		}
	}
	return p
}

// SandboxSnapshotSpec names the Sandbox whose files are saved. It cannot
// change after the SandboxSnapshot is made.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="the spec of a SandboxSnapshot cannot change; make a new SandboxSnapshot"
type SandboxSnapshotSpec struct {
	// Sandbox is the name of a running Sandbox in the same namespace. The
	// node agent of its node saves the files of its container.
	// +kubebuilder:validation:MinLength=1
	Sandbox string `json:"sandbox"`
}

// SandboxSnapshotStatus is what the node agent reports.
type SandboxSnapshotStatus struct {
	// Phase is where the snapshot is in its life; see SnapshotPhase.
	// +optional
	Phase SnapshotPhase `json:"phase,omitempty"`
	// Image is the image that holds the saved files, with its digest. A
	// Sandbox with this image starts from them, on any node.
	// +optional
	Image string `json:"image,omitempty"`
	// NodeName is the node whose agent saved the files.
	// +optional
	NodeName string `json:"nodeName,omitempty"`
	// Attempts is how many saves the node agent started. A save that
	// started and did not end, as when the agent was killed or evicted in
	// it, is not tried again: the snapshot fails.
	// +optional
	Attempts int32 `json:"attempts,omitempty"`
	// SourceImage is the image the Sandbox ran.
	// +optional
	SourceImage string `json:"sourceImage,omitempty"`
	// Layers is how many layers Image has.
	// +optional
	Layers int32 `json:"layers,omitempty"`
	// Size is the size of the layer of saved files, compressed, in bytes.
	// +optional
	Size int64 `json:"size,omitempty"`
	// Message says why the snapshot failed, or what it waits for.
	// +optional
	Message string `json:"message,omitempty"`
}

// SandboxSnapshot is the files of a running Sandbox, saved as an image in the
// cluster's registry. A Sandbox made from that image has the files, on any
// node. Running processes and memory are not saved.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="the name of a SandboxSnapshot has at most 63 characters: it is the tag of its image"
// +kubebuilder:resource:shortName=sbxsnap,categories=boxfork
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Sandbox",type=string,JSONPath=`.spec.sandbox`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.nodeName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.status.image`,priority=1
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
type SandboxSnapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec SandboxSnapshotSpec `json:"spec"`
	// +optional
	Status SandboxSnapshotStatus `json:"status,omitempty"`
}

// SandboxSnapshotList is a list of SandboxSnapshots.
//
// +kubebuilder:object:root=true
type SandboxSnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxSnapshot `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SandboxSnapshot{}, &SandboxSnapshotList{})
}

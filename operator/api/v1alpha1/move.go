package v1alpha1

import (
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// MoveStep is where the move of a sandbox to another node is:
//
//	Saving -> Starting -> (done: the move is removed from the status)
//	Saving -> Failed
//
// The operator moves a running sandbox off a node that is to be emptied,
// such as one that kubectl drain cordoned. The files go with it; the
// processes do not.
// +kubebuilder:validation:Enum=Saving;Starting;Failed
type MoveStep string

const (
	// MoveSaving waits for the node agent to save the files of the pod
	// that leaves, as the SandboxSnapshot Snapshot.
	MoveSaving MoveStep = "Saving"
	// MoveStarting has the files saved: the pod that leaves is deleted and
	// the next pod starts from the files, on another node.
	MoveStarting MoveStep = "Starting"
	// MoveFailed could not save the files. The sandbox runs on where it is,
	// and the drain of its node waits, until the node can take sandboxes
	// again.
	MoveFailed MoveStep = "Failed"
)

// SandboxMove is a move of a sandbox to another node.
type SandboxMove struct {
	Step MoveStep `json:"step"`
	// From is the node the sandbox leaves.
	From string `json:"from"`
	// Pod is the pod that leaves, and PodUID its UID: only that pod is
	// deleted.
	Pod    string    `json:"pod"`
	PodUID types.UID `json:"podUID"`
	// Snapshot is the SandboxSnapshot that saves the files.
	Snapshot string `json:"snapshot"`
	// Attempts is how many SandboxSnapshots this move made.
	Attempts int32 `json:"attempts"`
	// Started is when the move started.
	Started metav1.Time `json:"started"`
	// Message says what the move waits for, or why it failed.
	// +optional
	Message string `json:"message,omitempty"`
}

// PodName is the name of the pod of a Sandbox after it moved this many
// times. The first pod has the name of the Sandbox. Each move gives a new
// name: kubectl drain evicts a pod by its name, and must not find the pod
// that took its place on another node.
func PodName(sandbox string, moves int32) string {
	if moves == 0 {
		return sandbox
	}
	return sandbox + "-m" + strconv.Itoa(int(moves))
}

// Pod is the name of the Sandbox's pod now. The Sandbox must control a pod
// of that name for the pod to be its own.
func (s *Sandbox) Pod() string { return PodName(s.Name, s.Status.Moves) }

// Moving reports whether the sandbox is between two nodes: a command waits
// until it is on the new one.
func (s *Sandbox) Moving() bool {
	return s.Status.Move != nil && s.Status.Move.Step != MoveFailed
}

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
//	Starting -> Failed
//
// The operator moves a running sandbox off a node that is to be emptied,
// such as one that kubectl drain cordoned. The files go with it; the
// processes do not.
// +kubebuilder:validation:Enum=Saving;Starting;Failed
type MoveStep string

const (
	// MoveSaving waits for the node agent to save the files of the pod
	// that leaves, as the SandboxSnapshot Snapshot. From the read of the
	// files on, the agent keeps that pod frozen: nothing it writes after
	// the save is lost without an error.
	MoveSaving MoveStep = "Saving"
	// MoveStarting has the files saved: the next pod starts from them, on
	// another node, while the pod that leaves stays frozen. The pod that
	// leaves is deleted only once the next pod runs.
	MoveStarting MoveStep = "Starting"
	// MoveFailed could not save the files, or could not start the next
	// pod. The sandbox runs on in the pod that was to leave, and the drain
	// of its node waits, until the node can take sandboxes again.
	MoveFailed MoveStep = "Failed"
)

// SandboxMove is a move of a sandbox to another node.
type SandboxMove struct {
	Step MoveStep `json:"step"`
	// From is the node the sandbox leaves.
	From string `json:"from"`
	// Pod is the pod that leaves, and PodUID its UID: only that pod is
	// deleted, and the node agent keeps only that pod frozen.
	Pod    string    `json:"pod"`
	PodUID types.UID `json:"podUID"`
	// Snapshot is the SandboxSnapshot that saves the files.
	Snapshot string `json:"snapshot"`
	// Image is the image of the saved files, which the next pod starts
	// from: the image of Snapshot, once it is Ready.
	// +optional
	Image string `json:"image,omitempty"`
	// Attempts is how many SandboxSnapshots this move made since it
	// started, or started again.
	Attempts int32 `json:"attempts"`
	// Retries is how many times the move started again after it failed,
	// while the node stayed marked.
	// +optional
	Retries int32 `json:"retries,omitempty"`
	// Started is when the move started.
	Started metav1.Time `json:"started"`
	// Since is when the move got to its step. A step that takes longer
	// than its limit ends the move.
	// +optional
	Since metav1.Time `json:"since,omitempty"`
	// Message says what the move waits for, or why it failed.
	// +optional
	Message string `json:"message,omitempty"`
}

// Holds reports whether the move keeps the pod with this UID frozen: from
// the save of its files until the move ends.
func (m *SandboxMove) Holds(pod types.UID) bool {
	return m != nil && pod != "" && m.PodUID == pod && (m.Step == MoveSaving || m.Step == MoveStarting)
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

// Pod is the name of the Sandbox's pod now: during a move, the pod that
// leaves. The Sandbox must control a pod of that name for the pod to be its
// own.
func (s *Sandbox) Pod() string { return PodName(s.Name, s.Status.Moves) }

// Next is the name of the next pod of a move.
func (s *Sandbox) Next() string { return PodName(s.Name, s.Status.Moves+1) }

// Moving reports whether the sandbox is between two nodes: a command waits
// until the move ends.
func (s *Sandbox) Moving() bool {
	return s.Status.Move != nil && s.Status.Move.Step != MoveFailed
}

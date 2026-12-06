package v1alpha1

// Phase is where a Sandbox is in its life. It only moves forward:
//
//	Pending -> Running -> Succeeded or Failed
//	Pending -> Succeeded or Failed
//
// A sandbox that has ended never runs again, and one that has run never
// waits again: a pod lost after it ran is Failed, not made a second time.
// A move to another node is the one exception: the phase stays Running
// while the next pod starts from the files the node agent saved.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type Phase string

const (
	// PhasePending waits for its pod to be scheduled and started.
	PhasePending Phase = "Pending"
	// PhaseRunning has its container running.
	PhaseRunning Phase = "Running"
	// PhaseSucceeded ended with exit code 0.
	PhaseSucceeded Phase = "Succeeded"
	// PhaseFailed ended any other way, or lost its pod.
	PhaseFailed Phase = "Failed"
)

// moves lists, for each phase, the phases it may move to. The empty phase is
// a Sandbox the operator has not seen yet.
var moves = map[Phase][]Phase{
	"":             {PhasePending, PhaseRunning, PhaseSucceeded, PhaseFailed},
	PhasePending:   {PhaseRunning, PhaseSucceeded, PhaseFailed},
	PhaseRunning:   {PhaseSucceeded, PhaseFailed},
	PhaseSucceeded: nil,
	PhaseFailed:    nil,
}

// Terminal reports whether the phase is an end.
func (p Phase) Terminal() bool { return p == PhaseSucceeded || p == PhaseFailed }

// Next is the phase a Sandbox in phase p moves to when its pod is seen in
// phase seen: seen if the machine allows the move, p otherwise.
func (p Phase) Next(seen Phase) Phase {
	if seen == p {
		return p
	}
	for _, to := range moves[p] {
		if to == seen {
			return seen
		}
	}
	return p
}

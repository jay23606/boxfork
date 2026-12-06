package controller

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"boxfork/operator/api/v1alpha1"
)

// seen is what the operator sees of a Sandbox's pod: the phase it points to
// and why, with the two conditions.
type seen struct {
	phase     v1alpha1.Phase
	message   string
	scheduled metav1.Condition
	ready     metav1.Condition
}

func cond(t string, ok bool, reason, msg string) metav1.Condition {
	s := metav1.ConditionFalse
	if ok {
		s = metav1.ConditionTrue
	}
	return metav1.Condition{Type: t, Status: s, Reason: reason, Message: msg}
}

// observe reads a pod the Sandbox owns. It is a pure function of the pod.
func observe(pod *corev1.Pod) seen {
	sched := cond(v1alpha1.ConditionScheduled, true, "Scheduled", "the pod has a node")
	if pod.Spec.NodeName == "" {
		sched = cond(v1alpha1.ConditionScheduled, false, "WaitingForScheduler", "the pod waits for a node")
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
				reason := c.Reason
				if reason == "" {
					reason = "Unschedulable"
				}
				sched = cond(v1alpha1.ConditionScheduled, false, reason, c.Message)
			}
		}
	}

	switch pod.Status.Phase {
	case corev1.PodSucceeded:
		return seen{v1alpha1.PhaseSucceeded, "the sandbox's process ended with exit code 0", sched,
			cond(v1alpha1.ConditionReady, false, "Ended", "the sandbox's process ended")}
	case corev1.PodFailed:
		msg := ended(pod)
		return seen{v1alpha1.PhaseFailed, msg, sched, cond(v1alpha1.ConditionReady, false, "Ended", msg)}
	}

	if cs := status(pod.Status.ContainerStatuses, v1alpha1.ContainerName); cs != nil && cs.State.Running != nil {
		return seen{phase: v1alpha1.PhaseRunning, scheduled: sched,
			ready: cond(v1alpha1.ConditionReady, true, "Running", "the sandbox's container runs")}
	}
	if pod.Status.Phase == corev1.PodUnknown {
		// The node does not answer. What the sandbox was stays recorded.
		return seen{phase: "", message: "the pod's node does not answer", scheduled: sched,
			ready: cond(v1alpha1.ConditionReady, false, "NodeLost", "the pod's node does not answer")}
	}

	// Still to start. Say what holds it up, the most specific reason first.
	if !isTrue(sched) {
		return seen{v1alpha1.PhasePending, "not scheduled: " + sched.Message, sched,
			cond(v1alpha1.ConditionReady, false, sched.Reason, sched.Message)}
	}
	for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, cs := range list {
			if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "PodInitializing" && w.Reason != "ContainerCreating" {
				msg := fmt.Sprintf("container %s: %s", cs.Name, w.Reason)
				if w.Message != "" {
					msg += ": " + w.Message
				}
				return seen{v1alpha1.PhasePending, msg, sched, cond(v1alpha1.ConditionReady, false, w.Reason, msg)}
			}
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
				// An init container that failed: with RestartPolicy Never
				// the pod fails next.
				msg := fmt.Sprintf("container %s ended with exit code %d", cs.Name, t.ExitCode)
				if t.Message != "" {
					msg += ": " + strings.TrimSpace(t.Message)
				}
				return seen{v1alpha1.PhasePending, msg, sched, cond(v1alpha1.ConditionReady, false, "InitFailed", msg)}
			}
		}
	}
	return seen{v1alpha1.PhasePending, "the pod is starting", sched,
		cond(v1alpha1.ConditionReady, false, "Starting", "the pod is starting")}
}

func isTrue(c metav1.Condition) bool { return c.Status == metav1.ConditionTrue }

// ended says how a failed pod ended.
func ended(pod *corev1.Pod) string {
	if cs := status(pod.Status.ContainerStatuses, v1alpha1.ContainerName); cs != nil && cs.State.Terminated != nil {
		t := cs.State.Terminated
		msg := fmt.Sprintf("the sandbox's process ended with exit code %d", t.ExitCode)
		if t.Reason != "" && t.Reason != "Error" && t.Reason != "Completed" {
			msg += " (" + t.Reason + ")"
		}
		return msg
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return fmt.Sprintf("the init container %s ended with exit code %d", cs.Name, t.ExitCode)
		}
	}
	msg := "the pod failed"
	if pod.Status.Reason != "" {
		msg += ": " + pod.Status.Reason
	}
	if pod.Status.Message != "" {
		msg += ": " + pod.Status.Message
	}
	return msg
}

func status(list []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range list {
		if list[i].Name == name {
			return &list[i]
		}
	}
	return nil
}

// apply moves a Sandbox's status to what was seen, as far as the phase
// machine allows. It reports whether anything changed.
func apply(sb *v1alpha1.Sandbox, s seen, pod *corev1.Pod) bool {
	before := sb.Status.DeepCopy()
	st := &sb.Status
	st.Phase = st.Phase.Next(s.phase)
	if st.Phase == "" {
		st.Phase = v1alpha1.PhasePending
	}
	if st.Phase == s.phase || s.phase == "" {
		st.Message = s.message
	}
	if pod != nil {
		st.PodName, st.NodeName, st.PodIP = pod.Name, pod.Spec.NodeName, pod.Status.PodIP
		st.Runtime = ""
		if pod.Spec.RuntimeClassName != nil {
			st.Runtime = *pod.Spec.RuntimeClassName
		}
	}
	if st.Phase.Terminal() {
		st.PodIP = ""
	}
	s.scheduled.ObservedGeneration = sb.Generation
	s.ready.ObservedGeneration = sb.Generation
	meta.SetStatusCondition(&st.Conditions, s.scheduled)
	meta.SetStatusCondition(&st.Conditions, s.ready)
	return !equality.Semantic.DeepEqual(before, st)
}

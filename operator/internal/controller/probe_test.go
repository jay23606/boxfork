package controller

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"boxfork/operator/api/v1alpha1"
)

func TestTheNetworkPolicyIsCheckedOnTheRunningPodUntilItApplies(t *testing.T) {
	b := newBed(t, newSandbox("box", nil))
	enforced := false
	var probed []string
	b.r.ProbeNetwork = func(_ context.Context, ip string) bool {
		probed = append(probed, ip)
		return enforced
	}
	reconcile := func() ctrl.Result {
		t.Helper()
		res, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "box"}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	reconcile()
	if len(probed) != 0 {
		t.Fatalf("a pod that does not run was probed: %v", probed)
	}
	b.setPod("box", running)

	res := reconcile()
	c := meta.FindStatusCondition(b.sandbox("box").Status.Conditions, v1alpha1.ConditionNetworkPolicy)
	if len(probed) != 1 || probed[0] != "10.244.0.7" || c == nil || c.Status != metav1.ConditionFalse || c.Reason != "NotYetEnforced" {
		t.Fatalf("probed %v, condition %+v", probed, c)
	}
	if res.RequeueAfter != policyRetry {
		t.Errorf("a pod not yet under the policy is looked at again after %v, want %v", res.RequeueAfter, policyRetry)
	}

	enforced = true
	res = reconcile()
	if !meta.IsStatusConditionTrue(b.sandbox("box").Status.Conditions, v1alpha1.ConditionNetworkPolicy) || res.RequeueAfter != 0 {
		t.Fatalf("enforced: conditions %+v, requeue %v", b.sandbox("box").Status.Conditions, res.RequeueAfter)
	}
	reconcile()
	if len(probed) != 2 {
		t.Errorf("a pod with the policy in effect was probed again: %v", probed)
	}
}

func TestAPodLongWithoutThePolicyIsProbedLessOften(t *testing.T) {
	sb := newSandbox("box", nil)
	sb.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionNetworkPolicy, Status: metav1.ConditionFalse, Reason: "NotYetEnforced",
		LastTransitionTime: metav1.NewTime(metav1.Now().Add(-2 * policySlow)),
	}}
	b := newBed(t, sb)
	b.r.ProbeNetwork = func(context.Context, string) bool { return false }
	b.reconcile("box")
	b.setPod("box", running)
	res, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "box"}})
	if err != nil || res.RequeueAfter != policyRetrySlow {
		t.Fatalf("got %v %v, want a retry after %v", res, err, policyRetrySlow)
	}
}

func TestWithoutAProbeThereIsNoNetworkPolicyCondition(t *testing.T) {
	b := newBed(t, newSandbox("box", nil))
	b.reconcile("box")
	b.setPod("box", running)
	b.reconcile("box")
	if c := meta.FindStatusCondition(b.sandbox("box").Status.Conditions, v1alpha1.ConditionNetworkPolicy); c != nil {
		t.Errorf("condition %+v", c)
	}
}

// dialer gives one answer to every connection.
func dialer(conn net.Conn, err error) Dial {
	return func(_ context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != "10.244.0.7:1" {
			return nil, errors.New("dialled " + network + " " + addr)
		}
		return conn, err
	}
}

func TestThePolicyAppliesOnlyWhenThePodDoesNotAnswer(t *testing.T) {
	ours, theirs := net.Pipe()
	defer theirs.Close()
	sys := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", err)} }
	for _, c := range []struct {
		name    string
		conn    net.Conn
		err     error
		applies bool
	}{
		{"a connection", ours, nil, false},
		{"connection refused", nil, sys(syscall.ECONNREFUSED), false},
		{"no answer", nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}, true},
		{"unreachable", nil, sys(syscall.EHOSTUNREACH), true},
	} {
		if got := PolicyProbe(dialer(c.conn, c.err))(context.Background(), "10.244.0.7"); got != c.applies {
			t.Errorf("%s: the policy applies = %v, want %v", c.name, got, c.applies)
		}
	}
}

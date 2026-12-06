package controller

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"boxfork/operator/api/v1alpha1"
)

// controlBed is a cluster with the operator's own pod in it. A pod made there
// runs at once with the address 10.244.0.50, as the kubelet would make it,
// unless runs is false.
func controlBed(t *testing.T, runs bool) client.Client {
	t.Helper()
	own := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bf-operator-x", Namespace: ns, UID: "uid-operator"}}
	return fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(own).WithStatusSubresource(&corev1.Pod{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			pod := obj.(*corev1.Pod)
			if pod.Name == "" && pod.GenerateName != "" {
				pod.Name = pod.GenerateName + "abcde"
			}
			if err := c.Create(ctx, pod, opts...); err != nil {
				return err
			}
			if runs {
				pod.Status.Phase, pod.Status.PodIP = corev1.PodRunning, "10.244.0.50"
				return c.Status().Update(ctx, pod)
			}
			return nil
		}}).Build()
}

func controlDial(err error) Dial {
	return func(_ context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != "10.244.0.50:1" {
			return nil, errors.New("dialled " + network + " " + addr)
		}
		return nil, err
	}
}

var operatorPod = types.NamespacedName{Namespace: ns, Name: "bf-operator-x"}

func TestTheProbeIsTrustedOnlyWhenAPodNoPolicyCoversRefusesIt(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	c := controlBed(t, true)
	if err := ProveProbe(ctx(t), c, controlDial(refused), operatorPod, helper, time.Second, time.Millisecond); err != nil {
		t.Fatalf("a pod that refuses the operator: %v", err)
	}
	var pods corev1.PodList
	if err := c.List(context.Background(), &pods, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	var made *corev1.Pod
	for i := range pods.Items {
		if pods.Items[i].Name != operatorPod.Name {
			made = &pods.Items[i]
		}
	}
	if made == nil {
		t.Fatal("no pod was made to check the probe on")
	}
	// It goes with the operator's pod, and no network policy of boxfork's
	// covers it.
	if refs := made.OwnerReferences; len(refs) != 1 || refs[0].Kind != "Pod" || refs[0].Name != operatorPod.Name || refs[0].UID != "uid-operator" {
		t.Errorf("owner references: %+v", refs)
	}
	for _, l := range []string{v1alpha1.LabelSandbox, v1alpha1.LabelNetwork, "app.kubernetes.io/component"} {
		if _, ok := made.Labels[l]; ok {
			t.Errorf("label %s: a network policy may select it: %v", l, made.Labels)
		}
	}
	if len(made.Spec.Containers) != 1 || made.Spec.Containers[0].Image != helper || made.Spec.RuntimeClassName != nil {
		t.Errorf("spec: %+v", made.Spec)
	}

	for _, bad := range []struct {
		name string
		err  error
		runs bool
		want string
	}{
		{"no answer", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, true, "timeout"},
		{"no route", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, true, "no route"},
		{"a pod that does not run", refused, false, "does not run"},
	} {
		err := ProveProbe(ctx(t), controlBed(t, bad.runs), controlDial(bad.err), operatorPod, helper, 50*time.Millisecond, time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: got %v, want an error that says %q", bad.name, err, bad.want)
		}
	}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

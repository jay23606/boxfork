package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// admission is the Pod Security of a namespace, as the API server applies
// it to each pod made there, dry runs too.
type admission struct {
	refuseHostPath bool // baseline and restricted
	refuseRoot     bool // restricted: a sandbox runs as root
	seen           int
}

func (a *admission) client(t *testing.T) client.Client {
	return fake.NewClientBuilder().WithScheme(newScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			a.seen++
			gr := schema.GroupResource{Resource: "pods"}
			for _, v := range pod.Spec.Volumes {
				if v.HostPath != nil && a.refuseHostPath {
					return apierrors.NewForbidden(gr, pod.Name, fmt.Errorf(`violates PodSecurity "baseline:latest": hostPath volumes (volume %q)`, v.Name))
				}
			}
			if a.refuseRoot {
				return apierrors.NewForbidden(gr, pod.Name, fmt.Errorf(`violates PodSecurity "restricted:latest": runAsNonRoot != true`))
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
}

// The operator makes pods in its namespace, so a namespace that admits a
// pod with a hostPath gives a compromised operator root on a node. At its
// start the operator shows that its namespace admits the pod of a sandbox
// and refuses the same pod with a hostPath, with dry runs that make
// nothing.
func TestThePodSecurityOfTheNamespace(t *testing.T) {
	for _, c := range []struct {
		name string
		adm  admission
		want string // "" for no error
	}{
		{"baseline", admission{refuseHostPath: true}, ""},
		{"none", admission{}, "kubectl label namespace " + ns + " pod-security.kubernetes.io/enforce=baseline"},
		{"restricted", admission{refuseHostPath: true, refuseRoot: true}, "refuses the pod of a sandbox"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := c.adm.client(t)
			r := &SandboxReconciler{Client: cl, HelperImage: helper}
			err := r.CheckPodSecurity(context.Background(), ns)
			if c.want == "" && err != nil {
				t.Fatalf("the check failed: %v", err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("the check gave %v, want an error with %q", err, c.want)
			}
			if c.adm.seen == 0 {
				t.Fatal("the check sent no pod to the API server")
			}
			var pods corev1.PodList
			if err := cl.List(context.Background(), &pods); err != nil || len(pods.Items) != 0 {
				t.Fatalf("the check left pods %v (%v): its creates are not dry runs", pods.Items, err)
			}
		})
	}
}

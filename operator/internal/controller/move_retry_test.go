package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"boxfork/operator/api/v1alpha1"
)

// A next pod that the API server does not make for a moment, as when a
// call times out, is made again within the limit of the step: the move
// does not fail, and the drain does not wait for a person. A call that
// timed out after the API server kept the pod gives one next pod.
func TestANextPodThatCannotBeMadeForAMomentIsMadeAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(b *bed) client.Client
	}{
		{"the call timed out, and the pod was kept", func(b *bed) client.Client {
			made := false
			return interceptor.NewClient(b.c.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if p, ok := obj.(*corev1.Pod); ok && p.Name == "box-m1" && !made {
						made = true
						if err := c.Create(ctx, obj, opts...); err != nil {
							return err
						}
						return apierrors.NewTimeoutError("the request did not end in time", 1)
					}
					return c.Create(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Pod); ok && key.Name == "box-m1" && made {
						// The cache has not seen it yet.
						made = false
						return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
		}},
		{"the API server did not answer", func(b *bed) client.Client {
			failed := false
			b.r.APIReader = interceptor.NewClient(b.c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1alpha1.Sandbox); ok && !failed {
						failed = true
						return apierrors.NewServiceUnavailable("the API server is not ready")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			return b.c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c := savedBox(t)
			b.r.Client = tc.fail(b)
			res := b.result("box")
			mv := b.sandbox("box").Status.Move
			if mv == nil || mv.Step != v1alpha1.MoveStarting {
				t.Fatalf("after a short error: %+v, want the move to go on", mv)
			}
			if res.RequeueAfter <= 0 || res.RequeueAfter > 30*time.Second {
				t.Errorf("look again after %v, want soon", res.RequeueAfter)
			}
			c.add(res.RequeueAfter)
			b.reconcile("box")
			b.reconcile("box")
			if got := b.podNames(); len(got) != 2 || !b.has("box-m1") {
				t.Fatalf("pods %v: want the pod that leaves and one next pod", got)
			}
			b.r.Client = b.c
			b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
			b.reconcile("box")
			if st := b.sandbox("box").Status; st.Move != nil || st.Moves != 1 {
				t.Fatalf("after the next pod runs: %+v", st)
			}
		})
	}
}

// A next pod that the API server does not make up to the limit of the
// step ends the move, with the error.
func TestANextPodThatCannotBeMadeUpToTheLimitEndsTheMove(t *testing.T) {
	b, c := savedBox(t)
	b.r.Client = interceptor.NewClient(b.c.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if p, ok := obj.(*corev1.Pod); ok && p.Name == "box-m1" {
			return apierrors.NewTimeoutError("the request did not end in time", 1)
		}
		return cl.Create(ctx, obj, opts...)
	}})
	for range 20 {
		b.reconcile("box")
		if mv := b.sandbox("box").Status.Move; mv.Step != v1alpha1.MoveStarting {
			t.Fatalf("before the limit: %+v", mv)
		}
		c.add(defaultStartTimeout / 25)
	}
	c.add(defaultStartTimeout)
	b.reconcile("box")
	mv := b.sandbox("box").Status.Move
	if mv == nil || mv.Step != v1alpha1.MoveFailed || !strings.Contains(mv.Message, "did not end in time") {
		t.Fatalf("at the limit: %+v", mv)
	}
	if got := b.podNames(); len(got) != 1 || got[0] != "box" {
		t.Errorf("pods %v", got)
	}
}

// A move that failed starts again while the node stays marked: after 30
// seconds, 1 minute, and 2 minutes. After 3 more tries the move stays
// failed, and the drain waits for a person.
func TestAFailedMoveStartsAgainWhileTheNodeIsMarked(t *testing.T) {
	b, c := savedBox(t)
	quota := true
	b.r.Client = interceptor.NewClient(b.c.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if p, ok := obj.(*corev1.Pod); ok && p.Name == "box-m1" && quota {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, p.Name, errorString("exceeded quota: sandboxes"))
		}
		return cl.Create(ctx, obj, opts...)
	}})
	snaps := map[string]bool{}
	for try := range maxMoveRetries + 1 {
		b.reconcile("box")
		sb := b.sandbox("box")
		mv := sb.Status.Move
		if mv == nil || mv.Step != v1alpha1.MoveFailed || mv.Retries != int32(try) || !strings.Contains(mv.Message, "exceeded quota") {
			t.Fatalf("try %d: %+v", try, mv)
		}
		snaps[mv.Snapshot] = true
		if !b.has("box") || sb.Status.PodName != "box" {
			t.Fatalf("try %d: pods %v", try, b.podNames())
		}
		if try == maxMoveRetries {
			break
		}
		wait := 30 * time.Second << try
		if !strings.Contains(mv.Message, "starts again in "+wait.String()) {
			t.Errorf("try %d: the message does not say when the move starts again: %s", try, mv.Message)
		}
		if res := b.result("box"); res.RequeueAfter <= 0 || res.RequeueAfter > wait {
			t.Errorf("try %d: look again after %v, want by %v", try, res.RequeueAfter, wait)
		}
		c.add(wait - time.Second)
		b.reconcile("box")
		if mv := b.sandbox("box").Status.Move; mv.Step != v1alpha1.MoveFailed {
			t.Fatalf("try %d: started again before %v: %+v", try, wait, mv)
		}
		c.add(time.Second)
		b.reconcile("box") // the move starts again
		if mv := b.sandbox("box").Status.Move; mv.Step != v1alpha1.MoveSaving || mv.Retries != int32(try+1) || mv.Attempts != 1 || snaps[mv.Snapshot] {
			t.Fatalf("try %d: the move did not start again with a new save: %+v", try, mv)
		}
		b.reconcile("box") // its SandboxSnapshot
		b.saved(b.sandbox("box").Status.Move.Snapshot, v1alpha1.SnapshotReady, snapImage, "")
		b.reconcile("box")
	}
	c.add(time.Hour)
	if res := b.result("box"); res.RequeueAfter != 0 {
		t.Errorf("after the last try: look again after %v", res.RequeueAfter)
	}
	if mv := b.sandbox("box").Status.Move; mv.Step != v1alpha1.MoveFailed || mv.Retries != maxMoveRetries {
		t.Fatalf("after the last try: %+v", mv)
	}

	// Once there is room, an uncordon and a cordon start a new move.
	quota = false
	b.node("node-1", uncordon)
	b.reconcile("box")
	b.node("node-1", cordon)
	b.reconcile("box")
	if mv := b.sandbox("box").Status.Move; mv == nil || mv.Step != v1alpha1.MoveSaving || mv.Retries != 0 {
		t.Fatalf("a new move: %+v", mv)
	}
}

// The pod that leaves is gone while the move is in Saving, and the save
// ended: the saved files are all the sandbox has. When moves are turned
// off, or the node is uncordoned, before the operator saw the save end,
// the next pod still starts from those files. When moves are off and the
// files are not saved, the sandbox fails with its pod.
func TestASavedMoveWhosePodIsGoneGoesOnWhenItIsLetGo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		letGo  func(b *bed)
		saved  bool
		onward bool
	}{
		{"moves off, files saved", func(b *bed) { b.r.Moves = false }, true, true},
		{"uncordon, files saved", func(b *bed) { b.node("node-1", uncordon) }, true, true},
		{"moves off, files not saved", func(b *bed) { b.r.Moves = false }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := runningBox(t)
			b.node("node-1", cordon)
			b.reconcile("box") // the move, in the status
			b.reconcile("box") // its SandboxSnapshot
			snap := b.sandbox("box").Status.Move.Snapshot
			if err := b.c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: ns}}); err != nil {
				t.Fatal(err)
			}
			if tc.saved {
				b.saved(snap, v1alpha1.SnapshotReady, snapImage, "")
			}
			tc.letGo(b)
			for range 3 {
				b.reconcile("box")
			}
			st := b.sandbox("box").Status
			if !tc.onward {
				if st.Phase != v1alpha1.PhaseFailed || st.Move != nil || b.has("box-m1") {
					t.Fatalf("files not saved: %+v, pods %v; want the sandbox failed with its pod", st, b.podNames())
				}
				return
			}
			if st.Phase != v1alpha1.PhaseRunning || st.Move == nil || st.Move.Step != v1alpha1.MoveStarting || !b.has("box-m1") {
				t.Fatalf("files saved: %+v, pods %v; want the next pod from them", st, b.podNames())
			}
			b.setPod("box-m1", func(p *corev1.Pod) { running(p); p.Spec.NodeName = "node-2" })
			b.reconcile("box")
			if st := b.sandbox("box").Status; st.Phase != v1alpha1.PhaseRunning || st.Move != nil || st.Moves != 1 || st.Image != snapImage {
				t.Fatalf("after the next pod runs: %+v", st)
			}
		})
	}
}

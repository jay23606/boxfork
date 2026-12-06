package kubeengine

import (
	"context"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"boxfork/internal/engine"
	"boxfork/operator/api/v1alpha1"
)

// A command for a sandbox that moves to another node waits until it is
// there, and runs in its next pod: the client keeps the sandbox's ID.
func TestACommandWaitsForAMoveAndRunsInTheNextPod(t *testing.T) {
	ran := make(chan string, 1)
	b := newBed(t, func(_ context.Context, pod string, _ []string, _ io.Reader, _, _ io.Writer) error {
		ran <- pod
		return nil
	})
	id, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	b.setStatus(id, func(st *v1alpha1.SandboxStatus) {
		st.Move = &v1alpha1.SandboxMove{Step: v1alpha1.MoveSaving, From: "node-1", Pod: id, Snapshot: id + "-move1", Attempts: 1}
	})
	done := make(chan error, 1)
	go func() {
		s, err := b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{"true"}})
		if err == nil {
			io.ReadAll(s.Stdout)
			err = s.Close()
		}
		done <- err
	}()
	select {
	case pod := <-ran:
		t.Fatalf("the command ran in %s while the sandbox moved", pod)
	case err := <-done:
		t.Fatalf("the command ended while the sandbox moved: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	// The operator's next pod runs, and the move ends.
	sb := b.sandbox(id)
	yes := true
	next := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.PodName(id, 1), Namespace: ns, OwnerReferences: []metav1.OwnerReference{{
		APIVersion: v1alpha1.GroupVersion.String(), Kind: "Sandbox", Name: sb.Name, UID: sb.UID, Controller: &yes}}}}
	if err := b.c.Create(ctx, next); err != nil {
		t.Fatal(err)
	}
	b.setStatus(id, func(st *v1alpha1.SandboxStatus) { st.Moves, st.Move, st.PodName = 1, nil, next.Name })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if pod := <-ran; pod != next.Name {
		t.Errorf("ran in %s, want the next pod %s", pod, next.Name)
	}
}

func TestACommandForAMoveThatDoesNotEndSaysWhy(t *testing.T) {
	b := newBed(t, nil)
	id, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	b.setStatus(id, func(st *v1alpha1.SandboxStatus) {
		st.Move = &v1alpha1.SandboxMove{Step: v1alpha1.MoveStarting, From: "node-1", Message: "the next pod: not scheduled: 0/3 nodes are available"}
	})
	_, err = b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{"true"}})
	if err == nil || !strings.Contains(err.Error(), "node-1") || !strings.Contains(err.Error(), "0/3 nodes are available") {
		t.Errorf("got %v, want the move and why it waits", err)
	}

	// A move that failed leaves the sandbox where it is: commands run there.
	b.setStatus(id, func(st *v1alpha1.SandboxStatus) { st.Move.Step = v1alpha1.MoveFailed })
	if _, err := b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{"true"}}); err != nil {
		t.Errorf("after a failed move: %v", err)
	}
}

// A command that runs in a pod when a move starts to hold that pod is cut:
// the node agent may save the files before the command ends, and what the
// command writes after the save is not in the next pod. Its client sees an
// error, not a success, and runs it again once the sandbox is on the new
// node.
func TestACommandInAPodThatAMoveHoldsIsCut(t *testing.T) {
	cut := make(chan struct{})
	b := newBed(t, func(ctx context.Context, _ string, _ []string, _ io.Reader, _, _ io.Writer) error {
		<-ctx.Done()
		close(cut)
		return ctx.Err()
	})
	id, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := b.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: id}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.UID = "uid-pod"
	if err := b.c.Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	s, err := b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(s.Stdout)
		read <- err
	}()
	// A change that does not hold the pod leaves the command alone.
	b.setStatus(id, func(st *v1alpha1.SandboxStatus) {
		st.Move = &v1alpha1.SandboxMove{Step: v1alpha1.MoveSaving, From: "node-1", Pod: id, PodUID: "uid-earlier"}
	})
	select {
	case <-cut:
		t.Fatal("cut by a move of another pod")
	case <-time.After(100 * time.Millisecond):
	}
	b.setStatus(id, func(st *v1alpha1.SandboxStatus) { st.Move.PodUID = "uid-pod" })
	select {
	case <-cut:
	case <-time.After(2 * time.Second):
		t.Fatal("the command in the pod that a move holds was not cut")
	}
	// The process is not killed: the pod is paused, and runs on if the
	// move fails. The client is told that the command may have run.
	if err := <-read; err == nil || !strings.Contains(err.Error(), "moves to another node") || !strings.Contains(err.Error(), "may have run") {
		t.Errorf("the client read %v, want an error that says the sandbox moves, and that the command may have run", err)
	}
}

// blocking is a command that runs until its stream is cut. cut is closed
// when the first stream is cut.
func blocking(cut chan struct{}) execFunc {
	var once sync.Once
	return func(ctx context.Context, _ string, _ []string, _ io.Reader, _, _ io.Writer) error {
		<-ctx.Done()
		once.Do(func() { close(cut) })
		return ctx.Err()
	}
}

// openStream starts a command in the sandbox id, and reads its output
// until the end; read gets the error of the read.
func openStream(t *testing.T, b *bed, id string) (*engine.ExecStream, chan error) {
	t.Helper()
	s, err := b.e.Exec(ctx, id, engine.ExecSpec{Argv: []string{"sh"}})
	if err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(s.Stdout)
		read <- err
	}()
	return s, read
}

// A command whose Sandbox cannot be read is cut: a move may hold its pod
// now, and what the command writes from the save on would be lost. Its
// client sees an error, not a success.
func TestACommandIsCutWhenItsSandboxCannotBeRead(t *testing.T) {
	cut := make(chan struct{})
	b := newBed(t, blocking(cut))
	id, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	var broken atomic.Bool
	cfg := b.e.cfg
	cfg.Client = interceptor.NewClient(b.c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*v1alpha1.Sandbox); ok && broken.Load() {
			return apierrors.NewServiceUnavailable("the API server is not ready")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	if b.e, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	s, read := openStream(t, b, id)
	defer s.Close()
	select {
	case <-cut:
		t.Fatal("cut while the Sandbox could be read")
	case <-time.After(50 * time.Millisecond):
	}
	broken.Store(true)
	select {
	case <-cut:
	case <-time.After(2 * time.Second):
		t.Fatal("a command whose Sandbox could not be read was not cut")
	}
	if err := <-read; err == nil || !strings.Contains(err.Error(), "may have run") {
		t.Errorf("the client read %v, want an error that says the command may have run", err)
	}
}

// The check of an open command reads its Sandbox from the cache that a
// watch keeps, and not from the API server: many open commands do not
// load the API server.
func TestOpenCommandsDoNotAskTheAPIServerAboutMoves(t *testing.T) {
	cut := make(chan struct{})
	b := newBed(t, blocking(cut))
	id, err := b.e.Create(ctx, spec("boxfork-sbx_abc"))
	if err != nil {
		t.Fatal(err)
	}
	var gets atomic.Int32
	cfg := b.e.cfg
	cfg.Sandboxes = b.c
	cfg.Client = interceptor.NewClient(b.c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*v1alpha1.Sandbox); ok {
			gets.Add(1)
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	if b.e, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	var streams []*engine.ExecStream
	for range 4 {
		s, _ := openStream(t, b, id)
		streams = append(streams, s)
	}
	before := gets.Load()
	time.Sleep(50 * cfg.Poll)
	if n := gets.Load() - before; n != 0 {
		t.Errorf("4 open commands read their Sandbox %d times from the API server in 50 polls, want none", n)
	}
	// The cache still cuts them when a move holds the pod.
	b.setStatus(id, func(st *v1alpha1.SandboxStatus) { st.Moves = 1 })
	select {
	case <-cut:
	case <-time.After(2 * time.Second):
		t.Fatal("not cut when the sandbox is in another pod")
	}
	for _, s := range streams {
		s.Close()
	}
}

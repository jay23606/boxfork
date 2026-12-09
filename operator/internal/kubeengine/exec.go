package kubeengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"boxfork/internal/engine"
	"boxfork/operator/api/v1alpha1"
)

// Execer runs a process in a container of a pod with its stdio attached, and
// returns when the process has ended or ctx has.
type Execer interface {
	Stream(ctx context.Context, namespace, pod, container string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error
}

// RemoteExec is the exec API of Kubernetes: over a WebSocket, and over SPDY
// where the API server or a proxy in front of it cannot upgrade to one, as
// kubectl does.
type RemoteExec struct {
	Config *rest.Config
	// REST is a client of the core API group, such as
	// kubernetes.Clientset.CoreV1().RESTClient().
	REST rest.Interface
}

func (r RemoteExec) Stream(ctx context.Context, namespace, pod, container string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	req := r.REST.Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: container, Command: argv, Stdin: true, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	ws, err := remotecommand.NewWebSocketExecutor(r.Config, "GET", req.URL().String())
	if err != nil {
		return err
	}
	spdy, err := remotecommand.NewSPDYExecutor(r.Config, "POST", req.URL())
	if err != nil {
		return err
	}
	exec, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return err
	}
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr})
}

// maxStderr is as much of a process's stderr as is kept for error messages.
const maxStderr = 16 << 10

// stderrBuf keeps the start of what a process writes to stderr.
type stderrBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *stderrBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := maxStderr - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *stderrBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// placed reads the Sandbox once it is on one node: while the operator moves
// it to another node, a command waits, as long as a start may take.
func (e *Engine) placed(ctx context.Context, id string) (*v1alpha1.Sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, e.cfg.StartTimeout)
	defer cancel()
	tick := time.NewTicker(e.cfg.Poll)
	defer tick.Stop()
	for {
		sb, err := e.get(ctx, id)
		if err != nil || !sb.Moving() {
			return sb, err
		}
		select {
		case <-ctx.Done():
			mv := sb.Status.Move
			return nil, fmt.Errorf("the sandbox moves from node %s to another node and is not there yet: %s", mv.From, mv.Message)
		case <-tick.C:
		}
	}
}

// leaves says why a command in the pod must end now: a move holds the pod,
// the sandbox is in another pod, or that cannot be seen. The node agent
// saves the files of a pod that a move holds, and keeps it paused from then
// on; what a command writes there after the save is not in the next pod. A
// command that is cut ends with an error. Its process is not killed: it is
// paused, and it runs on if the move fails. So the error says that the
// command may have run, in part or to its end, and its client runs it again
// only where that is safe. The pod stays paused until the API service has
// long seen the move: the agent resumes it only to kill it, after the next
// pod runs, or after the move failed.
func (e *Engine) leaves(ctx context.Context, sb *v1alpha1.Sandbox, pod *corev1.Pod) error {
	r := e.cfg.Sandboxes
	if r == nil {
		r = e.cfg.Client
	}
	var now v1alpha1.Sandbox
	if err := r.Get(ctx, client.ObjectKeyFromObject(sb), &now); err != nil {
		if apierrors.IsNotFound(err) {
			// Gone: the pod ends with its Sandbox.
			return nil
		}
		// A move may hold the pod now.
		return fmt.Errorf("could not see whether the sandbox moves to another node (%v): the command was cut in the pod %s. "+
			"It may have run, in part or to its end: run it again only if that is safe", err, pod.Name)
	}
	if now.UID != sb.UID {
		return nil
	}
	if now.Status.Move.Holds(pod.UID) || now.Pod() != pod.Name {
		return fmt.Errorf("the sandbox moves to another node: the command was cut in the pod %s that leaves node %s. "+
			"It may have run in part, and to its end if the move fails: run it again only if that is safe", pod.Name, pod.Spec.NodeName)
	}
	return nil
}

type closer func() error

func (c closer) Close() error { return c() }

// noSessions says why a sandbox on Kubernetes holds no session: neither an
// interactive terminal nor a connection to a port of the sandbox.
//
// The exec API of Kubernetes can give a process a terminal, but it has no
// call that changes the size of one and none that keeps the exit status
// after the stream ends. A session of either kind would also have to follow
// the sandbox when the operator moves it to another node. Issue #13 covers
// the work.
const noSessions = "a connection that lasts into a sandbox is not available on Kubernetes yet, so a sandbox there has no interactive terminal and no bridge to a port of it; run commands with exec instead"

// NoSessions says that this engine holds no session. The manager asks
// before it touches the sandbox, so a suspended sandbox is not woken only
// to be refused.
func (e *Engine) NoSessions() string { return noSessions }

// ExecTTY answers the same thing, for a caller that did not ask first.
func (e *Engine) ExecTTY(context.Context, string, engine.ExecSpec, uint16, uint16) (*engine.ExecStream, error) {
	return nil, fmt.Errorf("%w: %s", engine.ErrUnsupported, noSessions)
}

// ExecPipes is the same: a session without a terminal needs the exit status
// after its stream ends, and it must follow the sandbox from node to node,
// neither of which this engine does yet.
func (e *Engine) ExecPipes(context.Context, string, engine.ExecSpec) (*engine.ExecStream, error) {
	return nil, fmt.Errorf("%w: %s", engine.ErrUnsupported, noSessions)
}

// Exec starts a process in the sandbox's container. The exec API of
// Kubernetes has no user, environment or working directory of its own: the
// process runs as the container's user. The manager asks for root ("0")
// only to fix the name servers and to hand new volumes over, which in a pod
// of an image that runs as root, as most do, is the same.
func (e *Engine) Exec(ctx context.Context, id string, spec engine.ExecSpec) (*engine.ExecStream, error) {
	if len(spec.Env) > 0 || spec.WorkingDir != "" {
		return nil, unsupported("an exec with its own environment or working directory")
	}
	if spec.User != "" && spec.User != "0" && spec.User != "root" {
		return nil, unsupported("an exec as user " + spec.User)
	}
	sb, err := e.placed(ctx, id)
	if err != nil {
		return nil, err
	}
	if sb.Status.Phase != v1alpha1.PhaseRunning {
		return nil, fmt.Errorf("the sandbox's pod is not running (%s): %s", sb.Status.Phase, sb.Status.Message)
	}
	// The pod the operator made for it has the name of the Sandbox, with the
	// number of its moves, and the Sandbox controls it. The status names the
	// pod too, but others can write it.
	var p corev1.Pod
	if err := e.cfg.Client.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Pod()}, &p); err != nil {
		return nil, fmt.Errorf("the sandbox's pod: %w", err)
	}
	if !metav1.IsControlledBy(&p, sb) {
		return nil, fmt.Errorf("the pod %s is not the sandbox's: the Sandbox does not control it", p.Name)
	}
	pod := p.Name

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errs := &stderrBuf{}
	// The process outlives ctx, as the engine's contract has it, and ends
	// when the stream is closed.
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var cut atomic.Pointer[error]
	go func() {
		// A move that holds the pod cuts the stream: see leaves.
		tick := time.NewTicker(e.cfg.Poll)
		defer tick.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-tick.C:
			}
			if err := e.leaves(sctx, sb, &p); err != nil {
				if sctx.Err() != nil {
					// The stream ended meanwhile, and the read with it.
					return
				}
				cut.Store(&err)
				cancel()
				return
			}
		}
	}()
	go func() {
		err := e.cfg.Exec.Stream(sctx, e.cfg.Namespace, pod, v1alpha1.ContainerName, spec.Argv, inR, outW, errs)
		var exited utilexec.ExitError
		if errors.As(err, &exited) {
			// It ran and ended. Its output ends as it would on Docker; what
			// it meant is in what it wrote.
			err = nil
		}
		if c := cut.Load(); c != nil {
			err = *c
		}
		outW.CloseWithError(err)
		inR.CloseWithError(io.ErrClosedPipe)
		cancel()
	}()
	return &engine.ExecStream{
		Stdin:  inW,
		Stdout: outR,
		Stderr: errs.String,
		// Close ends stdin first: most processes then end by themselves, and
		// their stream with them. Cutting a stream that is still open makes
		// client-go log errors, so it is cut only if the process lingers.
		Closer: closer(func() error {
			inW.Close()
			time.AfterFunc(e.cfg.CloseGrace, cancel)
			return nil
		}),
	}, nil
}

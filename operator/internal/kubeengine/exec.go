package kubeengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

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

type closer func() error

func (c closer) Close() error { return c() }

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
	go func() {
		err := e.cfg.Exec.Stream(sctx, e.cfg.Namespace, pod, v1alpha1.ContainerName, spec.Argv, inR, outW, errs)
		var exited utilexec.ExitError
		if errors.As(err, &exited) {
			// It ran and ended. Its output ends as it would on Docker; what
			// it meant is in what it wrote.
			err = nil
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

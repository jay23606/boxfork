package sandbox

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"agentbox/internal/engine"
	"agentbox/internal/gpu"
)

func TestAGPUSandboxIsAskedWhatItSees(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 2, nil)
	asked := atomic.Int32{}
	answer := atomic.Value{}
	answer.Store("")
	e.eng.GPUsSeen = func(string) string {
		asked.Add(1)
		return answer.Load().(string)
	}

	// The devices it was given, in any order: verified.
	answer.Store("OK GPU-b, GPU-a")
	two := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 2}})
	if !two.GPUVerified || len(two.GPUs) != 2 {
		t.Fatalf("two GPUs, both seen: %+v", two)
	}
	if got, _ := e.m.Get(two.ID); !got.GPUVerified {
		t.Error("the sandbox does not say its GPUs were verified")
	}
	// It is remembered across a restart of the daemon.
	again, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := again.Get(two.ID); err != nil || !got.GPUVerified {
		t.Errorf("after a restart: %+v, %v", got, err)
	}
	if err := e.m.Kill(ctx, two.ID); err != nil {
		t.Fatal(err)
	}

	// A sandbox without GPUs is not asked.
	before := asked.Load()
	if plain := mustCreate(t, e.m, CreateRequest{}); plain.GPUVerified {
		t.Error("a sandbox without GPUs claims verified GPUs")
	}
	if asked.Load() != before {
		t.Error("a sandbox without GPUs was asked what GPUs it sees")
	}

	// Anything else than exactly its own devices: the sandbox is removed, the
	// reason is said, and the GPU is free for the next one.
	for _, tc := range []struct{ answer, say string }{
		{"OK", "was given GPU GPU-a but sees no GPU"},
		{"OK GPU-b", "was given GPU GPU-a but sees GPU-b"},
		{"OK GPU-a,GPU-b", "was given GPU GPU-a but sees GPU-a, GPU-b"},
		{"ERR Failed to initialize NVML: Driver/library version mismatch", "the GPU driver fails inside it (Failed to initialize NVML"},
		{"maybe", "an answer that is not understood"},
		{"", "could not be asked whether it sees it"},
		{strings.Repeat("x", 1<<20), "an answer that is not understood"},
	} {
		answer.Store(tc.answer)
		containers := len(e.eng.Containers())
		// Each case starts from two GPUs nothing is known against; which
		// one is picked after a failure has a test of its own.
		e.gpus.Trust("GPU-a", "GPU-b")
		_, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}})
		if err == nil || !strings.Contains(err.Error(), tc.say) {
			t.Errorf("answer %.20q: %v, want %q", tc.answer, err, tc.say)
		}
		if err != nil && len(err.Error()) > 1000 {
			t.Errorf("answer %.20q: the error repeats %d characters of what the sandbox said", tc.answer, len(err.Error()))
		}
		if got := len(e.eng.Containers()); got != containers {
			t.Errorf("answer %.20q: %d containers, was %d", tc.answer, got, containers)
		}
		for _, s := range e.gpus.Status(ctx) {
			if s.SandboxID != "" {
				t.Errorf("answer %.20q: %s is still held by %s", tc.answer, s.UUID, s.SandboxID)
			}
		}
	}
	answer.Store("OK GPU-a")
	e.gpus.Trust("GPU-a", "GPU-b")
	if ok := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}}); !ok.GPUVerified || ok.GPUs[0].UUID != "GPU-a" {
		t.Errorf("after the failures: %+v", ok)
	}
}

// neverEnding is output that never ends and never has a newline.
type neverEnding struct{ read atomic.Int64 }

func (e *neverEnding) Read(p []byte) (int, error) {
	if e.read.Load() > 64<<20 {
		return 0, io.EOF // far past any bound, so a test without one still ends
	}
	for i := range p {
		p[i] = 'x'
	}
	e.read.Add(int64(len(p)))
	return len(p), nil
}

// What answers runs inside the sandbox, where the code under test can
// replace it: the daemon reads a bounded amount on its word.
func TestTheAnswerAboutGPUsIsReadWithABound(t *testing.T) {
	e := setup(t, 1, nil)
	out := &neverEnding{}
	e.eng.ExecIn = func(_ string, spec engine.ExecSpec) *engine.ExecStream {
		if len(spec.Argv) != 2 || spec.Argv[1] != "gpus" {
			return nil
		}
		return &engine.ExecStream{Stdin: io.Discard, Stdout: out, Stderr: func() string { return "" }, Closer: io.NopCloser(nil)}
	}
	_, err := e.m.Create(context.Background(), CreateRequest{GPU: &gpu.Request{Count: 1}})
	if err == nil || !strings.Contains(err.Error(), "not understood") || len(err.Error()) > 1000 {
		t.Fatalf("an neverEnding answer: %.300v", err)
	}
	if n := out.read.Load(); n > 64<<10 {
		t.Errorf("%d bytes were read of an answer that never ends", n)
	}
	if len(e.eng.Containers()) != 0 || len(held(e)) != 0 {
		t.Errorf("left: %d containers, held %v", len(e.eng.Containers()), held(e))
	}
}

func TestASandboxThatCannotLookAtItsGPUs(t *testing.T) {
	ctx := context.Background()
	cannot := func(string) string { return "UNKNOWN nvidia-smi is not in this sandbox" }

	// By default it is handed over, and says it was not verified.
	e := setup(t, 1, nil)
	e.eng.GPUsSeen = cannot
	sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}})
	if sb.GPUVerified || len(sb.GPUs) != 1 {
		t.Errorf("default mode: %+v", sb)
	}

	// Where verification is required, it is not.
	e = setup(t, 1, func(c *Config) { c.GPUCheck = GPUCheckRequire })
	e.eng.GPUsSeen = cannot
	if _, err := e.m.Create(ctx, CreateRequest{GPU: &gpu.Request{Count: 1}}); err == nil || !strings.Contains(err.Error(), "nvidia-smi is not in this sandbox") {
		t.Errorf("require mode: %v", err)
	}
	if n := len(e.eng.Containers()); n != 0 {
		t.Errorf("require mode left %d containers", n)
	}
	e.eng.GPUsSeen = func(string) string { return "OK GPU-a" }
	if sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}}); !sb.GPUVerified {
		t.Errorf("require mode, verified: %+v", sb)
	}

	// With the check off nothing is asked, whatever the sandbox would say.
	e = setup(t, 1, func(c *Config) { c.GPUCheck = GPUCheckOff })
	asked := atomic.Int32{}
	e.eng.GPUsSeen = func(string) string { asked.Add(1); return "OK" }
	if sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}}); sb.GPUVerified || asked.Load() != 0 {
		t.Errorf("check off: %+v, asked %d times", sb, asked.Load())
	}

	// The stand-in engine's own answer: a container created with devices
	// named by UUID sees those, and under CDI it cannot tell.
	e = setup(t, 1, nil)
	if sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}}); !sb.GPUVerified {
		t.Errorf("NVIDIA runtime on the stand-in engine: %+v", sb)
	}
	e = setup(t, 1, func(c *Config) { c.GPUDriver = "cdi" })
	if sb := mustCreate(t, e.m, CreateRequest{GPU: &gpu.Request{Count: 1}}); sb.GPUVerified {
		t.Errorf("CDI on the stand-in engine: %+v", sb)
	}
}

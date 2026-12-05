package gpu

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMI writes a script that answers like nvidia-smi for the two queries
// the prober makes.
func fakeSMI(t *testing.T, devices, usage string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nvidia-smi")
	script := `#!/bin/sh
case "$1" in
  --query-gpu=index,uuid,name,memory.total) cat <<'EOF'
` + devices + `EOF
  ;;
  --query-gpu=uuid,memory.used,utilization.gpu) cat <<'EOF'
` + usage + `EOF
  ;;
  *) echo "unexpected arguments: $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNvidiaSMIParsesDevicesAndUsage(t *testing.T) {
	smi := NvidiaSMI{Path: fakeSMI(t,
		"1, GPU-bbbb, NVIDIA A100-SXM4-80GB, 81920\n0, GPU-aaaa, Tesla T4, 15360\n",
		"GPU-aaaa, 3, 0\nGPU-bbbb, 40211, 97\n")}
	ctx := context.Background()

	devs, err := smi.Devices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Device{
		{Index: 0, UUID: "GPU-aaaa", Name: "Tesla T4", MemoryMB: 15360},
		{Index: 1, UUID: "GPU-bbbb", Name: "NVIDIA A100-SXM4-80GB", MemoryMB: 81920},
	}
	if len(devs) != 2 || devs[0] != want[0] || devs[1] != want[1] {
		t.Fatalf("devices = %+v", devs)
	}

	usage, err := smi.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if usage["GPU-bbbb"] != (Usage{MemoryUsedMB: 40211, UtilizationPct: 97}) || usage["GPU-aaaa"].MemoryUsedMB != 3 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestNvidiaSMITreatsUnreportedValuesAsZero(t *testing.T) {
	smi := NvidiaSMI{Path: fakeSMI(t, "0, GPU-aaaa, Some GPU, [N/A]\n", "GPU-aaaa, [N/A], [Not Supported]\n")}
	devs, err := smi.Devices(context.Background())
	if err != nil || len(devs) != 1 || devs[0].MemoryMB != 0 {
		t.Fatalf("devices = %+v, %v", devs, err)
	}
	usage, err := smi.Usage(context.Background())
	if err != nil || usage["GPU-aaaa"] != (Usage{}) {
		t.Fatalf("usage = %+v, %v", usage, err)
	}
}

func TestNvidiaSMIMissingBinaryMeansNoGPUs(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	devs, err := NvidiaSMI{}.Devices(context.Background())
	if err != nil || len(devs) != 0 {
		t.Fatalf("devices = %+v, err = %v", devs, err)
	}
}

func TestNvidiaSMIFailureIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nvidia-smi")
	os.WriteFile(path, []byte("#!/bin/sh\necho 'NVIDIA-SMI has failed because it could not communicate with the driver' >&2\nexit 9\n"), 0o755)
	_, err := NvidiaSMI{Path: path}.Devices(context.Background())
	if err == nil || !strings.Contains(err.Error(), "could not communicate with the driver") {
		t.Fatalf("err = %v", err)
	}
	if _, err := (NvidiaSMI{Path: filepath.Join(t.TempDir(), "absent")}).Devices(context.Background()); err == nil {
		t.Fatal("an explicit path that does not exist must be an error, not a CPU-only host")
	}
}

type fakeProber struct {
	mu      sync.Mutex
	devices []Device
	usage   map[string]Usage
	// gone holds devices the driver has stopped listing.
	gone map[string]bool
	// down makes the driver not answer at all.
	down error
}

func (f *fakeProber) Devices(context.Context) ([]Device, error) { return f.devices, nil }

// Usage lists every device, idle ones too, as nvidia-smi does.
func (f *fakeProber) Usage(context.Context) (map[string]Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down != nil {
		return nil, f.down
	}
	out := map[string]Usage{}
	for _, d := range f.devices {
		if !f.gone[d.UUID] {
			out[d.UUID] = f.usage[d.UUID]
		}
	}
	return out, nil
}

func (f *fakeProber) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func threeGPUs() *fakeProber {
	return &fakeProber{
		devices: []Device{
			{Index: 0, UUID: "GPU-0", Name: "Tesla T4", MemoryMB: 15360},
			{Index: 1, UUID: "GPU-1", Name: "NVIDIA A100-SXM4-80GB", MemoryMB: 81920},
			{Index: 2, UUID: "GPU-2", Name: "NVIDIA A100-SXM4-80GB", MemoryMB: 81920},
		},
		usage: map[string]Usage{},
	}
}

func newAllocator(t *testing.T, p Prober, busyAboveMB int) *Allocator {
	t.Helper()
	a, err := NewAllocator(context.Background(), p, busyAboveMB)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func uuids(devs []Device) string {
	var s []string
	for _, d := range devs {
		s = append(s, d.UUID)
	}
	return strings.Join(s, ",")
}

func unavailable(t *testing.T, err error, contains string) {
	t.Helper()
	var u *ErrUnavailable
	if !errors.As(err, &u) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
	if !strings.Contains(u.Reason, contains) {
		t.Fatalf("reason %q does not mention %q", u.Reason, contains)
	}
}

func TestAllocateGivesEachSandboxItsOwnDevices(t *testing.T) {
	ctx := context.Background()
	a := newAllocator(t, threeGPUs(), 0)

	first, err := a.Allocate(ctx, "a", Request{Count: 2})
	if err != nil || uuids(first) != "GPU-0,GPU-1" {
		t.Fatalf("first = %s, %v", uuids(first), err)
	}
	second, err := a.Allocate(ctx, "b", Request{Count: 1})
	if err != nil || uuids(second) != "GPU-2" {
		t.Fatalf("second = %s, %v", uuids(second), err)
	}
	_, err = a.Allocate(ctx, "c", Request{Count: 1})
	unavailable(t, err, "3 held by other sandboxes")

	a.Release("a")
	third, err := a.Allocate(ctx, "c", Request{Count: 2})
	if err != nil || uuids(third) != "GPU-0,GPU-1" {
		t.Fatalf("after release = %s, %v", uuids(third), err)
	}
}

func TestAllocateIsAllOrNothing(t *testing.T) {
	ctx := context.Background()
	a := newAllocator(t, threeGPUs(), 0)
	a.Allocate(ctx, "a", Request{Count: 2})
	if _, err := a.Allocate(ctx, "b", Request{Count: 2}); err == nil {
		t.Fatal("allocated 2 with 1 free")
	}
	// The failed request must not have taken the one free device.
	got, err := a.Allocate(ctx, "c", Request{Count: 1})
	if err != nil || uuids(got) != "GPU-2" {
		t.Fatalf("got %s, %v", uuids(got), err)
	}
}

func TestAllocateFiltersByModelAndMemory(t *testing.T) {
	ctx := context.Background()
	a := newAllocator(t, threeGPUs(), 0)
	got, err := a.Allocate(ctx, "a", Request{Count: 1, Model: "a100"})
	if err != nil || uuids(got) != "GPU-1" {
		t.Fatalf("model filter = %s, %v", uuids(got), err)
	}
	got, err = a.Allocate(ctx, "b", Request{Count: 1, MinMemoryMB: 40000})
	if err != nil || uuids(got) != "GPU-2" {
		t.Fatalf("memory filter = %s, %v", uuids(got), err)
	}
	_, err = a.Allocate(ctx, "c", Request{Count: 3, Model: "A100"})
	unavailable(t, err, "this host has 2 GPUs matching the request")
	_, err = a.Allocate(ctx, "c", Request{Count: 1, Model: "H100"})
	unavailable(t, err, "this host has 0 GPUs matching the request")
}

func TestAllocateSkipsDevicesUsedOutsideAgentbox(t *testing.T) {
	ctx := context.Background()
	p := threeGPUs()
	p.usage["GPU-0"] = Usage{MemoryUsedMB: 9000}
	a := newAllocator(t, p, 256)

	got, err := a.Allocate(ctx, "a", Request{Count: 2})
	if err != nil || uuids(got) != "GPU-1,GPU-2" {
		t.Fatalf("got %s, %v", uuids(got), err)
	}
	_, err = a.Allocate(ctx, "b", Request{Count: 1})
	unavailable(t, err, "1 in use by programs outside agentbox")

	for _, s := range a.Status(ctx) {
		if wantBusy := s.UUID == "GPU-0"; s.Busy != wantBusy {
			t.Fatalf("%s busy=%v", s.UUID, s.Busy)
		}
	}

	// With the check off, the same device is handed out.
	off := newAllocator(t, p, 0)
	if got, err := off.Allocate(ctx, "a", Request{Count: 1}); err != nil || uuids(got) != "GPU-0" {
		t.Fatalf("check off: %s, %v", uuids(got), err)
	}
}

func TestAllocateSkipsDevicesThatStoppedAnswering(t *testing.T) {
	ctx := context.Background()
	p := threeGPUs()
	p.gone = map[string]bool{"GPU-0": true}
	// The check for programs outside agentbox is off: a missing device is
	// noticed regardless.
	a := newAllocator(t, p, 0)

	got, err := a.Allocate(ctx, "a", Request{Count: 2})
	if err != nil || uuids(got) != "GPU-1,GPU-2" {
		t.Fatalf("got %s, %v", uuids(got), err)
	}
	_, err = a.Allocate(ctx, "b", Request{Count: 1})
	unavailable(t, err, "2 held by other sandboxes, 1 no longer answering")
	for _, s := range a.Status(ctx) {
		if want := s.UUID == "GPU-0"; s.Missing != want {
			t.Fatalf("%s missing=%v", s.UUID, s.Missing)
		}
	}

	// It is handed out again once the driver lists it again.
	p.set(func() { p.gone = nil })
	if got, err := a.Allocate(ctx, "b", Request{Count: 1}); err != nil || uuids(got) != "GPU-0" {
		t.Fatalf("after it came back: %s, %v", uuids(got), err)
	}

	// A driver that cannot be asked at all hands out nothing, and no device
	// is called missing on the strength of no answer.
	a.Release("b")
	p.set(func() { p.down = errors.New("nvidia-smi: unable to determine the device handle") })
	if _, err := a.Allocate(ctx, "c", Request{Count: 1}); err == nil || !strings.Contains(err.Error(), "reading GPU usage") {
		t.Fatalf("with the driver down: %v", err)
	}
	for _, s := range a.Status(ctx) {
		if s.Missing {
			t.Fatalf("%s is called missing though the driver gave no answer", s.UUID)
		}
	}
}

func TestAllocateOnAHostWithoutGPUs(t *testing.T) {
	a := newAllocator(t, &fakeProber{}, 256)
	_, err := a.Allocate(context.Background(), "a", Request{Count: 1})
	unavailable(t, err, "no GPUs")
	if _, err := a.Allocate(context.Background(), "a", Request{}); err == nil {
		t.Fatal("count 0 accepted")
	}
}

func TestRestoreRebuildsOwnershipAndRejectsConflicts(t *testing.T) {
	ctx := context.Background()
	a := newAllocator(t, threeGPUs(), 0)
	if gone, err := a.Restore("a", []string{"GPU-1"}); err != nil || gone != nil {
		t.Fatal(gone, err)
	}
	// A device the driver no longer lists is named, and the rest recorded.
	if gone, err := a.Restore("c", []string{"GPU-gone", "GPU-2"}); err != nil || len(gone) != 1 || gone[0] != "GPU-gone" {
		t.Fatalf("a device that is not on the host: %v, %v", gone, err)
	}
	got, _ := a.Allocate(ctx, "b", Request{Count: 1})
	if uuids(got) != "GPU-0" {
		t.Fatalf("restored devices were handed out again: %s", uuids(got))
	}
	// A device someone else holds: nothing of the request is recorded.
	a.Release("b")
	if _, err := a.Restore("d", []string{"GPU-0", "GPU-1"}); err == nil {
		t.Fatal("restored a device another sandbox holds")
	}
	st := a.Status(ctx)
	if st[0].SandboxID != "" || st[1].SandboxID != "a" || st[2].SandboxID != "c" {
		t.Fatalf("status = %+v", st)
	}
}

func TestADoubtedDeviceIsHandedOutLast(t *testing.T) {
	ctx := context.Background()
	a := newAllocator(t, threeGPUs(), 0)
	a.Distrust("GPU-0")
	if st := a.Status(ctx); !st[0].Suspect || st[1].Suspect || st[2].Suspect {
		t.Fatalf("status = %+v", st)
	}
	got, err := a.Allocate(ctx, "a", Request{Count: 2})
	if err != nil || uuids(got) != "GPU-1,GPU-2" {
		t.Fatalf("two of three, one doubted: %s, %v", uuids(got), err)
	}
	// When no other will do, it is still handed out: it may work again,
	// and the sandbox given it is asked.
	got, err = a.Allocate(ctx, "b", Request{Count: 1})
	if err != nil || uuids(got) != "GPU-0" {
		t.Fatalf("the last one: %s, %v", uuids(got), err)
	}
	a.Release("a")
	a.Release("b")
	// A request for all of them gets all of them, in the order of the host.
	got, err = a.Allocate(ctx, "c", Request{Count: 3})
	if err != nil || len(got) != 3 {
		t.Fatalf("all three: %s, %v", uuids(got), err)
	}
	a.Release("c")
	a.Trust("GPU-0")
	got, _ = a.Allocate(ctx, "d", Request{Count: 1})
	if uuids(got) != "GPU-0" || a.Status(ctx)[0].Suspect {
		t.Fatalf("trusted again: %s, %+v", uuids(got), a.Status(ctx)[0])
	}
}

// A device the driver has lost can make nvidia-smi complain in place of its
// row and fail as a whole. The devices that still have rows stay usable, and
// the lost one is the one without.
func TestNvidiaSMIWithALostDevice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nvidia-smi")
	script := `#!/bin/sh
case "$1" in
  --query-gpu=index,uuid,name,memory.total) printf '0, GPU-aaaa, Tesla T4, 15360\nUnable to determine the device handle for GPU0000:02:00.0: Unknown Error\n2, GPU-cccc, Tesla T4, 15360\n'; exit 15 ;;
  --query-gpu=uuid,memory.used,utilization.gpu) printf 'GPU-aaaa, 3, 0\nUnable to determine the device handle for GPU0000:02:00.0: Unknown Error\nGPU-cccc, 9000, 50\n'; exit 15 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	smi := NvidiaSMI{Path: path}
	ctx := context.Background()
	devs, err := smi.Devices(ctx)
	if err != nil || uuids(devs) != "GPU-aaaa,GPU-cccc" {
		t.Fatalf("devices = %+v, %v", devs, err)
	}
	usage, err := smi.Usage(ctx)
	if err != nil || len(usage) != 2 || usage["GPU-cccc"].MemoryUsedMB != 9000 {
		t.Fatalf("usage = %+v, %v", usage, err)
	}

	// With no row at all there is nothing to go on, and the driver's own
	// words are passed on.
	script = `#!/bin/sh
echo "Unable to determine the device handle for GPU0000:02:00.0: Unknown Error"; exit 15
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := smi.Usage(ctx); err == nil || !strings.Contains(err.Error(), "Unable to determine the device handle") {
		t.Fatalf("no rows at all: %v", err)
	}
	// An allocator built on a prober that lists three devices and then
	// loses one keeps handing out the other two.
	p := threeGPUs()
	a := newAllocator(t, p, 0)
	p.mu.Lock()
	p.gone = map[string]bool{"GPU-1": true}
	p.mu.Unlock()
	got, err := a.Allocate(ctx, "a", Request{Count: 2})
	if err != nil || uuids(got) != "GPU-0,GPU-2" {
		t.Fatalf("with one device lost: %s, %v", uuids(got), err)
	}
}

func TestConcurrentAllocationsNeverShareADevice(t *testing.T) {
	ctx := context.Background()
	a := newAllocator(t, threeGPUs(), 0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[string]int{}
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			devs, err := a.Allocate(ctx, string(rune('a'+i)), Request{Count: 1})
			if err != nil {
				return
			}
			mu.Lock()
			seen[devs[0].UUID]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(seen) != 3 {
		t.Fatalf("expected all 3 devices handed out, got %v", seen)
	}
	for uuid, n := range seen {
		if n != 1 {
			t.Fatalf("%s handed out %d times", uuid, n)
		}
	}
}

// A driver in trouble can leave nvidia-smi hanging. The daemon's start, a
// create with a GPU and the list of GPUs must not wait for it for good.
func TestNvidiaSMIThatHangsIsGivenUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nvidia-smi")
	// It also leaves a process behind that holds its output open.
	os.WriteFile(path, []byte("#!/bin/sh\nsleep 30 &\nexec sleep 30\n"), 0o755)
	start := time.Now()
	_, err := NvidiaSMI{Path: path, Timeout: 300 * time.Millisecond}.Devices(context.Background())
	if err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("given up after %v with a limit of 300 ms", d)
	}
	if SMITimeout <= 0 || SMITimeout > time.Minute {
		t.Fatalf("SMITimeout is %v", SMITimeout)
	}
}

// Package gpu finds the host's GPUs and hands them out to sandboxes.
//
// A sandbox gets whole GPUs and never shares one. Time-slicing a GPU gives no
// memory or fault isolation between its users, so for untrusted code a
// dedicated device is the only safe unit.
package gpu

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Device is one physical GPU.
type Device struct {
	Index    int    `json:"index"`
	UUID     string `json:"uuid"`
	Name     string `json:"name"`
	MemoryMB int    `json:"memory_mb"`
}

// Usage is a device's live load.
type Usage struct {
	MemoryUsedMB   int `json:"memory_used_mb"`
	UtilizationPct int `json:"utilization_pct"`
}

// Prober reads the host's GPUs.
type Prober interface {
	// Devices lists the GPUs. A host without any returns an empty list.
	Devices(ctx context.Context) ([]Device, error)
	// Usage reports live load by device UUID.
	Usage(ctx context.Context) (map[string]Usage, error)
}

// NvidiaSMI probes through the nvidia-smi command.
type NvidiaSMI struct {
	// Path is the nvidia-smi binary; empty means look it up in PATH.
	Path string
	// Timeout bounds one call; zero means SMITimeout.
	Timeout time.Duration
}

// SMITimeout is how long one call of nvidia-smi may take. A driver in trouble
// can leave it hanging, and the daemon's start, a create with a GPU and the
// list of GPUs would wait for it.
const SMITimeout = 20 * time.Second

func (n NvidiaSMI) query(ctx context.Context, fields string) ([][]string, error) {
	path := n.Path
	if path == "" {
		path = "nvidia-smi"
	}
	limit := n.Timeout
	if limit <= 0 {
		limit = SMITimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--query-gpu="+fields, "--format=csv,noheader,nounits")
	// What it started may hold its output open after it is killed.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("nvidia-smi did not answer in %v; check the NVIDIA driver", limit)
	}
	rows := parseRows(string(out), strings.Count(fields, ",")+1)
	if err != nil && len(rows) == 0 {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if why := strings.TrimSpace(string(ee.Stderr) + " " + string(out)); why != "" {
				return nil, fmt.Errorf("nvidia-smi: %s", why)
			}
		}
		return nil, fmt.Errorf("nvidia-smi: %w", err)
	}
	return rows, nil
}

// parseRows reads the rows of nvidia-smi's CSV that have as many fields as
// were asked for. A device the driver has lost can turn its row into a line
// of complaint, and make nvidia-smi fail as a whole, while the rows of the
// devices that still work are there to read; those devices must stay usable,
// and the lost one shows as the one that has no row.
func parseRows(out string, fields int) [][]string {
	var rows [][]string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		r := csv.NewReader(strings.NewReader(line))
		r.TrimLeadingSpace = true
		r.LazyQuotes = true
		row, err := r.Read()
		if err != nil || len(row) != fields {
			continue
		}
		for i := range row {
			row[i] = strings.TrimSpace(row[i])
		}
		rows = append(rows, row)
	}
	return rows
}

// number reads an integer field. nvidia-smi prints "[N/A]" or
// "[Not Supported]" for a value a device does not report; that reads as zero.
func number(s string) int {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int(f)
}

// Devices returns no devices and no error when nvidia-smi is not installed:
// that is a CPU-only host, not a failure.
func (n NvidiaSMI) Devices(ctx context.Context) ([]Device, error) {
	rows, err := n.query(ctx, "index,uuid,name,memory.total")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	devs := make([]Device, 0, len(rows))
	for _, row := range rows {
		idx, err := strconv.Atoi(row[0])
		if err != nil || row[1] == "" {
			// Not a device's row after all.
			continue
		}
		devs = append(devs, Device{Index: idx, UUID: row[1], Name: row[2], MemoryMB: number(row[3])})
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].Index < devs[j].Index })
	return devs, nil
}

func (n NvidiaSMI) Usage(ctx context.Context) (map[string]Usage, error) {
	rows, err := n.query(ctx, "uuid,memory.used,utilization.gpu")
	if err != nil {
		return nil, err
	}
	usage := make(map[string]Usage, len(rows))
	for _, row := range rows {
		if row[0] == "" {
			continue
		}
		usage[row[0]] = Usage{MemoryUsedMB: number(row[1]), UtilizationPct: number(row[2])}
	}
	return usage, nil
}

// Request asks for whole GPUs.
type Request struct {
	Count int `json:"count"`
	// Model, when set, must appear in the device name, ignoring case: "A100".
	Model string `json:"model,omitempty"`
	// MinMemoryMB, when set, is the least memory each device must have.
	MinMemoryMB int `json:"min_memory_mb,omitempty"`
}

// ErrUnavailable means the request cannot be met right now. The message says
// why, and whether it could ever be met on this host.
type ErrUnavailable struct{ Reason string }

func (e *ErrUnavailable) Error() string { return e.Reason }

// Status is a device with its owner and load.
type Status struct {
	Device
	SandboxID string `json:"sandbox_id,omitempty"`
	// Busy is true when something outside agentbox is using the device.
	Busy bool `json:"busy,omitempty"`
	// Missing is true when the driver no longer lists the device. It is not
	// handed out while that lasts.
	Missing bool `json:"missing,omitempty"`
	// Suspect is true when the last sandbox given the device could not use
	// it. It is handed out only when no other device will do.
	Suspect bool `json:"suspect,omitempty"`
	Usage
}

// Allocator owns the host's GPUs.
type Allocator struct {
	prober Prober
	// BusyAboveMB marks a free device as in use by another program when that
	// much of its memory is already taken. Zero turns the check off.
	busyAboveMB int

	mu      sync.Mutex
	devices []Device
	owner   map[string]string // device UUID -> sandbox id
	suspect map[string]bool   // device UUID -> the last sandbox given it could not use it
}

// NewAllocator probes the host once. Devices do not change while it runs.
func NewAllocator(ctx context.Context, p Prober, busyAboveMB int) (*Allocator, error) {
	devs, err := p.Devices(ctx)
	if err != nil {
		return nil, err
	}
	return &Allocator{prober: p, busyAboveMB: busyAboveMB, devices: devs, owner: map[string]string{}, suspect: map[string]bool{}}, nil
}

// Count is the number of GPUs on the host.
func (a *Allocator) Count() int { return len(a.devices) }

func (a *Allocator) matches(d Device, req Request) bool {
	if req.Model != "" && !strings.Contains(strings.ToLower(d.Name), strings.ToLower(req.Model)) {
		return false
	}
	return d.MemoryMB >= req.MinMemoryMB
}

// Allocate reserves req.Count devices for a sandbox. It is all or nothing.
func (a *Allocator) Allocate(ctx context.Context, sandboxID string, req Request) ([]Device, error) {
	if req.Count <= 0 {
		return nil, errors.New("gpu count must be at least 1")
	}
	if len(a.devices) == 0 {
		return nil, &ErrUnavailable{"this host has no GPUs"}
	}

	// Read the devices' live state before taking the lock: it shells out.
	// It is read on every request, because it is also how a device that has
	// stopped answering is noticed: the driver no longer lists it.
	usage, err := a.prober.Usage(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading GPU usage: %w", err)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	var eligible, taken, busy, missing int
	// A device the last sandbox could not use comes after every other: given
	// straight back out, it would fail each request in turn while a working
	// device sat free beside it.
	var picked, doubted []Device
	for _, d := range a.devices {
		if !a.matches(d, req) {
			continue
		}
		eligible++
		if _, owned := a.owner[d.UUID]; owned {
			taken++
			continue
		}
		u, answers := usage[d.UUID]
		if !answers {
			// It was there when the daemon started and is not now: it fell
			// off the bus or its driver gave up on it. A sandbox given it
			// would have no GPU.
			missing++
			continue
		}
		if a.busyAboveMB > 0 && u.MemoryUsedMB >= a.busyAboveMB {
			busy++
			continue
		}
		if a.suspect[d.UUID] {
			doubted = append(doubted, d)
		} else {
			picked = append(picked, d)
		}
	}
	picked = append(picked, doubted...)
	if len(picked) > req.Count {
		picked = picked[:req.Count]
	}
	if eligible < req.Count {
		what := "GPUs"
		if req.Model != "" || req.MinMemoryMB > 0 {
			what = "GPUs matching the request"
		}
		return nil, &ErrUnavailable{fmt.Sprintf("requested %d GPU(s) but this host has %d %s", req.Count, eligible, what)}
	}
	if len(picked) < req.Count {
		reason := fmt.Sprintf("requested %d GPU(s) but only %d free: %d held by other sandboxes", req.Count, len(picked), taken)
		if busy > 0 {
			reason += fmt.Sprintf(", %d in use by programs outside agentbox", busy)
		}
		if missing > 0 {
			reason += fmt.Sprintf(", %d no longer answering (see the host's nvidia-smi)", missing)
		}
		return nil, &ErrUnavailable{reason}
	}
	for _, d := range picked {
		a.owner[d.UUID] = sandboxID
	}
	return picked, nil
}

// Release frees every device a sandbox holds.
func (a *Allocator) Release(sandboxID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for uuid, owner := range a.owner {
		if owner == sandboxID {
			delete(a.owner, uuid)
		}
	}
}

// Distrust records that a sandbox given these devices could not use them.
func (a *Allocator) Distrust(uuids ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, uuid := range uuids {
		a.suspect[uuid] = true
	}
}

// Trust records that a sandbox given these devices saw them from inside.
func (a *Allocator) Trust(uuids ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, uuid := range uuids {
		delete(a.suspect, uuid)
	}
}

// Restore re-records an allocation after a daemon restart. It fails, and
// records nothing, if a device is already owned by someone else: the saved
// state no longer matches the host. Devices the driver no longer lists are
// returned as gone; they cannot be handed out, whoever is recorded for them.
func (a *Allocator) Restore(sandboxID string, uuids []string) (gone []string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	known := make(map[string]bool, len(a.devices))
	for _, d := range a.devices {
		known[d.UUID] = true
	}
	for _, uuid := range uuids {
		if owner, owned := a.owner[uuid]; owned && owner != sandboxID {
			return nil, fmt.Errorf("GPU %s is already held by sandbox %s", uuid, owner)
		}
	}
	for _, uuid := range uuids {
		if !known[uuid] {
			gone = append(gone, uuid)
		}
		a.owner[uuid] = sandboxID
	}
	return gone, nil
}

// Status lists every device with its owner and, when it can be read, its load.
func (a *Allocator) Status(ctx context.Context) []Status {
	usage, err := a.prober.Usage(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Status, 0, len(a.devices))
	for _, d := range a.devices {
		u, answers := usage[d.UUID]
		s := Status{Device: d, SandboxID: a.owner[d.UUID], Usage: u}
		s.Busy = s.SandboxID == "" && a.busyAboveMB > 0 && s.MemoryUsedMB >= a.busyAboveMB
		// Only when the driver did answer and left this device out. If it
		// could not be asked at all, nothing is known either way.
		s.Missing = err == nil && !answers
		s.Suspect = a.suspect[d.UUID]
		out = append(out, s)
	}
	return out
}

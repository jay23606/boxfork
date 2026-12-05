package guest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The first word of the one line "guest gpus" answers with.
const (
	// GPUsOK is followed by the UUIDs the sandbox sees, separated by commas;
	// none at all means it could look and sees no GPU.
	GPUsOK = "OK"
	// GPUsUnknown means there is no way to look from inside this sandbox.
	GPUsUnknown = "UNKNOWN"
	// GPUsErr means looking failed: the GPU is there on paper and cannot be
	// used.
	GPUsErr = "ERR"
	// GPUsCount is followed by how many GPUs the sandbox has device files
	// for. It is the answer when their UUIDs cannot be read: the image and
	// the GPU setup leave nvidia-smi out.
	GPUsCount = "COUNT"
)

// gpuQuery is how long the GPU driver gets to answer.
const gpuQuery = 20 * time.Second

// runGPUs answers with the GPUs this sandbox can really see, in one line.
// The daemon compares it with the GPUs it gave the sandbox before it tells
// anyone the sandbox exists.
func runGPUs(out io.Writer) int {
	fmt.Fprintln(out, visibleGPUs())
	return 0
}

func visibleGPUs() string {
	path, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return deviceFiles("/dev")
	}
	ctx, cancel := context.WithTimeout(context.Background(), gpuQuery)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, path, "--query-gpu=uuid", "--format=csv,noheader")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// nvidia-smi says why on either stream, depending on the failure.
		why := oneLine(stderr.String() + " " + stdout.String())
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			why = fmt.Sprintf("nvidia-smi did not answer within %s", gpuQuery)
		} else if why == "" {
			why = err.Error()
		}
		return GPUsErr + " " + why
	}
	var uuids []string
	for _, line := range strings.Split(stdout.String(), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			uuids = append(uuids, line)
		}
	}
	if len(uuids) == 0 {
		return GPUsOK
	}
	return GPUsOK + " " + strings.Join(uuids, ",")
}

var gpuFile = regexp.MustCompile(`^nvidia[0-9]+$`)

// deviceFiles answers from the device files alone. Every program that uses
// an NVIDIA GPU opens nvidiactl, so a sandbox without it has no GPU, whatever
// it was promised; with it, each GPU the sandbox was given has a file of its
// own.
func deviceFiles(dev string) string {
	if _, err := os.Stat(filepath.Join(dev, "nvidiactl")); err != nil {
		return GPUsOK
	}
	entries, err := os.ReadDir(dev)
	if err != nil {
		return GPUsUnknown + " " + oneLine(err.Error())
	}
	n := 0
	for _, e := range entries {
		if gpuFile.MatchString(e.Name()) {
			n++
		}
	}
	return GPUsCount + " " + strconv.Itoa(n)
}

// oneLine folds text into one line of bounded length.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

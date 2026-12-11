package main

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"boxfork/internal/api"
	"boxfork/internal/engine/process"
	"boxfork/internal/sandbox"
)

// processMaxFiles is the most open files one process of a sandbox may
// have. It is not a setting: it is high enough for the work a sandbox does
// and low enough that one sandbox cannot take the machine's whole table.
const processMaxFiles = 8192

// processNoLimits is why the process isolation mode limits neither the CPUs
// nor the memory of a sandbox, as a client that asks for either is told.
const processNoLimits = "in the process isolation mode a sandbox is a set of processes of the container the daemon runs in, and that container's control groups are read-only, so nothing holds a sandbox to a number of CPUs or to an amount of memory"

// processFlags refuses the settings that the process isolation mode cannot
// meet. Each one is refused where the daemon starts, and not later where a
// sandbox would quietly go without it.
func processFlags(set map[string]bool, blockMetadata, gpuCheck, gpuDriver string, pidsLimit int64) error {
	if set["docker-host"] {
		return fmt.Errorf("--docker-host cannot be used with --isolation %s: that mode makes no containers, so it talks to no container engine", sandbox.IsolationProcess)
	}
	if set["default-image"] {
		return fmt.Errorf("--default-image cannot be used with --isolation %s: a sandbox of that mode has no image of its own. It runs the programs of this container, and every sandbox reports the image %s, so that no sandbox claims an image it is not", sandbox.IsolationProcess, sandbox.ProcessImage)
	}
	if set["dns"] {
		return fmt.Errorf("--dns cannot be used with --isolation %s: the sandboxes of that mode use the name servers of this container, which is one file for all of them and not a sandbox's to write. Set the name servers of the container itself", sandbox.IsolationProcess)
	}
	if blockMetadata == metaRequire {
		return fmt.Errorf("--block-metadata require cannot be met with --isolation %s: the sandboxes of that mode are on this container's own network, so a rule that kept them from the cloud metadata service would keep this daemon from it as well. Keep the container itself away from that service, and start the daemon with --block-metadata off", sandbox.IsolationProcess)
	}
	if gpuCheck == sandbox.GPUCheckRequire {
		return fmt.Errorf("--gpu-check require cannot be met with --isolation %s: where nvidia-smi is not in this container, a sandbox of that mode has no way to look at its GPUs, as it may not list /dev, and require removes such a sandbox. The daemon finds the device file of each GPU it gives a sandbox instead, and refuses the GPU where that file is not there", sandbox.IsolationProcess)
	}
	if gpuDriver == "cdi" {
		return fmt.Errorf("--gpu-driver cdi cannot be used with --isolation %s: that mode makes no containers, so no device is put in one. A sandbox of that mode gets the device files of its GPUs through rules of Landlock, and its GPUs are named by their UUIDs", sandbox.IsolationProcess)
	}
	if pidsLimit <= 0 {
		return errors.New("--pids-limit must be more than zero: a sandbox with no processes could run nothing")
	}
	return nil
}

// nameFlag collects the repeated names of --pass-env. HOME, TMPDIR and the
// port variables are the daemon's to set for each sandbox and are refused.
type nameFlag []string

func (n *nameFlag) String() string { return strings.Join(*n, ",") }
func (n *nameFlag) Set(v string) error {
	if !envName.MatchString(v) {
		return fmt.Errorf("%q is not the name of an environment variable: give a name such as PYTHONPATH, without a value", v)
	}
	switch v {
	case "HOME", "TMPDIR", process.EnvPort, process.EnvPortMin, process.EnvPortMax:
		return fmt.Errorf("%s is set by the daemon for each sandbox: it names the sandbox's own folder or ports", v)
	}
	*n = append(*n, v)
	return nil
}

// envName is what a name of an environment variable may be.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// landlockInfo is what the daemon reports about what this kernel enforces.
// It is nothing at all in every mode but the process one, where a
// container keeps a sandbox apart instead of the kernel's own Landlock.
func landlockInfo(f *process.Facts) *api.KernelInfo {
	if f == nil {
		return nil
	}
	return &api.KernelInfo{Release: f.Kernel, LandlockABI: f.LandlockABI, Ports: f.Ports, PortsWhy: f.PortsWhy, PortsFrom: f.PortsFrom, PortsTo: f.PortsTo}
}

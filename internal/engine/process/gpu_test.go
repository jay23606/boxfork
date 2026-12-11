package process

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"boxfork/internal/guest"
)

// The GPUs of the stand-in host: three of them in the driver's list, as a
// host of several GPUs lists each one to every container. The container
// has the device files of the first two only, as a container given two
// GPUs of a host has. The minors are not the order of nvidia-smi.
const (
	gpuA = "GPU-aaaaaaaa-0000-0000-0000-000000000007"
	gpuB = "GPU-bbbbbbbb-0000-0000-0000-000000000003"
	gpuC = "GPU-cccccccc-0000-0000-0000-000000000001"
)

// standInGPUs makes a stand-in of /dev and /proc/driver/nvidia, and of the
// engine's folder, in a folder of the test, and has the engine read the
// files of GPUs there for the length of the test. It returns the stand-in
// /dev and a box whose folder is in the stand-in engine's folder.
func standInGPUs(t *testing.T) (string, *Box) {
	t.Helper()
	// The real path: a link on the way would be left out of the read
	// rules, and the test would show nothing about what they leave out.
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dev := filepath.Join(top, "dev")
	proc := filepath.Join(top, "proc", "driver", "nvidia")
	for bus, info := range map[string]string{
		"0000:07:00.0": "Model: \t\t NVIDIA RTX A4000\nGPU UUID: \t " + gpuA + "\nBus Location: \t 0000:07:00.0\nDevice Minor: \t 7\nGPU Excluded:\t No\n",
		"0000:03:00.0": "Model: \t\t NVIDIA RTX A4000\nGPU UUID: \t " + gpuB + "\nDevice Minor: \t 3\n",
		"0000:01:00.0": "Model: \t\t NVIDIA RTX A4000\nGPU UUID: \t " + gpuC + "\nDevice Minor: \t 1\n",
	} {
		write(t, filepath.Join(proc, "gpus", bus, "information"), info)
	}
	for _, name := range []string{"null", "zero", "nvidiactl", "nvidia-uvm", "nvidia-uvm-tools", "nvidia-modeset", "nvidia7", "nvidia3"} {
		write(t, filepath.Join(dev, name), "")
	}
	for _, dir := range []string{"nvidia-caps", "pts", "shm"} {
		if err := os.MkdirAll(filepath.Join(dev, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b := box()
	b.Dir = filepath.Join(top, "data", "process", fsDir, b.ID)
	if err := os.MkdirAll(b.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	was := machineGPUFiles
	machineGPUFiles = gpuFiles{dev: dev, proc: proc}
	t.Cleanup(func() { machineGPUFiles = was })
	return dev, b
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o666); err != nil {
		t.Fatal(err)
	}
}

// reaches reports the rule of a spec that gives a path, if any: a rule
// for a directory holds every path under it, as Landlock's rules do.
func reaches(spec guest.ConfineSpec, path string) (kind, rule string) {
	for _, r := range []struct {
		kind  string
		paths []string
	}{{"read", spec.Read}, {"write", spec.Write}, {"device", spec.Devices}} {
		for _, p := range r.paths {
			if p == path || strings.HasPrefix(path, strings.TrimSuffix(p, "/")+"/") {
				return r.kind, p
			}
		}
	}
	return "", ""
}

// TestASandboxOpensTheGPUsItWasGivenAndNoOther is the rules of a sandbox
// on a machine of GPUs: one given a GPU may read, write and send an ioctl
// to that GPU's device file and to the control files of the driver; one
// given no GPU has no rule for any NVIDIA device file, not even to read
// it; and neither has a rule for the file of a GPU it was not given.
func TestASandboxOpensTheGPUsItWasGivenAndNoOther(t *testing.T) {
	dev, b := standInGPUs(t)
	nvidia := []string{"nvidiactl", "nvidia-uvm", "nvidia-uvm-tools", "nvidia-modeset", "nvidia7", "nvidia3", "nvidia-caps"}
	control := []string{"nvidiactl", "nvidia-uvm", "nvidia-uvm-tools", "nvidia-modeset"}

	for _, c := range []struct {
		what  string
		gpus  []string
		opens []string
	}{
		{"a sandbox given no GPU", nil, nil},
		{"a sandbox given the GPU of /dev/nvidia7", []string{gpuA}, append(slices.Clone(control), "nvidia7")},
		{"a sandbox given the GPU of /dev/nvidia3", []string{gpuB}, append(slices.Clone(control), "nvidia3")},
		{"a sandbox given both", []string{gpuB, gpuA}, append(slices.Clone(control), "nvidia3", "nvidia7")},
	} {
		b.GPUs = c.gpus
		for name, spec := range map[string]guest.ConfineSpec{
			"a command": b.confine(nil, false), "the first command": b.confine(nil, true), "a port bridge": b.confineBridge(nil),
		} {
			for _, file := range nvidia {
				kind, rule := reaches(spec, filepath.Join(dev, file))
				want := ""
				if slices.Contains(c.opens, file) {
					want = "device"
				}
				if kind != want {
					t.Errorf("%s: %s has a %q rule for %s (%s), want %q", c.what, name, kind, file, rule, want)
				}
			}
			// The rest of the device files is as it is for every sandbox.
			if kind, _ := reaches(spec, filepath.Join(dev, "null")); kind != "read" {
				t.Errorf("%s: %s reads no %s/null", c.what, name, dev)
			}
		}
	}
}

// TestAGPUWhoseDeviceFileCannotBeFoundIsRefused is a GPU that the daemon
// cannot name by its file: one that the driver lists while its file is not
// in the container, and one that the driver does not list at all. It is
// refused with the reason, and a sandbox given it gets no NVIDIA file:
// never every GPU instead.
func TestAGPUWhoseDeviceFileCannotBeFoundIsRefused(t *testing.T) {
	dev, b := standInGPUs(t)
	for _, c := range []struct {
		gpus []string
		says string
	}{
		{[]string{gpuC}, filepath.Join(dev, "nvidia1")},
		{[]string{gpuA, "GPU-dddddddd-0000-0000-0000-000000000000"}, "lists no GPU"},
	} {
		files, err := machineGPUFiles.of(c.gpus)
		if err == nil {
			t.Errorf("GPUs %v were given the files %v", c.gpus, files)
			continue
		}
		if !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), c.gpus[len(c.gpus)-1]) {
			t.Errorf("GPUs %v were refused with %q, which does not name the GPU and %q", c.gpus, err, c.says)
		}
		b.GPUs = c.gpus
		spec := b.confine(nil, false)
		for _, file := range []string{"nvidiactl", "nvidia7", "nvidia3", "nvidia1"} {
			if kind, rule := reaches(spec, filepath.Join(dev, file)); kind != "" {
				t.Errorf("a sandbox given GPUs %v has a %s rule for %s (%s)", c.gpus, kind, file, rule)
			}
		}
	}
}

// TestASandboxIsToldWhichGPUsAreItsOwn is the environment a sandbox gets:
// the GPUs it was given, by UUID, and none where it was given none, never
// the list of the container the daemon runs in, which holds every GPU of
// that container.
func TestASandboxIsToldWhichGPUsAreItsOwn(t *testing.T) {
	daemon := Inherited([]string{"NVIDIA_VISIBLE_DEVICES=" + gpuA + "," + gpuB, "CUDA_VISIBLE_DEVICES=0,1", "CUDA_VERSION=12.4.0"}, nil)
	for _, c := range []struct {
		gpus         []string
		cuda, nvidia string
	}{
		{nil, "", "void"},
		{[]string{gpuB}, gpuB, gpuB},
		{[]string{gpuA, gpuB}, gpuA + "," + gpuB, gpuA + "," + gpuB},
	} {
		b := box()
		b.GPUs = c.gpus
		// A creator does not choose them either.
		b.Env = withInherited(daemon, map[string]string{"CUDA_VISIBLE_DEVICES": "0,1"})
		env := b.confine(nil, false).Env
		if got := envOf(t, env, "CUDA_VISIBLE_DEVICES"); got != c.cuda {
			t.Errorf("a sandbox given GPUs %v has CUDA_VISIBLE_DEVICES=%q, want %q", c.gpus, got, c.cuda)
		}
		if got := envOf(t, env, "NVIDIA_VISIBLE_DEVICES"); got != c.nvidia {
			t.Errorf("a sandbox given GPUs %v has NVIDIA_VISIBLE_DEVICES=%q, want %q", c.gpus, got, c.nvidia)
		}
		if got := envOf(t, env, "CUDA_VERSION"); got != "12.4.0" {
			t.Errorf("the sandbox lost the other variables of the GPU stack: CUDA_VERSION=%q", got)
		}
	}
}

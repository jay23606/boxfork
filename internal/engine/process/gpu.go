package process

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The NVIDIA GPUs of a sandbox of this mode.
//
// A program uses an NVIDIA GPU through device files: the control files of
// the driver, which every such program opens, and one file for each GPU,
// /dev/nvidia<minor>. In a container that a cloud rents, every one of them
// is open to every user, so the user of a sandbox keeps nothing from them.
// Landlock does. The read rules of every sandbox leave out each NVIDIA
// device file of the machine, and a sandbox that was given GPUs gets rules
// to read, write and send an ioctl to the control files and to the file of
// each GPU it was given, and to no other GPU's file. A read rule alone
// would not do: the driver takes its calls on a file that was opened only
// to read, and a kernel of a Landlock ABI below 5 does not govern those
// calls.
//
// A GPU is named by its UUID, as nvidia-smi names it, the allocator holds
// it, and the daemon gives it to a container of the other modes. Its index
// in nvidia-smi is not the number of its file: in a container that was
// given the eighth GPU of a host, nvidia-smi calls it 0 and its file is
// /dev/nvidia7. The driver says which file is which GPU's in its own list.

// gpuFiles is where a machine keeps the files of its NVIDIA GPUs.
type gpuFiles struct {
	// dev holds the device files.
	dev string
	// proc is the driver's own folder in /proc. Its folder gpus has a
	// folder for each GPU of the host, and the file information there
	// names the GPU's UUID and the minor number of its device file.
	proc string
}

// machineGPUFiles is where this machine keeps them. A test puts a stand-in
// tree in its place.
var machineGPUFiles = gpuFiles{dev: "/dev", proc: "/proc/driver/nvidia"}

// controlFiles are the device files of the driver that a program of a GPU
// opens, whichever GPU it uses. Every sandbox with a GPU shares them.
var controlFiles = []string{"nvidiactl", "nvidia-uvm", "nvidia-uvm-tools", "nvidia-modeset"}

// all is every NVIDIA device file in dev: each entry whose name starts
// with "nvidia". A machine without dev has none.
func (g gpuFiles) all() ([]string, error) {
	entries, err := os.ReadDir(g.dev)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing the device files of this machine in %s: %w", g.dev, err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "nvidia") {
			out = append(out, filepath.Join(g.dev, e.Name()))
		}
	}
	return out, nil
}

// of is the device files that a sandbox given the GPUs with these UUIDs
// may open: the control files that are there, and the file of each GPU.
// A GPU that the driver does not list, or whose file is not there, is
// refused: a sandbox gets the GPUs it was given or no GPU at all, and
// never every GPU of the machine instead.
func (g gpuFiles) of(uuids []string) ([]string, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	minors, err := g.minors()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range controlFiles {
		if p := filepath.Join(g.dev, name); exists(p) {
			out = append(out, p)
		}
	}
	for _, uuid := range uuids {
		minor, ok := minors[uuid]
		if !ok {
			return nil, fmt.Errorf("GPU %s cannot be given to a sandbox: the driver lists no GPU with that UUID in %s, so its device file is not known. In the process isolation mode a sandbox uses a GPU through its device file, and the daemon does not open every GPU instead", uuid, filepath.Join(g.proc, "gpus"))
		}
		p := filepath.Join(g.dev, "nvidia"+minor)
		if !exists(p) {
			return nil, fmt.Errorf("GPU %s cannot be given to a sandbox: its device file, %s, is not in this container. In the process isolation mode a sandbox uses a GPU through its device file, and the daemon does not open every GPU instead", uuid, p)
		}
		out = append(out, p)
	}
	return out, nil
}

// minors reads the driver's list of the GPUs of the host: the minor number
// of the device file of each, by UUID. A host without the driver lists
// none.
func (g gpuFiles) minors() (map[string]string, error) {
	dirs, err := os.ReadDir(filepath.Join(g.proc, "gpus"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading the GPUs of this host from %s: %w", filepath.Join(g.proc, "gpus"), err)
	}
	out := map[string]string{}
	for _, d := range dirs {
		info, err := os.ReadFile(filepath.Join(g.proc, "gpus", d.Name(), "information"))
		if err != nil {
			continue
		}
		var uuid, minor string
		for line := range strings.SplitSeq(string(info), "\n") {
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			switch strings.TrimSpace(k) {
			case "GPU UUID":
				uuid = strings.TrimSpace(v)
			case "Device Minor":
				minor = strings.TrimSpace(v)
			}
		}
		if uuid != "" && minor != "" && strings.Trim(minor, "0123456789") == "" {
			out[uuid] = minor
		}
	}
	return out, nil
}

// exists reports whether a path names a file.
func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

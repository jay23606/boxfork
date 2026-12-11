package main

import (
	"strings"
	"testing"

	"boxfork/internal/engine/process"
	"boxfork/internal/sandbox"
)

// TestTheProcessIsolationModeRefusesWhatItCannotMeet holds each setting the
// mode cannot meet to a refusal at the start of the daemon, with the reason,
// and lets the settings it can meet through.
func TestTheProcessIsolationModeRefusesWhatItCannotMeet(t *testing.T) {
	for _, c := range []struct {
		what              string
		set               map[string]bool
		meta, gpu, driver string
		pids              int64
		says              string
	}{
		{"another container engine", map[string]bool{"docker-host": true}, metaOff, sandbox.GPUCheckOff, "nvidia", 64, "--docker-host"},
		{"name servers of its own", map[string]bool{"dns": true}, metaOff, sandbox.GPUCheckOff, "nvidia", 64, "--dns"},
		{"an image to start from", map[string]bool{"default-image": true}, metaOff, sandbox.GPUCheckOff, "nvidia", 64, "--default-image"},
		{"the metadata service kept away", nil, metaRequire, sandbox.GPUCheckOff, "nvidia", 64, "--block-metadata require"},
		{"the GPUs checked", nil, metaOff, sandbox.GPUCheckRequire, "nvidia", 64, "--gpu-check require"},
		// A device of CDI is put in a container, and this mode makes none;
		// its GPUs are named by UUID and given by their device files.
		{"the GPUs given by CDI", map[string]bool{"gpu-driver": true}, metaOff, sandbox.GPUCheckOff, "cdi", 64, "--gpu-driver cdi"},
		{"no processes at all", nil, metaOff, sandbox.GPUCheckOff, "nvidia", 0, "--pids-limit"},
	} {
		err := processFlags(c.set, c.meta, c.gpu, c.driver, c.pids)
		if err == nil {
			t.Errorf("%s was accepted with --isolation process", c.what)
			continue
		}
		if !strings.Contains(err.Error(), c.says) {
			t.Errorf("the refusal of %s does not name %s: %v", c.what, c.says, err)
		}
	}
	for _, meta := range []string{metaOff, metaAuto} {
		for _, gpu := range []string{sandbox.GPUCheckOff, sandbox.GPUCheckAuto} {
			if err := processFlags(map[string]bool{"isolation": true, "listen": true}, meta, gpu, "nvidia", 4096); err != nil {
				t.Errorf("--block-metadata %s and --gpu-check %s were refused: %v", meta, gpu, err)
			}
		}
	}
}

// TestTheKernelIsReportedOnlyInTheProcessIsolationMode is what /v1/info
// says about the kernel: nothing in a mode where a container keeps a
// sandbox apart, and what was measured in the process isolation mode.
func TestTheKernelIsReportedOnlyInTheProcessIsolationMode(t *testing.T) {
	if got := landlockInfo(nil); got != nil {
		t.Errorf("a daemon of another mode reports %+v about Landlock", got)
	}
	f := process.Facts{Kernel: "7.1.8", LandlockABI: 9, Ports: false, PortsWhy: "a reason", PortsFrom: 10000, PortsTo: 32767}
	got := landlockInfo(&f)
	if got == nil || got.Release != "7.1.8" || got.LandlockABI != 9 || got.Ports || got.PortsWhy != "a reason" || got.PortsFrom != 10000 || got.PortsTo != 32767 {
		t.Errorf("the measurement %+v is reported as %+v", f, got)
	}
}

// TestPassEnvTakesANameAndNotWhatTheDaemonSets is the flag that names more
// of the daemon's environment for every sandbox to inherit.
func TestPassEnvTakesANameAndNotWhatTheDaemonSets(t *testing.T) {
	var n nameFlag
	for _, ok := range []string{"PYTHONPATH", "HF_HOME", "_X1"} {
		if err := n.Set(ok); err != nil {
			t.Errorf("%s was refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "A=B", "1ABC", "has space", "HOME", "TMPDIR", "BOXFORK_PORT", "BOXFORK_PORT_MIN", "BOXFORK_PORT_MAX"} {
		if err := n.Set(bad); err == nil {
			t.Errorf("%q was taken as a name to pass", bad)
		}
	}
	if strings.Join(n, ",") != "PYTHONPATH,HF_HOME,_X1" {
		t.Errorf("the names kept are %v", n)
	}
}

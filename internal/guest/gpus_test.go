package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// smi puts a stand-in for nvidia-smi first in PATH.
func smi(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func gpusLine(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	if code := Main([]string{"gpus"}, nil, &out, &out); code != 0 {
		t.Fatalf("gpus exited with %d: %q", code, out.String())
	}
	if strings.Count(out.String(), "\n") != 1 || !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("gpus must answer with exactly one line, got %q", out.String())
	}
	return strings.TrimSuffix(out.String(), "\n")
}

func TestGPUsCommand(t *testing.T) {
	t.Run("what it is asked", func(t *testing.T) {
		smi(t, `[ "$*" = "--query-gpu=uuid --format=csv,noheader" ] || { echo "unexpected arguments: $*" >&2; exit 2; }; echo GPU-a`)
		if got := gpusLine(t); got != "OK GPU-a" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("several devices", func(t *testing.T) {
		smi(t, `printf 'GPU-a\n GPU-b \n\n'`)
		if got := gpusLine(t); got != "OK GPU-a,GPU-b" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("it can look and sees none", func(t *testing.T) {
		smi(t, `exit 0`)
		if got := gpusLine(t); got != "OK" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("the driver refuses", func(t *testing.T) {
		smi(t, `echo "Failed to initialize NVML:
Driver/library version mismatch" >&2; exit 18`)
		if got := gpusLine(t); got != "ERR Failed to initialize NVML: Driver/library version mismatch" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("a failure explained on standard output", func(t *testing.T) {
		smi(t, `echo "No devices were found"; exit 6`)
		if got := gpusLine(t); got != "ERR No devices were found" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("a failure with nothing said", func(t *testing.T) {
		smi(t, `exit 9`)
		if got := gpusLine(t); got != "ERR exit status 9" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("a very long complaint is cut", func(t *testing.T) {
		smi(t, `head -c 100000 /dev/zero | tr '\0' x >&2; exit 1`)
		if got := gpusLine(t); len(got) > 400 || !strings.HasPrefix(got, "ERR xxxx") {
			t.Errorf("got %d characters: %.40q", len(got), got)
		}
	})
	t.Run("no nvidia-smi", func(t *testing.T) {
		// Then the device files answer: none on a machine without a GPU,
		// and a count on one that has some.
		t.Setenv("PATH", t.TempDir())
		if got := gpusLine(t); got != "OK" && !strings.HasPrefix(got, "COUNT ") {
			t.Errorf("got %q", got)
		}
	})
}

func TestGPUsFromDeviceFiles(t *testing.T) {
	dev := func(names ...string) string {
		dir := t.TempDir()
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	for _, tc := range []struct {
		files []string
		want  string
	}{
		// Without the control device no program can use a GPU, whatever
		// else is there.
		{nil, "OK"},
		{[]string{"null", "nvidia0"}, "OK"},
		// With it, each GPU has a file of its own; the others are not GPUs.
		{[]string{"nvidiactl"}, "COUNT 0"},
		{[]string{"nvidiactl", "nvidia0", "nvidia-uvm", "nvidia-uvm-tools", "nvidia-modeset"}, "COUNT 1"},
		{[]string{"nvidiactl", "nvidia0", "nvidia1", "nvidia12", "nvidia-caps", "nvidiax", "xnvidia3"}, "COUNT 3"},
	} {
		if got := deviceFiles(dev(tc.files...)); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.files, got, tc.want)
		}
	}
}

package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func procDir(t *testing.T, procs map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, stat := range procs {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if stat == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCountProcs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		procs map[string]string
		want  int
	}{
		{"only the first process and the caller", map[string]string{
			"1": "1 (guest) S 0 1 1", "42": "42 (guest) R 0 42 42",
		}, 0},
		{"a background job", map[string]string{
			"1": "1 (guest) S 0 1 1", "42": "42 (guest) R 0 42 42", "17": "17 (python3) S 1 17 17",
		}, 1},
		{"other entries of /proc are not processes", map[string]string{
			"1": "1 (guest) S 0 1 1", "42": "42 (guest) R 0 42 42", "self": "", "sys": "", "cpuinfo": "", "9x": "",
		}, 0},
		{"ended and waiting to be collected", map[string]string{
			"1": "1 (guest) S 0 1 1", "42": "42 (guest) R 0 42 42", "17": "17 (sh) Z 1 17 17", "18": "18 (sleep) S 1 18 18",
		}, 1},
		{"a name with brackets and spaces, made to look ended", map[string]string{
			"1": "1 (guest) S 0 1 1", "42": "42 (guest) R 0 42 42", "17": "17 (a) Z (b c) R 1 17 17",
		}, 1},
		{"a name made to look alive, but ended", map[string]string{
			"1": "1 (guest) S 0 1 1", "42": "42 (guest) R 0 42 42", "17": "17 (x) R (y) Z 1 17 17",
		}, 0},
		{"gone between the listing and the read", map[string]string{
			"1": "1 (guest) S 0 1 1", "42": "42 (guest) R 0 42 42", "17": "",
		}, 0},
	} {
		got, err := countProcs(procDir(t, tc.procs), 42)
		if err != nil || got != tc.want {
			t.Errorf("%s: counted %d (%v), want %d", tc.name, got, err, tc.want)
		}
	}
}

// Without a process table the answer is an error, never "nothing is
// running": the daemon suspends a sandbox on that answer.
func TestCountProcsWithoutAProcessTable(t *testing.T) {
	if n, err := countProcs(filepath.Join(t.TempDir(), "missing"), 42); err == nil {
		t.Errorf("a missing directory counted %d", n)
	}
	if n, err := countProcs(procDir(t, map[string]string{"cpuinfo": "", "sys": ""}), 42); err == nil {
		t.Errorf("a directory with no processes in it counted %d", n)
	}
}

func TestProcsCommand(t *testing.T) {
	real := CountProcs
	t.Cleanup(func() { CountProcs = real })

	CountProcs = func() (int, error) { return 3, nil }
	var out, errOut bytes.Buffer
	if code := Main([]string{"procs"}, nil, &out, &errOut); code != 0 || out.String() != "3\n" || errOut.Len() != 0 {
		t.Errorf("procs gave %d, %q, %q", code, out.String(), errOut.String())
	}
	CountProcs = func() (int, error) { return 0, os.ErrNotExist }
	out.Reset()
	if code := Main([]string{"procs"}, nil, &out, &errOut); code != 1 || out.Len() != 0 || !strings.Contains(errOut.String(), "counting processes") {
		t.Errorf("a failed count gave %d, %q, %q", code, out.String(), errOut.String())
	}
}

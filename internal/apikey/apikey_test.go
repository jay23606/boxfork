package apikey

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "api-key")
	key, created, err := Load(path)
	if err != nil || !created || !strings.HasPrefix(key, "abx_") || len(key) < 40 {
		t.Fatalf("first start: %q, %v, %v", key, created, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v, %v", info, err)
	}
	again, created, err := Load(path)
	if err != nil || created || again != key {
		t.Fatalf("second start: %q, %v, %v", again, created, err)
	}

	// A key other users of the machine can read is refused, not used.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("a world-readable key file: %v", err)
	}
	os.Chmod(path, 0o600)

	// So is one too short to be a secret, such as an empty file.
	for _, content := range []string{"", "short\n"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(path); err == nil {
			t.Fatalf("key %q was accepted", content)
		}
	}
}

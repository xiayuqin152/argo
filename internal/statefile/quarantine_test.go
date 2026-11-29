package statefile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestQuarantine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "settings.json")
	backups := map[string]bool{}
	for _, contents := range []string{"first invalid bytes\x00", "second invalid bytes"} {
		if err := os.WriteFile(p, []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
		backup, err := Quarantine(p)
		if err != nil {
			t.Fatal(err)
		}
		if backups[backup] {
			t.Fatalf("backup overwritten: %s", backup)
		}
		backups[backup] = true
		if b, err := os.ReadFile(backup); err != nil || string(b) != contents {
			t.Fatalf("backup: %q %v", b, err)
		}
		if info, err := os.Stat(backup); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("mode: %v %v", info, err)
		}
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("source not renamed: %v", err)
		}
	}
	target := filepath.Join(dir, "foreign")
	if err := os.WriteFile(target, []byte("preserve"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
	if _, err := Quarantine(p); err == nil {
		t.Fatal("followed a state symlink")
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("foreign mode changed: %v %v", info, err)
	}
}

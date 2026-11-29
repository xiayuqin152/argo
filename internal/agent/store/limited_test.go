package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManifestLimitedPreservesLegacyInputAndIdentity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := Dir("bounded-run")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.json")
	input := `  {"id":"bounded-run","cwd":"/fixture"}  `
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	m, n, err := ManifestLimited("bounded-run", int64(len(input)))
	if err != nil || m.ID != "bounded-run" || m.Version != manifestKind.Current || m.LeadPrompt != nil || n != int64(len(input)) {
		t.Fatalf("bounded legacy manifest: %+v %d %v", m, n, err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != input {
		t.Fatalf("search rewrote legacy manifest: %s %v", b, err)
	}
	if _, n, err := ManifestLimited("bounded-run", 8); err == nil || n != 9 {
		t.Fatalf("manifest byte bound: n=%d err=%v", n, err)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"id":"another-run"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ManifestLimited("bounded-run", 100); err == nil {
		t.Fatal("mismatched manifest identity accepted")
	}
	binding := filepath.Join(dir, "binding.json")
	if err := os.WriteFile(binding, []byte(`{"session_id":"`+strings.Repeat("x", 100)+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var value map[string]string
	if n, err := ReadLimited("bounded-run", "binding.json", &value, 16); err == nil || n != 17 {
		t.Fatalf("binding byte bound: n=%d err=%v", n, err)
	}
}

package providers

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestConfiguredProfilesCacheCloneInvalidationAndErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	cfgPath, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}

	// Missing file returns nil, nil.
	list, err := configuredProfiles()
	if err != nil || list != nil {
		t.Fatalf("missing config = (%v, %v), want (nil, nil)", list, err)
	}

	// Write config with nil vs empty slice fields and populated slice fields.
	initial := `{"profiles":[
		{"name":"A","engine":"claude","command":"mycc","args":["--fast"],"models":["m1"],"fallback_models":["m2"]},
		{"name":"B","engine":"codex","command":"mycodex","args":[],"models":null}
	]}`
	if err := os.WriteFile(cfgPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(taskLimitsStatStableAge + 10*time.Millisecond)

	first, err := configuredProfiles()
	if err != nil || len(first) != 2 {
		t.Fatalf("first read = (%+v, %v)", first, err)
	}
	if first[1].Args == nil || len(first[1].Args) != 0 {
		t.Fatalf("expected empty non-nil Args on B, got %#v", first[1].Args)
	}
	if first[1].Models != nil {
		t.Fatalf("expected nil Models on B, got %#v", first[1].Models)
	}

	// Mutate returned slices; cache hit must return clean clones.
	first[0].Args[0] = "MUTATED"
	first[0].Models[0] = "MUTATED"
	first[0].FallbackModels[0] = "MUTATED"

	second, err := configuredProfiles()
	if err != nil || len(second) != 2 {
		t.Fatalf("cached read = (%+v, %v)", second, err)
	}
	if !slices.Equal(second[0].Args, []string{"--fast"}) ||
		!slices.Equal(second[0].Models, []string{"m1"}) ||
		!slices.Equal(second[0].FallbackModels, []string{"m2"}) {
		t.Fatalf("cache was mutated through returned slice: %+v", second[0])
	}
	if second[1].Args == nil || len(second[1].Args) != 0 || second[1].Models != nil {
		t.Fatalf("cloneProfiles failed to preserve nil vs empty slice: %#v", second[1])
	}

	// Corrupt JSON must clear cache and return an error without caching it.
	if err := os.WriteFile(cfgPath, []byte(`{"profiles":[`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := configuredProfiles(); err == nil {
		t.Fatal("expected error for corrupt JSON")
	}

	// Atomic replacement via temp+rename with valid profiles must be observed immediately.
	tmp := cfgPath + ".tmp"
	updated := `{"profiles":[{"name":"C","engine":"claude","command":"othercc"}]}`
	if err := os.WriteFile(tmp, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, cfgPath); err != nil {
		t.Fatal(err)
	}
	third, err := configuredProfiles()
	if err != nil || len(third) != 1 || third[0].Name != "C" {
		t.Fatalf("after atomic replace = (%+v, %v)", third, err)
	}

	// Back-to-back equal-length in-place writes within a coarse clock tick must never serve stale data.
	eq1 := `{"profiles":[{"name":"X1","engine":"claude","command":"mycc1"}]}`
	eq2 := `{"profiles":[{"name":"X2","engine":"claude","command":"mycc2"}]}`
	if err := os.WriteFile(cfgPath, []byte(eq1), 0600); err != nil {
		t.Fatal(err)
	}
	got1, err := configuredProfiles()
	if err != nil || len(got1) != 1 || got1[0].Name != "X1" {
		t.Fatalf("first equal-len write = (%+v, %v)", got1, err)
	}
	if err := os.WriteFile(cfgPath, []byte(eq2), 0600); err != nil {
		t.Fatal(err)
	}
	got2, err := configuredProfiles()
	if err != nil || len(got2) != 1 || got2[0].Name != "X2" {
		t.Fatalf("second equal-len write = (%+v, %v)", got2, err)
	}

	// Deleting config.json clears cache and returns nil, nil.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	fourth, err := configuredProfiles()
	if err != nil || fourth != nil {
		t.Fatalf("after delete = (%+v, %v), want (nil, nil)", fourth, err)
	}
}

func TestMatchCLITwoPassPriorityAndFastPath(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	realBin := filepath.Join(dir, "real-cc")
	if err := os.WriteFile(realBin, []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	symBin := filepath.Join(dir, "sym-cc")
	if err := os.Symlink(realBin, symBin); err != nil {
		t.Fatal(err)
	}
	realResolved, err := filepath.EvalSymlinks(realBin)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	// 1. Direct match on file-backed entry returns immediately.
	detected := []CLI{
		{Command: "real-cc", Path: realBin, real: realResolved},
		{Command: "sym-cc", Source: "alias", Alias: true},
	}
	if got := matchCLI(detected, make([]bool, len(detected)), "real-cc"); got != 0 {
		t.Fatalf("direct file-backed match = %d, want 0", got)
	}

	// 2. Direct match on alias entry (d.real == "") WITH an earlier unused
	// file-backed entry whose real path matches symlink "sym-cc" must still
	// prioritize the earlier file-backed entry (index 0).
	if got := matchCLI(detected, make([]bool, len(detected)), "sym-cc"); got != 0 {
		t.Fatalf("alias after symlink-matching file entry = %d, want 0", got)
	}

	// 3. When the earlier file-backed entry is already used, falls back to alias (index 1).
	if got := matchCLI(detected, []bool{true, false}, "sym-cc"); got != 1 {
		t.Fatalf("alias when earlier real is used = %d, want 1", got)
	}

	// 4. Alias-only list with no file-backed entries takes zero-syscall path.
	aliasOnly := []CLI{
		{Command: "only-alias", Source: "alias", Alias: true},
	}
	if got := matchCLI(aliasOnly, make([]bool, 1), "only-alias"); got != 0 {
		t.Fatalf("alias-only match = %d, want 0", got)
	}
	if got := matchCLI(aliasOnly, make([]bool, 1), "missing"); got != -1 {
		t.Fatalf("alias-only miss = %d, want -1", got)
	}

	// 5. Ensure cloneProfiles handles empty model.Profile cleanly.
	if got := cloneProfiles([]model.Profile{}); got == nil || len(got) != 0 {
		t.Fatalf("cloneProfiles(empty) = %#v, want empty non-nil", got)
	}
}

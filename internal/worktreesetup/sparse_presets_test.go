package worktreesetup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sparsePresetRepo makes a repository with directories pkg/ and docs/ for the
// preset tests.
func sparsePresetRepo(t *testing.T) string {
	t.Helper()
	testEnv(t)
	repo := testRepo(t)
	for _, d := range []string{"pkg", "docs"} {
		if err := os.MkdirAll(filepath.Join(repo, d), 0755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(repo, d, "file.txt"), d)
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "dirs")
	return repo
}

// TestSaveConfigSparsePresetsRoundTrip: presets are stored per repository,
// survive a reload with the other settings, and alone keep the entry.
func TestSaveConfigSparsePresetsRoundTrip(t *testing.T) {
	repo := sparsePresetRepo(t)
	cfg := Config{SparsePresets: []SparsePreset{
		{Name: " 后端 ", Paths: []string{"pkg", " pkg ", "docs/"}},
		{Name: "", Paths: nil}, // an empty editor row, not a preset
	}}
	if _, err := SaveConfig(repo, cfg); err != nil {
		t.Fatal(err)
	}
	got, _, err := LoadConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.SparsePresets) != 1 {
		t.Fatalf("presets: %+v", got.SparsePresets)
	}
	p := got.SparsePresets[0]
	if p.Name != "后端" || strings.Join(p.Paths, ",") != "pkg,docs" {
		t.Fatalf("preset: %+v", p)
	}
	// Only presets: the repository keeps its entry (not treated as empty).
	dirs, err := PresetDirs(repo, "后端")
	if err != nil || strings.Join(dirs, ",") != "pkg,docs" {
		t.Fatalf("PresetDirs: %v %v", dirs, err)
	}
	// Removing every preset removes the entry, as an empty config does.
	if _, err := SaveConfig(repo, Config{}); err != nil {
		t.Fatal(err)
	}
	if _, err := PresetDirs(repo, "后端"); err == nil || !errors.Is(err, ErrInvalid) {
		t.Fatalf("a removed preset still resolves: %v", err)
	}
}

// TestSparsePresetsAndCopyModesCoexist: the settings file carries both
// features at once — normalization, SaveConfig and Empty() must cover both
// sides, and clearing one keeps the other.
func TestSparsePresetsAndCopyModesCoexist(t *testing.T) {
	repo := sparsePresetRepo(t)
	cfg := Config{
		Copy:            []string{"node_modules", "deps"},
		CopyModes:       map[string]CopyMode{"deps": CopyModeShared},
		SharedConfirmed: []string{"deps"},
		Init:            "make",
		SparsePresets:   []SparsePreset{{Name: "go", Paths: []string{"pkg"}}},
	}
	if _, err := SaveConfig(repo, cfg); err != nil {
		t.Fatal(err)
	}
	got, _, err := LoadConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	if got.copyMode("deps") != CopyModeShared || strings.Join(got.SharedConfirmed, ",") != "deps" || got.Init != "make" {
		t.Fatalf("copy settings lost: %+v", got)
	}
	if len(got.SparsePresets) != 1 || got.SparsePresets[0].Name != "go" || strings.Join(got.SparsePresets[0].Paths, ",") != "pkg" {
		t.Fatalf("sparse presets lost: %+v", got.SparsePresets)
	}
	// Clearing the copy settings keeps the presets (and the entry).
	if _, err := SaveConfig(repo, Config{SparsePresets: []SparsePreset{{Name: "go", Paths: []string{"pkg"}}}}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := LoadConfig(repo); len(got.Copy) != 0 || len(got.CopyModes) != 0 || len(got.SharedConfirmed) != 0 || len(got.SparsePresets) != 1 {
		t.Fatalf("after clearing copy settings: %+v", got)
	}
	// Clearing the presets keeps the copy settings (and the entry).
	if _, err := SaveConfig(repo, Config{Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": CopyModeClone}}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := LoadConfig(repo); got.copyMode("deps") != CopyModeClone || len(got.SparsePresets) != 0 {
		t.Fatalf("after clearing presets: %+v", got)
	}
	if _, err := PresetDirs(repo, "go"); err == nil {
		t.Fatal("a cleared preset still resolves")
	}
}

func TestSaveConfigSparsePresetsReject(t *testing.T) {
	repo := sparsePresetRepo(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(repo, "escape")); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]SparsePreset{
		"no name":     {{Paths: []string{"pkg"}}},
		"no paths":    {{Name: "p"}},
		"duplicate":   {{Name: "p", Paths: []string{"pkg"}}, {Name: "p", Paths: []string{"docs"}}},
		"comma name":  {{Name: "a,b", Paths: []string{"pkg"}}},
		"absolute":    {{Name: "p", Paths: []string{"/etc"}}},
		"dotdot":      {{Name: "p", Paths: []string{"pkg/../docs"}}},
		"escapes":     {{Name: "p", Paths: []string{"escape"}}},
		"empty paths": {{Name: "p", Paths: []string{" "}}},
	}
	for name, presets := range cases {
		if _, err := SaveConfig(repo, Config{SparsePresets: presets}); err == nil {
			t.Errorf("%s accepted", name)
		} else if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: not an ErrInvalid: %v", name, err)
		}
	}
}

// TestOldVersionDropsPresets: an older Argo rewrites the file without the
// field. Loading it is not an error and loses only the saved choices; the
// worktree's own Git state is elsewhere (documented on Config.SparsePresets).
func TestOldVersionDropsPresets(t *testing.T) {
	repo := sparsePresetRepo(t)
	if _, err := SaveConfig(repo, Config{Init: "make", SparsePresets: []SparsePreset{{Name: "p", Paths: []string{"pkg"}}}}); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	path, err := StatePath()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	// What an older binary writes: everything it knows, nothing it does not.
	for _, rc := range doc["repos"].(map[string]any) {
		delete(rc.(map[string]any), "sparsePresets")
	}
	out, _ := json.Marshal(doc)
	if err := os.WriteFile(path, out, 0600); err != nil {
		t.Fatal(err)
	}
	got, _, err := LoadConfig(repo)
	if err != nil {
		t.Fatalf("an older file is unreadable: %v", err)
	}
	if len(got.SparsePresets) != 0 || got.Init != "make" {
		t.Fatalf("after downgrade: %+v", got)
	}
}

// TestResolveSparse: a preset name wins over a same-named directory, a
// comma-separated list is literal, and an unknown single token is a
// directory (not an error) so `--sparse internal` works without a preset.
func TestResolveSparse(t *testing.T) {
	repo := sparsePresetRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "onlypreset"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfig(repo, Config{SparsePresets: []SparsePreset{{Name: "onlypreset", Paths: []string{"pkg"}}}}); err != nil {
		t.Fatal(err)
	}
	dirs, err := ResolveSparse(repo, "onlypreset")
	if err != nil || strings.Join(dirs, ",") != "pkg" {
		t.Fatalf("preset: %v %v", dirs, err)
	}
	dirs, err = ResolveSparse(repo, "pkg, docs")
	if err != nil || strings.Join(dirs, ",") != "pkg,docs" {
		t.Fatalf("list: %v %v", dirs, err)
	}
	dirs, err = ResolveSparse(repo, "docs")
	if err != nil || strings.Join(dirs, ",") != "docs" {
		t.Fatalf("single directory: %v %v", dirs, err)
	}
	// ./name is the escape hatch for a directory named like a preset.
	dirs, err = ResolveSparse(repo, "./onlypreset")
	if err != nil || strings.Join(dirs, ",") != "onlypreset" {
		t.Fatalf("./name: %v %v", dirs, err)
	}
	if dirs, err = ResolveSparse(repo, ""); err != nil || dirs != nil {
		t.Fatalf("empty: %v %v", dirs, err)
	}
	for _, bad := range []string{"pkg,", ",pkg", "/abs", "../up"} {
		if _, err := ResolveSparse(repo, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

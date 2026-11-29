package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

const a2Run = "20261104-100000-a1b2c3d4"

func TestManifestSnapshotProtectedAfterDowngrade(t *testing.T) {
	for _, rawWrite := range []bool{false, true} {
		t.Run(map[bool]string{false: "typed writer", true: "raw writer"}[rawWrite], func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			// A caller still supplying v1 cannot write an unprotected snapshot.
			m := model.Manifest{Version: 1, ID: "budget-run", Title: "预算", LaunchID: "launch-1",
				Created: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC), CWD: "/work/repo", WorkspaceID: "ws-1",
				Profile:       model.Profile{Name: "Codex", Engine: "codex", Command: "codex", Args: []string{"--model", "test"}},
				RootSessionID: "session-1", NativeHome: "/private/codex", Notify: "needs", Leader: true,
				LeadPrompt: &model.LeadPromptSnapshot{Source: "custom", Text: "private LD instructions"},
				Budget: &model.Budget{Minutes: 20, Tokens: 12000, Cost: 3.5, Since: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC),
					Notified: map[string]float64{"tokens": 12000}, Notice: &model.BudgetNotice{Kind: "tokens", Value: 12001, Limit: 12000}}}
			var err error
			if rawWrite {
				err = CreatePending(m.ID)
				if err == nil {
					var b []byte
					b, err = json.Marshal(m)
					if err == nil {
						err = WriteFile(m.ID, "manifest.json", b)
					}
				}
			} else {
				err = Create(m)
			}
			if err != nil {
				t.Fatal(err)
			}
			dir, err := Dir(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "manifest.json")
			got, err := Manifest(m.ID)
			if err != nil || got.Version != 2 || !reflect.DeepEqual(got.LeadPrompt, m.LeadPrompt) || !reflect.DeepEqual(got.Budget, m.Budget) {
				t.Fatalf("snapshot/budget before downgrade: %v", err)
			}
			before := statefiletest.Read(t, path)
			old := *manifestKind
			old.Current, old.Lazy = 1, false
			old.Steps = []statefile.Step{{From: 0, Up: statefile.SameShape}}
			legacy := model.Manifest{Version: 1, ID: m.ID, Title: "旧版改名"}
			var ro *statefile.ReadOnlyError
			if err := old.Write(path, legacy); !errors.As(err, &ro) || !bytes.Equal(before, statefiletest.Read(t, path)) {
				t.Fatalf("old writer could discard the snapshot: %v", err)
			}
			if doc, err := old.Load(path); err != nil || !doc.ReadOnly {
				t.Fatalf("old reader must show the v2 run read-only: %v", err)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("snapshot is not private: %v", err)
			}
		})
	}
}

func TestManifestRejectsInvalidInputAndFutureVersion(t *testing.T) {
	t.Run("future input stays read-only", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		m := model.Manifest{Version: 1, ID: "future-input"}
		if err := Create(m); err != nil {
			t.Fatal(err)
		}
		dir, err := Dir(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "manifest.json")
		before := statefiletest.Read(t, path)
		var ro *statefile.ReadOnlyError
		m.Version = manifestKind.Current + 1
		if err := Write(m.ID, "manifest.json", m); !errors.As(err, &ro) || !bytes.Equal(statefiletest.Read(t, path), before) {
			t.Fatalf("future input was relabeled or changed disk: %v", err)
		}
		for _, body := range []string{"null", `{"version":"bad"}`, "{"} {
			if err := WriteFile(m.ID, "manifest.json", []byte(body)); err == nil || !bytes.Equal(statefiletest.Read(t, path), before) {
				t.Fatalf("malformed input %q changed disk or was accepted: %v", body, err)
			}
		}
	})
}

func TestA2ManifestReadBack(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "loom", "sessions", a2Run)
	raw := statefiletest.Install(t, "state/sessions/"+a2Run+"/manifest.json", filepath.Join(dir, "manifest.json"))
	statefiletest.Install(t, "state/sessions/"+a2Run+"/binding.json", filepath.Join(dir, "binding.json"))
	runs, err := List()
	if err != nil || len(runs) != 1 {
		t.Fatalf("%+v %v", runs, err)
	}
	m := runs[0]
	if m.ID != a2Run || m.Title != "修登录页" || m.WorkspaceID != "ws-1" || m.Profile.Engine != "claude" || m.RootSessionID == "" {
		t.Fatalf("read back %+v", m)
	}
	if CurrentSession(m) != "0f0e0d0c-0000-4000-8000-000000000002" {
		t.Fatalf("binding %s", CurrentSession(m))
	}
	if !bytes.Equal(statefiletest.Read(t, filepath.Join(dir, "manifest.json")), raw) {
		t.Fatal("current manifest rewritten")
	}
	// A newer build's manifest is listed but not replaced.
	newer := statefiletest.WithVersion(t, raw, manifestKind.Current+1)
	statefiletest.Write(t, filepath.Join(dir, "manifest.json"), newer)
	if got, err := Manifest(a2Run); err != nil || got.Title != "修登录页" {
		t.Fatalf("newer: %+v %v", got, err)
	}
	var ro *statefile.ReadOnlyError
	if err := Write(a2Run, "manifest.json", model.Manifest{Version: 1, ID: a2Run}); !errors.As(err, &ro) {
		t.Fatalf("newer manifest overwritten: %v", err)
	}
}

// A listing upgrades old manifests only in memory. The first actual rewrite
// backs up the exact original; neither reading nor upgrading invents a prompt.
func TestListingCacheAfterAManifestUpgrade(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "loom", "sessions", "old-run")
	path := filepath.Join(dir, "manifest.json")
	original := []byte(`{"id":"old-run","title":"旧"}`)
	statefiletest.Write(t, path, original)
	for i, want := range []int64{1, 0, 0} {
		before := manifestReads.Load()
		runs, err := List()
		if err != nil || len(runs) != 1 || runs[0].Title != "旧" || runs[0].LeadPrompt != nil {
			t.Fatalf("listing %d: %+v %v", i, runs, err)
		}
		if got := manifestReads.Load() - before; got != want {
			t.Fatalf("listing %d read %d manifests, want %d", i, got, want)
		}
	}
	if !bytes.Equal(statefiletest.Read(t, path), original) || len(statefiletest.Siblings(t, path, ".pre-v")) != 0 {
		t.Fatal("listing rewrote historical records")
	}
	m, err := Manifest("old-run")
	if err != nil {
		t.Fatal(err)
	}
	m.Title = "改名"
	if err := Write(m.ID, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	backups := statefiletest.Siblings(t, path, ".pre-v2-")
	if len(backups) != 1 || !bytes.Equal(statefiletest.Read(t, backups[0]), original) {
		t.Fatalf("actual rewrite did not back up the exact original: %v", backups)
	}
}

func TestLegacyManifestBudgetRemainsWritableAfterRead(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, _ := Dir("legacy-budget")
	path := filepath.Join(dir, "manifest.json")
	original := []byte(`{"version":1,"id":"legacy-budget","budget":{"minutes":20}}`)
	statefiletest.Write(t, path, original)
	m, err := Manifest("legacy-budget")
	if err != nil || m.Budget == nil || m.Budget.Minutes != 20 || m.LeadPrompt != nil || !bytes.Equal(statefiletest.Read(t, path), original) {
		t.Fatalf("legacy read changed disk or invented a snapshot: %v", err)
	}
	old := *manifestKind
	old.Current, old.Lazy = 1, false
	old.Steps = []statefile.Step{{From: 0, Up: statefile.SameShape}}
	m.Version, m.Budget, m.Title = 1, nil, "旧版改名"
	if err := old.Write(path, m); err != nil {
		t.Fatalf("reading the legacy run prevented a downgrade: %v", err)
	}
}

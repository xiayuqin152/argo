package sessions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

func TestExternalOwnerMatchesBoundRecord(t *testing.T) {
	ix, home, _ := newIndex(t)
	config, a, b := filepath.Join(home, ".claude"), t.TempDir(), t.TempDir()
	first := liveRecord(t, config, a, sidBusy, "managed")
	second := liveRecord(t, config, b, sidBusy, "manual")
	// A wrapper in B resumed A through an alias. Both CLIs now have cwd B.
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(config, alias); err != nil {
		t.Fatal(err)
	}
	ownedPath := filepath.Join(alias, "projects", providers.ClaudeProjectPath(a), sidBusy+".jsonl")
	old := bindSession
	t.Cleanup(func() { bindSession = old })
	bindSession = func(engine string, fg []providers.ForegroundProcess) (providers.ManualSession, bool) {
		path := first
		if fg[0].PID == 102 {
			path = second
		}
		return providers.ManualSession{Engine: engine, PID: fg[0].PID, ID: sidBusy, CWD: b, Transcript: path, Binding: "process-fd"}, true
	}
	for _, tc := range []struct{ name, cwd, transcript string }{
		{"process-fd", b, ownedPath},
		{"claude-registry", b, ownedPath},
		{"before binding", a, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			if err := store.Create(model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now(),
				CWD: tc.cwd, Profile: model.Profile{Engine: "claude"}, NativeHome: config, RootSessionID: sidBusy, Transcript: tc.transcript}); err != nil {
				t.Fatal(err)
			}
			owned, err := providers.ArgoSessions()
			if err != nil || len(owned) != 1 || !owned[0].Active {
				t.Fatalf("expected one active owner: %+v, %v", owned, err)
			}
			table := fakeProcesses(t, procid.Info{PID: 101, Name: "claude", Start: "s101"}, procid.Info{PID: 102, Name: "claude", Start: "s102"})
			if tc.name != "process-fd" {
				delete(table, 101)
				register(t, config, 102, map[string]any{"sessionId": sidBusy, "cwd": b, "procStart": "s102"})
			}
			src := NewLive(ix)
			defer src.Close()
			for _, live := range []bool{true, false} {
				rep, err := src.External(t.Context(), owned, time.Now())
				if err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].Transcript != second || rep.Sessions[0].Live != live {
					t.Fatalf("want only project B live=%t, got %d rows, %v", live, len(rep.Sessions), err)
				}
				clear(table)
			}
		})
	}
}

func TestExternalOwnerUsesSnapshotCatalog(t *testing.T) {
	if testisolate.Run(t) {
		return
	}
	fakeProcesses(t) // No host process or native transcript is inspected.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("LOOM_CLI_PATH", filepath.Join(home, "no-cli-directory"))
	t.Setenv("SHELL", filepath.Join(home, "no-shell"))
	native := filepath.Join(home, "wrapper-home")
	path, _ := providers.ConfigPath()
	data, err := json.Marshal(map[string]any{"profiles": []map[string]string{{"name": "Fixture", "engine": "codex", "command": "fixture-cli", "native_home": native}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, ok := externalOwner("codex", native, "synthetic-session", nil); ok {
			t.Fatal("empty synthetic process table acquired an owner")
		}
	}
	if _, err := os.Stat(filepath.Join(home, "cache")); !os.IsNotExist(err) {
		t.Fatalf("ownership observation wrote a derived cache: %v", err)
	}
}

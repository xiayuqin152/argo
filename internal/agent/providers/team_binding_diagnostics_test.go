package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// A broken predecessor binding cannot authorize its launch alias. Only the
// explicitly recorded predecessor in a matching scope contributes a diagnostic.
func TestTeamBindingFailureDiagnostics(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, fault := range []string{"malformed", "io-directory"} {
		for _, variant := range []string{"explicit-root", "manifest-transcript-home", "profile-home", "canonical-home", "new-session", "legacy-no-team", "self-team", "fork", "different-workspace", "different-home", "different-engine", "unknown-root-home", "later-root"} {
			t.Run(fault+"/"+variant, func(t *testing.T) {
				dir := taskTestEnvironment(t)
				home := filepath.Join(dir, "private-codex")
				if err := os.Mkdir(home, 0700); err != nil {
					t.Fatal(err)
				}
				root := model.Manifest{Version: 1, ID: "synthetic-root", Created: time.Now().UTC().Add(-time.Hour), WorkspaceID: "synthetic-ws",
					NativeHome: home, Profile: model.Profile{Engine: "codex"}, RootSessionID: "synthetic-S", Transcript: filepath.Join(home, "sessions", "rollout-S.jsonl")}
				binding := Binding{SessionID: root.RootSessionID, Transcript: root.Transcript}
				current := root
				current.ID, current.Created, current.Resume, current.TeamID = "synthetic-current", root.Created.Add(time.Minute), true, root.ID
				warning, joins := true, true
				switch variant {
				case "manifest-transcript-home":
					root.NativeHome = ""
				case "profile-home":
					root.NativeHome, root.Transcript, root.Profile.NativeHome = "", "", home
				case "canonical-home":
					alias := filepath.Join(dir, "home-alias")
					if err := os.Symlink(home, alias); err != nil {
						t.Fatal(err)
					}
					current.NativeHome = alias
				case "new-session":
					current.RootSessionID, current.Transcript = "synthetic-T", filepath.Join(home, "sessions", "rollout-T.jsonl")
				case "legacy-no-team":
					current.TeamID, warning = "", false
				case "self-team":
					current.TeamID, warning, joins = current.ID, false, false
				case "fork":
					current.Resume, current.ForkSourceID, warning, joins = false, root.RootSessionID, false, false
				case "different-workspace":
					current.WorkspaceID, warning, joins = "foreign-ws", false, false
				case "different-home":
					current.NativeHome, warning, joins = filepath.Join(dir, "other-home"), false, false
				case "different-engine":
					current.Profile.Engine, warning, joins = "claude", false, false
				case "unknown-root-home":
					root.NativeHome, root.Transcript, warning = "", "", false
				case "later-root":
					root.Created, warning, joins = current.Created.Add(time.Minute), false, false
				}
				manifests := map[string][]byte{}
				for _, m := range []model.Manifest{root, current} {
					if err := store.Create(m); err != nil {
						t.Fatal(err)
					}
					d, _ := store.Dir(m.ID)
					path := filepath.Join(d, "manifest.json")
					var err error
					manifests[path], err = os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := store.Write(root.ID, "binding.json", binding); err != nil {
					t.Fatal(err)
				}
				rootDir, _ := store.Dir(root.ID)
				path := filepath.Join(rootDir, "binding.json")
				if fault == "malformed" {
					if err := os.WriteFile(path, []byte("{malformed"), 0600); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				got, diagnostic, err := TeamRunsWithDiagnostics(current.ID)
				legacy, legacyErr := TeamRuns(current.ID)
				want := map[string]bool{current.ID: true}
				if err != nil || legacyErr != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(legacy, want) || diagnostic != warning {
					t.Fatalf("broken root: runs=%v legacy=%v diagnostic=%t want=%t errors=%v/%v", got, legacy, diagnostic, warning, err, legacyErr)
				}
				if fault == "malformed" {
					raw, err := os.ReadFile(path)
					if err != nil || string(raw) != "{malformed" {
						t.Fatal("diagnostic rewrote broken binding")
					}
				} else if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := store.Write(root.ID, "binding.json", binding); err != nil {
					t.Fatal(err)
				}
				got, diagnostic, err = TeamRunsWithDiagnostics(current.ID)
				if joins {
					want[root.ID] = true
				}
				if err != nil || diagnostic || !reflect.DeepEqual(got, want) {
					t.Fatalf("repaired root: runs=%v want=%v diagnostic=%t error=%v", got, want, diagnostic, err)
				}
				for path, before := range manifests {
					after, err := os.ReadFile(path)
					if err != nil || !bytes.Equal(before, after) {
						t.Fatal("team read rewrote protected manifest")
					}
				}
				t.Logf("fault=%s scope=%s exact_run_only=true diagnostic=%t repaired_members=%d manifests_unchanged=true", fault, variant, warning, len(got))
			})
		}
	}
}

func TestCurrentTeamBindingFailureDiagnostics(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, fault := range []string{"malformed", "io-directory", "missing"} {
		for _, legacy := range []bool{false, true} {
			name := fault + "/explicit-root"
			if legacy {
				name = fault + "/legacy-resume"
			}
			t.Run(name, func(t *testing.T) {
				dir := taskTestEnvironment(t)
				home := filepath.Join(dir, "private-codex")
				root := model.Manifest{Version: 1, ID: "synthetic-root", Created: time.Now().UTC().Add(-time.Hour), WorkspaceID: "synthetic-ws",
					NativeHome: home, Profile: model.Profile{Engine: "codex"}, RootSessionID: "synthetic-S", Transcript: filepath.Join(home, "sessions", "rollout-S.jsonl")}
				current := root
				current.ID, current.Created, current.Resume, current.TeamID = "synthetic-current", root.Created.Add(time.Minute), true, root.ID
				if legacy {
					current.TeamID = ""
				}
				for _, m := range []model.Manifest{root, current} {
					if err := store.Create(m); err != nil {
						t.Fatal(err)
					}
				}
				currentDir, _ := store.Dir(current.ID)
				path := filepath.Join(currentDir, "binding.json")
				var err error
				switch fault {
				case "malformed":
					err = os.WriteFile(path, []byte("{malformed"), 0600)
				case "io-directory":
					err = os.Mkdir(path, 0700)
				}
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]bool{current.ID: true}
				if fault == "missing" {
					want[root.ID] = true
				}
				check := func(warning bool) {
					t.Helper()
					got, diagnostic, err := TeamRunsWithDiagnostics(current.ID)
					authorized, authErr := teamRuns(current)
					if err != nil || authErr != nil || diagnostic != warning || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(authorized, want) {
						t.Fatalf("current binding %s: runs=%v authorized=%v diagnostic=%t want=%t errors=%v/%v", fault, got, authorized, diagnostic, warning, err, authErr)
					}
				}
				check(fault != "missing")
				if fault != "missing" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					want[root.ID] = true
					check(false) // A missing binding legitimately falls back to launch.
				}
			})
		}
	}
}

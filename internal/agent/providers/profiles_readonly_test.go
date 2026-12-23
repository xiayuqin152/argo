package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"loom/internal/agent/model"
)

func TestSnapshotProfilesDoesNotScheduleDiscovery(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, warm := range []bool{false, true} {
		t.Run(map[bool]string{false: "cold", true: "warm"}[warm], func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("HOME", base)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
			t.Setenv("LOOM_CLI_PATH", filepath.Join(base, "bin"))
			t.Setenv("SHELL", filepath.Join(base, "absent-shell"))
			command := filepath.Join(base, "fixture-cli")
			if err := os.WriteFile(command, []byte("synthetic executable; never invoked"), 0700); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(command)
			if err != nil {
				t.Fatal(err)
			}
			profile := model.Profile{Name: "Snapshot Wrapper", Command: command, Engine: "codex", NativeHome: filepath.Join(base, "native")}
			cache, _ := cliCachePath()
			var cacheBefore []byte
			if warm {
				profile.Engine = "" // Engine comes from this saved detector entry.
				cacheBefore, err = json.Marshal(cliCache{Version: cliCacheVersion, ProbeStamp: cliProbeStamp(CLIDirs()), Entries: map[string]cliCacheEntry{
					command: {Real: command, Size: info.Size(), MTime: info.ModTime().UnixNano(), Engine: "codex", Version: "synthetic", OK: true, Hint: "codex", Source: "path", Native: true},
				}})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cache, cacheBefore, 0600); err != nil {
					t.Fatal(err)
				}
			}
			config, _ := ConfigPath()
			data, err := json.Marshal(map[string]any{"profiles": []model.Profile{profile}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(config, data, 0600); err != nil {
				t.Fatal(err)
			}
			detector.Lock()
			key, scanned, running, finished := detector.key, detector.scanned, detector.running, detector.finished
			clis := slices.Clone(detector.clis)
			detector.Unlock()
			for range 2 {
				profiles, err := SnapshotProfiles()
				if err != nil || len(profiles) != 1 || profiles[0].Engine != "codex" || profiles[0].Name != profile.Name || profiles[0].NativeHome != profile.NativeHome {
					t.Fatalf("snapshot lost configured/cached identity: %+v %v", profiles, err)
				}
				if engine := NewProcessClassifier().engine(filepath.Base(command)); engine != "codex" {
					t.Fatalf("snapshot process classifier lost wrapper engine: %q", engine)
				}
			}
			detector.Lock()
			changed := detector.key != key || detector.scanned != scanned || detector.running != running || detector.finished != finished || !reflect.DeepEqual(clis, detector.clis)
			detector.Unlock()
			if changed {
				t.Fatal("snapshot scheduled discovery or changed the detector")
			}
			after, err := os.ReadFile(cache)
			if warm && (err != nil || string(after) != string(cacheBefore)) || !warm && !os.IsNotExist(err) {
				t.Fatalf("snapshot wrote the detector cache: %v", err)
			}
			t.Log("configured/cached identity preserved; detector key/time/job/result unchanged; cache writes=0")
		})
	}
}

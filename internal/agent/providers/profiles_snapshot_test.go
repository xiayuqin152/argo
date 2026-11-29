package providers

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCachedCatalogDoesNotRefresh(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	t.Setenv("SHELL", filepath.Join(t.TempDir(), "no-shell"))
	path := filepath.Join(t.TempDir(), "fixture-cli")
	if err := os.WriteFile(path, []byte("fixture, never executed\n"), 0700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := cliCachePath()
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]cliCacheEntry{path: {Real: path, Size: info.Size(), MTime: info.ModTime().UnixNano(), Engine: "codex", OK: true}}
	if err := writeCLICache(cache, entries); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(cache)
	if err != nil {
		t.Fatal(err)
	}
	bytesBefore, _ := os.ReadFile(cache)
	detector.Lock()
	if detector.running {
		detector.Unlock()
		t.Fatal("fixture requires an idle detector")
	}
	oldKey, oldCLIs, oldScanned, oldFinished := detector.key, detector.clis, detector.scanned, detector.finished
	detector.Unlock()
	t.Cleanup(func() {
		detector.Lock()
		detector.key, detector.clis, detector.scanned, detector.finished = oldKey, oldCLIs, oldScanned, oldFinished
		detector.Unlock()
	})
	key := strings.Join(CLIDirs(), string(filepath.ListSeparator)) + "|" + cache
	for _, state := range []string{"stale-memory", "disk-only", "missing"} {
		t.Run(state, func(t *testing.T) {
			stale := time.Now().Add(-2 * rescanEvery)
			done := make(chan struct{})
			clis := []CLI{{Name: "fixture-cli", Command: "fixture-cli", Engine: "codex", Path: path, Available: true}}
			readKey := key
			if state != "stale-memory" {
				readKey = "another-detector-key"
			}
			if state == "missing" {
				if err := os.Remove(cache); err != nil {
					t.Fatal(err)
				}
			}
			detector.Lock()
			detector.key, detector.clis, detector.scanned, detector.finished = readKey, clis, stale, done
			detector.Unlock()
			for range 3 {
				list, err := CachedCatalog()
				if err != nil || (state == "missing" && len(list) != 0) || (state != "missing" && (len(list) != 1 || list[0].Engine != "codex")) {
					t.Fatalf("snapshot: %+v %v", list, err)
				}
			}
			detector.Lock()
			unchanged := !detector.running && detector.key == readKey && detector.scanned.Equal(stale) && detector.finished == done && reflect.DeepEqual(detector.clis, clis)
			detector.Unlock()
			if !unchanged {
				t.Fatal("read-only catalog scheduled a refresh or changed detector state")
			}
			after, err := os.Stat(cache)
			if state == "missing" {
				if !os.IsNotExist(err) {
					t.Fatalf("cold cache was created: %v", err)
				}
			} else {
				bytesAfter, _ := os.ReadFile(cache)
				if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || string(bytesBefore) != string(bytesAfter) {
					t.Fatalf("CLI cache changed: %v", err)
				}
			}
			t.Log("3 reads: refresh schedules=0, detector mutations=0, cache writes=0")
		})
	}
}

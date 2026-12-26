//go:build linux || darwin

package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestCodexLiveBindingTTLPerPlatform(t *testing.T) {
	t.Parallel()
	if got := codexLiveBindingTTLFor("linux"); got != 500*time.Millisecond {
		t.Fatalf("linux TTL = %v, want 500ms", got)
	}
	if got := codexLiveBindingTTLFor("darwin"); got != 2*time.Second {
		t.Fatalf("darwin TTL = %v, want 2s", got)
	}
}

func TestResolvedCodexHomeRevalidatesSymlinkTarget(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "a")
	b := filepath.Join(base, "b")
	for _, dir := range []string{a, b} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "codex")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	wantA, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatal(err)
	}
	wantB, err := filepath.EvalSymlinks(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := resolvedCodexHome(link); got != wantA {
		t.Fatalf("resolvedCodexHome = %q, want %q", got, wantA)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	if got := resolvedCodexHome(link); got != wantB {
		t.Fatalf("retargeted resolvedCodexHome = %q, want %q", got, wantB)
	}
}

func TestResolvedCodexHomeRevalidatesChainedSymlinkTarget(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "z", "a")
	b := filepath.Join(base, "z", "b")
	y := filepath.Join(base, "y")
	for _, dir := range []string{a, b, y} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	active := filepath.Join(y, "active")
	if err := os.Symlink(a, active); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "codex")
	if err := os.Symlink(active, home); err != nil {
		t.Fatal(err)
	}
	wantA, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatal(err)
	}
	wantB, err := filepath.EvalSymlinks(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := resolvedCodexHome(home); got != wantA {
		t.Fatalf("resolvedCodexHome = %q, want %q", got, wantA)
	}
	// Retarget only the intermediate link; home's own Lstat/Readlink are
	// unchanged, but the final target directory identity changes.
	if err := os.Remove(active); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, active); err != nil {
		t.Fatal(err)
	}
	if got := resolvedCodexHome(home); got != wantB {
		t.Fatalf("chained retarget resolvedCodexHome = %q, want %q", got, wantB)
	}
}

func heldRollout(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func setCodexLiveClock(t *testing.T, now *time.Time) {
	t.Helper()
	orig := codexLiveBindingNow
	codexLiveBindingNow = func() time.Time { return *now }
	t.Cleanup(func() { codexLiveBindingNow = orig })
}

func clearCodexLiveCache(t *testing.T, run string) {
	t.Helper()
	t.Cleanup(func() { forgetCodexLiveBindings(run) })
}

func codexLiveCacheCase(t *testing.T, run string) (model.Manifest, string, string, Binding) {
	t.Helper()
	m, home := codexRebindRun(t, run)
	clearCodexLiveCache(t, m.ID)
	oldPath, _ := codexRollout(t, home, "old")
	bound := Binding{SessionID: "old", Transcript: oldPath}
	if err := store.Write(m.ID, "binding.json", bound); err != nil {
		t.Fatal(err)
	}
	return m, home, oldPath, bound
}

func cachedCodexBindingEntry(m model.Manifest) (codexLiveBindingEntry, bool) {
	key, ok := codexLiveBindingKeyFor(m)
	if !ok {
		return codexLiveBindingEntry{}, false
	}
	codexLiveBindingCache.Lock()
	ent, ok := codexLiveBindingCache.byKey[key]
	codexLiveBindingCache.Unlock()
	return ent, ok
}

func TestCachedLiveCodexBindingHonorsTTL(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home, oldPath, bound := codexLiveCacheCase(t, "cached-live-ttl")
	now := time.Now()
	setCodexLiveClock(t, &now)
	oldFile := heldRollout(t, oldPath)
	if got := CachedLiveCodexBinding(m); got.SessionID != "old" {
		t.Fatalf("initial CachedLiveCodexBinding = %+v, want old", got)
	}
	if err := oldFile.Close(); err != nil {
		t.Fatal(err)
	}
	newPath, _ := codexRollout(t, home, "new")
	_ = heldRollout(t, newPath)
	if got := CachedLiveCodexBinding(m); got.SessionID != "old" {
		t.Fatalf("within TTL CachedLiveCodexBinding = %+v, want cached old", got)
	}
	if got := CachedLiveCodexBindingFor(m, bound); got.SessionID != "old" {
		t.Fatalf("within TTL CachedLiveCodexBindingFor = %+v, want cached old", got)
	}
	now = now.Add(2 * time.Second)
	if got := CachedLiveCodexBinding(m); got.SessionID != "new" {
		t.Fatalf("after TTL CachedLiveCodexBinding = %+v, want new", got)
	}
}

func TestLiveCodexBindingAlwaysRealtimeDespiteCachedTTL(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("live", func(t *testing.T) {
		m, home, oldPath, _ := codexLiveCacheCase(t, "live-realtime")
		now := time.Now()
		setCodexLiveClock(t, &now)
		oldFile := heldRollout(t, oldPath)
		if got := CachedLiveCodexBinding(m); got.SessionID != "old" {
			t.Fatalf("initial CachedLiveCodexBinding = %+v, want old", got)
		}
		if err := oldFile.Close(); err != nil {
			t.Fatal(err)
		}
		newPath, _ := codexRollout(t, home, "new")
		_ = heldRollout(t, newPath)
		if got := LiveCodexBinding(m); got.SessionID != "new" {
			t.Fatalf("LiveCodexBinding within TTL = %+v, want realtime new", got)
		}
		if got := LiveCodexThread(m); got != "new" {
			t.Fatalf("LiveCodexThread within TTL = %q, want realtime new", got)
		}
	})
	t.Run("live-for", func(t *testing.T) {
		m, home, oldPath, bound := codexLiveCacheCase(t, "live-realtime-for")
		now := time.Now()
		setCodexLiveClock(t, &now)
		oldFile := heldRollout(t, oldPath)
		if got := CachedLiveCodexBinding(m); got.SessionID != "old" {
			t.Fatalf("initial CachedLiveCodexBinding = %+v, want old", got)
		}
		if err := oldFile.Close(); err != nil {
			t.Fatal(err)
		}
		newPath, _ := codexRollout(t, home, "new")
		_ = heldRollout(t, newPath)
		if got := LiveCodexBindingFor(m, bound); got.SessionID != "new" {
			t.Fatalf("LiveCodexBindingFor within TTL = %+v, want realtime new", got)
		}
	})
}

func TestCachedLiveCodexBindingInvalidatesOnBindingStamp(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home, oldPath, bound := codexLiveCacheCase(t, "cached-live-stamp")
	now := time.Now()
	setCodexLiveClock(t, &now)
	oldFile := heldRollout(t, oldPath)
	if got := CachedLiveCodexBinding(m); got.SessionID != "old" {
		t.Fatalf("initial CachedLiveCodexBinding = %+v, want old", got)
	}
	if err := oldFile.Close(); err != nil {
		t.Fatal(err)
	}
	newPath, _ := codexRollout(t, home, "new")
	_ = heldRollout(t, newPath)
	// Rewriting binding.json changes its stat stamp, invalidating the entry
	// even inside the TTL.
	if err := store.Write(m.ID, "binding.json", bound); err != nil {
		t.Fatal(err)
	}
	if got := CachedLiveCodexBinding(m); got.SessionID != "new" {
		t.Fatalf("binding stamp change CachedLiveCodexBinding = %+v, want new", got)
	}
}

func TestCachedLiveCodexBindingUnboundBypassesCache(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home, oldPath, _ := codexLiveCacheCase(t, "cached-live-unbound")
	now := time.Now()
	setCodexLiveClock(t, &now)
	oldFile := heldRollout(t, oldPath)
	if got := CachedLiveCodexBinding(m); got.SessionID != "old" {
		t.Fatalf("initial CachedLiveCodexBinding = %+v, want old", got)
	}
	if err := oldFile.Close(); err != nil {
		t.Fatal(err)
	}
	newPath, _ := codexRollout(t, home, "new")
	_ = heldRollout(t, newPath)
	if got := CachedLiveCodexBindingFor(m, Binding{}); got.SessionID != "new" {
		t.Fatalf("unbound CachedLiveCodexBindingFor = %+v, want new", got)
	}
}

func TestCachedLiveCodexBindingRefreshedByRebindAndDiscover(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name string
		run  string
		op   func(t *testing.T, m model.Manifest) Binding
	}{
		{
			name: "rebind",
			run:  "cached-live-rebind",
			op: func(t *testing.T, m model.Manifest) Binding {
				next, confirmed := rebindCodexProcess(m, BindExplicit(m))
				if !confirmed {
					t.Fatalf("rebindCodexProcess confirmed=false")
				}
				return next
			},
		},
		{
			name: "discover",
			run:  "cached-live-discover",
			op: func(t *testing.T, m model.Manifest) Binding {
				b, err := discoverCodexProcess(m)
				if err != nil {
					t.Fatalf("discoverCodexProcess: %v", err)
				}
				return b
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, home, oldPath, _ := codexLiveCacheCase(t, tc.run)
			now := time.Now()
			setCodexLiveClock(t, &now)
			oldFile := heldRollout(t, oldPath)
			if got := CachedLiveCodexBinding(m); got.SessionID != "old" {
				t.Fatalf("initial CachedLiveCodexBinding = %+v, want old", got)
			}
			if err := oldFile.Close(); err != nil {
				t.Fatal(err)
			}
			newPath, _ := codexRollout(t, home, "new")
			_ = heldRollout(t, newPath)
			if got := tc.op(t, m); got.SessionID != "new" {
				t.Fatalf("%s = %+v, want new", tc.name, got)
			}
			ent, ok := cachedCodexBindingEntry(m)
			if !ok || ent.binding.SessionID != "new" || ent.input.SessionID != "new" {
				t.Fatalf("%s cache entry = %+v ok=%v, want refreshed new", tc.name, ent, ok)
			}
			if got := CachedLiveCodexBinding(m); got.SessionID != "new" {
				t.Fatalf("CachedLiveCodexBinding after %s = %+v, want new", tc.name, got)
			}
		})
	}
}

func TestCachedLiveCodexBindingDoesNotStoreAcrossBindingChange(t *testing.T) {
	if isolate(t) {
		return
	}
	m, _, oldPath, bound := codexLiveCacheCase(t, "cached-live-crossing")
	now := time.Now()
	setCodexLiveClock(t, &now)
	_ = heldRollout(t, oldPath)
	origHook := codexLiveBindingAfterObserve
	codexLiveBindingAfterObserve = func() {
		// Simulate a concurrent binding.json replacement during observation.
		if err := store.Write(m.ID, "binding.json", bound); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { codexLiveBindingAfterObserve = origHook })
	if got := CachedLiveCodexBindingFor(m, bound); got.SessionID != "old" {
		t.Fatalf("CachedLiveCodexBindingFor = %+v, want old", got)
	}
	codexLiveBindingCache.Lock()
	found := false
	for k := range codexLiveBindingCache.byKey {
		if k.runID == m.ID {
			found = true
		}
	}
	codexLiveBindingCache.Unlock()
	if found {
		t.Fatal("cache stored an entry despite binding stamp changing during observation")
	}
}

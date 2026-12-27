package sessions

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/statefile"
)

// BG123-01: out-of-process purge notifies loomd serve via statefile.TextRewritten.
// A long-lived Index must immediately stop serving pre-purge snapshots, bypass
// the 30s Refresh TTL, drop the default/own index.json, and rebuild cleanly.
func TestTextRewrittenInvalidatesSnapshotRefreshAndRebuilds(t *testing.T) {
	ix, home, cache := newIndex(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	defaultCache := filepath.Join(cacheRoot, "loom", "sessions", "index.json")
	writeFile(t, defaultCache, `{"version":4,"files":{"stale":{"first_prompt":"SECRET_DEFAULT"}}}`)

	sid := "5f0c6a7e-0000-4000-8000-000000000101"
	transcript := filepath.Join(home, ".claude", "projects", "-work", sid+".jsonl")
	writeFile(t, transcript,
		`{"type":"user","sessionId":"`+sid+`","cwd":"/work","timestamp":"2026-10-31T10:00:00Z","message":{"role":"user","content":"SECRET_BEFORE_PURGE"}}`+"\n")
	ctx := t.Context()
	if err := ix.Warm(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, _ := ix.Snapshot(); len(rows) != 1 || rows[0].FirstPrompt != "SECRET_BEFORE_PURGE" {
		t.Fatalf("warm snapshot: %+v", rows)
	}
	cacheFile := filepath.Join(cache, "index.json")
	if b, err := os.ReadFile(cacheFile); err != nil || !bytes.Contains(b, []byte("SECRET_BEFORE_PURGE")) {
		t.Fatalf("initial cache missing prompt: err=%v body=%s", err, b)
	}

	// Simulate an out-of-process purge rewriting the transcript (preserving
	// size and mtime so an unpurged incremental scan would skip it) and firing
	// statefile.TextRewritten().
	info, err := os.Stat(transcript)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, transcript,
		`{"type":"user","sessionId":"`+sid+`","cwd":"/work","timestamp":"2026-10-31T10:00:00Z","message":{"role":"user","content":"CLEAN_AFTER_PURGE__"}}`+"\n")
	if err := os.Chtimes(transcript, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()

	if _, err := os.Stat(defaultCache); !os.IsNotExist(err) {
		t.Fatalf("default cache survived TextRewritten: %v", err)
	}
	// Pre-purge rows must not leak via Snapshot, peek, recent, or SyncNativeTitle.
	if rows, st := ix.Snapshot(); len(rows) != 0 || !st.Updated.IsZero() {
		t.Fatalf("pre-purge Snapshot leaked after TextRewritten: rows=%+v status=%+v", rows, st)
	}
	if _, ok, busy := ix.peek(transcript); ok || busy {
		t.Fatalf("pre-purge peek leaked after TextRewritten: ok=%v busy=%v", ok, busy)
	}
	if recent, busy := ix.recent(time.Time{}); len(recent) != 0 || busy {
		t.Fatalf("pre-purge recent leaked after TextRewritten: recent=%+v busy=%v", recent, busy)
	}
	ix.SyncNativeTitle(ctx, "claude", filepath.Join(home, ".claude"), sid, transcript)
	if rows, _ := ix.Snapshot(); len(rows) != 0 {
		t.Fatalf("SyncNativeTitle republished pre-purge snapshot: %+v", rows)
	}

	// Refresh(ctx, false) within the 30s TTL must NOT short-circuit.
	done := ix.Refresh(ctx, false)
	if done == nil {
		t.Fatal("Refresh within 30s TTL short-circuited after TextRewritten")
	}
	awaitVaultRefresh(t, done)

	rows, _ := ix.Snapshot()
	if len(rows) != 1 || rows[0].FirstPrompt != "CLEAN_AFTER_PURGE__" {
		t.Fatalf("rebuilt snapshot after TextRewritten: %+v", rows)
	}
	if b, err := os.ReadFile(cacheFile); err != nil || bytes.Contains(b, []byte("SECRET_BEFORE_PURGE")) || !bytes.Contains(b, []byte("CLEAN_AFTER_PURGE__")) {
		t.Fatalf("rebuilt cache still holds pre-purge data: err=%v body=%s", err, b)
	}
	// Now that the rebuild succeeded, a fresh Refresh within 30s reuses it.
	if ix.Refresh(ctx, false) != nil {
		t.Fatal("fresh post-purge snapshot unexpectedly triggered another scan")
	}
}

// BG123-01: a purge arriving while scanGated has released ix.mu for scanWork
// must neither write pre-purge entries to index.json nor publish them to the
// vault snapshot; scanGated must discard the stale pass and rebuild cleanly.
func TestConcurrentPurgeDuringScanGatedDoesNotResurrect(t *testing.T) {
	ix, home, cache := newIndex(t)
	projects := filepath.Join(home, ".claude", "projects", "-work")
	secretPath := filepath.Join(projects, "secret.jsonl")
	cleanPath := filepath.Join(projects, "clean.jsonl")
	writeFile(t, secretPath, `{"type":"user","sessionId":"secret","cwd":"/work","message":{"role":"user","content":"SECRET_PROMPT"}}`+"\n")
	writeFile(t, cleanPath, `{"type":"user","sessionId":"clean","cwd":"/work","message":{"role":"user","content":"CLEAN_PROMPT"}}`+"\n")

	ctx := t.Context()
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	// Trigger a real file read on cleanPath during the next scan so we can pause
	// deterministically inside scanWork while prevStates holds secretPath.
	appendFile(t, cleanPath, `{"type":"user","sessionId":"clean","cwd":"/work","message":{"role":"user","content":"CLEAN_TURN_2"}}`+"\n")
	entered, resume := pauseVaultRecord(t, cleanPath)

	done := ix.Refresh(ctx, true)
	if done == nil {
		t.Fatal("forced refresh returned nil")
	}
	awaitVaultRefresh(t, entered)

	// While scanWork is mid-flight, delete the secret transcript and fire
	// TextRewritten (plus remove index.json like the out-of-process purge CLI).
	if err := os.Remove(secretPath); err != nil {
		t.Fatal(err)
	}
	cacheFile := filepath.Join(cache, "index.json")
	_ = os.Remove(cacheFile)
	statefile.TextRewritten()

	// A concurrent reader joining the in-flight refresh must also wait for the
	// post-purge rebuild and never observe SECRET_PROMPT.
	joined := ix.Refresh(ctx, false)
	if joined == nil {
		t.Fatal("concurrent Refresh during purged in-flight scan returned nil")
	}

	resume()
	awaitVaultRefresh(t, done)
	awaitVaultRefresh(t, joined)

	rows, _ := ix.Snapshot()
	if len(rows) != 1 || rows[0].ID != "clean" || rows[0].FirstPrompt != "CLEAN_PROMPT" {
		t.Fatalf("post-purge snapshot resurrected deleted session: %+v", rows)
	}
	b, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatalf("rebuilt cache missing: %v", err)
	}
	if bytes.Contains(b, []byte("SECRET_PROMPT")) || !bytes.Contains(b, []byte("CLEAN_PROMPT")) {
		t.Fatalf("index.json resurrected pre-purge entry: %s", b)
	}
	// Verify vaultScan was not leaked and subsequent scans work normally.
	if ix.Refresh(ctx, false) != nil {
		t.Fatal("vault remained dirty after clean post-purge rebuild")
	}
}

// BG123-01: Delete after a purge (or racing with a purge during moveToTrash)
// must keep the user's transcript delete in trash, drop pre-purge in-memory
// states and cache, and never resurrect purged sessions into index.json.
func TestDeleteAfterOrDuringPurgeDoesNotResurrectIndex(t *testing.T) {
	for _, mode := range []string{"purge-before-delete", "purge-during-delete"} {
		t.Run(mode, func(t *testing.T) {
			ix, home, cache := newIndex(t)
			ix.opts.TrashDir = filepath.Join(t.TempDir(), "trash")
			projects := filepath.Join(home, ".claude", "projects", "-work")
			secretPath := filepath.Join(projects, "secret.jsonl")
			otherPath := filepath.Join(projects, "other.jsonl")
			writeFile(t, secretPath, `{"type":"user","sessionId":"secret","cwd":"/work","message":{"role":"user","content":"SECRET_DATA"}}`+"\n")
			writeFile(t, otherPath, `{"type":"user","sessionId":"other","cwd":"/work","message":{"role":"user","content":"OTHER_DATA"}}`+"\n")

			ctx := t.Context()
			if err := ix.Scan(ctx); err != nil {
				t.Fatal(err)
			}
			rows, _ := ix.Snapshot()
			var otherSource string
			for _, r := range rows {
				if r.ID == "other" {
					otherSource = SessionSource(r)
				}
			}
			if otherSource == "" {
				t.Fatalf("missing other session in %+v", rows)
			}
			cacheFile := filepath.Join(cache, "index.json")

			triggerPurge := func() {
				_ = os.Remove(secretPath)
				_ = os.Remove(cacheFile)
				statefile.TextRewritten()
			}
			if mode == "purge-before-delete" {
				triggerPurge()
			} else {
				realLink := trashLinkRecord
				t.Cleanup(func() { trashLinkRecord = realLink })
				var once sync.Once
				trashLinkRecord = func(source, destination string) error {
					err := realLink(source, destination)
					if err == nil && source == otherPath {
						once.Do(triggerPurge)
					}
					return err
				}
			}

			entry, err := ix.Delete(ctx, "claude", "other", otherSource, nil)
			if err != nil {
				t.Fatalf("Delete failed under %s: %v", mode, err)
			}
			if entry.Token == "" {
				t.Fatal("Delete returned empty trash token")
			}
			if _, err := os.Stat(otherPath); !os.IsNotExist(err) {
				t.Fatalf("deleted transcript was rolled back or survived: %v", err)
			}
			if b, err := os.ReadFile(cacheFile); err == nil {
				t.Fatalf("Delete resurrected index.json after purge: %s", b)
			} else if !os.IsNotExist(err) {
				t.Fatalf("stat cacheFile: %v", err)
			}
			if snap, _ := ix.Snapshot(); len(snap) != 0 {
				t.Fatalf("Delete left pre-purge rows in vaultSnapshot: %+v", snap)
			}
			// A subsequent Refresh rebuilds cleanly and finds neither secret nor other.
			done := ix.Refresh(ctx, false)
			if done == nil {
				t.Fatal("Refresh did not rescan after purged Delete")
			}
			awaitVaultRefresh(t, done)
			if snap, _ := ix.Snapshot(); len(snap) != 0 {
				t.Fatalf("post-purge rebuild found unexpected rows: %+v", snap)
			}
		})
	}
}

// BG123-01: Touch running right after a purge must drop the pre-purge vault
// snapshot and leave the vault cold/dirty so Refresh rebuilds all sessions
// instead of serving pre-purge rows from ix.vaultSnapshot.
func TestTouchAfterPurgeClearsPrePurgeVaultSnapshot(t *testing.T) {
	ix, home, _ := newIndex(t)
	native := filepath.Join(home, ".claude")
	projects := filepath.Join(native, "projects", "-work")
	secretPath := filepath.Join(projects, "secret.jsonl")
	livePath := filepath.Join(projects, "live.jsonl")
	writeFile(t, secretPath, `{"type":"user","sessionId":"secret","cwd":"/work","message":{"role":"user","content":"SECRET_LIVE"}}`+"\n")
	writeFile(t, livePath, `{"type":"user","sessionId":"live","cwd":"/work","message":{"role":"user","content":"LIVE_OK"}}`+"\n")

	ctx := t.Context()
	if err := ix.Warm(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(secretPath); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()

	if _, ok, err := ix.Touch(ctx, "claude", native, livePath); err != nil || !ok {
		t.Fatalf("Touch after purge: ok=%v err=%v", ok, err)
	}
	if rows, st := ix.Snapshot(); len(rows) != 0 || !st.Updated.IsZero() {
		t.Fatalf("Touch left pre-purge Snapshot visible: rows=%+v status=%+v", rows, st)
	}
	done := ix.Refresh(ctx, false)
	if done == nil {
		t.Fatal("Refresh after purged Touch did not trigger rebuild")
	}
	awaitVaultRefresh(t, done)
	rows, _ := ix.Snapshot()
	if len(rows) != 1 || rows[0].ID != "live" || strings.Contains(rows[0].FirstPrompt, "SECRET") {
		t.Fatalf("rebuilt snapshot after purged Touch: %+v", rows)
	}
}

// Race-detector stress test covering concurrent Scan, Refresh, Snapshot, Touch,
// and statefile.TextRewritten without lock-order inversions or data races.
func TestConcurrentScanRefreshSnapshotAndTextRewrittenRace(t *testing.T) {
	ix, home, cache := newIndex(t)
	native := filepath.Join(home, ".claude")
	p := filepath.Join(native, "projects", "-work", "race.jsonl")
	writeFile(t, p, `{"type":"user","sessionId":"race","cwd":"/work","message":{"role":"user","content":"INITIAL"}}`+"\n")

	ctx := t.Context()
	if err := ix.Warm(ctx); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(4)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = ix.Scan(ctx)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if ch := ix.Refresh(ctx, false); ch != nil {
					select {
					case <-ch:
					case <-stop:
						return
					}
				}
				_, _ = ix.Snapshot()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _, _ = ix.Touch(ctx, "claude", native, p)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 12 {
			statefile.TextRewritten()
			time.Sleep(2 * time.Millisecond)
		}
		close(stop)
	}()
	wg.Wait()

	// After churning settles, rewrite the record, notify once more, and verify
	// a final clean rebuild converges with zero pre-purge data.
	writeFile(t, p, `{"type":"user","sessionId":"race","cwd":"/work","message":{"role":"user","content":"FINAL_CLEAN"}}`+"\n")
	statefile.TextRewritten()
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	rows, _ := ix.Snapshot()
	if len(rows) != 1 || rows[0].FirstPrompt != "FINAL_CLEAN" {
		t.Fatalf("final snapshot after race: %+v", rows)
	}
	if b, err := os.ReadFile(filepath.Join(cache, "index.json")); err != nil || bytes.Contains(b, []byte("INITIAL")) || !bytes.Contains(b, []byte("FINAL_CLEAN")) {
		t.Fatalf("final cache after race: err=%v body=%s", err, b)
	}
}

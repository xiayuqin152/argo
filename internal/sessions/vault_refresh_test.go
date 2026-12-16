package sessions

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func pauseVaultRecord(t *testing.T, path string) (<-chan struct{}, func()) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	saved := recordReader
	firstRead := sync.Once{}
	recordReader = func(f *os.File) io.Reader {
		if f.Name() == path {
			firstRead.Do(func() { close(entered) })
			<-release
		}
		return f
	}
	t.Cleanup(func() { recordReader = saved })
	return entered, resume
}

func awaitVaultRefresh(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("scan did not reach its checkpoint")
	}
}

func TestVaultSnapshotAfterRefreshReusesAndBoundsWait(t *testing.T) {
	ix, home, _ := newIndex(t)
	projects := filepath.Join(home, ".claude", "projects", "-work")
	writeFile(t, filepath.Join(projects, "old.jsonl"), `{"type":"user","sessionId":"old","cwd":"/work","message":{"role":"user","content":"old prompt"}}`+"\n")
	ctx := t.Context()
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	newPath := filepath.Join(projects, "new.jsonl")
	writeFile(t, newPath, `{"type":"user","sessionId":"new","cwd":"/work","message":{"role":"user","content":"new prompt"}}`+"\n")
	const budget = 100 * time.Millisecond
	ix.vaultStatus.Updated = time.Now().Add(-28 * time.Second)
	old, err := ix.SnapshotAfterRefresh(ctx, ctx, budget)
	if err != nil || len(old) != 1 || old[0].ID != "old" || ix.SnapshotGeneration() != 2 {
		t.Fatalf("snapshot within TTL: rows=%v err=%v generation=%d", old, err, ix.SnapshotGeneration())
	}

	expiredAt := time.Now().Add(-31 * time.Second)
	ix.vaultStatus.Updated = expiredAt
	entered, resume := pauseVaultRecord(t, newPath)
	scanCtx, stopScan := context.WithCancel(ctx)
	done := ix.Refresh(scanCtx, false)
	defer func() {
		stopScan()
		resume()
		if done != nil {
			awaitVaultRefresh(t, done)
		}
	}()
	if done == nil {
		t.Fatal("expired snapshot did not start a refresh")
	}
	awaitVaultRefresh(t, entered)
	request, cancel := context.WithTimeout(ctx, 2*budget)
	defer cancel()
	start := time.Now()
	stale, err := ix.SnapshotAfterRefresh(request, ctx, budget)
	elapsed := time.Since(start)
	if err != nil || len(stale) != 1 || stale[0].ID != "old" || elapsed < budget {
		t.Fatalf("bounded wait returned in %v: rows=%v err=%v", elapsed, stale, err)
	}
	t.Logf("expired snapshot returned after %v while refresh was paused", elapsed)
	stopScan()
	resume()
	awaitVaultRefresh(t, done)
	if rows, st := ix.Snapshot(); len(rows) != 1 || rows[0].ID != "old" || !st.Updated.Equal(expiredAt) || st.Error != context.Canceled.Error() {
		t.Fatalf("snapshot after refresh cancellation: rows=%v status=%+v", rows, st)
	}
	done = ix.Refresh(ctx, false)
	if done == nil {
		t.Fatal("cancelled refresh needs a retry")
	}
	awaitVaultRefresh(t, done)
	fresh, err := ix.SnapshotAfterRefresh(ctx, ctx, budget)
	if err != nil || len(fresh) != 2 || ix.SnapshotGeneration() != 5 {
		t.Fatalf("refreshed snapshot: rows=%v err=%v generation=%d", fresh, err, ix.SnapshotGeneration())
	}
}

func TestVaultRefreshJoinsDirectScan(t *testing.T) {
	ix, home, _ := newIndex(t)
	path := filepath.Join(home, ".claude", "projects", "-work", "cold.jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"cold","cwd":"/work","message":{"role":"user","content":"cold prompt"}}`+"\n")
	entered, resume := pauseVaultRecord(t, path)
	ctx, cancel := context.WithCancel(t.Context())
	direct := make(chan struct{})
	var scanErr error
	go func() {
		defer close(direct)
		scanErr = ix.Scan(ctx)
	}()
	defer func() {
		cancel()
		resume()
		awaitVaultRefresh(t, direct)
	}()
	awaitVaultRefresh(t, entered)
	done := ix.Refresh(t.Context(), false)
	if done == nil || ix.Refresh(t.Context(), false) != done {
		t.Fatal("ordinary refreshes must join the in-progress direct scan")
	}
	select {
	case <-done:
		t.Fatal("refresh finished while direct scan was paused")
	default:
	}
	cancel()
	resume()
	awaitVaultRefresh(t, direct)
	awaitVaultRefresh(t, done)
	if !errors.Is(scanErr, context.Canceled) {
		t.Fatalf("direct scan error: %v", scanErr)
	}
	rows, err := ix.SnapshotAfterRefresh(t.Context(), t.Context(), 100*time.Millisecond)
	if err != nil || len(rows) != 1 || rows[0].ID != "cold" || ix.SnapshotGeneration() != 3 {
		t.Fatalf("refresh after cold failure: rows=%v err=%v generation=%d", rows, err, ix.SnapshotGeneration())
	}
}

func TestLiveRecordExpiresWarmVaultOnNextRead(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := t.Context()
	if err := ix.Warm(ctx); err != nil {
		t.Fatal(err)
	}
	native := filepath.Join(home, ".claude")
	path := filepath.Join(native, "projects", "-work", "live.jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"live","cwd":"/work","message":{"role":"user","content":"live prompt"}}`+"\n")
	for i := range 2 {
		if _, ok, err := ix.Touch(ctx, "claude", native, path); err != nil || !ok {
			t.Fatalf("touch: ok=%v err=%v", ok, err)
		}
		done := ix.Refresh(ctx, false)
		if i == 1 {
			if done != nil {
				t.Fatal("unchanged touch discarded a healthy snapshot")
			}
			break
		}
		awaitVaultRefresh(t, done)
		if rows, _ := ix.Snapshot(); len(rows) != 1 || rows[0].FirstPrompt != "live prompt" {
			t.Fatalf("new live session within TTL: %+v", rows)
		}
	}
}

func TestNativeTurnDuringScanExpiresOnlyTheNextRead(t *testing.T) {
	ix, home, _ := newIndex(t)
	path := filepath.Join(home, ".claude", "projects", "-work", "active.jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"active","cwd":"/work","message":{"role":"user","content":"active prompt"}}`+"\n")
	entered, resume := pauseVaultRecord(t, path)
	ctx := t.Context()
	done := ix.Refresh(ctx, false)
	defer func() {
		resume()
		awaitVaultRefresh(t, done)
	}()
	awaitVaultRefresh(t, entered)
	ix.InvalidateVault()
	ix.InvalidateVault()
	if ix.Refresh(ctx, false) != done {
		t.Fatal("a turn should not start a parallel scan")
	}
	resume()
	awaitVaultRefresh(t, done)
	if ix.SnapshotGeneration() != 2 {
		t.Fatal("live activity started a second pass without a reader")
	}
	awaitVaultRefresh(t, ix.Refresh(ctx, false))
	if ix.Refresh(ctx, false) != nil {
		t.Fatal("coalesced invalidations expired more than one read")
	}
}

func TestFailedVaultScanPreservesPendingInvalidation(t *testing.T) {
	ix, _, _ := newIndex(t)
	if err := ix.Warm(t.Context()); err != nil {
		t.Fatal(err)
	}
	ix.InvalidateVault()
	ix.beginVaultScan()
	ix.endVaultScan(context.Canceled)
	awaitVaultRefresh(t, ix.Refresh(t.Context(), false))
	if ix.Refresh(t.Context(), false) != nil {
		t.Fatal("a successful retry did not consume the pending invalidation")
	}
}

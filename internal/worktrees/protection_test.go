package worktrees

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNonGitProtectionUsesFingerprintAndSafeBatchBoundary(t *testing.T) {
	f := newFixture(t)
	wt := f.add("clean")
	current := Protection{Reasons: []KeepReason{{Kind: "editor", Label: "1 个未保存的编辑器修改", Items: []KeepItem{{Label: "a.go", Stamp: "v1"}}}}}
	f.protect = func(_ context.Context, paths []string) map[string]Protection {
		out := map[string]Protection{}
		for _, path := range paths {
			out[path] = current
		}
		return out
	}
	listed := entryOf(t, f.listed(t), wt)
	if listed.Safe || !listed.GitSafe || len(listed.KeepReasons) != 1 {
		t.Fatalf("protection must only narrow GitSafe: %+v", listed)
	}
	batch, err := f.service().RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{Paths: []string{wt}}))
	if err != nil || len(batch.Removed) != 0 || len(batch.Failed) != 1 {
		t.Fatalf("safe batch must keep protected worktree: %+v, %v", batch, err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("safe batch deleted protected worktree")
	}

	current.Reasons[0].Items[0].Stamp = "v2"
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: true, IgnoreProtection: true, Fingerprint: listed.Fingerprint, ExpectedHead: listed.Head}); err == nil {
		t.Fatal("old non-Git fingerprint was accepted")
	} else {
		var changed *ChangedSinceConfirm
		if !errors.As(err, &changed) {
			t.Fatalf("want ChangedSinceConfirm, got %v", err)
		}
	}
	fresh := entryOf(t, f.listed(t), wt)
	if fresh.Fingerprint == listed.Fingerprint {
		t.Fatal("non-Git change did not change the fingerprint")
	}
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: true, IgnoreProtection: true, Fingerprint: fresh.Fingerprint, ExpectedHead: fresh.Head}); err != nil {
		t.Fatalf("reviewed current state should be removable: %v", err)
	}
}

func TestForceDoesNotCoverNonGitKeepReasons(t *testing.T) {
	f := newFixture(t)
	wt := f.add("clean")
	current := Protection{Reasons: []KeepReason{{Kind: "review", Label: "1 条未发送的审阅评论", Stamp: "c1"}}}
	f.protect = func(_ context.Context, paths []string) map[string]Protection {
		out := map[string]Protection{}
		for _, path := range paths {
			out[path] = current
		}
		return out
	}
	listed := entryOf(t, f.listed(t), wt)
	// force + the confirmed fingerprint is the page's Git-side confirmation;
	// the non-Git reasons it listed still need their own acceptance.
	_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: true, Fingerprint: listed.Fingerprint, ExpectedHead: listed.Head})
	var force *ForceRequired
	if !errors.As(err, &force) {
		t.Fatalf("force covered non-Git keep reasons: %v", err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("protected worktree was removed: %v", err)
	}
	// With the Git side already safe, the explicit non-Git acceptance alone
	// is enough.
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, IgnoreProtection: true}); err != nil {
		t.Fatalf("--ignore-protection removal: %v", err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
}

func TestProtectionChangeDuringArchiveKeepsWorktree(t *testing.T) {
	f := newFixture(t)
	wt := f.add("clean")
	current := Protection{}
	f.protect = func(_ context.Context, paths []string) map[string]Protection {
		out := map[string]Protection{}
		for _, path := range paths {
			out[path] = current
		}
		return out
	}
	listed := entryOf(t, f.listed(t), wt)
	f.hook = func(context.Context, BeforeRemoveRequest) error {
		current = Protection{Reasons: []KeepReason{{Kind: "review", Label: "1 条未解决审阅评论", Stamp: "new"}}}
		return nil
	}
	_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: true, Fingerprint: listed.Fingerprint, ExpectedHead: listed.Head})
	var changed *ChangedSinceConfirm
	if !errors.As(err, &changed) {
		t.Fatalf("comment created during archive must refuse removal: %v", err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("worktree was removed after a new comment")
	}
}

func TestBatchExpectedHeadRecheckKeepsMovedBranch(t *testing.T) {
	f := newFixture(t)
	moved := f.add("moved")
	clean := f.add("clean")
	options := f.withHeads(BatchOptions{Paths: []string{moved, clean}})
	f.commit("moved", "new.txt", "new head\n")
	batch, err := f.service().RemoveSafe(context.Background(), f.project.ID, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Removed) != 1 || batch.Removed[0].Path != clean || len(batch.Failed) != 1 {
		t.Fatalf("batch: %+v", batch)
	}
	failed := batch.Failed[0]
	if failed.Path != moved || failed.Code != "worktree_changed" || !strings.Contains(failed.Error, "HEAD 已变化") {
		t.Fatalf("moved HEAD failure: %+v", failed)
	}
	if _, err := os.Stat(moved); err != nil {
		t.Fatal("moved HEAD was deleted")
	}
	if _, err := os.Stat(clean); !os.IsNotExist(err) {
		t.Fatal("unchanged clean worktree was not deleted")
	}

	missing := BatchOptions{Paths: []string{moved}}
	if _, err := f.service().RemoveSafe(context.Background(), f.project.ID, missing); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing expectedHead must refuse the whole batch: %v", err)
	}
}

func TestLookupDoesNotReadProtectionForArbitraryPaths(t *testing.T) {
	f := newFixture(t)
	called := false
	f.protect = func(_ context.Context, paths []string) map[string]Protection {
		called = true
		return map[string]Protection{}
	}
	_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: filepath.Join(f.wts, "not-registered"), Force: true})
	if !errors.Is(err, ErrNotWorktree) {
		t.Fatalf("arbitrary path: %v", err)
	}
	if called {
		t.Fatal("protection providers ran before the path was proven to be a worktree")
	}
}

func TestAdoptedAndUnreadableProtectionNeverForceDelete(t *testing.T) {
	f := newFixture(t)
	adopted := f.add("tasked")
	f.task("adopted", "done", adopted)
	meta := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "adopted", "meta.json")
	var doc map[string]any
	b, err := os.ReadFile(meta)
	if err != nil || json.Unmarshal(b, &doc) != nil {
		t.Fatalf("read task meta: %v", err)
	}
	doc["worktree"].(map[string]any)["adopted"] = true
	b, _ = json.Marshal(doc)
	if err := os.WriteFile(meta, b, 0600); err != nil {
		t.Fatal(err)
	}
	listed := entryOf(t, f.listed(t), adopted)
	if listed.Safe || listed.GitSafe || !listed.Adopted {
		t.Fatalf("adopted entry: %+v", listed)
	}
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: adopted, Force: true, Fingerprint: listed.Fingerprint, ExpectedHead: listed.Head}); !errors.Is(err, ErrAdopted) {
		t.Fatalf("adopted force delete: %v", err)
	}

	f.protect = func(_ context.Context, paths []string) map[string]Protection {
		out := map[string]Protection{}
		for _, path := range paths {
			out[path] = Protection{Error: "editor disconnected"}
		}
		return out
	}
	unreadable := entryOf(t, f.listed(t), adopted)
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: unreadable.Path, Force: true, Fingerprint: unreadable.Fingerprint, ExpectedHead: unreadable.Head}); !errors.Is(err, ErrAdopted) {
		t.Fatalf("adopted remains the primary refusal: %v", err)
	}
	plain := f.add("plain")
	unreadable = entryOf(t, f.listed(t), plain)
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: plain, Force: true, Fingerprint: unreadable.Fingerprint, ExpectedHead: unreadable.Head}); !errors.Is(err, ErrProtection) {
		t.Fatalf("unreadable protection force delete: %v", err)
	}
}

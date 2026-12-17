package sessions

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
)

// A native home reached through a symlink alias must be indexed once. Two
// spellings used to put the same transcript into states twice: the published
// list still collapsed the rows by engine+id, but Delete matched two records
// and refused, so the page offered a delete it could never perform and the
// scan counted the session twice.
func TestAliasHomeIndexedOnceAndDeletable(t *testing.T) {
	ix, home, _ := newIndex(t)
	alias := filepath.Join(filepath.Dir(home), "alias") // HOME may be /home -> /srv/data/home
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	id := "alias-dup-session"
	path := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"alias prompt"}}`+"\n")
	// A profile native_home declared through the alias: the same .claude
	// directory as the default home, spelled differently.
	ix.AddHome("claude", filepath.Join(alias, ".claude"))
	canonical, err := filepath.EvalSymlinks(filepath.Join(home, ".claude"))
	if err != nil {
		t.Fatal(err)
	}
	if claude, _ := ix.Homes(); len(claude) != 1 || claude[0] != canonical {
		t.Fatalf("homes = %v, want the one canonical %s", claude, canonical)
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := ix.Snapshot()
	if len(list) != 1 || list[0].ID != id {
		t.Fatalf("snapshot = %+v", list)
	}
	indexed := 0
	for _, st := range ix.states {
		if st.ID == id {
			indexed++
		}
	}
	if indexed != 1 {
		t.Fatalf("the same transcript is indexed %d times", indexed)
	}
	if _, err := ix.Delete(context.Background(), "claude", id, SessionSource(list[0]), nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("transcript survives the delete: %v", err)
	}
	if list, _ := ix.Snapshot(); len(list) != 0 {
		t.Fatalf("deleted session stays listed: %+v", list)
	}
	// Both spellings still matter after they stop naming the same home.
	next, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(next, alias+".next"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(alias+".next", alias); err != nil {
		t.Fatal(err)
	}
	if claude, _ := ix.Homes(); len(claude) != 2 || claude[0] != canonical || claude[1] != filepath.Join(next, ".claude") {
		t.Fatalf("retargeted profile lost a home: %v", claude)
	}
}

func TestTranscriptAliasIsNotDiscovered(t *testing.T) {
	ix, _, _ := newIndex(t)
	claude, codex := ix.Homes()
	paths := map[string]string{
		"claude": filepath.Join(claude[0], "projects", "-work", "alias-session.jsonl"),
		"codex":  filepath.Join(codex[0], "sessions", "rollout-real.jsonl"),
	}
	writeFile(t, paths["claude"], `{"type":"user","sessionId":"alias-session","message":{"content":"alias prompt"}}`+"\n")
	writeFile(t, paths["codex"], `{"type":"session_meta","payload":{"id":"codex-session","cwd":"/work","source":"cli"}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"alias prompt"}]}}`+"\n")
	for _, path := range paths {
		if err := os.Symlink(filepath.Base(path), filepath.Join(filepath.Dir(path), "linked.jsonl")); err != nil {
			t.Fatal(err)
		}
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, status := ix.Snapshot()
	if len(rows) != len(paths) || status.Total != len(paths) {
		t.Fatalf("transcript alias was discovered: rows=%d total=%d", len(rows), status.Total)
	}
	for _, row := range rows {
		if row.Transcript != paths[row.Engine] {
			t.Fatalf("indexed alias %q", row.Transcript)
		}
	}
}

func TestSetProfileHomesWarmReuseAndSymlinkMigration(t *testing.T) {
	ix, home, _ := newIndex(t)
	defaultClaude := filepath.Join(home, ".claude")
	if err := os.MkdirAll(defaultClaude, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(filepath.Dir(home), "claude-alias")
	if err := os.Symlink(defaultClaude, alias); err != nil {
		t.Fatal(err)
	}
	// Declaring a profile or symlink spelling of the already-scanned default
	// home keeps the warm snapshot without requesting a rescan.
	for _, nativeHome := range []string{defaultClaude, alias} {
		hs := ix.SetProfileHomes([]model.Profile{{Engine: "claude", NativeHome: nativeHome}}, []string{"HOME=" + home})
		if hs.Changed {
			t.Fatalf("same physical home %q reported Changed=true", nativeHome)
		}
		ix.vaultMu.Lock()
		dirty := ix.vaultDirty
		ix.vaultMu.Unlock()
		if dirty {
			t.Fatalf("same physical home %q dirtied warm vault", nativeHome)
		}
	}
	// Retargeting the symlink without changing the profile string must detect
	// the new physical home and mark the vault dirty.
	other := filepath.Join(t.TempDir(), "other-claude")
	writeFile(t, filepath.Join(other, "projects", "-work", "migrated.jsonl"),
		`{"type":"user","sessionId":"migrated","cwd":"/work","message":{"role":"user","content":"hello"}}`+"\n")
	if err := os.Symlink(other, alias+".next"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(alias+".next", alias); err != nil {
		t.Fatal(err)
	}
	hs := ix.SetProfileHomes([]model.Profile{{Engine: "claude", NativeHome: alias}}, []string{"HOME=" + home})
	if !hs.Changed {
		t.Fatal("moved symlink did not report Changed=true")
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap, _ := ix.Snapshot()
	if len(snap) != 1 || snap[0].ID != "migrated" {
		t.Fatalf("migrated snapshot = %+v", snap)
	}
	// Removing the profile drops its rows via HomeSet.Filter even before rescan.
	withdrawn := ix.SetProfileHomes(nil, []string{"HOME=" + home})
	if !withdrawn.Changed {
		t.Fatal("removed profile did not report Changed=true")
	}
	if kept := withdrawn.Filter(snap); len(kept) != 0 {
		t.Fatalf("withdrawn profile survived Filter: %+v", kept)
	}
	// Joining an in-flight scan with unchanged homes does not poison vaultDirty;
	// changing homes mid-scan does.
	ix.mu.Lock()
	ix.beginVaultScan()
	ix.scanningClaude, ix.scanningCodex = ix.homes()
	ix.mu.Unlock()
	ix.SetProfileHomes(nil, []string{"HOME=" + home})
	ix.vaultMu.Lock()
	unchangedDirty := ix.vaultDirty
	ix.vaultMu.Unlock()
	if unchangedDirty {
		t.Fatal("joining an unchanged in-flight scan set vaultDirty")
	}
	ix.SetProfileHomes([]model.Profile{{Engine: "claude", NativeHome: other}}, []string{"HOME=" + home})
	ix.vaultMu.Lock()
	changedDirty := ix.vaultDirty
	ix.vaultMu.Unlock()
	ix.mu.Lock()
	ix.scanningClaude, ix.scanningCodex = nil, nil
	ix.endVaultScan(nil)
	ix.mu.Unlock()
	if !changedDirty {
		t.Fatal("changing homes mid-scan did not set vaultDirty")
	}
}

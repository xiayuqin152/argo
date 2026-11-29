package sessions

import (
	"context"
	"os"
	"path/filepath"
	"testing"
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
}

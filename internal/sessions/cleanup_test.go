package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlannedDeleteFingerprintAndGeneration(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "planned-fingerprint"
	path := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"reviewed prompt"}}`+"\n")
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, before := ix.Snapshot()
	if before.Generation == 0 || len(list) != 1 {
		t.Fatalf("initial snapshot: %+v %+v", list, before)
	}
	fp, err := InspectRecord(list[0])
	if err != nil || fp.Path != path || fp.Size == 0 || fp.Head == "" || fp.ModTime.IsZero() {
		t.Fatalf("fingerprint: %+v, %v", fp, err)
	}
	appendFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"written after review"}}`+"\n")
	if _, err := ix.DeletePlanned(context.Background(), "claude", id, fp, nil); !errors.Is(err, ErrRecordChanged) {
		t.Fatalf("changed planned record: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !strings.Contains(string(got), "written after review") {
		t.Fatalf("changed record moved or truncated: %q, %v", got, err)
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, changed := ix.Snapshot()
	if changed.Generation <= before.Generation {
		t.Fatalf("generation did not advance: %d -> %d", before.Generation, changed.Generation)
	}
	if _, err := ix.DeletePlanned(context.Background(), "claude", id, fp, nil); !errors.Is(err, ErrRecordChanged) {
		t.Fatalf("stale fingerprint after rescan: %v", err)
	}
	fp, err = InspectRecord(list[0])
	if err != nil {
		t.Fatal(err)
	}
	guardCalls := 0
	guard := func() (func(), error) { guardCalls++; return func() {}, nil }
	entry, err := ix.DeletePlanned(context.Background(), "claude", id, fp, guard)
	if err != nil || entry.Token == "" || guardCalls != 1 {
		t.Fatalf("reviewed delete: %+v, %v, guard=%d", entry, err, guardCalls)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("planned record still present: %v", err)
	}
	_, deleted := ix.Snapshot()
	if deleted.Generation <= changed.Generation {
		t.Fatalf("delete did not publish generation: %d -> %d", changed.Generation, deleted.Generation)
	}
}

func TestPlannedDeleteFreshReviewWithoutRescan(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "planned-fresh-review"
	path := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"first review"}}`+"\n")
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := ix.Snapshot()
	appendFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"second review"}}`+"\n")
	fp, err := InspectRecord(list[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.DeletePlanned(context.Background(), "claude", id, fp, nil); err != nil {
		t.Fatalf("fresh fingerprint was rejected by the stale index: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh reviewed record still present: %v", err)
	}
}

func TestSearchIdentitiesOnlyReturnsAllWithoutSnippets(t *testing.T) {
	ix, home, _ := newIndex(t)
	const count = 205
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("cleanup-search-%03d", i)
		path := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
		writeFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"cleanup needle"}}`+"\n")
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	result, err := ix.Search(context.Background(), SearchOptions{Query: "cleanup needle", RG: searchRG(t), Cached: true, IdentitiesOnly: true, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total != count || len(result.Sessions) != count || result.NextOffset != 0 {
		t.Fatalf("identity search: total=%d rows=%d next=%d", result.Total, len(result.Sessions), result.NextOffset)
	}
	for _, hit := range result.Sessions {
		if len(hit.Matches) != 0 {
			t.Fatalf("identity search built snippets: %+v", hit.Matches)
		}
	}
	page, err := ix.Search(context.Background(), SearchOptions{Query: "cleanup needle", RG: searchRG(t), Cached: true, Limit: 3})
	if err != nil || page.Total != count || len(page.Sessions) != 3 || len(page.Sessions[0].Matches) == 0 || page.NextOffset != 3 {
		t.Fatalf("ordinary search changed: %+v, %v", page, err)
	}
}

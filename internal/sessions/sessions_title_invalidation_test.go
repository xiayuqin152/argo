package sessions

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCodexNativeTitleIndexDeleteRecreateInvalidatesCache(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	codexHome := filepath.Join(home, ".codex")
	id := "0199aaaa-0000-7000-8000-0000000000d1"
	path := filepath.Join(codexHome, "sessions", "2026", "12", "12", "rollout-"+id+".jsonl")
	writeFile(t, path, ""+
		`{"type":"session_meta","timestamp":"2026-12-12T10:00:00Z","payload":{"id":"`+id+`","cwd":"/work","source":"cli"}}`+"\n"+
		`{"type":"response_item","timestamp":"2026-12-12T10:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"首条提示"}]}}`+"\n")
	indexPath := filepath.Join(codexHome, "session_index.jsonl")
	writeFile(t, indexPath, `{"id":"`+id+`","thread_name":"旧标题"}`+"\n")

	assertTitle := func(wantNative, wantTitle string) {
		t.Helper()
		list, err := ix.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 {
			t.Fatalf("rows = %+v, want one Codex session", list)
		}
		if list[0].NativeTitle != wantNative || list[0].Title != wantTitle {
			t.Fatalf("native title = %q, title = %q; want %q, %q", list[0].NativeTitle, list[0].Title, wantNative, wantTitle)
		}
	}
	assertTitle("旧标题", "旧标题")
	oldInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(indexPath); err != nil {
		t.Fatal(err)
	}
	assertTitle("", "首条提示")

	// Recreate with the old size and mtime. The scan that observed the deletion
	// must have invalidated the title cache, so this is not an unchanged file.
	writeFile(t, indexPath, `{"id":"`+id+`","thread_name":"新标题"}`+"\n")
	if err := os.Chtimes(indexPath, oldInfo.ModTime(), oldInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	newInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if newInfo.Size() != oldInfo.Size() || !newInfo.ModTime().Equal(oldInfo.ModTime()) {
		t.Fatalf("fixture must preserve size and mtime: old=%+v new=%+v", oldInfo, newInfo)
	}
	assertTitle("新标题", "新标题")
}

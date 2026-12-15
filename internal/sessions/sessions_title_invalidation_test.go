package sessions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexNativeTitleIndexDeleteRecreateInvalidatesCache(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	codexHome := filepath.Join(home, ".codex")
	id := "0199aaaa-0000-7000-8000-0000000000d1"
	path := filepath.Join(codexHome, "sessions", "2026", "12", "12", "rollout-"+id+".jsonl")
	rollout := `{"type":"session_meta","timestamp":"2026-12-12T10:00:00Z","payload":{"id":"` + id + `","cwd":"/work","source":"cli"}}` + "\n" +
		`{"type":"response_item","timestamp":"2026-12-12T10:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"首条提示"}]}}` + "\n"
	writeFile(t, path, rollout)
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

	// An atomic replacement has no intervening scan that can notice a
	// missing file. Both a live touch and the library must see the new title.
	tmp := indexPath + ".tmp"
	writeFile(t, tmp, `{"id":"`+id+`","thread_name":"再改名"}`+"\n")
	if err := os.Chtimes(tmp, newInfo.ModTime(), newInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, indexPath); err != nil {
		t.Fatal(err)
	}
	if row, ok, err := ix.Touch(ctx, "codex", codexHome, path); err != nil || !ok || row.NativeTitle != "再改名" {
		t.Errorf("atomic title replacement: native title = %q, ok=%v err=%v", row.NativeTitle, ok, err)
	}
	assertTitle("再改名", "再改名")

	// A failed read is not a title removal. Retry the same index on the
	// next observation without changing its size or modification time.
	t.Run("unreadable replacement", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs ordinary file permission checks")
		}
		writeFile(t, tmp, `{"id":"`+id+`","thread_name":"权限恢复"}`+"\n")
		if err := os.Chmod(tmp, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, indexPath); err != nil {
			t.Fatal(err)
		}
		ix.SyncNativeTitle(ctx, "codex", codexHome, id, path)
		writeFile(t, path, strings.Replace(rollout, "首条提示", "改写提示", 1))
		if row, ok, err := ix.Touch(ctx, "codex", codexHome, path); err != nil || !ok || row.NativeTitle != "再改名" || row.FirstPrompt != "改写提示" {
			t.Errorf("reindex with unreadable titles: title=%q prompt=%q ok=%v err=%v", row.NativeTitle, row.FirstPrompt, ok, err)
		}
		if err := os.Chmod(indexPath, 0600); err != nil {
			t.Fatal(err)
		}
		if row, ok, err := ix.Touch(ctx, "codex", codexHome, path); err != nil || !ok || row.NativeTitle != "权限恢复" {
			t.Errorf("title read not retried: %q, ok=%v err=%v", row.NativeTitle, ok, err)
		}
	})

	// Preserve the file reader's handling of malformed rows, long rows
	// and an unterminated last override.
	writeFile(t, indexPath, `{"id":"`+id+`","thread_name":"first"}`+"\ninvalid\n"+
		`{"id":"`+id+`","extra":"`+strings.Repeat("x", 70<<10)+`","thread_name":"last"}`)
	assertTitle("last", "last")
}

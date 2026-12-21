package sessions

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func longBoundedChatRecord(t testing.TB, withEdit bool) []byte {
	t.Helper()
	blocks := make([]any, 900)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "text", "text": "synthetic chat block"}
	}
	blocks[750] = map[string]any{"type": "image", "source": map[string]any{
		"type": "base64", "media_type": "image/png", "data": base64.StdEncoding.EncodeToString(makeSessionsTestPNG(t, 1024, 576, true)),
	}}
	if withEdit {
		blocks[751] = map[string]any{"type": "tool_use", "name": "MultiEdit", "id": "edit", "input": map[string]any{
			"file_path": "example.txt", "edits": []any{map[string]any{"old_string": "before", "new_string": "after"}},
		}}
	}
	line, err := json.Marshal(map[string]any{
		"type": "user", "uuid": "long", "message": map[string]any{"role": "user", "content": blocks},
	})
	if err != nil {
		t.Fatal(err)
	}
	return append(line, '\n')
}

func writeLongBoundedChat(t testing.TB, withEdit bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "long.jsonl")
	if err := os.WriteFile(path, longBoundedChatRecord(t, withEdit), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func offPageToolRecord(n int) string {
	const tag = "<div>&</div>"
	return `{"type":"user","uuid":"tools","message":{"content":[{"type":"tool_result","tool_use_id":"call","is_error":true,"content":"` +
		strings.Repeat(tag, n/len(tag)) + `"}` + strings.Repeat(`,{"type":"text","text":"caption"}`, 620) + "]}}\n"
}

func BenchmarkBoundedChatOffPageTool(b *testing.B) {
	line := []byte(offPageToolRecord(5 << 20))
	paths := []string{filepath.Join(b.TempDir(), "a.jsonl"), filepath.Join(b.TempDir(), "b.jsonl")}
	for _, path := range paths {
		if err := os.WriteFile(path, line, 0600); err != nil {
			b.Fatal(err)
		}
	}
	for _, name := range []string{"Cold", "Warm"} {
		b.Run(name, func(b *testing.B) {
			read := func(path string) {
				p, err := ReadBoundedChatPage(b.Context(), "claude", path, "", "before", boundedIdentity())
				if err != nil || p.Start != "0:321" || len(p.Items) != pageSteps || p.Items[0].ID != "tools:321" {
					b.Fatalf("tail %s with %d items: %v", p.Start, len(p.Items), err)
				}
			}
			read(paths[0])
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if name == "Cold" {
					i = 1 - i
				}
				read(paths[i])
			}
		})
	}
}

func TestBoundedChatOffPageTool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tools.jsonl")
	// The native record fits, but retaining the tool plus the block index would not.
	writeFile(t, path, "\n"+offPageToolRecord(maxRecord-(32<<10)))
	tail := boundedPage(t, "claude", path, "", "before")
	if tail.Size > maxRecord || tail.Start != "1:321" || len(tail.Items) != pageSteps {
		t.Fatalf("unexpected tail %s with %d items, size %d", tail.Start, len(tail.Items), tail.Size)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	again := boundedPage(t, "claude", path, "", "before")
	runtime.ReadMemStats(&after)
	if !reflect.DeepEqual(again, tail) || after.TotalAlloc-before.TotalAlloc >= maxRecord {
		t.Fatalf("reread tail %s allocated %d bytes", again.Start, after.TotalAlloc-before.TotalAlloc)
	}
	t.Logf("reread tail allocated %d bytes", after.TotalAlloc-before.TotalAlloc)
	first := boundedPage(t, "claude", path, "1:0", "after")
	if len(first.Items) == 0 {
		t.Fatal("missing tool result")
	}
	result := first.Items[0]
	if result.ID != "tools:0" || result.Type != "result" || result.Call != "call" || !result.Failed || !result.Truncated || !strings.HasPrefix(result.Text, "<div>&</div>") {
		t.Fatalf("tool result id=%q call=%q failed=%v truncated=%v", result.ID, result.Call, result.Failed, result.Truncated)
	}
}

func TestBoundedChatCachedToolRanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tools.jsonl")
	// Native positions include filtered entries. Use the last matching key,
	// even with escapes or JSON punctuation in nested strings.
	line := ` {"type":"user","uuid":"u","pad":"` + strings.Repeat("x", pageChunk) + `","message":{"content":[]},` +
		`"m\u0065ssage" : {"content":null, "con\u0074ent" : [null, {"type":"text","text":""}, ` +
		`{"type":"tool_use","id":"c","name":"Read","input":{"path":"a\",]}","nested":[1,{}]}}, false, ` +
		`{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":"ok"}]} ]}}` + "\r\n"
	writeFile(t, path, "\n"+line)
	cold := boundedPage(t, "claude", path, "", "before")
	warm := boundedPage(t, "claude", path, "1:0", "after")
	if len(cold.Items) != 2 || cold.Items[0].ID != "u:2" || cold.Items[1].ID != "u:4" || cold.Items[1].Text != "ok" || !reflect.DeepEqual(warm.Items, cold.Items) {
		t.Fatalf("cold=%+v warm=%+v", cold.Items, warm.Items)
	}
}

func BenchmarkBoundedChatLongRecord(b *testing.B) {
	ctx := context.Background()
	path := writeLongBoundedChat(b, false)
	other := writeLongBoundedChat(b, false)
	read := func(b *testing.B, path, cursor, direction string) BoundedChatPage {
		b.Helper()
		page, err := ReadBoundedChatPage(ctx, "claude", path, cursor, direction, boundedIdentity())
		if err != nil {
			b.Fatal(err)
		}
		return page
	}
	tail := read(b, path, "", "before")
	if !slices.ContainsFunc(tail.Items, func(item BoundedChatItem) bool { return len(item.Images) > 0 }) {
		b.Fatal("fixture image did not project")
	}
	b.Run("ColdOpen", func(b *testing.B) {
		paths := [2]string{path, other}
		read(b, path, "", "before")
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			i = 1 - i
			read(b, paths[i], "", "before")
		}
	})
	b.Run("Open", func(b *testing.B) {
		read(b, path, "", "before")
		b.ReportAllocs()
		for b.Loop() {
			read(b, path, "", "before")
		}
	})
	b.Run("RoundTrip", func(b *testing.B) {
		tail := read(b, path, "", "before")
		b.ReportAllocs()
		for b.Loop() {
			older := read(b, path, tail.Start, "before")
			read(b, path, older.End, "after")
		}
	})
	b.Run("AppendReopen", func(b *testing.B) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			b.Fatal(err)
		}
		defer f.Close()
		read(b, path, "", "before")
		b.ReportAllocs()
		for b.Loop() {
			if _, err := f.WriteString(`{"type":"progress"}` + "\n"); err != nil {
				b.Fatal(err)
			}
			if got := read(b, path, "", "before"); len(got.Items) != pageSteps {
				b.Fatalf("reopened %d items", len(got.Items))
			}
		}
	})
}

func TestBoundedChatLongRecordRepeatedPages(t *testing.T) {
	path := writeLongBoundedChat(t, true)
	tail := boundedPage(t, "claude", path, "", "before")
	if len(tail.Items) != 300 || tail.Start != "0:600" || !tail.Older || tail.Newer {
		t.Fatalf("unexpected tail span %s to %s with %d items", tail.Start, tail.End, len(tail.Items))
	}
	image := tail.Items[150]
	if image.Cursor != "0:750" || len(image.Images) != 1 || image.Images[0].Type != "image/png" {
		t.Fatalf("unexpected image projection at %s: %v", image.Cursor, image.Images)
	}
	edit := tail.Items[151]
	if edit.Name != "MultiEdit" || !strings.Contains(edit.Diff, "-before\n+after") || strings.Count(edit.Text, "file_path") != 1 {
		t.Fatalf("unexpected MultiEdit projection: %+v", edit)
	}
	t.Run("concurrent reads", func(t *testing.T) {
		for range 4 {
			t.Run("round trip", func(t *testing.T) {
				t.Parallel()
				older := boundedPage(t, "claude", path, tail.Start, "before")
				if len(older.Items) != 300 || older.Start != "0:300" || older.End != tail.Start {
					t.Fatalf("unexpected older span %s to %s with %d items", older.Start, older.End, len(older.Items))
				}
				again := boundedPage(t, "claude", path, older.End, "after")
				if !reflect.DeepEqual(again, tail) {
					t.Fatal("forward page changed after reading the previous page")
				}
			})
		}
	})
}

func TestBoundedChatLongRecordSnapshotChanges(t *testing.T) {
	path := writeLongBoundedChat(t, true)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	line, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		p := boundedPage(t, "claude", path, "", "before")
		if len(p.Items) != 300 || p.Items[0].Text != want {
			t.Fatalf("unexpected page with %d items, want first text %q", len(p.Items), want)
		}
	}
	check("synthetic chat block")

	// Rewrite in place at the same length and restore mtime.
	edited := bytes.ReplaceAll(line, []byte("synthetic chat block"), []byte("rewritten chat block"))
	if len(edited) != len(line) {
		t.Fatal("fixture edit changed the record size")
	}
	if err := os.WriteFile(path, edited, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	check("rewritten chat block")

	// Replace the inode at the same path, again with the original size and mtime.
	replacement := filepath.Join(filepath.Dir(path), "replacement.jsonl")
	if err := os.WriteFile(replacement, line, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	check("synthetic chat block")
}

func TestBoundedChatSameFileAppendAndReread(t *testing.T) {
	path := filepath.Join(t.TempDir(), "growing.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Keep the cached record at a real non-zero offset, beyond the size
	// of a scan window. Only this record should need revalidation.
	pad := `{"type":"progress","data":"` + strings.Repeat("p", 1<<20) + "\"}\n"
	var start int64
	for start < pageScanBytes {
		n, err := f.WriteString(pad)
		if err != nil {
			t.Fatal(err)
		}
		start += int64(n)
	}
	line := longBoundedChatRecord(t, true)
	if _, err := f.Write(line); err != nil {
		t.Fatal(err)
	}
	first := boundedPage(t, "claude", path, "", "before")
	if len(first.Items) != pageSteps || first.Items[0].Offset != start || first.Size != start+int64(len(line)) {
		t.Fatalf("initial tail: size=%d offset=%d count=%d", first.Size, start, len(first.Items))
	}
	const next = `{"type":"assistant","uuid":"next","message":{"content":"new answer"}}`
	appendFile(t, path, next)
	if poll := boundedPage(t, "claude", path, first.End, "after"); len(poll.Items) != 0 || poll.Size != first.Size {
		t.Fatal("incomplete append visible")
	}
	appendFile(t, path, "\n")
	poll := boundedPage(t, "claude", path, first.End, "after")
	if len(poll.Items) != 1 || poll.Items[0].Text != "new answer" || poll.Items[0].Offset != first.Size {
		t.Fatalf("append poll = %+v", poll)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	again := boundedPage(t, "claude", path, "", "before")
	runtime.ReadMemStats(&after)
	if len(again.Items) != pageSteps || !reflect.DeepEqual(again.Items[:pageSteps-1], first.Items[1:]) || again.Items[pageSteps-1].ID != "next" {
		t.Fatal("reopened tail did not connect the previous blocks to the new record")
	}
	// The old image alone is over 3 MiB. Reopening must not materialize it again.
	if n := after.TotalAlloc - before.TotalAlloc; n >= 3<<20 {
		t.Errorf("append reread allocated %d bytes for a one-line append", n)
	} else {
		t.Logf("append reread allocated %d bytes", n)
	}
	runtime.ReadMemStats(&before)
	reread := boundedPage(t, "claude", path, "", "before")
	runtime.ReadMemStats(&after)
	if !reflect.DeepEqual(reread, again) {
		t.Fatal("unchanged reopened tail changed")
	}
	if n := after.TotalAlloc - before.TotalAlloc; n >= 3<<20 {
		t.Errorf("unchanged reread allocated %d bytes", n)
	} else {
		t.Logf("file size %d, unchanged reread allocated %d bytes", again.Size, n)
	}
	// Growth alone does not prove an append. Replace text in the cached
	// record and extend the same inode before the next open.
	line = bytes.ReplaceAll(line, []byte("synthetic chat block"), []byte("rewritten chat block"))
	if _, err := f.WriteAt(line, start); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, "\n")
	if got := boundedPage(t, "claude", path, "", "before"); len(got.Items) != pageSteps || got.Items[0].Text != "rewritten chat block" {
		t.Fatal("same-inode rewrite plus growth reused the old record")
	}
	if _, err := f.WriteAt([]byte(" "), start-1); err != nil {
		t.Fatal(err)
	}
	if got := boundedPage(t, "claude", path, "", "before"); len(got.Items) != 1 || got.Items[0].ID != "next" {
		t.Fatal("removing the newline before a cached record left its old blocks visible")
	}

	// Keep growing the same file. Each new record has a 2 MiB block just
	// before the visible page. Keeping old indices would pin all 12 MiB.
	if _, err := f.WriteAt([]byte("\n"), start-1); err != nil {
		t.Fatal(err)
	}
	heap := chatHeapAfterGC()
	size := again.Size + 1
	for i := range 6 {
		text := fmt.Sprintf("append-%d", i)
		record := `{"type":"assistant","message":{"content":[{"type":"text","text":"` +
			strings.Repeat(text, (2<<20)/len(text)) + `"}` +
			strings.Repeat(`,{"type":"text","text":"`+text+`"}`, pageSteps) + "]}}\n"
		appendFile(t, path, record)
		for range 2 {
			p := boundedPage(t, "claude", path, "", "before")
			if len(p.Items) != pageSteps || p.Items[0].Offset != size || p.Items[0].Text != text || p.Size != size+int64(len(record)) {
				t.Fatalf("append %d: size=%d start=%s items=%d", i, p.Size, p.Start, len(p.Items))
			}
		}
		size += int64(len(record))
	}
	delta := chatHeapAfterGC() - heap
	t.Logf("six more records, file size %d, post-GC heap delta=%d bytes", size, delta)
	if delta > maxRecord {
		t.Fatalf("old records retained after append: heap grew %d bytes", delta)
	}
}

func chatHeapAfterGC() int64 {
	// Collect the previous generation of sync.Pool scratch as well.
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

func TestBoundedChatCacheRecordLimit(t *testing.T) {
	// Only the first of these two records fits the cache. Both remain
	// readable, and polling the second must leave the first one reusable.
	path := filepath.Join(t.TempDir(), "limit.jsonl")
	line := func(id string, n int) string {
		prefix := `{"type":"user","uuid":"` + id + `","message":{"content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]},"pad":"`
		const suffix = `"}` + "\n"
		return prefix + strings.Repeat("x", n-len(prefix)-len(suffix)) + suffix
	}
	writeFile(t, path, line("at", maxRecord))
	first := boundedPage(t, "claude", path, "", "before")
	if len(first.Items) != 2 || first.Items[0].ID != "at:0" || first.Size != maxRecord {
		t.Fatalf("at limit: %+v", first)
	}
	appendFile(t, path, line("above", maxRecord+1))
	next := boundedPage(t, "claude", path, first.End, "after")
	if len(next.Items) != 2 || next.Items[0].ID != "above:0" || next.Size != 2*maxRecord+1 {
		t.Fatalf("above limit: %+v", next)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	back := boundedPage(t, "claude", path, first.End, "before")
	runtime.ReadMemStats(&after)
	if !reflect.DeepEqual(back.Items, first.Items) || !back.Newer || back.End != next.Start {
		t.Fatalf("return to the first record: %+v", back)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n >= maxRecord {
		t.Fatalf("at-limit record was decoded again: allocated %d bytes", n)
	}
}

func TestBoundedChatCacheDenseIndex(t *testing.T) {
	// Measure only the temporary index, excluding JSON decoding. The native
	// positions occupy about 1 MiB, even though a detailed entry per block
	// would exceed the entire cache budget before any text was retained.
	content := make([]any, 130000)
	block := map[string]any{"type": "text", "text": "x"}
	for i := range content {
		content[i] = block
	}
	record := map[string]any{"type": "assistant", "message": map[string]any{"content": content}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	index, err := newBoundedChatRecord(context.Background(), "claude", record)
	runtime.ReadMemStats(&after)
	if err != nil || index.count() != len(content) {
		t.Fatalf("dense index lost visible blocks: %v", err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > maxRecord {
		t.Fatalf("dense temporary index allocated %d bytes", n)
	} else {
		t.Logf("dense temporary index allocated %d bytes", n)
	}
}

func TestBoundedChatCacheRetainedMemory(t *testing.T) {
	// A sub-MiB record can decode to tens of MiB of maps, including
	// inside a visible tool block. An array of tiny visible blocks may
	// also cost more to index than the entire encoded line.
	dense := strings.Repeat(`{"x":1},`, 100000) + `{}`
	for _, tc := range []struct {
		name, record string
		count        int
	}{
		{"envelope", `{"type":"user","uuid":"dense","unused":[` + dense + `],"message":{"content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}}`, 2},
		{"tool result", `{"type":"user","message":{"content":[{"type":"tool_result","content":"ok","unused":[` + dense + `]},{"type":"text","text":"two"}]}}`, 2},
		{"block index", `{"type":"assistant","message":{"content":[` + strings.Repeat(`{"type":"text","text":"x"},`, 130000) + `{"type":"text","text":"two"}]}}`, pageSteps},
		{"tool index", `{"type":"user","message":{"content":[` + strings.Repeat(`{"type":"tool_result","content":"ok"},`, 111000) + `{"type":"text","text":"two"}]}}`, pageSteps},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dense.jsonl")
			writeFile(t, path, tc.record+"\n")
			before := chatHeapAfterGC()
			for range 2 {
				p := boundedPage(t, "claude", path, "", "before")
				if len(p.Items) != tc.count || p.Items[tc.count-1].Text != "two" {
					t.Fatal("dense record changed")
				}
			}
			delta := chatHeapAfterGC() - before
			t.Logf("line=%d post-GC heap delta=%d bytes", len(tc.record)+1, delta)
			if delta > maxRecord {
				t.Fatalf("retained decoded graph: heap grew %d bytes", delta)
			}
		})
	}
}

func TestBoundedChatImmediateRewriteAfterAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "long.jsonl")
	const prefix = `{"type":"assistant","uuid":"a","message":{"content":[{"type":"text","text":"`
	line := prefix + `old"},{"type":"text","text":"second"}]},"pad":"` + strings.Repeat("x", pageChunk) + "\"}\n"
	writeFile(t, path, line)
	check := func(want string) {
		t.Helper()
		p := boundedPage(t, "claude", path, "", "before")
		if len(p.Items) != 2 || p.Items[0].Text != want {
			t.Fatalf("stale cache after immediate same-size rewrite: want %q, got %+v", want, p.Items)
		}
	}
	check("old")
	// Appending revalidates the original record and advances its cached stamp.
	appendFile(t, path, "\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	check("old")
	f, err := os.OpenFile(path, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte("new"), int64(len(prefix)))
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatalf("write=%v close=%v", err, closeErr)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	check("new")
}

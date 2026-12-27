package sessions

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// TestFirstReplyCacheUpgradeRebuildsOldIndex pins the older-cache rebuild. A
// released v5 cache has no first_reply; a v6 cache written by the earlier
// head-only record check may hold an empty or wrong one. A v11 cache could
// miss an in-place edit with a restored mtime. Reusing these offsets would
// keep a stale first reply even on subsequent appends.
// The next ordinary scan rebuilds the state and persists the current version;
// it does not start a separate reply-only scan.
func TestFirstReplyCacheUpgradeRebuildsOldIndex(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		wrong   string
	}{
		{"released v5 without the field", 5, ""},
		{"v6 with a head-only miss", 6, "API Error: 503 旧值"},
		{"v11 before change-time tracking", 11, "改写前的回复"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ix, home, cache := newIndex(t)
			sid := "6f0c6a7e-0000-4000-8000-000000000701"
			transcript := filepath.Join(home, ".claude", "projects", "-w", sid+".jsonl")
			writeFile(t, transcript,
				`{"type":"user","entrypoint":"cli","sessionId":"`+sid+`","cwd":"/w","timestamp":"2026-11-05T10:00:00Z","message":{"role":"user","content":"第一条提示"}}`+"\n"+
					`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"首条回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/w","timestamp":"2026-11-05T10:00:01Z"}`+"\n")
			ctx := context.Background()
			if _, err := ix.List(ctx, ""); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(cache, "index.json")
			var c cacheFile
			b, err := os.ReadFile(file)
			if err != nil || json.Unmarshal(b, &c) != nil {
				t.Fatal(err)
			}
			c.Version = tc.version
			for _, st := range c.Files {
				st.FirstReply = tc.wrong
				// These releases persisted only size and mtime.
				st.TranscriptStamp = providers.TranscriptStamp{Size: st.Size, ModTime: st.ModTime}
			}
			if b, err = json.Marshal(c); err != nil {
				t.Fatal(err)
			}
			writeFile(t, file, string(b))

			var opens int
			orig := recordReader
			recordReader = func(f *os.File) io.Reader {
				opens++
				return orig(f)
			}
			t.Cleanup(func() { recordReader = orig })

			fresh := New(Options{CacheDir: cache})
			list, err := fresh.List(ctx, "")
			if err != nil || len(list) != 1 || list[0].FirstPrompt != "第一条提示" || list[0].FirstReply != "首条回复" {
				t.Fatalf("v%d cache was not rebuilt with its first reply: %+v err=%v", tc.version, list, err)
			}
			if opens != 1 {
				t.Fatalf("upgrade opened the transcript %d times; want one ordinary rebuild", opens)
			}
			list, err = fresh.List(ctx, "")
			if err != nil || len(list) != 1 || list[0].FirstReply != "首条回复" || opens != 1 {
				t.Fatalf("warm rebuilt cache read again: rows=%+v opens=%d err=%v", list, opens, err)
			}
			var saved cacheFile
			b, err = os.ReadFile(file)
			if err != nil || json.Unmarshal(b, &saved) != nil || saved.Version != cacheVersion {
				t.Fatalf("cache not upgraded to v%d: %v", cacheVersion, err)
			}
			for _, st := range saved.Files {
				if st.FirstReply != "首条回复" {
					t.Fatalf("persisted first reply = %q", st.FirstReply)
				}
			}
		})
	}
}

// v7 stored titles after OneLine removed their grapheme joiners. A title
// behind a cached offset can only be recovered from the original transcript.
func TestNativeTitleCacheUpgradeRebuildsV7Index(t *testing.T) {
	for _, tc := range []struct{ record, field string }{
		{"custom-title", "customTitle"},
		{"ai-title", "aiTitle"},
		{"summary", "summary"},
	} {
		t.Run(tc.record, func(t *testing.T) {
			ix, home, cache := newIndex(t)
			ctx := context.Background()
			sid := "6f0c6a7e-0000-4000-8000-000000000708"
			transcript := filepath.Join(home, ".claude", "projects", "-w", sid+".jsonl")
			want := "恢复原生中文长标题并保留 emoji 👩‍💻"
			writeFile(t, transcript,
				`{"type":"user","entrypoint":"cli","sessionId":"`+sid+`","cwd":"/w","message":{"role":"user","content":"第一条提示"}}`+"\n"+
					`{"type":"`+tc.record+`","sessionId":"`+sid+`","`+tc.field+`":"`+want+`"}`+"\n"+
					strings.Repeat("{\"type\":\"progress\"}\n", 400))
			if _, err := ix.List(ctx, ""); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(transcript)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(cache, "index.json")
			var old cacheFile
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &old); err != nil {
				t.Fatal(err)
			}
			st := old.Files[transcript]
			if st == nil || st.Offset != before.Size() || st.Size != before.Size() || !st.ModTime.Equal(before.ModTime()) {
				t.Fatalf("fixture must reuse an unchanged fully consumed transcript: %+v", st)
			}
			old.Version = 7
			st.CustomTitle = model.OneLine(st.CustomTitle)
			st.AITitle = model.OneLine(st.AITitle)
			st.Summary = model.OneLine(st.Summary)
			if nativeTitle(st) != "恢复原生中文长标题并保留 emoji 👩💻" {
				t.Fatalf("fixture did not reproduce the v7 title loss: %+v", st)
			}
			b, err = json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, file, string(b))

			var offsets []int64
			orig := recordReader
			recordReader = func(f *os.File) io.Reader {
				offset, err := f.Seek(0, io.SeekCurrent)
				if err != nil {
					t.Error(err)
				}
				offsets = append(offsets, offset)
				return orig(f)
			}
			t.Cleanup(func() { recordReader = orig })
			refresh := func(index *Index) []Session {
				t.Helper()
				index.Refresh(ctx, true)
				deadline := time.After(2 * time.Second)
				for {
					rows, status := index.Snapshot()
					if !status.Scanning {
						if status.Error != "" {
							t.Fatal(status.Error)
						}
						return rows
					}
					select {
					case <-deadline:
						t.Fatal("cache upgrade scan did not finish")
					case <-time.After(time.Millisecond):
					}
				}
			}
			checkTitle := func(rows []Session) {
				t.Helper()
				custom := ""
				if tc.record == "custom-title" {
					custom = want
				}
				if len(rows) != 1 || rows[0].Title != want || rows[0].NativeTitle != want || rows[0].CustomTitle != custom {
					t.Fatalf("native title not restored from unchanged v7 transcript: %+v", rows)
				}
			}
			fresh := New(Options{CacheDir: cache})
			checkTitle(refresh(fresh))
			if len(offsets) != 1 || offsets[0] != 0 {
				t.Fatalf("upgrade read offsets=%v; want one ordinary rebuild from zero", offsets)
			}
			checkTitle(refresh(fresh))
			restarted := New(Options{CacheDir: cache})
			rows, err := restarted.List(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			checkTitle(rows)
			if len(offsets) != 1 {
				t.Fatalf("warm refresh/restart rebuilt again: offsets=%v", offsets)
			}
			var saved cacheFile
			b, err = os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Version != cacheVersion || nativeTitle(saved.Files[transcript]) != want {
				t.Fatalf("rebuilt title not persisted in v%d: %+v", cacheVersion, saved)
			}
			after, err := os.Stat(transcript)
			if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
				t.Fatalf("upgrade changed the native source: %v", err)
			}
			appendFile(t, transcript, `{"type":"user","sessionId":"`+sid+`","message":{"role":"user","content":"普通后续消息"}}`+"\n")
			rows, err = restarted.List(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			checkTitle(rows)
			if len(offsets) != 2 || offsets[1] != before.Size() || rows[0].Messages != 2 {
				t.Fatalf("post-upgrade append lost incremental reads: offsets=%v rows=%+v", offsets, rows)
			}
		})
	}
}

// TestIndexInvalidationCreateDeleteRestore covers the cache lifecycle the
// listing relies on: a new transcript appears, a deleted one disappears, and
// the same path restored from outside is indexed again.
func TestIndexInvalidationCreateDeleteRestore(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	dir := filepath.Join(home, ".claude", "projects", "-w")
	first := filepath.Join(dir, "7f0c6a7e-0000-4000-8000-000000000601.jsonl")
	second := filepath.Join(dir, "7f0c6a7e-0000-4000-8000-000000000602.jsonl")
	writeFile(t, first, `{"type":"user","sessionId":"7f0c6a7e-0000-4000-8000-000000000601","cwd":"/w","timestamp":"2026-11-05T10:00:00Z","message":{"role":"user","content":"首个"}}`+"\n")

	has := func(id string) bool {
		list, err := ix.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			if s.ID == id {
				return true
			}
		}
		return false
	}
	if !has("7f0c6a7e-0000-4000-8000-000000000601") {
		t.Fatal("initial transcript not indexed")
	}

	// Create: a second transcript shows up on the next scan.
	writeFile(t, second, `{"type":"user","sessionId":"7f0c6a7e-0000-4000-8000-000000000602","cwd":"/w","timestamp":"2026-11-05T11:00:00Z","message":{"role":"user","content":"新增"}}`+"\n")
	if !has("7f0c6a7e-0000-4000-8000-000000000602") {
		t.Fatal("new transcript not indexed")
	}

	// Delete: removing the file drops it from the index and cache.
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if has("7f0c6a7e-0000-4000-8000-000000000601") {
		t.Fatal("deleted transcript still indexed")
	}

	// Restore: the same path placed back (a trash restore) is indexed again.
	writeFile(t, first, `{"type":"user","sessionId":"7f0c6a7e-0000-4000-8000-000000000601","cwd":"/w","timestamp":"2026-11-05T12:00:00Z","message":{"role":"user","content":"恢复后的提示"}}`+"\n")
	if !has("7f0c6a7e-0000-4000-8000-000000000601") {
		t.Fatal("restored transcript not re-indexed")
	}
	list, _ := ix.List(ctx, "")
	for _, s := range list {
		if s.ID == "7f0c6a7e-0000-4000-8000-000000000601" && s.FirstPrompt != "恢复后的提示" {
			t.Fatalf("restored row kept stale prompt: %+v", s)
		}
	}
}

func TestV9CacheUpgradeRebuildsPastedFirstPromptOnce(t *testing.T) {
	ix, home, cache := newIndex(t)
	ctx := context.Background()
	sid := "6f0c6a7e-0000-4000-8000-000000000710"
	transcript := filepath.Join(home, ".claude", "projects", "-w", sid+".jsonl")
	writeFile(t, transcript, ""+
		`{"type":"user","entrypoint":"cli","sessionId":"`+sid+`","cwd":"/w","message":{"role":"user","content":"<pasted_content id=\"p1\">第一轮粘贴内容</pasted_content id=\"p1\">"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"第一轮回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/w"}`+"\n"+
		`{"type":"user","entrypoint":"cli","sessionId":"`+sid+`","cwd":"/w","message":{"role":"user","content":"第二轮提示"}}`+"\n")

	if _, err := ix.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cache, "index.json")
	var old cacheFile
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &old) != nil {
		t.Fatal(err)
	}
	old.Version = 9
	for _, st := range old.Files {
		st.FirstPrompt = "第二轮提示"
		st.FirstReply = "第一轮回复"
	}
	b, err = json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, file, string(b))

	var opens int
	orig := recordReader
	recordReader = func(f *os.File) io.Reader {
		opens++
		return orig(f)
	}
	t.Cleanup(func() { recordReader = orig })

	fresh := New(Options{CacheDir: cache})
	list, err := fresh.List(ctx, "")
	if err != nil || len(list) != 1 || list[0].FirstPrompt != "第一轮粘贴内容" || list[0].FirstReply != "第一轮回复" {
		t.Fatalf("v9 cache rebuild failed: %+v err=%v", list, err)
	}
	if opens != 1 {
		t.Fatalf("v9 cache upgrade opened transcript %d times, want 1", opens)
	}
	// Warm scan stays stat-only.
	if _, err := fresh.List(ctx, ""); err != nil || opens != 1 {
		t.Fatalf("warm scan reopened transcript: opens=%d err=%v", opens, err)
	}
	var saved cacheFile
	b, err = os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &saved) != nil || saved.Version != cacheVersion {
		t.Fatalf("cache not saved at v%d: version=%d err=%v", cacheVersion, saved.Version, err)
	}
}

func TestV11CacheWithoutIdentityRebuildsCodexMixedUserBlocks(t *testing.T) {
	ix, home, cache := newIndex(t)
	path := filepath.Join(home, ".codex", "sessions", "2026", "12", "10", "rollout-mixed.jsonl")
	data := `{"type":"session_meta","payload":{"id":"mixed","cwd":"/work"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>cwd=/work</environment_context>"},{"type":"input_text","text":"first prompt"}]}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first reply"}]}}` + "\n"
	writeFile(t, path, data)
	// The old v11 reader advanced past both records without finding a prompt.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := json.Marshal(cacheFile{Version: 11, Files: map[string]*fileState{
		path: {Engine: "codex", Path: path, ID: "mixed", Root: true, Offset: info.Size(), TranscriptStamp: providers.TranscriptStamp{Size: info.Size(), ModTime: info.ModTime()}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(cache, "index.json"), string(old))
	list, err := ix.List(context.Background(), "")
	if err != nil || len(list) != 1 || list[0].Messages != 1 || list[0].FirstPrompt != "first prompt" || list[0].FirstReply != "first reply" {
		t.Fatalf("old v11 cache missed mixed prompt and reply: %+v err=%v", list, err)
	}
}

func TestV12CacheRebuildsClaudeLaunchCWDOnly(t *testing.T) {
	testClaudeCacheUpgrade(t, 12)
}

func TestV13CacheRebuildsClaudePromptCountOnly(t *testing.T) {
	testClaudeCacheUpgrade(t, 13)
}

func testClaudeCacheUpgrade(t *testing.T, version int) {
	ix, home, cache := newIndex(t)
	claude := filepath.Join(home, ".claude", "projects", "-start", "one.jsonl")
	codex := filepath.Join(home, ".codex", "sessions", "2026", "12", "10", "rollout-two.jsonl")
	writeFile(t, claude, `{"type":"user","sessionId":"one","cwd":"/start","message":{"content":"first"}}
{"type":"assistant","sessionId":"one","cwd":"/after","message":{"content":"reply"}}
`)
	writeFile(t, codex, `{"type":"session_meta","payload":{"id":"two","cwd":"/start"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"second"}]}}
`)
	if err := ix.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cache, "index.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var old cacheFile
	if err := json.Unmarshal(data, &old); err != nil || old.Files[claude] == nil || old.Files[codex] == nil {
		t.Fatalf("missing indexed files: %v", err)
	}
	old.Version = version
	old.Files[claude].CWD, old.Files[claude].Messages = "/after", 3
	data, err = json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, file, string(data))
	orig := recordReader
	var reads []string
	recordReader = func(f *os.File) io.Reader {
		reads = append(reads, f.Name())
		return orig(f)
	}
	t.Cleanup(func() { recordReader = orig })
	for range 2 {
		fresh := New(Options{CacheDir: cache})
		list, err := fresh.List(t.Context(), "")
		if err != nil || len(list) != 2 || list[0].CWD != "/start" || list[1].CWD != "/start" || list[0].Messages != 1 || list[1].Messages != 1 {
			t.Fatalf("upgraded sessions = %+v, %v", list, err)
		}
		if len(reads) != 1 || reads[0] != claude {
			t.Fatalf("upgrade reads %v, want one Claude rebuild", reads)
		}
	}
}

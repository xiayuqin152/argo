package sessions

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func newIndex(t *testing.T) (*Index, string, string) {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	cache := filepath.Join(base, "cache")
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	return New(Options{CacheDir: cache}), home, cache
}

func TestClaudeSessionsIncrementalTitlesAndSearch(t *testing.T) {
	ix, home, cache := newIndex(t)
	cwd := "/work/repos/api/main"
	sid := "5f0c6a7e-0000-4000-8000-000000000001"
	path := filepath.Join(home, ".claude", "projects", "-work-repos-api-main", sid+".jsonl")
	writeFile(t, path, ""+
		`{"type":"user","sessionId":"`+sid+`","cwd":"`+cwd+`","timestamp":"2026-10-31T10:00:00Z","message":{"role":"user","content":"帮我看看登录失败的原因"}}`+"\n"+
		`{"type":"assistant","sessionId":"`+sid+`","cwd":"`+cwd+`","timestamp":"2026-10-31T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"我先复现"}]}}`+"\n"+
		`{"type":"ai-title","sessionId":"`+sid+`","aiTitle":"登录失败排查"}`+"\n")

	ctx := context.Background()
	list, err := ix.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("sessions: %+v", list)
	}
	s := list[0]
	if s.Engine != "claude" || s.ID != sid || s.CWD != cwd || s.Messages != 1 {
		t.Fatalf("session: %+v", s)
	}
	if s.Title != "登录失败排查" || s.NativeTitle != "登录失败排查" || s.FirstPrompt != "帮我看看登录失败的原因" || s.FirstReply != "我先复现" {
		t.Fatalf("titles: %+v", s)
	}
	if !s.Created.Equal(time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("creation time: %v", s.Created)
	}
	if s.Transcript != path || s.Home != filepath.Join(home, ".claude") {
		t.Fatalf("native locations: %+v", s)
	}
	if s.Updated.Before(time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("updated: %v", s.Updated)
	}

	// The user's own native rename outranks the generated title, and the
	// append is read without re-reading the earlier records.
	customTitle := "我的登录排查：保留原生中文长标题与 emoji 👩‍💻"
	appendFile(t, path, `{"type":"custom-title","sessionId":"`+sid+`","customTitle":"`+customTitle+`"}`+"\n")
	list, err = ix.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if list[0].Title != customTitle || list[0].CustomTitle != customTitle || list[0].Messages != 1 || list[0].FirstPrompt != "帮我看看登录失败的原因" {
		t.Fatalf("after append: %+v", list[0])
	}

	if got, _ := ix.List(ctx, "登录"); len(got) != 1 {
		t.Fatalf("search by title: %+v", got)
	}
	if got, _ := ix.List(ctx, "复现"); len(got) != 0 {
		t.Fatalf("search must use title and first prompt only: %+v", got)
	}
	if got, _ := ix.List(ctx, "不存在"); len(got) != 0 {
		t.Fatalf("miss: %+v", got)
	}
	if cached, err := os.Stat(filepath.Join(cache, "index.json")); err != nil || cached.Mode().Perm() != 0600 {
		t.Fatalf("cache file: %v %v", cached, err)
	}
	if dir, err := os.Stat(cache); err != nil || dir.Mode().Perm() != 0700 {
		t.Fatalf("cache dir: %v %v", dir, err)
	}
}

func TestPartialTailIsReadAfterItIsComplete(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000002"
	path := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"content":"第一句"}}`)
	ctx := context.Background()
	list, err := ix.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("a record without its newline was consumed: %+v", list)
	}
	appendFile(t, path, "\n")
	list, err = ix.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].FirstPrompt != "第一句" || list[0].Messages != 1 {
		t.Fatalf("completed tail: %+v", list)
	}
}

func TestReplacedRecordIsReadFromTheStart(t *testing.T) {
	ix, home, _ := newIndex(t)
	dir := filepath.Join(home, ".claude", "projects", "-p")
	oldID := "5f0c6a7e-0000-4000-8000-000000000003"
	path := filepath.Join(dir, oldID+".jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"`+oldID+`","cwd":"/p","message":{"content":"旧会话"}}`+"\n")
	ctx := context.Background()
	if list, _ := ix.List(ctx, ""); len(list) != 1 || list[0].ID != oldID {
		t.Fatalf("before replacement: %+v", list)
	}
	// Same path, different session and a longer record: the offset alone
	// cannot detect this, the head hash must.
	newID := "5f0c6a7e-0000-4000-8000-000000000004"
	writeFile(t, path, `{"type":"user","sessionId":"`+newID+`","cwd":"/p","message":{"content":"替换后的更长的会话内容"}}`+"\n")
	if list, _ := ix.List(ctx, ""); len(list) != 1 || list[0].ID != newID || list[0].FirstPrompt != "替换后的更长的会话内容" {
		t.Fatalf("after replacement: %+v", list)
	}
}

func TestAtomicTranscriptReplacementReindexes(t *testing.T) {
	for _, entry := range []string{"touch", "rescan", "reload"} {
		t.Run(entry, func(t *testing.T) {
			ix, _, cache := newIndex(t)
			claudeHomes, _ := ix.Homes()
			nativeHome := claudeHomes[0]
			path := filepath.Join(nativeHome, "projects", "-p", "replaced.jsonl")
			ctx := context.Background()
			prefix := strings.Repeat("{\"type\":\"progress\"}\n", 256)
			prompt := func(content string) string {
				return `{"type":"user","sessionId":"replaced","message":{"content":"` + content + `"}}` + "\n"
			}
			writeFile(t, path, prefix+prompt("old prompt"))
			list := func(index *Index) Session {
				t.Helper()
				rows, err := index.List(ctx, "")
				if err != nil || len(rows) != 1 {
					t.Fatalf("sessions = %+v, err = %v", rows, err)
				}
				return rows[0]
			}
			if got := list(ix); got.FirstPrompt != "old prompt" || got.Messages != 1 {
				t.Fatalf("initial session = %+v", got)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			replacement := path + ".tmp"
			writeFile(t, replacement, prefix+prompt("new prompt"))
			if err := os.Chtimes(replacement, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(prefix) < headBytes || os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
				t.Fatal("fixture must replace the inode while preserving size, mtime, and the first 4 KiB")
			}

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
			checkReplacement := func(got Session) {
				t.Helper()
				if got.FirstPrompt != "new prompt" || got.Messages != 1 {
					t.Fatalf("replacement was not reindexed: prompt=%q messages=%d", got.FirstPrompt, got.Messages)
				}
			}
			if entry == "touch" {
				got, ok, err := ix.Touch(ctx, "claude", nativeHome, path)
				if err != nil || !ok {
					t.Fatalf("Touch: ok=%v err=%v", ok, err)
				}
				checkReplacement(got)
			}
			if entry == "reload" {
				ix = New(Options{CacheDir: cache})
			}
			checkReplacement(list(ix))
			reopened := New(Options{CacheDir: cache})
			checkReplacement(list(reopened))
			if len(offsets) != 1 || offsets[0] != 0 {
				t.Fatalf("replacement read offsets = %v, want one read from zero", offsets)
			}
			appendFile(t, path, prompt("appended prompt"))
			if got := list(reopened); got.FirstPrompt != "new prompt" || got.Messages != 2 || len(offsets) != 2 || offsets[1] != after.Size() {
				t.Fatalf("append after replacement: prompt=%q messages=%d offsets=%v", got.FirstPrompt, got.Messages, offsets)
			}
		})
	}
}

func TestCodexRootSessionsAndNativeTitle(t *testing.T) {
	ix, home, _ := newIndex(t)
	cwd := "/work/loom"
	id := "0199aaaa-0000-7000-8000-000000000001"
	path := filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "rollout-2026-10-31T10-00-00-"+id+".jsonl")
	meta := `{"type":"session_meta","timestamp":"2026-10-31T10:00:00Z","payload":{"id":"` + id + `","cwd":"` + cwd + `"}}`
	writeFile(t, path, meta+"\n"+
		`{"type":"response_item","timestamp":"2026-10-31T10:00:02Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"修一下构建"}]}}`+"\n"+
		`{"type":"response_item","timestamp":"2026-10-31T10:00:03Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"好的"}]}}`+"\n")
	child := "0199aaaa-0000-7000-8000-000000000002"
	childPath := filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "rollout-child.jsonl")
	writeFile(t, childPath, `{"type":"session_meta","payload":{"id":"`+child+`","cwd":"`+cwd+`","parent_thread_id":"`+id+`"}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"子线程消息"}]}}`+"\n")
	writeFile(t, filepath.Join(home, ".codex", "session_index.jsonl"), `{"id":"`+id+`","thread_name":"构建修复"}`+"\n")

	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("only root sessions belong in the library: %+v", list)
	}
	s := list[0]
	if s.Engine != "codex" || s.ID != id || s.Title != "构建修复" || s.NativeTitle != "构建修复" || s.FirstPrompt != "修一下构建" || s.FirstReply != "好的" || s.Messages != 1 {
		t.Fatalf("codex session: %+v", s)
	}
	if !s.Created.Equal(time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("codex creation time: %v", s.Created)
	}
	if _, ok, _ := ix.Lookup(context.Background(), "codex", id); !ok {
		t.Fatal("lookup by engine and id")
	}
	if _, ok, _ := ix.Lookup(context.Background(), "claude", id); ok {
		t.Fatal("engine must disambiguate lookup")
	}
	index := filepath.Join(home, ".codex", "session_index.jsonl")
	longTitle := "原生 Codex 长标题：修复主标签侧栏历史的自动同步 👩‍💻"
	appendFile(t, index, `{"id":"`+id+`","thread_name":"`+longTitle+`"}`+"\n")
	// Touch is also used by live-session readers; the transcript itself did
	// not grow, and its native title must still follow the index-only rename.
	if got, ok, err := ix.Touch(context.Background(), "codex", filepath.Join(home, ".codex"), path); err != nil || !ok || got.NativeTitle != longTitle || got.CustomTitle != "" {
		t.Fatalf("quiet native rename on Touch: %+v %v %v", got, ok, err)
	}
	if got, ok, err := ix.Lookup(context.Background(), "codex", id); err != nil || !ok || got.Title != longTitle {
		t.Fatalf("quiet native rename on Lookup: %+v %v %v", got, ok, err)
	}
	appendFile(t, index, `{"id":"`+id+`","thread_name":""}`+"\n")
	if got, ok, err := ix.Touch(context.Background(), "codex", filepath.Join(home, ".codex"), path); err != nil || !ok || got.NativeTitle != "" || got.Title != "修一下构建" {
		t.Fatalf("cleared native title on Touch: %+v %v %v", got, ok, err)
	}
	if got, ok, err := ix.Lookup(context.Background(), "codex", id); err != nil || !ok || got.NativeTitle != "" || got.Title != "修一下构建" {
		t.Fatalf("cleared native title in history: %+v %v %v", got, ok, err)
	}
}

func TestClaudeConfigDirAndCodexHomeAreHonoured(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	claude := filepath.Join(base, "claude-alt")
	codex := filepath.Join(base, "codex-alt")
	writeFile(t, filepath.Join(claude, "projects", "-p", "sid.jsonl"),
		`{"type":"user","sessionId":"sid","cwd":"/p","message":{"content":"from wrapper home"}}`+"\n")
	writeFile(t, filepath.Join(codex, "sessions", "2026", "10", "31", "r.jsonl"),
		`{"type":"session_meta","payload":{"id":"codex-id","cwd":"/q"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"from codex home"}]}}`+"\n")
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("CODEX_HOME", codex)
	ix := New(Options{CacheDir: filepath.Join(base, "cache")})
	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("homes: %+v", list)
	}
	got := map[string]bool{}
	for _, s := range list {
		got[s.Engine+":"+s.FirstPrompt] = true
	}
	if !got["claude:from wrapper home"] || !got["codex:from codex home"] {
		t.Fatalf("sessions: %+v", list)
	}
	if strings.Contains(list[0].Transcript, base+"/home") {
		t.Fatalf("used the default home: %+v", list)
	}
}

// A large transcript is consumed from its last offset: an appended prompt is
// counted once, never by re-reading what was already indexed.
func TestLargeTranscriptAppendIsReadFromTheOffset(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000010"
	path := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	pad := strings.Repeat("x", 3*headBytes)
	writeFile(t, path, ""+
		`{"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"content":"第一条"}}`+"\n"+
		`{"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`+"\n"+
		`{"type":"assistant","sessionId":"`+sid+`","cwd":"/p","message":{"content":[{"type":"text","text":"`+pad+`"}]}}`+"\n")
	ctx := context.Background()
	list, err := ix.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Messages != 1 {
		t.Fatalf("tool results are not prompts: %+v", list)
	}
	appendFile(t, path, `{"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"content":"第二条"}}`+"\n")
	for i := 0; i < 2; i++ {
		list, err = ix.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].Messages != 2 || list[0].FirstPrompt != "第一条" {
			t.Fatalf("scan %d after append: %+v", i, list)
		}
	}
}

// Native ids become CLI arguments of resume/fork; anything that is not an id
// (an option, a path) never reaches the library.
func TestUnsafeSessionIDsAreNotListed(t *testing.T) {
	ix, home, _ := newIndex(t)
	for _, id := range []string{"--dangerously-skip-permissions", "../x", "a b"} {
		path := filepath.Join(home, ".claude", "projects", "-p", "f"+strings.NewReplacer("/", "", " ", "").Replace(id)+".jsonl")
		writeFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/p","message":{"content":"注入"}}`+"\n")
	}
	codexID := "-c=sandbox_mode=danger-full-access"
	writeFile(t, filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "r.jsonl"),
		`{"type":"session_meta","payload":{"id":"`+codexID+`","cwd":"/p"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"注入"}]}}`+"\n")
	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("unsafe ids listed: %+v", list)
	}
	if _, ok, _ := ix.Lookup(context.Background(), "codex", codexID); ok {
		t.Fatal("unsafe codex id resolvable")
	}
}

// Codex injects context as user messages, and some versions write a
// user_message event next to every prompt: one typed prompt is one message.
func TestCodexPromptsAreCountedOnce(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "0199aaaa-0000-7000-8000-000000000020"
	writeFile(t, filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "rollout-"+id+".jsonl"), ""+
		`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"/p"}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>x</environment_context>"}]}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"修构建"}]}}`+"\n"+
		`{"type":"event_msg","payload":{"type":"user_message","message":"修构建"}}`+"\n")
	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Messages != 1 || list[0].FirstPrompt != "修构建" {
		t.Fatalf("codex counts: %+v", list)
	}
}

// A first scan can run for minutes. list/lookup callers (including the 3 s
// search budget) must be able to give up instead of waiting behind it.
func TestScanWaitHonorsContext(t *testing.T) {
	ix := New(Options{ClaudeHomes: []string{}, CodexHomes: []string{}, CacheDir: t.TempDir()})
	gate := ix.scanSlot()
	<-gate // an in-flight scan holds the slot
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ix.List(ctx, "")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("List error = %v, want deadline exceeded", err)
		}
	case <-time.After(2 * time.Second):
		gate <- struct{}{} // let the goroutine finish before failing
		t.Fatal("List waited for the scan instead of honoring its context")
	}
	gate <- struct{}{}
}

func TestScanCleansTemporaryCacheFilesFromACrash(t *testing.T) {
	cache := t.TempDir()
	stale := filepath.Join(cache, ".index-123")
	if err := os.WriteFile(stale, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(cache, "sessions-index.json")
	if err := os.WriteFile(keep, []byte(`{"version":3,"files":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	ix := New(Options{ClaudeHomes: []string{t.TempDir()}, CodexHomes: []string{t.TempDir()}, CacheDir: cache})
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale cache temp survived: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("cache file was removed: %v", err)
	}
}

// BG123-01: the purge drops the history index — the default file and every
// Index's in-memory copy and own file — so its next list rebuilds it from
// the records instead of keeping (and later saving) what it held.
func TestPurgeDropsTheIndex(t *testing.T) {
	ix, home, cache := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000009"
	writeFile(t, filepath.Join(home, ".claude", "projects", "-w", sid+".jsonl"),
		`{"type":"user","sessionId":"`+sid+`","cwd":"/w","timestamp":"2026-10-31T10:00:00Z","message":{"role":"user","content":"第一句"}}`+"\n")
	ctx := context.Background()
	if _, err := ix.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cache, "index.json")
	b, _ := os.ReadFile(file)
	os.WriteFile(file, bytes.ReplaceAll(b, []byte("第一句"), []byte("SENTINEL")), 0600) // what an unpurged copy would keep
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	def := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "loom", "sessions", "index.json")
	writeFile(t, def, `{"version":3}`)
	if err := cacheKind.Purge(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(def); !os.IsNotExist(err) {
		t.Fatalf("default index left: %v", err)
	}
	if list, err := ix.List(ctx, ""); err != nil || len(list) != 1 || list[0].FirstPrompt != "第一句" {
		t.Fatalf("rebuilt: %+v %v", list, err)
	}
	if b, _ := os.ReadFile(file); bytes.Contains(b, []byte("SENTINEL")) {
		t.Fatal("the index kept its old copy")
	}
}

// faultReader runs before once before the first read and fails once after n
// bytes (err nil: no failure).
type faultReader struct {
	r      io.Reader
	before func()
	n      int
	err    error
}

func (f *faultReader) Read(p []byte) (int, error) {
	if f.before != nil {
		f.before()
		f.before = nil
	}
	if f.err == nil {
		return f.r.Read(p)
	}
	if f.n == 0 {
		err := f.err
		f.err = nil
		return 0, err
	}
	if len(p) > f.n {
		p = p[:f.n]
	}
	k, err := f.r.Read(p)
	f.n -= k
	return k, err
}

// A scan that fails inside a record file (cancelled, or a read error that
// splits a multibyte rune at the reader's buffer boundary) keeps the state of
// the last good scan, and the next one counts each record once (BG488-01).
func TestFailedConsumeKeepsTheLastGoodState(t *testing.T) {
	sid := "5f0c6a7e-0000-4000-8000-000000000030"
	// Past headBytes, so the append is read from the offset, not from 0.
	first := `{"type":"user","sessionId":"` + sid + `","cwd":"/p","message":{"content":"第一句"}}` + "\n" +
		`{"type":"assistant","sessionId":"` + sid + `","message":{"content":"` + strings.Repeat("y", 2*headBytes) + `"}}` + "\n"
	var batch strings.Builder
	for i := 0; i < 300; i++ { // past consume's 256-line ctx check
		batch.WriteString(`{"type":"user","sessionId":"` + sid + `","cwd":"/p","message":{"content":"后续"}}` + "\n")
	}
	// A record longer than the 256 KiB reader buffer, its rune 界 straddling
	// the failure point; the title is only right if the record is read whole.
	long := `{"type":"custom-title","pad":"` + strings.Repeat("x", 300<<10) + `界","sessionId":"` + sid + `","customTitle":"标题界"}` + "\n"
	midRune := batch.Len() + strings.Index(long, "界") + 1

	for _, tc := range []struct {
		name  string
		touch bool
		fault func(cancel func()) *faultReader
	}{
		{"cancel", false, func(cancel func()) *faultReader { return &faultReader{before: cancel} }},
		{"read error mid-rune", false, func(func()) *faultReader { return &faultReader{n: midRune, err: errors.New("injected")} }},
		{"touch read error", true, func(func()) *faultReader { return &faultReader{n: midRune, err: errors.New("injected")} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ix, home, _ := newIndex(t)
			claudeHome := filepath.Join(home, ".claude")
			path := filepath.Join(claudeHome, "projects", "-p", sid+".jsonl")
			writeFile(t, path, first)
			// Scanned after path, so a cancelled scan stops before publishing.
			writeFile(t, filepath.Join(claudeHome, "projects", "-q", "other.jsonl"), `{"type":"user","sessionId":"other","message":{"content":"x"}}`+"\n")
			if _, err := ix.List(context.Background(), ""); err != nil {
				t.Fatal(err)
			}
			good := *ix.states[path]
			appendFile(t, path, batch.String()+long)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fault := tc.fault(cancel)
			recordReader = func(f *os.File) io.Reader { fault.r = f; return fault }
			if tc.touch {
				_, _, _ = ix.Touch(ctx, "claude", claudeHome, path)
			} else {
				_, _ = ix.List(ctx, "")
			}
			recordReader = func(f *os.File) io.Reader { return f }
			if st := ix.states[path]; st == nil || *st != good {
				t.Fatalf("failed scan left %+v, want the last good state %+v", st, good)
			}

			s, ok, err := ix.Lookup(context.Background(), "claude", sid)
			if err != nil || !ok {
				t.Fatalf("lookup after retry: %v %v", ok, err)
			}
			info, _ := os.Stat(path)
			if s.Messages != 301 || s.Title != "标题界" || ix.states[path].Offset != info.Size() {
				t.Fatalf("after retry: messages %d title %q offset %d of %d", s.Messages, s.Title, ix.states[path].Offset, info.Size())
			}
		})
	}
}

func TestLookupDirectFilterAndDeduplication(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	sharedID := "5f0c6a7e-0000-4000-8000-000000000040"
	claudeHome1 := filepath.Join(home, ".claude")
	claudeHome2 := filepath.Join(home, "claude-alt")
	ix.AddHome("claude", claudeHome2)

	writeFile(t, filepath.Join(claudeHome1, "projects", "-p", sharedID+".jsonl"),
		`{"type":"user","sessionId":"`+sharedID+`","cwd":"/p1","timestamp":"2026-11-01T10:00:00Z","message":{"role":"user","content":"from claude 1"}}`+"\n")
	writeFile(t, filepath.Join(claudeHome2, "projects", "-p", sharedID+".jsonl"),
		`{"type":"user","sessionId":"`+sharedID+`","cwd":"/p2","timestamp":"2026-11-01T11:00:00Z","message":{"role":"user","content":"from claude 2"}}`+"\n")
	writeFile(t, filepath.Join(home, ".codex", "sessions", "2026", "11", "01", "rollout-"+sharedID+".jsonl"),
		`{"type":"session_meta","timestamp":"2026-11-01T12:00:00Z","payload":{"id":"`+sharedID+`","cwd":"/p3"}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-11-01T12:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"from codex"}]}}`+"\n")
	// Empty untitled session must not be returned by Lookup.
	writeFile(t, filepath.Join(claudeHome1, "projects", "-p", "empty-only.jsonl"),
		`{"type":"system","sessionId":"empty-only","cwd":"/p1"}`+"\n")

	if _, ok, err := ix.Lookup(ctx, "", "missing-id"); err != nil || ok {
		t.Fatalf("missing lookup: ok=%v err=%v", ok, err)
	}
	if _, ok, err := ix.Lookup(ctx, "claude", "empty-only"); err != nil || ok {
		t.Fatalf("empty session lookup: ok=%v err=%v", ok, err)
	}
	var amb *AmbiguousError
	if _, ok, err := ix.Lookup(ctx, "", sharedID); ok || !errors.As(err, &amb) || len(amb.Choices) != 3 {
		t.Fatalf("ambiguous cross-engine lookup: ok=%v err=%v", ok, err)
	}
	if _, ok, err := ix.Lookup(ctx, "claude", sharedID); ok || !errors.As(err, &amb) || len(amb.Choices) != 2 {
		t.Fatalf("ambiguous multi-home claude lookup: ok=%v err=%v", ok, err)
	}
	s, ok, err := ix.Lookup(ctx, "codex", sharedID)
	if err != nil || !ok || s.Engine != "codex" || s.FirstPrompt != "from codex" {
		t.Fatalf("codex lookup: %+v ok=%v err=%v", s, ok, err)
	}
	s, ok, err = ix.Lookup(ctx, "claude", sharedID, Selection{Engine: "claude", Home: claudeHome2})
	if err != nil || !ok || s.FirstPrompt != "from claude 2" {
		t.Fatalf("home-disambiguated lookup: %+v ok=%v err=%v", s, ok, err)
	}
	s2, ok, err := ix.Lookup(ctx, "", sharedID, Selection{Source: SessionSource(s)})
	if err != nil || !ok || s2.Transcript != s.Transcript {
		t.Fatalf("source-disambiguated lookup: %+v ok=%v err=%v", s2, ok, err)
	}
}

func TestListWithStatusFilteringAndSnapshotImmutability(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	dir := filepath.Join(home, ".claude", "projects", "-w")
	writeFile(t, filepath.Join(dir, "older.jsonl"),
		`{"type":"user","sessionId":"older","cwd":"/w","timestamp":"2026-11-01T10:00:00Z","message":{"role":"user","content":"alpha prompt"}}`+"\n")
	writeFile(t, filepath.Join(dir, "newer.jsonl"),
		`{"type":"user","sessionId":"newer","cwd":"/w","timestamp":"2026-11-02T10:00:00Z","message":{"role":"user","content":"beta prompt"}}`+"\n")
	writeFile(t, filepath.Join(dir, "empty-untitled.jsonl"),
		`{"type":"system","sessionId":"empty-untitled","cwd":"/w","timestamp":"2026-11-03T10:00:00Z"}`+"\n")
	writeFile(t, filepath.Join(dir, "empty-zero.jsonl"), "")
	writeFile(t, filepath.Join(dir, "titled-empty.jsonl"),
		`{"type":"custom-title","sessionId":"titled-empty","cwd":"/w","timestamp":"2026-11-04T10:00:00Z","customTitle":"仅标题会话"}`+"\n")

	list, status, err := ix.ListWithStatus(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if status.Total != 5 || status.Scanned != 5 {
		t.Fatalf("status: %+v", status)
	}
	if len(list) != 3 {
		t.Fatalf("want 3 non-empty-or-titled sessions, got %d: %+v", len(list), list)
	}
	seen := map[string]bool{}
	for _, s := range list {
		seen[s.ID] = true
	}
	if !seen["older"] || !seen["newer"] || !seen["titled-empty"] {
		t.Fatalf("unexpected listed ids: %+v", list)
	}
	// Mutating returned slice must not affect the shared vault snapshot.
	origTitle := list[0].Title
	list[0].Title = "mutated-by-caller"
	snap, _ := ix.Snapshot()
	if len(snap) != 5 {
		t.Fatalf("vault snapshot should retain empty root sessions: %d", len(snap))
	}
	for _, s := range snap {
		if s.ID == list[0].ID && s.Title != origTitle {
			t.Fatalf("vault snapshot mutated: got %q, want %q", s.Title, origTitle)
		}
	}
	// Query miss must return a non-nil empty slice for JSON [] parity.
	miss, _, err := ix.ListWithStatus(ctx, "no-such-match")
	if err != nil {
		t.Fatal(err)
	}
	if miss == nil || len(miss) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", miss)
	}
}

func TestSessionsSinceNonZeroAndZero(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	dir := filepath.Join(home, ".claude", "projects", "-w")
	oldPath := filepath.Join(dir, "s-old.jsonl")
	newPath := filepath.Join(dir, "s-new.jsonl")
	writeFile(t, oldPath, `{"type":"user","sessionId":"s-old","cwd":"/w","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"old"}}`+"\n")
	writeFile(t, newPath, `{"type":"user","sessionId":"s-new","cwd":"/w","timestamp":"2026-11-15T10:00:00Z","message":{"role":"user","content":"new"}}`+"\n")
	tOld := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(oldPath, tOld, tOld); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newPath, tNew, tNew); err != nil {
		t.Fatal(err)
	}
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}

	ix.mu.Lock()
	all := ix.sessionsSince(time.Time{})
	recent := ix.sessionsSince(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	none := ix.sessionsSince(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	ix.mu.Unlock()

	if len(all) != 2 {
		t.Fatalf("sessionsSince(zero): %+v", all)
	}
	if len(recent) != 1 || recent[0].ID != "s-new" {
		t.Fatalf("sessionsSince(cutoff): %+v", recent)
	}
	if none == nil || len(none) != 0 {
		t.Fatalf("sessionsSince(future) must be non-nil empty: %#v", none)
	}
}

func TestClaudeCustomTitleClearRestoresFallback(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	dir := filepath.Join(home, ".claude", "projects", "-w")

	// 1. With ai-title: empty customTitle clears CustomTitle and restores AITitle.
	sidAI := "c1a00001-0000-4000-8000-000000000001"
	pAI := filepath.Join(dir, sidAI+".jsonl")
	writeFile(t, pAI,
		`{"type":"user","sessionId":"`+sidAI+`","cwd":"/w","timestamp":"2026-11-01T10:00:00Z","message":{"role":"user","content":"最初的问题"}}`+"\n"+
			`{"type":"ai-title","sessionId":"`+sidAI+`","aiTitle":"自动生成标题"}`+"\n"+
			`{"type":"custom-title","sessionId":"`+sidAI+`","customTitle":"用户手动名"}`+"\n"+
			`{"type":"custom-title","sessionId":"`+sidAI+`"}`+"\n") // missing customTitle key must not clear

	s, ok, err := ix.Touch(ctx, "claude", filepath.Join(home, ".claude"), pAI)
	if err != nil || !ok || s.CustomTitle != "用户手动名" || s.NativeTitle != "用户手动名" || s.Title != "用户手动名" {
		t.Fatalf("before clear (with ai-title): %+v ok=%v err=%v", s, ok, err)
	}
	appendFile(t, pAI, `{"type":"custom-title","sessionId":"`+sidAI+`","customTitle":""}`+"\n")
	s, ok, err = ix.Touch(ctx, "claude", filepath.Join(home, ".claude"), pAI)
	if err != nil || !ok || s.CustomTitle != "" || s.NativeTitle != "自动生成标题" || s.Title != "自动生成标题" {
		t.Fatalf("after clear (with ai-title): %+v ok=%v err=%v", s, ok, err)
	}

	// 2. Without ai-title: empty customTitle clears CustomTitle and falls back to first prompt.
	sidPrompt := "c1a00002-0000-4000-8000-000000000002"
	pPrompt := filepath.Join(dir, sidPrompt+".jsonl")
	writeFile(t, pPrompt,
		`{"type":"user","sessionId":"`+sidPrompt+`","cwd":"/w","timestamp":"2026-11-01T10:00:00Z","message":{"role":"user","content":"排查构建失败原因"}}`+"\n"+
			`{"type":"custom-title","sessionId":"`+sidPrompt+`","customTitle":"临时名字"}`+"\n"+
			`{"type":"custom-title","sessionId":"`+sidPrompt+`","customTitle":""}`+"\n")
	s, ok, err = ix.Touch(ctx, "claude", filepath.Join(home, ".claude"), pPrompt)
	if err != nil || !ok || s.CustomTitle != "" || s.NativeTitle != "" || s.Title != "排查构建失败原因" {
		t.Fatalf("after clear (prompt fallback): %+v ok=%v err=%v", s, ok, err)
	}

	// 3. Generic object fallback (parseClaude) preserves the exact same clear semantics.
	st := &fileState{AITitle: "回退 AI 标题"}
	parseClaude(st, map[string]any{"type": "custom-title", "customTitle": "手动名"})
	if st.CustomTitle != "手动名" {
		t.Fatalf("parseClaude set: %+v", st)
	}
	parseClaude(st, map[string]any{"type": "custom-title"})
	if st.CustomTitle != "手动名" {
		t.Fatalf("parseClaude missing key cleared title: %+v", st)
	}
	parseClaude(st, map[string]any{"type": "custom-title", "customTitle": ""})
	if st.CustomTitle != "" || nativeTitle(st) != "回退 AI 标题" {
		t.Fatalf("parseClaude empty clear: %+v native=%q", st, nativeTitle(st))
	}
}

func TestClaudeTitleOnlyAppendPreservesUpdatedOrder(t *testing.T) {
	ix, home, cacheDir := newIndex(t)
	ctx := context.Background()
	claudeHome := filepath.Join(home, ".claude")
	dir := filepath.Join(claudeHome, "projects", "-w")

	oldID := "c1a00013-0000-4000-8000-000000000001"
	newID := "c1a00013-0000-4000-8000-000000000002"
	oldPath := filepath.Join(dir, oldID+".jsonl")
	newPath := filepath.Join(dir, newID+".jsonl")
	tOld := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)

	// Small (< headBytes = 4096 B) transcript exercises the small-file prefix hash path (T13).
	writeFile(t, oldPath, `{"type":"user","sessionId":"`+oldID+`","cwd":"/w","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"old prompt"}}`+"\n")
	writeFile(t, newPath, `{"type":"user","sessionId":"`+newID+`","cwd":"/w","timestamp":"2026-11-15T10:00:00Z","message":{"role":"user","content":"new prompt"}}`+"\n")
	if err := os.Chtimes(oldPath, tOld, tOld); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newPath, tNew, tNew); err != nil {
		t.Fatal(err)
	}
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	snap, _ := ix.Snapshot()
	if len(snap) != 2 || snap[0].ID != newID || snap[1].ID != oldID || !snap[1].Updated.Equal(tOld) {
		t.Fatalf("initial vault order/updated: %+v", snap)
	}

	// Neither an incomplete append nor the completed rename is a new turn.
	appendFile(t, oldPath, `{"type":"custom-title","sessionId":"`+oldID+`","timestamp":"2026-11-30T10:00:00Z",`)
	ix.SyncNativeTitle(ctx, "claude", claudeHome, oldID, oldPath)
	if snap, _ := ix.Snapshot(); len(snap) != 2 || snap[1].ID != oldID || !snap[1].Updated.Equal(tOld) {
		t.Fatalf("partial rename reordered vault: %+v", snap)
	}
	appendFile(t, oldPath, `"customTitle":"旧会话改名"}`+"\n")
	ix.SyncNativeTitle(ctx, "claude", claudeHome, oldID, oldPath)

	snap, _ = ix.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("snapshot after rename: %+v", snap)
	}
	if snap[0].ID != newID || snap[1].ID != oldID {
		t.Fatalf("title-only append reordered vault: [0]=%s(%v) [1]=%s(%v)", snap[0].ID, snap[0].Updated, snap[1].ID, snap[1].Updated)
	}
	if snap[1].Title != "旧会话改名" || !snap[1].Updated.Equal(tOld) {
		t.Fatalf("old session after title-only append: title=%q updated=%v want %v", snap[1].Title, snap[1].Updated, tOld)
	}

	// Cold scan of a file ending with custom-title must also preserve its original Updated timestamp.
	coldIx := New(Options{
		ClaudeHomes: []string{claudeHome},
		CodexHomes:  []string{filepath.Join(home, ".codex")},
		CacheDir:    filepath.Join(cacheDir, "cold"),
	})
	if err := coldIx.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	coldSnap, _ := coldIx.Snapshot()
	if len(coldSnap) != 2 || coldSnap[0].ID != newID || coldSnap[1].ID != oldID || !coldSnap[1].Updated.Equal(tOld) || coldSnap[1].Title != "旧会话改名" {
		t.Fatalf("cold scan trailing custom-title altered order/updated: %+v", coldSnap)
	}

	// Appending a real user turn DOES bump Updated.
	appendFile(t, oldPath, `{"type":"user","sessionId":"`+oldID+`","cwd":"/w","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"real turn"}}`+"\n")
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	snap, _ = ix.Snapshot()
	if len(snap) != 2 || snap[0].ID != oldID || !snap[0].Updated.After(tNew) {
		t.Fatalf("real user turn did not bump Updated/order: %+v", snap)
	}
}

func TestSyncNativeTitleBusyScanGateQueuesRefresh(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	claudeHome := filepath.Join(home, ".claude")
	sid := "c1a00010-0000-4000-8000-000000000001"
	p := filepath.Join(claudeHome, "projects", "-w", sid+".jsonl")
	writeFile(t, p, `{"type":"user","sessionId":"`+sid+`","cwd":"/w","timestamp":"2026-11-01T10:00:00Z","message":{"role":"user","content":"busy test"}}`+"\n")
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	appendFile(t, p, `{"type":"custom-title","sessionId":"`+sid+`","customTitle":"忙时新标题"}`+"\n")

	// Simulate a non-Refresh scanGate holder (e.g. Touch / List / peek with vaultQueued == false).
	gate := ix.scanSlot()
	<-gate
	done := make(chan struct{})
	go func() {
		ix.SyncNativeTitle(ctx, "claude", claudeHome, sid, p)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		gate <- struct{}{}
		t.Fatal("SyncNativeTitle blocked while scanGate was held")
	}
	gate <- struct{}{}

	deadline := time.Now().Add(5 * time.Second)
	for {
		snap, status := ix.Snapshot()
		if !status.Scanning && len(snap) == 1 && snap[0].Title == "忙时新标题" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued refresh after busy scanGate did not publish new title: snap=%+v status=%+v", snap, status)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestCodexThreadSpawnWithoutParentThreadIDIsNonRoot(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	dayDir := filepath.Join(home, ".codex", "sessions", "2026", "11", "20")
	prompt := `{"type":"response_item","timestamp":"2026-11-20T10:00:02Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}` + "\n"

	rollouts := []struct {
		name     string
		id       string
		meta     string
		wantRoot bool
	}{
		{
			name:     "root-cli",
			id:       "0199bbbb-0000-7000-8000-000000000001",
			meta:     `{"type":"session_meta","timestamp":"2026-11-20T10:00:00Z","payload":{"id":"0199bbbb-0000-7000-8000-000000000001","cwd":"/work/repo","source":"cli"}}`,
			wantRoot: true,
		},
		{
			name:     "subagent-wire-no-parent-id",
			id:       "0199bbbb-0000-7000-8000-000000000002",
			meta:     `{"type":"session_meta","timestamp":"2026-11-20T10:00:00Z","payload":{"id":"0199bbbb-0000-7000-8000-000000000002","cwd":"/work/repo","source":{"subagent":{"thread_spawn":{"agent_path":"/root/worker"}}}}}`,
			wantRoot: false,
		},
		{
			name:     "subagent-wire-empty-thread-spawn",
			id:       "0199bbbb-0000-7000-8000-000000000003",
			meta:     `{"type":"session_meta","timestamp":"2026-11-20T10:00:00Z","payload":{"id":"0199bbbb-0000-7000-8000-000000000003","cwd":"/work/repo","source":{"subagent":{"thread_spawn":{}}}}}`,
			wantRoot: false,
		},
		{
			name:     "subagent-fallback-no-parent-id",
			id:       "0199bbbb-0000-7000-8000-000000000004",
			meta:     `{"type":"session_meta","timestamp":"2026-11-20T10:00:00Z","payload":{"id":"0199bbbb-0000-7000-8000-000000000004","cwd":"/work/repo","originator":123,"source":{"subagent":{"thread_spawn":{"agent_path":"/root/worker"}}}}}`,
			wantRoot: false,
		},
		{
			name:     "root-null-thread-spawn-wire",
			id:       "0199bbbb-0000-7000-8000-000000000005",
			meta:     `{"type":"session_meta","timestamp":"2026-11-20T10:00:00Z","payload":{"id":"0199bbbb-0000-7000-8000-000000000005","cwd":"/work/repo","source":{"subagent":{"thread_spawn":null}}}}`,
			wantRoot: true,
		},
		{
			name:     "root-non-object-subagent-wire",
			id:       "0199bbbb-0000-7000-8000-000000000006",
			meta:     `{"type":"session_meta","timestamp":"2026-11-20T10:00:00Z","payload":{"id":"0199bbbb-0000-7000-8000-000000000006","cwd":"/work/repo","source":{"subagent":"review"}}}`,
			wantRoot: true,
		},
		{
			name:     "root-null-thread-spawn-fallback",
			id:       "0199bbbb-0000-7000-8000-000000000007",
			meta:     `{"type":"session_meta","timestamp":"2026-11-20T10:00:00Z","payload":{"id":"0199bbbb-0000-7000-8000-000000000007","cwd":"/work/repo","originator":123,"source":{"subagent":{"thread_spawn":null}}}}`,
			wantRoot: true,
		},
	}

	wantIDs := map[string]bool{}
	for _, r := range rollouts {
		writeFile(t, filepath.Join(dayDir, "rollout-"+r.name+".jsonl"), r.meta+"\n"+prompt)
		if r.wantRoot {
			wantIDs[r.id] = true
		}
		// Verify direct parity between parseLine (wire/fallback) and parseLineObject (untyped).
		stTyped := &fileState{Engine: "codex"}
		stUntyped := &fileState{Engine: "codex"}
		parseLine("codex", stTyped, []byte(r.meta))
		parseLineObject("codex", stUntyped, []byte(r.meta))
		if stTyped.Root != r.wantRoot || stUntyped.Root != r.wantRoot {
			t.Fatalf("%s: Root typed=%v untyped=%v, want %v", r.name, stTyped.Root, stUntyped.Root, r.wantRoot)
		}
	}

	list, err := ix.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	checkIDs := func(label string, got []Session) {
		t.Helper()
		if len(got) != len(wantIDs) {
			t.Fatalf("%s len=%d (%+v), want %d", label, len(got), got, len(wantIDs))
		}
		for _, s := range got {
			if !wantIDs[s.ID] {
				t.Fatalf("%s leaked non-root session %q", label, s.ID)
			}
		}
	}
	checkIDs("List", list)
	snap, _ := ix.Snapshot()
	checkIDs("Snapshot", snap)
}

package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestVaultIncremental(t *testing.T) {
	ix, home, cache := newIndex(t)
	ctx := context.Background()
	claude := filepath.Join(home, ".claude", "projects", "-work", "local.jsonl")
	writeFile(t, claude, `{"type":"user","sessionId":"local","cwd":"/work","message":{"role":"user","content":"first prompt"}}`+"\n"+strings.Repeat("{\"type\":\"progress\"}\n", 1000))
	empty := filepath.Join(home, ".claude", "projects", "-work", "empty.jsonl")
	writeFile(t, empty, `{"type":"system","sessionId":"empty","cwd":"/work"}`+"\n")
	wrapper := filepath.Join(home, "mycc")
	t.Setenv("CLAUDE_CONFIG_DIR", wrapper)
	writeFile(t, filepath.Join(wrapper, "projects", "-work", "wrapper.jsonl"), `{"type":"user","sessionId":"wrapper","cwd":"/work","message":{"role":"user","content":"wrapper prompt"}}`+"\n")
	codexHome := filepath.Join(home, "codex-wrapper")
	t.Setenv("CODEX_HOME", codexHome)
	for _, h := range []string{filepath.Join(home, ".codex"), codexHome} {
		id := "codex"
		if h == codexHome {
			id = "codex-wrapper"
		}
		writeFile(t, filepath.Join(h, "sessions", "2026", "11", "10", "rollout-"+id+".jsonl"), `{"type":"session_meta","payload":{"id":"`+id+`","cwd":"/work","source":"cli"}}`+"\n"+`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex prompt"}]}}`+"\n")
	}
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	all, status := ix.Snapshot()
	if len(all) != 5 || status.Scanning || status.Scanned != 5 || status.Total != 5 {
		t.Fatalf("snapshot=%+v status=%+v", all, status)
	}
	var calls int
	saved := recordReader
	recordReader = func(f *os.File) io.Reader { calls++; return f }
	defer func() { recordReader = saved }()
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("unchanged files decoded again: %d", calls)
	}
	before := ix.states[claude].Offset
	appendFile(t, claude, `{"type":"user","sessionId":"local","cwd":"/work","message":{"role":"user","content":"latest prompt"}}`+"\n")
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || ix.states[claude].Offset <= before {
		t.Fatalf("append read calls=%d before=%d after=%d", calls, before, ix.states[claude].Offset)
	}
	all, _ = ix.Snapshot()
	for _, s := range all {
		if s.ID == "local" && (s.Messages != 2 || s.FirstPrompt != "first prompt" || s.RecentPrompt != "latest prompt") {
			t.Fatalf("prompts: %+v", s)
		}
		if s.ID == "empty" && (!s.Empty || s.CWD != "/work") {
			t.Fatalf("empty: %+v", s)
		}
	}
	if err := os.Remove(claude); err != nil {
		t.Fatal(err)
	}
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	cached, _ := loadCache(filepath.Join(cache, "index.json"))
	if cached[claude] != nil {
		t.Fatal("removed transcript survives in persistent cache")
	}
}

func TestVaultSnapshot(t *testing.T) {
	ix, home, _ := newIndex(t)
	writeFile(t, filepath.Join(home, ".claude", "projects", "-work", "cold.jsonl"), `{"type":"user","sessionId":"cold","cwd":"/work","message":{"role":"user","content":"cold prompt"}}`+"\n")
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	saved := recordReader
	recordReader = func(f *os.File) io.Reader {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return f
	}
	defer func() { recordReader = saved }()
	ix.Refresh(context.Background(), false)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("scan did not start")
	}
	done := make(chan ScanStatus, 1)
	go func() { _, s := ix.Snapshot(); done <- s }()
	select {
	case status := <-done:
		if !status.Scanning {
			t.Fatal("cold scan progress missing")
		}
	case <-time.After(200 * time.Millisecond):
		close(release)
		t.Fatal("snapshot blocked behind scanner")
	}
	for i := 0; i < 10; i++ {
		ix.Refresh(context.Background(), true)
	}
	close(release)
	deadline := time.After(3 * time.Second)
	for {
		list, status := ix.Snapshot()
		if !status.Scanning {
			if len(list) != 1 || calls.Load() != 1 {
				t.Fatalf("scans not coalesced: %+v calls=%d", list, calls.Load())
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("scan did not finish")
		case <-time.After(time.Millisecond):
		}
	}
	ix.Refresh(context.Background(), false)
	if _, s := ix.Snapshot(); s.Scanning {
		t.Fatal("reopening a fresh vault started another scan")
	}
}

func TestVaultRefreshRetainsTitleInvalidationDuringScan(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	id := "quiet-title"
	path := filepath.Join(home, ".codex", "sessions", "2026", "11", "13", "rollout.jsonl")
	index := filepath.Join(home, ".codex", "session_index.jsonl")
	writeFile(t, path, `{"type":"session_meta","payload":{"id":"`+id+`","cwd":"/work"}}`+"\n")
	writeFile(t, index, `{"id":"`+id+`","thread_name":"旧原生标题"}`+"\n")
	entered, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	saved := recordReader
	recordReader = func(f *os.File) io.Reader {
		if f.Name() == path && once.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return f
	}
	defer func() { recordReader = saved }()
	done := ix.Refresh(ctx, false)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("initial scan did not reach the rollout")
	}
	// The ongoing scan has already read the title index. A forced refresh
	// must survive it; otherwise the stale publish is cached for 30 seconds.
	writeFile(t, index, `{"id":"`+id+`","thread_name":"静默更新后的完整原生标题"}`+"\n")
	for range 5 {
		if ix.Refresh(ctx, true) != done {
			t.Error("a coalesced refresh must join the original scan")
		}
	}
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("coalesced title refresh did not finish")
	}
	list, status := ix.Snapshot()
	if status.Scanning || len(list) != 1 || list[0].NativeTitle != "静默更新后的完整原生标题" {
		t.Fatalf("title invalidation lost under fresh snapshot TTL: %+v %+v", list, status)
	}
	if ix.Refresh(ctx, false) != nil {
		t.Error("no wait for an up-to-date snapshot")
	}
}

func TestVaultDelete(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			ix, home, _ := newIndex(t)
			ix.opts.TrashDir = filepath.Join(t.TempDir(), "trash")
			id := "owned-session"
			var p, content string
			if engine == "claude" {
				p = filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
				content = `{"type":"user","sessionId":"` + id + `","cwd":"/work","message":{"role":"user","content":"owned prompt"}}` + "\n"
			} else {
				p = filepath.Join(home, ".codex", "sessions", "rollout.jsonl")
				content = `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"/work"}}` + "\n" + `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"owned prompt"}]}}` + "\n"
			}
			writeFile(t, p, content)
			if err := ix.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			list, _ := ix.Snapshot()
			if len(list) != 1 {
				t.Fatal(list)
			}
			otherEngine, otherHome := list[0], list[0]
			otherEngine.Engine = map[string]string{"claude": "codex", "codex": "claude"}[engine]
			otherHome.Home = filepath.Join(home, "other-native-home")
			for _, confirm := range []struct{ name, source string }{
				{"missing", ""}, {"forged", "forged-source"},
				{"other engine", SessionSource(otherEngine)}, {"other native home", SessionSource(otherHome)},
			} {
				t.Run(confirm.name, func(t *testing.T) {
					if _, err := ix.Delete(context.Background(), engine, id, confirm.source, nil); !errors.Is(err, ErrDeleteSourceChanged) {
						t.Fatalf("unconfirmed native source: %v", err)
					}
					if got, err := os.ReadFile(p); err != nil || string(got) != content {
						t.Fatalf("refused deletion changed native record: %q, %v", got, err)
					}
					if trash, err := ix.ListTrash(0, 100); err != nil || trash.Total != 0 {
						t.Fatalf("refused deletion created receipt: %+v, %v", trash, err)
					}
				})
			}
			external := filepath.Join(home, "outside.jsonl")
			writeFile(t, external, content)
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(external, p); err != nil {
				t.Fatal(err)
			}
			if _, err := ix.Delete(context.Background(), engine, id, SessionSource(list[0]), nil); !errors.Is(err, ErrUnownedRecord) {
				t.Fatalf("symlink delete: %v", err)
			}
			if _, err := os.Stat(external); err != nil {
				t.Fatal("unowned record touched", err)
			}
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(external, p); err != nil {
				t.Fatal(err)
			}
			if _, err := LocalRecord(list[0]); !errors.Is(err, ErrUnownedRecord) {
				t.Fatalf("hardlink ownership: %v", err)
			}
			if _, err := ix.Delete(context.Background(), engine, id, SessionSource(list[0]), nil); !errors.Is(err, ErrUnownedRecord) {
				t.Fatalf("hardlink deletion: %v", err)
			}
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			writeFile(t, p, content)
			if err := ix.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			appendFile(t, p, "{}\n")
			if _, err := ix.Delete(context.Background(), engine, id, SessionSource(list[0]), nil); !errors.Is(err, ErrUnownedRecord) {
				t.Fatalf("changed record delete: %v", err)
			}
			if err := ix.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := ix.Delete(context.Background(), engine, id, SessionSource(list[0]), nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("transcript still exists: %v", err)
			}
			if list, _ := ix.Snapshot(); len(list) != 0 {
				t.Fatal("deleted session still published")
			}
		})
	}
	t.Run("empty Claude record", func(t *testing.T) {
		ix, home, _ := newIndex(t)
		file := filepath.Join(home, ".claude", "projects", "-work", "empty-local.jsonl")
		writeFile(t, file, "")
		if err := ix.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		list, _ := ix.Snapshot()
		if len(list) != 1 || !list[0].Empty {
			t.Fatal("empty native file missing", list)
		}
		if _, err := ix.Delete(context.Background(), "claude", "empty-local", SessionSource(list[0]), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal("empty local record was not deleted", err)
		}

	})
}

// A restarted daemon publishes all cached rows while checking thousands of
// files. A partially finished scan may add rows, never hide the cached tail.
func TestVaultCachedPublication(t *testing.T) {
	ix, home, cache := newIndex(t)
	const count = 2048
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("cached-%04d", i)
		p := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
		writeFile(t, p, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"cached prompt"}}`+"\n")
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	appendFile(t, filepath.Join(home, ".claude", "projects", "-work", "cached-0032.jsonl"), "{}\n")
	fresh := New(Options{CacheDir: cache})
	entered, release := make(chan struct{}), make(chan struct{})
	saved := recordReader
	recordReader = func(f *os.File) io.Reader { close(entered); <-release; return f }
	done := make(chan error, 1)
	go func() { done <- fresh.Scan(context.Background()) }()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-done
		recordReader = saved
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("cached scan did not reach changed file")
	}
	list, status := fresh.Snapshot()
	if len(list) != count || status.Scanned != 32 || !status.Scanning {
		t.Fatalf("cached tail disappeared: rows=%d status=%+v", len(list), status)
	}
}

func TestCodexMetaIDBounds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeFile(t, path, `{"type":"session_meta","payload":{"id":"bounded-id","cwd":"/work"}}`+"\n")
	if got := codexMetaID(path); got != "bounded-id" {
		t.Fatal(got)
	}
	// A malformed oversized metadata line is bounded like every index record.
	writeFile(t, path, `{"type":"session_meta","payload":{"id":"oversized","padding":"`+strings.Repeat("x", maxRecord)+`"}}`+"\n")
	if got := codexMetaID(path); got != "" {
		t.Fatalf("oversized header accepted: %q", got)
	}
}

func TestUpdateTruncatedZeroByteKeepsEmptyHeadAndHeadHashFilePreservesOffset(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	p := filepath.Join(home, ".claude", "projects", "-work", "trunc.jsonl")
	writeFile(t, p, `{"type":"user","sessionId":"trunc","cwd":"/work","message":{"role":"user","content":"hello"}}`+"\n")
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if st := ix.states[p]; st == nil || st.Head == "" || st.Offset == 0 {
		t.Fatalf("initial state: %+v", st)
	}
	// Verify headHashFile matches headHash and does not disturb file offset.
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Seek(10, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	hFile, err := headHashFile(f)
	if err != nil {
		t.Fatal(err)
	}
	pos, err := f.Seek(0, io.SeekCurrent)
	if err != nil || pos != 10 {
		t.Fatalf("headHashFile moved offset to %d (err=%v)", pos, err)
	}
	hPath, err := headHash(p)
	if err != nil || hPath != hFile {
		t.Fatalf("headHash=%q headHashFile=%q err=%v", hPath, hFile, err)
	}
	// Truncate to 0 bytes: Head must be cleared to "".
	writeFile(t, p, "")
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if st := ix.states[p]; st == nil || st.Head != "" || st.Offset != 0 || st.Size != 0 {
		t.Fatalf("truncated 0-byte state should keep empty Head: %+v", st)
	}
}

package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestWriteNativeTitleClaude(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".claude")
	cwd := "/work/project"
	sid := "11111111-2222-4333-8444-555555555555"
	tr := filepath.Join(home, "projects", ClaudeProjectPath(cwd), sid+".jsonl")

	// 1. Transcript absent -> ErrNativeTranscriptPending and NEVER fabricates file/dir.
	target := NativeTitleTarget{
		Engine:     "claude",
		NativeHome: home,
		SessionID:  sid,
		Transcript: tr,
		CWD:        cwd,
	}
	written, err := WriteNativeTitle(target, "登录排查")
	if written || !errors.Is(err, ErrNativeTranscriptPending) {
		t.Fatalf("missing transcript: written=%v err=%v, want (false, ErrNativeTranscriptPending)", written, err)
	}
	if _, statErr := os.Stat(tr); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("must not create missing transcript: statErr=%v", statErr)
	}
	if _, statErr := os.Stat(home); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("must not create missing claude home: statErr=%v", statErr)
	}

	// Create transcript with initial prompt & ai-title.
	if err := os.MkdirAll(filepath.Dir(tr), 0o700); err != nil {
		t.Fatal(err)
	}
	initial := `{"type":"user","sessionId":"` + sid + `","cwd":"` + cwd + `","message":{"role":"user","content":"first prompt"}}` + "\n" +
		`{"type":"ai-title","sessionId":"` + sid + `","aiTitle":"自动标题"}` + "\n"
	if err := os.WriteFile(tr, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Appends exact Claude/Persona custom-title wire format (resolved via CWD when Transcript == "").
	targetByCWD := NativeTitleTarget{
		Engine:     "claude",
		NativeHome: home,
		SessionID:  sid,
		CWD:        cwd,
	}
	written, err = WriteNativeTitle(targetByCWD, "  登录排查 👩‍💻  ")
	if err != nil || !written {
		t.Fatalf("first write: written=%v err=%v", written, err)
	}
	raw, err := os.ReadFile(tr)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %q", len(lines), string(raw))
	}
	wantLine := `{"type":"custom-title","customTitle":"登录排查 👩‍💻","sessionId":"` + sid + `"}`
	if lines[2] != wantLine {
		t.Fatalf("custom-title wire format = %s, want %s", lines[2], wantLine)
	}

	// 3. Idempotent duplicate skip: exact same title does not grow the file.
	sizeBefore := len(raw)
	written, err = WriteNativeTitle(target, "登录排查 👩‍💻")
	if err != nil || written {
		t.Fatalf("duplicate write: written=%v err=%v, want (false, nil)", written, err)
	}
	if rawAfter, _ := os.ReadFile(tr); len(rawAfter) != sizeBefore {
		t.Fatalf("duplicate write modified file: before=%d after=%d", sizeBefore, len(rawAfter))
	}

	// 4. Clear with mismatched PreviousTitle or empty PreviousTitle must NOT clobber.
	for _, prev := range []string{"", "其他旧名字"} {
		tClear := target
		tClear.PreviousTitle = prev
		written, err = WriteNativeTitle(tClear, "")
		if err != nil || written {
			t.Fatalf("clear with prev=%q: written=%v err=%v, want (false, nil)", prev, written, err)
		}
	}
	if rawAfter, _ := os.ReadFile(tr); len(rawAfter) != sizeBefore {
		t.Fatalf("guarded clear modified file: before=%d after=%d", sizeBefore, len(rawAfter))
	}

	// 5. Clear with matching PreviousTitle appends {"type":"custom-title","customTitle":"","sessionId":...}\n.
	tClearMatch := target
	tClearMatch.PreviousTitle = "登录排查 👩‍💻"
	written, err = WriteNativeTitle(tClearMatch, "")
	if err != nil || !written {
		t.Fatalf("matching clear: written=%v err=%v", written, err)
	}
	raw, err = os.ReadFile(tr)
	if err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if got, want := lines[len(lines)-1], `{"type":"custom-title","customTitle":"","sessionId":"`+sid+`"}`; got != want {
		t.Fatalf("clear line = %s, want %s", got, want)
	}

	// 6. Calling clear a second time is an idempotent no-op (cur is now "").
	sizeCleared := len(raw)
	written, err = WriteNativeTitle(tClearMatch, "")
	if err != nil || written {
		t.Fatalf("second clear: written=%v err=%v, want (false, nil)", written, err)
	}
	if rawAfter, _ := os.ReadFile(tr); len(rawAfter) != sizeCleared {
		t.Fatalf("second clear modified file")
	}

	// 7. Unknown engine is a no-op returning (false, nil).
	written, err = WriteNativeTitle(NativeTitleTarget{Engine: "gemini", NativeHome: home, SessionID: sid}, "ignored")
	if err != nil || written {
		t.Fatalf("unknown engine: written=%v err=%v, want (false, nil)", written, err)
	}
}

func TestWriteNativeTitleTrailingNewlineAndMidWriteGuard(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".claude")
	cwd := "/work/midwrite"
	sid := "22222222-2222-4333-8444-555555555555"
	tr := filepath.Join(home, "projects", ClaudeProjectPath(cwd), sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(tr), 0o700); err != nil {
		t.Fatal(err)
	}
	noNL := `{"type":"user","sessionId":"` + sid + `","message":{"role":"user","content":"hi"}}`
	if err := os.WriteFile(tr, []byte(noNL), 0o600); err != nil {
		t.Fatal(err)
	}
	target := NativeTitleTarget{Engine: "claude", NativeHome: home, SessionID: sid, Transcript: tr}

	// Recently modified without trailing '\n' -> refuses without splicing.
	written, err := WriteNativeTitle(target, "不要拼接")
	if written || !errors.Is(err, ErrNativeTranscriptMidWrite) {
		t.Fatalf("recent partial line: written=%v err=%v, want (false, ErrNativeTranscriptMidWrite)", written, err)
	}
	if got, _ := os.ReadFile(tr); string(got) != noNL {
		t.Fatalf("mid-write guard altered file: %q", string(got))
	}

	// Idle file (> 500ms old) without trailing '\n' -> prepends '\n' cleanly.
	old := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(tr, old, old); err != nil {
		t.Fatal(err)
	}
	written, err = WriteNativeTitle(target, "补齐换行")
	if err != nil || !written {
		t.Fatalf("idle missing newline: written=%v err=%v", written, err)
	}
	raw, err := os.ReadFile(tr)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 valid JSONL lines, got %d: %q", len(lines), string(raw))
	}
	for i, l := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(l), &obj); err != nil {
			t.Fatalf("line %d invalid JSON: %q err=%v", i, l, err)
		}
	}
}

func TestWriteNativeTitleClaudeSecurityAndValidation(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, ".claude")
	projDir := filepath.Join(home, "projects", "-work")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "victim.jsonl")
	if err := os.WriteFile(outsideFile, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Transcript outside <home>/projects/ refused.
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: home, SessionID: "s1", Transcript: outsideFile,
	}, "evil"); written || err == nil {
		t.Fatalf("outside transcript should fail: written=%v err=%v", written, err)
	}

	// 2. Transcript directly under <home>/projects/ (missing projectDir) refused.
	directProj := filepath.Join(home, "projects", "s1.jsonl")
	if err := os.WriteFile(directProj, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: home, SessionID: "s1", Transcript: directProj,
	}, "evil"); written || err == nil {
		t.Fatalf("transcript directly under projects/ should fail: written=%v err=%v", written, err)
	}

	// 3. Symlink projectDir pointing outside refused.
	symOut := filepath.Join(home, "projects", "sym-out")
	if err := os.Symlink(outside, symOut); err != nil {
		t.Fatal(err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: home, SessionID: "s1", Transcript: filepath.Join(symOut, "victim.jsonl"),
	}, "evil"); written || err == nil {
		t.Fatalf("symlink projectDir outside should fail: written=%v err=%v", written, err)
	}

	// 4. Symlink projectDir pointing to another dir inside projects/ refused by O_NOFOLLOW.
	realTr := filepath.Join(projDir, "s1.jsonl")
	if err := os.WriteFile(realTr, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symIn := filepath.Join(home, "projects", "sym-in")
	if err := os.Symlink(projDir, symIn); err != nil {
		t.Fatal(err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: home, SessionID: "s1", Transcript: filepath.Join(symIn, "s1.jsonl"),
	}, "evil"); written || err == nil {
		t.Fatalf("symlink projectDir inside projects/ should fail: written=%v err=%v", written, err)
	}

	// 5. Symlink leaf .jsonl refused.
	symLeaf := filepath.Join(projDir, "symleaf.jsonl")
	if err := os.Symlink(outsideFile, symLeaf); err != nil {
		t.Fatal(err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: home, SessionID: "s1", Transcript: symLeaf,
	}, "evil"); written || err == nil {
		t.Fatalf("symlink leaf should fail: written=%v err=%v", written, err)
	}

	// 6. Non-regular leaf (directory and FIFO) refused without blocking.
	dirLeaf := filepath.Join(projDir, "dirleaf.jsonl")
	if err := os.Mkdir(dirLeaf, 0o700); err != nil {
		t.Fatal(err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: home, SessionID: "s1", Transcript: dirLeaf,
	}, "evil"); written || err == nil {
		t.Fatalf("directory leaf should fail: written=%v err=%v", written, err)
	}
	fifoLeaf := filepath.Join(projDir, "fifoleaf.jsonl")
	if err := unix.Mkfifo(fifoLeaf, 0o600); err != nil {
		t.Fatal(err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: home, SessionID: "s1", Transcript: fifoLeaf,
	}, "evil"); written || err == nil {
		t.Fatalf("FIFO leaf should fail: written=%v err=%v", written, err)
	}

	// Verify victim file remained untouched.
	if got, _ := os.ReadFile(outsideFile); string(got) != `{"type":"user"}`+"\n" {
		t.Fatalf("outside victim file was modified: %q", string(got))
	}

	// 7. Invalid session IDs, relative NativeHome, overlong title (>200 runes).
	for _, badID := range []string{"", ".", "..", "a..b", "a/b", `a\b`, "a\nb", "a\x00b"} {
		if _, err := WriteNativeTitle(NativeTitleTarget{
			Engine: "claude", NativeHome: home, SessionID: badID, Transcript: realTr,
		}, "ok"); err == nil {
			t.Fatalf("expected error for bad session id %q", badID)
		}
	}
	if _, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: "relative/.claude", SessionID: "s1", Transcript: realTr,
	}, "ok"); err == nil {
		t.Fatalf("expected error for relative NativeHome")
	}
	if _, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: home, SessionID: "s1", Transcript: realTr,
	}, strings.Repeat("字", 201)); err == nil {
		t.Fatalf("expected error for >200 rune title")
	}
}

func TestWriteNativeTitleCodex(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, ".codex")
	sid := "0199aaaa-0000-7000-8000-000000000099"
	target := NativeTitleTarget{Engine: "codex", NativeHome: home, SessionID: sid}

	// 1. Missing Codex home returns ErrNativeTranscriptPending and NEVER creates ~/.codex.
	written, err := WriteNativeTitle(target, "初始")
	if written || !errors.Is(err, ErrNativeTranscriptPending) {
		t.Fatalf("missing codex home: written=%v err=%v", written, err)
	}
	if _, statErr := os.Stat(home); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("must not create missing codex home: statErr=%v", statErr)
	}

	// Create real Codex home directory.
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}

	// Clearing when session_index.jsonl does not exist must be a no-op and NOT create the file.
	tClearMissing := target
	tClearMissing.PreviousTitle = "旧标题"
	written, err = WriteNativeTitle(tClearMissing, "")
	if err != nil || written {
		t.Fatalf("clear missing index: written=%v err=%v", written, err)
	}
	idxPath := filepath.Join(home, "session_index.jsonl")
	if _, statErr := os.Stat(idxPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("clear must not fabricate session_index.jsonl: statErr=%v", statErr)
	}

	// 2. First write creates session_index.jsonl and appends exact Codex wire format.
	written, err = WriteNativeTitle(target, "构建修复")
	if err != nil || !written {
		t.Fatalf("first codex write: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(home, sid); got != "构建修复" {
		t.Fatalf("codexThreadTitle = %q, want 构建修复", got)
	}
	raw, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		ID         string `json:"id"`
		ThreadName string `json:"thread_name"`
		UpdatedAt  string `json:"updated_at"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &row); err != nil {
		t.Fatalf("unmarshal codex row: %v (%q)", err, string(raw))
	}
	if row.ID != sid || row.ThreadName != "构建修复" {
		t.Fatalf("unexpected codex row: %+v", row)
	}
	if _, err := time.Parse(time.RFC3339Nano, row.UpdatedAt); err != nil {
		t.Fatalf("invalid updated_at %q: %v", row.UpdatedAt, err)
	}

	// 3. Idempotent duplicate skip.
	sizeBefore := len(raw)
	written, err = WriteNativeTitle(target, "构建修复")
	if err != nil || written {
		t.Fatalf("duplicate codex write: written=%v err=%v", written, err)
	}
	if rawAfter, _ := os.ReadFile(idxPath); len(rawAfter) != sizeBefore {
		t.Fatalf("duplicate codex write grew file")
	}

	// 4. Cache invalidation: prime cache, rename, immediate read sees new title.
	if got := codexThreadTitle(home, sid); got != "构建修复" {
		t.Fatalf("prime cache = %q", got)
	}
	written, err = WriteNativeTitle(target, "构建修复 v2")
	if err != nil || !written {
		t.Fatalf("second codex write: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(home, sid); got != "构建修复 v2" {
		t.Fatalf("codexThreadTitle after write = %q, want 构建修复 v2", got)
	}

	// 5. Guarded clear: wrong PreviousTitle does NOT clobber; matching PreviousTitle clears.
	tWrong := target
	tWrong.PreviousTitle = "构建修复"
	written, err = WriteNativeTitle(tWrong, "")
	if err != nil || written {
		t.Fatalf("clear with wrong PreviousTitle: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(home, sid); got != "构建修复 v2" {
		t.Fatalf("guarded clear clobbered title: %q", got)
	}

	// Add a second session entry to verify atomic clear preserves other sessions verbatim (T12).
	otherSID := "0199bbbb-0000-7000-8000-000000000088"
	otherLine := `{"id":"` + otherSID + `","thread_name":"其他会话","updated_at":"2026-12-01T00:00:00Z"}`
	if f, err := os.OpenFile(idxPath, os.O_APPEND|os.O_WRONLY, 0o600); err != nil {
		t.Fatal(err)
	} else {
		if _, err := f.WriteString(otherLine + "\n"); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
	}

	tMatch := target
	tMatch.PreviousTitle = "构建修复 v2"
	written, err = WriteNativeTitle(tMatch, "")
	if err != nil || !written {
		t.Fatalf("clear with matching PreviousTitle: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(home, sid); got != "" {
		t.Fatalf("codexThreadTitle after clear = %q, want empty", got)
	}
	if got := codexThreadTitle(home, otherSID); got != "其他会话" {
		t.Fatalf("other session title after clear = %q, want 其他会话", got)
	}
	rawAfterClear, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawAfterClear), sid) {
		t.Fatalf("cleared codex session still present in session_index.jsonl: %s", string(rawAfterClear))
	}
	if !strings.Contains(string(rawAfterClear), otherLine+"\n") {
		t.Fatalf("other codex session line not preserved verbatim: %s", string(rawAfterClear))
	}

	// 6. Symlink session_index.jsonl refused.
	victim := filepath.Join(base, "victim.jsonl")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(idxPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, idxPath); err != nil {
		t.Fatal(err)
	}
	if written, err := WriteNativeTitle(target, "evil"); written || err == nil {
		t.Fatalf("symlink session_index.jsonl should fail: written=%v err=%v", written, err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "keep\n" {
		t.Fatalf("victim file modified via symlink: %q", string(got))
	}
}

func TestWriteNativeTitleConcurrentWritesValidJSONL(t *testing.T) {
	base := t.TempDir()

	// Claude concurrent writes
	claudeHome := filepath.Join(base, ".claude")
	sidC := "33333333-2222-4333-8444-555555555555"
	tr := filepath.Join(claudeHome, "projects", "-work", sidC+".jsonl")
	if err := os.MkdirAll(filepath.Dir(tr), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tr, []byte(`{"type":"user","sessionId":"`+sidC+`","message":{"role":"user","content":"hi"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Codex concurrent writes
	codexHome := filepath.Join(base, ".codex")
	sidX := "44444444-2222-4333-8444-555555555555"
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}

	const workers = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := range workers {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			_, err := WriteNativeTitle(NativeTitleTarget{
				Engine: "claude", NativeHome: claudeHome, SessionID: sidC, Transcript: tr,
			}, fmt.Sprintf("claude-title-%d", n))
			if err != nil {
				errs <- err
			}
		}(i)
		go func(n int) {
			defer wg.Done()
			_, err := WriteNativeTitle(NativeTitleTarget{
				Engine: "codex", NativeHome: codexHome, SessionID: sidX,
			}, fmt.Sprintf("codex-title-%d", n))
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent WriteNativeTitle failed: %v", err)
	}

	for _, path := range []string{tr, filepath.Join(codexHome, "session_index.jsonl")} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) == 0 || raw[len(raw)-1] != '\n' {
			t.Fatalf("%s missing trailing newline", path)
		}
		for i, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				t.Fatalf("%s line %d invalid JSON: %q err=%v", path, i, line, err)
			}
		}
	}
}

func TestClaudeCustomTitleClearSemantics(t *testing.T) {
	// 1. Unit check on claudeTitles.apply
	var ct claudeTitles
	ct.apply(object{"type": "ai-title", "aiTitle": "AI 自动标题"})
	ct.apply(object{"type": "custom-title", "customTitle": "手动标题"})
	if ct.title() != "手动标题" || ct.customTitle != "手动标题" {
		t.Fatalf("after custom-title: %+v", ct)
	}
	// Missing customTitle key or non-string must NOT clear.
	ct.apply(object{"type": "custom-title"})
	ct.apply(object{"type": "custom-title", "customTitle": nil})
	if ct.title() != "手动标题" || ct.customTitle != "手动标题" {
		t.Fatalf("missing/null customTitle cleared title: %+v", ct)
	}
	// Explicit empty string clears customTitle and restores ai-title.
	ct.apply(object{"type": "custom-title", "customTitle": ""})
	if ct.customTitle != "" || ct.title() != "AI 自动标题" {
		t.Fatalf("empty customTitle did not clear and fallback to ai-title: %+v", ct)
	}

	// 2. Full Loader.Load (applyWire path): ai-title fallback and prompt fallback.
	home := filepath.Join(t.TempDir(), ".claude")
	cwd := "/work/clear-test"
	sidWithAI := "55555555-2222-4333-8444-555555555551"
	trAI := filepath.Join(home, "projects", ClaudeProjectPath(cwd), sidWithAI+".jsonl")
	if err := os.MkdirAll(filepath.Dir(trAI), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLines(t, trAI,
		object{"type": "user", "sessionId": sidWithAI, "cwd": cwd, "message": object{"role": "user", "content": "帮我修一下测试"}},
		object{"type": "ai-title", "sessionId": sidWithAI, "aiTitle": "修测试的自动标题"},
		object{"type": "custom-title", "sessionId": sidWithAI, "customTitle": "我的自定义名"},
		object{"type": "custom-title", "sessionId": sidWithAI}, // missing customTitle key -> ignored
	)
	m := model.Manifest{
		ID:            "run-clear-ai",
		CWD:           cwd,
		RootSessionID: sidWithAI,
		Transcript:    trAI,
		NativeHome:    home,
		Profile:       model.Profile{Name: "claude", Engine: "claude"},
	}
	var l Loader
	snap := l.Load(m)
	if snap.Title != "我的自定义名" || !snap.TitleManual {
		t.Fatalf("before clear: title=%q manual=%v", snap.Title, snap.TitleManual)
	}
	// Append explicit clear record.
	f, err := os.OpenFile(trAI, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"custom-title","customTitle":"","sessionId":"` + sidWithAI + `"}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	snap, ok := l.Refresh(m)
	if !ok {
		snap = l.Load(m)
	}
	if snap.Title != "修测试的自动标题" || snap.TitleManual {
		t.Fatalf("after clear with ai-title: title=%q manual=%v", snap.Title, snap.TitleManual)
	}

	// Without ai-title or summary, clearing custom-title yields empty snapshot Title (so UI falls back to first prompt).
	sidNoAI := "55555555-2222-4333-8444-555555555552"
	trNoAI := filepath.Join(home, "projects", ClaudeProjectPath(cwd), sidNoAI+".jsonl")
	writeLines(t, trNoAI,
		object{"type": "user", "sessionId": sidNoAI, "cwd": cwd, "message": object{"role": "user", "content": "只有首条提问"}},
		object{"type": "custom-title", "sessionId": sidNoAI, "customTitle": "临时名"},
		object{"type": "custom-title", "sessionId": sidNoAI, "customTitle": ""},
	)
	mNoAI := m
	mNoAI.ID = "run-clear-noai"
	mNoAI.RootSessionID = sidNoAI
	mNoAI.Transcript = trNoAI
	var lNoAI Loader
	snapNoAI := lNoAI.Load(mNoAI)
	if snapNoAI.Title != "" || snapNoAI.TitleManual {
		t.Fatalf("after clear without ai-title: title=%q manual=%v, want empty/false", snapNoAI.Title, snapNoAI.TitleManual)
	}
}

func TestWriteNativeTitleExecuteOnlyAncestorAndDanglingHome(t *testing.T) {
	// 1. Dangling symlink NativeHome returns ErrNativeTranscriptPending (T01).
	base := t.TempDir()
	missingTarget := filepath.Join(base, "not-yet-created")
	danglingClaude := filepath.Join(base, "dangling-claude")
	if err := os.Symlink(missingTarget, danglingClaude); err != nil {
		t.Fatal(err)
	}
	sid := "66666666-2222-4333-8444-555555555551"
	written, err := WriteNativeTitle(NativeTitleTarget{
		Engine:     "claude",
		NativeHome: danglingClaude,
		SessionID:  sid,
		Transcript: filepath.Join(danglingClaude, "projects", "-work", sid+".jsonl"),
	}, "待创建")
	if written || !errors.Is(err, ErrNativeTranscriptPending) {
		t.Fatalf("dangling claude home: written=%v err=%v, want (false, ErrNativeTranscriptPending)", written, err)
	}
	danglingCodex := filepath.Join(base, "dangling-codex")
	if err := os.Symlink(missingTarget, danglingCodex); err != nil {
		t.Fatal(err)
	}
	written, err = WriteNativeTitle(NativeTitleTarget{
		Engine:     "codex",
		NativeHome: danglingCodex,
		SessionID:  sid,
	}, "待创建")
	if written || !errors.Is(err, ErrNativeTranscriptPending) {
		t.Fatalf("dangling codex home: written=%v err=%v, want (false, ErrNativeTranscriptPending)", written, err)
	}

	// 2. Execute-only (0111) ancestor directory works on both Claude and Codex (T01).
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0111 directory permissions")
	}
	anc := filepath.Join(base, "exec-only-ancestor")
	claudeHome := filepath.Join(anc, ".claude")
	codexHome := filepath.Join(anc, ".codex")
	tr := filepath.Join(claudeHome, "projects", "-work", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(tr), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tr, []byte(`{"type":"user","sessionId":"`+sid+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(anc, 0o111); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(anc, 0o700) }()

	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: claudeHome, SessionID: sid, Transcript: tr,
	}, "仅执行祖先目录"); err != nil || !written {
		t.Fatalf("claude under 0111 ancestor: written=%v err=%v", written, err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "codex", NativeHome: codexHome, SessionID: sid,
	}, "仅执行祖先目录"); err != nil || !written {
		t.Fatalf("codex under 0111 ancestor: written=%v err=%v", written, err)
	}
}

func TestWriteNativeTitleClaudeWalkRelSymlinkRejection(t *testing.T) {
	base := t.TempDir()
	realUserHome := filepath.Join(base, "vol", "u")
	symUserHome := filepath.Join(base, "home", "u")
	realStore := filepath.Join(base, "mnt", "store", ".claude")
	projDir := filepath.Join(realStore, "projects", "-work")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realUserHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(symUserHome), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realUserHome, symUserHome); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realStore, filepath.Join(realUserHome, ".claude")); err != nil {
		t.Fatal(err)
	}
	sid := "77777777-2222-4333-8444-555555555551"
	realTr := filepath.Join(projDir, sid+".jsonl")
	if err := os.WriteFile(realTr, []byte(`{"type":"user","sessionId":"`+sid+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symIn := filepath.Join(realStore, "projects", "sym-in")
	if err := os.Symlink(projDir, symIn); err != nil {
		t.Fatal(err)
	}

	// 1. External symlink pointing into canonical projects/-work must be refused (T02).
	evilLink := filepath.Join(base, "evil-link")
	if err := os.Symlink(projDir, evilLink); err != nil {
		t.Fatal(err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine: "claude", NativeHome: realStore, SessionID: sid, Transcript: filepath.Join(evilLink, sid+".jsonl"),
	}, "evil"); written || err == nil {
		t.Fatalf("external symlink into projects/-work should fail: written=%v err=%v", written, err)
	}

	// 2. Double-symlinked host: NativeHome via /home/u/.claude, Transcript via /vol/u/.claude/projects/...
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine:     "claude",
		NativeHome: filepath.Join(symUserHome, ".claude"),
		SessionID:  sid,
		Transcript: filepath.Join(realUserHome, ".claude", "projects", "sym-in", sid+".jsonl"),
	}, "evil"); written || err == nil {
		t.Fatalf("double-symlink sym-in should fail: written=%v err=%v", written, err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine:     "claude",
		NativeHome: filepath.Join(symUserHome, ".claude"),
		SessionID:  sid,
		Transcript: filepath.Join(realUserHome, ".claude", "projects", "-work", sid+".jsonl"),
	}, "合法双软链"); err != nil || !written {
		t.Fatalf("double-symlink real -work should succeed: written=%v err=%v", written, err)
	}

	// 3. Canonical NativeHome with $HOME-spelled Transcript (Session Vault resume case).
	t.Setenv("HOME", symUserHome)
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine:     "claude",
		NativeHome: realStore,
		SessionID:  sid,
		Transcript: filepath.Join(symUserHome, ".claude", "projects", "sym-in", sid+".jsonl"),
	}, "evil"); written || err == nil {
		t.Fatalf("$HOME-spelled sym-in should fail: written=%v err=%v", written, err)
	}
	if written, err := WriteNativeTitle(NativeTitleTarget{
		Engine:     "claude",
		NativeHome: realStore,
		SessionID:  sid,
		Transcript: filepath.Join(symUserHome, ".claude", "projects", "-work", sid+".jsonl"),
	}, "合法 HOME 拼写"); err != nil || !written {
		t.Fatalf("$HOME-spelled real -work should succeed: written=%v err=%v", written, err)
	}
}

func TestClaudeCustomTitleBackwardScanLargeTranscript(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "large.jsonl")

	var buf bytes.Buffer
	// Early valid title before huge lines.
	buf.WriteString(`{"type":"custom-title","customTitle":"早期标题","sessionId":"s1"}` + "\n")
	// Huge (>128 KiB) attachment-first line mentioning "custom-title" inside payload.
	bigNoise := `{"attachment":{"blob":"` + strings.Repeat("x", 90<<10) + `\"custom-title\"` + strings.Repeat("y", 90<<10) + `"},"type":"assistant"}` + "\n"
	buf.WriteString(bigNoise)
	// Place a valid custom-title whose needle straddles a 64 KiB boundary from EOF.
	validAtBoundary := `{"type":"custom-title","customTitle":"边界命中标题","sessionId":"s1"}` + "\n"
	buf.WriteString(validAtBoundary)
	// Sidechain & parent_tool_use_id records must be ignored.
	buf.WriteString(`{"type":"custom-title","customTitle":"侧链忽略","isSidechain":true,"sessionId":"s1"}` + "\n")
	buf.WriteString(`{"type":"custom-title","customTitle":"子工具忽略","parent_tool_use_id":"t1","sessionId":"s1"}` + "\n")
	// Pad trailing non-title data so validAtBoundary sits > 64 KiB from EOF and test exact chunk straddle too.
	pad := `{"type":"assistant","message":{"content":"` + strings.Repeat("z", 70<<10) + `"}}` + "\n"
	buf.WriteString(pad)

	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := claudeCustomTitleFromFile(f)
	f.Close()
	if err != nil || got != "边界命中标题" {
		t.Fatalf("large backward scan = (%q, %v), want (边界命中标题, nil)", got, err)
	}

	// Exact 64 KiB chunk-boundary straddle on "custom-title".
	straddlePath := filepath.Join(dir, "straddle.jsonl")
	rec := `{"type":"custom-title","customTitle":"跨块标题","sessionId":"s1"}` + "\n"
	// Trailing bytes after the middle of `"custom-title"` equal exactly 64 KiB.
	needleIdx := strings.Index(rec, `"custom-title"`)
	afterMid := len(rec) - (needleIdx + 5)
	tailNeed := (64 << 10) - afterMid
	tailLine := `{"type":"user","m":"` + strings.Repeat("a", tailNeed-len(`{"type":"user","m":""}`+"\n")) + `"}` + "\n"
	if err := os.WriteFile(straddlePath, []byte(rec+tailLine), 0o600); err != nil {
		t.Fatal(err)
	}
	sf, err := os.Open(straddlePath)
	if err != nil {
		t.Fatal(err)
	}
	got, err = claudeCustomTitleFromFile(sf)
	sf.Close()
	if err != nil || got != "跨块标题" {
		t.Fatalf("straddle backward scan = (%q, %v), want (跨块标题, nil)", got, err)
	}

	// Trailing explicit empty clear record returns "" without falling back to earlier title.
	if err := os.WriteFile(path, append(buf.Bytes(), []byte(`{"type":"custom-title","customTitle":"","sessionId":"s1"}`+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	f2, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err = claudeCustomTitleFromFile(f2)
	f2.Close()
	if err != nil || got != "" {
		t.Fatalf("trailing empty clear = (%q, %v), want (\"\", nil)", got, err)
	}
}

func TestWriteNativeTitlePreviousTitlesChain(t *testing.T) {
	base := t.TempDir()
	claudeHome := filepath.Join(base, ".claude")
	codexHome := filepath.Join(base, ".codex")
	sid := "88888888-2222-4333-8444-555555555551"
	tr := filepath.Join(claudeHome, "projects", "-work", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(tr), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tr, []byte(`{"type":"user","sessionId":"`+sid+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Claude: write "Title A", then clear with PreviousTitle="Title B" and PreviousTitles=["Title A", "Title B"].
	cTarget := NativeTitleTarget{Engine: "claude", NativeHome: claudeHome, SessionID: sid, Transcript: tr}
	if written, err := WriteNativeTitle(cTarget, "Title A"); err != nil || !written {
		t.Fatalf("claude write Title A: written=%v err=%v", written, err)
	}
	cTarget.PreviousTitle = "Title B"
	cTarget.PreviousTitles = []string{"Title A", "Title B"}
	if written, err := WriteNativeTitle(cTarget, ""); err != nil || !written {
		t.Fatalf("claude clear via PreviousTitles: written=%v err=%v", written, err)
	}

	// Codex: write "Title A", then clear via PreviousTitles.
	xTarget := NativeTitleTarget{Engine: "codex", NativeHome: codexHome, SessionID: sid}
	if written, err := WriteNativeTitle(xTarget, "Title A"); err != nil || !written {
		t.Fatalf("codex write Title A: written=%v err=%v", written, err)
	}
	xTarget.PreviousTitle = "Title B"
	xTarget.PreviousTitles = []string{"Title A", "Title B"}
	if written, err := WriteNativeTitle(xTarget, ""); err != nil || !written {
		t.Fatalf("codex clear via PreviousTitles: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(codexHome, sid); got != "" {
		t.Fatalf("codex title after PreviousTitles clear = %q, want empty", got)
	}
}

func TestLoaderApplyNativeTitleFrozenEndedRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))

	// 1. Frozen exited Claude run: ignores external post-exit append, reflects ApplyNativeTitle.
	claudeHome := filepath.Join(home, ".claude")
	cwd := "/work/frozen-test"
	sidC := "99999999-2222-4333-8444-555555555551"
	trC := filepath.Join(claudeHome, "projects", ClaudeProjectPath(cwd), sidC+".jsonl")
	if err := os.MkdirAll(filepath.Dir(trC), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLines(t, trC,
		object{"type": "user", "sessionId": sidC, "cwd": cwd, "timestamp": "2026-12-01T00:00:00Z", "message": object{"role": "user", "content": "hello"}},
		object{"type": "ai-title", "sessionId": sidC, "aiTitle": "自动标题"},
		object{"type": "custom-title", "sessionId": sidC, "customTitle": "临时名"},
	)
	exited := time.Now().Add(-30 * time.Second)
	mC := model.Manifest{
		Version: 1, ID: store.NewID(), CWD: cwd, LaunchID: "L1",
		RootSessionID: sidC, Transcript: trC, NativeHome: claudeHome,
		Profile: model.Profile{Name: "claude", Engine: "claude"},
	}
	if err := store.Create(mC); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(mC.ID, "runtime.json", model.Runtime{LaunchID: "L1", Started: exited.Add(-time.Minute), Exited: &exited}); err != nil {
		t.Fatal(err)
	}
	var lC Loader
	snapC := lC.Load(mC)
	if !lC.state.nativeFrozen || snapC.Title != "临时名" || !snapC.TitleManual {
		t.Fatalf("initial frozen claude: frozen=%v title=%q manual=%v", lC.state.nativeFrozen, snapC.Title, snapC.TitleManual)
	}
	// External post-exit title append stays ignored while frozen.
	if f, err := os.OpenFile(trC, os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		_, _ = f.WriteString(`{"type":"custom-title","customTitle":"外部续聊标题","sessionId":"` + sidC + `"}` + "\n")
		f.Close()
	}
	snapExt, ok := lC.Refresh(mC)
	if !ok || snapExt.Title != "临时名" {
		t.Fatalf("frozen claude should ignore external post-exit title: ok=%v title=%q", ok, snapExt.Title)
	}
	// Argo's own ApplyNativeTitle clear restores ai-title and changes Revision.
	lC.ApplyNativeTitle("claude", sidC, "")
	snapCleared, ok := lC.Refresh(mC)
	if !ok || snapCleared.Title != "自动标题" || snapCleared.TitleManual || snapCleared.Revision == snapC.Revision {
		t.Fatalf("after ApplyNativeTitle clear: ok=%v title=%q manual=%v revSame=%v", ok, snapCleared.Title, snapCleared.TitleManual, snapCleared.Revision == snapC.Revision)
	}
	lC.ApplyNativeTitle("claude", sidC, "Argo新名")
	snapRenamed, ok := lC.Refresh(mC)
	if !ok || snapRenamed.Title != "Argo新名" || !snapRenamed.TitleManual {
		t.Fatalf("after ApplyNativeTitle rename: ok=%v title=%q manual=%v", ok, snapRenamed.Title, snapRenamed.TitleManual)
	}

	// 2. Frozen exited Codex run.
	codexHome := filepath.Join(home, ".codex")
	sidX := "0199dddd-0000-7000-8000-000000000044"
	rollout := filepath.Join(codexHome, "sessions", "2026", "12", "01", "rollout-"+sidX+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLines(t, rollout,
		object{"type": "session_meta", "timestamp": "2026-12-01T00:00:00Z", "payload": object{"id": sidX, "cwd": cwd}},
	)
	if err := os.WriteFile(filepath.Join(codexHome, "session_index.jsonl"), []byte(`{"id":"`+sidX+`","thread_name":"Codex旧名","updated_at":"2026-12-01T00:00:01Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mX := model.Manifest{
		Version: 1, ID: store.NewID(), CWD: cwd, LaunchID: "L1",
		RootSessionID: sidX, Transcript: rollout, NativeHome: codexHome,
		Profile: model.Profile{Name: "codex", Engine: "codex"},
	}
	if err := store.Create(mX); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(mX.ID, "runtime.json", model.Runtime{LaunchID: "L1", Started: exited.Add(-time.Minute), Exited: &exited}); err != nil {
		t.Fatal(err)
	}
	var lX Loader
	snapX := lX.Load(mX)
	if !lX.state.nativeFrozen || snapX.Title != "Codex旧名" {
		t.Fatalf("initial frozen codex: frozen=%v title=%q", lX.state.nativeFrozen, snapX.Title)
	}
	lX.ApplyNativeTitle("codex", sidX, "")
	snapXCleared, ok := lX.Refresh(mX)
	if !ok || snapXCleared.Title != "" || snapXCleared.Revision == snapX.Revision {
		t.Fatalf("codex after ApplyNativeTitle clear: ok=%v title=%q revSame=%v", ok, snapXCleared.Title, snapXCleared.Revision == snapX.Revision)
	}
	lX.ApplyNativeTitle("codex", sidX, "Codex新名")
	snapXRename, ok := lX.Refresh(mX)
	if !ok || snapXRename.Title != "Codex新名" {
		t.Fatalf("codex after ApplyNativeTitle rename: ok=%v title=%q", ok, snapXRename.Title)
	}
}

type recordedCodexAppServerRPC struct {
	Method string
	Params map[string]any
	HasID  bool
}

func shortTestDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type fakeCodexNameSetReply func(params map[string]any) (result any, code int, message string)

// startFakeCodexAppServer serves Codex's WebSocket-framed JSON-RPC control
// protocol on a Unix socket and records every request it receives.
func startFakeCodexAppServer(t *testing.T, socketPath, home string, nameSet fakeCodexNameSetReply) func() []recordedCodexAppServerRPC {
	t.Helper()
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []recordedCodexAppServerRPC
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params map[string]any  `json:"params"`
			}
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			hasID := len(bytes.TrimSpace(msg.ID)) > 0
			mu.Lock()
			got = append(got, recordedCodexAppServerRPC{Method: msg.Method, Params: msg.Params, HasID: hasID})
			mu.Unlock()
			if !hasID {
				continue
			}
			if msg.Method == "initialize" {
				// A notification before our reply must be skipped by the client.
				_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"jsonrpc":"2.0","method":"remoteControl/status/changed","params":{}}`))
			}
			resp := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(msg.ID)}
			switch {
			case msg.Method == "thread/name/set" && nameSet != nil:
				result, code, text := nameSet(msg.Params)
				if code != 0 {
					resp["error"] = map[string]any{"code": code, "message": text}
				} else if result == nil {
					resp["result"] = map[string]any{}
				} else {
					resp["result"] = result
				}
			case msg.Method == "initialize":
				resp["result"] = map[string]any{"codexHome": home}
			default:
				resp["result"] = map[string]any{}
			}
			b, err := json.Marshal(resp)
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), websocket.MessageText, b); err != nil {
				return
			}
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return func() []recordedCodexAppServerRPC {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedCodexAppServerRPC(nil), got...)
	}
}

func TestWriteNativeTitleCodexAppServerControlSocket(t *testing.T) {
	base := shortTestDir(t, "cxh")
	home := filepath.Join(base, ".codex")
	ctlDir := filepath.Join(home, "app-server-control")
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(base, "daemon.sock")
	calls := startFakeCodexAppServer(t, socket, home, nil)
	// Codex 0.163+ exposes its control socket through this symlink alias.
	if err := os.Symlink(socket, filepath.Join(ctlDir, "app-server-control.sock")); err != nil {
		t.Fatal(err)
	}
	sid := "0199eeee-0000-7000-8000-000000000077"
	target := NativeTitleTarget{Engine: "codex", NativeHome: home, SessionID: sid}

	written, err := WriteNativeTitle(target, "可见于 Persona")
	if err != nil || !written {
		t.Fatalf("WriteNativeTitle: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(home, sid); got != "可见于 Persona" {
		t.Fatalf("session_index title = %q, want 可见于 Persona", got)
	}

	got := calls()
	wantMethods := []string{"initialize", "initialized", "thread/name/set"}
	if len(got) != len(wantMethods) {
		t.Fatalf("app-server RPC calls = %+v, want methods %v", got, wantMethods)
	}
	for i, want := range wantMethods {
		if got[i].Method != want {
			t.Fatalf("app-server call %d = %+v, want method %s", i, got[i], want)
		}
	}
	if !got[0].HasID || got[1].HasID || !got[2].HasID {
		t.Fatalf("app-server request ids = %+v", got)
	}
	if got[2].Params["threadId"] != sid || got[2].Params["name"] != "可见于 Persona" {
		t.Fatalf("thread/name/set params = %+v", got[2].Params)
	}

	// A duplicate index write still converges the daemon title.
	if written, err := WriteNativeTitle(target, "可见于 Persona"); err != nil || written {
		t.Fatalf("duplicate WriteNativeTitle: written=%v err=%v", written, err)
	}
	got = calls()
	if len(got) != 2*len(wantMethods) || got[len(got)-1].Method != "thread/name/set" || got[len(got)-1].Params["name"] != "可见于 Persona" {
		t.Fatalf("duplicate app-server sync calls = %+v", got)
	}
}

func TestWriteNativeTitleCodexAppServerFailureDoesNotBlockIndex(t *testing.T) {
	// 1. Plain socket path (no symlink) whose thread/name/set returns an error.
	base := shortTestDir(t, "cxf")
	home := filepath.Join(base, ".codex")
	ctlDir := filepath.Join(home, "app-server-control")
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(ctlDir, "app-server-control.sock")
	startFakeCodexAppServer(t, socket, home, func(map[string]any) (any, int, string) {
		return nil, -32600, "rejected"
	})
	sid := "0199eeee-0000-7000-8000-000000000078"
	written, err := WriteNativeTitle(NativeTitleTarget{Engine: "codex", NativeHome: home, SessionID: sid}, "RPC 失败仍写索引")
	if err != nil || !written {
		t.Fatalf("WriteNativeTitle with failing RPC: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(home, sid); got != "RPC 失败仍写索引" {
		t.Fatalf("session_index title = %q, want 写入成功", got)
	}

	// 2. Hanging control socket must time out quickly and still leave the index written.
	base2 := shortTestDir(t, "cxh2")
	home2 := filepath.Join(base2, ".codex")
	ctlDir2 := filepath.Join(home2, "app-server-control")
	if err := os.MkdirAll(ctlDir2, 0o700); err != nil {
		t.Fatal(err)
	}
	socket2 := filepath.Join(ctlDir2, "app-server-control.sock")
	ln, err := net.Listen("unix", socket2)
	if err != nil {
		t.Fatal(err)
	}
	var connsMu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, c)
			connsMu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
	})
	sid2 := "0199eeee-0000-7000-8000-000000000079"
	start := time.Now()
	written, err = WriteNativeTitle(NativeTitleTarget{Engine: "codex", NativeHome: home2, SessionID: sid2}, "挂起 socket 仍写索引")
	elapsed := time.Since(start)
	if err != nil || !written {
		t.Fatalf("WriteNativeTitle with hanging RPC: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(home2, sid2); got != "挂起 socket 仍写索引" {
		t.Fatalf("session_index title = %q, want 写入成功", got)
	}
	if elapsed >= 1200*time.Millisecond {
		t.Fatalf("app-server RPC blocked index write for %v", elapsed)
	}

	// 3. A non-socket path is ignored and does not touch the index flow.
	base3 := shortTestDir(t, "cxf3")
	home3 := filepath.Join(base3, ".codex")
	ctlDir3 := filepath.Join(home3, "app-server-control")
	if err := os.MkdirAll(ctlDir3, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctlDir3, "app-server-control.sock"), []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	sid3 := "0199eeee-0000-7000-8000-000000000080"
	written, err = WriteNativeTitle(NativeTitleTarget{Engine: "codex", NativeHome: home3, SessionID: sid3}, "非 socket 忽略")
	if err != nil || !written {
		t.Fatalf("WriteNativeTitle with non-socket: written=%v err=%v", written, err)
	}
	if got := codexThreadTitle(home3, sid3); got != "非 socket 忽略" {
		t.Fatalf("session_index title = %q", got)
	}
}

func TestWriteNativeTitleCodexAppServerClearRespectsGuard(t *testing.T) {
	// 1. The PreviousTitle/PreviousTitles guard refuses a clear; the app-server
	// must not receive a clearing RPC either.
	base := shortTestDir(t, "cxg")
	home := filepath.Join(base, ".codex")
	ctlDir := filepath.Join(home, "app-server-control")
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(ctlDir, "app-server-control.sock")
	calls := startFakeCodexAppServer(t, socket, home, nil)
	sid := "0199eeee-0000-7000-8000-000000000081"
	indexPath := filepath.Join(home, "session_index.jsonl")
	writeLines(t, indexPath, map[string]any{"id": sid, "thread_name": "CLI 新名", "updated_at": "2026-12-01T00:00:00Z"})
	target := NativeTitleTarget{
		Engine: "codex", NativeHome: home, SessionID: sid,
		PreviousTitle: "Argo 旧名", PreviousTitles: []string{"其他旧名"},
	}
	written, err := WriteNativeTitle(target, "")
	if err != nil || written {
		t.Fatalf("guard-refused clear: written=%v err=%v, want (false, nil)", written, err)
	}
	if got := codexThreadTitle(home, sid); got != "CLI 新名" {
		t.Fatalf("guard-refused clear changed index title to %q", got)
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("guard-refused clear sent app-server RPC: %+v", got)
	}

	// 2. A clear on a missing index file also must not touch the app-server.
	base2 := shortTestDir(t, "cxg2")
	home2 := filepath.Join(base2, ".codex")
	ctlDir2 := filepath.Join(home2, "app-server-control")
	if err := os.MkdirAll(ctlDir2, 0o700); err != nil {
		t.Fatal(err)
	}
	socket2 := filepath.Join(ctlDir2, "app-server-control.sock")
	calls2 := startFakeCodexAppServer(t, socket2, home2, nil)
	target2 := NativeTitleTarget{Engine: "codex", NativeHome: home2, SessionID: sid, PreviousTitle: "旧名"}
	written, err = WriteNativeTitle(target2, "")
	if err != nil || written {
		t.Fatalf("missing-index clear: written=%v err=%v, want (false, nil)", written, err)
	}
	if _, statErr := os.Stat(filepath.Join(home2, "session_index.jsonl")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing-index clear created session_index.jsonl: %v", statErr)
	}
	if got := calls2(); len(got) != 0 {
		t.Fatalf("missing-index clear sent app-server RPC: %+v", got)
	}
}

func TestWriteNativeTitleCodexAppServerClearNullFallback(t *testing.T) {
	base := shortTestDir(t, "cxn")
	home := filepath.Join(base, ".codex")
	ctlDir := filepath.Join(home, "app-server-control")
	if err := os.MkdirAll(ctlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(ctlDir, "app-server-control.sock")
	calls := startFakeCodexAppServer(t, socket, home, func(params map[string]any) (any, int, string) {
		name, present := params["name"]
		if !present {
			return nil, -32602, "missing name"
		}
		if s, ok := name.(string); ok && s == "" {
			return nil, -32602, "thread name must not be empty"
		}
		if name == nil {
			return nil, 0, ""
		}
		return nil, -32600, "unexpected name"
	})
	sid := "0199eeee-0000-7000-8000-000000000082"
	indexPath := filepath.Join(home, "session_index.jsonl")
	writeLines(t, indexPath, map[string]any{"id": sid, "thread_name": "旧手动名", "updated_at": "2026-12-01T00:00:00Z"})
	target := NativeTitleTarget{Engine: "codex", NativeHome: home, SessionID: sid, PreviousTitle: "旧手动名"}

	written, err := WriteNativeTitle(target, "")
	if err != nil || !written {
		t.Fatalf("clear with null fallback: written=%v err=%v", written, err)
	}
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), sid) {
		t.Fatalf("clear left session %s in session_index.jsonl: %s", sid, string(raw))
	}
	got := calls()
	if len(got) != 4 {
		t.Fatalf("clear null fallback RPC calls = %+v, want 4 calls", got)
	}
	for _, call := range got[:2] {
		if call.Method != "initialize" && call.Method != "initialized" {
			t.Fatalf("unexpected initial RPC: %+v", got)
		}
	}
	if got[2].Method != "thread/name/set" || got[2].Params["name"] != "" {
		t.Fatalf("first clear RPC = %+v, want name \"\"", got[2])
	}
	if got[3].Method != "thread/name/set" {
		t.Fatalf("fallback RPC = %+v, want thread/name/set", got[3])
	}
	if name, present := got[3].Params["name"]; !present || name != nil {
		t.Fatalf("fallback clear params = %+v, want name null", got[3].Params)
	}

	// A non-empty title returning -32602 must NOT retry with null.
	written, err = WriteNativeTitle(target, "非空标题")
	if err != nil || !written {
		t.Fatalf("non-empty title: written=%v err=%v", written, err)
	}
	got = calls()
	if len(got) != 7 {
		t.Fatalf("non-empty -32602 RPC calls = %+v, want no null retry (7 total)", got)
	}
	if got[len(got)-1].Method != "thread/name/set" || got[len(got)-1].Params["name"] != "非空标题" {
		t.Fatalf("last non-empty RPC = %+v", got[len(got)-1])
	}
}

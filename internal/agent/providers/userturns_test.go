package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/statefile"
)

func claudeUserRecord(uuid, text string, second int, extra object) object {
	r := object{
		"type": "user", "uuid": uuid,
		"timestamp": time.Date(2026, 1, 1, 0, 0, second, 0, time.UTC).Format(time.RFC3339),
		"message":   object{"role": "user", "content": text},
	}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

func TestClaudeUserTurnsOnlyRealPromptsAndRepeatedTextKeepsBothIDs(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path,
		claudeUserRecord("u1", "hello", 1, nil),
		claudeUserRecord("u2", "<system-reminder>injected context</system-reminder>", 2, nil),
		claudeUserRecord("u3", "This session is being continued from a previous conversation", 3, object{"isCompactSummary": true}),
		claudeUserRecord("u4", "meta prompt", 4, object{"isMeta": true}),
		claudeUserRecord("u5", "<command-name>/compact</command-name>", 5, nil),
		claudeUserRecord("u6", "hello", 6, nil),
		object{"type": "assistant", "uuid": "a1", "timestamp": time.Date(2026, 1, 1, 0, 0, 7, 0, time.UTC).Format(time.RFC3339),
			"message": object{"role": "assistant", "content": "assistant reply"}},
		object{"type": "user", "uuid": "u7", "timestamp": time.Date(2026, 1, 1, 0, 0, 8, 0, time.UTC).Format(time.RFC3339),
			"toolUseResult": object{"stdout": "ok"},
			"message":       object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "t1", "content": "tool output"}}}},
	)
	a := model.Agent{ID: "root"}
	if err := parseClaude(path, &a, nil, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if len(a.UserTurns) != 2 {
		t.Fatalf("user turns = %d, want 2: %#v", len(a.UserTurns), a.UserTurns)
	}
	if a.UserTurns[0].NativeID != "u1" || a.UserTurns[1].NativeID != "u6" {
		t.Fatalf("native ids = %q, %q", a.UserTurns[0].NativeID, a.UserTurns[1].NativeID)
	}
	// Identical text is two user turns; stable native IDs keep them distinct.
}

func TestCodexUserTurnsExcludeHarnessContext(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path,
		codexMeta("root", "", ""),
		native("response_item", object{"type": "message", "id": "m1", "role": "user",
			"content": []any{object{"type": "input_text", "text": "real prompt"}}}, 1),
		native("response_item", object{"type": "message", "id": "m2", "role": "user",
			"content": []any{object{"type": "input_text", "text": "<environment_context><cwd>/x</cwd></environment_context>"}}}, 2),
		native("response_item", object{"type": "message", "id": "m3", "role": "user",
			"content": []any{object{"type": "input_text", "text": "<user_instructions>rules</user_instructions>"}}}, 3),
		native("response_item", object{"type": "message", "id": "m4", "role": "assistant",
			"phase": "final_answer", "content": []any{object{"type": "output_text", "text": "reply"}}}, 4),
		native("response_item", object{"type": "message", "id": "m5", "role": "user",
			"content": []any{object{"type": "input_text", "text": "real prompt"}}}, 5),
	)
	c := newCodexCollector(model.Agent{ID: "root"})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	a := c.agents["root"]
	if len(a.UserTurns) != 2 {
		t.Fatalf("user turns = %d, want 2: %#v", len(a.UserTurns), a.UserTurns)
	}
	if a.UserTurns[0].NativeID != "m1" || a.UserTurns[1].NativeID != "m5" {
		t.Fatalf("native ids = %q, %q", a.UserTurns[0].NativeID, a.UserTurns[1].NativeID)
	}
}

func TestUnknownLeadingTagStaysRealUserContent(t *testing.T) {
	t.Parallel()
	if isHarnessInjectedUserText("<user_query>find the bug</user_query>") {
		t.Fatal("unknown tag was classified as harness machinery")
	}
	if !isHarnessInjectedUserText("  <system-reminder>x</system-reminder>") {
		t.Fatal("known system reminder was not filtered")
	}
	for _, injected := range []string{
		"<subagent_notification>{\"agent_id\":\"c1\"}</subagent_notification>",
		"<turn_aborted>The user interrupted the previous turn.</turn_aborted>",
	} {
		if !isHarnessInjectedUserText(injected) {
			t.Fatalf("expected harness-injected tag to be filtered: %q", injected)
		}
	}
}

func TestClaudeMultiTextUserRecordIsOneTurnWithRealBlocksAndImages(t *testing.T) {
	t.Parallel()
	const pngData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	path := filepath.Join(t.TempDir(), "root.jsonl")
	record := object{
		"type": "user", "uuid": "multi",
		"timestamp": time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC).Format(time.RFC3339),
		"message": object{"role": "user", "content": []any{
			object{"type": "text", "text": "<system-reminder>injected first</system-reminder>"},
			object{"type": "text", "text": "first real block"},
			object{"type": "image", "source": object{"type": "base64", "data": pngData}},
			object{"type": "text", "text": "second real block"},
		}},
	}
	writeLines(t, path, record)
	a := model.Agent{ID: "root"}
	if err := parseClaude(path, &a, nil, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if len(a.UserTurns) != 1 {
		t.Fatalf("user turns = %d: %#v", len(a.UserTurns), a.UserTurns)
	}
	got := a.UserTurns[0]
	if got.Text != "first real block\nsecond real block" {
		t.Fatalf("merged text = %q", got.Text)
	}
	if len(got.Images) != 1 || got.Images[0].Type != "image/png" {
		t.Fatalf("user images = %+v", got.Images)
	}
	// A full replay of the same record is idempotent: no appended fragments.
	if err := parseClaude(path, &a, nil, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if len(a.UserTurns) != 1 || a.UserTurns[0].Text != got.Text || len(a.UserTurns[0].Images) != 1 {
		t.Fatalf("replay changed the turn: %#v", a.UserTurns)
	}
}

// FT50-01: the 「继续」 Argo typed is marked from the run's record, the same
// text the user typed later stays theirs, and only theirs reaches the ledger.
func TestLoadMarksArgoTurnsAndKeepsThemOutOfTheLedger(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path,
		claudeUserRecord("u1", "修 handler", 1, nil),
		claudeUserRecord("u2", "继续", 11, nil),
		claudeUserRecord("u3", "继续", 40, nil),
	)
	m := model.Manifest{Version: 1, ID: "auto-lead", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Leader: true, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC)
	if err := store.AppendAutoInput(m.ID, model.AutoInput{At: at, Text: "继续", Reason: model.AutoErrorResume, Error: "API Error: 503"}); err != nil {
		t.Fatal(err)
	}
	s := Load(m)
	turns := s.Agents[0].UserTurns
	if len(turns) != 3 || turns[0].Auto != nil || turns[1].Auto == nil || turns[1].Auto.Error != "API Error: 503" || turns[2].Auto != nil {
		t.Fatalf("turns = %+v", turns)
	}
	if len(s.AutoInputs) != 1 {
		t.Fatalf("auto inputs = %+v", s.AutoInputs)
	}
	l, err := ledger.Load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, it := range l.Items {
		ids = append(ids, it.NativeID)
	}
	if strings.Join(ids, ",") != "u1,u3" {
		t.Fatalf("ledger items = %v, want u1,u3", ids)
	}
}

// BG87-01: a long run's oldest automatic 「继续」 stays Argo's: no record is
// pushed out by later ones, so the rail and the ledger never take it back as
// the user's.
func TestEveryArgoTurnStaysMarkedAfterManyContinues(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	const n = 51
	lines := []any{claudeUserRecord("u0", "跑完整个迁移", 0, nil)}
	at := func(i int) time.Time {
		return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Minute)
	}
	for i := 1; i <= n; i++ {
		r := claudeUserRecord(fmt.Sprintf("c%d", i), "继续", 0, nil)
		r["timestamp"] = at(i).Add(time.Second).Format(time.RFC3339)
		lines = append(lines, r)
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, lines...)
	m := model.Manifest{Version: 1, ID: "long-lead", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Leader: true, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		if err := store.AppendAutoInput(m.ID, model.AutoInput{At: at(i), Text: "继续", Reason: model.AutoErrorResume}); err != nil {
			t.Fatal(err)
		}
	}
	s := Load(m)
	for _, turn := range s.Agents[0].UserTurns[1:] {
		if turn.Auto == nil {
			t.Fatalf("turn %s is shown as the user's", turn.NativeID)
		}
	}
	if l, err := ledger.Load(m.ID); err != nil || len(l.Items) != 1 || l.Items[0].NativeID != "u0" {
		t.Fatalf("ledger = %+v %v, want only u0", l.Items, err)
	}
}

// An unreadable record cannot tell Argo's turns from the user's, so the
// ledger is not fed with unmarked 「继续」 until it is readable again.
func TestUnreadableAutoRecordPausesTheLedger(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, claudeUserRecord("u1", "修 handler", 1, nil), claudeUserRecord("u2", "继续", 11, nil))
	m := model.Manifest{Version: 1, ID: "broken-lead", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Leader: true, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	dir, _ := store.Dir(m.ID)
	if err := os.WriteFile(filepath.Join(dir, store.AutoInputsFile), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	s := Load(m)
	if !slices.ContainsFunc(s.Warnings, func(w string) bool { return strings.Contains(w, "需求台账") }) {
		t.Fatalf("warnings = %q", s.Warnings)
	}
	if l, err := ledger.Load(m.ID); err != nil || len(l.Items) != 0 {
		t.Fatalf("ledger = %+v %v, want nothing while the record is unreadable", l.Items, err)
	}
	if err := os.Remove(filepath.Join(dir, store.AutoInputsFile)); err != nil {
		t.Fatal(err)
	}
	Load(m)
	if l, _ := ledger.Load(m.ID); len(l.Items) != 2 {
		t.Fatalf("ledger after repair = %+v", l.Items)
	}
}

// The loader parses the record again when it changes: a write after the last
// poll marks the turn it produced on the next one.
func TestLoaderReadsANewAutoRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, claudeUserRecord("c1", "继续", 11, nil))
	m := model.Manifest{Version: 1, ID: "poll-lead", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	at := func(s int) time.Time { return time.Date(2026, 1, 1, 0, 0, s, 0, time.UTC) }
	if err := store.AppendAutoInput(m.ID, model.AutoInput{At: at(10), Text: "继续", Reason: model.AutoErrorResume}); err != nil {
		t.Fatal(err)
	}
	var loader Loader
	if s := loader.Load(m); s.Agents[0].UserTurns[0].Auto == nil {
		t.Fatal("first write not marked")
	}
	if err := store.AppendAutoInput(m.ID, model.AutoInput{At: at(40), Text: "继续", Reason: model.AutoPlanContinue}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(f).Encode(claudeUserRecord("c2", "继续", 41, nil)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s, _ := loader.Refresh(m)
	if turns := s.Agents[0].UserTurns; len(turns) != 2 || turns[1].Auto == nil || turns[1].Auto.Reason != model.AutoPlanContinue {
		t.Fatalf("turns after a new write = %+v", turns)
	}
}

func holdLedgerLock(t *testing.T, run string) func() {
	t.Helper()
	path, err := ledger.Path(run)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := strings.TrimSuffix(path, ".json") + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		t.Fatal(err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

func mustFinishWithoutBlocking(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("operation blocked on ledger LOCK_EX instead of hitting cache")
	}
}

func TestLedgerSyncCacheSteadyStateAndInvalidations(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, claudeUserRecord("u1", "需求一", 1, nil))
	m := model.Manifest{Version: 1, ID: "cache-lead", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Leader: true, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var loader Loader
	if s := loader.Load(m); len(s.Warnings) != 0 {
		t.Fatalf("initial load warnings: %v", s.Warnings)
	}
	// Wait past taskLimitsStatStableAge so the newly created ledger file is cache-stable.
	time.Sleep(taskLimitsStatStableAge + 25*time.Millisecond)
	// Second load verifies stable stamp and populates the cache.
	if s := loader.Load(m); len(s.Warnings) != 0 {
		t.Fatalf("warm load warnings: %v", s.Warnings)
	}
	if !loader.state.ledger.valid || !loader.state.ledger.exists {
		t.Fatalf("expected populated ledger cache, got %+v", loader.state.ledger)
	}
	// Steady-state hit: holding LOCK_EX on <run>.lock must not block Load/Refresh.
	unlock := holdLedgerLock(t, m.ID)
	var hitSnap model.Snapshot
	mustFinishWithoutBlocking(t, func() {
		hitSnap, _ = loader.Refresh(m)
	})
	unlock()
	if len(hitSnap.Warnings) != 0 {
		t.Fatalf("cache-hit warnings: %v", hitSnap.Warnings)
	}

	// Invalidation 1: new turn appended to transcript.
	appendRaw(t, path, encoded(t, claudeUserRecord("u2", "需求二", 2, nil)))
	if s, _ := loader.Refresh(m); len(s.Warnings) != 0 {
		t.Fatalf("new turn warnings: %v", s.Warnings)
	}
	l, err := ledger.Load(m.ID)
	if err != nil || len(l.Items) != 2 || l.Items[1].NativeID != "u2" {
		t.Fatalf("ledger after new turn = %+v %v", l.Items, err)
	}

	// Re-warm cache.
	time.Sleep(taskLimitsStatStableAge + 25*time.Millisecond)
	loader.Refresh(m)
	if !loader.state.ledger.valid {
		t.Fatal("cache did not re-warm after new turn")
	}

	// Invalidation 2: external delete of ledger file recreates it on next poll.
	ledgerPath, err := ledger.Path(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ledgerPath); err != nil {
		t.Fatal(err)
	}
	if s, _ := loader.Refresh(m); len(s.Warnings) != 0 {
		t.Fatalf("after delete warnings: %v", s.Warnings)
	}
	if l, err := ledger.Load(m.ID); err != nil || len(l.Items) != 2 {
		t.Fatalf("ledger was not recreated after external delete: %+v %v", l.Items, err)
	}

	// Re-warm cache.
	time.Sleep(taskLimitsStatStableAge + 25*time.Millisecond)
	loader.Refresh(m)
	if !loader.state.ledger.valid {
		t.Fatal("cache did not re-warm after delete")
	}

	// Invalidation 3: in-place edit that drops u2 (same inode via OpenFile O_RDWR).
	// Even if mtime is restored, ctime changes and invalidates the cache.
	origInfo, err := os.Stat(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(ledgerPath, os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"version":2,"run":"cache-lead","next":2,"items":[{"id":"1","native_id":"u1","summary":"需求一","text":"需求一","status":"open"}]}`)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(ledgerPath, origInfo.ModTime(), origInfo.ModTime())
	if s, _ := loader.Refresh(m); len(s.Warnings) != 0 {
		t.Fatalf("after in-place edit warnings: %v", s.Warnings)
	}
	if l, err := ledger.Load(m.ID); err != nil || len(l.Items) != 2 {
		t.Fatalf("in-place edit was not re-synced: %+v %v", l.Items, err)
	}

	// Re-warm cache.
	time.Sleep(taskLimitsStatStableAge + 25*time.Millisecond)
	loader.Refresh(m)
	if !loader.state.ledger.valid {
		t.Fatal("cache did not re-warm after in-place edit")
	}

	// Invalidation 4: statefile.TextRewritten() forces re-sync.
	statefile.TextRewritten()
	if err := loader.state.syncLedger(m.ID, []model.Entry{{NativeID: "u1", Text: "需求一"}, {NativeID: "u2", Text: "需求二"}}); err != nil {
		t.Fatalf("sync after TextRewritten: %v", err)
	}
	if !loader.state.ledger.valid || loader.state.ledger.epoch != ledgerSyncTextEpoch.Load() {
		t.Fatalf("epoch was not updated after TextRewritten: %+v", loader.state.ledger)
	}

	// Invalidation 5: !marked clears cache.
	dir, _ := store.Dir(m.ID)
	autoPath := filepath.Join(dir, store.AutoInputsFile)
	if err := os.WriteFile(autoPath, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if s, _ := loader.Refresh(m); !slices.ContainsFunc(s.Warnings, func(w string) bool { return strings.Contains(w, "需求台账暂停同步") }) {
		t.Fatalf("expected pause warning, got %v", s.Warnings)
	}
	if loader.state.ledger.valid {
		t.Fatal("cache was not cleared when !marked")
	}
	if err := os.Remove(autoPath); err != nil {
		t.Fatal(err)
	}
	loader.Refresh(m)
	if !loader.state.ledger.valid {
		t.Fatal("cache did not recover after auto_inputs repair")
	}

	// Invalidation 6: chmod 0000 invalidates cache immediately and surfaces sync failure.
	if os.Geteuid() != 0 {
		if err := os.Chmod(ledgerPath, 0000); err != nil {
			t.Fatal(err)
		}
		s, _ := loader.Refresh(m)
		_ = os.Chmod(ledgerPath, 0600)
		if !slices.ContainsFunc(s.Warnings, func(w string) bool { return strings.Contains(w, "需求台账同步失败") }) {
			t.Fatalf("chmod 0000 did not invalidate cache: warnings=%v", s.Warnings)
		}
		if loader.state.ledger.valid {
			t.Fatal("failed sync left cache valid")
		}
	}

	// Invalidation 7: symlink replacing ledger file never caches.
	target := filepath.Join(t.TempDir(), "real-ledger.json")
	data, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ledgerPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, ledgerPath); err != nil {
		t.Fatal(err)
	}
	time.Sleep(taskLimitsStatStableAge + 25*time.Millisecond)
	loader.Refresh(m)
	if loader.state.ledger.valid {
		t.Fatal("symlink ledger file must never be cached")
	}
}

func TestLedgerSyncCacheEmptyRunAndBlankTurnMerge(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "empty.jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: "empty-lead", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Leader: true, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var loader Loader
	if s := loader.Load(m); len(s.Warnings) != 0 {
		t.Fatalf("empty load warnings: %v", s.Warnings)
	}
	if !loader.state.ledger.valid || loader.state.ledger.exists {
		t.Fatalf("expected cached empty-run state, got %+v", loader.state.ledger)
	}
	// Empty-run cache hit while LOCK_EX is held.
	unlock := holdLedgerLock(t, m.ID)
	mustFinishWithoutBlocking(t, func() {
		loader.Refresh(m)
	})
	unlock()

	// Blank-text turn is skipped on sync and NOT recorded in synced; once text is
	// merged onto that same NativeID, syncLedger invalidates and persists it.
	if err := loader.state.syncLedger(m.ID, []model.Entry{{NativeID: "u-blank", Text: "   "}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := loader.state.ledger.synced["u-blank"]; ok {
		t.Fatal("blank-text turn was prematurely added to synced cache")
	}
	if err := loader.state.syncLedger(m.ID, []model.Entry{{NativeID: "u-blank", Text: "补充正文"}}); err != nil {
		t.Fatal(err)
	}
	l, err := ledger.Load(m.ID)
	if err != nil || len(l.Items) != 1 || l.Items[0].NativeID != "u-blank" {
		t.Fatalf("merged blank turn was not synced: %+v %v", l.Items, err)
	}
}

func TestUserTurnsOwnTurnsReturnsNilWhenEmpty(t *testing.T) {
	t.Parallel()
	if got := userOwnTurns(nil); got != nil {
		t.Fatalf("userOwnTurns(nil) = %#v, want nil", got)
	}
	if got := userOwnTurns([]model.Entry{{NativeID: "a1", Text: "继续", Auto: &model.AutoInput{Reason: model.AutoErrorResume}}}); got != nil {
		t.Fatalf("userOwnTurns(all-auto) = %#v, want nil", got)
	}
	got := userOwnTurns([]model.Entry{
		{NativeID: "a1", Text: "继续", Auto: &model.AutoInput{Reason: model.AutoErrorResume}},
		{NativeID: "u1", Text: "real"},
	})
	if len(got) != 1 || got[0].NativeID != "u1" {
		t.Fatalf("userOwnTurns = %+v", got)
	}
}

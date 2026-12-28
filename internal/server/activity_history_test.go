package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/sessions"
)

type historyFixture struct {
	home string
}

func newHistoryFixture(t *testing.T) *historyFixture {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	return &historyFixture{home: home}
}

func (f *historyFixture) transcriptPath(session, project string) string {
	return filepath.Join(f.home, ".claude", "projects", project, session+".jsonl")
}

func historyUserRecord(uuid, text string, at time.Time) map[string]any {
	return map[string]any{
		"type": "user", "uuid": uuid, "timestamp": at.UTC().Format(time.RFC3339Nano),
		"cwd":     "/work/proj",
		"message": map[string]any{"role": "user", "content": text},
	}
}

func historyMetaRecord(uuid string, at time.Time, fields map[string]any, content any) map[string]any {
	r := map[string]any{
		"type": "user", "uuid": uuid, "timestamp": at.UTC().Format(time.RFC3339Nano),
		"cwd":     "/work/proj",
		"message": map[string]any{"role": "user", "content": content},
	}
	for k, v := range fields {
		r[k] = v
	}
	return r
}

func writeHistoryRecords(t *testing.T, path string, records ...map[string]any) {
	t.Helper()
	var b strings.Builder
	for _, r := range records {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	write(t, path, b.String())
}

func createHistoryRun(t *testing.T, id, ws, title, session, transcript string, created time.Time) model.Manifest {
	t.Helper()
	m := model.Manifest{
		Version: 1, ID: id, Created: created, CWD: "/work/proj",
		Profile:     model.Profile{Name: "Fake CC", Engine: "claude"},
		WorkspaceID: ws, RootSessionID: session, Transcript: transcript, Title: title,
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(id, "binding.json", providers.Binding{SessionID: session, Transcript: transcript}); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCollectActivityHistoryLongClosedSession(t *testing.T) {
	f := newHistoryFixture(t)
	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	project := "-work-proj"
	transcript := f.transcriptPath("s-long", project)

	records := make([]map[string]any, 0, 240)
	for i := 0; i < 230; i++ {
		text := fmt.Sprintf("提问-%03d", i)
		uuid := fmt.Sprintf("u-%03d", i)
		if i == 5 {
			text, uuid = "重复提问", "dup-5"
		}
		if i == 225 {
			text, uuid = "重复提问", "dup-225"
		}
		records = append(records, historyUserRecord(uuid, text, base.Add(time.Duration(i)*time.Second)))
		if i == 100 {
			at := base.Add(time.Duration(i) * time.Second)
			records = append(records,
				historyMetaRecord("harness-reminder", at, nil, "<system-reminder>系统注入</system-reminder>"),
				historyMetaRecord("meta-flag", at, map[string]any{"isMeta": true}, "元消息"),
				historyMetaRecord("tool-result", at, nil, []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "工具输出"}}),
				historyMetaRecord("task-note", at, map[string]any{"origin": map[string]any{"kind": "task-notification"}, "promptSource": "system", "turnOrigin": "task_notification"}, "自动通知"),
				map[string]any{"type": "assistant", "uuid": "assistant-1", "timestamp": at.UTC().Format(time.RFC3339Nano),
					"message": map[string]any{"role": "assistant", "content": "回复"}},
			)
		}
	}
	writeHistoryRecords(t, transcript, records...)
	created := base.Add(-time.Minute)
	createHistoryRun(t, "run-long", "ws-long", "长会话", "s-long", transcript, created)

	from := base.Add(-time.Minute)
	to := base.Add(time.Hour)
	events, status := collectActivityHistory(context.Background(), activityFilter{
		From: from, To: to, WS: "ws-long", Types: map[string]bool{activityMessage: true},
	}, nil, 500)
	if status.Partial || status.Reason != "" {
		t.Fatalf("complete long history must not be partial: %+v", status)
	}
	if len(events) != 230 {
		t.Fatalf("events = %d, want 230 real user prompts", len(events))
	}
	ids := map[string]bool{}
	dupIDs := map[string]int64{}
	for _, ev := range events {
		if ids[ev.ID] {
			t.Fatalf("duplicate event id %q", ev.ID)
		}
		ids[ev.ID] = true
		if ev.Type != activityMessage || ev.Run != "run-long" || ev.WS != "ws-long" || ev.Agent != "长会话" {
			t.Fatalf("event identity wrong: %+v", ev)
		}
		if ev.Target.Kind != "history" || ev.Target.WS != "ws-long" || ev.Target.Engine != "claude" || ev.Target.Session != "s-long" {
			t.Fatalf("history target wrong: %+v", ev.Target)
		}
		if ev.Target.Source == "" || strings.Contains(ev.Target.Source, "/") || strings.Contains(ev.Target.Source, f.home) {
			t.Fatalf("source must be an opaque token, got %q", ev.Target.Source)
		}
		if ev.Target.Offset == nil {
			t.Fatalf("history target lacks offset: %+v", ev.Target)
		}
		for _, bad := range []string{"系统注入", "元消息", "工具输出", "自动通知", "回复"} {
			if strings.Contains(ev.Text, bad) {
				t.Fatalf("non-user content leaked into history: %q", ev.Text)
			}
		}
		if ev.Text == "重复提问" {
			dupIDs[ev.ID] = *ev.Target.Offset
		}
	}
	if len(dupIDs) != 2 {
		t.Fatalf("same-text distinct prompts must both remain: %v", dupIDs)
	}
	// Offset is the native byte offset of the record.
	var checkedOffset bool
	for _, ev := range events {
		if strings.Contains(ev.Text, "提问-229") {
			line, _, err := sessions.ReadRecordAt(context.Background(), transcript, *ev.Target.Offset, 1<<20)
			if err != nil || !strings.Contains(string(line), "u-229") {
				t.Fatalf("offset %d does not address the native record: %s %v", *ev.Target.Offset, line, err)
			}
			checkedOffset = true
		}
	}
	if !checkedOffset {
		t.Fatal("missing newest prompt in history")
	}

	// A small limit collects one extra matching turn to prove more exist and
	// stops without scanning the whole session.
	newest, status := collectActivityHistory(context.Background(), activityFilter{
		From: from, To: to, WS: "ws-long", Types: map[string]bool{activityMessage: true},
	}, nil, 20)
	if status.Partial {
		t.Fatalf("newest page should not be partial: %+v", status)
	}
	if len(newest) != 21 {
		t.Fatalf("collect limit 20 = %d events, want 21 (page + lookahead)", len(newest))
	}
	sawNewest := false
	for _, ev := range newest {
		if ev.Text == "提问-229" {
			sawNewest = true
		}
	}
	if !sawNewest {
		t.Fatal("newest page missed the newest prompt")
	}

	// Keyword filter keeps both same-text prompts.
	filtered, _ := collectActivityHistory(context.Background(), activityFilter{
		From: from, To: to, WS: "ws-long", Types: map[string]bool{activityMessage: true}, Query: "重复提问",
	}, nil, 500)
	if len(filtered) != 2 {
		t.Fatalf("query hit %d events, want 2 same-text prompts", len(filtered))
	}
	// Time window filter is inclusive.
	windowed, _ := collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(100 * time.Second), To: base.Add(109 * time.Second), WS: "ws-long", Types: map[string]bool{activityMessage: true},
	}, nil, 500)
	if len(windowed) != 10 {
		t.Fatalf("time window events = %d, want 10", len(windowed))
	}
	// ws/run filters exclude other scopes.
	for _, f := range []activityFilter{
		{From: from, To: to, WS: "other", Types: map[string]bool{activityMessage: true}},
		{From: from, To: to, WS: "ws-long", Run: "other", Types: map[string]bool{activityMessage: true}},
	} {
		if got, _ := collectActivityHistory(context.Background(), f, nil, 500); len(got) != 0 {
			t.Fatalf("scope filter leaked %d events: %+v", len(got), f)
		}
	}

	// Global pagination walks every event once with stable ids.
	sortActivityEvents(events)
	var collected []activityEvent
	var flt activityFilter
	for step := 0; step < 100; step++ {
		page, next := pageActivityEvents(filterActivityEvents(events, flt), 7)
		collected = append(collected, page...)
		if next == "" {
			break
		}
		cur, ok := decodeActivityCursor(next)
		if !ok {
			t.Fatalf("invalid cursor %q", next)
		}
		flt = activityFilter{Cursor: cur, HasCursor: true}
	}
	if len(collected) != 230 {
		t.Fatalf("paginated events = %d, want 230", len(collected))
	}
	seen := map[string]bool{}
	for _, ev := range collected {
		if seen[ev.ID] {
			t.Fatalf("pagination duplicated %q", ev.ID)
		}
		seen[ev.ID] = true
	}
}

func TestCollectActivityHistoryMissingCorruptAndRedaction(t *testing.T) {
	f := newHistoryFixture(t)
	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	project := "-work-proj"

	// Valid session with user prompts and meta/tool noise.
	good := f.transcriptPath("s-good", project)
	writeHistoryRecords(t, good,
		historyUserRecord("g1", "正常提问", base),
		historyMetaRecord("g-harness", base.Add(time.Second), nil, "<system-reminder>注入内容</system-reminder>"),
		historyMetaRecord("g-meta", base.Add(time.Second), map[string]any{"isMeta": true}, "元内容"),
		historyMetaRecord("g-tool", base.Add(time.Second), nil, []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "工具结果"}}),
		historyMetaRecord("g-task", base.Add(time.Second), map[string]any{"origin": map[string]any{"kind": "task-notification"}, "promptSource": "system", "turnOrigin": "task_notification"}, "自动通知"),
		historyUserRecord("g2", "password=supersecret123", base.Add(2*time.Second)),
	)
	createHistoryRun(t, "run-good", "ws-main", "正常会话", "s-good", good, base.Add(-time.Minute))
	// Another workspace's run is included only without ws filtering.
	other := f.transcriptPath("s-other", project)
	writeHistoryRecords(t, other, historyUserRecord("o1", "其他工作区提问", base))
	createHistoryRun(t, "run-other", "ws-other", "其他", "s-other", other, base.Add(-time.Minute))

	// Missing transcript source.
	missing := f.transcriptPath("s-missing", project)
	createHistoryRun(t, "run-missing", "ws-main", "缺源", "s-missing", missing, base.Add(-time.Minute))

	// Corrupt binding is skipped rather than falling back to the manifest.
	badBind := f.transcriptPath("s-badbind", project)
	writeHistoryRecords(t, badBind, historyUserRecord("b1", "坏绑定不应出现", base))
	createHistoryRun(t, "run-badbind", "ws-main", "坏绑定", "s-badbind", badBind, base.Add(-time.Minute))
	dir, err := store.Dir("run-badbind")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "binding.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}

	// Damaged transcript still returns readable prompts and reports damage.
	damaged := f.transcriptPath("s-damaged", project)
	writeHistoryRecords(t, damaged, historyUserRecord("d1", "损坏文件仍保留", base))
	f2, err := os.OpenFile(damaged, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f2.WriteString("{\"type\":\"user\",\"uuid\":\"broken\"\n"); err != nil {
		f2.Close()
		t.Fatal(err)
	}
	if err := f2.Close(); err != nil {
		t.Fatal(err)
	}
	createHistoryRun(t, "run-damaged", "ws-main", "损坏", "s-damaged", damaged, base.Add(-time.Minute))

	// Unmanaged external transcript must never appear.
	external := f.transcriptPath("s-external", project)
	writeHistoryRecords(t, external, historyUserRecord("ext1", "外部会话不应出现", base))

	// A corrupt manifest reports an incomplete history without leaking paths.
	root, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	brokenDir := filepath.Join(root, "run-broken")
	if err := os.MkdirAll(brokenDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "manifest.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}

	events, status := collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), WS: "ws-main",
		Types: map[string]bool{activityMessage: true},
	}, nil, 100)
	if !status.Partial || status.Reason == "" {
		t.Fatalf("missing/corrupt sources must set partial with a reason: %+v", status)
	}
	for _, leak := range []string{f.home, filepath.Base(f.home), ".jsonl", root, "s-missing", "s-badbind"} {
		if leak != "" && strings.Contains(status.Reason, leak) {
			t.Fatalf("partial reason leaked %q: %q", leak, status.Reason)
		}
	}
	byText := map[string]activityEvent{}
	for _, ev := range events {
		byText[ev.Text] = ev
		for _, bad := range []string{"注入内容", "元内容", "工具结果", "自动通知", "坏绑定不应出现", "外部会话不应出现", "其他工作区提问"} {
			if strings.Contains(ev.Text, bad) {
				t.Fatalf("unexpected history item %q (%+v)", ev.Text, bad)
			}
		}
	}
	if _, ok := byText["正常提问"]; !ok {
		t.Fatalf("valid prompt missing: %+v", events)
	}
	if _, ok := byText["损坏文件仍保留"]; !ok {
		t.Fatalf("damaged transcript readable prompt missing: %+v", events)
	}
	var masked string
	for text := range byText {
		if strings.Contains(text, "password=") {
			masked = text
		}
	}
	if masked == "" || strings.Contains(masked, "supersecret123") || !strings.Contains(masked, "***") {
		t.Fatalf("credentials must be masked in history prompts, got %q", masked)
	}
	// Without ws filtering the other workspace's managed history is visible.
	all, _ := collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), Types: map[string]bool{activityMessage: true},
	}, nil, 100)
	foundOther := false
	for _, ev := range all {
		if ev.Text == "其他工作区提问" && ev.WS == "ws-other" && ev.Run == "run-other" {
			foundOther = true
		}
	}
	if !foundOther {
		t.Fatal("unfiltered history missed another workspace's managed run")
	}
}

func TestCollectActivityHistoryResumeBindingsAndMultipleSources(t *testing.T) {
	f := newHistoryFixture(t)
	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	project := "-work-proj"

	// The same physical session bound by an older and a newer run: only one
	// run owns the events, preferring the active card, else the newest run.
	shared := f.transcriptPath("s-shared", project)
	writeHistoryRecords(t, shared, historyUserRecord("sh1", "续接会话提问", base))
	createHistoryRun(t, "run-old", "ws-resume", "旧运行", "s-shared", shared, base.Add(time.Minute))
	createHistoryRun(t, "run-new", "ws-resume", "续接运行", "s-shared", shared, base.Add(2*time.Minute))
	events, _ := collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), WS: "ws-resume", Types: map[string]bool{activityMessage: true},
	}, nil, 100)
	if len(events) != 1 || events[0].Run != "run-new" || !strings.HasPrefix(events[0].ID, "run-new/m/") {
		t.Fatalf("resume chain attribution = %+v, want run-new only", events)
	}
	events, _ = collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), WS: "ws-resume", Types: map[string]bool{activityMessage: true},
	}, map[string]bool{"run-old": true}, 100)
	if len(events) != 1 || events[0].Run != "run-old" {
		t.Fatalf("active card should own its bound session: %+v", events)
	}

	// Same native session id in two physical sources stays separate.
	srcA := f.transcriptPath("same-id", "-work-a")
	srcB := f.transcriptPath("same-id", "-work-b")
	writeHistoryRecords(t, srcA, historyUserRecord("a1", "来源A提问", base))
	writeHistoryRecords(t, srcB, historyUserRecord("b1", "来源B提问", base))
	createHistoryRun(t, "run-a", "ws-multi", "来源A", "same-id", srcA, base.Add(-time.Minute))
	createHistoryRun(t, "run-b", "ws-multi", "来源B", "same-id", srcB, base.Add(-time.Minute))
	multi, status := collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), WS: "ws-multi", Types: map[string]bool{activityMessage: true},
	}, nil, 100)
	if status.Partial {
		t.Fatalf("multi-source history partial: %+v", status)
	}
	if len(multi) != 2 {
		t.Fatalf("multi-source events = %d, want 2: %+v", len(multi), multi)
	}
	sources := map[string]string{}
	for _, ev := range multi {
		if ev.Target.Session != "same-id" || ev.Target.Source == "" {
			t.Fatalf("multi-source target wrong: %+v", ev.Target)
		}
		sources[ev.Run] = ev.Target.Source
	}
	if sources["run-a"] == "" || sources["run-b"] == "" || sources["run-a"] == sources["run-b"] {
		t.Fatalf("distinct physical sources must not share an opaque token: %v", sources)
	}

	// The observed binding follows /resume or /clear over the launch manifest.
	oldSess := f.transcriptPath("s-old", project)
	newSess := f.transcriptPath("s-new", project)
	writeHistoryRecords(t, oldSess, historyUserRecord("old1", "旧会话提问", base))
	writeHistoryRecords(t, newSess, historyUserRecord("new1", "新会话提问", base.Add(time.Second)))
	createHistoryRun(t, "run-resumed", "ws-resume", "切会话", "s-old", oldSess, base.Add(-time.Minute))
	if err := store.Write("run-resumed", "binding.json", providers.Binding{SessionID: "s-new", Transcript: newSess}); err != nil {
		t.Fatal(err)
	}
	events, _ = collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), Run: "run-resumed", Types: map[string]bool{activityMessage: true},
	}, nil, 100)
	if len(events) != 1 || events[0].Text != "新会话提问" || events[0].Target.Session != "s-new" || events[0].Target.Source == "" {
		t.Fatalf("history must follow the observed binding: %+v", events)
	}

	// A legacy run without binding.json falls back to its manifest record,
	// while an explicitly empty binding is not treated as the old session.
	legacy := f.transcriptPath("s-legacy", project)
	writeHistoryRecords(t, legacy, historyUserRecord("leg1", "旧记录提问", base))
	legacyManifest := model.Manifest{
		Version: 1, ID: "run-legacy", Created: base.Add(-time.Minute), CWD: "/work/proj",
		Profile:     model.Profile{Name: "Fake CC", Engine: "claude"},
		WorkspaceID: "ws-legacy", RootSessionID: "s-legacy", Transcript: legacy, Title: "旧运行",
	}
	if err := store.Create(legacyManifest); err != nil {
		t.Fatal(err)
	}
	events, status = collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), WS: "ws-legacy", Types: map[string]bool{activityMessage: true},
	}, nil, 100)
	if status.Partial || len(events) != 1 || events[0].Text != "旧记录提问" {
		t.Fatalf("legacy manifest fallback failed: %+v %+v", events, status)
	}
	if err := store.Write("run-legacy", "binding.json", providers.Binding{}); err != nil {
		t.Fatal(err)
	}
	events, _ = collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), WS: "ws-legacy", Types: map[string]bool{activityMessage: true},
	}, nil, 100)
	if len(events) != 0 {
		t.Fatalf("empty binding must not fall back to a stale launch session: %+v", events)
	}
}

func TestActivityTimelineHistoryHandlerClosedSessionPaging(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	e.s.agents.listUnclaimed = func(context.Context) ([]ptyd.Info, int, int, error) { return nil, 0, 0, nil }
	e.s.agents.list = func(context.Context) ([]ptyd.Info, int, error) { return nil, 0, nil }
	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	transcript := filepath.Join(e.home, ".claude", "projects", "-work-proj", "s-closed.jsonl")
	records := make([]map[string]any, 0, 6)
	for i := 0; i < 6; i++ {
		records = append(records, historyUserRecord(fmt.Sprintf("c-%d", i), fmt.Sprintf("关闭会话提问-%d", i), base.Add(time.Duration(i)*time.Second)))
	}
	writeHistoryRecords(t, transcript, records...)
	createHistoryRun(t, "run-closed", "ws-closed", "关闭会话", "s-closed", transcript, base.Add(-time.Minute))

	// Default mode stays lightweight and carries no history field.
	w := e.do(http.MethodGet, "/api/activity?ws=ws-closed", nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("default activity status %d: %s", w.Code, w.Body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["history"]; ok {
		t.Fatalf("default response must not include history: %s", w.Body)
	}
	var plain struct {
		Items []activityEvent `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &plain); err != nil {
		t.Fatal(err)
	}
	if len(plain.Items) != 0 {
		t.Fatalf("default mode should not read closed history: %+v", plain.Items)
	}
	if strings.Contains(w.Body.String(), ".jsonl") || strings.Contains(w.Body.String(), e.home) {
		t.Fatalf("response leaked a path: %s", w.Body)
	}

	type historyResp struct {
		Items      []activityEvent      `json:"items"`
		NextCursor string               `json:"nextCursor"`
		HasMore    bool                 `json:"hasMore"`
		History    *activityHistoryView `json:"history"`
	}
	var first historyResp
	e.api(http.MethodGet, "/api/activity?history=1&ws=ws-closed&limit=2", nil, &first)
	if first.History == nil || first.History.Partial || !first.HasMore || first.NextCursor == "" {
		t.Fatalf("history page contract wrong: %+v", first)
	}
	if len(first.Items) != 2 || first.Items[0].Text != "关闭会话提问-4" || first.Items[1].Text != "关闭会话提问-5" {
		t.Fatalf("first history page = %+v", first.Items)
	}
	seen := map[string]bool{}
	var texts []string
	page := first
	for step := 0; step < 10; step++ {
		for _, ev := range page.Items {
			if seen[ev.ID] {
				t.Fatalf("cursor pagination duplicated %q", ev.ID)
			}
			seen[ev.ID] = true
			if ev.Type != activityMessage || ev.Target.Kind != "history" || ev.Target.Source == "" || ev.Target.Offset == nil {
				t.Fatalf("history item contract wrong: %+v", ev)
			}
			texts = append(texts, ev.Text)
		}
		if !page.HasMore || page.NextCursor == "" {
			break
		}
		var next historyResp
		e.api(http.MethodGet, "/api/activity?history=1&ws=ws-closed&limit=2&cursor="+page.NextCursor, nil, &next)
		page = next
	}
	if len(texts) != 6 {
		t.Fatalf("paged history texts = %v, want 6 unique", texts)
	}
	wantTexts := []string{"关闭会话提问-4", "关闭会话提问-5", "关闭会话提问-2", "关闭会话提问-3", "关闭会话提问-0", "关闭会话提问-1"}
	for i := range wantTexts {
		if texts[i] != wantTexts[i] {
			t.Fatalf("page order[%d] = %q, want %q (all: %v)", i, texts[i], wantTexts[i], texts)
		}
	}
	// Raw history responses never expose transcript paths.
	w = e.do(http.MethodGet, "/api/activity?history=1&ws=ws-closed", nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("history status %d: %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), ".jsonl") || strings.Contains(w.Body.String(), e.home) {
		t.Fatalf("history response leaked a path: %s", w.Body)
	}

	// type=tool disables the message supplement.
	var toolOnly struct {
		Items   []activityEvent      `json:"items"`
		History *activityHistoryView `json:"history"`
	}
	e.api(http.MethodGet, "/api/activity?history=1&ws=ws-closed&type=tool", nil, &toolOnly)
	if len(toolOnly.Items) != 0 {
		t.Fatalf("type=tool returned message history: %+v", toolOnly.Items)
	}
	if toolOnly.History == nil || toolOnly.History.Partial {
		t.Fatalf("type=tool history status = %+v", toolOnly.History)
	}
}

func TestActivityTimelineHistoryDedupesLiveCardMessages(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	base := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	ws := "ws-live"
	transcript := filepath.Join(e.home, ".claude", "projects", "-work-proj", "s-live.jsonl")
	records := make([]map[string]any, 0, 105)
	for i := 0; i < 105; i++ {
		records = append(records, historyUserRecord(fmt.Sprintf("live-u-%03d", i), fmt.Sprintf("实时提问-%03d", i), base.Add(time.Duration(i)*time.Second)))
	}
	writeHistoryRecords(t, transcript, records...)
	m := createHistoryRun(t, "run-live", ws, "实时会话", "s-live", transcript, base.Add(-time.Minute))
	meta, err := json.Marshal(agentMeta{Run: m.ID, Profile: "Fake CC", Engine: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	info := ptyd.Info{ID: "term-live", WS: ws, Agent: meta, Alive: true}
	e.s.agents.listUnclaimed = func(context.Context) ([]ptyd.Info, int, int, error) {
		return []ptyd.Info{info}, 0, 0, nil
	}
	e.s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		return []ptyd.Info{info}, 0, nil
	}

	// Wait until the live card has loaded the latest 100 user turns.
	deadline := time.Now().Add(10 * time.Second)
	var live struct {
		Items []activityEvent `json:"items"`
	}
	for {
		e.api(http.MethodGet, "/api/activity?ws="+ws, nil, &live)
		messages := 0
		for _, ev := range live.Items {
			if ev.Type == activityMessage {
				messages++
			}
		}
		if messages >= 100 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live card never showed 100 user turns (got %d items)", len(live.Items))
		}
		time.Sleep(30 * time.Millisecond)
	}

	var resp struct {
		Items   []activityEvent      `json:"items"`
		History *activityHistoryView `json:"history"`
	}
	e.api(http.MethodGet, "/api/activity?history=1&ws="+ws+"&limit=500", nil, &resp)
	if resp.History == nil || resp.History.Partial {
		t.Fatalf("history status = %+v", resp.History)
	}
	seen := map[string]bool{}
	liveCount, historyCount := 0, 0
	liveTexts := map[string]bool{}
	for _, ev := range resp.Items {
		if ev.Type != activityMessage {
			continue
		}
		if seen[ev.ID] {
			t.Fatalf("live/history merge duplicated %q", ev.ID)
		}
		seen[ev.ID] = true
		switch ev.Target.Kind {
		case "session":
			liveCount++
			liveTexts[ev.Text] = true
		case "history":
			historyCount++
			if ev.Target.Source == "" || ev.Target.Offset == nil || ev.Target.Engine != "claude" || ev.Target.Session != "s-live" {
				t.Fatalf("history supplement target wrong: %+v", ev.Target)
			}
		default:
			t.Fatalf("unexpected message target kind %q: %+v", ev.Target.Kind, ev)
		}
	}
	if liveCount != 100 || historyCount != 5 {
		t.Fatalf("message split live=%d history=%d, want 100 live + 5 older history", liveCount, historyCount)
	}
	// Older prompts beyond the card's 100-turn window come from history and
	// active card messages keep their in-place session target.
	for i := 0; i < 5; i++ {
		if !seen[m.ID+"/m/"+fmt.Sprintf("live-u-%03d", i)] {
			t.Fatalf("older history prompt live-u-%03d missing", i)
		}
	}
	for i := 5; i < 105; i++ {
		if !liveTexts[fmt.Sprintf("实时提问-%03d", i)] {
			t.Fatalf("live prompt %d missing from card view", i)
		}
	}
}

func codexHistoryUser(id, text string, at time.Time) map[string]any {
	return map[string]any{
		"timestamp": at.UTC().Format(time.RFC3339Nano),
		"type":      "response_item",
		"payload": map[string]any{
			"type": "message", "role": "user", "id": id,
			"content": []any{map[string]any{"type": "input_text", "text": text}},
		},
	}
}

func TestCollectActivityHistoryCodexLongSession(t *testing.T) {
	f := newHistoryFixture(t)
	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	transcript := filepath.Join(f.home, ".codex", "sessions", "2026", "11", "10", "rollout-cx.jsonl")
	records := make([]map[string]any, 0, 210)
	for i := 0; i < 205; i++ {
		records = append(records, codexHistoryUser(fmt.Sprintf("cx-%03d", i), fmt.Sprintf("Codex提问-%03d", i), base.Add(time.Duration(i)*time.Second)))
		if i == 50 {
			at := base.Add(time.Duration(i) * time.Second)
			records = append(records,
				codexHistoryUser("cx-env", "<environment_context>环境注入</environment_context>", at),
				codexHistoryUser("cx-perm", "<permissions instructions>权限说明</permissions instructions>", at),
				map[string]any{"timestamp": at.UTC().Format(time.RFC3339Nano), "type": "response_item",
					"payload": map[string]any{"type": "message", "role": "assistant", "id": "cx-a",
						"content": []any{map[string]any{"type": "output_text", "text": "回复"}}}},
			)
		}
	}
	writeHistoryRecords(t, transcript, records...)
	m := model.Manifest{
		Version: 1, ID: "run-codex", Created: base.Add(-time.Minute), CWD: "/work/proj",
		Profile:     model.Profile{Name: "Fake CX", Engine: "codex"},
		WorkspaceID: "ws-codex", RootSessionID: "cx-session", Transcript: transcript, Title: "Codex 会话",
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "cx-session", Transcript: transcript}); err != nil {
		t.Fatal(err)
	}
	events, status := collectActivityHistory(context.Background(), activityFilter{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), WS: "ws-codex", Types: map[string]bool{activityMessage: true},
	}, nil, 500)
	if status.Partial {
		t.Fatalf("codex history partial: %+v", status)
	}
	if len(events) != 205 {
		t.Fatalf("codex history events = %d, want 205", len(events))
	}
	for _, ev := range events {
		if ev.Target.Kind != "history" || ev.Target.Engine != "codex" || ev.Target.Session != "cx-session" || ev.Target.Source == "" || ev.Target.Offset == nil {
			t.Fatalf("codex target wrong: %+v", ev.Target)
		}
		for _, bad := range []string{"环境注入", "权限说明", "回复"} {
			if strings.Contains(ev.Text, bad) {
				t.Fatalf("codex non-user content leaked: %q", ev.Text)
			}
		}
	}
}

func TestActivityHistoryTiedTimestampPagination(t *testing.T) {
	f := newHistoryFixture(t)
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	transcript := f.transcriptPath("s-tie", "-work-proj")
	// Deliberately append in reverse ID order across the cached reader's cap.
	var records []map[string]any
	for i := 209; i >= 0; i-- {
		records = append(records, historyUserRecord(fmt.Sprintf("u-%03d", i), "提问", base))
	}
	writeHistoryRecords(t, transcript, records...)
	createHistoryRun(t, "tie", "ws", "标题", "s-tie", transcript, base.Add(-time.Minute))
	filter := activityFilter{WS: "ws", History: true}
	want := 209
	for {
		events, status := collectActivityHistory(t.Context(), filter, nil, 30)
		if status.Partial {
			t.Fatal(status)
		}
		sortActivityEvents(events)
		page, cursor := pageActivityEvents(events, 30)
		for i := len(page) - 1; i >= 0; i-- {
			if page[i].msgNativeID != fmt.Sprintf("u-%03d", want) {
				t.Fatalf("got %q, want %d", page[i].msgNativeID, want)
			}
			want--
		}
		if cursor == "" {
			break
		}
		filter.Cursor, filter.HasCursor = decodeActivityCursor(cursor)
		if !filter.HasCursor {
			t.Fatal("bad cursor")
		}
	}
	if want != -1 {
		t.Fatalf("last missing id %d", want)
	}
}

func TestActivityHistorySkipsOnlyRecordedAutomaticWrites(t *testing.T) {
	f := newHistoryFixture(t)
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	transcript := f.transcriptPath("s-auto", "-work-proj")
	records := []map[string]any{historyUserRecord("auto", "继续", base), historyUserRecord("manual", "继续", base.Add(time.Second))}
	for i := 2; i <= 200; i++ {
		records = append(records, historyUserRecord(fmt.Sprintf("r%d", i), "其他", base.Add(time.Duration(i)*time.Second)))
	}
	writeHistoryRecords(t, transcript, records...)
	m := createHistoryRun(t, "orig", "ws", "标题", "s-auto", transcript, base.Add(-time.Minute))
	createHistoryRun(t, "resumed", "ws", "新标题", "s-auto", transcript, base.Add(time.Minute))
	if err := store.AppendAutoInput(m.ID, model.AutoInput{At: base, Text: "继续", Reason: model.AutoPlanContinue}); err != nil {
		t.Fatal(err)
	}
	filter := activityFilter{History: true, Query: "继续"}
	events, status := collectActivityHistory(t.Context(), filter, nil, 2)
	if status.Partial || len(events) != 1 || events[0].msgNativeID != "manual" || events[0].Run != "resumed" {
		t.Fatalf("history: %+v %+v", events, status)
	}
	v := teamView{Run: "orig", UserTurns: []userTurnView{{NativeID: "auto", Text: "继续", At: base, By: "argo"}, {NativeID: "manual", Text: "继续", At: base.Add(time.Second)}}}
	if live := collectRunEventsFiltered(v, filter); len(live) != 1 || live[0].msgNativeID != "manual" {
		t.Fatalf("live: %+v", live)
	}
	if n := len(collectRunEventsFiltered(v, activityFilter{})); n != 2 {
		t.Fatalf("default result changed, got %d", n)
	}
}

func TestActivityHistorySkipsOldSourcesBeforeLimit(t *testing.T) {
	f := newHistoryFixture(t)
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for i := 0; i <= activityHistoryMaxRuns; i++ {
		id := fmt.Sprintf("run-%03d", i)
		path := f.transcriptPath(id, "-work-proj")
		writeHistoryRecords(t, path, historyUserRecord(id, "提问", base))
		createHistoryRun(t, id, "ws", "标题", id, path, base.Add(time.Duration(i)*time.Second))
		if i > 0 {
			old := base.Add(-24 * time.Hour)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	events, status := collectActivityHistory(t.Context(), activityFilter{From: base}, nil, 100)
	if status.Partial || len(events) != 1 || events[0].Run != "run-000" {
		t.Fatalf("history: %+v %+v", events, status)
	}
}

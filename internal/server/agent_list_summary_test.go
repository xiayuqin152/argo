package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/phone"
	"loom/internal/ptyd"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/review"
	"loom/internal/workspace"
)

// Exercise the real handlers and cached view without a TCP listener, native
// CLI, or developer state. The only process belongs to this fixture's PTY.
func agentListSummaryFixture(t *testing.T, v teamView, snap model.Snapshot) *env {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	// Keep the socket below Unix path limits even in a long worktree path.
	t.Chdir(root)
	client := ptydtest.Start(t, "pty.sock")
	ws := workspace.OpenAt(filepath.Join(root, "workspaces.json"))
	s, err := newServer(Timing{LoadEvery: time.Hour}, testToken, ws, client,
		fstest.MapFS{
			"index.html":  {Data: []byte(testPage)},
			"favicon.svg": {Data: []byte("<svg/>")},
			"js/app.js":   {Data: []byte("console.log(1)")},
			"css/app.css": {Data: []byte("body{}")},
		}, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	m := model.Manifest{Version: 1, ID: v.Run, WorkspaceID: v.WS, CWD: root,
		RootSessionID: snap.Agents[0].ID, Profile: model.Profile{Engine: "codex", Name: "Codex"}, Demo: true}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(agentMeta{Run: m.ID, Engine: "codex", Profile: "Codex"})
	if err != nil {
		t.Fatal(err)
	}
	term, err := client.Create(ptyd.CreateSpec{WS: v.WS, CWD: root, Command: []string{"/bin/cat"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	v.Terminal = term.ID
	ready := make(chan struct{})
	close(ready)
	s.agents.runs[m.ID] = &agentRun{manifest: m, snap: snap, loadedAt: time.Now(), ready: ready,
		view: v, viewRev: snap.Revision, viewAt: time.Now()}
	return &env{t: t, home: root, s: s, host: "127.0.0.1:21600"}
}

func TestAgentListMemberSummaryHandler(t *testing.T) {
	// The single-member handler rebuilds its task card from task metadata.
	// Keep all its detail-only evidence populated so a list read cannot erase it.
	long := strings.Repeat("完整问答与阻塞原文。", 200)
	report := &providers.TaskReport{Status: "partial", Summary: long, Changed: []string{"a.go"},
		Commits: []string{"abc123"}, Verified: []providers.VerifiedStep{{Cmd: "go test", OK: true}},
		Assumptions: []string{"detail assumption"}, Blockers: []string{"detail blocker"}}
	parent, depth := "lead", 1
	question := &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "question",
		Question: &providers.TaskQuestion{Text: long, Blocking: true}}}
	card := &taskCard{ID: "summary-worker", TaskID: "family", State: "done", Outcome: "partial", CLI: "codex", Role: "worker",
		Run: "worker-run", Question: question, Blockers: []string{long}, Report: report,
		ProtocolError: "协议诊断原文", ReportError: "汇报诊断原文", Prev: "old", Again: "origin", Next: []string{"next"},
		Retries: []string{"retry"}, Artifacts: []providers.TaskArtifact{{Path: "evidence.log", Label: "完整验收"}}, ReportFile: "report.md",
		Round: 2, Rounds: 2, Latest: "summary-worker", Race: &taskRaceView{ID: "race-id", Member: "worker"}}
	old := *card
	old.ID, old.Round, old.Outcome = "old", 1, "blocked"
	old.Report = &providers.TaskReport{Status: "blocked", Summary: long, Blockers: []string{long}}
	v := teamView{Run: store.NewID(), WS: "summary-ws", Leader: true, Members: []memberView{
		{ID: "native", Name: "native", Status: model.Active, CLI: "native-cli", Now: "详情活动", Usage: usageView{Model: "detail-model"}},
		{ID: "task:old", Name: "old", ParentID: &parent, Depth: &depth, Status: model.Complete, Task: &old},
		{ID: "task:summary-worker", Name: "worker", ParentID: &parent, Depth: &depth, Status: model.Complete, Task: card},
	}}
	snap := model.Snapshot{Revision: "summary-test", Agents: []model.Agent{
		{ID: "lead", Status: model.Complete}, {ID: "task:summary-worker", ParentID: "lead", Status: model.Complete},
	}}
	e := agentListSummaryFixture(t, v, snap)
	// The fixture uses a private state directory; put the task there too.
	protocolTaskFixture(t, providers.TaskMeta{ID: "summary-worker", TaskID: "family", ProtocolVersion: 1,
		Status: providers.TaskDone, Engine: "codex", CLI: "codex", Autonomy: providers.AutonomyReadonly,
		Report: report, Prev: "old", Again: "origin", Created: time.Now()}, "")
	read := func(path string, out any) []byte {
		t.Helper()
		w := e.do(http.MethodGet, path, nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
		return w.Body.Bytes()
	}
	var full, summary []map[string]any
	read("/api/agents?ws=summary-ws", &full)
	want, err := json.Marshal(v.Members)
	if err != nil {
		t.Fatal(err)
	}
	var wantMembers any
	if err := json.Unmarshal(want, &wantMembers); err != nil {
		t.Fatal(err)
	}
	if len(full) != 1 || !reflect.DeepEqual(full[0]["members"], wantMembers) {
		t.Fatal("default list changed its full members contract")
	}
	for _, path := range []string{"/api/agents?members=summary", "/api/agents?ws=summary-ws&members=summary"} {
		read(path, &summary)
		if len(summary) != 1 {
			t.Fatalf("summary cards=%d", len(summary))
		}
		members := summary[0]["members"].([]any)
		if len(members) != len(v.Members) {
			t.Fatal("summary dropped native members or historical rounds")
		}
		for i, raw := range members {
			m := raw.(map[string]any)
			for _, key := range []string{"now", "tone", "usage", "changes", "cwd", "plan", "said"} {
				if _, ok := m[key]; ok {
					t.Fatalf("summary member %d leaked detail-only %s", i, key)
				}
			}
			for _, key := range []string{"id", "name", "parentId", "depth", "status", "started", "ended", "ask"} {
				if !reflect.DeepEqual(m[key], wantMembers.([]any)[i].(map[string]any)[key]) {
					t.Fatalf("summary member %d changed %s", i, key)
				}
				if _, ok := m[key]; !ok {
					t.Fatalf("summary member %d omitted %s", i, key)
				}
			}
		}
		if _, ok := members[0].(map[string]any)["task"]; ok {
			t.Fatal("native member gained a task")
		}
		task := members[2].(map[string]any)["task"].(map[string]any)
		original := wantMembers.([]any)[2].(map[string]any)["task"].(map[string]any)
		for _, key := range []string{"id", "taskID", "state", "outcome", "cli", "role", "run", "blockers", "protocolError", "reportError", "round", "rounds", "latest"} {
			if !reflect.DeepEqual(task[key], original[key]) {
				t.Fatalf("summary changed task %s", key)
			}
		}
		if task["report"] != nil || task["question"].(map[string]any)["question"].(map[string]any)["text"] != long || task["race"].(map[string]any)["id"] != "race-id" {
			t.Fatal("summary lost question/race or included a nonblocked report body")
		}
		blocked := members[1].(map[string]any)["task"].(map[string]any)
		if blocked["report"] != nil || !reflect.DeepEqual(blocked["blockers"], []any{long}) {
			t.Fatal("summary must keep task blockers without a redundant blocked report")
		}
		for _, key := range []string{"artifacts", "reportFile", "worktree", "workdir", "check", "prev", "again", "next", "retries"} {
			if _, ok := task[key]; ok {
				t.Fatalf("summary task leaked detail-only %s", key)
			}
		}
		delete(summary[0], "members")
		fullTop := make(map[string]any)
		for k, value := range full[0] {
			if k != "members" {
				fullTop[k] = value
			}
		}
		if !reflect.DeepEqual(summary[0], fullTop) {
			t.Fatal("summary changed top-level agent fields")
		}
	}
	var team teamView
	read("/api/agents/"+v.Run+"?members=summary", &team)
	if !reflect.DeepEqual(team.Members, withScopes(context.Background(), v).Members) {
		t.Fatal("team detail lost full member content after summary read")
	}
	var detail memberDetail
	read("/api/agents/"+v.Run+"/members/task:summary-worker?members=summary", &detail)
	if detail.Task == nil || !reflect.DeepEqual(detail.Task.Report, report) || detail.Task.Prev != "old" || detail.Task.Again != "origin" {
		t.Fatalf("single member detail changed: %+v", detail.Task)
	}
	memberURL := "/api/agents/" + v.Run + "/members/task:summary-worker"
	firstMember := e.do(http.MethodGet, memberURL, nil, bearer)
	memberTag := firstMember.Header().Get("ETag")
	if memberTag != fmt.Sprintf(`"%x"`, sha256.Sum256(firstMember.Body.Bytes())) {
		t.Fatal("member ETag no longer hashes its exact complete JSON")
	}
	secondMember := e.do(http.MethodGet, memberURL, nil, bearer, func(r *http.Request) { r.Header.Set("If-None-Match", memberTag) })
	if secondMember.Code != http.StatusNotModified || secondMember.Body.Len() != 0 {
		t.Fatalf("shared encoder changed member validation: %d %s", secondMember.Code, secondMember.Body)
	}
	// Unknown query values retain the existing public representation.
	for _, query := range []string{"", "full", "unknown"} {
		read("/api/agents?members="+query, &full)
		if !reflect.DeepEqual(full[0]["members"], wantMembers) {
			t.Fatal("non-opt-in request no longer returns full members")
		}
	}
	var empty []any
	if b := read("/api/agents?ws=missing&members=summary", &empty); len(empty) != 0 || strings.TrimSpace(string(b)) != "[]" {
		t.Fatal("empty summary list must stay []")
	}
}

func TestTaskMemberCreated(t *testing.T) {
	created := time.Date(2026, 11, 14, 9, 0, 0, 123456789, time.UTC)
	started := created.Add(3 * time.Hour)
	for _, tc := range []struct {
		state            string
		created, started time.Time
	}{
		{providers.TaskQueued, created, time.Time{}},
		{providers.TaskCancelled, created, time.Time{}},
		{providers.TaskRunning, created, started},
		{providers.TaskDone, time.Time{}, started}, // legacy metadata
	} {
		snap := model.Snapshot{Agents: []model.Agent{{ID: "lead"}, {ID: "task:next", ParentID: "lead", Started: tc.started}}}
		metadata := map[string]providers.TaskMeta{
			"first": {ID: "first", Created: created.Add(-time.Hour)},
			"next":  {ID: "next", TaskID: "first", Status: tc.state, Created: tc.created},
		}
		team := buildTeamWithMetadata(model.Manifest{}, "", snap, started, "", metadata)
		for _, member := range []any{team.Members[0], summarizeMemberViews(team.Members)[0]} {
			data, err := json.Marshal(member)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Started string
				Task    map[string]any
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Started != tc.started.Format(time.RFC3339Nano) {
				t.Errorf("%T %s: started=%q, want %v", member, tc.state, got.Started, tc.started)
			}
			value, present := got.Task["created"]
			wantCreated := !tc.created.IsZero()
			if present != wantCreated || present && value != tc.created.Format(time.RFC3339Nano) {
				t.Errorf("%T %s: task.created=%v, execution created=%v", member, tc.state, value, tc.created)
			}
		}
	}
}

func TestAgentListMemberSummaryBlockedReport(t *testing.T) {
	report := &providers.TaskReport{Status: "blocked", Summary: "report summary", Blockers: []string{"report blocker"},
		Changed: []string{"detail.go"}, Commits: []string{"detail-commit"}}
	summaryOnly := &providers.TaskReport{Status: "blocked", Summary: strings.Repeat("必要回退原文。", 200)}
	for _, tc := range []struct {
		name       string
		blockers   []string
		report     *providers.TaskReport
		wantReport bool
	}{
		{"task blockers", []string{strings.Repeat("权威阻塞原文。", 200), "another task blocker"}, report, false},
		{"nil blockers", nil, report, true},
		{"empty blockers", []string{}, report, true},
		{"summary fallback", nil, summaryOnly, true},
		{"empty blockers summary fallback", []string{}, summaryOnly, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := agentCard{Members: []memberView{{ID: "task:blocked", Task: &taskCard{
				ID: "blocked", State: "done", Outcome: "blocked", Blockers: tc.blockers, Report: tc.report,
			}}}}
			encode := func(v any) string {
				w := httptest.NewRecorder()
				writeJSON(w, http.StatusOK, v)
				if w.Code != http.StatusOK || !json.Valid(w.Body.Bytes()) {
					t.Fatalf("invalid response: %d %s", w.Code, w.Body)
				}
				return w.Body.String()
			}
			full := encode(card)
			summary := summarizeMembers(card)
			if !reflect.DeepEqual(summary.Members[0].Task.Blockers, tc.blockers) {
				t.Fatal("summary changed authoritative task blockers")
			}
			var wire agentSummaryCard
			if err := json.Unmarshal([]byte(encode(summary)), &wire); err != nil {
				t.Fatal(err)
			}
			got := wire.Members[0].Task.Report
			if tc.wantReport {
				want := &taskReportSummary{Status: tc.report.Status, Summary: tc.report.Summary, Blockers: tc.report.Blockers}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("needed blocked report fallback changed: %+v", got)
				}
			} else if got != nil {
				t.Fatal("summary encoded a report shadowed by task blockers")
			}
			if after := encode(card); after != full {
				t.Fatal("summary read changed the full member/report used by detail consumers")
			}
		})
	}
}

// The existing fixture has an isolated in-process PTY and uses Handler directly:
// no HTTP listener, native CLI, user transcript or developer configuration.
func TestAgentTeamConditionalHandler(t *testing.T) {
	if isolate(t) {
		return
	}
	run, at := store.NewID(), time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	v := teamView{Run: run, WS: "conditional-ws", Leader: true, Revision: "fixed", Updated: at,
		Members: []memberView{{ID: "task:history", Task: &taskCard{ID: "history", Report: &providers.TaskReport{Status: "done", Summary: "full historical report"}}}}}
	snap := model.Snapshot{Revision: "fixed", Agents: []model.Agent{{ID: "lead", Status: model.Complete}}}
	e := agentListSummaryFixture(t, v, snap)
	entry := e.s.agents.runs[run]
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	m.Created = at
	if err := store.Write(run, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	entry.manifest = m
	assemblies, reads := 0, 0
	e.s.PhoneWaits = func(string) []phone.AgentWait { assemblies++; return nil }
	url := "/api/agents/" + run
	read := func(path, etag string) *httptest.ResponseRecorder {
		t.Helper()
		w := conditionalAgentsRead(t, e, path, etag)
		reads++
		if assemblies != reads {
			t.Fatalf("team assembled %d times for %d reads", assemblies, reads)
		}
		return w
	}
	first := read(url, "")
	if first.Code != 200 || !json.Valid(first.Body.Bytes()) || !strings.Contains(first.Body.String(), "full historical report") {
		t.Fatalf("first complete Lead: %d %s", first.Code, first.Body)
	}
	etag := first.Header().Get("ETag")
	if etag != fmt.Sprintf(`"%x"`, sha256.Sum256(first.Body.Bytes())) || first.Header().Get("Cache-Control") != "private, no-cache" ||
		!strings.Contains(first.Header().Get("Vary"), "Authorization") || !strings.Contains(first.Header().Get("Vary"), "Cookie") {
		t.Fatalf("complete private representation headers: %v", first.Header())
	}
	for _, validator := range []string{etag, "W/" + etag, `"different", W/` + etag} {
		w := read(url, validator)
		if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != etag {
			t.Fatalf("unchanged %q: %d %dB %v", validator, w.Code, w.Body.Len(), w.Header())
		}
	}
	if oldClient := read(url, ""); oldClient.Code != 200 || oldClient.Body.String() != first.Body.String() {
		t.Fatal("an old client no longer receives the complete 200 JSON")
	}
	changed := func(path string, contains string) {
		t.Helper()
		w := read(path, etag)
		if w.Code != 200 || w.Header().Get("ETag") == etag || !strings.Contains(w.Body.String(), contains) ||
			w.Header().Get("ETag") != fmt.Sprintf(`"%x"`, sha256.Sum256(w.Body.Bytes())) {
			t.Fatalf("final-field change must be a new complete 200: %d %s", w.Code, w.Body)
		}
		etag = w.Header().Get("ETag")
	}
	entry.view.Updated = at.Add(time.Second)
	changed(url, at.Add(time.Second).Format(time.RFC3339)) // revision unchanged, time only
	entry.view.Members[0].Task.Report.Summary = "changed historical report"
	changed(url, "changed historical report")
	changed(url+"?kit=1", `"kit":`)
	entry.snap.Rules = []model.RuleFile{{Path: filepath.Join(e.home, "rule.md"), Kind: "Project", Read: at}}
	changed(url+"?kit=1", "rule.md") // same kit variant, different final rules
	tokens := int64(123456)
	m.CodexContext = &model.CodexContext{WindowTokens: &tokens}
	if err := store.Write(run, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	changed(url+"?kit=1", `"windowTokens":123456`)
	file := filepath.Join(e.home, "saved.txt")
	write(t, file, "synthetic editor save")
	entry.view.Changes = []fileView{{Path: file}}
	changed(url, "saved.txt")
	review.EditorSaved(file)
	changed(url, `"savedAt":`)
	// A request canceled before terminal lookup must stop before assembly.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Host = e.host
	bearer(req)
	req.Header.Set("If-None-Match", "*")
	var canceled httptest.ResponseRecorder // Code stays zero until WriteHeader or Write.
	e.s.Handler().ServeHTTP(&canceled, req)
	if assemblies != reads || canceled.Code != 0 || canceled.Header().Get("ETag") != "" {
		t.Fatalf("pre-canceled read: %d extra assemblies, status %d, ETag %q", assemblies-reads, canceled.Code, canceled.Header().Get("ETag"))
	}
	entry.view.Usage.Cache = &cacheView{HitRatio: math.NaN()}
	if w := read(url, "*"); w.Code != 500 || w.Header().Get("ETag") != "" {
		t.Fatalf("encoding error must precede ETag: %d %s", w.Code, w.Body)
	}
	for _, request := range []struct {
		url  string
		auth bool
		code int
	}{{url, false, http.StatusUnauthorized}, {"/api/agents/missing-lead", true, http.StatusNotFound}, {url + "/members/missing", true, http.StatusNotFound}} {
		opts := []reqOpt{func(r *http.Request) { r.Header.Set("If-None-Match", "*") }}
		if request.auth {
			opts = append(opts, bearer)
		}
		w := e.do(http.MethodGet, request.url, nil, opts...)
		if w.Code != request.code || w.Header().Get("ETag") != "" {
			t.Fatalf("auth/404 bypassed by validator: %d %s", w.Code, w.Body)
		}
	}
}

type agentDetailEncodeProbe struct{ calls int }

func (p *agentDetailEncodeProbe) MarshalJSON() ([]byte, error) {
	p.calls++
	return []byte(`{"detail":"encoded once"}`), nil
}

func TestAgentDetailConditionalEncoding(t *testing.T) {
	p := &agentDetailEncodeProbe{}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	first := httptest.NewRecorder()
	writeAgentDetailJSON(first, r, p)
	r.Header.Set("If-None-Match", first.Header().Get("ETag"))
	second := httptest.NewRecorder()
	writeAgentDetailJSON(second, r, p)
	if p.calls != 2 || second.Code != 304 || second.Body.Len() != 0 {
		t.Fatal("each request must encode once, including validation; no cross-request body cache")
	}
	// These are final fields after request decoration, outside transcript Revision.
	v := teamView{Revision: "unchanged", Changes: []fileView{{Path: "a.go"}}}
	r.Header.Del("If-None-Match")
	last := httptest.NewRecorder()
	writeAgentDetailJSON(last, r, v)
	for _, mutate := range []func(){
		func() { v.Changes[0].pathScope = pathScope{Scope: "deleted"} },
		func() { v.Commits = &commitsView{Repo: "repo", Items: []commitView{}} },
	} {
		mutate()
		r.Header.Set("If-None-Match", last.Header().Get("ETag"))
		next := httptest.NewRecorder()
		writeAgentDetailJSON(next, r, v)
		if next.Code != 200 || next.Header().Get("ETag") == last.Header().Get("ETag") {
			t.Fatal("final scopes/commits were omitted from the validator")
		}
		last = next
	}
}

func TestAgentListMemberSummaryEmptyMembers(t *testing.T) {
	for _, members := range [][]memberView{nil, {}} {
		card := agentCard{Members: members}
		full, err := json.Marshal(card)
		if err != nil {
			t.Fatal(err)
		}
		summary, err := json.Marshal(summarizeMembers(card))
		if err != nil {
			t.Fatal(err)
		}
		var fullJSON, summaryJSON map[string]any
		if err := json.Unmarshal(full, &fullJSON); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(summary, &summaryJSON); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(fullJSON, summaryJSON) {
			t.Fatalf("empty members changed representation: %s -> %s", full, summary)
		}
	}
}

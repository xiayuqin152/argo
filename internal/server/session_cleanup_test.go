package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/rgdist/rgtest"
	"loom/internal/sessions"
)

type sessionCleanupPlanView struct {
	Plan       string                    `json:"plan"`
	Generation uint64                    `json:"generation"`
	Total      int                       `json:"total"`
	Entries    []sessionCleanupPlanEntry `json:"entries"`
}

type sessionCleanupExecuteView struct {
	Deleted int                    `json:"deleted"`
	Failed  int                    `json:"failed"`
	Results []sessionCleanupResult `json:"results"`
}

func TestSessionCleanupPlanFiltersAndExactExecution(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "cleanup-plan")
	e.workspace(root)
	paths := map[string]string{}
	for i := 0; i < 120; i++ {
		id := fmt.Sprintf("cleanup-%03d", i)
		paths[id] = writeClaudeSession(t, e.home, root, id, "shared needle", "Cleanup fixture")
	}
	outside := sessionRoot(t, e, "cleanup-other")
	paths["cleanup-outside"] = writeClaudeSession(t, e.home, outside, "cleanup-outside", "other project", "Other fixture")
	empty := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), "empty-cleanup.jsonl")
	write(t, empty, `{"type":"system","sessionId":"empty-cleanup","cwd":"`+root+`"}`+"\n")
	codex := filepath.Join(e.home, ".codex", "sessions", "rollout-cleanup.jsonl")
	write(t, codex, `{"type":"session_meta","payload":{"id":"cleanup-codex","cwd":"`+root+`","source":"cli"}}`+"\n"+`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex cleanup"}]}}`+"\n")
	paths["empty-cleanup"], paths["cleanup-codex"] = empty, codex
	old := time.Now().Add(-8 * 24 * time.Hour)
	for _, path := range paths {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.s.RG = func() string { return rgtest.Require(t) }
	create := func(query string) sessionCleanupPlanView {
		t.Helper()
		var plan sessionCleanupPlanView
		e.api("POST", "/api/sessions/cleanup-plans"+query, nil, &plan)
		if plan.Plan == "" || plan.Generation == 0 || plan.Total != len(plan.Entries) {
			t.Fatalf("bad plan: %+v", plan)
		}
		return plan
	}
	if got := create("?older=7&hideEmpty=0&q=needle"); got.Total != 120 {
		t.Fatalf("metadata filter before body plan: %+v", got)
	}
	plan := create("?older=7&hideEmpty=0&body=1&q=needle")
	if plan.Total != 120 {
		t.Fatalf("full body filter used only a page: %d", plan.Total)
	}
	for _, entry := range plan.Entries {
		if entry.Engine != "claude" || entry.ID == "cleanup-outside" || entry.Path != paths[entry.ID] || entry.Size <= 0 || entry.Error != "" {
			t.Fatalf("incorrect planned entry: %+v", entry)
		}
	}
	if got := create("?engine=claude&project=other&hideEmpty=0"); got.Total != 1 || got.Entries[0].ID != "cleanup-outside" {
		t.Fatalf("project filter: %+v", got)
	}
	if got := create("?engine=codex&hideEmpty=0"); got.Total != 1 || got.Entries[0].ID != "cleanup-codex" {
		t.Fatalf("engine filter: %+v", got)
	}
	if got := create("?q=empty-cleanup&hideEmpty=0"); got.Total != 1 || got.Entries[0].ID != "empty-cleanup" {
		t.Fatalf("include empty filter: %+v", got)
	}
	if got := create("?q=empty-cleanup"); got.Total != 0 {
		t.Fatalf("empty sessions were not hidden: %+v", got)
	}
	if got := create("?older=3650&hideEmpty=0"); got.Total != 0 {
		t.Fatalf("time filter: %+v", got)
	}

	item := func(entry sessionCleanupPlanEntry) map[string]string {
		return map[string]string{"engine": entry.Engine, "id": entry.ID}
	}
	outsideItem := map[string]string{"engine": "claude", "id": "cleanup-outside"}
	execute := func(body any) *httptest.ResponseRecorder {
		return e.do("POST", "/api/sessions/cleanup-plans/"+plan.Plan+"/execute", body, bearer)
	}
	badSelection := execute(map[string]any{"generation": plan.Generation, "confirm": true, "items": []map[string]string{item(plan.Entries[0]), outsideItem}})
	if badSelection.Code != http.StatusBadRequest {
		t.Fatalf("outside-plan selection: %d %s", badSelection.Code, badSelection.Body)
	}
	if _, err := os.Stat(paths[plan.Entries[0].ID]); err != nil {
		t.Fatalf("invalid selection partially executed: %v", err)
	}
	stale := execute(map[string]any{"generation": plan.Generation + 1, "confirm": true, "items": []map[string]string{item(plan.Entries[0])}})
	if stale.Code != http.StatusBadRequest {
		t.Fatalf("stale generation: %d %s", stale.Code, stale.Body)
	}
	tooMany := make([]map[string]string, sessionCleanupBatch+1)
	for i := range tooMany {
		tooMany[i] = item(plan.Entries[i])
	}
	if got := execute(map[string]any{"generation": plan.Generation, "confirm": true, "items": tooMany}); got.Code != http.StatusBadRequest {
		t.Fatalf("unbounded batch: %d %s", got.Code, got.Body)
	}
	if got := execute(map[string]any{"generation": plan.Generation, "confirm": false, "items": []map[string]string{item(plan.Entries[0])}}); got.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed batch: %d %s", got.Code, got.Body)
	}

	success, changed, linked, active := plan.Entries[0], plan.Entries[1], plan.Entries[2], plan.Entries[3]
	write(t, paths[changed.ID], `{"type":"user","sessionId":"`+changed.ID+`","cwd":"`+root+`","message":{"role":"user","content":"changed after review"}}`+"\n")
	if err := os.Link(paths[linked.ID], paths[linked.ID]+".alias"); err != nil {
		t.Fatal(err)
	}
	outsideProcess := exec.Command("sleep", "60")
	if err := outsideProcess.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { outsideProcess.Process.Kill(); outsideProcess.Wait() })
	pid := outsideProcess.Process.Pid
	start := providers.ProcessStart(pid)
	registry := filepath.Join(e.home, ".claude", "sessions", fmt.Sprintf("%d.json", pid))
	write(t, registry, fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"procStart":%q,"kind":"interactive","status":"busy","updatedAt":%d}`, pid, active.ID, root, start, time.Now().UnixMilli()))
	var executed sessionCleanupExecuteView
	e.api("POST", "/api/sessions/cleanup-plans/"+plan.Plan+"/execute", map[string]any{"generation": plan.Generation, "confirm": true, "items": []map[string]string{item(success), item(changed), item(linked), item(active)}}, &executed)
	if executed.Deleted != 1 || executed.Failed != 3 || len(executed.Results) != 4 {
		t.Fatalf("partial execution: %+v", executed)
	}
	if executed.Results[0].Trash == "" || executed.Results[0].Error != "" {
		t.Fatalf("success result: %+v", executed.Results[0])
	}
	if !strings.Contains(executed.Results[1].Error, "已变化") || !strings.Contains(executed.Results[2].Error, "归属") || !strings.Contains(executed.Results[3].Error, "进程") {
		t.Fatalf("failure reasons: %+v", executed.Results)
	}
	for _, entry := range []sessionCleanupPlanEntry{changed, linked, active} {
		if _, err := os.Stat(paths[entry.ID]); err != nil {
			t.Fatalf("failed record %s moved: %v", entry.ID, err)
		}
	}
	if _, err := os.Stat(paths[success.ID]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful record still present: %v", err)
	}
	var trash sessions.TrashPage
	e.api("GET", "/api/sessions/trash", nil, &trash)
	if trash.Total != 1 || trash.Entries[0].Token != executed.Results[0].Trash {
		t.Fatalf("batch did not use existing trash: %+v", trash)
	}
	e.s.sessionCleanupMu.Lock()
	e.s.sessionCleanupPlans[plan.Plan].Created = time.Now().Add(-sessionCleanupPlanTTL - time.Second)
	e.s.sessionCleanupMu.Unlock()
	expired := execute(map[string]any{"generation": plan.Generation, "confirm": true, "items": []map[string]string{item(plan.Entries[4])}})
	if expired.Code != http.StatusNotFound {
		t.Fatalf("expired plan executed: %d %s", expired.Code, expired.Body)
	}
	if _, err := os.Stat(paths[plan.Entries[4].ID]); err != nil {
		t.Fatalf("expired plan changed a record: %v", err)
	}
}

func TestSessionCleanupPlanScale(t *testing.T) {
	if os.Getenv("LOOM_CLEANUP_PERF") == "" {
		t.Skip("set LOOM_CLEANUP_PERF=1 to run the 5000-session fixture")
	}
	if isolate(t) {
		if out := os.Getenv("LOOM_CLEANUP_PERF_OUT"); out != "" {
			b, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(string(b))
		}
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "cleanup-scale")
	e.workspace(root)
	for i := 0; i < 5000; i++ {
		writeClaudeSession(t, e.home, root, fmt.Sprintf("cleanup-scale-%04d", i), "scale prompt", "Scale fixture")
	}
	scanStart := time.Now()
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	scanElapsed := time.Since(scanStart)
	start := time.Now()
	response := e.do("POST", "/api/sessions/cleanup-plans?engine=claude&hideEmpty=0", nil, bearer)
	elapsed := time.Since(start)
	if response.Code != http.StatusOK {
		t.Fatalf("scale plan: %d %s", response.Code, response.Body)
	}
	var plan sessionCleanupPlanView
	if err := json.Unmarshal(response.Body.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Total != 5000 || len(plan.Entries) != 5000 {
		t.Fatalf("scale plan truncated: total=%d entries=%d", plan.Total, len(plan.Entries))
	}
	line := fmt.Sprintf("5000-session cleanup plan generation: %s (index scan before timing: %s)", elapsed, scanElapsed)
	if out := os.Getenv("LOOM_CLEANUP_PERF_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Log(line)
}

func TestAgentSessionCleanupNeedsApproval(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "cleanup-approval")
	ws := e.workspace(root)
	caller := cliCaller{Run: "agent-cleanup", Workspace: ws, Agent: true}
	path := writeClaudeSession(t, e.home, root, "cleanup-approval", "keep until approved", "Cleanup approval")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	response := agentCLI(t, e, caller, "POST", "/api/sessions/cleanup-plans?engine=claude", nil)
	if response.Status != http.StatusOK || len(e.s.approvals.pending()) != 0 {
		t.Fatalf("read-only plan required approval: %d %s", response.Status, response.Body)
	}
	var plan sessionCleanupPlanView
	decodeAgentResponse(t, response, &plan)
	if plan.Total != 1 {
		t.Fatalf("agent plan: %+v", plan)
	}
	body := map[string]any{"generation": plan.Generation, "confirm": true, "items": []map[string]string{{"engine": "claude", "id": "cleanup-approval"}}}
	response = agentCLI(t, e, caller, "POST", "/api/sessions/cleanup-plans/"+plan.Plan+"/execute", body)
	if response.Status != http.StatusAccepted {
		t.Fatalf("destructive batch bypassed approval: %d %s", response.Status, response.Body)
	}
	var pending struct{ ID, Message, StatusUrl string }
	decodeAgentResponse(t, response, &pending)
	if pending.ID == "" || !strings.Contains(pending.Message, "已提交给用户确认") {
		t.Fatalf("approval receipt: %+v", pending)
	}
	var approval agentApprovalView
	decodeAgentResponse(t, agentCLI(t, e, caller, "GET", pending.StatusUrl, nil), &approval)
	if !strings.Contains(approval.Summary, "批量清理 1 个历史会话") {
		t.Fatalf("approval summary: %+v", approval)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("record deleted before approval: %v", err)
	}
	approved := e.do("POST", "/api/agent-approvals/"+pending.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	if approved.Code != http.StatusOK {
		t.Fatalf("approve cleanup: %d %s", approved.Code, approved.Body)
	}
	var view agentApprovalView
	decodeAgentResponse(t, argocli.Response{Status: approved.Code, Body: approved.Body.Bytes()}, &view)
	var executed sessionCleanupExecuteView
	decodeAgentResponse(t, argocli.Response{Status: view.HTTPStatus, Body: view.Result}, &executed)
	if executed.Deleted != 1 || executed.Failed != 0 || executed.Results[0].Trash == "" {
		t.Fatalf("approved cleanup: %+v", executed)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("approved record still present: %v", err)
	}
}

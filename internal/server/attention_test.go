package server

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func notificationAgent(t *testing.T, e *env, ws, cwd string) (terminalView, model.Manifest) {
	t.Helper()
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": cwd, "profile": "Fake CC"}, &term)
	m, err := store.Manifest(term.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := e.dial("/api/terminals/"+term.ID+"/io", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	readScreen(t, conn, "notify-ready")
	return term, m
}

func notificationEnv(t *testing.T) *env {
	t.Helper()
	// The queue and poll loops are Server fields; tens of milliseconds keep
	// the observable ordering without waiting out production-sized ticks.
	return notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
}

func notificationEnvWith(t *testing.T, timing Timing) *env {
	t.Helper()
	e := newEnvWith(t, timing)
	fakeAgent(t, e)
	// This fake CLI captures raw input without ever executing it as a shell
	// command. It is the sole writer of the private capture file for its run.
	write(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nstty raw -echo\nprintf notify-ready\nexec cat > \"$HOME/input-$LOOM_RUN_ID\"\n")
	return e
}

func notificationHook(t *testing.T, m model.Manifest, event string, extra map[string]any) {
	t.Helper()
	t.Setenv("LOOM_RUN_ID", m.ID)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	input := map[string]any{"hook_event_name": event, "session_id": m.RootSessionID}
	for key, value := range extra {
		input[key] = value
	}
	sendHook(t, input)
}

func waitNotificationInput(t *testing.T, e *env, run, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, _ := os.ReadFile(filepath.Join(e.home, "input-"+run))
		if string(got) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent input = %q, want %q", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNativeAttentionAndReplyAcrossWorkspaces(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, b := e.repos()
	wa, wb := e.workspace(a), e.workspace(b)
	ta, ma := notificationAgent(t, e, wa, a)
	tb, mb := notificationAgent(t, e, wb, b)
	question := "完整的问题\n" + strings.Repeat("保留原文和换行。", 180)
	options := []string{"保留本地修改", "重新生成", "稍后再说", "第四个选项"}
	labels := []any{}
	for _, option := range options {
		labels = append(labels, map[string]any{"label": option})
	}
	// Native records retain the full question even when a hook's activity
	// summary is short. The attention endpoint must use the native Ask text.
	record := map[string]any{
		"type": "assistant", "timestamp": time.Now().UTC(),
		"message": map[string]any{"content": []any{map[string]any{
			"type": "tool_use", "id": "question-call", "name": "AskUserQuestion",
			"input": map[string]any{"questions": []any{map[string]any{"question": question, "options": labels}}},
		}}},
	}
	data, _ := json.Marshal(record)
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), ma.RootSessionID+".jsonl"), string(data)+"\n")
	notificationHook(t, mb, "PermissionRequest", map[string]any{"tool_name": "Read", "tool_input": map[string]any{"file_path": "README.md"}})
	waitCard(t, e, wa, ma.ID, func(c agentCard) bool { return c.State == state.Waiting })
	waitCard(t, e, wb, mb.ID, func(c agentCard) bool { return c.State == state.Waiting })
	var snapshot struct {
		Waiting    []attentionQuestion `json:"waiting"`
		Errors     int                 `json:"errors"`
		Agents     []attentionAgent    `json:"agents"`
		Unreadable []string            `json:"unreadable"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 2 || snapshot.Errors != 0 {
		t.Fatalf("attention: %+v", snapshot)
	}
	if len(snapshot.Agents) != 2 {
		t.Fatalf("the snapshot must carry every run, not only waiting ones: %+v", snapshot.Agents)
	}
	for _, a := range snapshot.Agents {
		if a.State != state.Waiting || a.Run == "" || a.Terminal == "" || a.WS == "" || a.Title == "" || a.Label == "" {
			t.Fatalf("agent state is incomplete: %+v", a)
		}
		if a.BackgroundCommands != 0 {
			t.Fatalf("backgroundCommands is reserved until OR-029 wires it: %+v", a)
		}
		if a.Error != "" {
			t.Fatalf("N-5: a non-error run must not carry its old error text: %+v", a)
		}
	}
	var qa attentionQuestion
	for _, q := range snapshot.Waiting {
		if q.Run == ma.ID {
			qa = q
		}
	}
	if qa.QuestionID == "" || qa.Question != question || !reflect.DeepEqual(qa.Options, options) || qa.Terminal != ta.ID || qa.WS != wa || qa.Workspace != "test" {
		t.Fatalf("question was abbreviated or misrouted: %+v", qa)
	}
	var receipt map[string]string
	path := "/api/agents/" + ma.ID + "/reply"
	e.api(http.MethodPost, path, map[string]any{"terminal": ta.ID, "questionID": qa.QuestionID, "text": options[1]}, &receipt)
	if receipt["status"] != "sent" || receipt["id"] == "" {
		t.Fatalf("receipt: %v", receipt)
	}
	// WF-09: the option's number chooses it; its label + Enter would submit
	// the highlighted first option.
	waitNotificationInput(t, e, ma.ID, "2")
	waitNotificationInput(t, e, mb.ID, "")
	if w := e.do(http.MethodPost, path, map[string]any{"terminal": tb.ID, "questionID": qa.QuestionID, "text": "wrong agent"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("wrong terminal accepted: %d %s", w.Code, w.Body)
	}
	for _, text := range []string{"", " \n ", "\x1b[201~echo injected", "\x00", "a\u009b201~b", strings.Repeat("x", 65537)} {
		if w := e.do(http.MethodPost, path, map[string]any{"terminal": ta.ID, "text": text}, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("bad reply %q: %d", text[:min(20, len(text))], w.Code)
		}
	}
	for _, endpoint := range []string{"/api/attention", path} {
		method := http.MethodGet
		if endpoint == path {
			method = http.MethodPost
		}
		if w := e.do(method, endpoint, nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s: %d", endpoint, w.Code)
		}
	}
	if w := e.do(http.MethodPost, path, map[string]any{"terminal": ta.ID, "text": "cross origin"}, bearer, origin("https://example.com")); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin reply: %d", w.Code)
	}
	if w := e.do(http.MethodPost, "/api/agents/nobody/reply", map[string]any{"terminal": ta.ID, "questionID": qa.QuestionID, "text": "gone"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown agent: %d", w.Code)
	}
	notificationHook(t, mb, "StopFailure", map[string]any{"error": "rate_limit"})
	waitCard(t, e, wb, mb.ID, func(c agentCard) bool { return c.State == state.Error })
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 1 || snapshot.Errors != 1 {
		t.Fatalf("error counted as waiting: %+v", snapshot)
	}
	var errAgent *attentionAgent
	for i := range snapshot.Agents {
		if snapshot.Agents[i].Run == mb.ID {
			errAgent = &snapshot.Agents[i]
		}
	}
	if errAgent == nil || errAgent.State != state.Error || errAgent.StateText == "" || errAgent.ErrorAt.IsZero() {
		t.Fatalf("the error run must keep its state, label and error identity: %+v", errAgent)
	}
	if len(snapshot.Unreadable) != 0 {
		t.Fatalf("R2-1: an error state run is not unreadable: %v", snapshot.Unreadable)
	}
	if errAgent.Error == "" || len([]rune(errAgent.Error)) > 300 {
		t.Fatalf("N-5: the current error is capped at 300 characters: %d", len([]rune(errAgent.Error)))
	}
}

func TestOrdinaryMessagesPauseWhileWaitingAndRecoverInOrder(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	path := "/api/agents/" + m.ID + "/queue"
	for i, text := range []string{"多行\r\n第一条", "第二条", "撤回这条"} {
		var receipt DeliverResult
		// Explicitly queued: a lone paste while working would go in at once (AG-11).
		e.api(http.MethodPost, path, map[string]any{"terminal": term.ID, "text": text, "submit": i == 1, "when": "queue"}, &receipt)
		if receipt.Delivered || receipt.Item == nil {
			t.Fatalf("working agent reply not queued: %v", receipt)
		}
		if i == 2 {
			e.api(http.MethodDelete, path+"/"+receipt.Item.ID, nil, nil)
		}
	}
	waitNotificationInput(t, e, m.ID, "")
	var pending queueView
	e.api(http.MethodGet, path, nil, &pending)
	if len(pending.Items) != 2 || pending.Items[0].Text != "多行\n第一条" {
		t.Fatalf("pending: %+v", pending)
	}
	dir, _ := store.Dir(m.ID)
	if info, err := os.Stat(filepath.Join(dir, queueFileName)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("queue file permission: %v %v", info, err)
	}
	// Replace only the delivery service, keeping the same real fake-CLI PTY:
	// this is the boundary a loomd upgrade crosses.
	e.s.queue.close()
	e.s.queue = newQueueHub(e.s)
	e.s.queue.start()
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Read"})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Waiting })
	time.Sleep(1100 * time.Millisecond) // delivery worker ticks while waiting
	waitNotificationInput(t, e, m.ID, "")
	e.api(http.MethodGet, path, nil, &pending)
	if len(pending.Items) != 2 {
		t.Fatalf("ordinary queue drained into a waiting question: %+v", pending)
	}
	notificationHook(t, m, "Stop", nil)
	waitNotificationInput(t, e, m.ID, "\x1b[200~多行\n第一条\x1b[201~\x1b[200~第二条\x1b[201~\r")
	q, err := e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(m.ID, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := store.Read(m.ID, queueFileName, &pending); err != nil || len(pending.Items) != 0 {
		t.Fatalf("queue did not drain: %+v %v", pending, err)
	}
}

// Ordinary submitted messages start a turn the hooks report only later: the
// next message must wait for a state change, not paste into the busy agent.
func TestQueuedMessagesWaitForTheTurnTheyStarted(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	path := "/api/agents/" + m.ID + "/queue"
	for _, text := range []string{"一", "二"} {
		var receipt DeliverResult
		e.api(http.MethodPost, path, map[string]any{"terminal": term.ID, "text": text, "submit": true}, &receipt)
		if receipt.Delivered || receipt.Item == nil {
			t.Fatalf("receipt: %v", receipt)
		}
	}
	notificationHook(t, m, "Stop", nil)
	first := "\x1b[200~一\x1b[201~\r"
	waitNotificationInput(t, e, m.ID, first)
	// The card settles to done only after the state debounce; the agent has
	// not reported the new turn yet, so the second message must still wait.
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
	waitNotificationInput(t, e, m.ID, first)
	var direct DeliverResult
	e.api(http.MethodPost, path, map[string]any{"terminal": term.ID, "text": "三", "submit": true}, &direct)
	if direct.Delivered || direct.Item == nil {
		t.Fatalf("reply bypassed the queue during the submitted turn: %v", direct)
	}
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	notificationHook(t, m, "Stop", nil)
	waitNotificationInput(t, e, m.ID, first+"\x1b[200~二\x1b[201~\r")
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	notificationHook(t, m, "Stop", nil)
	waitNotificationInput(t, e, m.ID, first+"\x1b[200~二\x1b[201~\r\x1b[200~三\x1b[201~\r")
}

// The menu bar lists only questions still pending: not those of ended members
// or those preceding a user reset, which state.Of ignores too.
func TestCurrentAsksDropsEndedAndResetQuestions(t *testing.T) {
	t.Parallel()
	reset := time.Now()
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Status: model.Waiting, Ask: &model.Ask{Kind: "question", At: reset.Add(time.Second)}},
		{ID: "ended", ParentID: "lead", Status: model.Complete, Ask: &model.Ask{Kind: "question", At: reset.Add(time.Second)}},
		{ID: "old", ParentID: "lead", Status: model.Waiting, Ask: &model.Ask{Kind: "permission", At: reset.Add(-time.Second)}},
		{ID: "live", ParentID: "lead", Status: model.Waiting, Ask: &model.Ask{Kind: "permission", At: reset.Add(time.Second)}},
	}}
	asks := []askView{{Agent: ""}, {Agent: "ended"}, {Agent: "old"}, {Agent: "live"}}
	got := []string{}
	for _, a := range currentAsks(asks, snap, reset) {
		got = append(got, a.Agent)
	}
	if !reflect.DeepEqual(got, []string{"", "live"}) {
		t.Fatalf("current asks = %q", got)
	}
}

// Deleting a workspace leaves its Agent terminals running (the confirmation
// says so). Their waiting questions must still reach the menu bar: the name
// falls back to the workspace id, exactly like AgentNotice.
func TestAttentionKeepsWaitingEntryForDeletedWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Read", "tool_input": map[string]any{"file_path": "README.md"}})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Waiting })
	if err := e.s.WS.Delete(ws); err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Waiting    []attentionQuestion `json:"waiting"`
		Errors     int                 `json:"errors"`
		Unreadable []string            `json:"unreadable"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot) // 200, not 404
	if len(snapshot.Waiting) != 1 || snapshot.Errors != 0 {
		t.Fatalf("attention for a deleted workspace: %+v", snapshot)
	}
	q := snapshot.Waiting[0]
	if q.Run != m.ID || q.Terminal != term.ID || q.WS != ws || q.Workspace != ws {
		t.Fatalf("waiting entry lost its workspace fallback: %+v", q)
	}
}

func TestAttentionTruncatesErrors(t *testing.T) {
	long := strings.Repeat("错误原因", 200)
	if got := truncateRunes(long, 300); len([]rune(got)) != 300 || !strings.HasPrefix(long, got) {
		t.Fatalf("truncateRunes = %d runes", len([]rune(got)))
	}
	if got := truncateRunes("短错误", 300); got != "短错误" {
		t.Fatalf("short error changed: %q", got)
	}
}

// D60: the sidebar's stable order key is the manifest's UTC creation time,
// present on the very first card.
func TestAgentCardsCarryManifestCreated(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	waitFirstRead(t, e.s.agents, m.ID)
	var cards []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	for _, card := range cards {
		if card.Run != m.ID {
			continue
		}
		if card.Created.IsZero() || !card.Created.Equal(m.Created) {
			t.Fatalf("card created = %v, manifest created = %v", card.Created, m.Created)
		}
		if card.Created.Location() != time.UTC {
			t.Fatalf("card created is not UTC: %v", card.Created)
		}
		return
	}
	t.Fatalf("run %s missing from /api/agents", m.ID)
}

// FT67-02: the shell tells same-titled Agents apart by worktree and start
// time, so each attention agent carries its terminal context and the
// manifest's creation time. Its label is the page's cliLabel name.
func TestAttentionAgentsCarryContextAndCreated(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	// A legacy profile named by its catalog id gets the page's display name.
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"claude","engine":"claude","command":"fakecc"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "claude", "context": "task:feat-a"}, &term)
	m, err := store.Manifest(term.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	waitFirstRead(t, e.s.agents, m.ID)
	var snapshot struct {
		Agents []attentionAgent `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	for _, agent := range snapshot.Agents {
		if agent.Run == m.ID {
			if agent.Context != "task:feat-a" || !agent.Created.Equal(m.Created) || agent.Created.IsZero() {
				t.Fatalf("attention context/created = %q/%v, want task:feat-a/%v", agent.Context, agent.Created, m.Created)
			}
			if agent.Label != "Claude Code" {
				t.Fatalf("label = %q, want Claude Code", agent.Label)
			}
			return
		}
	}
	t.Fatalf("run %s missing from /api/attention agents", m.ID)
}

// OR-029: the shell's completion notice names background commands still
// running, so /api/attention must carry the same count as the Agent card.
func TestAttentionReportsBackgroundCommandsForADoneRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "Stop", map[string]any{"background_tasks": []any{
		map[string]any{"id": "bg-1", "type": "shell", "description": "go test ./..."},
		map[string]any{"id": "bg-2", "type": "shell", "description": "dev server"},
	}})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done && c.Background == 2 })

	var snapshot struct {
		Agents []attentionAgent `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	for _, agent := range snapshot.Agents {
		if agent.Run != m.ID {
			continue
		}
		if agent.State != state.Done || agent.BackgroundCommands != 2 {
			t.Fatalf("attention agent state/background = %s/%d, want done/2", agent.State, agent.BackgroundCommands)
		}
		if !strings.Contains(agent.StateText, "后台 2 个命令运行中") {
			t.Fatalf("stateText lost the background note: %q", agent.StateText)
		}
		return
	}
	t.Fatalf("run %s missing from /api/attention agents", m.ID)
}

// D81: the shell ranks 「做完未看」 from the snapshot (「卡住」 from stuckSince),
// so a finished run nobody looked at is unread there, and only until it is seen.
func TestAttentionAgentsCarryUnreadUntilSeen(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done && c.Unread })
	agent := func() attentionAgent {
		var snapshot struct {
			Agents []attentionAgent `json:"agents"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &snapshot)
		for _, x := range snapshot.Agents {
			if x.Run == m.ID {
				return x
			}
		}
		t.Fatalf("run %s missing from /api/attention agents", m.ID)
		return attentionAgent{}
	}
	if x := agent(); !x.Unread || !x.StuckSince.IsZero() {
		t.Fatalf("done run unread/stuckSince = %v/%v, want true/zero", x.Unread, x.StuckSince)
	}
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/seen", nil, nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return !c.Unread })
	if x := agent(); x.Unread {
		t.Fatal("a seen run stays unread in /api/attention")
	}
}

// BG34-01: the Mac keeps itself awake on `working`, not on the interactive
// runs alone: a running background task (headless, no PTY, so not in agents)
// and a done run whose background commands still run count too; a finished
// or blocked task, an idle run and a waiting run do not.
func TestAttentionWorkingCountsBackgroundTasksAndCommands(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, idle := notificationAgent(t, e, ws, a)
	_, bg := notificationAgent(t, e, ws, a)
	notificationHook(t, idle, "UserPromptSubmit", nil)
	notificationHook(t, idle, "Stop", nil)
	notificationHook(t, bg, "Stop", map[string]any{"background_tasks": []any{
		map[string]any{"id": "bg-1", "type": "shell", "description": "go test ./..."},
	}})
	waitCard(t, e, ws, bg.ID, func(c agentCard) bool { return c.State == state.Done && c.Background == 1 })
	waitCard(t, e, ws, idle.ID, func(c agentCard) bool { return c.State == state.Done })
	working := func() int {
		var snapshot struct {
			Working *int `json:"working"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &snapshot)
		if snapshot.Working == nil {
			t.Fatal("/api/attention has no working count")
		}
		return *snapshot.Working
	}
	if got := working(); got != 1 {
		t.Fatalf("working = %d, want 1 (the run with a background command)", got)
	}
	now := time.Now()
	// The background runner is a separate process, not serve itself. Using
	// this test's PID makes the server a readonly task at the ptyd gate.
	runner := exec.Command("sleep", "60")
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runner.Process.Kill(); runner.Wait() })
	pid := runner.Process.Pid
	for _, m := range []providers.TaskMeta{
		{ID: "bg-running", Status: providers.TaskRunning, Created: now, RunnerPID: pid, RunnerStart: providers.ProcessStart(pid)},
		{ID: "bg-done", Status: providers.TaskDone, Created: now},
		{ID: "bg-blocked", Status: providers.TaskQueued, Outcome: providers.OutcomeBlocked, BlockedReason: "前置任务失败", Created: now},
	} {
		m.ProtocolVersion, m.Engine, m.CLI, m.Autonomy = providers.TaskProtocolVersion, "claude", "claude", providers.AutonomyReadonly
		protocolTaskFixture(t, m, "")
	}
	if got := working(); got != 2 {
		t.Fatalf("working = %d, want 2 (+ the running background task)", got)
	}
}

// One unreadable run is reported on its own card and in the error count; the
// healthy run's snapshot still succeeds.
func TestAttentionAndListAgentsReportOneUnreadableRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, good := notificationAgent(t, e, ws, a)
	notificationHook(t, good, "PermissionRequest", map[string]any{"tool_name": "Read"})
	waitCard(t, e, ws, good.ID, func(c agentCard) bool { return c.State == state.Waiting })

	badID := "20260101-000000-deadbeef"
	dir, err := store.Dir(badID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: badID, Profile: "Fake broken", Engine: "other"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{"/bin/cat"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })

	var snapshot struct {
		Waiting    []attentionQuestion `json:"waiting"`
		Errors     int                 `json:"errors"`
		Agents     []attentionAgent    `json:"agents"`
		Unreadable []string            `json:"unreadable"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 1 || snapshot.Waiting[0].Run != good.ID || snapshot.Errors != 1 {
		t.Fatalf("one unreadable run took down the snapshot: %+v", snapshot)
	}
	if len(snapshot.Unreadable) != 1 || snapshot.Unreadable[0] != badID {
		t.Fatalf("R2-1: unreadable = %v, want [%s]", snapshot.Unreadable, badID)
	}

	var cards []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	var bad *agentCard
	for i := range cards {
		if cards[i].Run == badID {
			bad = &cards[i]
		}
	}
	if bad == nil {
		t.Fatalf("unreadable run disappeared from the list: %+v", cards)
	}
	if bad.State != state.Error || !strings.Contains(bad.Error, "Agent 记录读取失败") ||
		!strings.Contains(bad.Error, "文件原样保留") || !strings.Contains(bad.Error, badID) {
		t.Fatalf("unreadable run card is not actionable: %+v", bad)
	}
	if bad.Terminal != term.ID || bad.WS != ws {
		t.Fatalf("unreadable run card lost its terminal identity: %+v", bad)
	}
}

// R2-1: an unreadable run is not deleted. When its record is repaired it
// returns to agents, so the shell resumes normal state transitions.
func TestAttentionUnreadableRunRecovers(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	badID := "20260101-000000-feedface"
	dir, err := store.Dir(badID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: badID, Profile: "Fake broken", Engine: "other"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{"/bin/cat"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })

	var snapshot struct {
		Agents     []attentionAgent `json:"agents"`
		Unreadable []string         `json:"unreadable"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Unreadable) != 1 || snapshot.Unreadable[0] != badID {
		t.Fatalf("unreadable = %v, want [%s]", snapshot.Unreadable, badID)
	}
	for _, agent := range snapshot.Agents {
		if agent.Run == badID {
			t.Fatal("an unreadable run must not appear in agents")
		}
	}
	// BG60-01: for an idle restart or a restore warning, a live Agent whose
	// record cannot be read counts as working.
	if working, err := e.s.WorkingAgents(); err != nil || len(working) != 1 || working[0].Run != badID {
		t.Fatalf("WorkingAgents = %+v, %v; want the unreadable live run", working, err)
	}

	manifest, err := json.Marshal(model.Manifest{
		Version: 1, ID: badID, Created: time.Now().UTC(), CWD: a,
		WorkspaceID: ws, LaunchID: store.UUID(), RootSessionID: store.UUID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	waitFirstRead(t, e.s.agents, badID)
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Unreadable) != 0 {
		t.Fatalf("repaired run still unreadable: %v", snapshot.Unreadable)
	}
	found := false
	for _, agent := range snapshot.Agents {
		if agent.Run == badID {
			found = true
		}
	}
	if !found {
		t.Fatalf("repaired run did not return to agents: %+v", snapshot.Agents)
	}
}

// attentionShellFixture is the snapshot pair the Mac shell's tests decode
// (AgentNotificationsTests). Run ids are role names there.
const attentionShellFixture = "../../mac/Tests/LoomKitTests/Fixtures/attention-error-and-deleted.json"

// R4-2: with a present run in error state, deleting another run's terminal
// yields a complete snapshot that simply omits it: the error run is counted in
// errors but is not unreadable, so the shell withdraws the deleted run's
// notices on this very snapshot. The live JSON must keep the fixture's shape.
func TestAttentionErrorRunDoesNotMakeADeletedRunLookUnreadable(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, failing := notificationAgent(t, e, ws, a)
	gone, deleted := notificationAgent(t, e, ws, a)
	notificationHook(t, failing, "StopFailure", map[string]any{"error": "rate_limit"})
	waitCard(t, e, ws, failing.ID, func(c agentCard) bool { return c.State == state.Error })
	notificationHook(t, deleted, "PermissionRequest", map[string]any{"tool_name": "Read"})
	waitCard(t, e, ws, deleted.ID, func(c agentCard) bool { return c.State == state.Waiting })

	data, err := os.ReadFile(attentionShellFixture)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Before map[string]any `json:"before"`
		After  map[string]any `json:"after"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{failing.ID: "run-error", deleted.ID: "run-deleted"}

	var before map[string]any
	e.api(http.MethodGet, "/api/attention", nil, &before)
	matchAttentionFixture(t, "before", before, fixture.Before, roles)

	e.api(http.MethodDelete, "/api/terminals/"+gone.ID, nil, nil)
	var after map[string]any
	deadline := time.Now().Add(10 * time.Second)
	for {
		after = nil
		e.api(http.MethodGet, "/api/attention", nil, &after)
		if len(after["agents"].([]any)) == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	matchAttentionFixture(t, "after", after, fixture.After, roles)
}

// matchAttentionFixture compares what the shell decides on: the field names
// at every level, the error count, unreadable, loading, and each run's state.
// Ids, texts and times are per run and are not compared.
func matchAttentionFixture(t *testing.T, name string, live, want map[string]any, roles map[string]string) {
	t.Helper()
	keys := func(m map[string]any) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	byRun := func(list any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, item := range list.([]any) {
			m := item.(map[string]any)
			run := m["run"].(string)
			if role, ok := roles[run]; ok {
				run = role
			}
			out[run] = m
		}
		return out
	}
	if !reflect.DeepEqual(keys(live), keys(want)) {
		t.Fatalf("%s: snapshot fields %v, fixture %v", name, keys(live), keys(want))
	}
	for _, field := range []string{"errors", "unreadable", "working"} {
		if !reflect.DeepEqual(live[field], want[field]) {
			t.Fatalf("%s: %s = %v, fixture %v", name, field, live[field], want[field])
		}
	}
	for _, list := range []string{"agents", "waiting"} {
		got, exp := byRun(live[list]), byRun(want[list])
		if len(got) != len(exp) {
			t.Fatalf("%s: %s runs %v, fixture %v", name, list, keys(anyMap(got)), keys(anyMap(exp)))
		}
		for run, w := range exp {
			g, ok := got[run]
			if !ok {
				t.Fatalf("%s: %s lacks %s: %v", name, list, run, live[list])
			}
			if !reflect.DeepEqual(keys(g), keys(w)) {
				t.Fatalf("%s: %s %s fields %v, fixture %v", name, list, run, keys(g), keys(w))
			}
			if list == "agents" && g["state"] != w["state"] {
				t.Fatalf("%s: %s state %v, fixture %v", name, run, g["state"], w["state"])
			}
		}
	}
}

func anyMap[V any](m map[string]V) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Review L2: a waiting run without a structured question offers one entry
// with no text, never its state label (「等你回答」 under a 「等你回答」 title).
func TestWaitingWithoutAQuestionHasNoQuestionText(t *testing.T) {
	got := waitingAsks(nil)
	if len(got) != 1 || got[0].Text != "" || got[0].Options == nil {
		t.Fatalf("waitingAsks(nil) = %+v", got)
	}
	asks := []askView{{QuestionID: "q", Text: "要继续吗？", Options: []string{"是"}}}
	if got := waitingAsks(asks); len(got) != 1 || got[0].Text != "要继续吗？" {
		t.Fatalf("a structured question is kept: %+v", got)
	}
}

// FT5-03: the Mac shell keeps a Mac awake while the local loomd's snapshot
// has a run in state "working" (LocalAwake.working). The live JSON must keep
// the fixture's shape and states: one working, one done, one waiting run.
func TestAttentionWorkingRunMatchesTheLocalAwakeFixture(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, working := notificationAgent(t, e, ws, a)
	_, done := notificationAgent(t, e, ws, a)
	_, waiting := notificationAgent(t, e, ws, a)
	notificationHook(t, working, "UserPromptSubmit", nil)
	notificationHook(t, done, "UserPromptSubmit", nil)
	notificationHook(t, done, "Stop", nil)
	notificationHook(t, waiting, "PermissionRequest", map[string]any{"tool_name": "Read"})
	waitCard(t, e, ws, working.ID, func(c agentCard) bool { return c.State == state.Working })
	waitCard(t, e, ws, done.ID, func(c agentCard) bool { return c.State == state.Done })
	waitCard(t, e, ws, waiting.ID, func(c agentCard) bool { return c.State == state.Waiting })

	data, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/attention-local-working.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Snapshot map[string]any `json:"snapshot"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	var live map[string]any
	e.api(http.MethodGet, "/api/attention", nil, &live)
	matchAttentionFixture(t, "snapshot", live, fixture.Snapshot,
		map[string]string{working.ID: "run-working", done.ID: "run-done", waiting.ID: "run-waiting"})
}

// BG60-01: a list WorkingAgents cannot read is an error, never "no Agent
// working": the idle restart and the restore preview act on that answer.
func TestWorkingAgentsReportsAListItCannotRead(t *testing.T) {
	if isolate(t) {
		return
	}
	for name, breakIt := range map[string]func(e *env){
		"ptyd": func(e *env) { e.s.PTY = &ptyd.Client{Socket: filepath.Join(e.home, "no-ptyd.sock")} },
		"workspaces": func(e *env) {
			if err := os.Chmod(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "workspaces.json"), 0); err != nil {
				e.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, _ := e.repos()
			e.workspace(a)
			if _, err := e.s.WorkingAgents(); err != nil {
				t.Fatalf("before: %v", err)
			}
			breakIt(e)
			if list, err := e.s.WorkingAgents(); err == nil {
				t.Fatalf("WorkingAgents = %+v, nil; want the read error", list)
			}
		})
	}
}

func TestAttentionReconcileMembersAndWorkflows(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := t0.Add(10 * time.Minute)
	reset := t0.Add(2 * time.Minute)

	// 1. ChildTTL expiry settles orphaned Active non-workflow subagent with deterministic Ended,
	//    while exempting active-workflow members, live unanswered Ask, and detached OwnsRunner.
	snap := model.Snapshot{
		Workflows: []model.Workflow{
			{ID: "wf-live", Name: "deploy", Status: model.WorkflowRunning, Started: t0.Add(3 * time.Minute), Updated: t0.Add(4 * time.Minute)},
			{ID: "wf-old", Name: "pre-reset", Status: model.WorkflowRunning, Started: t0, Updated: t0.Add(time.Minute)},
		},
		Agents: []model.Agent{
			{ID: "lead", Status: model.Done, StatusAt: t0.Add(5 * time.Minute)},
			{ID: "orphan", ParentID: "lead", Status: model.Active, Started: t0.Add(3 * time.Minute), StatusAt: t0.Add(3 * time.Minute)},
			{ID: "wf-member", ParentID: "lead", Status: model.Active, Started: t0.Add(3 * time.Minute), StatusAt: t0.Add(3 * time.Minute), Workflow: "wf-live"},
			{ID: "asking", ParentID: "lead", Status: model.Waiting, Started: t0.Add(3 * time.Minute), Ask: &model.Ask{Kind: "question", Text: "Continue?", At: t0.Add(3 * time.Minute)}},
			{ID: "runner", ParentID: "lead", Kind: "task:codex", Status: model.Active, Started: t0, StatusAt: t0},
			{ID: "pre-reset-member", ParentID: "lead", Status: model.Active, Started: t0, StatusAt: t0.Add(time.Minute)},
		},
	}

	wfs := currentWorkflows(workflowViews(snap.Workflows), snap, reset)
	if wfs[0].Status != model.WorkflowRunning || wfs[1].Status != model.WorkflowStopped {
		t.Fatalf("currentWorkflows = %+v, want [running, stopped]", wfs)
	}

	members := []memberView{
		{ID: "orphan", Status: model.Active, Started: t0.Add(3 * time.Minute)},
		{ID: "wf-member", Status: model.Active, Started: t0.Add(3 * time.Minute), Workflow: "wf-live"},
		{ID: "asking", Status: model.Waiting, Started: t0.Add(3 * time.Minute), Ask: true},
		{ID: "runner", Status: model.Active, Started: t0},
		{ID: "pre-reset-member", Status: model.Active, Started: t0},
	}
	got := currentMembers(members, snap, "claude", reset, now)
	if got[0].Status != model.Stopped || !got[0].Ended.Equal(t0.Add(3*time.Minute).Add(state.ChildTTL)) {
		t.Fatalf("orphan member = %+v, want Stopped with deterministic ChildTTL Ended", got[0])
	}
	if got[1].Status != model.Active {
		t.Fatalf("active-workflow member settled prematurely: %+v", got[1])
	}
	if got[2].Status != model.Waiting || !got[2].Ask {
		t.Fatalf("live unanswered Ask expired prematurely: %+v", got[2])
	}
	if got[3].Status != model.Active {
		t.Fatalf("detached runner settled prematurely: %+v", got[3])
	}
	if got[4].Status != model.Stopped || !got[4].Ended.Equal(reset) {
		t.Fatalf("pre-reset member = %+v, want Stopped at reset", got[4])
	}

	// 2. Stopped lead settles both active workflows and active-workflow members.
	stoppedSnap := snap
	stoppedSnap.Agents = append([]model.Agent(nil), snap.Agents...)
	stoppedSnap.Agents[0].Status = model.Stopped
	stoppedSnap.Agents[0].StatusAt = t0.Add(6 * time.Minute)
	if swfs := currentWorkflows(workflowViews(stoppedSnap.Workflows), stoppedSnap, time.Time{}); swfs[0].Status != model.WorkflowStopped {
		t.Fatalf("stopped lead left workflow running: %+v", swfs[0])
	}
	sgot := currentMembers(members, stoppedSnap, "claude", time.Time{}, now)
	if sgot[1].Status != model.Stopped || !sgot[1].Ended.Equal(t0.Add(6*time.Minute)) {
		t.Fatalf("stopped lead left workflow member active: %+v", sgot[1])
	}

	// 3. unmanagedMembersAt moves expired subagents into completed pool with non-zero Ended and empty Activity.
	uMembers := unmanagedMembersAt(model.Snapshot{
		Agents: []model.Agent{
			{ID: "lead", Status: model.Done, StatusAt: t0},
			{ID: "stale", ParentID: "lead", Name: "worker", Status: model.Active, Started: t0, StatusAt: t0, Activity: "reading"},
		},
	}, now)
	if len(uMembers) != 1 || uMembers[0].Status != model.Stopped || uMembers[0].Ended.IsZero() || uMembers[0].Activity != "" {
		t.Fatalf("unmanagedMembersAt stale = %+v, want Stopped with Ended and empty Activity", uMembers)
	}

	// 4. Done subagents keep model.Done and their original StatusAt/Ended in both
	//    reconcileMember and unmanagedMembersAt when lead is Stopped or reset is set,
	//    while stale asks on non-Active/non-Waiting members are still cleared.
	doneAt := t0.Add(time.Minute)
	doneMember := model.Agent{
		ID:       "done-worker",
		ParentID: "lead",
		Name:     "worker",
		Status:   model.Done,
		Started:  t0,
		StatusAt: doneAt,
	}
	doneSnap := model.Snapshot{
		Agents: []model.Agent{
			{ID: "lead", Status: model.Stopped, StatusAt: t0.Add(6 * time.Minute)},
			doneMember,
		},
	}
	if rec, changed := reconcileMember(doneSnap, doneMember, nil, reset, now); changed || rec.Status != model.Done || !rec.StatusAt.Equal(doneAt) {
		t.Fatalf("reconcileMember(Done) = (%+v, %v), want unchanged Done at %v", rec, changed, doneAt)
	}
	doneWithStaleAsk := doneMember
	doneWithStaleAsk.Ask = &model.Ask{Kind: "question", Text: "Stale?", At: t0.Add(time.Minute)}
	if rec, changed := reconcileMember(doneSnap, doneWithStaleAsk, nil, reset, now); !changed || rec.Status != model.Done || !rec.StatusAt.Equal(doneAt) || rec.Ask != nil {
		t.Fatalf("reconcileMember(Done+staleAsk) = (%+v, %v), want Done at %v with cleared Ask", rec, changed, doneAt)
	}
	uDone := unmanagedMembersAt(doneSnap, now)
	if len(uDone) != 1 || uDone[0].Status != model.Done || !uDone[0].Ended.Equal(doneAt) {
		t.Fatalf("unmanagedMembersAt(Done, stopped lead) = %+v, want Done with Ended=%v", uDone, doneAt)
	}
}

func TestReconcileMemberOldAskDoesNotBlockSettlement(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	reset := t0.Add(2 * time.Minute)
	now := t0.Add(10 * time.Minute)

	// 1. Active subagent with an old Ask past state.ChildTTL must settle to Stopped
	//    and clear Ask + Permission.
	activeWithOldAsk := model.Agent{
		ID:         "sub-expired",
		ParentID:   "lead",
		Status:     model.Active,
		Started:    t0.Add(3 * time.Minute),
		StatusAt:   t0.Add(3 * time.Minute),
		Ask:        &model.Ask{Kind: "permission", Text: "要执行：rm -rf tmp", At: t0.Add(3 * time.Minute)},
		Permission: &model.Ask{Kind: "permission", Text: "side perm", At: t0.Add(3 * time.Minute)},
	}
	liveLeadSnap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Status: model.Done, StatusAt: t0.Add(4 * time.Minute)},
		activeWithOldAsk,
	}}
	rec, changed := reconcileMember(liveLeadSnap, activeWithOldAsk, nil, reset, now)
	if !changed || rec.Status != model.Stopped || rec.Ask != nil || rec.Permission != nil || !rec.StatusAt.Equal(t0.Add(3*time.Minute).Add(state.ChildTTL)) {
		t.Fatalf("expired Active subagent with old Ask = (%+v, %v), want Stopped with nil Ask/Permission", rec, changed)
	}

	// 2. Stopped lead settles both Active and Waiting subagents even with a post-reset Ask.
	waitingWithAsk := model.Agent{
		ID:       "sub-wait",
		ParentID: "lead",
		Status:   model.Waiting,
		Started:  t0.Add(3 * time.Minute),
		StatusAt: t0.Add(3 * time.Minute),
		Ask:      &model.Ask{Kind: "question", Text: "Continue?", At: t0.Add(3 * time.Minute)},
	}
	stoppedLeadSnap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Status: model.Stopped, StatusAt: t0.Add(6 * time.Minute)},
		waitingWithAsk,
		activeWithOldAsk,
	}}
	for _, member := range []model.Agent{waitingWithAsk, activeWithOldAsk} {
		rec, changed := reconcileMember(stoppedLeadSnap, member, nil, reset, now)
		if !changed || rec.Status != model.Stopped || rec.Ask != nil || rec.Permission != nil || !rec.StatusAt.Equal(t0.Add(6*time.Minute)) {
			t.Fatalf("leadStopped for %s = (%+v, %v), want Stopped at lead StatusAt with nil Ask/Permission", member.ID, rec, changed)
		}
	}

	// 3. Pre-reset Waiting subagent with an old Ask settles to Stopped at reset.
	preResetWaiting := model.Agent{
		ID:       "sub-prereset",
		ParentID: "lead",
		Status:   model.Waiting,
		Started:  t0,
		StatusAt: t0.Add(time.Minute),
		Ask:      &model.Ask{Kind: "permission", Text: "old perm", At: t0.Add(time.Minute)},
	}
	rec, changed = reconcileMember(liveLeadSnap, preResetWaiting, nil, reset, now)
	if !changed || rec.Status != model.Stopped || rec.Ask != nil || !rec.StatusAt.Equal(reset) {
		t.Fatalf("preReset Waiting subagent = (%+v, %v), want Stopped at reset with nil Ask", rec, changed)
	}
}

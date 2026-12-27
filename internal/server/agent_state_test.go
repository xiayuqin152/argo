package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// cardOf is the run's card in /api/agents. A run whose first read is still in
// flight after firstLoadWait is left out of the listing and announced by an
// event when the read ends (listAgents), so a loaded machine can answer with
// no card at all: the card is waited for, not assumed.
func cardOf(t *testing.T, e *env, ws, run string) agentCard {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var cards []agentCard
		e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
		for _, c := range cards {
			if c.Run == run {
				return c
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no card for %s in %+v", run, cards)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitCard polls the run's card until ok accepts it.
func waitCard(t *testing.T, e *env, ws, run string, ok func(agentCard) bool) agentCard {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c := cardOf(t, e, ws, run)
		if ok(c) {
			return c
		}
		if time.Now().After(deadline) {
			t.Fatalf("card never matched: %+v", c.View)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func sendHook(t *testing.T, m map[string]any) {
	t.Helper()
	b, _ := json.Marshal(m)
	if err := providers.ReceiveHook(strings.NewReader(string(b))); err != nil {
		t.Fatal(err)
	}
}

// A corrupted attention.json is not the same as an absent one: the cooldown
// and the per-error mark would silently restart from zero. The read error is
// kept on the run, automatic continuation refuses to type, and the caller gets
// the real cause with an actionable next step.
func TestCorruptAttentionMarksAreVisibleAndPauseAutoContinue(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	_, _ = c.updateSettings(boolPtr(true), nil, nil)
	run := "run-marks"
	testRun(t, run)
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, marksFile), []byte(`{"seen_at":`), 0600); err != nil {
		t.Fatal(err)
	}
	e.s.agents.forget(map[string]bool{}) // force the next read from the corrupt file
	r, err := e.s.agents.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	if r.marksErr == nil {
		t.Fatal("the corrupt attention.json was swallowed")
	}
	msg := marksErrorMessage(r.manifest.ID, r.marksErr)
	if !strings.Contains(msg, marksFile) || !strings.Contains(msg, "argo state restore runs") || !strings.Contains(msg, "自动续跑已暂停") {
		t.Fatalf("message = %q", msg)
	}

	// Plan continuation must not write the PTY; the failure is reported.
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	writes := stubContinue(t, ptyd.Info{ID: "term-marks", Alive: true}, nil, doneView(t0, plan), nil)
	var notices []string
	e.s.ContinueNotice = func(ws, run, status, body string) { notices = append(notices, status+":"+body) }
	c.handleDone("ws1", run)
	if len(*writes) != 0 {
		t.Fatalf("an unreadable attention.json still wrote %q", *writes)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], marksFile) {
		t.Fatalf("notices = %q", notices)
	}
	st, err := c.stateFor(run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Plan.Status != "failed" || !strings.Contains(st.Plan.Reason, marksFile) {
		t.Fatalf("state = %+v", st.Plan)
	}

	// An absent file is still the normal first-run case.
	run2 := "run-no-marks"
	testRun(t, run2)
	r2, err := e.s.agents.entry(run2)
	if err != nil || r2.marksErr != nil {
		t.Fatalf("absent marks: err=%v marksErr=%v", err, r2.marksErr)
	}
}

// Regression test: /seen, /reset, manual /resume, PTY exit, and settleAutoResume
// must never overwrite a corrupt attention.json, must roll back in-memory
// tracker/waiting marks when saveMarks fails, and must keep auto-continue and
// automatic error resume paused across reloads.
func TestCorruptAttentionMarksNeverOverwritten(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: time.Hour})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nprintf 'ready\\n'\nwhile IFS= read -r line; do\n  if [ \"$line\" = \"exit-now\" ]; then\n    exit 0\n  fi\n  printf '%s\\n' \"$line\" >> \"$HOME/agent-input.log\"\ndone\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(e.home, "agent-input.log")
	a, _ := e.repos()
	ws := e.workspace(a)

	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	marksPath := filepath.Join(dir, marksFile)
	const corruptBody = `{"seen_at":`
	if err := os.WriteFile(marksPath, []byte(corruptBody), 0600); err != nil {
		t.Fatal(err)
	}
	e.s.agents.forget(map[string]bool{})

	assertCorruptIntact := func(stage string) {
		t.Helper()
		b, err := os.ReadFile(marksPath)
		if err != nil {
			t.Fatalf("%s: read %s: %v", stage, marksFile, err)
		}
		if string(b) != corruptBody {
			t.Fatalf("%s: %s was overwritten: got %q, want %q", stage, marksFile, string(b), corruptBody)
		}
	}

	entry, err := e.s.agents.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	if entry.marksErr == nil {
		t.Fatal("expected marksErr != nil after loading corrupt attention.json")
	}

	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	time.Sleep(5 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": m.RootSessionID, "tool_name": "Bash", "tool_input": map[string]any{"command": "echo hi"}})
	waitingCard := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting && c.Unread && c.Ask != nil })

	// 1. POST /api/agents/{run}/seen must fail without overwriting disk and must roll back SeenAt & WaitingSeen.
	w := e.do(http.MethodPost, "/api/agents/"+run+"/seen", map[string]any{"waitingIDs": []string{waitingCard.Ask.QuestionID}}, bearer)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), marksFile) || !strings.Contains(w.Body.String(), "文件保持原样") {
		t.Fatalf("/seen on corrupt attention.json = %d %s", w.Code, w.Body.String())
	}
	assertCorruptIntact("/seen")
	entry.mu.Lock()
	if !entry.track.SeenAt.IsZero() || len(entry.marks.WaitingSeen) != 0 {
		t.Fatalf("/seen did not roll back in-memory marks: seenAt=%v waitingSeen=%v", entry.track.SeenAt, entry.marks.WaitingSeen)
	}
	entry.mu.Unlock()
	if c := cardOf(t, e, ws, run); !c.Unread || c.State != state.Waiting {
		t.Fatalf("card changed after failed /seen: %+v", c.View)
	}

	// 2. POST /api/agents/{run}/reset must fail without overwriting disk and must roll back tracker & WaitingSeen.
	entry.mu.Lock()
	entry.marks.WaitingSeen = []string{waitingCard.Ask.QuestionID}
	prevTrack := entry.track
	entry.mu.Unlock()
	w = e.do(http.MethodPost, "/api/agents/"+run+"/reset", nil, bearer)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), marksFile) || !strings.Contains(w.Body.String(), "文件保持原样") {
		t.Fatalf("/reset on corrupt attention.json = %d %s", w.Code, w.Body.String())
	}
	assertCorruptIntact("/reset")
	entry.mu.Lock()
	if entry.track != prevTrack || !slices.Equal(entry.marks.WaitingSeen, []string{waitingCard.Ask.QuestionID}) {
		t.Fatalf("/reset did not roll back in-memory state: track=%+v (want %+v) waitingSeen=%v", entry.track, prevTrack, entry.marks.WaitingSeen)
	}
	entry.marks.WaitingSeen = nil
	entry.mu.Unlock()
	if c := cardOf(t, e, ws, run); c.State != state.Waiting {
		t.Fatalf("card flipped after failed /reset: %+v", c.View)
	}

	// 3. Manual POST /api/agents/{run}/resume {"auto":false} delivers the prompt, reports the write failure, and keeps disk intact.
	time.Sleep(5 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "rate_limit"})
	errCard := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	var autoRes resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": errCard.ErrorAt}, &autoRes)
	if autoRes.Sent || autoRes.Reason != "failed" || !strings.Contains(autoRes.Message, marksFile) {
		t.Fatalf("auto /resume on corrupt attention.json = %+v", autoRes)
	}
	assertCorruptIntact("auto /resume")

	var manualRes resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": false, "error": errCard.ErrorAt}, &manualRes)
	if !manualRes.Sent || manualRes.Reason != "ok" || !strings.Contains(manualRes.Message, "已发送；续跑状态未能写入") || !strings.Contains(manualRes.Message, marksFile) {
		t.Fatalf("manual /resume on corrupt attention.json = %+v", manualRes)
	}
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 || !strings.HasPrefix(strings.TrimSpace(lines[0]), "上一轮") {
		t.Fatalf("manual /resume input = %q", lines)
	}
	assertCorruptIntact("manual /resume")

	// 4. PTY exit (ptyExitedContext -> interruptContext) records interruption once in memory and never overwrites disk.
	time.Sleep(5 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	if err := e.s.PTY.Input(term.ID, []byte("exit-now\n")); err != nil {
		t.Fatal(err)
	}
	var exitedInfo ptyd.Info
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := e.s.PTY.Get(term.ID)
		if err == nil && !info.Alive {
			exitedInfo = info
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s never exited: %+v %v", term.ID, info, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := e.s.agents.ptyExitedContext(context.Background(), run, exitedInfo); err != nil {
		t.Fatalf("ptyExitedContext #1: %v", err)
	}
	assertCorruptIntact("ptyExitedContext #1")
	entry.mu.Lock()
	if !entry.marks.ExitMarked || entry.marks.ExitLaunch != m.LaunchID {
		t.Fatalf("exit mark not kept in memory: %+v", entry.marks)
	}
	entry.mu.Unlock()
	eventsPath := filepath.Join(dir, "events.jsonl")
	b1, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	count1 := strings.Count(string(b1), `"loom:interrupted"`)
	if count1 != 1 {
		t.Fatalf("expected 1 loom:interrupted event after first ptyExitedContext, got %d in %s", count1, b1)
	}
	if err := e.s.agents.ptyExitedContext(context.Background(), run, exitedInfo); err != nil {
		t.Fatalf("ptyExitedContext #2: %v", err)
	}
	assertCorruptIntact("ptyExitedContext #2")
	b2, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	if count2 := strings.Count(string(b2), `"loom:interrupted"`); count2 != count1 {
		t.Fatalf("second ptyExitedContext re-recorded interruption: got %d, want %d", count2, count1)
	}

	// 5. After cache eviction / restart, loadMarks still sees the intact corrupt file and keeps auto-continue paused.
	e.s.agents.forget(map[string]bool{})
	reloaded, err := e.s.agents.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.marksErr == nil {
		t.Fatal("reloaded run lost marksErr after /seen, /reset, manual /resume, and PTY exit")
	}
	assertCorruptIntact("after reload")

	c := e.s.continues
	_, _ = c.updateSettings(boolPtr(true), nil, nil)
	plan := &model.Plan{Items: []model.PlanItem{{Text: "next", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	writes := stubContinue(t, ptyd.Info{ID: term.ID, Alive: true}, nil, doneView(t0, plan), nil)
	c.handleDone(ws, run)
	if len(*writes) != 0 {
		t.Fatalf("auto-continue bypassed corrupt attention.json after reload and wrote %q", *writes)
	}

	// 6. Type-corrupt JSON must not partially populate AutoResumeCount or allow settleAutoResume to overwrite disk.
	runType := "run-type-corrupt-marks"
	testRun(t, runType)
	dirType, err := store.Dir(runType)
	if err != nil {
		t.Fatal(err)
	}
	typePath := filepath.Join(dirType, marksFile)
	const typeCorrupt = `{"seen_at":"not-a-time","auto_resume_count":2}`
	if err := os.WriteFile(typePath, []byte(typeCorrupt), 0600); err != nil {
		t.Fatal(err)
	}
	e.s.agents.forget(map[string]bool{})
	rt, err := e.s.agents.entry(runType)
	if err != nil {
		t.Fatal(err)
	}
	if rt.marksErr == nil {
		t.Fatal("expected marksErr != nil for type-corrupt attention.json")
	}
	rt.mu.Lock()
	if rt.marks.AutoResumeCount != 0 {
		t.Fatalf("loadMarks partially populated AutoResumeCount=%d from type-corrupt JSON", rt.marks.AutoResumeCount)
	}
	rt.marks.AutoResumeCount = 2 // even if set in memory, settleAutoResume must not write disk
	rt.mu.Unlock()
	e.s.agents.settleAutoResume(runType, state.Done)
	if got, err := os.ReadFile(typePath); err != nil || string(got) != typeCorrupt {
		t.Fatalf("settleAutoResume modified type-corrupt %s: got %q err=%v", marksFile, string(got), err)
	}
}

func TestAgentStatesThroughTheAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\necho \"fake-agent launch=$LOOM_LAUNCH_ID\"\nexec sleep 60\n")
	write(t, filepath.Join(bin, "fakeexit"), "#!/bin/sh\necho bye\n")
	os.Chmod(filepath.Join(bin, "fakeexit"), 0755)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"},{"name":"Fake Exit","engine":"claude","command":"fakeexit"}]}`)
	// The user's global Claude settings must survive the whole launch.
	settings := filepath.Join(e.home, ".claude", "settings.json")
	write(t, settings, `{"hooks":{},"model":"mine"}`)
	sum := func() [32]byte {
		b, err := os.ReadFile(settings)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(b)
	}
	before := sum()

	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil || m.LaunchID == "" {
		t.Fatalf("manifest launch id: %+v %v", m, err)
	}
	conn, _, err := e.dial("/api/terminals/"+term.ID+"/io", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	readScreen(t, conn, "fake-agent launch="+m.LaunchID)

	if c := cardOf(t, e, ws, run); c.State != state.Done || c.Text != "空闲" || c.Unread || c.Attention != 0 {
		t.Fatalf("new card: %+v", c.View)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working && c.Attention == 1 })

	// CwdChanged follows into the summary and both detail views.
	moved := filepath.Join(a, "sub")
	sendHook(t, map[string]any{"hook_event_name": "CwdChanged", "session_id": m.RootSessionID, "old_cwd": a, "new_cwd": moved})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.CWD == moved })
	var movedTeam teamView
	e.api(http.MethodGet, "/api/agents/"+run, nil, &movedTeam)
	var movedMember memberDetail
	e.api(http.MethodGet, "/api/agents/"+run+"/members/"+m.RootSessionID, nil, &movedMember)
	if movedTeam.CWD != moved || movedMember.CWD != moved {
		t.Fatalf("cwd: team=%q member=%q, want %q", movedTeam.CWD, movedMember.CWD, moved)
	}

	// Stop is done, after the 1.5 s debounce, and unread until seen.
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID})
	stopped := time.Now()
	c := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State != state.Working })
	if time.Since(stopped) < state.Debounce-100*time.Millisecond {
		t.Fatalf("done shown after %s", time.Since(stopped))
	}
	if c.State != state.Done || c.Status == "waiting" || !c.Unread || c.Attention != 2 || c.Text != "已完成" {
		t.Fatalf("after Stop: status=%s %+v", c.Status, c.View)
	}
	var team teamView
	e.api(http.MethodPost, "/api/agents/"+run+"/seen", nil, &team)
	if team.Unread || team.State != state.Done {
		t.Fatalf("seen: %+v", team.View)
	}

	// A permission request is waiting at once; reset clears it.
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	time.Sleep(5 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": m.RootSessionID, "tool_name": "Bash", "tool_input": map[string]any{"command": "make deploy"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting && c.Attention == 5 && c.Ask != nil })
	// A late event of another launch is dropped.
	t.Setenv("LOOM_LAUNCH_ID", "stale")
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "rate_limit"})
	time.Sleep(50 * time.Millisecond)
	if c := cardOf(t, e, ws, run); c.State != state.Waiting {
		t.Fatalf("stale launch changed the state: %+v", c.View)
	}
	e.api(http.MethodPost, "/api/agents/"+run+"/reset", nil, &team)
	if team.State != state.Done || team.Unread {
		t.Fatalf("reset: %+v", team.View)
	}
	if c := cardOf(t, e, ws, run); c.State != state.Done {
		t.Fatalf("card after reset: %+v", c.View)
	}
	var marks agentMarks
	if err := store.Read(run, marksFile, &marks); err != nil || marks.ResetAt.IsZero() || marks.SeenAt.IsZero() {
		t.Fatalf("marks: %+v %v", marks, err)
	}
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	time.Sleep(5 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "server_error", "error_details": "503"})
	c = waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	if c.Text != "上游出错" || c.Attention != 4 {
		t.Fatalf("StopFailure: %+v", c.View)
	}

	// Access control and unknown runs.
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/reset", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("reset without token: %d", w.Code)
	}
	for _, bad := range []string{"..%2F..%2Fetc", "20990101-000000-deadbeef"} {
		if w := e.do(http.MethodPost, "/api/agents/"+bad+"/reset", nil, bearer); w.Code != http.StatusNotFound {
			t.Fatalf("reset %s: %d", bad, w.Code)
		}
	}

	// A PTY that exits without a native stop settles as done(interrupted).
	var gone terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake Exit"}, &gone)
	t.Setenv("LOOM_RUN_ID", gone.Agent.Run)
	gm, _ := store.Manifest(gone.Agent.Run)
	t.Setenv("LOOM_LAUNCH_ID", gm.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": gm.RootSessionID})
	c = waitCard(t, e, ws, gone.Agent.Run, func(c agentCard) bool { return c.State == state.Done && c.Interrupted })
	if c.Text != "已中断" {
		t.Fatalf("exited PTY: %+v", c.View)
	}
	if sum() != before {
		t.Fatal("~/.claude/settings.json changed")
	}
}

func TestCompactingAndAgentCwdInViews(t *testing.T) {
	t.Parallel()
	leadAt := time.Date(2026, 12, 10, 10, 0, 5, 0, time.UTC)
	workerAt := time.Date(2026, 12, 10, 10, 1, 15, 0, time.UTC)
	now := workerAt.Add(10 * time.Second)
	lead := model.Agent{ID: "root", Status: model.Active, Compacting: true, CompactingAt: leadAt, Cwd: "/repo/sub"}
	snap := model.Snapshot{Agents: []model.Agent{lead, {ID: "w", ParentID: "root", Status: model.Active, Cwd: "/repo/other", Compacting: true, CompactingAt: workerAt}}}
	if text, tone := memberNow(snap, lead, "claude", now); text != "压缩中" || tone != toneActive {
		t.Fatalf("compacting now = %q %q", text, tone)
	}
	v := buildTeam(model.Manifest{ID: "run", CWD: "/repo"}, "term", snap, now, "")
	if v.CWD != "/repo/sub" || !v.Compacting || !v.CompactingAt.Equal(leadAt) {
		t.Fatalf("team follows agent cwd/compaction: %+v", v)
	}
	if len(v.Members) != 1 || v.Members[0].CWD != "/repo/other" || !v.Members[0].Compacting || !v.Members[0].CompactingAt.Equal(workerAt) {
		t.Fatalf("member cwd/compaction: %+v", v.Members)
	}
	card := summarize(v)
	if !card.Compacting || !card.CompactingAt.Equal(leadAt) {
		t.Fatalf("card compaction: %v %v", card.Compacting, card.CompactingAt)
	}
	detail, ok := buildMember(model.Manifest{ID: "run", CWD: "/repo"}, snap, "w")
	if !ok || !detail.Compacting || !detail.CompactingAt.Equal(workerAt) {
		t.Fatalf("member detail compaction: ok=%v compacting=%v compactingAt=%v", ok, detail.Compacting, detail.CompactingAt)
	}
	for name, val := range map[string]any{"teamView": v, "agentCard": card, "memberView": v.Members[0], "memberDetail": detail} {
		raw, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"compactingAt":"2026-12-10T10:`) {
			t.Fatalf("%s JSON missing compactingAt: %s", name, raw)
		}
	}

	// Non-compacting views must omit compactingAt (never serialize zero time).
	idleSnap := model.Snapshot{Agents: []model.Agent{
		{ID: "root", Status: model.Done, Compacting: false, CompactingAt: leadAt},
		{ID: "w", ParentID: "root", Status: model.Done, Compacting: false, CompactingAt: workerAt},
	}}
	iv := buildTeam(model.Manifest{ID: "run", CWD: "/repo"}, "term", idleSnap, now, "")
	ic := summarize(iv)
	id, _ := buildMember(model.Manifest{ID: "run", CWD: "/repo"}, idleSnap, "w")
	for name, val := range map[string]any{"teamView": iv, "agentCard": ic, "memberView": iv.Members[0], "memberDetail": id} {
		raw, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"compactingAt"`) {
			t.Fatalf("%s JSON must omit compactingAt when not compacting: %s", name, raw)
		}
	}

	// Reconciling a stale active member clears Compacting and CompactingAt.
	staleSnap := model.Snapshot{Agents: []model.Agent{
		{ID: "root", Status: model.Done, StatusAt: leadAt},
		{ID: "w", ParentID: "root", Status: model.Active, StatusAt: leadAt, Compacting: true, CompactingAt: workerAt},
	}}
	staleTeam := buildTeam(model.Manifest{ID: "run", CWD: "/repo"}, "term", staleSnap, now, "")
	reconciled := currentMembers(staleTeam.Members, staleSnap, "claude", time.Time{}, now.Add(state.ChildTTL+time.Minute))
	if len(reconciled) != 1 || reconciled[0].Compacting || !reconciled[0].CompactingAt.IsZero() {
		t.Fatalf("reconciled member left compacting=%v compactingAt=%v", reconciled[0].Compacting, reconciled[0].CompactingAt)
	}
}

func TestSummarizeAndDetailCarryAgentCwd(t *testing.T) {
	t.Parallel()
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "root", Status: model.Active, Cwd: "/ws/b"},
		{ID: "w", ParentID: "root", Status: model.Active, Cwd: "/ws/c"},
	}}
	m := model.Manifest{ID: "run", CWD: "/ws/a"}
	v := buildTeam(m, "term", snap, time.Now(), "")
	if v.CWD != "/ws/b" {
		t.Fatalf("team cwd = %q", v.CWD)
	}
	if card := summarize(v); card.CWD != "/ws/b" {
		t.Fatalf("card cwd = %q", card.CWD)
	}
	d, ok := buildMember(m, snap, "w")
	if !ok || d.CWD != "/ws/c" {
		t.Fatalf("member cwd = %q", d.CWD)
	}
}

func TestAgentEventSentDropsIdenticalRevisions(t *testing.T) {
	sent := agentEventSent{}
	ev := agentEvent{Run: "r", WS: "w", Revision: "rev1", State: "done"}
	if sent.duplicate(ev) {
		t.Fatal("first state event treated as duplicate")
	}
	sent.record(ev)
	if !sent.duplicate(ev) {
		t.Fatal("identical revision would be pushed again")
	}
	if sent.duplicate(agentEvent{Run: "r", WS: "w", Revision: "rev2", State: "done"}) {
		t.Fatal("a changed revision was dropped")
	}
	if sent.duplicate(agentEvent{Run: "r", WS: "w", Revision: "rev1", State: "working"}) {
		t.Fatal("a changed state on the same revision was dropped")
	}
	// Bare signals, removals and PTY restarts are never deduplicated.
	if sent.duplicate(agentEvent{Run: "r", WS: "w"}) {
		t.Fatal("a bare change signal was dropped")
	}
	if sent.duplicate(agentEvent{Run: "r", WS: "w", Removed: true}) {
		t.Fatal("a removal was dropped")
	}
	if sent.duplicate(agentEvent{Run: "r", WS: "w", ptyRestarted: true}) {
		t.Fatal("a PTY restart was dropped")
	}
	sent.record(agentEvent{Run: "r", WS: "w", Removed: true})
	if len(sent) != 0 {
		t.Fatalf("removal left state behind: %+v", sent)
	}
	if sent.duplicate(ev) {
		t.Fatal("a state after removal was dropped")
	}
}

// FT118-04: /clear shows on the card and the session view as `cleared`.
func TestClearedReachesTheCard(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: time.Hour})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup"})
	if c := cardOf(t, e, ws, run); c.Cleared != nil {
		t.Fatalf("cleared before /clear: %v", c.Cleared)
	}
	const fresh = "6a1f0c2e-2222-4333-8444-955566667777"
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": fresh, "source": "clear",
		"transcript_path": filepath.Join(e.home, ".claude", "projects", "p", fresh+".jsonl")})
	c := waitCard(t, e, ws, run, func(c agentCard) bool { return c.Cleared != nil })
	var v teamView
	e.api(http.MethodGet, "/api/agents/"+run, nil, &v)
	if v.Cleared == nil || !v.Cleared.Equal(*c.Cleared) {
		t.Fatalf("session view cleared = %v, card %v", v.Cleared, c.Cleared)
	}
}

func TestAgentHubEntryWithRunLockDoesNotHoldHubMuAcrossDiskIO(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	h := newAgentHub(s)
	s.agents = h

	runA, runB := store.NewID(), store.NewID()
	testRun(t, runA)
	testRun(t, runB)

	// Warm runB in h.runs and mark it followed.
	eB, err := h.entry(runB)
	if err != nil || eB == nil {
		t.Fatalf("warm entry(runB): e=%v err=%v", eB, err)
	}
	h.setFollow(runB, true)

	// Replace runA's attention.json with a FIFO so loadMarks() blocks mid-read.
	dirA, err := store.Dir(runA)
	if err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(dirA, marksFile)
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	type entryRes struct {
		e   *agentRun
		err error
	}
	doneA := make(chan entryRes, 1)
	go func() {
		e, err := h.entry(runA)
		doneA <- entryRes{e: e, err: err}
		close(doneA)
	}()

	// Opening the FIFO with O_WRONLY|O_NONBLOCK succeeds only once runA's
	// loadMarks() has opened it for reading; keeping w open holds loadMarks()
	// blocked in read() deterministically.
	var writer *os.File
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f, openErr := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if openErr == nil {
			writer = f
			break
		}
		time.Sleep(time.Millisecond)
	}
	if writer == nil {
		t.Fatal("runA entry() never opened attention.json FIFO in loadMarks()")
	}
	closed := false
	closeWriter := func() {
		if !closed {
			closed = true
			_, _ = writer.WriteString("{}\n")
			_ = writer.Close()
		}
	}
	t.Cleanup(func() {
		closeWriter()
		select {
		case <-doneA:
		case <-time.After(3 * time.Second):
		}
	})

	// While runA is blocked in loadMarks(), cached h.entry(runB) and h.followed(runB)
	// must complete immediately without blocking on global h.mu.
	otherDone := make(chan error, 1)
	go func() {
		got, err := h.entry(runB)
		if err != nil || got != eB {
			otherDone <- fmt.Errorf("entry(runB) = %v, %v; want %v", got, err, eB)
			return
		}
		if !h.followed(runB) {
			otherDone <- fmt.Errorf("followed(runB) = false, want true")
			return
		}
		h.setFollow(runB, false)
		if h.followed(runB) {
			otherDone <- fmt.Errorf("followed(runB) still true after setFollow(false)")
			return
		}
		otherDone <- nil
	}()
	select {
	case err := <-otherDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("h.entry(runB)/h.followed(runB) blocked on global agentHub.mu during runA disk I/O")
	}

	// Confirm runA is still blocked until we close the FIFO writer.
	select {
	case res := <-doneA:
		t.Fatalf("runA finished before FIFO closed: %+v", res)
	default:
	}

	closeWriter()
	select {
	case res := <-doneA:
		if res.err != nil || res.e == nil || res.e.marksErr != nil {
			t.Fatalf("runA entry after FIFO unblock = %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runA entry did not finish after FIFO writer closed")
	}
}

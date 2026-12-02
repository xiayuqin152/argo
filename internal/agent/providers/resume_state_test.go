package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

func launchedAt(t *testing.T, m model.Manifest, at time.Time) {
	t.Helper()
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, PID: 1, Started: at}); err != nil {
		t.Fatal(err)
	}
}

// A resumed CLI retains the interruption of its previous unfinished turn.
func TestResumedClaudeSessionLeftMidTurnIsInterrupted(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path,
		claudePrompt("2026-10-30T10:00:00Z", "run build"),
		claudeToolUse("2026-10-30T10:00:01Z", "t1"),
		claudeAssistant("2026-10-30T10:00:02Z", "tool_use", object{"type": "tool_use", "id": "q1", "name": "AskUserQuestion", "input": object{"questions": []any{object{"question": "which?", "options": []any{object{"label": "a"}}}}}}),
	)
	m := model.Manifest{Version: 1, ID: "resume-claude", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Resume: true, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	launchedAt(t, m, time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC))
	now := time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)
	s := Load(m)
	if r := state.Of(s, time.Time{}, now); r.State != state.Done || !r.Interrupted || state.Text(r) != "已中断" {
		t.Fatalf("state = %+v, want interrupted", r)
	}
	if s.Agents[0].Ask != nil || s.Agents[0].Open != nil {
		t.Fatal("old question/tool carried into new CLI")
	}
	if st := state.Stuckness(s.Agents[0], now); st.Suspected {
		t.Fatalf("stuck = %+v", st)
	}
	// the new process works: that evidence counts
	t.Setenv("LOOM_RUN_ID", m.ID)
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "s"})
	if r := state.Of(Load(m), time.Time{}, time.Now()); r.State != state.Working {
		t.Fatalf("after a prompt of the new process: %+v", r)
	}
}

func TestResumedCodexThreadLeftMidTurnIsInterrupted(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "2026", "01", "01", "rollout-cx.jsonl")
	writeLines(t, path, codexMeta("cx", "", ""), native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1))
	m := model.Manifest{Version: 1, ID: "resume-codex", NativeHome: home, Profile: model.Profile{Engine: "codex"}, Resume: true, RootSessionID: "cx", Transcript: path}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// without a launch record the dead turn still reads as working
	if r := state.Of(Load(m), time.Time{}, time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)); r.State != state.Working {
		t.Fatalf("fixture: %+v", r)
	}
	launchedAt(t, m, time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC))
	s := Load(m)
	if r := state.Of(s, time.Time{}, time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)); r.State != state.Done || !r.Interrupted || state.Text(r) != "已中断" {
		t.Fatalf("state = %+v, want interrupted", r)
	}
}

// The user's day: ptyd restarts, the leader is restored (a new launch), and the
// background tasks it dispatched kept running in their own runners. They must
// keep their state without occupying the leader CLI; only the
// leader's own and native members' earlier turns are settled.
func TestRelaunchedLeaderKeepsItsRunningTaskMembers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path,
		claudePrompt("2026-11-02T08:00:00Z", "dispatch"),
		claudeToolUse("2026-11-02T08:00:01Z", "t1"),
	)
	m := model.Manifest{Version: 1, ID: "relaunch-lead", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Resume: true, Leader: true, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	writeTaskFixture(t, TaskMeta{ID: "live", Run: m.ID, CLI: "claude", Engine: "claude", Status: TaskRunning, SessionID: "ts", Created: now.Add(-2 * time.Minute), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()), PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}, "work")
	launchedAt(t, m, now.Add(-time.Minute))
	s := Load(m)
	var member *model.Agent
	for i := range s.Agents {
		if s.Agents[i].ID == TaskMemberID("live") {
			member = &s.Agents[i]
		}
	}
	if member == nil || member.Status != model.Active {
		t.Fatalf("task member after the leader's relaunch = %+v, want active", member)
	}
	if s.Agents[0].Status == model.Active {
		t.Fatalf("the leader's own earlier turn is not running in the new CLI: %+v", s.Agents[0])
	}
	if r := state.Of(s, time.Time{}, now); r.State != state.Done {
		t.Fatalf("leader state = %+v, want its own CLI state", r)
	}
}

func TestSettleBeforeLaunchSkipsMembersWithTheirOwnRunner(t *testing.T) {
	before := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	launched := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	active := func(id, kind string) model.Agent {
		return model.Agent{ID: id, Kind: kind, Status: model.Active, StatusAt: before}
	}
	s := model.Snapshot{Agents: []model.Agent{active("lead", "claude"), active("sub", "subagent"), active("task:a", "task:dscc"), active("ext", "external:gemcc")}}
	settleBeforeLaunch(&s, launched)
	got := map[string]model.Status{}
	for _, a := range s.Agents {
		got[a.ID] = a.Status
	}
	want := map[string]model.Status{"lead": model.Stopped, "sub": model.Stopped, "task:a": model.Active, "ext": model.Active}
	for id, st := range want {
		if got[id] != st {
			t.Errorf("%s = %s, want %s", id, got[id], st)
		}
	}
}

func TestLoadRuntimeBelongsToLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, launch string
		exited       bool
		want         state.State
		interrupted  bool
	}{
		{"previous-exit", "old", true, state.Working, false},
		{"unidentified-exit", "", true, state.Working, false},
		{"previous-start", "old", false, state.Working, false},
		{"current-start", "new", false, state.Done, true},
		{"current-exit", "new", true, state.Error, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "s.jsonl")
			writeLines(t, path, claudePrompt("2026-11-03T10:00:00Z", "continue"))
			m := model.Manifest{ID: "restored", LaunchID: "new", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Resume: true}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			runtime := map[string]any{"launch_id": tc.launch, "started": "2026-11-03T10:01:00Z"}
			if tc.exited {
				runtime["exited"], runtime["exit_code"], runtime["error"] = "2026-11-03T10:02:00Z", 129, "wrapper exit"
			}
			if err := store.Write(m.ID, "runtime.json", runtime); err != nil {
				t.Fatal(err)
			}
			s := Load(m)
			r := state.Of(s, time.Time{}, time.Date(2026, 11, 3, 10, 3, 0, 0, time.UTC))
			if r.State != tc.want || r.Interrupted != tc.interrupted || s.ProcessExited != (tc.exited && tc.launch == m.LaunchID) {
				t.Fatalf("launch %q runtime %q: state=%+v exited=%v", m.LaunchID, tc.launch, r, s.ProcessExited)
			}
			if tc.launch != m.LaunchID && len(s.Warnings) != 0 {
				t.Fatalf("previous launch leaked warnings: %v", s.Warnings)
			}
		})
	}
}

func TestStateCleanExitPreservesCompletionAndDistinguishesInterrupts(t *testing.T) {
	started := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	exited := time.Date(2026, 11, 4, 10, 5, 0, 0, time.UTC)
	now := time.Date(2026, 11, 4, 10, 6, 0, 0, time.UTC)
	code0 := 0
	code1 := 1

	cases := []struct {
		name            string
		lines           []any
		endReason       string
		exitCode        *int
		markInterrupted bool
		wantStatus      model.Status
		wantState       state.State
		interrupted     bool
		wantText        string
	}{
		{
			name: "clean-exit-after-completed-turn",
			lines: []any{
				claudePrompt("2026-11-04T10:01:00Z", "finish task"),
				claudeAssistant("2026-11-04T10:02:00Z", "end_turn", object{"type": "text", "text": "done"}),
			},
			endReason:       model.EndExit,
			exitCode:        &code0,
			markInterrupted: true,
			wantStatus:      model.Complete,
			wantState:       state.Done,
			interrupted:     false,
			wantText:        "已完成",
		},
		{
			name: "clean-exit-after-esc-interrupted-turn",
			lines: []any{
				claudePrompt("2026-11-04T10:01:00Z", "do it"),
				claudeToolUse("2026-11-04T10:01:01Z", "t1"),
				claudeText("2026-11-04T10:02:00Z"),
			},
			endReason:   model.EndExit,
			exitCode:    &code0,
			wantStatus:  model.Complete,
			wantState:   state.Done,
			interrupted: true,
			wantText:    "已中断",
		},
		{
			name: "mid-turn-exit-code-zero-stays-stopped",
			lines: []any{
				claudePrompt("2026-11-04T10:01:00Z", "still working"),
				claudeToolUse("2026-11-04T10:01:01Z", "t1"),
			},
			endReason:   model.EndExit,
			exitCode:    &code0,
			wantStatus:  model.Stopped,
			wantState:   state.Done,
			interrupted: true,
			wantText:    "已中断",
		},
		{
			name: "mid-turn-exit-code-zero-with-pty-exited-stays-stopped",
			lines: []any{
				claudePrompt("2026-11-04T10:01:00Z", "still working"),
				claudeToolUse("2026-11-04T10:01:01Z", "t1"),
			},
			endReason:       model.EndExit,
			exitCode:        &code0,
			markInterrupted: true,
			wantStatus:      model.Stopped,
			wantState:       state.Done,
			interrupted:     true,
			wantText:        "已中断",
		},
		{
			name: "abnormal-end-reason-nil-exit-code-stays-stopped",
			lines: []any{
				claudePrompt("2026-11-04T10:01:00Z", "finish task"),
				claudeAssistant("2026-11-04T10:02:00Z", "end_turn", object{"type": "text", "text": "done"}),
			},
			endReason:   model.EndOOM,
			exitCode:    nil,
			wantStatus:  model.Stopped,
			wantState:   state.Done,
			interrupted: true,
			wantText:    "已中断",
		},
		{
			name: "nonzero-exit-stays-failed",
			lines: []any{
				claudePrompt("2026-11-04T10:01:00Z", "finish task"),
				claudeAssistant("2026-11-04T10:02:00Z", "end_turn", object{"type": "text", "text": "done"}),
			},
			endReason:   model.EndExit,
			exitCode:    &code1,
			wantStatus:  model.Failed,
			wantState:   state.Error,
			interrupted: false,
			wantText:    "出错",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "s.jsonl")
			writeLines(t, path, tc.lines...)
			m := model.Manifest{
				Version:       1,
				ID:            "exit-" + tc.name,
				LaunchID:      "L1",
				Profile:       model.Profile{Engine: "claude"},
				RootSessionID: "s",
				Transcript:    path,
				Created:       started,
			}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			rt := model.Runtime{
				LaunchID:  m.LaunchID,
				PID:       1,
				Started:   started,
				Exited:    &exited,
				ExitCode:  tc.exitCode,
				EndReason: tc.endReason,
			}
			if err := store.Write(m.ID, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
			if tc.markInterrupted {
				if err := MarkInterrupted(m.ID, exited); err != nil {
					t.Fatal(err)
				}
			}
			s := Load(m)
			if s.Agents[0].Status != tc.wantStatus {
				t.Fatalf("lead status = %s, want %s", s.Agents[0].Status, tc.wantStatus)
			}
			r := state.Of(s, time.Time{}, now)
			if r.State != tc.wantState || r.Interrupted != tc.interrupted || state.Text(r) != tc.wantText {
				t.Fatalf("state = %+v text=%q, want state=%s interrupted=%v text=%q", r, state.Text(r), tc.wantState, tc.interrupted, tc.wantText)
			}
		})
	}
}

func TestEndedClaudeRunFreezesAtExitCutoffAndUnfreezesOnReopen(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	started := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	exited := time.Date(2026, 11, 4, 10, 5, 0, 0, time.UTC)
	code0 := 0

	// Pre-exit turn + a subagent started inside the 5s exitFlushGrace window
	// (testing StatusAt >= Started clamping), plus an untimestamped pre-exit title.
	writeLines(t, path,
		claudePrompt("2026-11-04T10:01:00Z", "original task"),
		claudeAssistant("2026-11-04T10:02:00Z", "end_turn", object{"type": "text", "text": "all done"}),
		object{"type": "custom-title", "customTitle": "Original Title"},
	)
	graceSubPath := filepath.Join(session, "subagents", "agent-grace.jsonl")
	appendFile(t, graceSubPath, jsonLine(t, object{
		"type": "user", "isSidechain": true, "agentId": "grace",
		"timestamp": "2026-11-04T10:05:02Z", "uuid": "g1",
		"message": object{"role": "user", "content": "flush inside grace"},
	}))

	m := model.Manifest{
		Version: 1, ID: "freeze-claude", LaunchID: "L1",
		Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Created: started,
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "runtime.json", model.Runtime{
		LaunchID: "L1", PID: 1, Started: started, Exited: &exited, ExitCode: &code0, EndReason: model.EndExit,
	}); err != nil {
		t.Fatal(err)
	}

	var loader Loader
	s1 := loader.Load(m)
	if !loader.state.nativeFrozen {
		t.Fatal("ended Claude run was not frozen after initial cutoff load")
	}
	if s1.Title != "Original Title" || len(s1.Agents[0].UserTurns) != 1 {
		t.Fatalf("initial ended snapshot = title:%q turns:%d", s1.Title, len(s1.Agents[0].UserTurns))
	}
	graceSub := agentOf(s1, "grace")
	if graceSub == nil || graceSub.Status != model.Stopped || graceSub.StatusAt.Before(graceSub.Started) {
		t.Fatalf("grace subagent StatusAt < Started or wrong status: %+v", graceSub)
	}

	// Simulate manual `claude --resume s` appending post-exit turns, untimestamped
	// custom-title, a post-exit subagent, and a post-exit workflow.
	appendFile(t, path,
		jsonLine(t, claudePrompt("2026-11-04T12:00:00Z", "resumed elsewhere"))+
			jsonLine(t, object{"type": "custom-title", "customTitle": "Hijacked Title"}),
	)
	appendFile(t, filepath.Join(session, "subagents", "agent-post.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "post", "timestamp": "2026-11-04T12:00:01Z", "uuid": "p1", "message": object{"role": "user", "content": "post"}}))
	postWFDir := filepath.Join(session, "subagents", "workflows", "wf_post_resume")
	appendFile(t, filepath.Join(postWFDir, "journal.jsonl"),
		`{"type":"launched","timestamp":"2026-11-04T12:00:02Z"}`+"\n"+
			`{"type":"started","timestamp":"2026-11-04T12:00:03Z","agentId":"wpost","label":"post-wf-agent","phase":"Facts"}`+"\n")
	appendFile(t, filepath.Join(postWFDir, "agent-wpost.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "wpost", "timestamp": "2026-11-04T12:00:03Z", "uuid": "wp1", "message": object{"role": "user", "content": "post wf"}}))

	// Polling the frozen ended run must NOT ingest post-exit turns, title, subagents, or workflows.
	s2, ok := loader.Refresh(m)
	if !ok {
		t.Fatal("Refresh on frozen ended run requested rebuild")
	}
	if s2.Title != "Original Title" || len(s2.Agents[0].UserTurns) != 1 || agentOf(s2, "post") != nil || len(s2.Workflows) != 0 {
		t.Fatalf("frozen ended run ingested post-exit activity: title=%q turns=%d agents=%d workflows=%+v", s2.Title, len(s2.Agents[0].UserTurns), len(s2.Agents), s2.Workflows)
	}
	// A fresh Loader of the same ended run (with post-exit workflow already on disk)
	// freezes at exitCutoff and subsequent Refresh calls do not trigger a rebuild loop.
	var freshLoader Loader
	sFresh := freshLoader.Load(m)
	if !freshLoader.state.nativeFrozen {
		t.Fatal("fresh Loader on ended Claude run was not frozen")
	}
	if sFresh.Title != "Original Title" || len(sFresh.Agents[0].UserTurns) != 1 || agentOf(sFresh, "post") != nil || agentOf(sFresh, "wpost") != nil || len(sFresh.Workflows) != 0 {
		t.Fatalf("fresh Load of ended run ingested post-exit activity: title=%q turns=%d agents=%d workflows=%+v", sFresh.Title, len(sFresh.Agents[0].UserTurns), len(sFresh.Agents), sFresh.Workflows)
	}
	sFreshRefresh, ok := freshLoader.Refresh(m)
	if !ok {
		t.Fatal("Refresh on fresh frozen ended run requested rebuild (rebuild loop)")
	}
	if sFreshRefresh.Title != "Original Title" || len(sFreshRefresh.Agents[0].UserTurns) != 1 || agentOf(sFreshRefresh, "post") != nil || agentOf(sFreshRefresh, "wpost") != nil || len(sFreshRefresh.Workflows) != 0 {
		t.Fatalf("fresh Refresh of ended run ingested post-exit activity: title=%q turns=%d agents=%d workflows=%+v", sFreshRefresh.Title, len(sFreshRefresh.Agents[0].UserTurns), len(sFreshRefresh.Agents), sFreshRefresh.Workflows)
	}

	// Reopening the run (new LaunchID without Exited) unfreezes and reads new turns.
	mReopen := m
	mReopen.LaunchID = "L2"
	if _, ok := loader.Refresh(mReopen); ok {
		t.Fatal("Refresh(keep=true) on reopen did not signal rebuild")
	}
	sReopened := loader.Load(mReopen)
	if loader.state.nativeFrozen || sReopened.Title != "Hijacked Title" || len(sReopened.Agents[0].UserTurns) != 2 {
		t.Fatalf("reopened run did not unfreeze: frozen=%v title=%q turns=%d", loader.state.nativeFrozen, sReopened.Title, len(sReopened.Agents[0].UserTurns))
	}
}

func TestEndedCodexRunFreezesAtExitCutoffAndRebuildsOnLateRuntime(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "rollout-root.jsonl")
	started := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	exited := time.Date(2026, 11, 4, 10, 5, 0, 0, time.UTC)
	code0 := 0

	rec := func(typ string, payload object, ts time.Time) object {
		return object{"type": typ, "timestamp": ts.Format(time.RFC3339), "payload": payload}
	}
	writeLines(t, path,
		rec("session_meta", object{"id": "root", "cwd": "/repo"}, started),
		rec("response_item", object{"type": "message", "id": "u1", "role": "user", "content": []any{object{"type": "input_text", "text": "first codex turn"}}}, started.Add(time.Minute)),
		rec("event_msg", object{"type": "task_complete"}, started.Add(2*time.Minute)),
	)
	m := model.Manifest{
		Version: 1, ID: "freeze-codex", LaunchID: "L1",
		Profile: model.Profile{Engine: "codex"}, RootSessionID: "root", Transcript: path, Created: started,
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}

	// Simulate late runtime.json race: post-exit turn is appended and read BEFORE runtime.json appears.
	appendFile(t, path, jsonLine(t, rec("response_item", object{"type": "message", "id": "u2", "role": "user", "content": []any{object{"type": "input_text", "text": "resumed turn"}}}, exited.Add(time.Hour))))
	var loader Loader
	sBefore := loader.Load(m)
	if len(sBefore.Agents[0].UserTurns) != 2 {
		t.Fatalf("before runtime.json: turns = %d, want 2", len(sBefore.Agents[0].UserTurns))
	}

	// Now runtime.json arrives with Exited before u2: Load rebuilds up to exitCutoff and freezes!
	if err := store.Write(m.ID, "runtime.json", model.Runtime{
		LaunchID: "L1", PID: 1, Started: started, Exited: &exited, ExitCode: &code0, EndReason: model.EndExit,
	}); err != nil {
		t.Fatal(err)
	}
	sAfter := loader.Load(m)
	if !loader.state.nativeFrozen || len(sAfter.Agents[0].UserTurns) != 1 || sAfter.Agents[0].Status != model.Complete {
		t.Fatalf("after late runtime.json: frozen=%v turns=%d status=%s", loader.state.nativeFrozen, len(sAfter.Agents[0].UserTurns), sAfter.Agents[0].Status)
	}
	// Further appends while frozen are ignored.
	appendFile(t, path, jsonLine(t, rec("response_item", object{"type": "message", "id": "u3", "role": "user", "content": []any{object{"type": "input_text", "text": "third turn"}}}, exited.Add(2*time.Hour))))
	sFrozen, ok := loader.Refresh(m)
	if !ok || len(sFrozen.Agents[0].UserTurns) != 1 {
		t.Fatalf("frozen codex poll: ok=%v turns=%d", ok, len(sFrozen.Agents[0].UserTurns))
	}
}

func TestLoadForExitStatusAtEarlyCrashAndPostReset(t *testing.T) {
	started := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	turnAt := started.Add(time.Minute)
	resetAt := started.Add(2 * time.Minute)
	exitAt := started.Add(3 * time.Minute)
	now := started.Add(4 * time.Minute)
	code0 := 0
	code1 := 1

	// (1) Empty transcript + non-zero exit code -> state.Error with At == exitAt.
	t.Run("empty-transcript-nonzero-exit", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := filepath.Join(t.TempDir(), "empty.jsonl")
		m := model.Manifest{Version: 1, ID: "early-crash", LaunchID: "L1", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Created: started}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 1, Started: started, Exited: &exitAt, ExitCode: &code1, EndReason: model.EndExit}); err != nil {
			t.Fatal(err)
		}
		s := Load(m)
		r := state.Of(s, time.Time{}, now)
		if r.State != state.Error || !r.At.Equal(exitAt) {
			t.Fatalf("empty crash state = %+v, want Error at %v", r, exitAt)
		}
	})

	// (2) Idle turn + Reset(resetAt) + later crash/OOM at exitAt > resetAt.
	t.Run("post-reset-crash-and-oom", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			exitCode    *int
			endReason   string
			wantState   state.State
			interrupted bool
		}{
			{"crash-nonzero", &code1, model.EndExit, state.Error, false},
			{"oom-abnormal", nil, model.EndOOM, state.Done, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				t.Setenv("XDG_STATE_HOME", t.TempDir())
				path := filepath.Join(t.TempDir(), "s.jsonl")
				writeLines(t, path,
					claudePrompt(started.Add(30*time.Second).Format(time.RFC3339), "hi"),
					claudeAssistant(turnAt.Format(time.RFC3339), "end_turn", object{"type": "text", "text": "hello"}),
				)
				m := model.Manifest{Version: 1, ID: "post-reset-" + tc.name, LaunchID: "L1", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Created: started}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 1, Started: started, Exited: &exitAt, ExitCode: tc.exitCode, EndReason: tc.endReason}); err != nil {
					t.Fatal(err)
				}
				s := Load(m)
				r := state.Of(s, resetAt, now)
				if r.State != tc.wantState || r.Interrupted != tc.interrupted || !r.At.Equal(exitAt) {
					t.Fatalf("post-reset %s: state = %+v, want %s interrupted=%v at %v", tc.name, r, tc.wantState, tc.interrupted, exitAt)
				}
			})
		}
	})

	// (3) Empty transcript + clean EndUserClose(exit 0) -> Done with Interrupted:false.
	t.Run("empty-transcript-clean-user-close", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := filepath.Join(t.TempDir(), "empty.jsonl")
		m := model.Manifest{Version: 1, ID: "clean-unused", LaunchID: "L1", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Created: started}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 1, Started: started, Exited: &exitAt, ExitCode: &code0, EndReason: model.EndUserClose}); err != nil {
			t.Fatal(err)
		}
		s := Load(m)
		r := state.Of(s, time.Time{}, now)
		if r.State != state.Done || r.Interrupted {
			t.Fatalf("unused clean close = %+v, want Done(Interrupted=false)", r)
		}
	})

	// (4) Clean EndExit after completed turn preserves prior StatusAt (no false Unread).
	t.Run("clean-exit-preserves-turn-statusat", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := filepath.Join(t.TempDir(), "s.jsonl")
		writeLines(t, path,
			claudePrompt(started.Add(30*time.Second).Format(time.RFC3339), "hi"),
			claudeAssistant(turnAt.Format(time.RFC3339), "end_turn", object{"type": "text", "text": "hello"}),
		)
		m := model.Manifest{Version: 1, ID: "clean-keep-at", LaunchID: "L1", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path, Created: started}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 1, Started: started, Exited: &exitAt, ExitCode: &code0, EndReason: model.EndExit}); err != nil {
			t.Fatal(err)
		}
		s := Load(m)
		if s.Agents[0].Status != model.Complete || !s.Agents[0].StatusAt.Equal(turnAt) {
			t.Fatalf("clean exit status=%s at=%v, want Complete at %v", s.Agents[0].Status, s.Agents[0].StatusAt, turnAt)
		}
	})
}


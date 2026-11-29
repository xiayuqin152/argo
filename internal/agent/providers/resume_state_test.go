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

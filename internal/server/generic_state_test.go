package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

func TestGenericTerminalState(t *testing.T) {
	t.Parallel()
	now := time.Now()
	// Notification without newer input means "needs you".
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Second), NotifyAt: now}, termSignals{}, now); s.State != state.Waiting || s.Attention != 5 {
		t.Fatalf("notify: %+v", s)
	}
	// The user typed afterwards: the request was answered.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute), NotifyAt: now.Add(-time.Minute), InputAt: now}, termSignals{}, now); s.State != state.Done || s.StateText != "空闲" {
		t.Fatalf("after input: %+v", s)
	}
	// Recent output or a title change is activity.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Second)}, termSignals{}, now); s.State != state.Working || s.Attention != 1 {
		t.Fatalf("output: %+v", s)
	}
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute), TitleAt: now.Add(-time.Second)}, termSignals{}, now); s.State != state.Working {
		t.Fatalf("title: %+v", s)
	}
	// Silence is idle, not a completion.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute)}, termSignals{}, now); s.State != state.Done || s.StateText != "空闲" {
		t.Fatalf("silence: %+v", s)
	}
	// BEL is a completion signal.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute), BellAt: now}, termSignals{}, now); s.State != state.Done || s.StateText != "已完成" {
		t.Fatalf("bell: %+v", s)
	}
	// No signal yet stays unknown, never a fake idle.
	if s := genericTerminalState(ptyd.Info{}, termSignals{}, now); s.State != "" || s.StateText != "" {
		t.Fatalf("empty: %+v", s)
	}
}

// UX-C01: the CLI's own OSC 7501 report wins over the generic guesses, and
// what loomd read from the stream replaces ptyd's notifyAt (an older ptyd
// records OSC 9;4 progress there).
func TestGenericTerminalStateProgramStatus(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := now.Add(-2 * time.Second)
	// Output a moment ago would say 运行中; a BEL would say 已完成.
	busy := ptyd.Info{OutputAt: now.Add(-time.Second), BellAt: now.Add(-time.Second)}
	for _, tc := range []struct {
		state, text string
		want        state.State
		attention   int
	}{
		{"working", "运行中", state.Working, 1},
		{"blocked", "等你回答", state.Waiting, 5},
		{"done", "已完成", state.Done, 0},
		{"idle", "空闲", state.Done, 0},
	} {
		s := genericTerminalState(busy, termSignals{ok: true, status: termStatus{State: tc.state, At: at}}, now)
		if s.State != tc.want || s.StateText != tc.text || s.Attention != tc.attention || !s.StateAt.Equal(at) {
			t.Fatalf("%s: %+v", tc.state, s)
		}
	}
	// A report while the user just typed still holds: the CLI knows best.
	if s := genericTerminalState(ptyd.Info{InputAt: now}, termSignals{ok: true, status: termStatus{State: "blocked", At: at}}, now); s.State != state.Waiting {
		t.Fatalf("blocked after input: %+v", s)
	}

	// Old ptyd: notifyAt was set by `OSC 9;4;3` (a turn started). The stream
	// reader saw no notification, so this is 运行中, not 等你回答.
	progress := ptyd.Info{OutputAt: now.Add(-time.Second), NotifyAt: now.Add(-time.Second)}
	if s := genericTerminalState(progress, termSignals{ok: true}, now); s.State != state.Working {
		t.Fatalf("progress counted as notification: %+v", s)
	}
	// A real notification the reader saw still means 等你回答.
	if s := genericTerminalState(progress, termSignals{ok: true, notifyAt: now.Add(-time.Second)}, now); s.State != state.Waiting || s.StateText != "等你回答" {
		t.Fatalf("notification: %+v", s)
	}
	// No reader yet: ptyd's fields apply unchanged.
	if s := genericTerminalState(progress, termSignals{}, now); s.State != state.Waiting {
		t.Fatalf("without a reader: %+v", s)
	}
	// A cleared or unknown report falls back to the generic signals.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute)}, termSignals{ok: true, status: termStatus{State: "rebooting"}}, now); s.StateText != "空闲" {
		t.Fatalf("unknown report: %+v", s)
	}
	// Recent live output strictly after an older turn's BEL beats Done.
	if s := genericTerminalState(ptyd.Info{InputAt: now.Add(-10 * time.Second), BellAt: now.Add(-5 * time.Second), OutputAt: now.Add(-time.Second)}, termSignals{}, now); s.State != state.Working || s.Attention != 1 {
		t.Fatalf("recent output after older bell: %+v", s)
	}
	// Output equal to BEL or older than genericActive stays Done.
	if s := genericTerminalState(ptyd.Info{InputAt: now.Add(-10 * time.Second), BellAt: now.Add(-time.Second), OutputAt: now.Add(-time.Second)}, termSignals{}, now); s.State != state.Done || s.StateText != "已完成" {
		t.Fatalf("output at bell time: %+v", s)
	}
	if s := genericTerminalState(ptyd.Info{InputAt: now.Add(-10 * time.Second), BellAt: now.Add(-6 * time.Second), OutputAt: now.Add(-4 * time.Second)}, termSignals{}, now); s.State != state.Done || s.StateText != "已完成" {
		t.Fatalf("stale output after bell: %+v", s)
	}
	// Active secondary OSC 7501 working job keeps generic state Working even if primary is done/idle.
	sec := termSignals{ok: true, status: termStatus{State: "done", At: at}}
	sec.applyStatus(termStatus{ID: "bg-1", State: "working"}, now.Add(-time.Second))
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute)}, sec, now); s.State != state.Working || s.Attention != 1 {
		t.Fatalf("secondary working over done primary: %+v", s)
	}
}

func TestManualTerminalStateLiveSignalsAndStaleWorkflow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	doneAt := now.Add(-10 * time.Second)
	doneSnap := model.Snapshot{Agents: []model.Agent{{ID: "lead", Status: model.Done, StatusAt: doneAt}}}

	t.Run("OSC 7501 working after native Done overrides Done", func(t *testing.T) {
		seen := termSignals{ok: true, status: termStatus{State: "working", At: doneAt.Add(time.Second)}}
		got, _ := manualTerminalState(doneSnap, providers.ManualSession{}, ptyd.Info{}, seen, terminalState{}, now)
		if got.State != state.Working || got.Attention != 1 {
			t.Fatalf("got %+v, want working", got)
		}
	})
	t.Run("OSC 7501 blocked after native Done overrides Done", func(t *testing.T) {
		seen := termSignals{ok: true, status: termStatus{State: "blocked", At: doneAt.Add(time.Second)}}
		got, _ := manualTerminalState(doneSnap, providers.ManualSession{}, ptyd.Info{}, seen, terminalState{}, now)
		if got.State != state.Waiting || got.Attention != 5 {
			t.Fatalf("got %+v, want waiting", got)
		}
	})
	t.Run("older OSC 7501 working before native Done stays Done", func(t *testing.T) {
		seen := termSignals{ok: true, status: termStatus{State: "working", At: doneAt.Add(-time.Second)}}
		got, _ := manualTerminalState(doneSnap, providers.ManualSession{}, ptyd.Info{}, seen, terminalState{}, now)
		if got.State != state.Done {
			t.Fatalf("got %+v, want done", got)
		}
	})
	t.Run("active secondary OSC 7501 working overrides native Done", func(t *testing.T) {
		seen := termSignals{ok: true, status: termStatus{State: "done", At: doneAt}}
		seen.applyStatus(termStatus{ID: "wf-job", State: "working"}, doneAt.Add(-5*time.Second))
		got, _ := manualTerminalState(doneSnap, providers.ManualSession{}, ptyd.Info{}, seen, terminalState{}, now)
		if got.State != state.Working {
			t.Fatalf("got %+v, want working", got)
		}
	})
	t.Run("ProcessStatus busy with newer ProcessStatusAt overrides native Done", func(t *testing.T) {
		sess := providers.ManualSession{ProcessStatus: "busy", ProcessStatusAt: doneAt.Add(time.Second)}
		got, _ := manualTerminalState(doneSnap, sess, ptyd.Info{}, termSignals{}, terminalState{}, now)
		if got.State != state.Working {
			t.Fatalf("got %+v, want working", got)
		}
	})
	t.Run("ProcessStatus busy with OutputAt >= native.At overrides native Done", func(t *testing.T) {
		sess := providers.ManualSession{ProcessStatus: "busy", ProcessStatusAt: doneAt.Add(-5 * time.Second)}
		got, _ := manualTerminalState(doneSnap, sess, ptyd.Info{OutputAt: doneAt}, termSignals{}, terminalState{}, now)
		if got.State != state.Working {
			t.Fatalf("got %+v, want working", got)
		}
	})
	t.Run("stale ProcessStatus busy with older ProcessStatusAt and older OutputAt stays Done", func(t *testing.T) {
		sess := providers.ManualSession{ProcessStatus: "busy", ProcessStatusAt: doneAt.Add(-5 * time.Second)}
		got, _ := manualTerminalState(doneSnap, sess, ptyd.Info{OutputAt: doneAt.Add(-time.Second)}, termSignals{}, terminalState{}, now)
		if got.State != state.Done {
			t.Fatalf("got %+v, want done", got)
		}
	})
	t.Run("2-minute quiet running workflow with idle ProcessStatus stays Working", func(t *testing.T) {
		launched := now.Add(-15 * time.Minute)
		wfAt := now.Add(-2 * time.Minute)
		snap := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Done, StatusAt: now.Add(-3 * time.Minute)},
				{ID: "sub-1", ParentID: "lead", Status: model.Active, StatusAt: wfAt, Seen: wfAt, Workflow: "wf_live", Phase: "Test"},
			},
			Workflows: []model.Workflow{
				{ID: "wf_live", Name: "deploy", Status: model.WorkflowRunning, Started: wfAt, Updated: wfAt},
			},
		}
		sess := providers.ManualSession{Engine: "claude", Started: launched, ProcessStatus: "idle", ProcessStatusAt: now.Add(-3 * time.Minute)}
		settled := settleStaleManualWorkflows(snap, sess, manualWorkflowCheck{ScreenChecked: true, ScreenIdle: true}, now)
		if settled.Workflows[0].Status != model.WorkflowRunning || settled.Agents[1].Status != model.Active {
			t.Fatalf("2-minute quiet workflow must stay running/active, got %+v / %+v", settled.Workflows[0], settled.Agents[1])
		}
		got, _ := manualTerminalState(settled, sess, ptyd.Info{}, termSignals{}, terminalState{}, now)
		if got.State != state.Working {
			t.Fatalf("2-minute quiet workflow must stay working, got %+v", got)
		}
	})
	t.Run("orphaned stale workflow with idle ProcessStatus and confirmed empty screen settles to Done", func(t *testing.T) {
		launched := now.Add(-20 * time.Minute)
		wfAt := now.Add(-12 * time.Minute)
		snap := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Done, StatusAt: now.Add(-11 * time.Minute)},
				{ID: "sub-1", ParentID: "lead", Status: model.Active, StatusAt: wfAt, Seen: wfAt, Workflow: "wf_orphan", Phase: "Verify"},
			},
			Workflows: []model.Workflow{
				{ID: "wf_orphan", Name: "deploy", Status: model.WorkflowRunning, Started: wfAt, Updated: wfAt},
			},
		}
		sess := providers.ManualSession{Engine: "claude", Started: launched, ProcessStatus: "idle", ProcessStatusAt: now.Add(-11 * time.Minute)}
		settled := settleStaleManualWorkflows(snap, sess, manualWorkflowCheck{ScreenChecked: true}, now)
		if settled.Workflows[0].Status != model.WorkflowStopped || settled.Agents[1].Status != model.Stopped {
			t.Fatalf("settled workflow/member = %+v / %+v", settled.Workflows[0], settled.Agents[1])
		}
		got, _ := manualTerminalState(settled, sess, ptyd.Info{}, termSignals{}, terminalState{}, now)
		if got.State != state.Done {
			t.Fatalf("orphaned stale workflow must settle to done, got %+v", got)
		}
	})
	t.Run("orphaned stale workflow without ProcessStatus settles only with confirmed idle prompt", func(t *testing.T) {
		launched := now.Add(-20 * time.Minute)
		wfAt := now.Add(-12 * time.Minute)
		snap := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Done, StatusAt: now.Add(-11 * time.Minute)},
				{ID: "sub-1", ParentID: "lead", Status: model.Active, StatusAt: wfAt, Seen: wfAt, Workflow: "wf_no_ps", Phase: "Verify"},
			},
			Workflows: []model.Workflow{
				{ID: "wf_no_ps", Name: "deploy", Status: model.WorkflowRunning, Started: wfAt, Updated: wfAt},
			},
		}
		sess := providers.ManualSession{Engine: "claude", Started: launched}
		if kept := settleStaleManualWorkflows(snap, sess, manualWorkflowCheck{ScreenChecked: true, ScreenIdle: false}, now); kept.Workflows[0].Status != model.WorkflowRunning {
			t.Fatalf("no-ProcessStatus workflow without idle prompt must stay running, got %+v", kept.Workflows[0])
		}
		settled := settleStaleManualWorkflows(snap, sess, manualWorkflowCheck{ScreenChecked: true, ScreenIdle: true}, now)
		if settled.Workflows[0].Status != model.WorkflowStopped || settled.Agents[1].Status != model.Stopped {
			t.Fatalf("no-ProcessStatus workflow with idle prompt must settle, got %+v / %+v", settled.Workflows[0], settled.Agents[1])
		}
	})
	t.Run("12-minute quiet workflow with screen banner, live child, unread screen, or busy ProcessStatus stays Working", func(t *testing.T) {
		launched := now.Add(-20 * time.Minute)
		wfAt := now.Add(-12 * time.Minute)
		snap := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Done, StatusAt: now.Add(-11 * time.Minute)},
				{ID: "sub-1", ParentID: "lead", Status: model.Active, StatusAt: wfAt, Seen: wfAt, Workflow: "wf_long", Phase: "Build"},
			},
			Workflows: []model.Workflow{
				{ID: "wf_long", Name: "deploy", Status: model.WorkflowRunning, Started: wfAt, Updated: wfAt},
			},
		}
		for _, tc := range []struct {
			name   string
			status string
			check  manualWorkflowCheck
		}{
			{"screen banner active", "idle", manualWorkflowCheck{ScreenChecked: true, ScreenBanner: true}},
			{"live child running", "idle", manualWorkflowCheck{ScreenChecked: true, HasLiveChild: true}},
			{"screen unavailable", "idle", manualWorkflowCheck{ScreenChecked: false}},
			{"busy ProcessStatus", "busy", manualWorkflowCheck{ScreenChecked: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sess := providers.ManualSession{Engine: "claude", Started: launched, ProcessStatus: tc.status}
				settled := settleStaleManualWorkflows(snap, sess, tc.check, now)
				if settled.Workflows[0].Status != model.WorkflowRunning || settled.Agents[1].Status != model.Active {
					t.Fatalf("%s must keep workflow running, got %+v / %+v", tc.name, settled.Workflows[0], settled.Agents[1])
				}
				got, _ := manualTerminalState(settled, sess, ptyd.Info{}, termSignals{}, terminalState{}, now)
				if got.State != state.Working {
					t.Fatalf("%s must stay working, got %+v", tc.name, got)
				}
			})
		}
	})
}

func TestSettleManualWorkflowsScreenEvidence(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	launched := now.Add(-20 * time.Minute)
	wfAt := now.Add(-12 * time.Minute)
	snap := model.Snapshot{
		Agents: []model.Agent{
			{ID: "lead", Status: model.Done, StatusAt: now.Add(-11 * time.Minute)},
			{ID: "sub-1", ParentID: "lead", Status: model.Active, StatusAt: wfAt, Seen: wfAt, Workflow: "wf_1", Phase: "Build"},
		},
		Workflows: []model.Workflow{
			{ID: "wf_1", Name: "deploy", Status: model.WorkflowRunning, Started: wfAt, Updated: wfAt},
		},
	}
	sess := providers.ManualSession{Engine: "claude", Started: launched, ProcessStatus: "idle"}
	info := ptyd.Info{ID: "t1", OutputAt: now.Add(-11 * time.Minute)}

	bannerScreen := ptyd.Screen{
		Lines: []string{
			"────────────────────",
			"❯ ",
			"────────────────────",
			"○ deploy 1/3 · 12m05s",
		},
		CursorX: 2,
		CursorY: 1,
	}
	idleScreen := ptyd.Screen{
		Lines: []string{
			"All done.",
			"────────────────────",
			"❯ ",
			"────────────────────",
		},
		CursorX: 2,
		CursorY: 2,
	}

	prev := resumeScreen
	defer func() { resumeScreen = prev }()

	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return bannerScreen, nil }
	kept := new(Server).settleManualWorkflows(context.Background(), snap, sess, info, termSignals{}, now)
	if kept.Workflows[0].Status != model.WorkflowRunning || kept.Agents[1].Status != model.Active {
		t.Fatalf("workflow with visible footer banner must stay running, got %+v / %+v", kept.Workflows[0], kept.Agents[1])
	}

	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return idleScreen, nil }
	settled := new(Server).settleManualWorkflows(context.Background(), snap, sess, info, termSignals{}, now)
	if settled.Workflows[0].Status != model.WorkflowStopped || settled.Agents[1].Status != model.Stopped {
		t.Fatalf("orphaned workflow with idle prompt and no banner must settle, got %+v / %+v", settled.Workflows[0], settled.Agents[1])
	}
}

func TestManualInputStateDoneScreenOverrides(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	old := now.Add(-time.Minute)
	done := terminalState{State: state.Done, StateText: "已完成", StateAt: now}
	interruptScreen := ptyd.Screen{Lines: []string{"✻ Thinking… (esc to interrupt)", "❯ "}, CursorX: 2, CursorY: 1}
	wfFooterScreen := ptyd.Screen{
		Lines: []string{
			"────────────────────",
			"❯ ",
			"────────────────────",
			"○ my-workflow 1/3 · 17m17s",
		},
		CursorX: 2,
		CursorY: 1,
	}
	bgBannerScreen := ptyd.Screen{
		Lines: []string{
			"Waiting for 2 background tasks to finish",
			"────────────────────",
			"❯ ",
			"────────────────────",
		},
		CursorX: 2,
		CursorY: 2,
	}
	draftTextScreen := ptyd.Screen{
		Lines: []string{
			"────────────────────",
			"❯ please check waiting for tasks to finish",
			"  running in the background",
			"────────────────────",
		},
		CursorX: 4,
		CursorY: 2,
	}
	assistantProseScreen := ptyd.Screen{
		Lines: []string{
			"● The server is now running in the background on port 8080.",
			"  I also documented the dynamic workflow and waiting for the build to finish.",
			"────────────────────",
			"❯ ",
			"────────────────────",
		},
		CursorX: 2,
		CursorY: 3,
	}
	assistantProseFarAboveScreen := ptyd.Screen{
		Lines: []string{
			"Waiting for 2 background tasks to finish",
			"Here is the summary of what happened:",
			"1. All tests passed.",
			"2. No remaining jobs.",
			"────────────────────",
			"❯ ",
			"────────────────────",
		},
		CursorX: 2,
		CursorY: 5,
	}

	for _, tc := range []struct {
		name     string
		outputAt time.Time
		screen   ptyd.Screen
		want     state.State
	}{
		{"fresh Done ignores lingering esc to interrupt when OutputAt == StateAt", now, interruptScreen, state.Done},
		{"post-Done output with esc to interrupt overrides to Working", now.Add(time.Second), interruptScreen, state.Working},
		{"explicit workflow footer overrides Done even when OutputAt == StateAt", now, wfFooterScreen, state.Working},
		{"explicit background banner overrides Done even when OutputAt == StateAt", now, bgBannerScreen, state.Working},
		{"background text inside draft box never overrides Done", now, draftTextScreen, state.Done},
		{"assistant prose mentioning dynamic workflow or background never overrides Done", now, assistantProseScreen, state.Done},
		{"assistant prose mentioning dynamic workflow or background never overrides Done even after OutputAt", now.Add(time.Second), assistantProseScreen, state.Done},
		{"earlier response lines above status band never override Done", now, assistantProseFarAboveScreen, state.Done},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := resumeScreen
			defer func() { resumeScreen = prev }()
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { return tc.screen, nil }
			got, _ := new(Server).manualInputState(context.Background(), "claude", ptyd.Info{ID: "t1", InputAt: old, OutputAt: tc.outputAt}, done, nil, true)
			if got.State != tc.want {
				t.Fatalf("got %+v, want %s", got, tc.want)
			}
			if tc.want == state.Working && !got.StateAt.Equal(tc.outputAt) {
				t.Fatalf("StateAt = %v, want %v", got.StateAt, tc.outputAt)
			}
		})
	}
}

func TestUnmanagedMembersBoundedAndMemberSummaryFields(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	snap := model.Snapshot{
		Agents: []model.Agent{
			{ID: "lead", Status: model.Done, StatusAt: now, Background: map[string]model.BackgroundTask{"bg-1": {Started: now}}},
			{ID: "active-1", ParentID: "lead", Name: "researcher", Status: model.Active, Started: now.Add(-time.Minute), Activity: "读 internal/server/terminals.go", Workflow: "wf_1", Phase: "Explore", Usage: model.Usage{Model: "claude-sonnet"}},
			{ID: "waiting-1", ParentID: "lead", Name: "reviewer", Status: model.Waiting, Started: now.Add(-30 * time.Second), Ask: &model.Ask{Kind: "question", Text: "Approve patch?", At: now}, Workflow: "wf_1", Phase: "Review"},
		},
	}
	for i := 0; i < 25; i++ {
		at := now.Add(-time.Duration(25-i) * time.Minute)
		snap.Agents = append(snap.Agents, model.Agent{
			ID: fmt.Sprintf("done-%02d", i), ParentID: "lead", Name: fmt.Sprintf("worker-%02d", i),
			Status: model.Complete, Started: at.Add(-time.Minute), StatusAt: at, Activity: "stale activity",
			Workflow: "wf_1", Phase: "Build",
		})
	}
	members := unmanagedMembers(snap)
	if len(members) != 2+maxUnmanagedCompleted {
		t.Fatalf("len(members) = %d, want %d", len(members), 2+maxUnmanagedCompleted)
	}
	if members[0].ID != "active-1" || members[0].Workflow != "wf_1" || members[0].Phase != "Explore" || members[0].Activity != "读 internal/server/terminals.go" || members[0].Model != "claude-sonnet" {
		t.Fatalf("active member summary = %+v", members[0])
	}
	if members[1].ID != "waiting-1" || !members[1].Ask || members[1].Activity != "Approve patch?" {
		t.Fatalf("waiting member summary = %+v", members[1])
	}
	// Completed members are bounded to the 20 most recent (done-05..done-24) and omit Activity.
	for _, m := range members[2:] {
		if m.ID < "done-05" {
			t.Fatalf("older completed member %s should have been dropped", m.ID)
		}
		if m.Activity != "" {
			t.Fatalf("ended member %s should not carry activity %q", m.ID, m.Activity)
		}
	}
	if bg := countBackgroundCommands(snap); bg != 1 {
		t.Fatalf("background commands = %d, want 1", bg)
	}
}

func TestUnmanagedFingerprintAndThrottle(t *testing.T) {
	t.Parallel()
	u1 := &terminalUnmanaged{
		Engine:             "claude",
		State:              "working",
		BackgroundCommands: 1,
		Workflows:          []workflowView{{ID: "wf_1", Status: "running", Phase: 1, Agents: 2, Done: 1}},
		Members:            []memberSummary{{ID: "m1", Status: model.Active, Workflow: "wf_1", Phase: "Explore", Activity: "reading a.go"}},
	}
	u2 := &terminalUnmanaged{
		Engine:             "claude",
		State:              "working",
		BackgroundCommands: 1,
		Workflows:          []workflowView{{ID: "wf_1", Status: "running", Phase: 1, Agents: 2, Done: 1}},
		Members:            []memberSummary{{ID: "m1", Status: model.Active, Workflow: "wf_1", Phase: "Explore", Activity: "reading b.go"}},
	}
	if fingerprintUnmanaged("ws1", u1) != fingerprintUnmanaged("ws1", u2) {
		t.Fatal("activity-only text change on active member should not churn unmanaged fingerprint")
	}
	u3 := *u1
	u3.Workflows = []workflowView{{ID: "wf_1", Status: "running", Phase: 2, Agents: 2, Done: 1}}
	if fingerprintUnmanaged("ws1", u1) == fingerprintUnmanaged("ws1", &u3) {
		t.Fatal("workflow phase change must alter unmanaged fingerprint")
	}
	u4 := *u1
	u4.BackgroundCommands = 2
	if fingerprintUnmanaged("ws1", u1) == fingerprintUnmanaged("ws1", &u4) {
		t.Fatal("backgroundCommands change must alter unmanaged fingerprint")
	}

	// Verify flushPending throttles per workspace and publishes TerminalState / External.
	h := &agentHub{subs: map[*agentSub]struct{}{}}
	sub := &agentSub{C: make(chan agentEvent, 8), Resync: make(chan struct{}, 1)}
	h.subs[sub] = struct{}{}
	tr := unmanagedTracker{
		lastEmit: map[string]time.Time{},
		pending:  map[string]string{"ws1": "t1", "": "t2"},
	}
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tr.flushPending(h, t0, time.Second)
	var gotWS, gotExt bool
	for i := 0; i < 2; i++ {
		select {
		case ev := <-sub.C:
			if ev.WS == "ws1" && ev.Terminal == "t1" && ev.TerminalState {
				gotWS = true
			}
			if ev.External {
				gotExt = true
			}
		default:
			t.Fatal("expected two published events")
		}
	}
	if !gotWS || !gotExt {
		t.Fatalf("missing expected events: gotWS=%v gotExt=%v", gotWS, gotExt)
	}
	// Another change inside the throttle window stays pending until the window elapses.
	tr.pending["ws1"] = "t1"
	tr.flushPending(h, t0.Add(500*time.Millisecond), time.Second)
	select {
	case ev := <-sub.C:
		t.Fatalf("unexpected event inside throttle window: %+v", ev)
	default:
	}
	tr.flushPending(h, t0.Add(time.Second), time.Second)
	select {
	case ev := <-sub.C:
		if ev.WS != "ws1" || !ev.TerminalState {
			t.Fatalf("unexpected trailing event: %+v", ev)
		}
	default:
		t.Fatal("expected trailing event once throttle window elapsed")
	}
}

func TestSummarizeMembersWorkflowPhaseActivity(t *testing.T) {
	t.Parallel()
	card := agentCard{
		Members: []memberView{
			{ID: "m1", Name: "researcher", Status: model.Active, Workflow: "wf_1", Phase: "Explore", Now: "读 generic_state.go", Busy: &busyView{Activity: "读 generic_state.go"}},
			{ID: "m2", Name: "builder", Status: model.Complete, Workflow: "wf_1", Phase: "Build", Now: "completed long summary"},
		},
	}
	got := summarizeMembers(card)
	if len(got.Members) != 2 {
		t.Fatalf("members = %d, want 2", len(got.Members))
	}
	if got.Members[0].Workflow != "wf_1" || got.Members[0].Phase != "Explore" || got.Members[0].Activity != "读 generic_state.go" {
		t.Fatalf("active summary member = %+v", got.Members[0])
	}
	if got.Members[1].Workflow != "wf_1" || got.Members[1].Phase != "Build" || got.Members[1].Activity != "" {
		t.Fatalf("completed summary member = %+v", got.Members[1])
	}
}

func TestGenericStateSecondaryBlockedAndStaleness(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Minute)
	freshBlkAt := now.Add(-2 * time.Minute)
	staleAt := now.Add(-genericSignalFor - time.Minute)

	// Fresh secondaryBlocked surfaces as Waiting (rank 5) over primary Done, Working, or unset.
	for _, tc := range []struct {
		name    string
		primary string
	}{
		{"over primary done", "done"},
		{"over primary idle", "idle"},
		{"over primary working", "working"},
		{"over unset primary", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sig := termSignals{ok: true, status: termStatus{State: tc.primary, At: at}}
			sig.applyStatus(termStatus{ID: "job-blk", State: "blocked"}, freshBlkAt)
			got := genericTerminalState(ptyd.Info{OutputAt: at}, sig, now)
			if got.State != state.Waiting || got.Attention != 5 || got.StateText != "等你回答" || !got.StateAt.Equal(freshBlkAt) {
				t.Fatalf("%s: got %+v, want Waiting(5) at %v", tc.name, got, freshBlkAt)
			}
		})
	}

	// Primary Waiting keeps primary timestamp even when secondary is also blocked.
	sigPrimBlk := termSignals{ok: true, status: termStatus{State: "blocked", At: at}}
	sigPrimBlk.applyStatus(termStatus{ID: "job-blk", State: "blocked"}, freshBlkAt)
	if got := genericTerminalState(ptyd.Info{OutputAt: at}, sigPrimBlk, now); got.State != state.Waiting || !got.StateAt.Equal(at) {
		t.Fatalf("primary blocked should keep primary At: got %+v", got)
	}

	// Stale secondaryBlocked (>= genericSignalFor) falls back to primary or generic.
	sigStaleBlk := termSignals{ok: true, status: termStatus{State: "done", At: at}}
	sigStaleBlk.applyStatus(termStatus{ID: "job-blk", State: "blocked"}, staleAt)
	if got := genericTerminalState(ptyd.Info{OutputAt: at}, sigStaleBlk, now); got.State != state.Done {
		t.Fatalf("stale secondaryBlocked should expire to Done, got %+v", got)
	}

	// Stale secondaryWorking (>= genericSignalFor) expires over Done and unset primary.
	sigStaleWork := termSignals{ok: true, status: termStatus{State: "done", At: at}}
	sigStaleWork.applyStatus(termStatus{ID: "job-work", State: "working"}, staleAt)
	if got := genericTerminalState(ptyd.Info{OutputAt: at}, sigStaleWork, now); got.State != state.Done {
		t.Fatalf("stale secondaryWorking over Done should expire, got %+v", got)
	}
	sigStaleWorkUnset := termSignals{ok: true}
	sigStaleWorkUnset.applyStatus(termStatus{ID: "job-work", State: "working"}, staleAt)
	if got := genericTerminalState(ptyd.Info{OutputAt: at}, sigStaleWorkUnset, now); got.State != state.Done || got.StateText != "空闲" {
		t.Fatalf("stale secondaryWorking over unset primary should fall back to idle, got %+v", got)
	}

	// Zero-At secondaryWorking / secondaryBlocked is treated as non-expired.
	sigZeroWork := termSignals{ok: true, status: termStatus{State: "done", At: at}}
	sigZeroWork.applyStatus(termStatus{ID: "job-z", State: "working"}, time.Time{})
	if got := genericTerminalState(ptyd.Info{OutputAt: at}, sigZeroWork, now); got.State != state.Working || !got.StateAt.Equal(at) {
		t.Fatalf("zero-At secondaryWorking should stay Working at %v, got %+v", at, got)
	}
	sigZeroBlk := termSignals{ok: true, status: termStatus{State: "working", At: at}}
	sigZeroBlk.applyStatus(termStatus{ID: "job-zb", State: "blocked"}, time.Time{})
	if got := genericTerminalState(ptyd.Info{OutputAt: at}, sigZeroBlk, now); got.State != state.Waiting || got.Attention != 5 || !got.StateAt.Equal(at) {
		t.Fatalf("zero-At secondaryBlocked should surface as Waiting at %v, got %+v", at, got)
	}
}

func TestManualTerminalStateUX16(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	t.Run("workflow running with lead Done ignores end_turn BEL/notify", func(t *testing.T) {
		leadAt := now.Add(-30 * time.Second)
		wfAt := now.Add(-20 * time.Second)
		snap := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Done, StatusAt: leadAt, Seen: leadAt},
			},
			Workflows: []model.Workflow{
				{ID: "wf-1", Status: model.WorkflowRunning, Started: wfAt, Updated: wfAt},
			},
		}
		info := ptyd.Info{InputAt: now.Add(-time.Minute), BellAt: now.Add(-5 * time.Second), NotifyAt: now.Add(-5 * time.Second)}
		got, _ := manualTerminalState(snap, providers.ManualSession{}, info, termSignals{}, terminalState{}, now)
		if got.State != state.Working {
			t.Fatalf("running workflow with lead Done and BEL should stay Working, got %+v", got)
		}
	})

	t.Run("background subagent running with lead Done ignores end_turn BEL", func(t *testing.T) {
		leadAt := now.Add(-30 * time.Second)
		subAt := now.Add(-15 * time.Second)
		snap := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Done, StatusAt: leadAt, Seen: leadAt},
				{ID: "sub-1", ParentID: "lead", Status: model.Active, StatusAt: subAt, Seen: subAt},
			},
		}
		info := ptyd.Info{InputAt: now.Add(-time.Minute), BellAt: now.Add(-5 * time.Second)}
		got, _ := manualTerminalState(snap, providers.ManualSession{}, info, termSignals{}, terminalState{}, now)
		if got.State != state.Working {
			t.Fatalf("active subagent with lead Done and BEL should stay Working, got %+v", got)
		}
	})

	t.Run("active lead folds active non-runner subagent and running workflow into BEL cutoff", func(t *testing.T) {
		leadAt := now.Add(-30 * time.Second)
		bellAt := now.Add(-20 * time.Second)
		childAt := now.Add(-10 * time.Second)

		// Active non-runner subagent newer than BEL suppresses Waiting.
		snapSub := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Active, StatusAt: leadAt, Seen: leadAt},
				{ID: "sub-1", ParentID: "lead", Status: model.Active, StatusAt: childAt, ActivityAt: childAt},
			},
		}
		info := ptyd.Info{InputAt: now.Add(-time.Minute), BellAt: bellAt}
		if got, _ := manualTerminalState(snapSub, providers.ManualSession{}, info, termSignals{}, terminalState{}, now); got.State != state.Working {
			t.Fatalf("active subagent newer than BEL should keep Working, got %+v", got)
		}

		// Running workflow activity newer than BEL suppresses Waiting.
		snapWF := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Active, StatusAt: leadAt, Seen: leadAt},
			},
			Workflows: []model.Workflow{
				{ID: "wf-1", Status: model.WorkflowRunning, Started: leadAt, Updated: childAt},
			},
		}
		if got, _ := manualTerminalState(snapWF, providers.ManualSession{}, info, termSignals{}, terminalState{}, now); got.State != state.Working {
			t.Fatalf("running workflow newer than BEL should keep Working, got %+v", got)
		}

		// Detached runner subagent (OwnsRunner) does NOT suppress lead's BEL.
		snapRunner := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Active, StatusAt: leadAt, Seen: leadAt},
				{ID: "runner-1", ParentID: "lead", Kind: model.ExternalKind + "codex", Status: model.Active, StatusAt: childAt, ActivityAt: childAt},
			},
		}
		if got, _ := manualTerminalState(snapRunner, providers.ManualSession{}, info, termSignals{}, terminalState{}, now); got.State != state.Waiting {
			t.Fatalf("detached runner must not suppress lead BEL Waiting, got %+v", got)
		}
	})

	t.Run("explicit OSC 7501 working/done/idle suppresses BEL/notify while non-OSC-7501 keeps heuristic", func(t *testing.T) {
		leadAt := now.Add(-30 * time.Second)
		snap := model.Snapshot{
			Agents: []model.Agent{{ID: "lead", Status: model.Active, StatusAt: leadAt, Seen: leadAt}},
		}
		info := ptyd.Info{InputAt: now.Add(-time.Minute), BellAt: now.Add(-5 * time.Second)}

		// Non-OSC-7501 CLI (seen.ok && State == "") still triggers Waiting on BEL.
		seenNoOSC := termSignals{ok: true}
		if got, _ := manualTerminalState(snap, providers.ManualSession{}, info, seenNoOSC, terminalState{}, now); got.State != state.Waiting {
			t.Fatalf("non-OSC-7501 CLI with active lead and BEL should report Waiting, got %+v", got)
		}

		// Explicit OSC 7501 working / done / idle returns Working without falling through to BEL.
		for _, stName := range []string{"working", "done", "idle"} {
			seen := termSignals{ok: true, status: termStatus{State: stName, At: now.Add(-10 * time.Second)}}
			if got, _ := manualTerminalState(snap, providers.ManualSession{}, info, seen, terminalState{}, now); got.State != state.Working {
				t.Fatalf("explicit OSC 7501 %q should suppress BEL and stay Working, got %+v", stName, got)
			}
		}

		// Explicit OSC 7501 working + fresh secondaryBlocked surfaces Waiting (rank 5).
		seenSecBlk := termSignals{ok: true, status: termStatus{State: "working", At: now.Add(-10 * time.Second)}}
		seenSecBlk.applyStatus(termStatus{ID: "sub-job", State: "blocked"}, now.Add(-3*time.Second))
		if got, _ := manualTerminalState(snap, providers.ManualSession{}, info, seenSecBlk, terminalState{}, now); got.State != state.Waiting || got.Attention != 5 {
			t.Fatalf("fresh secondaryBlocked over explicit OSC working should return Waiting(5), got %+v", got)
		}
	})

	t.Run("OSC 7501 primary blocked compares against leadLast not workflow/InputAt", func(t *testing.T) {
		leadAt := now.Add(-30 * time.Second)
		wfAt := now.Add(-5 * time.Second)
		snap := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Active, StatusAt: leadAt, Seen: leadAt},
			},
			Workflows: []model.Workflow{
				{ID: "wf-1", Status: model.WorkflowRunning, Started: now.Add(-time.Minute), Updated: wfAt},
			},
		}

		// Stale OSC blocked (<= leadLast) must NOT flip to Waiting.
		staleBlocked := termSignals{ok: true, status: termStatus{State: "blocked", At: leadAt}}
		if got, _ := manualTerminalState(snap, providers.ManualSession{}, ptyd.Info{}, staleBlocked, terminalState{}, now); got.State != state.Working {
			t.Fatalf("stale OSC blocked (<= leadLast) should stay Working, got %+v", got)
		}

		// Live OSC blocked (> leadLast) stays Waiting even if InputAt (arrow key) and workflow heartbeat are newer.
		liveBlocked := termSignals{ok: true, status: termStatus{State: "blocked", At: now.Add(-15 * time.Second)}}
		info := ptyd.Info{InputAt: now.Add(-2 * time.Second)}
		if got, _ := manualTerminalState(snap, providers.ManualSession{}, info, liveBlocked, terminalState{}, now); got.State != state.Waiting || got.Attention != 5 {
			t.Fatalf("live OSC blocked (> leadLast) must remain Waiting despite InputAt and workflow heartbeat, got %+v", got)
		}
	})

	t.Run("Done branch secondaryBlocked and ProcessStatus-dependent staleness bounds", func(t *testing.T) {
		doneAt := now.Add(-20 * time.Minute)
		doneSnap := model.Snapshot{Agents: []model.Agent{{ID: "lead", Status: model.Done, StatusAt: doneAt}}}

		// Fresh secondaryBlocked overrides primary OSC Working in Done branch.
		seenBlkOverWork := termSignals{ok: true, status: termStatus{State: "working", At: now.Add(-2 * time.Minute)}}
		seenBlkOverWork.applyStatus(termStatus{ID: "wf-blk", State: "blocked"}, now.Add(-3*time.Minute))
		if got, _ := manualTerminalState(doneSnap, providers.ManualSession{}, ptyd.Info{}, seenBlkOverWork, terminalState{}, now); got.State != state.Waiting || got.Attention != 5 {
			t.Fatalf("fresh secondaryBlocked must override primary OSC Working in Done branch, got %+v", got)
		}

		// 15-minute-old secondaryWorking: stays Working when ProcessStatus != "idle" (< 30m), expires when ProcessStatus == "idle" (>= 10m).
		seen15m := termSignals{ok: true, status: termStatus{State: "done", At: doneAt}}
		seen15m.applyStatus(termStatus{ID: "wf-15m", State: "working"}, now.Add(-15*time.Minute))
		if got, _ := manualTerminalState(doneSnap, providers.ManualSession{ProcessStatus: "busy"}, ptyd.Info{}, seen15m, terminalState{}, now); got.State != state.Working {
			t.Fatalf("15m secondaryWorking with busy process should stay Working, got %+v", got)
		}
		if got, _ := manualTerminalState(doneSnap, providers.ManualSession{ProcessStatus: "idle"}, ptyd.Info{}, seen15m, terminalState{}, now); got.State != state.Done {
			t.Fatalf("15m secondaryWorking with idle process should expire to Done, got %+v", got)
		}

		// 35-minute-old secondaryWorking expires even when ProcessStatus is empty/busy.
		seen35m := termSignals{ok: true, status: termStatus{State: "done", At: doneAt}}
		seen35m.applyStatus(termStatus{ID: "wf-35m", State: "working"}, now.Add(-35*time.Minute))
		if got, _ := manualTerminalState(doneSnap, providers.ManualSession{}, ptyd.Info{}, seen35m, terminalState{}, now); got.State != state.Done {
			t.Fatalf("35m secondaryWorking should expire to Done, got %+v", got)
		}

		// 15-minute-old secondaryBlocked expires when ProcessStatus == "idle" (>= 10m).
		seenBlk15m := termSignals{ok: true, status: termStatus{State: "done", At: doneAt}}
		seenBlk15m.applyStatus(termStatus{ID: "wf-blk-15m", State: "blocked"}, now.Add(-15*time.Minute))
		if got, _ := manualTerminalState(doneSnap, providers.ManualSession{ProcessStatus: "idle"}, ptyd.Info{}, seenBlk15m, terminalState{}, now); got.State != state.Done {
			t.Fatalf("15m secondaryBlocked with idle process should expire to Done, got %+v", got)
		}
		if got, _ := manualTerminalState(doneSnap, providers.ManualSession{}, ptyd.Info{}, seenBlk15m, terminalState{}, now); got.State != state.Waiting {
			t.Fatalf("15m secondaryBlocked with non-idle process should stay Waiting, got %+v", got)
		}

		// Zero-At secondaryWorking stays Working even when ProcessStatus == "idle".
		seenZero := termSignals{ok: true, status: termStatus{State: "done", At: doneAt}}
		seenZero.applyStatus(termStatus{ID: "wf-zero", State: "working"}, time.Time{})
		if got, _ := manualTerminalState(doneSnap, providers.ManualSession{ProcessStatus: "idle"}, ptyd.Info{}, seenZero, terminalState{}, now); got.State != state.Working {
			t.Fatalf("zero-At secondaryWorking should stay Working, got %+v", got)
		}
	})

	t.Run("settleManualWorkflows bounds secondaryWorking and secondaryBlocked by manualWorkflowStale", func(t *testing.T) {
		launched := now.Add(-20 * time.Minute)
		wfAt := now.Add(-12 * time.Minute)
		snap := model.Snapshot{
			Agents: []model.Agent{
				{ID: "lead", Status: model.Done, StatusAt: now.Add(-11 * time.Minute)},
				{ID: "sub-1", ParentID: "lead", Status: model.Active, StatusAt: wfAt, Seen: wfAt, Workflow: "wf_sec", Phase: "Build"},
			},
			Workflows: []model.Workflow{
				{ID: "wf_sec", Name: "deploy", Status: model.WorkflowRunning, Started: wfAt, Updated: wfAt},
			},
		}
		sess := providers.ManualSession{Engine: "claude", Started: launched, ProcessStatus: "idle"}
		info := ptyd.Info{ID: "t1", OutputAt: now.Add(-11 * time.Minute)}
		idleScreen := ptyd.Screen{
			Lines:   []string{"All done.", "────────────────────", "❯ ", "────────────────────"},
			CursorX: 2,
			CursorY: 2,
		}
		prev := resumeScreen
		defer func() { resumeScreen = prev }()
		resumeScreen = func(*Server, string) (ptyd.Screen, error) { return idleScreen, nil }

		// Fresh secondaryWorking (< 10m) prevents settling.
		freshWork := termSignals{ok: true}
		freshWork.applyStatus(termStatus{ID: "j1", State: "working"}, now.Add(-5*time.Minute))
		if kept := new(Server).settleManualWorkflows(context.Background(), snap, sess, info, freshWork, now); kept.Workflows[0].Status != model.WorkflowRunning {
			t.Fatalf("fresh secondaryWorking must prevent settling, got %+v", kept.Workflows[0])
		}

		// Fresh secondaryBlocked (< 10m) prevents settling.
		freshBlk := termSignals{ok: true}
		freshBlk.applyStatus(termStatus{ID: "j2", State: "blocked"}, now.Add(-5*time.Minute))
		if kept := new(Server).settleManualWorkflows(context.Background(), snap, sess, info, freshBlk, now); kept.Workflows[0].Status != model.WorkflowRunning {
			t.Fatalf("fresh secondaryBlocked must prevent settling, got %+v", kept.Workflows[0])
		}

		// Stale secondaryWorking (>= 10m) allows settling.
		staleWork := termSignals{ok: true}
		staleWork.applyStatus(termStatus{ID: "j1", State: "working"}, now.Add(-11*time.Minute))
		if settled := new(Server).settleManualWorkflows(context.Background(), snap, sess, info, staleWork, now); settled.Workflows[0].Status != model.WorkflowStopped {
			t.Fatalf("stale secondaryWorking must not block settling, got %+v", settled.Workflows[0])
		}

		// Stale secondaryBlocked (>= 10m) allows settling.
		staleBlk := termSignals{ok: true}
		staleBlk.applyStatus(termStatus{ID: "j2", State: "blocked"}, now.Add(-11*time.Minute))
		if settled := new(Server).settleManualWorkflows(context.Background(), snap, sess, info, staleBlk, now); settled.Workflows[0].Status != model.WorkflowStopped {
			t.Fatalf("stale secondaryBlocked must not block settling, got %+v", settled.Workflows[0])
		}
	})
}

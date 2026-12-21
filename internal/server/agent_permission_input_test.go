package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestPermissionInputClearsOnlyPermission(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, kind string
		input      time.Time
		open       bool // the dialog is still on screen
		want       state.State
	}{
		{"answered", "permission", now.Add(time.Second), false, state.Working},
		{"keys while the dialog stays", "permission", now.Add(time.Second), true, state.Waiting},
		{"no input", "permission", now, false, state.Waiting},
		{"question", "question", now.Add(time.Second), false, state.Waiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := model.Snapshot{Agents: []model.Agent{{Status: model.Active, StatusAt: now, Ask: &model.Ask{Kind: tc.kind, At: now}}}}
			got := answeredPermissions(original, tc.input, tc.open)
			if r := state.Of(got, time.Time{}, now.Add(2*time.Second)); r.State != tc.want {
				t.Fatalf("got %+v, want %s", r, tc.want)
			}
			if original.Agents[0].Ask == nil {
				t.Fatal("changed the cached snapshot")
			}
		})
	}
}

func TestPermissionAnsweredAtNoWaitDoesNotBlockOnUnreadySignals(t *testing.T) {
	t.Parallel()
	now := time.Now()
	workingAt := now.Add(2 * time.Second)
	s := &Server{
		PTY: &ptyd.Client{},
		signalWatch: map[string]*signalWatch{
			"t-unready": {ready: make(chan struct{})},
			"t-ready": {
				ready: func() chan struct{} { ch := make(chan struct{}); close(ch); return ch }(),
				signals: termSignals{
					ok:     true,
					status: termStatus{State: "working", At: workingAt},
				},
			},
		},
	}
	h := &agentHub{s: s}

	start := time.Now()
	if got := h.permissionAnsweredAt("t-unready", now, false); !got.Equal(now) {
		t.Fatalf("unready wait=false returned %v, want %v", got, now)
	}
	if elapsed := time.Since(start); elapsed >= signalReplayWait/2 {
		t.Fatalf("permissionAnsweredAt(..., false) blocked for %v (signalReplayWait=%v)", elapsed, signalReplayWait)
	}
	if got := h.permissionAnsweredAt("t-ready", now, false); !got.Equal(workingAt) {
		t.Fatalf("ready wait=false returned %v, want %v", got, workingAt)
	}
}

func TestPermissionWorkingReplayAndLive(t *testing.T) {
	askAt := time.Now().Add(-time.Minute)
	info := ptyd.Info{ID: "term", Alive: true, InputAt: askAt.Add(-time.Second), OutputAt: askAt.Add(time.Second)}
	snap := model.Snapshot{Agents: []model.Agent{{
		Status: model.Active, StatusAt: askAt, Ask: &model.Ask{Kind: "permission", At: askAt},
	}}}
	const job = "\x1b]7501;state=working:id=job\x07"
	for _, tc := range []struct {
		name          string
		history, live string
		wantLive      bool
	}{
		{"redraw after ask", capWorking + "redraw", "", false},
		{"ends at boundary", capWorking, "redraw", false},
		{"only terminator live", capWorking[:len(capWorking)-1], "\x07", false},
		{"split ST", "\x1b]7501;{\"state\":\"working\"}\x1b", "\\", false},
		{"only ESC replayed", "\x1b", capWorking[1:], false},
		{"secondary working", capWorking, job, false},
		{"starts at boundary", "history", capWorking, true},
		{"new primary after split one", capWorking[:4], capWorking[4:] + capWorking, true},
		{"cancelled sequence before live report", capWorking[:4], "\x18" + capWorking, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end := int64(100 + len(tc.history))
			snapshot := fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", Offset: 100, End: &end, Prefix: 3}}
			for _, frames := range [][]fakeStreamFrame{
				{snapshot, {data: []byte("pre" + tc.history + tc.live)}},
				{snapshot, {data: []byte("p")}, {data: []byte("re" + tc.history)}, {data: []byte(tc.live)}},
			} {
				s := readSignalFrames(info, frames...)
				seen := s.terminalSignals(info.ID, "", false)
				if !seen.ok || seen.status.State != "working" {
					t.Fatalf("missing working status: %+v", seen)
				}
				h := s.agents
				at := h.permissionAnsweredAt(info.ID, info.InputAt, false)
				if tc.wantLive {
					if !at.After(info.OutputAt) || !at.Equal(seen.status.At) {
						t.Fatalf("live report: answer=%v status=%+v", at, seen.status)
					}
				} else if !at.Equal(info.InputAt) || !seen.status.At.Equal(info.OutputAt) {
					t.Fatalf("replayed working: answer=%v want input=%v, status=%+v want output=%v", at, info.InputAt, seen.status, info.OutputAt)
				}
				if got := answeredPermissions(snap, at, false); (got.Agents[0].Ask == nil) != tc.wantLive {
					t.Fatalf("ask after working = %+v, live=%v", got.Agents[0].Ask, tc.wantLive)
				}
				input := askAt.Add(time.Millisecond)
				if tc.wantLive {
					input = seen.status.At.Add(time.Second)
				}
				at = h.permissionAnsweredAt(info.ID, input, false)
				if got := answeredPermissions(snap, at, false); !at.Equal(input) || got.Agents[0].Ask != nil {
					t.Fatalf("new input %v did not answer permission: at=%v", input, at)
				}
			}
		})
	}
}

// A redraw after PermissionRequest dates the replayed working after the
// question. Even a clean screen must not make that redraw an answer.
func TestPermissionWorkingReplayKeepsNotificationAndBlocksWrite(t *testing.T) {
	if isolate(t) {
		return
	}
	m := model.Manifest{ID: store.NewID(), LaunchID: "launch", RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	input := time.Now().Add(-time.Minute)
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Read", "tool_input": map[string]any{"file_path": "README.md"}})
	info := ptyd.Info{ID: "term", Alive: true, InputAt: input, OutputAt: time.Now()}
	history := []byte(capWorking + "redraw")
	end := int64(len(history))
	s := readSignalFrames(info, fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", End: &end}}, fakeStreamFrame{data: history})
	s.continues, s.trust = newContinueEngine(s), newTrustNotices()
	showScreen(t, promptScreen)
	view, _, err := s.agents.teamWithInfo(m.ID, info.ID, &info, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	ev := newAgentEvent(m.ID, "ws", view)
	if len(view.Asks) != 1 || view.Asks[0].Kind != "permission" || ev.State != "waiting" || !ev.at.Equal(view.Asks[0].At) {
		t.Fatalf("lost permission notification: asks=%+v event=%+v", view.Asks, ev)
	}
	writes := 0
	write := func() error { writes++; return nil }
	if err := s.writeUnlessWaiting(t.Context(), m.ID, info.ID, input, errAgentWaiting, write); !errors.Is(err, errAgentWaiting) || writes != 0 {
		t.Fatalf("replay allowed a write: err=%v writes=%d", err, writes)
	}
	showScreen(t, permissionScreen)
	if err := s.writeUnlessWaiting(t.Context(), m.ID, info.ID, time.Now(), errAgentWaiting, write); !errors.Is(err, errAgentWaiting) || writes != 0 {
		t.Fatalf("key on an open dialog allowed a write: err=%v writes=%d", err, writes)
	}
	stubScreen(t, ptyd.Screen{}, ptyd.ErrNoAnswer)
	if err := s.writeUnlessWaiting(t.Context(), m.ID, info.ID, time.Now(), errAgentWaiting, write); !errors.Is(err, errAgentWaiting) || writes != 0 {
		t.Fatalf("unreadable dialog allowed a write: err=%v writes=%d", err, writes)
	}
	showScreen(t, promptScreen)
	if err := s.writeUnlessWaiting(t.Context(), m.ID, info.ID, time.Now(), errAgentWaiting, write); err != nil || writes != 1 {
		t.Fatalf("fresh input did not release the write: err=%v writes=%d", err, writes)
	}
}

func TestStalePermissionAskClearedByClaudeIdleComposer(t *testing.T) {
	if isolate(t) {
		return
	}
	now := time.Now().UTC()
	askAt := now.Add(-15 * time.Second)
	outputAfter := now.Add(-5 * time.Second)
	outputBefore := askAt.Add(-time.Second)
	inputBefore := now.Add(-time.Minute)

	idleClaudeScreen := ptyd.Screen{
		Lines: []string{
			"────────────────────────────────────────",
			"❯ ",
			"────────────────────────────────────────",
			"  ⏸ manual mode on · ? for shortcuts",
		},
		CursorX: 2,
		CursorY: 1,
	}
	if !providers.ComposerIdle("claude", idleClaudeScreen.Lines, idleClaudeScreen.CursorX, idleClaudeScreen.CursorY) {
		t.Fatal("fixture idleClaudeScreen must satisfy providers.ComposerIdle")
	}
	hiddenCursorPrompt := ptyd.Screen{
		Lines: []string{
			"────────────────────────────────────────",
			"❯ Try \"fix typecheck errors\"",
			"────────────────────────────────────────",
			"  ? for shortcuts",
		},
		CursorX:      0,
		CursorY:      3,
		CursorHidden: true,
		DimRows:      []int{1},
	}
	busyPrompt := ptyd.Screen{
		Lines:   []string{"✽ Working… (esc to interrupt)", "────────────────────────────────────────", "❯ ", "────────────────────────────────────────"},
		CursorX: 2,
		CursorY: 2,
	}
	fakeCLIScreen := ptyd.Screen{Lines: []string{"notify-ready"}, CursorX: 12, CursorY: 0}

	cases := []struct {
		name      string
		screen    ptyd.Screen
		askAt     time.Time
		outputAt  time.Time
		wantClear bool
	}{
		{"idle composer clears replayed stale permission", idleClaudeScreen, askAt, outputAfter, true},
		{"hidden-cursor empty bordered box clears stale permission", hiddenCursorPrompt, askAt, outputAfter, true},
		{"brand-new permission within render grace keeps waiting", idleClaudeScreen, now.Add(-500 * time.Millisecond), now, false},
		{"active permission dialog keeps waiting", permissionScreen, askAt, outputAfter, false},
		{"non-Claude fake CLI screen keeps waiting", fakeCLIScreen, askAt, outputAfter, false},
		{"busy screen with esc to interrupt keeps waiting", busyPrompt, askAt, outputAfter, false},
		{"output before ask keeps waiting", idleClaudeScreen, askAt, outputBefore, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := model.Manifest{ID: store.NewID(), LaunchID: "launch", RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			dir, err := store.Dir(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(providers.HookEvent{
				Received:  tc.askAt,
				Event:     "PermissionRequest",
				SessionID: m.RootSessionID,
				Tool:      "Bash",
				Message:   "要执行：git status",
			})
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "events.jsonl"), string(raw)+"\n")

			info := ptyd.Info{ID: "term", Alive: true, InputAt: inputBefore, OutputAt: tc.outputAt}
			history := []byte(capWorking + "redraw")
			end := int64(len(history))
			s := readSignalFrames(info, fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", End: &end}}, fakeStreamFrame{data: history})
			s.continues, s.trust = newContinueEngine(s), newTrustNotices()
			showScreen(t, tc.screen)

			view, _, err := s.agents.teamWithInfo(m.ID, info.ID, &info, 1, false)
			if err != nil {
				t.Fatal(err)
			}
			cleared := len(view.Asks) == 0 && view.State != state.Waiting
			if cleared != tc.wantClear {
				t.Fatalf("%s: state=%s asks=%+v, wantClear=%v", tc.name, view.State, view.Asks, tc.wantClear)
			}
			if tc.wantClear && view.Status != model.Done {
				t.Fatalf("%s: reconciled v.Status = %q, want %q", tc.name, view.Status, model.Done)
			}
		})
	}
}

// Regression for R37 #7 & #8: when an abandoned Claude PermissionRequest hook
// is cleared by the live idle composer screen, teamWithEvent reconciles v.Status
// and v.State to Done, GET /api/terminals/{id}/suggestion uses reconciled v.State,
// and writeUnlessWaiting applies clearStaleIdlePermissionAsks via a fresh live
// PTY.GetContext + screenContext read so writes never deadlock.
func TestAbandonedPermissionWriteUnlessWaitingAndSuggestionV147(t *testing.T) {
	if isolate(t) {
		return
	}
	s, m, term := managedInputFixture(t)
	s.loadEvery.Store(int64(time.Nanosecond))

	now := time.Now().UTC()
	askAt := now.Add(-15 * time.Second)
	outputAfter := now.Add(-5 * time.Second)
	inputBefore := now.Add(-time.Minute)

	transcript := filepath.Join(m.NativeHome, "projects", providers.ClaudeProjectPath(m.CWD), m.RootSessionID+".jsonl")
	write(t, transcript,
		`{"type":"user","timestamp":"`+now.Add(-30*time.Second).Format(time.RFC3339)+`","uuid":"u1","message":{"role":"user","content":"check status"}}`+"\n"+
			`{"type":"assistant","timestamp":"`+now.Add(-20*time.Second).Format(time.RFC3339)+`","uuid":"a1","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Done."}]}}`+"\n",
	)
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	startRaw, err := json.Marshal(providers.HookEvent{
		Received:   now.Add(-40 * time.Second),
		Event:      "SessionStart",
		SessionID:  m.RootSessionID,
		Transcript: transcript,
	})
	if err != nil {
		t.Fatal(err)
	}
	permRaw, err := json.Marshal(providers.HookEvent{
		Received:  askAt,
		Event:     "PermissionRequest",
		SessionID: m.RootSessionID,
		Tool:      "Bash",
		Message:   "要执行：git status",
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "events.jsonl"), string(startRaw)+"\n"+string(permRaw)+"\n")

	idleGhostScreen := renderClaudeSuggestionScreen(t, "❯ \x1b[7m继\x1b[27m\x1b[2m续运行测试\x1b[22m")
	idleGhostScreen.CursorX = 2
	idleGhostScreen.CursorY = 2

	var mu sync.Mutex
	curTerm := term
	curTerm.PID = 4242
	curTerm.Alive = true
	curTerm.InputAt = inputBefore
	curTerm.OutputAt = outputAfter
	curScreen := permissionScreen

	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		mu.Lock()
		info := curTerm
		sc := curScreen
		mu.Unlock()
		switch req.Op {
		case "get":
			return ptyd.Response{OK: true, Terminal: &info}
		case "screen":
			return ptyd.Response{OK: true, Screen: &sc}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})

	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)

	// 1) While permission dialog is STILL shown on screen, writeUnlessWaiting blocks
	//    and terminalSuggestion returns empty.
	writes := 0
	writeFn := func() error { writes++; return nil }
	if err := s.writeUnlessWaiting(t.Context(), m.ID, term.ID, inputBefore, errAgentWaiting, writeFn); !errors.Is(err, errAgentWaiting) || writes != 0 {
		t.Fatalf("open permission dialog allowed write: err=%v writes=%d", err, writes)
	}
	if code, got, _ := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" {
		t.Fatalf("open permission dialog returned suggestion (%d, %q), want empty", code, got)
	}

	// 2) Once Claude returns to the clean idle prompt (dialog abandoned without user input),
	//    teamWithEvent reconciles v.Status=Done and v.State=Done, terminalSuggestion
	//    returns the Tier 1 suggestion, AND writeUnlessWaiting unblocks without deadlocking.
	mu.Lock()
	curScreen = idleGhostScreen
	curTerm.OutputAt = outputAfter.Add(time.Second)
	infoCopy := curTerm
	mu.Unlock()

	view, _, err := s.agents.teamWithInfo(m.ID, term.ID, &infoCopy, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if view.State != state.Done || view.Status != model.Done || len(view.Asks) != 0 {
		t.Fatalf("reconciled view = (State=%s Status=%s Asks=%d), want (done, done, 0)", view.State, view.Status, len(view.Asks))
	}
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "继续运行测试" || eng != "claude" {
		t.Fatalf("reconciled idle suggestion = (%d, %q, %q), want (200, %q, %q)", code, got, eng, "继续运行测试", "claude")
	}
	if err := s.writeUnlessWaiting(t.Context(), m.ID, term.ID, inputBefore, errAgentWaiting, writeFn); err != nil || writes != 1 {
		t.Fatalf("writeUnlessWaiting deadlocked on abandoned permission: err=%v writes=%d", err, writes)
	}
}

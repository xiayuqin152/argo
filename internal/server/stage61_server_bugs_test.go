package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// Forking onto the same CLI keeps the explicit model the source session was
// launched with; another CLI or engine does not inherit it.
func TestStage61ForkKeepsSourceExplicitModel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecodex"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "fakecodex"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg, err := json.Marshal(map[string]any{"profiles": []map[string]any{
		{"name": "Fake CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
		{"name": "Other CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
		{"name": "Fake Codex", "engine": "codex", "command": "fakecodex"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(cfg))
	root, _ := e.repos()
	ws := e.workspace(root)
	const picked = "claude-opus-4-6"
	var src terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC", "model": picked}, &src)
	sourceRun := src.Agent.Run
	if m, err := store.Manifest(sourceRun); err != nil || providers.ProfileModel(m.Profile) != picked {
		t.Fatalf("source profile model = %q, err=%v, want %q", providers.ProfileModel(m.Profile), err, picked)
	}

	v, err := e.s.fork(sourceRun, forkRequest{CLI: "Fake CC", Mode: "handoff"})
	if err != nil {
		t.Fatalf("same-CLI fork: %v", err)
	}
	m, err := store.Manifest(v.Agent.Run)
	if err != nil || m.Profile.Engine != "claude" || m.Profile.Name != "Fake CC" || providers.ProfileModel(m.Profile) != picked {
		t.Fatalf("same-CLI fork lost source model: profile=%+v err=%v", m.Profile, err)
	}

	other, err := e.s.fork(sourceRun, forkRequest{CLI: "Other CC", Mode: "handoff"})
	if err != nil {
		t.Fatalf("other-CLI fork: %v", err)
	}
	om, err := store.Manifest(other.Agent.Run)
	if err != nil || om.Profile.Name != "Other CC" || providers.ProfileModel(om.Profile) != "" {
		t.Fatalf("another CLI inherited the source model: profile=%+v err=%v", om.Profile, err)
	}

	cross, err := e.s.fork(sourceRun, forkRequest{CLI: "Fake Codex", Mode: "handoff"})
	if err != nil {
		t.Fatalf("cross-engine fork: %v", err)
	}
	cm, err := store.Manifest(cross.Agent.Run)
	if err != nil || cm.Profile.Engine != "codex" || providers.ProfileModel(cm.Profile) != "" {
		t.Fatalf("cross-engine fork inherited the source model: profile=%+v err=%v", cm.Profile, err)
	}
}

// A forked 0-turn Codex carries its parent's context: fresh model switching
// must refuse instead of starting a blank session and dropping ForkSourceID.
func TestStage61ForkedCodexRejectsFreshModelSwitch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	run := store.NewID()
	m := model.Manifest{
		Version: 1, ID: run, Created: time.Now().UTC(), CWD: root, WorkspaceID: ws, LaunchID: store.UUID(),
		ForkSourceID: "parent-session",
		Profile:      model.Profile{Name: "Forked Codex", Engine: "codex", Command: "codex"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	e.s.AgentResumable = func(model.Manifest) bool { return false }
	e.s.ReopenAgent = func(string, string, string, string, int, int, *model.Profile) (ptyd.Info, bool, error) {
		return ptyd.Info{}, false, errors.New("unexpected reopen")
	}
	freshCalled := false
	e.s.ReopenAgentFreshModel = func(string, string, string, string, int, int, *model.Profile, model.CodexContextUpdate, ...bool) (ptyd.Info, bool, error) {
		freshCalled = true
		return ptyd.Info{}, false, errors.New("fresh must not run")
	}
	w := e.do(http.MethodPost, "/api/agents/"+run+"/restart", map[string]any{"model": "gpt-6.1-sol", "fresh": true}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "分叉") {
		t.Fatalf("fresh switch on forked Codex = %d %s, want 409 about the fork", w.Code, w.Body)
	}
	if freshCalled {
		t.Fatal("fresh model reopen was called for a forked Codex")
	}
	got, err := store.Manifest(run)
	if err != nil || got.ForkSourceID != "parent-session" || providers.ProfileModel(got.Profile) != "" {
		t.Fatalf("manifest changed after refused fresh switch: %+v err=%v", got, err)
	}
}

// Reset ignores earlier evidence: a silent-stuck notice whose evidence predates
// ResetAt is cleared, while a newer stuck notice still shows.
func TestStage61ResetClearsStaleStuckNotice(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Hour})
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	silent := func(since time.Time) {
		en, err := e.s.agents.load(run)
		if err != nil {
			t.Fatal(err)
		}
		defer en.mu.Unlock()
		en.snap = en.loader.Load(en.manifest)
		a := &en.snap.Agents[0]
		a.Open, a.Seen, a.ActivityAt, a.HookAt, a.StatusAt = nil, since, since, since, since
		en.snap.Revision += "x"
		en.loadedAt = time.Now()
	}
	silent(time.Now().Add(-20 * time.Minute))
	v, err := e.s.agents.team(run, "")
	if err != nil || v.Stuck == nil || !v.Stuck.Suspected || v.Stuck.Reason != "silent" {
		t.Fatalf("pre-reset stuck = %+v err=%v", v.Stuck, err)
	}
	var after teamView
	e.api(http.MethodPost, "/api/agents/"+run+"/reset", nil, &after)
	if after.Stuck != nil {
		t.Fatalf("reset kept stale stuck notice: %+v", after.Stuck)
	}
	if after.State != state.Done || after.Attention == state.AttentionStuck {
		t.Fatalf("reset view = %+v", after.View)
	}
	// Evidence newer than ResetAt still reports stuck.
	en, err := e.s.agents.load(run)
	if err != nil {
		t.Fatal(err)
	}
	en.track.ResetAt = time.Now().Add(-30 * time.Minute)
	en.mu.Unlock()
	silent(time.Now().Add(-20 * time.Minute))
	v, err = e.s.agents.team(run, "")
	if err != nil || v.Stuck == nil || !v.Stuck.Suspected {
		t.Fatalf("post-reset stuck evidence = %+v err=%v", v.Stuck, err)
	}
}

func TestStage61AnsweredPermissionsRespectsEndedAndSidePermission(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	input := now.Add(time.Second)
	askAt := now
	for _, tc := range []struct {
		name           string
		agent          model.Agent
		wantStatus     model.Status
		wantAsk        bool
		wantPermission bool
	}{
		{"ended permission ask cleared without revival", model.Agent{Status: model.Stopped, StatusAt: now, Ask: &model.Ask{Kind: "permission", At: askAt}}, model.Stopped, false, false},
		{"ended side permission cleared without revival", model.Agent{Status: model.Complete, StatusAt: now, Ask: &model.Ask{Kind: "question", At: askAt}, Permission: &model.Ask{Kind: "permission", At: askAt}}, model.Complete, true, false},
		{"active side permission cleared beside question", model.Agent{Status: model.Waiting, StatusAt: now, Ask: &model.Ask{Kind: "question", At: askAt}, Permission: &model.Ask{Kind: "permission", At: askAt}}, model.Waiting, true, false},
		{"active side permission only revives", model.Agent{Status: model.Waiting, StatusAt: now, Permission: &model.Ask{Kind: "permission", At: askAt}}, model.Active, false, false},
		{"ended question ask untouched", model.Agent{Status: model.Failed, StatusAt: now, Ask: &model.Ask{Kind: "question", At: askAt}}, model.Failed, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := model.Snapshot{Agents: []model.Agent{tc.agent}}
			got := answeredPermissions(snap, input, false)
			a := got.Agents[0]
			if a.Status != tc.wantStatus || (a.Ask != nil) != tc.wantAsk || (a.Permission != nil) != tc.wantPermission {
				t.Fatalf("got status=%s ask=%v permission=%v, want status=%s ask=%v permission=%v", a.Status, a.Ask != nil, a.Permission != nil, tc.wantStatus, tc.wantAsk, tc.wantPermission)
			}
			if snap.Agents[0].Ask != tc.agent.Ask || snap.Agents[0].Permission != tc.agent.Permission {
				t.Fatal("answeredPermissions mutated the cached snapshot")
			}
		})
	}
}

func TestStage61SidePermissionCoveredByPermissionHelpers(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	old := now.Add(-10 * time.Second)
	snap := model.Snapshot{Agents: []model.Agent{{
		Status: model.Waiting, StatusAt: old,
		Ask:        &model.Ask{Kind: "question", At: old},
		Permission: &model.Ask{Kind: "permission", At: old},
	}}}
	if !hasPermissionAsk(snap) {
		t.Fatal("hasPermissionAsk missed side Permission")
	}
	if !hasStaleIdlePermissionCandidate(snap, time.Time{}, now) {
		t.Fatal("hasStaleIdlePermissionCandidate missed side Permission")
	}
	info := ptyd.Info{Alive: true, OutputAt: now.Add(-time.Second)}
	if !hasStaleIdlePermissionAsk(snap, &info, time.Time{}, now) {
		t.Fatal("hasStaleIdlePermissionAsk missed side Permission")
	}
	cleared := clearStaleIdlePermissionAsks(snap, info.OutputAt, now)
	a := cleared.Agents[0]
	if a.Permission != nil || a.Ask == nil || a.Ask.Kind != "question" {
		t.Fatalf("stale side permission cleanup = ask=%v permission=%v", a.Ask != nil, a.Permission != nil)
	}
	ended := model.Snapshot{Agents: []model.Agent{{Status: model.Stopped, StatusAt: old, Permission: &model.Ask{Kind: "permission", At: old}}}}
	if hasPermissionAsk(ended) || hasStaleIdlePermissionCandidate(ended, time.Time{}, now) || hasStaleIdlePermissionAsk(ended, &info, time.Time{}, now) {
		t.Fatal("ended agent's side Permission counted as live")
	}
}

func TestStage61NonManagedApprovalOriginTransientProbeStaysAlive(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	origin := terminalAgentIdentity{Engine: "claude", PID: os.Getpid(), Start: "start", Started: time.Now().UTC(), Session: "session"}
	if !origin.Valid() {
		t.Fatal("test origin must be valid")
	}
	// Transient ptyd probe failure: conservative alive.
	offline := &Server{PTY: &ptyd.Client{Socket: filepath.Join(t.TempDir(), "offline.sock")}}
	if !offline.approvalOriginCurrent(context.Background(), agentApproval{Terminal: "term-offline", Workspace: ws, Origin: origin}) {
		t.Fatal("transient ptyd probe error expired the approval")
	}
	// Canceled context with a live terminal: conservative alive.
	live, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	itemLive := agentApproval{Terminal: live.ID, Workspace: ws, Origin: origin}
	if !e.s.approvalOriginCurrent(ctx, itemLive) {
		t.Fatal("canceled context expired the approval")
	}
	// Explicitly missing, mismatched or dead terminals still expire.
	if e.s.approvalOriginCurrent(context.Background(), agentApproval{Terminal: "missing", Workspace: ws, Origin: origin}) {
		t.Fatal("missing terminal kept the approval alive")
	}
	if e.s.approvalOriginCurrent(context.Background(), itemLive) {
		t.Fatal("identity mismatch kept the approval alive")
	}
	dead, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, gerr := e.s.PTY.Get(dead.ID)
		if gerr == nil && !info.Alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s never exited: %+v %v", dead.ID, info, gerr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e.s.approvalOriginCurrent(context.Background(), agentApproval{Terminal: dead.ID, Workspace: ws, Origin: origin}) {
		t.Fatal("dead terminal kept the approval alive")
	}
}

func TestStage61ApprovalSaveFailureRollsBackWithoutPublishing(t *testing.T) {
	now := time.Now().UTC()
	newFixture := func() (*agentApprovals, *agentApproval, *captureApprovalSink) {
		a := &agentApprovals{
			path: t.TempDir(), // a directory: the atomic replace fails
			now:  func() time.Time { return now },
			subs: map[*approvalSubscription]bool{},
		}
		item := &agentApproval{ID: "ap-stage61", Workspace: "ws", Method: "PUT", Path: "/x", Status: approvalPending, CreatedAt: now, ExpiresAt: now.Add(approvalTTL)}
		a.items = []*agentApproval{item}
		a.rebuildIndexesLocked()
		sink := &captureApprovalSink{}
		a.subs[&approvalSubscription{owner: a, sink: sink}] = true
		return a, item, sink
	}
	a, item, sink := newFixture()
	if got := a.markExpiredLocked([]*agentApproval{item}, now, "审批已过期"); len(got) != 0 {
		t.Fatalf("save failure returned transitions: %+v", got)
	}
	if item.Status != approvalPending || !item.FinishedAt.IsZero() || item.Error != "" {
		t.Fatalf("markExpiredLocked did not roll back: %+v", item)
	}
	if len(a.pendingItems) != 1 || a.pendingItems[0] != item {
		t.Fatalf("pendingItems lost item after failed save: %+v", a.pendingItems)
	}
	if frames := sink.snapshot(); len(frames) != 0 {
		t.Fatalf("failed expiration published dirty frames: %+v", frames)
	}

	a2, item2, sink2 := newFixture()
	a2.stopFeedback(item2.ID, errors.New("wake failed"))
	if item2.FeedbackError != "" {
		t.Fatalf("stopFeedback did not roll back: %q", item2.FeedbackError)
	}
	if frames := sink2.snapshot(); len(frames) != 0 {
		t.Fatalf("failed stopFeedback published dirty frame: %+v", frames)
	}

	// A successful save still transitions, persists and publishes.
	a3, item3, sink3 := newFixture()
	a3.path = filepath.Join(t.TempDir(), "agent-approvals.json")
	if got := a3.markExpiredLocked([]*agentApproval{item3}, now, ""); len(got) != 1 {
		t.Fatalf("successful expiration returned %d transitions, want 1", len(got))
	}
	if item3.Status != approvalExpired || len(a3.pendingItems) != 0 || len(sink3.snapshot()) != 1 {
		t.Fatalf("successful expiration = status=%s pending=%d frames=%d", item3.Status, len(a3.pendingItems), len(sink3.snapshot()))
	}
}

// A repeated /seen whose persisted marks do not change must not rewrite and
// fsync attention.json.
func TestStage61RepeatedSeenWithUnchangedMarksSkipsDiskWrite(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: time.Hour})
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	time.Sleep(5 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID})
	card := waitCard(t, e, ws, run, func(c agentCard) bool {
		return c.State == state.Done && !c.StateStartedAt.IsZero()
	})
	// A client stateStartedAt before the finished turn makes /seen acknowledge
	// only up to that older time, so a repeated call has the same marks.
	body := map[string]any{"stateStartedAt": card.StateStartedAt.Add(-time.Second).UTC().Format(time.RFC3339Nano)}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/seen", body, bearer); w.Code != http.StatusOK {
		t.Fatalf("first /seen: %d %s", w.Code, w.Body)
	}
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	marksPath := filepath.Join(dir, marksFile)
	before, err := os.Stat(marksPath)
	if err != nil {
		t.Fatalf("first /seen did not write %s: %v", marksFile, err)
	}
	time.Sleep(20 * time.Millisecond)
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/seen", body, bearer); w.Code != http.StatusOK {
		t.Fatalf("second /seen: %d %s", w.Code, w.Body)
	}
	after, err := os.Stat(marksPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("unchanged /seen rewrote %s (inode/mtime changed)", marksFile)
	}
}

// Side Permission dialogs count for the terminal-screen check: input after a
// side permission prompt must not clear it while the dialog is still shown.
func TestStage61PermissionDialogCoverageForSidePermission(t *testing.T) {
	now := time.Now().UTC()
	agent := model.Agent{
		Status: model.Waiting, StatusAt: now,
		Ask:        &model.Ask{Kind: "question", At: now},
		Permission: &model.Ask{Kind: "permission", At: now},
	}
	snap := model.Snapshot{Agents: []model.Agent{agent}}
	inputAt := now.Add(time.Second)
	if !snapshotPermissionDialogAfter(snap, inputAt) {
		t.Fatal("snapshotPermissionDialogAfter missed side Permission")
	}
	if snapshotPermissionDialogAfter(snap, now) {
		t.Fatal("input at the prompt timestamp counted as after the dialog")
	}

	restore := swapResumeScreen(func(*Server, string) (ptyd.Screen, error) { return permissionScreen, nil })
	defer restore()
	h := &agentHub{s: &Server{}}
	e := &agentRun{manifest: model.Manifest{Profile: model.Profile{Engine: "claude"}}, snap: snap}
	if !h.permissionDialogOpen(context.Background(), e, "term-side-open", inputAt, time.Second) {
		t.Fatal("side Permission dialog was not treated as open")
	}

	restoreGone := swapResumeScreen(func(*Server, string) (ptyd.Screen, error) { return promptScreen, nil })
	defer restoreGone()
	e2 := &agentRun{manifest: model.Manifest{Profile: model.Profile{Engine: "claude"}}, snap: snap}
	if h.permissionDialogOpen(context.Background(), e2, "term-side-gone", inputAt, time.Second) {
		t.Fatal("side Permission stayed open after the dialog left the screen")
	}
}

// A wakeup scheduled at or before ResetAt is old evidence: reset clears its
// overdue stuck notice and any orphaned AttentionStuck.
func TestStage61ResetClearsWakeupStuckAndAttention(t *testing.T) {
	resetAt := time.Now().UTC().Add(-5 * time.Minute)
	at := resetAt.Add(-time.Minute)
	now := at.Add(wakeupGrace + time.Second)
	v := teamView{View: state.View{State: state.Done}, lastWake: &model.Wakeup{At: at, Prompt: "检查"}}
	applyWakeup(&v, now, resetAt)
	if v.Wakeup != nil || v.Stuck != nil || v.Attention != 0 {
		t.Fatalf("old wakeup survived reset: wakeup=%+v stuck=%+v attention=%d", v.Wakeup, v.Stuck, v.Attention)
	}
	future := resetAt.Add(time.Minute)
	v2 := teamView{View: state.View{State: state.Done}, lastWake: &model.Wakeup{At: future}}
	applyWakeup(&v2, future.Add(wakeupGrace+time.Second), resetAt)
	if v2.Wakeup == nil || !v2.Wakeup.Overdue || v2.Stuck == nil || v2.Stuck.Reason != "wakeup" || v2.Attention != state.AttentionStuck {
		t.Fatalf("wakeup after reset = %+v stuck=%+v attention=%d", v2.Wakeup, v2.Stuck, v2.Attention)
	}

	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Hour})
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	en, err := e.s.agents.load(run)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-20 * time.Minute)
	en.snap = en.loader.Load(en.manifest)
	lead := &en.snap.Agents[0]
	lead.Status, lead.StatusAt = model.Done, old
	lead.Seen, lead.ActivityAt, lead.HookAt, lead.Started = old, old, old, old
	lead.Open, lead.Ask, lead.Permission = nil, nil, nil
	lead.Wakeup = &model.Wakeup{At: old, Prompt: "检查构建"}
	en.snap.Revision += "w"
	en.loadedAt = time.Now()
	en.mu.Unlock()

	before, err := e.s.agents.team(run, "")
	if err != nil || before.Stuck == nil || before.Stuck.Reason != "wakeup" || before.Wakeup == nil || !before.Wakeup.Overdue {
		t.Fatalf("pre-reset overdue wakeup = %+v wakeup=%+v err=%v", before.Stuck, before.Wakeup, err)
	}
	var after teamView
	e.api(http.MethodPost, "/api/agents/"+run+"/reset", nil, &after)
	if after.Stuck != nil || after.Wakeup != nil || after.Attention == state.AttentionStuck {
		t.Fatalf("reset kept old wakeup stuck/attention: stuck=%+v wakeup=%+v attention=%d", after.Stuck, after.Wakeup, after.Attention)
	}
}

// Reset clears old member-level stuck notices in both the member list and the
// member detail view, even when the member's latest activity is newer.
func TestStage61ResetClearsMemberStuckInListAndDetail(t *testing.T) {
	now := time.Now().UTC()
	resetAt := now.Add(-5 * time.Minute)
	oldOpen := now.Add(-11 * time.Minute)
	recent := now.Add(-time.Minute)
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Status: model.Active, StatusAt: recent, Started: recent, Seen: recent, ActivityAt: recent, HookAt: recent},
		{ID: "w", ParentID: "lead", Name: "worker", Status: model.Active, StatusAt: recent, Started: recent, Seen: recent, ActivityAt: recent, HookAt: recent,
			Open: []model.ToolCall{{ID: "c1", Name: "Bash", Activity: "测试", At: oldOpen}}},
	}}
	members := []memberView{{ID: "w", Name: "worker", Status: model.Active, Stuck: &stuckView{Suspected: true, Reason: "tool", Since: oldOpen}, Busy: &busyView{Tool: "Bash"}}}
	got := currentMembers(members, snap, "claude", resetAt, now)
	if got[0].Stuck != nil {
		t.Fatalf("currentMembers kept member stuck before ResetAt: %+v", got[0].Stuck)
	}
	if members[0].Stuck == nil {
		t.Fatal("currentMembers mutated the cached member slice")
	}
	m := model.Manifest{ID: "run", CWD: "/repo", Profile: model.Profile{Name: "claude", Engine: "claude"}}
	detail, ok := buildMemberWithMetadata(m, snap, "w", nil, resetAt)
	if !ok || detail.Stuck != nil {
		t.Fatalf("member detail kept stuck before ResetAt: %+v ok=%v", detail.Stuck, ok)
	}

	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Hour})
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	en, err := e.s.agents.load(run)
	if err != nil {
		t.Fatal(err)
	}
	en.snap = en.loader.Load(en.manifest)
	lead := &en.snap.Agents[0]
	lead.Status, lead.StatusAt, lead.Started, lead.Seen, lead.ActivityAt, lead.HookAt = model.Active, recent, recent, recent, recent, recent
	en.snap.Agents = append(en.snap.Agents, snap.Agents[1])
	en.track.ResetAt = resetAt
	en.snap.Revision += "m"
	en.loadedAt = time.Now()
	en.mu.Unlock()
	detail, ok, err = e.s.agents.member(context.Background(), run, "w")
	if err != nil || !ok || detail.Stuck != nil {
		t.Fatalf("hub member detail kept stuck before ResetAt: stuck=%+v ok=%v err=%v", detail.Stuck, ok, err)
	}
}

// teamForDigest applies the same ResetAt stuck cleanup as the live team view.
func TestStage61TeamForDigestClearsStaleStuck(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	now := time.Now().UTC()
	old := now.Add(-11 * time.Minute)
	prev := wholeLoad.Load()
	custom := func(l *providers.Loader, m model.Manifest) model.Snapshot {
		if strings.HasPrefix(m.ID, "stage61-digest-") {
			return model.Snapshot{Revision: "r", Agents: []model.Agent{{ID: "lead", Status: model.Active, StatusAt: old, Seen: old, ActivityAt: old, HookAt: old, Started: old}}}
		}
		return (*prev)(l, m)
	}
	wholeLoad.Store(&custom)
	t.Cleanup(func() { wholeLoad.Store(prev) })

	for _, tc := range []struct {
		name   string
		id     string
		reset  time.Time
		active bool
	}{
		{"reset stuck", "stage61-digest-reset", now.Add(-5 * time.Minute), true},
		{"reset wakeup", "stage61-digest-wakeup", now.Add(-5 * time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := model.Manifest{Version: 1, ID: tc.id, Created: now.Add(-time.Hour), CWD: root, WorkspaceID: ws, Profile: model.Profile{Name: "cc", Engine: "claude", Command: "claude"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(tc.id, marksFile, agentMarks{ResetAt: tc.reset, SeenAt: tc.reset}); err != nil {
				t.Fatal(err)
			}
			if !tc.active {
				prevCustom := custom
				wakeupCustom := func(l *providers.Loader, m model.Manifest) model.Snapshot {
					if m.ID == tc.id {
						return model.Snapshot{Revision: "w", Agents: []model.Agent{{ID: "lead", Status: model.Done, StatusAt: old, Seen: old, ActivityAt: old, HookAt: old, Started: old, Wakeup: &model.Wakeup{At: old, Prompt: "检查"}}}}
					}
					return prevCustom(l, m)
				}
				wholeLoad.Store(&wakeupCustom)
			}
			got, err := e.s.agents.teamForDigest(m, now)
			if err != nil || got.Stuck != nil || got.Attention == state.AttentionStuck || got.Wakeup != nil {
				t.Fatalf("teamForDigest after reset = stuck=%+v wakeup=%+v attention=%d err=%v", got.Stuck, got.Wakeup, got.Attention, err)
			}
			if !tc.active {
				wholeLoad.Store(&custom)
			}
		})
	}
}

// A forked 0-turn Codex cannot use fresh model switching, so the model picker
// must not offer it.
func TestStage61ForkedCodexCannotRestartFresh(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	for _, tc := range []struct {
		name       string
		forkSource string
		want       bool
	}{
		{"plain 0-turn codex", "", true},
		{"forked 0-turn codex", "parent-session", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := store.NewID()
			m := model.Manifest{Version: 1, ID: run, Created: time.Now().UTC(), CWD: root, WorkspaceID: ws, LaunchID: store.UUID(), ForkSourceID: tc.forkSource, Profile: model.Profile{Name: "Codex", Engine: "codex", Command: "codex"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			meta, err := json.Marshal(agentMeta{Run: run, Launch: m.LaunchID, Profile: m.Profile.Name, Engine: "codex"})
			if err != nil {
				t.Fatal(err)
			}
			term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}, Agent: meta})
			if err != nil {
				t.Fatal(err)
			}
			w := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/chat/models", nil, bearer)
			if w.Code != http.StatusOK {
				t.Fatalf("chat/models: %d %s", w.Code, w.Body)
			}
			var resp chatModelsResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.CanRestartFresh != tc.want {
				t.Fatalf("canRestartFresh = %v, want %v: %s", resp.CanRestartFresh, tc.want, w.Body)
			}
		})
	}
}

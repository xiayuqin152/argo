package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/browser"
	"loom/internal/discover"
	"loom/internal/notify"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/usagestats"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// ---- BUG-04: resumeWithQueue & claimResume ----

// BUG-04 (1): errNoEnter during auto-resume with a queued item clears
// DeliveryUnknown via completePTY, records noEnter.msg in Notice, and does not
// deadlock subsequent queue deliveries.
func TestResumeWithQueueNoEnterClearsDeliveryUnknown(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _, m, card := queuedResumeFixture(t)
	// A non-permission dialog (DialogShown==true, ClaudePermissionShown==false)
	// triggers errNoEnter{dialogNoEnter} after paste.
	nonPermDialog := ptyd.Screen{Lines: []string{
		"❯ ",
		"Esc to cancel",
	}}
	// Trigger the dialog on the acknowledged paste. The draft and dialog
	// checks may share a frame, so counting screen reads races the input.
	var pasted atomic.Bool
	oldScreen, write := resumeScreen, queueWriteAgentInput
	queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
		err := write(s, ctx, info, data, user, check)
		if err == nil && strings.HasPrefix(string(data), pasteStart) {
			pasted.Store(true)
		}
		return err
	}
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		if pasted.Load() {
			return nonPermDialog, nil
		}
		return idleScreen, nil
	}
	t.Cleanup(func() { resumeScreen, queueWriteAgentInput = oldScreen, write })

	res, err := e.s.claimResume(m.ID, resumeClaim{Auto: true, Error: card.ErrorAt.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Sent || res.Reason != "queued" {
		t.Fatalf("claimResume on errNoEnter = %+v, want Sent=true Reason=queued", res)
	}
	// Reload queue from disk: item must have been finalized via completePTY
	// (no stuck DeliveryUnknown item) and Notice must record dialogNoEnter.
	q, err := e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.loaded = false
	if err := q.load(m.ID); err != nil {
		q.mu.Unlock()
		e.s.queue.release(m.ID, q)
		t.Fatal(err)
	}
	itemsLen := len(q.doc.Items)
	notice := q.doc.Notice
	q.mu.Unlock()
	e.s.queue.release(m.ID, q)
	if itemsLen != 0 {
		t.Fatalf("errNoEnter left %d stuck queue item(s); expected 0 after completePTY", itemsLen)
	}
	if notice != dialogNoEnter {
		t.Fatalf("queue notice = %q, want %q", notice, dialogNoEnter)
	}

	// Subsequent queue delivery must NOT be deadlocked by unknownDeliveryHold.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return idleScreen, nil }
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, m.WorkspaceID, m.ID, func(c agentCard) bool { return c.State == state.Done })
	var next DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "follow-up after noEnter", "submit": true, "when": "now",
	}, &next)
	if !next.Delivered {
		t.Fatalf("subsequent delivery blocked after errNoEnter: %+v", next)
	}
}

// BUG-04 (2): Post-paste errAgentInputUnknown in resumeWithQueue persists
// DeliveryUnknown on disk and broadcasts a queue change even when n == 0.
func TestResumeWithQueueAgentInputUnknownPersistsAndBroadcasts(t *testing.T) {
	if isolate(t) {
		return
	}
	e, term, m, card := queuedResumeFixture(t)
	// Replace PTY BEFORE subscribing so agentHub.poll never races e.s.PTY.
	// The stub succeeds on paste (first input-agent) and drops the connection
	// without answering on Enter (second input-agent -> ErrNoAnswer -> errAgentInputUnknown).
	origInfo, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	screen := idleScreen
	screen.Keyboard = origInfo.Keyboard
	stubScreen(t, screen, nil)
	sock := filepath.Join(t.TempDir(), "unknown-ptyd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var inputCalls atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if _, _, err := ptyd.ReadFrame(c); err != nil {
					return
				}
				_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: 777, KeyboardGuard: true})
				for {
					_, b, err := ptyd.ReadFrame(c)
					if err != nil {
						return
					}
					var req ptyd.Request
					if json.Unmarshal(b, &req) != nil {
						return
					}
					switch req.Op {
					case "list":
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Terminals: []ptyd.Info{origInfo}})
					case "get":
						info := origInfo
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Terminal: &info})
					case "attach":
						_ = ptyd.WriteJSON(c, ptyd.Response{Error: "not found"})
						return
					case "input-agent", "input":
						if inputCalls.Add(1) == 1 {
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: true})
						} else {
							if string(req.Data) != "\r" || req.Keyboard.ID == "" || req.Keyboard != origInfo.Keyboard {
								t.Errorf("expected guarded Enter, got %+v", req)
							}
							return // drop connection without answering -> ErrNoAnswer -> errAgentInputUnknown
						}
					default:
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true})
					}
				}
			}(conn)
		}
	}()
	// Stop the background queue loop before swapping e.s.PTY so queuedResumeFixture's
	// initial kick goroutine cannot race the e.s.PTY swap under -race.
	e.s.queue.close()
	time.Sleep(20 * time.Millisecond)
	origPTY := e.s.PTY
	e.s.PTY = &ptyd.Client{Socket: sock}
	// Subscribe to agent events AFTER replacing e.s.PTY, and cancel subscription
	// BEFORE restoring e.s.PTY in cleanup so poll() never races the field write.
	sub, cancel := e.s.agents.subscribe()
	t.Cleanup(func() {
		cancel()
		e.s.PTY = origPTY
	})

	res, err := e.s.claimResume(m.ID, resumeClaim{Auto: true, Error: card.ErrorAt.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent || res.Reason != "failed" {
		t.Fatalf("claimResume on errAgentInputUnknown = %+v, want Sent=false Reason=failed", res)
	}
	// Reload queue from disk to confirm DeliveryUnknown was persisted via q.save().
	q, err := e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.loaded = false
	if err := q.load(m.ID); err != nil {
		q.mu.Unlock()
		e.s.queue.release(m.ID, q)
		t.Fatal(err)
	}
	var gotUnknown string
	if len(q.doc.Items) == 1 {
		gotUnknown = q.doc.Items[0].DeliveryUnknown
	}
	q.mu.Unlock()
	e.s.queue.release(m.ID, q)
	if gotUnknown == "" || !strings.Contains(gotUnknown, errAgentInputUnknown.Error()) {
		t.Fatalf("DeliveryUnknown not persisted on disk: %q", gotUnknown)
	}
	// Confirm s.queue.changed broadcast arrived even though n == 0.
	select {
	case ev := <-sub.C:
		if ev.Run != m.ID {
			t.Fatalf("unexpected broadcast event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected s.queue.changed broadcast when n == 0 on errAgentInputUnknown")
	}
}

// BUG-04 (3 & 4): claimResume skips drain when q.switchingModel or q.starting
// is true, and populates t.prompt/t.name for no-hook CLIs (Gemini) so
// resumeWithQueue delivers instead of failing composer recognition.
func TestClaimResumeDrainGuardsAndNoHookTargetFields(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, flag := range []string{"switchingModel", "starting"} {
		t.Run("skip-drain-"+flag, func(t *testing.T) {
			e, _, m, card := queuedResumeFixture(t)
			oldScreen := resumeScreen
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { return idleScreen, nil }
			t.Cleanup(func() { resumeScreen = oldScreen })

			q, err := e.s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer e.s.queue.release(m.ID, q)
			q.mu.Lock()
			if flag == "switchingModel" {
				q.switchingModel = true
			} else {
				q.starting = true
			}
			q.mu.Unlock()

			res, err := e.s.claimResume(m.ID, resumeClaim{Auto: true, Error: card.ErrorAt.UTC().Format(time.RFC3339Nano)})
			if err != nil {
				t.Fatal(err)
			}
			if res.Sent || res.Reason != "queued" {
				t.Fatalf("claimResume while %s = %+v, want Sent=false Reason=queued (drain skipped)", flag, res)
			}
			q.mu.Lock()
			q.switchingModel, q.starting = false, false
			left := len(q.doc.Items)
			q.mu.Unlock()
			if left != 1 {
				t.Fatalf("queued item drained while %s was true: left=%d", flag, left)
			}
		})
	}

	t.Run("no-hook-gemini-populates-prompt-and-name", func(t *testing.T) {
		screens := newGeminiScreens(t, "1-empty")
		e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
		fakeAgent(t, e)
		root, _ := e.repos()
		ws := e.workspace(root)
		run, logPath := otherAgent(t, e, ws, root, "Gemini CLI", "gemini", "")
		screens.set("1-empty", logPath)

		// Put run into an upstream Error state in its hub snapshot and enqueue one item.
		entry, err := e.s.agents.load(run)
		if err != nil {
			t.Fatal(err)
		}
		errAt := time.Now().UTC()
		entry.snap = model.Snapshot{
			Revision: "err-rev",
			Agents: []model.Agent{{
				ID:       "lead",
				Status:   model.Failed,
				StatusAt: errAt,
				Upstream: true,
				Entries:  []model.Entry{{Role: "error", Text: "503 upstream", Time: errAt}},
			}},
		}
		entry.loadedAt = time.Now()
		entry.mu.Unlock()

		// Prevent load() from clobbering our synthetic error snapshot via a long LoadEvery.
		e.s.setLoadEvery(time.Hour)
		// Enqueue an item directly on the queue so claimResume drains it.
		q, err := e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		q.doc.Items = []queueItem{{ID: "q-gemini-1", Text: "continue gemini", Submit: true, Created: time.Now().UTC()}}
		if err := q.save(run); err != nil {
			q.mu.Unlock()
			e.s.queue.release(run, q)
			t.Fatal(err)
		}
		q.mu.Unlock()
		e.s.queue.release(run, q)

		// claimResume calls e.loader.Load(e.manifest); instead call resumeWithQueueTracked
		// with the same target construction claimResume performs for a no-hook profile,
		// verifying noHookWaitFor recognizes Gemini's prompt and delivers the item.
		info, err := e.s.agentViewTerminal(run)
		if err != nil {
			t.Fatal(err)
		}
		entry, err = e.s.agents.entry(run)
		if err != nil {
			t.Fatal(err)
		}
		entry.mu.Lock()
		prof := entry.manifest.Profile
		sess := providers.BindExplicit(entry.manifest).SessionID
		entry.mu.Unlock()
		tgt := target{run: run, info: info, engine: prof.Engine, session: sess}
		if noHooks(prof.Engine) {
			tgt.prompt = providers.ComposerKind(prof)
			tgt.name = firstText(prof.Name, prof.Command)
		}
		if tgt.prompt != "gemini" || tgt.name != "Gemini CLI" {
			t.Fatalf("no-hook target fields: prompt=%q name=%q, want gemini / Gemini CLI", tgt.prompt, tgt.name)
		}
		q, err = e.s.queue.get(run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		n, changed, rerr := e.s.resumeWithQueueTracked(q, tgt)
		q.mu.Unlock()
		e.s.queue.release(run, q)
		if rerr != nil || n != 1 || !changed {
			t.Fatalf("no-hook resumeWithQueueTracked = (n=%d changed=%v err=%v), want (1, true, nil)", n, changed, rerr)
		}
		waitLog(t, logPath, ps+"continue gemini"+pe+"\r")
	})
}

// ---- BUG-07: vaultDecorator.index invalidation on linked refresh & external workspaces.json edits ----

func TestVaultAttributionIndexInvalidatesOnLinkedRefreshAndExternalEdit(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	mainRepo, _ := e.repos()
	wsID := e.workspace(mainRepo)
	e.s.WS.SetLinked(e.s.linked.roots)
	e.s.linked.sync(context.Background())

	// Create a new linked git worktree after initial sync.
	wtPath := filepath.Join(e.home, "wt-linked-bug07")
	git(t, mainRepo, "worktree", "add", "-q", "-b", "bug07-branch", wtPath)
	writeClaudeSession(t, e.home, wtPath, "sess-linked-wt", "worktree prompt", "wt")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	d := e.s.vaultDecorator()
	idxBefore, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if owner, _ := idxBefore.owner(wtPath); owner.ID != "" {
		t.Fatalf("worktree attributed before linked refresh: %+v", owner)
	}

	// Refresh linked worktrees WITHOUT any workspace.Store write!
	e.s.linked.sync(context.Background())
	idxAfterSync, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if idxAfterSync == idxBefore {
		t.Fatal("linkedWorktrees.sync() did not invalidate vaultDecorator.index()")
	}
	if owner, _ := idxAfterSync.owner(wtPath); owner.ID != wsID {
		t.Fatalf("new linked worktree not attributed after sync: got %+v want ws %s", owner, wsID)
	}

	// Remove the worktree and notify linked.removed() WITHOUT any workspace.Store write.
	git(t, mainRepo, "worktree", "remove", "--force", wtPath)
	e.s.linked.removed(wtPath)
	idxAfterRemove, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if idxAfterRemove == idxAfterSync {
		t.Fatal("linkedWorktrees.removed() did not invalidate vaultDecorator.index()")
	}
	if owner, _ := idxAfterRemove.owner(wtPath); owner.ID != "" {
		t.Fatalf("removed linked worktree still attributed: %+v", owner)
	}

	// External modification of workspaces.json via a separate workspace.Store instance.
	extDir := sessionRoot(t, e, "external-cli-root")
	wsFile := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "workspaces.json")
	extStore := workspace.OpenAt(wsFile)
	extWS, err := workspacetest.Create(extStore, "cli-added", []workspace.Root{{Path: extDir, Name: "ext", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	idxAfterExt, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if idxAfterExt == idxAfterRemove {
		t.Fatal("external workspaces.json modification did not invalidate vaultDecorator.index()")
	}
	if owner, _ := idxAfterExt.owner(extDir); owner.ID != extWS.ID {
		t.Fatalf("externally added root not attributed: got %+v want %s", owner, extWS.ID)
	}

	// Concurrent ListReadOnlyWithRevision + vaultDecorator.index + linked.sync must have zero deadlocks or races.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := d.index(); err != nil {
					t.Errorf("concurrent d.index: %v", err)
				}
				if _, _, err := e.s.WS.ListReadOnlyWithRevision(); err != nil {
					t.Errorf("concurrent ListReadOnlyWithRevision: %v", err)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 5; j++ {
			e.s.linked.sync(context.Background())
		}
	}()
	wg.Wait()
}

// ---- server-r10-01: Auto-continue fast path and non-blocking settings update ----

func TestObserveTerminalErrorsFastPathSkipsWriteMuAndClones(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, PollEvery: time.Hour})
	enableTerminalRetry(t, e)

	// Populate terminalWakes with unrelated entries so snapshot() would allocate if called.
	e.s.wakes.mu.Lock()
	e.s.wakes.setItemsLocked([]terminalWake{
		{ID: "w1", Terminal: "other-term", Source: "wake", Status: "pending", NotBefore: time.Now().Add(time.Hour)},
	}, false, time.Time{})
	e.s.wakes.mu.Unlock()

	// Hold wakes.writeMu across observeLocalTerminalErrors on managed agents and
	// non-error terminals: if observeContinueAt tried to acquire writeMu or call
	// snapshot(), this would block and time out!
	list := []ptyd.Info{
		{ID: "t-managed", Alive: true, PID: 123, Agent: json.RawMessage(`{"run":"r1","engine":"claude"}`)},
		{ID: "t-dead", Alive: false, PID: 0},
	}
	e.s.wakes.writeMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.s.continues.observeLocalTerminalErrors(list)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		e.s.wakes.writeMu.Unlock()
		t.Fatal("observeLocalTerminalErrors acquired wakes.writeMu on managed/non-error terminals")
	}
	e.s.wakes.writeMu.Unlock()
}

func TestContinueSettingsDoesNotBlockDuringSlowHostedScan(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, PollEvery: time.Hour, ExternalEvery: time.Millisecond})
	enableTerminalRetry(t, e)

	inScan := make(chan struct{})
	releaseScan := make(chan struct{})
	e.s.continues.hostedExternal = func(ctx context.Context, now time.Time) (sessions.ExternalReport, error) {
		close(inScan)
		<-releaseScan
		return sessions.ExternalReport{}, nil
	}

	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		e.s.continues.observeHostedErrors(time.Now())
	}()
	<-inScan

	// PUT /api/agents/continue/settings takes errorClaims.Lock(). It must return
	// immediately even while hostedExternal is blocked.
	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		putDone <- e.do(http.MethodPut, "/api/agents/continue/settings", map[string]any{"errors": false}, bearer)
	}()
	select {
	case w := <-putDone:
		if w.Code != http.StatusOK {
			close(releaseScan)
			t.Fatalf("PUT settings during hosted scan = %d %s", w.Code, w.Body.String())
		}
	case <-time.After(2 * time.Second):
		close(releaseScan)
		t.Fatal("PUT /api/agents/continue/settings blocked on errorClaims during slow hostedExternal scan")
	}
	close(releaseScan)
	<-scanDone
}

// ---- server-r10-02: summaryCache + ReadOnlyTeams cache on GET /api/agents ----

func TestAgentsListSummaryCacheAndReadOnlyTeamsCache(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Hour, PollEvery: time.Hour, QueueEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)

	// Mark manifest as resumed so nativeHistorySourcesForManifest invokes loadReadOnlyTeamsFor.
	origM, err := store.Manifest(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	origM.Resume = true
	origM.RootSessionID = "sess-r10-02"
	origM.NativeHome = filepath.Join(e.home, ".claude")
	if err := store.Write(m.ID, "manifest.json", origM); err != nil {
		t.Fatal(err)
	}
	e.s.agents.reloadManifests()

	var teamsCalls atomic.Int32
	var seenWS atomic.Value
	origLoad := loadReadOnlyTeamsFor
	loadReadOnlyTeamsFor = func(ctx context.Context, workspace, engine string) (*providers.ReadOnlyTeams, error) {
		teamsCalls.Add(1)
		seenWS.Store(workspace)
		return origLoad(ctx, workspace, engine)
	}
	t.Cleanup(func() { loadReadOnlyTeamsFor = origLoad })

	// First GET /api/agents?ws=<ws> warms both summaryCache and teamsCache.
	var cards []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	if len(cards) != 1 || cards[0].Queued != 0 {
		t.Fatalf("first GET /api/agents = %+v", cards)
	}
	if gotWS, _ := seenWS.Load().(string); gotWS != ws {
		t.Fatalf("loadReadOnlyTeamsFor ws filter = %q, want %q", gotWS, ws)
	}
	// Empty queue must still be evicted from h.runs after release().
	e.s.queue.mu.Lock()
	_, inRuns := e.s.queue.runs[m.ID]
	e.s.queue.mu.Unlock()
	if inRuns {
		t.Fatal("empty queue was not evicted from h.runs by release()")
	}

	// Second & third GET /api/agents must hit both summaryCache and teamsCache.
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	if hits := e.s.queue.summaryHits.Load(); hits < 2 {
		t.Fatalf("summaryHits = %d, want >= 2", hits)
	}
	if gotCalls := teamsCalls.Load(); gotCalls != 1 {
		t.Fatalf("loadReadOnlyTeamsFor called %d times across 3 polls, want 1", gotCalls)
	}
	if thits := e.s.queue.teamsCacheHits.Load(); thits < 2 {
		t.Fatalf("teamsCacheHits = %d, want >= 2", thits)
	}

	// Direct disk edit to queue.json must be observed immediately.
	if err := store.Write(m.ID, queueFileName, queueDoc{
		Items: []queueItem{{ID: "disk-item", Text: "direct disk edit", Submit: true, Created: time.Now().UTC()}},
	}); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	if len(cards) != 1 || cards[0].Queued != 1 {
		t.Fatalf("direct disk edit to queue.json not observed: %+v", cards)
	}
}

// ---- server-r10-03: Zero redundant PTY.Get/GetWithPID/Screen IPCs in teamWithInfo ----

func TestTeamWithInfoZeroRedundantPTYIPCs(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Hour, PollEvery: time.Hour, QueueEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)

	now := time.Now().UTC()
	exitedAt := now.Add(-time.Minute)
	exitCode := 0

	// Create 3 runs: exited claude, interrupted claude, and live idle engine="other" (Gemini).
	runs := []struct {
		id     string
		termID string
		prof   model.Profile
		exited bool
		inter  bool
		alive  bool
	}{
		{"run-exited", "t-exited", model.Profile{Name: "claude", Engine: "claude"}, true, false, false},
		{"run-interrupted", "t-interrupted", model.Profile{Name: "claude", Engine: "claude"}, false, true, true},
		{"run-gemini", "t-gemini", model.Profile{Name: "Gemini CLI", Engine: "other", Command: "gemini"}, false, false, true},
	}
	var infos []ptyd.Info
	for _, r := range runs {
		m := model.Manifest{Version: 1, ID: r.id, WorkspaceID: ws, CWD: root, Profile: r.prof, Created: now, LaunchID: "L1"}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if r.exited {
			if err := store.Write(r.id, "runtime.json", model.Runtime{LaunchID: "L1", Started: now, Exited: &exitedAt, ExitCode: &exitCode}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := store.Write(r.id, "runtime.json", model.Runtime{LaunchID: "L1", Started: now}); err != nil {
				t.Fatal(err)
			}
		}
		if r.inter {
			b, _ := json.Marshal(providers.HookEvent{Event: "UserPromptSubmit", Received: now.Add(-time.Second), SessionID: "s1"})
			b2, _ := json.Marshal(providers.HookEvent{Event: "Stop", Received: now, SessionID: "s1"})
			if err := store.WriteFile(r.id, "events.jsonl", append(append(b, '\n'), append(b2, '\n')...)); err != nil {
				t.Fatal(err)
			}
			// Seed agentRun with Interrupted: true so v.observed.Interrupted is true.
			entry, err := e.s.agents.load(r.id)
			if err != nil {
				t.Fatal(err)
			}
			entry.snap = model.Snapshot{
				Revision: "inter-rev",
				Agents:   []model.Agent{{ID: "lead", Status: model.Done, StatusAt: now, Interrupted: true}},
			}
			entry.loadedAt = time.Now()
			entry.mu.Unlock()
		}
		agentMeta, _ := json.Marshal(map[string]string{"run": r.id, "launch": "L1", "engine": r.prof.Engine})
		infos = append(infos, ptyd.Info{
			ID:       r.termID,
			WS:       ws,
			PID:      4242,
			Cols:     80,
			Rows:     24,
			Alive:    r.alive,
			OutputAt: now.Add(-10 * time.Second), // quiet -> genericTerminalState == Done
			Agent:    agentMeta,
		})
	}

	// Spin up a counting fake ptyd socket.
	sock := filepath.Join(t.TempDir(), "count-ptyd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var listCalls, getCalls, screenCalls atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if _, _, err := ptyd.ReadFrame(c); err != nil {
					return
				}
				_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: 9001})
				for {
					_, b, err := ptyd.ReadFrame(c)
					if err != nil {
						return
					}
					var req ptyd.Request
					if json.Unmarshal(b, &req) != nil {
						return
					}
					switch req.Op {
					case "list":
						listCalls.Add(1)
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Terminals: infos})
					case "get":
						getCalls.Add(1)
						resp := ptyd.Response{Error: "not found"}
						for _, inf := range infos {
							if inf.ID == req.ID {
								cp := inf
								resp = ptyd.Response{OK: true, Terminal: &cp}
								break
							}
						}
						_ = ptyd.WriteJSON(c, resp)
					case "screen":
						screenCalls.Add(1)
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Screen: &ptyd.Screen{Lines: []string{" > "}, CursorX: 3, CursorY: 0}})
					case "attach":
						_ = ptyd.WriteJSON(c, ptyd.Response{Error: "not found"})
						return
					default:
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true})
					}
				}
			}(conn)
		}
	}()
	// Close e.s before restoring e.s.PTY in LIFO cleanup so background readSignals
	// goroutines finish before e.s.PTY is touched.
	e.s.PTY = &ptyd.Client{Socket: sock}
	t.Cleanup(func() {
		_ = e.s.Close()
	})

	var resumeScreenCalls atomic.Int32
	oldScreen := resumeScreen
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		resumeScreenCalls.Add(1)
		return ptyd.Screen{Lines: []string{" > "}, CursorX: 3, CursorY: 0}, nil
	}
	t.Cleanup(func() { resumeScreen = oldScreen })

	// 5 consecutive GET /api/agents calls over exited, interrupted, and idle engine="other" agents.
	for i := 0; i < 5; i++ {
		var cards []agentCard
		e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
		if len(cards) != 3 {
			t.Fatalf("iter %d: got %d cards, want 3", i, len(cards))
		}
	}
	if g := getCalls.Load(); g != 0 {
		t.Fatalf("PTY.Get/GetWithPID called %d times across 5 listings, want 0", g)
	}
	if sc := resumeScreenCalls.Load(); sc != 1 {
		t.Fatalf("silentOther screen read called %d times across 5 listings, want 1 (cached thereafter)", sc)
	}
	if l := listCalls.Load(); l != 5 {
		t.Fatalf("PTY.ListWithPID called %d times, want 5 (1 per GET /api/agents)", l)
	}
}

// ---- server-r10-04: Overlap cache, filesGen, deleted symlink dir cache, viewMaxAge skip ----

func TestOverlapCacheFilesGenDeletedSymlinkAndViewMaxAge(t *testing.T) {
	if isolate(t) {
		return
	}
	// (c) Deleted file beneath a symlinked directory resolves identically to resolvePath.
	realDir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(t.TempDir(), "alias-dir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	deleted := filepath.Join(linkDir, "gone-file.go")
	var r symlinkResolver
	got := r.resolveThroughDir(deleted)
	want := resolvePath(deleted)
	if got != want || got != filepath.Join(realDir, "gone-file.go") {
		t.Fatalf("resolveThroughDir(deleted) = %q, resolvePath = %q", got, want)
	}

	// (a, b, d) Repeated team() reuses cached overlaps, bumps on edit/forget, and
	// viewMaxAge refresh skips runStart/newRunFiles.
	e := newEnv(t)
	root := filepath.Join(e.home, "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("ov-cache", []string{root}, &ws)
	t0 := time.Now().Add(-time.Hour).UTC()
	shared := filepath.Join(root, "shared.go")

	var startCalls atomic.Int32
	e.s.AgentStartedAt = func(run string) (time.Time, bool) {
		startCalls.Add(1)
		return t0, true
	}

	a := e.overlapRun(t, ws.ID, root, t0, "A", map[string]time.Time{shared: t0.Add(time.Minute)})
	b := e.overlapRun(t, ws.ID, root, t0, "B", map[string]time.Time{shared: t0.Add(2 * time.Minute)})

	// Warm both runs.
	if v, err := e.s.agents.team(a.ID, ""); err != nil || len(v.Overlaps) != 0 {
		t.Fatalf("warm A: %+v %v", v.Overlaps, err)
	}
	if v, err := e.s.agents.team(b.ID, ""); err != nil || len(v.Overlaps) != 1 {
		t.Fatalf("warm B: %+v %v", v.Overlaps, err)
	}
	if v, err := e.s.agents.team(a.ID, ""); err != nil || len(v.Overlaps) != 1 {
		t.Fatalf("A after B: %+v %v", v.Overlaps, err)
	}

	// Repeated team() with unchanged files must perform 0 overlap recomputations.
	beforeComputes := e.s.agents.overlapComputes.Load()
	for i := 0; i < 5; i++ {
		if v, err := e.s.agents.team(a.ID, ""); err != nil || len(v.Overlaps) != 1 {
			t.Fatalf("cached A[%d]: %+v %v", i, v.Overlaps, err)
		}
	}
	if got := e.s.agents.overlapComputes.Load(); got != beforeComputes {
		t.Fatalf("repeated unchanged team() recomputed overlaps %d times, want 0", got-beforeComputes)
	}

	// (d) 30s viewMaxAge clock refresh with unchanged snap.Revision must skip runStart().
	startsBeforeAge := startCalls.Load()
	entryA, _ := e.s.agents.entry(a.ID)
	entryA.mu.Lock()
	entryA.viewAt = time.Now().Add(-viewMaxAge - time.Second)
	entryA.loadedAt = time.Now() // skip loader refresh so snap.Revision stays unchanged
	entryA.mu.Unlock()
	if _, err := e.s.agents.team(a.ID, ""); err != nil {
		t.Fatal(err)
	}
	if startCalls.Load() != startsBeforeAge {
		t.Fatalf("viewMaxAge refresh called runStart %d times, want 0", startCalls.Load()-startsBeforeAge)
	}

	// (b) forget() dropping run B bumps filesGen so A immediately sees 0 overlaps.
	e.s.agents.forget(map[string]bool{a.ID: true})
	if v, err := e.s.agents.team(a.ID, ""); err != nil || len(v.Overlaps) != 0 {
		t.Fatalf("A after forgetting B: %+v %v, want 0 overlaps", v.Overlaps, err)
	}
}

// ---- server-r10-05: /api/workspaces ETag + headCache, scope="files", targeted gitCache ----

func TestWorkspacesConditionalETagHeadCacheAndWatchScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	var v wsView
	e.createProject("etag-ws", []string{a, b}, &v)

	var gitInfoCalls atomic.Int32
	origGitInfo := workspaceGitInfo
	workspaceGitInfo = func(paths []string) map[string]discover.GitHead {
		gitInfoCalls.Add(1)
		return origGitInfo(paths)
	}
	t.Cleanup(func() { workspaceGitInfo = origGitInfo })

	// First GET /api/workspaces computes HEAD and emits ETag.
	w1 := e.do(http.MethodGet, "/api/workspaces", nil, bearer)
	if w1.Code != http.StatusOK {
		t.Fatalf("first GET /api/workspaces = %d", w1.Code)
	}
	etag := w1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("GET /api/workspaces did not return ETag")
	}
	if gitInfoCalls.Load() != 1 {
		t.Fatalf("first GET gitInfoCalls = %d, want 1", gitInfoCalls.Load())
	}

	// Second GET with matching If-None-Match returns 304 and hits headCache (0 GitInfo calls).
	w2 := e.do(http.MethodGet, "/api/workspaces", nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag)
	})
	if w2.Code != http.StatusNotModified {
		t.Fatalf("conditional GET /api/workspaces = %d, want 304", w2.Code)
	}
	if gitInfoCalls.Load() != 1 {
		t.Fatalf("cached GET called workspaceGitInfo (%d), want 1", gitInfoCalls.Load())
	}

	// Branch switch changes .git/HEAD -> cache misses, ETag changes, new branch appears.
	git(t, a, "checkout", "-qb", "etag-new-branch")
	w3 := e.do(http.MethodGet, "/api/workspaces", nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag)
	})
	if w3.Code != http.StatusOK || w3.Header().Get("ETag") == etag {
		t.Fatalf("after checkout GET = %d etag=%q (old %q)", w3.Code, w3.Header().Get("ETag"), etag)
	}
	if !strings.Contains(w3.Body.String(), "etag-new-branch") {
		t.Fatalf("new branch not in body: %s", w3.Body.String())
	}

	// Targeted gitCache invalidation: watchFeed.Open for workspace 2 must preserve
	// cached git status and meta for unrelated continuously watched workspace 1.
	ws2 := e.workspace(b)
	win1 := e.window(t)
	win1.Subscribe("watch", v.ID, map[string]any{"roots": []string{a}})
	// Wait for watch on a to be ready and prime gitCache for a.
	eventually(t, "root a watched", func() bool { return e.s.watches.Watching(a) })
	var st1 []repoStatus
	e.api(http.MethodGet, "/api/git/status?ws="+v.ID+"&root="+a, nil, &st1)
	e.s.gitCache.mu.Lock()
	entA := e.s.gitCache.roots[a]
	genABefore := entA.gen
	cachedABefore := entA.cached
	e.s.gitCache.mu.Unlock()
	if cachedABefore == nil {
		t.Fatal("root a git status was not cached")
	}

	// Open a separate watch subscription for workspace 2 (root b only).
	win2 := e.window(t)
	win2.Subscribe("watch", ws2, map[string]any{"roots": []string{b}})
	eventually(t, "root b watched", func() bool { return e.s.watches.Watching(b) })

	e.s.gitCache.mu.Lock()
	genAAfter := e.s.gitCache.roots[a].gen
	cachedAAfter := e.s.gitCache.roots[a].cached
	e.s.gitCache.mu.Unlock()
	if genAAfter != genABefore || cachedAAfter == nil {
		t.Fatalf("opening watch on unrelated root b wiped root a gitCache: gen %d->%d cached=%v", genABefore, genAAfter, cachedAAfter != nil)
	}

	// File-edit-only worktrees notification carries scope="files" on watchFeed,
	// whereas a full refresh carries no "files" scope.
	e.s.linked.sync(context.Background())
	// Drain initial git frames on win1.
	for {
		if _, err := win1.TryNext(50 * time.Millisecond); err != nil {
			break
		}
	}
	e.s.linked.filesChanged(a)
	var gotFilesScope bool
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f, err := win1.TryNext(200 * time.Millisecond)
		if err != nil {
			continue
		}
		var m map[string]string
		if json.Unmarshal(f.Data, &m) == nil && m["type"] == "worktrees" {
			if m["scope"] == "files" {
				gotFilesScope = true
			}
			break
		}
	}
	if !gotFilesScope {
		t.Fatal("linked.filesChanged did not emit scope=\"files\" worktrees frame on watchFeed")
	}
}

// ---- server-r10-06: Canonical home memoization in vault & sessions ----

func TestCanonicalHomeMemoizationInVaultAndSessions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	rootA := sessionRoot(t, e, "memo-a")
	rootB := sessionRoot(t, e, "memo-b")
	wsA := e.workspace(rootA)
	_ = e.workspace(rootB)

	// Create 60 sessions across 2 workspaces sharing 1 native home.
	for i := 0; i < 60; i++ {
		cwd := rootA
		if i%2 == 1 {
			cwd = rootB
		}
		writeClaudeSession(t, e.home, cwd, fmt.Sprintf("memo-sess-%03d", i), fmt.Sprintf("prompt %d", i), fmt.Sprintf("title %d", i))
	}
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	var canonCalls atomic.Int32
	origCanon := canonicalHomeFn
	canonicalHomeFn = func(p string) string {
		canonCalls.Add(1)
		return origCanon(p)
	}
	t.Cleanup(func() { canonicalHomeFn = origCanon })

	// GET /api/sessions/vault over 60 sessions must canonicalize each distinct home
	// O(distinct homes), not O(N).
	var vr struct {
		Sessions []vaultRow
		Total    int
	}
	e.api(http.MethodGet, "/api/sessions/vault?limit=60", nil, &vr)
	if vr.Total != 60 || len(vr.Sessions) != 60 {
		t.Fatalf("vault total=%d len=%d, want 60", vr.Total, len(vr.Sessions))
	}
	if calls := canonCalls.Load(); calls > 8 {
		t.Fatalf("GET /api/sessions/vault called canonicalHomeFn %d times for 60 sessions in 1 home, want <= 8", calls)
	}

	// GET /api/sessions?ws=<wsA>&all=1 over 60 sessions across 2 workspaces.
	canonCalls.Store(0)
	var sv []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+wsA+"&all=1", nil, &sv)
	if len(sv) != 60 {
		t.Fatalf("GET /api/sessions?all=1 len=%d, want 60", len(sv))
	}
	if calls := canonCalls.Load(); calls > 8 {
		t.Fatalf("GET /api/sessions?all=1 called canonicalHomeFn %d times for 60 sessions in 1 home, want <= 8", calls)
	}
}

// ---- server-r10-08: Subscriber-driven StartRaceWatch & lock-free taskIndex.list ----

func TestStartRaceWatchSubscriberDrivenAndTaskIndexLockFreeIO(t *testing.T) {
	if isolate(t) {
		return
	}
	origEvery := raceWatchEvery
	raceWatchEvery = 15 * time.Millisecond
	t.Cleanup(func() { raceWatchEvery = origEvery })

	e := newEnv(t)
	root, _ := e.repos()
	e.workspace(root)

	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	writeMeta := func(id string, meta providers.TaskMeta) {
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, id, "meta.json"), string(b))
	}
	writeMeta("t-lock-check", providers.TaskMeta{
		ID: "t-lock-check", Name: "lock-check", CLI: "claude", Engine: "claude",
		Status: providers.TaskRunning, Created: now, Workdir: root,
		Worktree: &providers.TaskWorktree{Repo: root},
		Race:     &providers.TaskRace{ID: "race-sub", Member: "alpha", Members: []string{"alpha"}},
	})

	// Track statTaskMeta calls AND verify s.tasks.mu is NOT held during disk I/O.
	var statCalls atomic.Int32
	var heldDuringStat atomic.Bool
	origStat := statTaskMeta
	statTaskMeta = func(p string) (os.FileInfo, error) {
		statCalls.Add(1)
		if !e.s.tasks.mu.TryLock() {
			heldDuringStat.Store(true)
		} else {
			e.s.tasks.mu.Unlock()
		}
		return origStat(p)
	}
	t.Cleanup(func() { statTaskMeta = origStat })

	// StartRaceWatch with 0 subscribers must perform 0 background scans.
	e.s.StartRaceWatch()
	time.Sleep(5 * raceWatchEvery)
	if calls := statCalls.Load(); calls != 0 {
		t.Fatalf("StartRaceWatch with 0 subscribers performed %d statTaskMeta calls, want 0", calls)
	}

	// Direct GET /api/attention with 0 subscribers scans on demand and reflects fresh race state.
	var att struct {
		Races *[]attentionRace `json:"races"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &att)
	if att.Races == nil || len(*att.Races) != 1 || (*att.Races)[0].ID != "race-sub" {
		t.Fatalf("on-demand GET /api/attention races = %+v, want [race-sub]", att.Races)
	}
	if heldDuringStat.Load() {
		t.Fatal("taskIndex.list held x.mu while executing statTaskMeta disk I/O")
	}

	// Subscribing starts background polling; unsubscribing stops it.
	beforeSub := statCalls.Load()
	_, unsub := e.s.races.subscribe()
	eventually(t, "subscriber triggers race scan", func() bool { return statCalls.Load() > beforeSub+1 })
	unsub()
	time.Sleep(2 * raceWatchEvery)
	afterUnsub := statCalls.Load()
	time.Sleep(5 * raceWatchEvery)
	if statCalls.Load() != afterUnsub {
		t.Fatalf("race polling continued after last subscriber left: %d -> %d", afterUnsub, statCalls.Load())
	}
}

// ---- server-r10-07: Activity timeline type pruning, cold-load bounding, cursor parity ----

func TestActivityTimelineTypePruningColdLoadAndCursorParity(t *testing.T) {
	if isolate(t) {
		return
	}
	// (b) Equal-timestamp duplicate IDs and cursor pagination parity between
	// collectRunEventsFiltered + filter-before-sort and unfiltered collectRunEvents + sort + filter.
	t0 := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	v := teamView{
		Run: "run-p", WS: "ws-p", Terminal: "term-p", Title: "parity",
		UserTurns: []userTurnView{
			{At: t0.Add(-2 * time.Hour), Text: "too old"},
			{At: t0, Text: "dup msg"},
			{At: t0, Text: "dup msg"},
			{At: t0.Add(time.Minute), Text: "newer"},
		},
		Process: []processItem{{
			Type: "steps",
			Steps: []model.Entry{
				{Time: t0.Add(-2 * time.Hour), Text: "old step"},
				{Time: t0, Text: "Bash git status"},
				{Time: t0, Text: "Bash git status"},
				{Time: t0, Text: "Bash git status"},
				{Time: t0.Add(time.Minute), Text: "Bash go test"},
			},
		}},
		Changes: []fileView{
			{Path: "/repo/a.go", Kind: "update", At: t0},
			{Path: "/repo/a.go", Kind: "update", At: t0},
		},
	}
	baseFilter := activityFilter{
		From: t0.Add(-time.Minute),
		To:   t0.Add(5 * time.Minute),
		WS:   "ws-p",
		Run:  "run-p",
	}
	unfiltered := collectRunEvents(v)
	sortActivityEvents(unfiltered)
	wantAll := filterActivityEvents(unfiltered, baseFilter)

	gotAll := filterActivityEvents(collectRunEventsFiltered(v, baseFilter), baseFilter)
	sortActivityEvents(gotAll)
	if !reflect.DeepEqual(gotAll, wantAll) {
		t.Fatalf("filtered collector mismatch:\ngot:  %+v\nwant: %+v", gotAll, wantAll)
	}

	// Page backwards with limit=2 across equal-timestamp boundaries and assert
	// every page & cursor matches the reference unfiltered pipeline byte-for-byte.
	var wantCursor, gotCursor string
	for pageNum := 0; pageNum < 10; pageNum++ {
		wf := baseFilter
		gf := baseFilter
		if wantCursor != "" {
			c, ok := decodeActivityCursor(wantCursor)
			if !ok {
				t.Fatalf("bad wantCursor %q", wantCursor)
			}
			wf.Cursor, wf.HasCursor = c, true
		}
		if gotCursor != "" {
			c, ok := decodeActivityCursor(gotCursor)
			if !ok {
				t.Fatalf("bad gotCursor %q", gotCursor)
			}
			gf.Cursor, gf.HasCursor = c, true
		}
		u := collectRunEvents(v)
		sortActivityEvents(u)
		wPage, wNext := pageActivityEvents(filterActivityEvents(u, wf), 2)

		gEvs := filterActivityEvents(collectRunEventsFiltered(v, gf), gf)
		sortActivityEvents(gEvs)
		gPage, gNext := pageActivityEvents(gEvs, 2)
		if !reflect.DeepEqual(gPage, wPage) || gNext != wNext {
			t.Fatalf("page %d mismatch: next=(%q vs %q)\ngot=%+v\nwant=%+v", pageNum, gNext, wNext, gPage, wPage)
		}
		if wNext == "" {
			break
		}
		wantCursor, gotCursor = wNext, gNext
	}

	// (a) GET /api/activity?type=approval skips PTY/wakes/browser/upstream/notify sources.
	e := notificationEnvWith(t, Timing{LoadEvery: time.Hour, PollEvery: time.Hour, QueueEvery: time.Hour})
	var browserCalled, upstreamCalled, notifyCalled atomic.Bool
	e.s.BrowserAudit = func(from, to time.Time) ([]browser.AuditEvent, error) {
		browserCalled.Store(true)
		return nil, nil
	}
	e.s.UpstreamAudit = func(from, to time.Time) ([]usagestats.UpstreamGateEvent, error) {
		upstreamCalled.Store(true)
		return nil, nil
	}
	e.s.NotifyHistory = func(from, to time.Time) notify.HistoryWindow {
		notifyCalled.Store(true)
		return notify.HistoryWindow{}
	}
	// Point PTY at a dead socket: if type=approval called agentCardTerminals(), it would fail 500!
	origPTY := e.s.PTY
	e.s.PTY = &ptyd.Client{Socket: filepath.Join(t.TempDir(), "never-called.sock")}
	w := e.do(http.MethodGet, "/api/activity?type=approval", nil, bearer)
	e.s.PTY = origPTY
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/activity?type=approval failed (likely queried PTY): %d %s", w.Code, w.Body.String())
	}
	if browserCalled.Load() || upstreamCalled.Load() || notifyCalled.Load() {
		t.Fatalf("GET /api/activity?type=approval queried excluded sources: browser=%v upstream=%v notify=%v",
			browserCalled.Load(), upstreamCalled.Load(), notifyCalled.Load())
	}

	// (c) A run with an in-flight cold transcript load (unclosed e.ready) must
	// not block GET /api/activity past firstLoadWait.
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	coldReady := make(chan struct{})
	e.s.agents.mu.Lock()
	e.s.agents.runs[m.ID] = &agentRun{
		manifest: m,
		ready:    coldReady,
	}
	e.s.agents.runs[m.ID].loading.Store(&agentRead{done: coldReady})
	e.s.agents.mu.Unlock()
	t.Cleanup(func() { close(coldReady) })

	start := time.Now()
	wCold := e.do(http.MethodGet, "/api/activity?type=message", nil, bearer)
	elapsed := time.Since(start)
	if wCold.Code != http.StatusOK {
		t.Fatalf("GET /api/activity with cold run = %d %s", wCold.Code, wCold.Body.String())
	}
	if elapsed > firstLoadWait+2*time.Second {
		t.Fatalf("GET /api/activity blocked %v on cold run (firstLoadWait=%v)", elapsed, firstLoadWait)
	}
	_ = errors.New // keep errors import cleanly used if needed
}

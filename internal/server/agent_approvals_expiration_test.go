package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/events"
	"loom/internal/ptyd"
)

type captureApprovalSink struct {
	mu     sync.Mutex
	frames []agentApprovalView
}

func (s *captureApprovalSink) Send(data []byte) bool {
	var v agentApprovalView
	if err := json.Unmarshal(data, &v); err == nil {
		s.mu.Lock()
		s.frames = append(s.frames, v)
		s.mu.Unlock()
	}
	return true
}

func (s *captureApprovalSink) End(string, string) {}

func (s *captureApprovalSink) snapshot() []agentApprovalView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]agentApprovalView, len(s.frames))
	copy(out, s.frames)
	return out
}

func TestApprovalTTLExpirationAndLegacyDefault(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	e.s.approvals.now = func() time.Time { return now }

	// 1. Newly created approval gets ExpiresAt = CreatedAt + approvalTTL and works
	//    with empty Origin within TTL.
	caller := cliCaller{Run: "synthetic-ttl-run", Workspace: "ws-ttl", Agent: true}
	r := agentCLI(t, e, caller, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "within-ttl"})
	if r.Status != http.StatusAccepted {
		t.Fatalf("create approval: %d %s", r.Status, r.Body)
	}
	var receipt struct{ ID string }
	decodeAgentResponse(t, r, &receipt)

	item, err := e.s.approvals.get(receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !item.CreatedAt.Equal(now) || !item.ExpiresAt.Equal(now.Add(approvalTTL)) {
		t.Fatalf("created/expires = %v / %v, want %v / %v", item.CreatedAt, item.ExpiresAt, now, now.Add(approvalTTL))
	}

	// Open a subscriber while pending.
	sink := &captureApprovalSink{}
	sub, err := (approvalFeed{owner: e.s.approvals}).Open(events.Request{}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if frames := sink.snapshot(); len(frames) != 1 || frames[0].ID != receipt.ID || frames[0].Status != approvalPending || !frames[0].ExpiresAt.Equal(now.Add(approvalTTL)) {
		t.Fatalf("initial feed snapshot = %+v", frames)
	}

	// Just before TTL: still pending.
	now = now.Add(approvalTTL - time.Second)
	if pending := e.s.approvals.pending(); len(pending) != 1 || pending[0].ID != receipt.ID {
		t.Fatalf("pending before TTL = %+v", pending)
	}

	// At exact TTL boundary: transitions to expired, saves to disk, notifies subscribers.
	now = now.Add(time.Second)
	if pending := e.s.approvals.pending(); len(pending) != 0 {
		t.Fatalf("pending at TTL = %+v, want empty", pending)
	}
	frames := sink.snapshot()
	if len(frames) < 2 || frames[len(frames)-1].ID != receipt.ID || frames[len(frames)-1].Status != approvalExpired || frames[len(frames)-1].Error != "审批已过期" {
		t.Fatalf("subscriber did not receive expired update: %+v", frames)
	}

	// Both approve and reject refuse already-expired item without side effects.
	for _, action := range []string{"approve", "reject"} {
		w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/"+action, nil, e.pageCookie(), origin("http://"+e.host))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "已过期") {
			t.Fatalf("%s on expired approval = %d %s", action, w.Code, w.Body)
		}
	}
	var lp struct{ Text string }
	e.api("GET", "/api/agents/lead-prompt", nil, &lp)
	if lp.Text == "within-ttl" {
		t.Fatalf("expired approval executed stale side effect: %+v", lp)
	}

	// Reopening the feed and reloading from disk must never resurface the expired approval.
	reopenSink := &captureApprovalSink{}
	reopenSub, err := (approvalFeed{owner: e.s.approvals}).Open(events.Request{}, reopenSink)
	if err != nil {
		t.Fatal(err)
	}
	reopenSub.Close()
	if got := reopenSink.snapshot(); len(got) != 0 {
		t.Fatalf("reopened feed resurfaced expired approval: %+v", got)
	}

	// 2. Legacy on-disk record without expiresAt defaults to CreatedAt + approvalTTL
	//    and is reaped on startup (openAgentApprovals).
	legacyCreated := time.Now().UTC().Add(-approvalTTL - time.Minute)
	freshCreated := time.Now().UTC().Add(-time.Minute)
	raw, err := json.Marshal(approvalFile{
		Version: approvalState.Current,
		Items: []*agentApproval{
			{ID: "legacy-old", Run: "r-old", Workspace: "ws", Method: "PUT", Path: "/api/agents/lead-prompt", Pattern: "PUT /api/agents/lead-prompt", Status: approvalPending, CreatedAt: legacyCreated},
			{ID: "legacy-fresh", Run: "r-fresh", Workspace: "ws", Method: "PUT", Path: "/api/agents/lead-prompt", Pattern: "PUT /api/agents/lead-prompt", Status: approvalPending, CreatedAt: freshCreated},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.s.approvals.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := openAgentApprovals(e.s)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.close()

	oldItem, err := reloaded.get("legacy-old")
	if err != nil || oldItem.Status != approvalExpired || oldItem.Error != "审批已过期" || oldItem.FinishedAt.IsZero() {
		t.Fatalf("legacy-old not reaped on startup: %+v %v", oldItem, err)
	}
	if view := approvalView(oldItem); !view.ExpiresAt.Equal(legacyCreated.Add(approvalTTL)) {
		t.Fatalf("legacy-old effective ExpiresAt = %v, want %v", view.ExpiresAt, legacyCreated.Add(approvalTTL))
	}
	freshItem, err := reloaded.get("legacy-fresh")
	if err != nil || freshItem.Status != approvalPending {
		t.Fatalf("legacy-fresh prematurely expired: %+v %v", freshItem, err)
	}
	if pending := reloaded.pending(); len(pending) != 1 || pending[0].ID != "legacy-fresh" {
		t.Fatalf("pending after startup reap = %+v, want [legacy-fresh]", pending)
	}
}

func TestApprovalExpireForTerminalAndStartupOriginReap(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })

	// 1. Closing a managed Agent terminal immediately expires its pending approval
	//    and notifies open feed subscribers.
	r := agentCLI(t, e, cliCaller{Run: m.ID, Terminal: term.ID, Workspace: ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "closed-term-op"})
	if r.Status != http.StatusAccepted {
		t.Fatalf("create approval: %d %s", r.Status, r.Body)
	}
	var receipt struct{ ID string }
	decodeAgentResponse(t, r, &receipt)

	sink := &captureApprovalSink{}
	sub, err := (approvalFeed{owner: e.s.approvals}).Open(events.Request{}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)

	if pending := e.s.approvals.pending(); len(pending) != 0 {
		t.Fatalf("pending after terminal close = %+v, want empty", pending)
	}
	item, err := e.s.approvals.get(receipt.ID)
	if err != nil || item.Status != approvalExpired || item.FinishedAt.IsZero() {
		t.Fatalf("closed terminal approval = %+v %v, want expired", item, err)
	}
	frames := sink.snapshot()
	if len(frames) < 2 || frames[len(frames)-1].ID != receipt.ID || frames[len(frames)-1].Status != approvalExpired {
		t.Fatalf("subscriber missed terminal-close expiration: %+v", frames)
	}
	w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "已过期") {
		t.Fatalf("approve after terminal close = %d %s", w.Code, w.Body)
	}

	// 2. Closing an unmanaged terminal immediately expires its pending approval.
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	r2 := agentCLI(t, e, cliCaller{Terminal: plainTerm.ID, Workspace: ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "unmanaged-close-op"})
	if r2.Status != http.StatusAccepted {
		t.Fatalf("create unmanaged approval: %d %s", r2.Status, r2.Body)
	}
	var receipt2 struct{ ID string }
	decodeAgentResponse(t, r2, &receipt2)
	e.api(http.MethodDelete, "/api/terminals/"+plainTerm.ID, nil, nil)
	if it2, err := e.s.approvals.get(receipt2.ID); err != nil || it2.Status != approvalExpired {
		t.Fatalf("unmanaged terminal approval not expired on close: %+v %v", it2, err)
	}

	// 3. Reopening agent-approvals.json on startup reaps pending items whose
	//    managed run exited while serve was down.
	term3, m3 := notificationAgent(t, e, ws, root)
	notificationHook(t, m3, "SessionStart", map[string]any{"source": "startup"})
	r3 := agentCLI(t, e, cliCaller{Run: m3.ID, Terminal: term3.ID, Workspace: ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "startup-reap-op"})
	if r3.Status != http.StatusAccepted {
		t.Fatalf("create startup-reap approval: %d %s", r3.Status, r3.Body)
	}
	var receipt3 struct{ ID string }
	decodeAgentResponse(t, r3, &receipt3)
	// Simulate the run having exited before serve restarted (bypassing HTTP DELETE).
	exitedAt := time.Now().UTC()
	code0 := 0
	if err := store.Write(m3.ID, "runtime.json", model.Runtime{LaunchID: m3.LaunchID, Started: exitedAt.Add(-time.Minute), Exited: &exitedAt, ExitCode: &code0, EndReason: model.EndExit}); err != nil {
		t.Fatal(err)
	}
	restarted, err := openAgentApprovals(e.s)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.close()
	if pending := restarted.pending(); len(pending) != 0 {
		t.Fatalf("restarted approvals resurfaced exited run's pending item: %+v", pending)
	}
	if it3, err := restarted.get(receipt3.ID); err != nil || it3.Status != approvalExpired {
		t.Fatalf("exited run approval not reaped on startup: %+v %v", it3, err)
	}
	// Verify persisted JSON on disk also recorded expired status.
	diskBytes, err := os.ReadFile(filepath.Join(filepath.Dir(e.s.approvals.path), "agent-approvals.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted approvalFile
	if err := json.Unmarshal(diskBytes, &persisted); err != nil {
		t.Fatal(err)
	}
	foundExpired := false
	for _, it := range persisted.Items {
		if it != nil && it.ID == receipt3.ID && it.Status == approvalExpired {
			foundExpired = true
		}
	}
	if !foundExpired {
		t.Fatalf("reaped approval %s not persisted as expired on disk: %s", receipt3.ID, diskBytes)
	}
}

func TestOldRetainedShellCloseKeepsRestartedRunApproval(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{PollEvery: time.Hour, QueueEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: "launch-new", Profile: model.Profile{Engine: "other"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	oldRaw, _ := json.Marshal(agentMeta{Run: m.ID, Launch: "launch-old"})
	oldTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}, EndedAgent: oldRaw})
	if err != nil {
		t.Fatal(err)
	}
	newRaw, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID})
	newTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}, Agent: newRaw})
	if err != nil {
		t.Fatal(err)
	}
	// Pending approval owned by the current restarted launch's terminal.
	rNew := agentCLI(t, e, cliCaller{Run: m.ID, Terminal: newTerm.ID, Workspace: ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "new-launch"})
	if rNew.Status != http.StatusAccepted {
		t.Fatalf("new launch approval: %d %s", rNew.Status, rNew.Body)
	}
	var newReceipt struct{ ID string }
	decodeAgentResponse(t, rNew, &newReceipt)
	// Pending approval owned by the old retained shell terminal.
	rOld := agentCLI(t, e, cliCaller{Run: m.ID, Terminal: oldTerm.ID, Workspace: ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "old-shell"})
	if rOld.Status != http.StatusAccepted {
		t.Fatalf("old shell approval: %d %s", rOld.Status, rOld.Body)
	}
	var oldReceipt struct{ ID string }
	decodeAgentResponse(t, rOld, &oldReceipt)

	// Closing the old retained shell must expire oldTerm's approval without
	// touching the restarted run's approval on newTerm.
	e.api(http.MethodDelete, "/api/terminals/"+oldTerm.ID, nil, nil)
	if itOld, err := e.s.approvals.get(oldReceipt.ID); err != nil || itOld.Status != approvalExpired {
		t.Fatalf("old shell approval not expired: %+v %v", itOld, err)
	}
	if itNew, err := e.s.approvals.get(newReceipt.ID); err != nil || itNew.Status != approvalPending {
		t.Fatalf("restarted launch approval was expired by closing old shell: %+v %v", itNew, err)
	}
}

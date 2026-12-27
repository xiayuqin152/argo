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

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
)

func TestApprovalReadFollowsOriginalWorkspaceAndSession(t *testing.T) {
	s, m, _ := managedInputFixture(t)
	item := &agentApproval{ID: "approval", Run: m.ID, Workspace: m.WorkspaceID, Origin: managedOrigin(m), Status: approvalPending, Summary: "original request"}
	s.approvals = &agentApprovals{server: s, path: filepath.Join(t.TempDir(), "agent-approvals.json"), now: time.Now, items: []*agentApproval{item}}
	s.approvals.rebuildIndexesLocked()
	s.Token = testToken
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/agent-approvals/{id}", s.readAgentApproval)
	path := "/api/agent-approvals/" + item.ID
	read := func(caller cliCaller, want int) {
		t.Helper()
		r, err := s.cliRequest(t.Context(), mux, argocli.Request{Method: "GET", Path: path}, caller)
		if err != nil || r.Status != want || strings.Contains(string(r.Body), item.Summary) != (want == http.StatusOK) {
			t.Errorf("approval read: %d %s, %v, want %d", r.Status, r.Body, err, want)
		}
	}
	owner := cliCaller{Agent: true, Run: m.ID, Workspace: m.WorkspaceID, Autonomy: providers.AutonomyReadonly}
	read(owner, http.StatusOK)
	read(cliCaller{Task: "task", Workspace: m.WorkspaceID}, http.StatusForbidden)
	read(cliCaller{Agent: true, Run: m.ID, Workspace: "other"}, http.StatusForbidden)
	m.WorkspaceID = "other"
	if err := store.Promote(m); err != nil {
		t.Fatal(err)
	}
	read(owner, http.StatusForbidden)
	if _, err := s.approvals.decide(item.ID, false); err == nil || !strings.Contains(err.Error(), "已过期") || item.Status != approvalExpired {
		t.Fatalf("approval survived a workspace move: %+v, %v", item, err)
	}
	if pending := s.approvals.pending(); len(pending) != 0 {
		t.Fatalf("expired approval still pending: %+v", pending)
	}
	m.WorkspaceID = owner.Workspace
	if err := store.Promote(m); err != nil {
		t.Fatal(err)
	}
	read(owner, http.StatusOK)
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "resumed"}); err != nil {
		t.Fatal(err)
	}
	read(owner, http.StatusForbidden)
	if w := boundaryRequest(mux, "GET", path, nil, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), item.Summary) {
		t.Fatalf("user audit lost after resume: %d %s", w.Code, w.Body)
	}
}

// A raw-mode fixture with an actual editable composer, a byte input log and
// a submission log. It runs through fakeAgent's managed launch and real PTY;
// no screen/state/delivery function is replaced by the test.
const draftClaudeCLI = `#!/usr/bin/env python3
import os, tty
from pathlib import Path

tty.setraw(0)
root = Path(os.environ["LOOM_RUN_DIR"])
draft = bytearray()
raw = (root / "draft-input.log").open("ab", buffering=0)
submitted = (root / "draft-submitted.log").open("ab", buffering=0)

def draw():
    (root / "draft-buffer").write_bytes(draft)
    os.write(1, "\x1b[2J\x1b[Hnotify-ready\r\n❯ ".encode() + draft)

def read():
    value = os.read(0, 1)
    raw.write(value)
    return value

draw()
while True:
    value = read()
    if not value:
        break
    if value == b"\x1b":
        escape = value
        while not escape.endswith(b"~"):
            escape += read()
        continue
    if value == b"\x15":
        draft.clear()
    elif value in (b"\r", b"\n"):
        submitted.write(draft + b"\n")
        draft.clear()
    else:
        draft.extend(value)
    draw()
`

func TestManagedOriginDeliveryPreservesDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, action := range []string{"approve", "reject", "wake", "explicit-now"} {
		t.Run(action, func(t *testing.T) {
			e := newEnvWith(t, fastTiming())
			fakeAgent(t, e)
			writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), draftClaudeCLI)
			root, _ := e.repos()
			ws := e.workspace(root)
			term, m := notificationAgent(t, e, ws, root)
			notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
			// The fixture writes into the run selected by the managed launcher.
			// The test process itself never inherits that run's environment.
			dir, err := store.Dir(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			log, buffer, submitted := filepath.Join(dir, "draft-input.log"), filepath.Join(dir, "draft-buffer"), filepath.Join(dir, "draft-submitted.log")
			e.api("POST", "/api/terminals/"+term.ID+"/input", map[string]any{"data": "user draft"}, nil)
			waitLog(t, buffer, "user draft")
			waitScreen(t, e, term.ID, "❯ user draft")
			caller := cliCaller{Run: m.ID, Terminal: term.ID, Workspace: ws, Agent: true}
			var texts []string
			switch action {
			case "approve", "reject":
				r := agentCLI(t, e, caller, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "fixture approved prompt"})
				if r.Status != http.StatusAccepted {
					t.Fatalf("create: %d %s", r.Status, r.Body)
				}
				var receipt struct{ ID string }
				decodeAgentResponse(t, r, &receipt)
				w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/"+action, nil, e.pageCookie(), origin("http://"+e.host))
				if w.Code != http.StatusOK {
					t.Fatalf("decision: %d %s", w.Code, w.Body)
				}
				words := []string{"已拒绝"}
				if action == "approve" {
					words = []string{"已批准", "已执行"}
				}
				for _, word := range words {
					texts = append(texts, "审批 "+receipt.ID+" "+word+"：PUT /api/agents/lead-prompt")
				}
			case "wake":
				at := time.Now().Add(time.Hour)
				r := agentCLI(t, e, caller, "POST", "/api/agents/"+m.ID+"/queue", map[string]any{"text": "scheduled wake", "submit": true, "notBefore": at})
				if r.Status != http.StatusOK {
					t.Fatalf("schedule: %d %s", r.Status, r.Body)
				}
				q, err := e.s.queue.get(m.ID)
				if err != nil {
					t.Fatal(err)
				}
				q.mu.Lock()
				n, err := e.s.queue.promoteDue(m.ID, q, at)
				q.mu.Unlock()
				e.s.queue.release(m.ID, q)
				if err != nil || n != 1 {
					t.Fatalf("promote wake: %d %v", n, err)
				}
				texts = []string{"scheduled wake"}
			case "explicit-now":
				var res DeliverResult
				e.api("POST", "/api/agents/"+m.ID+"/queue", map[string]any{"text": "explicit send", "submit": true, "when": "now"}, &res)
				if !res.Delivered {
					t.Fatalf("explicit immediate send changed: %+v", res)
				}
				waitLog(t, submitted, "user draftexplicit send\n")
				return
			}
			stayLog(t, log, "user draft", 100*time.Millisecond)
			waitLog(t, buffer, "user draft")
			waitLog(t, submitted, "")
			v := getQueue(t, e, m.ID)
			if len(v.Items) != len(texts) || !strings.Contains(v.Hold, "还没发出的内容") {
				t.Fatalf("automatic messages must wait behind draft: %+v", v)
			}
			for i, text := range texts {
				if v.Items[i].Text != text {
					t.Fatalf("queued feedback %d: %q want %q", i, v.Items[i].Text, text)
				}
			}
			// Ctrl+U edits only the draft; normal queue polling now delivers.
			e.api("POST", "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x15"}, nil)
			var delivered string
			for i, text := range texts {
				delivered += text + "\n"
				waitLog(t, submitted, delivered)
				if i+1 < len(texts) {
					notificationHook(t, m, "UserPromptSubmit", nil)
					notificationHook(t, m, "Stop", nil)
				}
			}
			waitQueue(t, e, m.ID, func(v queueView) bool { return len(v.Items) == 0 })
			waitLog(t, buffer, "")
		})
	}
}

func TestApprovalFeedbackToOrigin(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, managed := range []bool{false, true} {
		t.Run(map[bool]string{true: "managed", false: "unmanaged"}[managed], func(t *testing.T) {
			e := newEnvWith(t, fastTiming())
			root, _ := e.repos()
			ws := e.workspace(root)
			caller := cliCaller{Workspace: ws, Agent: true}
			log := ""
			if managed {
				fakeAgent(t, e)
				var launch, session string
				caller.Run, launch, session, log = queueAgent(t, e, ws, root)
				t.Setenv("LOOM_RUN_ID", caller.Run)
				t.Setenv("LOOM_LAUNCH_ID", launch)
				sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
				sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
				waitCard(t, e, ws, caller.Run, func(c agentCard) bool { return c.State == "working" })
			} else {
				term, l := wakeTerminal(t, e, ws, root, "codex")
				caller.Terminal, log = term.ID, l
				wakeCommand(t, e, term.ID, "work")
				waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "working" })
			}
			create := func() agentApproval {
				r := agentCLI(t, e, caller, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "PRIVATE-BODY-MARKER"})
				if r.Status != http.StatusAccepted {
					t.Fatalf("pending: %d %s", r.Status, r.Body)
				}
				var p struct{ ID string }
				decodeAgentResponse(t, r, &p)
				it, err := e.s.approvals.get(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				return it
			}
			item := create()
			// Unmanaged approvals must use the terminal id when Run is empty.
			foreign := caller
			foreign.Run = ""
			foreign.Terminal = "other-terminal"
			if r := agentCLI(t, e, foreign, "GET", "/api/agent-approvals/"+item.ID, nil); r.Status != 403 {
				t.Fatalf("foreign approval: %d %s", r.Status, r.Body)
			}
			if r := agentCLI(t, e, cliCaller{Agent: true}, "GET", "/api/agent-approvals/"+item.ID, nil); r.Status != 403 {
				t.Fatalf("unbound Agent approval: %d %s", r.Status, r.Body)
			}
			if r := agentCLI(t, e, caller, "GET", "/api/agent-approvals/"+item.ID, nil); r.Status != 200 {
				t.Fatalf("own approval: %d %s", r.Status, r.Body)
			}
			// Exercise the real page decision handler, including the common finish
			// call; the operation's returned body contains PRIVATE-BODY-MARKER.
			w := e.do("POST", "/api/agent-approvals/"+item.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
			if w.Code != 200 {
				t.Fatalf("approve: %d %s", w.Code, w.Body)
			}
			var view agentApprovalView
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || view.Status != approvalExecuted {
				t.Fatalf("execution: %+v %v", view, err)
			}
			rejected := create()
			w = e.do("POST", "/api/agent-approvals/"+rejected.ID+"/reject", nil, e.pageCookie(), origin("http://"+e.host))
			if w.Code != 200 {
				t.Fatalf("reject: %d %s", w.Code, w.Body)
			}
			failed := create()
			approved, err := e.s.approvals.decide(failed.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			_, err = e.s.approvals.finish(approved, argocli.Response{Status: 500, Body: json.RawMessage(`{"error":"PRIVATE-RESULT-MARKER"}`)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var texts []string
			if managed {
				v := getQueue(t, e, caller.Run)
				for _, it := range v.Items {
					texts = append(texts, it.Text)
				}
			} else {
				for _, it := range e.s.wakes.list(caller.Terminal) {
					texts = append(texts, it.Text)
				}
			}
			joined := strings.Join(texts, "\n")
			for _, want := range []string{"审批 " + item.ID + " 已批准：", "审批 " + item.ID + " 已执行：", "审批 " + rejected.ID + " 已拒绝：", "审批 " + failed.ID + " 执行失败："} {
				if !strings.Contains(joined, want) {
					t.Fatalf("missing feedback %q: %s", want, joined)
				}
			}
			if strings.Contains(joined, "PRIVATE-BODY-MARKER") || strings.Contains(joined, "PRIVATE-RESULT-MARKER") {
				t.Fatalf("private payload in feedback: %s", joined)
			}
			if b, _ := os.ReadFile(log); strings.Contains(string(b), "审批 ") {
				t.Fatalf("busy Agent interrupted: %q", b)
			}
			if managed {
				// The queue's normal delivery is covered separately; release this
				// run's native busy state with its actual root session id.
				m, err := e.s.agents.manifest(caller.Run)
				if err != nil {
					t.Fatal(err)
				}
				sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID})
			} else {
				wakeCommand(t, e, caller.Terminal, "done")
				waitUnmanaged(t, e, caller.Terminal, func(u *terminalUnmanaged) bool { return u.State == "done" })
			}
			waitWakeText(t, log, "审批 "+item.ID+" 已批准：")
		})
	}
}

func TestApprovalFeedbackOneLineTemplate(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, _ := wakeTerminal(t, e, ws, root, "claude")
	e.s.approvalFeedback(agentApproval{ID: "ap-template", Workspace: ws, Terminal: term.ID, Origin: wakeOrigin(t, e, term.ID), Status: approvalRejected, Summary: "安装技能 X\n第二行\r\n第三行", Body: json.RawMessage(`{"text":"SECRET-BODY"}`), Result: json.RawMessage(`{"text":"SECRET-RESULT"}`)})
	v := e.s.wakes.list(term.ID)
	if len(v) != 1 || v[0].Text != "审批 ap-template 已拒绝：安装技能 X 第二行 第三行" {
		t.Fatalf("template: %+v", v)
	}
}

func TestApprovalFeedbackSessionBinding(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour, EnterDelay: time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			term, log := wakeTerminal(t, e, ws, root, "codex")
			r := agentCLI(t, e, cliCaller{Terminal: term.ID, Workspace: ws, Agent: true}, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "fixture approval"})
			if r.Status != http.StatusAccepted {
				t.Fatalf("create approval: %d %s", r.Status, r.Body)
			}
			var receipt struct{ ID string }
			decodeAgentResponse(t, r, &receipt)
			// Read back from the state file before B takes A's terminal.
			e.s.approvals.reload()
			wakeCommand(t, e, term.ID, "quit")
			waitNotUnmanaged(t, e, term.ID)
			startWakeCLI(t, e, term.ID, root, "claude", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
			w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/"+decision, nil, e.pageCookie(), origin("http://"+e.host))
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "已过期") {
				t.Fatalf("stale approval after session swap must expire: %d %s", w.Code, w.Body)
			}
			item, err := e.s.approvals.get(receipt.ID)
			if err != nil || item.Status != approvalExpired || item.FinishedAt.IsZero() {
				t.Fatalf("expired audit missing after session swap: %+v %v", item, err)
			}
			if pending := e.s.approvals.pending(); len(pending) != 0 {
				t.Fatalf("expired approval still pending: %+v", pending)
			}
			var lp struct{ Text string }
			e.api("GET", "/api/agents/lead-prompt", nil, &lp)
			if lp.Text == "fixture approval" {
				t.Fatalf("expired approval executed stale side effect: %+v", lp)
			}
			e.s.wakes.deliverDue(time.Now())
			if wakes := e.s.wakes.list(term.ID); len(wakes) != 0 {
				t.Fatalf("expired approval queued feedback: %+v", wakes)
			}
			assertWakeAbsent(t, log, "审批 "+receipt.ID)
		})
	}
}

func TestApprovalWithoutIdentityNeverBindsLaterSession(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour, EnterDelay: time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			term, log, save, pid := wakeProcessRecordCLI(t, e, ws, root)
			caller := cliCaller{Terminal: term.ID, Workspace: ws, Agent: true, Peer: pid}
			r := agentCLI(t, e, caller, "PUT", "/api/agents/lead-prompt", map[string]any{"text": "identity-independent approval"})
			if r.Status != http.StatusAccepted {
				t.Fatalf("missing feedback identity must not reject approval: %d %s", r.Status, r.Body)
			}
			var receipt struct{ ID, Message, FeedbackError string }
			decodeAgentResponse(t, r, &receipt)
			if !strings.Contains(receipt.FeedbackError, "无法确认原会话，结果不自动回传") || !strings.Contains(receipt.FeedbackError, "没识别出 CLI 的会话身份") || !strings.Contains(receipt.Message, "argo-cli api GET /api/agent-approvals/"+receipt.ID) {
				t.Fatalf("missing feedback disposition/query guidance: %+v", receipt)
			}
			// A later valid native record must never retrospectively become the
			// original identity, including across a daemon state-file reopen.
			save("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "")
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
				return u.Session != nil && u.Session.ID == "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
			})
			if _, err := e.s.captureTerminalOrigin(term.ID, pid); err != nil {
				t.Fatalf("later session must be eligible for new requests: %v", err)
			}
			e.s.approvals.reload()
			w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/"+decision, nil, e.pageCookie(), origin("http://"+e.host))
			if w.Code != http.StatusOK {
				t.Fatalf("identity-independent approval decision failed: %d %s", w.Code, w.Body)
			}
			e.s.approvals.reload()
			viewResponse := agentCLI(t, e, caller, "GET", "/api/agent-approvals/"+receipt.ID, nil)
			var view agentApprovalView
			decodeAgentResponse(t, viewResponse, &view)
			wantStatus := approvalRejected
			if decision == "approve" {
				wantStatus = approvalExecuted
			}
			if viewResponse.Status != http.StatusOK || view.Status != wantStatus || view.FeedbackError != receipt.FeedbackError {
				t.Fatalf("pollable persisted decision/feedback audit: %d %+v", viewResponse.Status, view)
			}
			if events := collectApprovalEvents([]agentApprovalView{view}); len(events) != 1 || !strings.Contains(events[0].Text, receipt.FeedbackError) {
				t.Fatalf("feedback-disabled reason missing from timeline audit: %+v", events)
			}
			item, err := e.s.approvals.get(receipt.ID)
			if err != nil || item.Origin.Valid() {
				t.Fatalf("approval rebound at decision: %+v %v", item, err)
			}
			e.s.wakes.deliverDue(time.Now())
			if v := e.s.wakes.list(term.ID); len(v) != 0 {
				t.Fatalf("unbound approval queued feedback for later session: %+v", v)
			}
			assertWakeAbsent(t, log, "审批 "+receipt.ID)
		})
	}
}

func TestApprovalIndexesCacheAndConcurrentReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-approvals.json")
	a := &agentApprovals{path: path, now: time.Now, subs: map[*approvalSubscription]bool{}}

	// Empty store returns non-nil empty slices.
	if p := a.pending(); p == nil || len(p) != 0 {
		t.Fatalf("empty pending() = %#v, want non-nil empty", p)
	}
	if w := a.inWindow(time.Time{}, time.Time{}); w == nil || len(w) != 0 {
		t.Fatalf("empty inWindow() = %#v, want non-nil empty", w)
	}

	// Literal agentApproval with nil detailsCache falls back cleanly.
	lit := agentApproval{Method: "POST", Path: "/api/test?token=sk-secret12345678901234567890", Body: json.RawMessage(`{"k":"v"}`)}
	if got := approvalView(lit).Details; got != approvalDetails(lit) || !strings.Contains(got, "POST /api/test") {
		t.Fatalf("literal cachedDetails mismatch: %q", got)
	}

	// Reload state file containing nil entry, duplicate ID, pending items, and historical items.
	now := time.Now().UTC().Truncate(time.Second)
	raw, err := json.Marshal(approvalFile{
		Version: approvalState.Current,
		Items: []*agentApproval{
			nil,
			{ID: "p1", Method: "POST", Path: "/api/one", Status: approvalPending, Body: json.RawMessage(`{"a":1}`), CreatedAt: now},
			{ID: "p2", Method: "POST", Path: "/api/two", Status: approvalPending, Body: json.RawMessage(`{"b":2}`), CreatedAt: now.Add(time.Second)},
			{ID: "p3", Method: "POST", Path: "/api/three", Status: approvalPending, Body: json.RawMessage(`{"c":3}`), CreatedAt: now.Add(2 * time.Second)},
			{ID: "h1", Method: "DELETE", Path: "/api/old", Status: approvalExecuted, Body: json.RawMessage(`{"old":true}`), CreatedAt: now.Add(-time.Hour)},
			{ID: "p1", Method: "POST", Path: "/api/dup-ignored", Status: approvalExecuted, CreatedAt: now.Add(3 * time.Second)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(raw))

	a.mu.Lock()
	err = a.reloadLocked()
	a.mu.Unlock()
	if err != nil {
		t.Fatalf("reloadLocked: %v", err)
	}

	// Verify first-match byID, eager pending detailsCache, lazy historical detailsCache.
	a.mu.RLock()
	if a.byID["p1"] == nil || a.byID["p1"].Path != "/api/one" {
		t.Fatalf("first-match byID broken: %+v", a.byID["p1"])
	}
	if a.byID["p1"].detailsCache == nil || !a.byID["p1"].detailsCache.ready {
		t.Fatalf("pending item should have eager ready detailsCache")
	}
	if a.byID["h1"].detailsCache == nil || a.byID["h1"].detailsCache.ready {
		t.Fatalf("historical item should have lazy non-ready detailsCache")
	}
	a.mu.RUnlock()

	// Concurrent reads under -race exercise lazy sync.Once initialization and RLock.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				it, err := a.get("h1")
				if err != nil {
					t.Errorf("get(h1): %v", err)
					return
				}
				if approvalView(it).Details != approvalDetails(it) {
					t.Errorf("cached details mismatch for h1")
				}
				if p := a.pending(); len(p) != 3 || p[0].ID != "p1" || p[1].ID != "p2" || p[2].ID != "p3" {
					t.Errorf("pending order mismatch: %+v", p)
				}
				if w := a.inWindow(now.Add(-2*time.Hour), now.Add(time.Hour)); len(w) != 5 {
					t.Errorf("inWindow count = %d, want 5", len(w))
				}
			}
		}()
	}
	wg.Wait()

	// Order-preserving removal from pendingItems on removePendingLocked.
	a.mu.Lock()
	a.removePendingLocked(a.byID["p2"])
	a.mu.Unlock()
	p := a.pending()
	if len(p) != 2 || p[0].ID != "p1" || p[1].ID != "p3" {
		t.Fatalf("pending order after removing middle item: %+v", p)
	}
}

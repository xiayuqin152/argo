package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/userscope"
)

func TestCLIWriteOwnWSRejectsMismatchedScopesEverywhere(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	rootA, rootB := sessionRoot(t, e, "r4-a"), sessionRoot(t, e, "r4-b")
	var a, b wsView
	e.createProject("a", []string{rootA}, &a)
	e.createProject("b", []string{rootB}, &b)
	if err := store.Create(model.Manifest{Version: 1, ID: "scope-run-b", Created: time.Now(), WorkspaceID: b.ID, Profile: model.Profile{Name: "Fake", Engine: "claude"}}); err != nil {
		t.Fatal(err)
	}
	termB, err := e.s.PTY.Create(ptyd.CreateSpec{WS: b.ID, CWD: rootB, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range argocli.JSONRoutes {
		if route.Capability != argocli.WriteOwnWS {
			continue
		}
		t.Run(route.Pattern, func(t *testing.T) {
			method, routePath, _ := strings.Cut(route.Pattern, " ")
			routePath = strings.NewReplacer("{id}", "resource", "{name}", "resource", "{linkId}", "resource", "{run}", "scope-run-b", "{consult}", "resource", "{reply}", "resource").Replace(routePath)
			body := json.RawMessage(`{"ws":"` + b.ID + `","workspace":"` + b.ID + `","target":{"ws":"` + b.ID + `"}}`)
			r := httptest.NewRequest(method, "http://example"+routePath+"?ws="+a.ID, nil)
			r.SetPathValue("run", "scope-run-b")
			r.SetPathValue("consult", "resource")
			r.SetPathValue("reply", "resource")
			r.SetPathValue("linkId", "resource")
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/workspaces/"):
				r.SetPathValue("id", b.ID)
			case strings.HasPrefix(r.URL.Path, "/api/terminals/"):
				r.SetPathValue("id", termB.ID)
			default:
				r.SetPathValue("id", "resource")
			}
			got, err := e.s.cliTargetWorkspace(r, body, "")
			if err == nil || got == a.ID {
				t.Fatalf("query/body mismatch accepted: workspace=%q err=%v", got, err)
			}
		})
	}
	caller := cliCaller{Run: "agent-a", Workspace: a.ID, Agent: true}
	before, err := e.s.PTY.List()
	if err != nil {
		t.Fatal(err)
	}
	response := agentCLI(t, e, caller, "POST", "/api/terminals?ws="+a.ID, map[string]any{"ws": b.ID, "cwd": rootB, "command": []string{"sleep", "30"}})
	if response.Status != http.StatusForbidden {
		t.Fatalf("query/body mismatch reached createTerminal: %d %s", response.Status, response.Body)
	}
	after, err := e.s.PTY.List()
	if err != nil || len(after) != len(before) {
		t.Fatalf("mismatch created a terminal: %v, before=%d after=%d", err, len(before), len(after))
	}
	response = agentCLI(t, e, caller, "POST", "/api/agents?ws="+a.ID, map[string]any{"ws": b.ID, "cwd": rootB, "profile": "no-such-profile"})
	if response.Status != http.StatusForbidden {
		t.Fatalf("query/body mismatch reached createAgent: %d %s", response.Status, response.Body)
	}
}

func TestApprovalDetailsCoverEverySensitiveRouteAndRedact(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	caller := cliCaller{Run: "agent-x", Workspace: "ws", Agent: true}
	const marker = "MARKER-ATTACKER-VALUE"
	for _, route := range argocli.JSONRoutes {
		if route.Capability != argocli.WriteGlobal && route.Capability != argocli.Destructive {
			continue
		}
		t.Run(route.Pattern, func(t *testing.T) {
			method, routePath, _ := strings.Cut(route.Pattern, " ")
			routePath = strings.NewReplacer("{id}", "x1", "{name}", "x1", "{linkId}", "x1", "{run}", "x1").Replace(routePath)
			body, _ := json.Marshal(map[string]any{"value": marker, "url": marker, "prompt": marker, "command": marker, "roots": []string{marker}})
			item, err := e.s.approvals.create(t.Context(), argocli.Request{Method: method, Path: routePath + "?q=" + marker, Body: body}, route, caller)
			if err != nil {
				t.Fatal(err)
			}
			view := approvalView(item)
			if !strings.Contains(view.Details, marker) {
				t.Fatalf("approval omits stored parameters: %+v", view)
			}
		})
	}
	const password = "SECRET-PASSWORD"
	const token = "SECRET-TOKEN"
	body, _ := json.Marshal(map[string]any{"url": "https://user:" + password + "@example.test/hook?token=" + token, "password": password, "note": "APPROVAL-MARKER", "long": strings.Repeat("x", 3000)})
	route, _ := argocli.LookupRoute("PUT /api/network/proxy")
	item, err := e.s.approvals.create(t.Context(), argocli.Request{Method: "PUT", Path: "/api/network/proxy?token=" + token + "&q=APPROVAL-MARKER", Body: body}, route, caller)
	if err != nil {
		t.Fatal(err)
	}
	details := approvalView(item).Details
	if strings.Contains(details, password) || strings.Contains(details, token) {
		t.Fatalf("approval leaked credentials: %s", details)
	}
	if !strings.Contains(details, "APPROVAL-MARKER") || !strings.Contains(details, "***") {
		t.Fatalf("redacted approval lost ordinary fields or mask: %s", details)
	}
	if got := len([]rune(details)); got > approvalDetailsLimit {
		t.Fatalf("approval details length = %d", got)
	}
}

func TestControlGateKeepsAgentIdentityAfterReparent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	me := os.Getpid()
	m := model.Manifest{Version: 1, ID: "lead", Created: time.Now().UTC(), CWD: e.home, Profile: model.Profile{Engine: "claude", Command: "claude", Name: "CC"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("lead", "runtime.json", model.Runtime{PID: me, ProcessStart: providers.ProcessStart(me), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	agentTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "ws-agent", CWD: e.home, Command: []string{"/bin/cat"}, Agent: []byte(`{"run":"lead"}`)})
	if err != nil {
		t.Fatal(err)
	}
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "ws-user", CWD: e.home, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(e.home, "orphan.pid")
	if out, err := exec.Command("sh", "-c", "(sleep 61 </dev/null >/dev/null 2>&1 & echo $! > "+pidFile+")").CombinedOutput(); err != nil {
		t.Fatalf("spawn: %v %s", err, out)
	}
	orphan := 0
	for i := 0; i < 50 && orphan == 0; i++ {
		b, _ := os.ReadFile(pidFile)
		orphan, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		time.Sleep(20 * time.Millisecond)
	}
	if orphan == 0 {
		t.Fatal("no orphan pid")
	}
	t.Cleanup(func() { _ = exec.Command("kill", strconv.Itoa(orphan)).Run() })
	time.Sleep(100 * time.Millisecond)
	if info, _ := procid.Stat(orphan); info.PPID == me {
		t.Skip("the wrapper is a subreaper and still owns the orphan")
	}
	realMembers := scopeMembers
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == orphan {
			return userscope.TerminalUnit(agentTerm.ID), []int{orphan}, nil
		}
		return "", nil, errors.New("no cgroup")
	}
	t.Cleanup(func() { scopeMembers = realMembers })
	for _, req := range []control.Request{{Method: "cli.request"}, {Method: "cli.request", Run: "lead"}} {
		if err := e.s.ControlGate(orphan, &req); err != nil || req.Run != "lead" || req.Terminal != agentTerm.ID || !req.Agent {
			t.Fatalf("reparented Agent identity was lost: %+v, %v", req, err)
		}
	}

	plain := exec.Command("sleep", "60")
	if err := plain.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { plain.Process.Kill(); plain.Wait() })
	scopeMembers = func(pid int) (string, []int, error) {
		switch pid {
		case plain.Process.Pid:
			return userscope.TerminalUnit(plainTerm.ID), []int{pid}, nil
		case orphan:
			return "argo-runner-fixture.scope", []int{pid}, nil
		default:
			return "", nil, errors.New("no cgroup")
		}
	}
	userCall := control.Request{Method: "cli.request"}
	if err := e.s.ControlGate(plain.Process.Pid, &userCall); err != nil || userCall.Agent || userCall.Run != "" || userCall.Terminal != plainTerm.ID {
		t.Fatalf("ordinary user terminal became Agent: %+v, %v", userCall, err)
	}
	runnerCall := control.Request{Method: "cli.request"}
	if err := e.s.ControlGate(orphan, &runnerCall); control.ExitCode(err) != control.CodeFailed || !runnerCall.Agent {
		t.Fatalf("unresolved runner scope cli.request = (%+v, %v), want CodeFailed Agent=true", runnerCall, err)
	}
}

func TestApprovalDecisionRequiresBrowserSession(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	caller := cliCaller{Run: "agent-x", Workspace: "ws", Agent: true}
	response := agentCLI(t, e, caller, "PUT", "/api/network/proxy", map[string]string{"mode": "off"})
	if response.Status != http.StatusAccepted {
		t.Fatalf("not held for approval: %d %s", response.Status, response.Body)
	}
	var pending struct{ ID string }
	decodeAgentResponse(t, response, &pending)
	w := e.do("POST", "/api/agent-approvals/"+pending.ID+"/approve", nil, bearer, origin("http://"+e.host), host(e.host))
	if w.Code != http.StatusForbidden || len(e.s.approvals.pending()) != 1 {
		t.Fatalf("Bearer-only approval = %d %s", w.Code, w.Body)
	}
	// The existing Bearer trust model for ordinary write routes is unchanged:
	// this capability gate is specifically the argo-cli channel.
	direct := e.do("PUT", "/api/network/proxy", map[string]string{"mode": "off"}, bearer, origin("http://"+e.host), host(e.host))
	if direct.Code != http.StatusOK {
		t.Fatalf("ordinary Bearer write model changed unexpectedly: %d %s", direct.Code, direct.Body)
	}
	approved := e.do("POST", "/api/agent-approvals/"+pending.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	if approved.Code != http.StatusOK {
		t.Fatalf("browser-session approval = %d %s", approved.Code, approved.Body)
	}
	item, err := e.s.approvals.get(pending.ID)
	if err != nil || item.Status != approvalExecuted {
		t.Fatalf("browser decision did not execute: %+v, %v", item, err)
	}
	response = agentCLI(t, e, caller, "PUT", "/api/network/proxy", map[string]string{"mode": "off"})
	decodeAgentResponse(t, response, &pending)
	w = e.do("POST", "/api/agent-approvals/"+pending.ID+"/reject", nil, bearer, origin("http://"+e.host), host(e.host))
	if w.Code != http.StatusForbidden {
		t.Fatalf("Bearer-only rejection = %d %s", w.Code, w.Body)
	}
	rejected := e.do("POST", "/api/agent-approvals/"+pending.ID+"/reject", nil, e.pageCookie(), origin("http://"+e.host))
	if rejected.Code != http.StatusOK {
		t.Fatalf("browser-session rejection = %d %s", rejected.Code, rejected.Body)
	}
}

func TestAgentScopeFailClosedStillUsesApprovals(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	realMembers := scopeMembers
	scopeMembers = func(int) (string, []int, error) { return "argo-runner-detached.scope", []int{os.Getpid()}, nil }
	t.Cleanup(func() { scopeMembers = realMembers })
	req := control.Request{Method: "cli.request"}
	if err := e.s.ControlGate(os.Getpid(), &req); control.ExitCode(err) != control.CodeFailed || !req.Agent {
		t.Fatalf("unresolved runner scope cli.request = (%+v, %v), want CodeFailed Agent=true", req, err)
	}
	caller := cliCaller{Run: req.Run, Terminal: req.Terminal, Agent: req.Run != "" || req.Agent}
	e.s.Handler()
	response, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "PUT", Path: "/api/network/proxy", Body: json.RawMessage(`{"mode":"off"}`)}, caller)
	if err != nil || response.Status != http.StatusAccepted || len(e.s.approvals.pending()) != 1 {
		t.Fatalf("detached runner must create approval: %+v %v", response, err)
	}
	var receipt struct{ ID, Message, FeedbackError string }
	decodeAgentResponse(t, response, &receipt)
	if receipt.FeedbackError == "" || !strings.Contains(receipt.Message, "不自动回传") || !strings.Contains(receipt.Message, "审批卡片") {
		t.Fatalf("detached caller needs no-feedback/result guidance: %+v", receipt)
	}
	w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/reject", nil, e.pageCookie(), origin("http://"+e.host))
	if w.Code != http.StatusOK {
		t.Fatalf("unbound approval decision failed: %d %s", w.Code, w.Body)
	}
	item, err := e.s.approvals.get(receipt.ID)
	e.s.wakes.mu.Lock()
	wakeCount := len(e.s.wakes.items)
	e.s.wakes.mu.Unlock()
	if err != nil || item.FeedbackError == "" || item.Status != approvalRejected || item.Origin.Valid() || wakeCount != 0 {
		t.Fatalf("detached feedback must never address a current terminal: %+v %v", item, err)
	}
	if r := agentCLI(t, e, caller, "GET", "/api/agent-approvals/"+receipt.ID, nil); r.Status != http.StatusForbidden {
		t.Fatalf("detached caller must keep the existing read ownership boundary: %d %s", r.Status, r.Body)
	}
}

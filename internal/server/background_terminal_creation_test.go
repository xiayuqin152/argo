package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/userscope"
)

// All terminals below belong to newEnv's private PTY daemon. No real page,
// browser, user terminal or model process is contacted.
func TestBackgroundTaskTerminalIdentityAndCreation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	root := sessionRoot(t, e, "shared-root")
	first := e.workspace(root)
	ws, err := e.s.WS.Get(first)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.s.WS.Create("task-team", ws.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(model.Manifest{Version: 1, ID: "task-lead", Created: time.Now(), CWD: root, WorkspaceID: second.ID}); err != nil {
		t.Fatal(err)
	}
	meta := providers.TaskMeta{ID: "private-worker", Run: "task-lead", ProtocolVersion: providers.TaskProtocolVersion,
		Engine: "codex", CLI: "codex", Autonomy: providers.AutonomyFull, Status: providers.TaskRunning,
		PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Workdir: root, Created: time.Now()}
	protocolTaskFixture(t, meta, "")
	peer := readTerm(t, e, second.ID, "echo task-peer-output; exec sleep 60")
	foreign := readTerm(t, e, first, "echo foreign-workspace-output; exec sleep 60")
	readUntil(t, e, control.Request{TaskRun: meta.Run}, TerminalReadParams{ID: peer}, "task-peer-output")

	c := control.NewServer()
	c.SetGate(e.s.ControlGate)
	e.s.RegisterCLIControl(c)
	e.s.RegisterTerminalReadControl(c)
	for _, method := range []string{"ui.terminal.new", "ui.terminal.split"} {
		c.Handle(method, func(context.Context, control.Request) (any, error) {
			t.Error("background create reached the UI handler")
			return nil, nil
		})
	}
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	assertCount := func() {
		t.Helper()
		terms, err := e.s.PTY.List()
		if err != nil || len(terms) != 2 {
			t.Fatalf("background operation created a terminal: %+v %v", terms, err)
		}
	}
	for range 3 { // Repeated calls, including a fresh socket per call.
		var current struct{ Run, Terminal, Task, Workspace string }
		if err := control.Call(ctx, "cli.context", nil, &current); err != nil || current.Task != meta.ID || current.Workspace != second.ID || current.Run != "" || current.Terminal != "" {
			t.Fatalf("task must bind its recorded team, not the first shared root or lead identity: %+v %v", current, err)
		}
		var output TerminalReadText
		if err := control.Call(ctx, "terminal.read", TerminalReadParams{ID: peer}, &output); err != nil || !strings.Contains(output.Text, "task-peer-output") {
			t.Fatalf("task could not read its existing peer: %+v %v", output, err)
		}
		if err := control.Call(ctx, "terminal.read", TerminalReadParams{ID: foreign}, &output); !strings.Contains(refusalOf(err), "拒绝访问") {
			t.Fatalf("shared cwd granted another workspace's terminal: %v", err)
		}
		for _, target := range []string{second.ID, first} {
			body, _ := json.Marshal(terminalRequest{WS: target, CWD: root, Command: []string{"/bin/sh"}})
			var response argocli.Response
			err := control.Call(ctx, "cli.request", argocli.Request{Method: "POST", Path: "/api/terminals", Body: body}, &response)
			if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "原生 shell") || !strings.Contains(err.Error(), "task check") {
				t.Fatalf("task create must explain how to continue: %+v %v", response, err)
			}
		}
		for _, method := range []string{"ui.terminal.new", "ui.terminal.split"} {
			if err := control.Call(ctx, method, map[string]string{"cwd": root, "id": peer}, nil); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "自动新建终端标签") {
				t.Fatalf("alternate creation path admitted %s: %v", method, err)
			}
		}
		assertCount()
	}
	// The same request may carry the verified enclosing Agent identity. Task
	// ownership still wins before either an approval or UI dispatch can occur.
	if err := store.Create(model.Manifest{Version: 1, ID: "outer-lead", CWD: root, WorkspaceID: first, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("outer-lead", "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: meta.ProcessStart}); err != nil {
		t.Fatal(err)
	}
	realMembers := scopeMembers
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == os.Getpid() {
			return userscope.TerminalUnit(foreign), []int{pid}, nil
		}
		return realMembers(pid)
	}
	t.Cleanup(func() { scopeMembers = realMembers })
	t.Setenv("LOOM_RUN_ID", "outer-lead")
	t.Setenv("LOOM_TERMINAL_ID", foreign)
	var taskContext struct{ Run, Terminal, Task, Workspace string }
	if err := control.Call(ctx, "cli.context", nil, &taskContext); err != nil || taskContext.Run != "" || taskContext.Terminal != "" || taskContext.Task != meta.ID || taskContext.Workspace != second.ID {
		t.Fatalf("verified outer claims overrode task scope: %+v %v", taskContext, err)
	}
	for _, method := range []string{"ui.terminal.new", "ui.terminal.split"} {
		if err := control.Call(ctx, method, map[string]string{"cwd": root, "id": peer, "direction": "right"}, nil); err == nil || !strings.Contains(err.Error(), "自动新建终端标签") {
			t.Fatalf("task borrowed its verified outer run for UI creation: %v", err)
		}
	}
	body, _ := json.Marshal(terminalRequest{WS: second.ID, SourceTerminal: peer, SplitDirection: "right"})
	if err := control.Call(ctx, "cli.request", argocli.Request{Method: "POST", Path: "/api/terminals", Body: body}, nil); err == nil || !strings.Contains(err.Error(), "后台任务不能新建") {
		t.Fatalf("task with an outer run submitted split approval: %v", err)
	}
	if len(e.s.approvals.pending()) != 0 {
		t.Fatal("task creation opened an approval")
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	scopeMembers = realMembers
	assertCount()
	// An environment claim for another full task cannot move the workspace.
	claim := meta
	claim.ID, claim.Run, claim.PID, claim.ProcessStart = "claimed-worker", "another-team", 0, ""
	protocolTaskFixture(t, claim, "")
	t.Setenv("LOOM_TASK_ID", claim.ID)
	var trusted struct{ Task, Workspace string }
	if err := control.Call(ctx, "cli.context", nil, &trusted); err != nil || trusted.Task != meta.ID || trusted.Workspace != second.ID {
		t.Fatalf("environment claim replaced the kernel-backed task: %+v %v", trusted, err)
	}
	// A recorded task without a team, or an ended task retaining its claim,
	// must not fall through to external-session/cwd workspace inference.
	for _, status := range []string{providers.TaskRunning, providers.TaskFailed} {
		meta.Run, meta.Status = "", status
		protocolTaskFixture(t, meta, "")
		t.Setenv("LOOM_TASK_ID", meta.ID)
		var current map[string]any
		if err := control.Call(ctx, "cli.context", nil, &current); err != nil || current["workspace"] != nil || current["external"] != nil {
			t.Fatalf("unbound task inferred a workspace: %+v %v", current, err)
		}
		body, _ := json.Marshal(terminalRequest{WS: first, CWD: root})
		if err := control.Call(ctx, "cli.request", argocli.Request{Method: "POST", Path: "/api/terminals", Body: body}, nil); err == nil || !strings.Contains(err.Error(), "后台任务不能新建") {
			t.Fatalf("unbound/failed task created a terminal: %v", err)
		}
		assertCount()
	}
}

func TestTerminalCreateUIKeepsUserAndAgentSeparate(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "user-vs-agent")
	ws := e.workspace(root)
	run := "ui-terminal-lead"
	if err := store.Create(model.Manifest{Version: 1, ID: run, CWD: root, WorkspaceID: ws, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(run, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	user := readTerm(t, e, ws, "exec sleep 60")
	info, err := e.s.PTY.Get(user)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"ui.terminal.new", "ui.terminal.split"} {
		request := control.Request{Method: method}
		if err := e.s.ControlGate(os.Getpid(), &request); err != nil || !request.Agent || request.Run != run {
			t.Fatalf("Agent UI create must reach the creation-approval adapter: %+v %v", request, err)
		}
		request = control.Request{Method: method, Terminal: user}
		// The private user shell is a child of this test process. Its proven
		// plain-terminal identity must win over the outer fixture Agent.
		if err := e.s.ControlGate(info.PID, &request); err != nil || request.Agent || request.Run != "" || request.Terminal != user {
			t.Fatalf("user's own UI create was changed: %+v %v", request, err)
		}
	}
}

func TestAgentTerminalCreationWaitsForUser(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "interactive")
	ws := e.workspace(root)
	caller := cliCaller{Run: "interactive-lead", Workspace: ws, Agent: true}
	body := map[string]any{"ws": ws, "cwd": root, "title": "requested shell", "command": []string{"/bin/cat"}}
	assertCount := func(want int) {
		t.Helper()
		var terms []terminalView
		e.api("GET", "/api/terminals?ws="+ws, nil, &terms)
		if len(terms) != want {
			t.Fatalf("visible list = %+v, want %d", terms, want)
		}
	}
	var pending argocli.Response
	for range 3 {
		pending = agentCLI(t, e, caller, "POST", "/api/terminals", body)
		if pending.Status != http.StatusAccepted {
			t.Fatalf("Agent created a tab before approval: %+v", pending)
		}
		assertCount(0)
	}
	// Reloading the persisted approval state does not execute pending work.
	reloaded, err := openAgentApprovals(e.s)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.untext()
	assertCount(0)
	approved := approveAgentResponse(t, e, pending)
	var created terminalView
	if json.Unmarshal(approved.Result, &created) != nil || created.ID == "" || created.WS != ws || !created.Alive {
		t.Fatalf("user-approved terminal: %+v %s", created, approved.Result)
	}
	assertCount(1)
	if response := e.do("POST", "/api/agent-approvals/"+approved.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host)); response.Code < 400 {
		t.Fatalf("repeated approval executed twice: %d %s", response.Code, response.Body)
	}
	assertCount(1)
	// A failed approved start leaves no extra terminal for reconnect to find.
	bad := agentCLI(t, e, caller, "POST", "/api/terminals", map[string]any{"ws": ws, "cwd": filepath.Join(root, "missing")})
	var id struct{ ID string }
	decodeAgentResponse(t, bad, &id)
	w := e.do("POST", "/api/agent-approvals/"+id.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	var failed agentApprovalView
	if json.Unmarshal(w.Body.Bytes(), &failed) != nil || failed.Status != approvalFailed {
		t.Fatalf("failed start lost its error: %d %s", w.Code, w.Body)
	}
	assertCount(1)
	// Direct user creation keeps its existing immediate behavior.
	var user terminalView
	e.api("POST", "/api/terminals", body, &user)
	if !user.Alive || user.ID == created.ID {
		t.Fatalf("user's own terminal changed: %+v", user)
	}
	assertCount(2)
	for _, id := range []string{created.ID, user.ID} {
		e.api("DELETE", "/api/terminals/"+id, nil, nil)
	}
	assertCount(0)
}

func TestAgentSplitUsesCreationApproval(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "split-approval")
	ws := e.workspace(root)
	source := readTerm(t, e, ws, "exec sleep 60")
	caller := cliCaller{Run: "split-lead", Workspace: ws, Agent: true}
	body := map[string]string{"ws": ws, "sourceTerminal": source, "splitDirection": "right"}
	dispatches := 0
	var dispatched control.Caller
	e.s.TerminalSplit = func(_ context.Context, caller control.Caller, targetWS, id, direction string) (any, error) {
		dispatches++
		dispatched = caller
		if targetWS != ws || id != source || direction != "right" {
			t.Fatalf("approved split changed: %q %q %q", targetWS, id, direction)
		}
		created, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}})
		return map[string]string{"terminal": created.ID}, err
	}
	assertState := func(calls, count int) {
		t.Helper()
		terms, err := e.s.PTY.List()
		if err != nil || dispatches != calls || len(terms) != count {
			t.Fatalf("split dispatches=%d terminals=%+v error=%v, want %d/%d", dispatches, terms, err, calls, count)
		}
	}
	var pending argocli.Response
	for range 2 {
		pending = agentCLI(t, e, caller, "POST", "/api/terminals", body)
		if pending.Status != http.StatusAccepted {
			t.Fatalf("split bypassed creation approval: %+v", pending)
		}
		assertState(0, 1)
	}
	approved := approveAgentResponse(t, e, pending)
	if dispatched.Run != caller.Run || dispatched.Terminal != "" {
		t.Fatalf("approved split lost its original caller: %+v", dispatched)
	}
	assertState(1, 2)
	if w := e.do("POST", "/api/agent-approvals/"+approved.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host)); w.Code < 400 {
		t.Fatalf("repeat approval executed split: %d %s", w.Code, w.Body)
	}
	assertState(1, 2)
	// A user call dispatches the same split immediately without an approval.
	e.api("POST", "/api/terminals", body, nil)
	if dispatched.Run != "" || dispatched.Terminal != "" {
		t.Fatalf("user split inherited an Agent: %+v", dispatched)
	}
	assertState(2, 3)
	other := e.workspace(sessionRoot(t, e, "split-other"))
	foreign := readTerm(t, e, other, "exec sleep 60")
	body["sourceTerminal"] = foreign
	if response := agentCLI(t, e, caller, "POST", "/api/terminals", body); response.Status != http.StatusForbidden {
		t.Fatalf("cross-workspace split reached approval or UI: %+v", response)
	}
	assertState(2, 4)
	// Disconnect/failure after approval records failure and creates no shell.
	body["sourceTerminal"] = source
	e.s.TerminalSplit = func(context.Context, control.Caller, string, string, string) (any, error) {
		return nil, control.Disconnected("终端拆分")
	}
	pending = agentCLI(t, e, caller, "POST", "/api/terminals", body)
	var receipt struct{ ID string }
	decodeAgentResponse(t, pending, &receipt)
	w := e.do("POST", "/api/agent-approvals/"+receipt.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	var failed agentApprovalView
	if json.Unmarshal(w.Body.Bytes(), &failed) != nil || failed.Status != approvalFailed {
		t.Fatalf("disconnected split lost failure: %d %s", w.Code, w.Body)
	}
	assertState(2, 4)
}

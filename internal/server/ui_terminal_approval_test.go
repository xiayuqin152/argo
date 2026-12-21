package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/events"
	"loom/internal/uibus"
)

type terminalEventSink chan []byte

func (s terminalEventSink) Send(data []byte) bool {
	select {
	case s <- data:
		return true
	default:
		return false
	}
}
func (terminalEventSink) End(string, string) {}

// The page is only a private event sink. The simulated consumer creates shells
// in newEnv's private daemon; no UI, browser or model process is started.
func TestMainAgentUITerminalApproval(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, action := range []string{"new", "split"} {
		t.Run(action, func(t *testing.T) {
			e := newEnv(t)
			root := sessionRoot(t, e, "ui-create")
			ws := e.workspace(root)
			run := "ui-creation-lead"
			if err := store.Create(model.Manifest{Version: 1, ID: run, CWD: root, WorkspaceID: ws, Created: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(run, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid())}); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOOM_RUN_ID", run)
			t.Setenv("LOOM_TERMINAL_ID", "")
			t.Setenv("LOOM_TASK_ID", "")
			bus := uibus.New(e.s.WS)
			bus.Timeout = 10 * time.Second
			bus.TerminalWS = func(id string) (string, error) {
				info, err := e.s.PTY.Get(id)
				return info.WS, err
			}
			bus.TerminalApproval = e.s.ApproveUITerminal
			e.s.TerminalNew = bus.NewTerminal
			e.s.TerminalSplit = bus.SplitTerminal
			bus.Register(e.s.apiMux)
			page := make(terminalEventSink, 16)
			sub, err := bus.Open(events.Request{WS: ws}, page)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sub.Close)
			<-page // hello
			c := control.NewServer()
			c.SetGate(e.s.ControlGate)
			bus.RegisterControl(c)
			e.s.RegisterCLIControl(c)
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
			baseline := 0
			params := any(uibus.TerminalParams{Cwd: root, Title: "requested UI shell", Focus: true})
			var source string
			if action == "split" {
				source = readTerm(t, e, ws, "exec sleep 60")
				params = uibus.TerminalEditParams{ID: source, Direction: "down"}
				baseline = 1
			}
			assertState := func(count int) {
				t.Helper()
				terms, err := e.s.PTY.List()
				if err != nil || len(terms) != count || len(page) != 0 {
					t.Fatalf("unexpected creation: terminals=%+v events=%d error=%v, want %d/0", terms, len(page), err, count)
				}
			}
			type receipt struct {
				Pending                bool
				ID, Status, StatusURL  string
				Message, FeedbackError string
			}
			request := func() receipt {
				t.Helper()
				var pending receipt
				if err := control.Call(ctx, "ui.terminal."+action, params, &pending); err != nil || !pending.Pending || pending.ID == "" || pending.Status != approvalPending || pending.StatusURL != "/api/agent-approvals/"+pending.ID || pending.Message == "" {
					t.Fatalf("main Agent UI %s must return creation approval: %+v %v", action, pending, err)
				}
				item, err := e.s.approvals.get(pending.ID)
				if err != nil || item.Pattern != "POST /api/terminals" || item.Workspace != ws || item.Run != run {
					t.Fatalf("UI request did not reuse terminal creation approval: %+v %v", item, err)
				}
				return pending
			}
			// Invalid inputs and an unavailable approval adapter retain errors;
			// neither may fall through to an ordinary raw UI event.
			invalid := any(uibus.TerminalParams{Cwd: root, Title: strings.Repeat("x", 201)})
			if action == "split" {
				invalid = uibus.TerminalEditParams{ID: source, Direction: "invalid"}
			}
			if err := control.Call(ctx, "ui.terminal."+action, invalid, nil); control.ExitCode(err) != control.CodeUsage {
				t.Fatalf("invalid UI input lost its usage error: %v", err)
			}
			bus.TerminalApproval = nil
			if err := control.Call(ctx, "ui.terminal."+action, params, nil); err == nil || !strings.Contains(err.Error(), "审批不可用") {
				t.Fatalf("unavailable approval adapter admitted raw UI: %v", err)
			}
			bus.TerminalApproval = e.s.ApproveUITerminal
			if len(e.s.approvals.pending()) != 0 {
				t.Fatal("invalid/failed UI input opened an approval")
			}
			assertState(baseline)
			pending := request()
			second := request() // Fresh socket and repeated request do not dispatch.
			assertState(baseline)
			w := e.do("POST", second.StatusURL+"/reject", nil, e.pageCookie(), origin("http://"+e.host))
			var rejected agentApprovalView
			if json.Unmarshal(w.Body.Bytes(), &rejected) != nil || rejected.Status != approvalRejected {
				t.Fatalf("rejection lost: %d %s", w.Code, w.Body)
			}
			assertState(baseline)

			// Approving delivers exactly one original UI event. The fixture
			// consumer creates one private shell and acknowledges that result.
			decided := make(chan *httptest.ResponseRecorder, 1)
			pageCookie := e.pageCookie()
			go func() {
				decided <- e.do("POST", pending.StatusURL+"/approve", nil, pageCookie, origin("http://"+e.host))
			}()
			var ev uibus.Event
			select {
			case raw := <-page:
				if json.Unmarshal(raw, &ev) != nil || ev.Op != "terminal."+action || ev.WS != ws || ev.Run != run {
					t.Fatalf("approved UI event changed: %s", raw)
				}
			case <-ctx.Done():
				t.Fatal("approved UI event missing")
			}
			if action == "new" && (ev.Cwd != root || ev.Title != "requested UI shell" || !ev.Focus) || action == "split" && (ev.TargetTerminal != source || ev.Direction != "down") {
				t.Fatalf("UI arguments changed: %+v", ev)
			}
			var created terminalView
			e.api("POST", "/api/terminals", terminalRequest{WS: ws, CWD: root, Command: []string{"/bin/cat"}}, &created)
			e.api("POST", "/api/ui/ack", uibus.Ack{ID: ev.ID, OK: true, Result: json.RawMessage(`{"terminal":"` + created.ID + `"}`)}, nil)
			select {
			case w = <-decided:
			case <-ctx.Done():
				t.Fatal("approval did not finish")
			}
			var approved agentApprovalView
			if json.Unmarshal(w.Body.Bytes(), &approved) != nil || approved.Status != approvalExecuted || !strings.Contains(string(approved.Result), created.ID) {
				t.Fatalf("UI result not recorded: %d %s", w.Code, w.Body)
			}
			assertState(baseline + 1)
			if w := e.do("POST", pending.StatusURL+"/approve", nil, pageCookie, origin("http://"+e.host)); w.Code < 400 {
				t.Fatalf("repeat approval accepted: %d %s", w.Code, w.Body)
			}
			assertState(baseline + 1)
			if w := e.do("POST", second.StatusURL+"/approve", nil, pageCookie, origin("http://"+e.host)); w.Code < 400 {
				t.Fatalf("rejected approval executed: %d %s", w.Code, w.Body)
			}
			assertState(baseline + 1)

			// Disconnect after dispatch, before the consumer creates a shell.
			pending = request()
			go func() {
				decided <- e.do("POST", pending.StatusURL+"/approve", nil, pageCookie, origin("http://"+e.host))
			}()
			select {
			case <-page:
			case <-ctx.Done():
				t.Fatal("in-flight split/new event missing")
			}
			sub.Close()
			select {
			case w = <-decided:
			case <-ctx.Done():
				t.Fatal("disconnected approval did not finish")
			}
			var failed agentApprovalView
			if json.Unmarshal(w.Body.Bytes(), &failed) != nil || failed.Status != approvalFailed || len(failed.Result) == 0 {
				t.Fatalf("in-flight disconnect not recorded: %d %s", w.Code, w.Body)
			}
			assertState(baseline + 1)

			pending = request() // A later request still requires a new approval.
			w = e.do("POST", pending.StatusURL+"/approve", nil, pageCookie, origin("http://"+e.host))
			if json.Unmarshal(w.Body.Bytes(), &failed) != nil || failed.Status != approvalFailed || !strings.Contains(string(failed.Result), "未连接") {
				t.Fatalf("disconnected UI result not recorded: %d %s", w.Code, w.Body)
			}
			assertState(baseline + 1)
		})
	}
}

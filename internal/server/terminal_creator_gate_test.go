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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/redact"
	"loom/internal/testisolate"
	"loom/internal/uibus"
	"loom/internal/userscope"
	"loom/internal/workspace"
)

// Reuse the reviewed metadata-only transport pattern. Create returns a JSON
// stand-in through a bounded channel; no PTY, shell, page or daemon is started.
func creatorGatePTY(t *testing.T, terms []ptyd.Info) (*ptyd.Client, <-chan ptyd.CreateSpec, *atomic.Int32) {
	t.Helper()
	socket := fmt.Sprintf("@creator-gate-%d", os.Getpid())
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	created := make(chan ptyd.CreateSpec, 4)
	var writes atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				if _, _, err := ptyd.ReadFrame(conn); err != nil {
					return
				}
				if err := ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version}); err != nil {
					return
				}
				_, raw, err := ptyd.ReadFrame(conn)
				var req ptyd.Request
				if err != nil || json.Unmarshal(raw, &req) != nil {
					return
				}
				response := ptyd.Response{OK: true}
				switch req.Op {
				case "list":
					response.Terminals = terms
				case "get":
					response = ptyd.Response{Error: "terminal not found"}
					for _, term := range terms {
						if term.ID == req.ID {
							response = ptyd.Response{OK: true, Terminal: &term}
							break
						}
					}
				case "create":
					writes.Add(1)
					if req.Spec == nil {
						response = ptyd.Response{Error: "missing create spec"}
						break
					}
					select {
					case created <- *req.Spec:
						response.Terminal = &ptyd.Info{ID: "mock-created", WS: req.Spec.WS, CWD: req.Spec.CWD, Alive: true, Creator: req.Spec.Creator}
					default:
						response = ptyd.Response{Error: "unexpected repeated create"}
					}
				default:
					writes.Add(1)
					response = ptyd.Response{Error: "unsupported fixture operation"}
				}
				_ = ptyd.WriteJSON(conn, response)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("creator metadata transport did not exit")
		}
	})
	return &ptyd.Client{Socket: socket}, created, &writes
}

func TestTerminalCreatorGateIntegration(t *testing.T) {
	if isolate(t) {
		return
	}
	testisolate.RequirePrivate(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	oldScope, oldRead := scopeMembers, readTerminalTask
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }
	t.Cleanup(func() { scopeMembers, readTerminalTask = oldScope, oldRead })
	root := t.TempDir()
	workspaces := workspace.OpenAt(filepath.Join(root, "workspaces.json"))
	_, ws, err := workspaces.CreateProject("creator integration", root)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := workspaces.Create("same root, other workspace", ws.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	const run = "creator-integration-main"
	if err := store.Create(model.Manifest{Version: 1, ID: run, Created: time.Now(), CWD: root, WorkspaceID: ws.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(run, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	const sample = "worker password=fixture-only-value"
	snapshot := &ptyd.TerminalCreator{Execution: "historical-execution", Name: sample}
	readTerminalTask = func(string) (providers.TaskMeta, error) {
		return providers.TaskMeta{}, errors.New(sample)
	}
	s := &Server{Token: testToken, WS: workspaces}
	var created <-chan ptyd.CreateSpec
	var writes *atomic.Int32
	s.PTY, created, writes = creatorGatePTY(t, []ptyd.Info{
		{ID: "mock-source", WS: ws.ID, CWD: root, Alive: true, Creator: snapshot},
		{ID: "mock-foreign", WS: foreign.ID, CWD: root, Alive: true, Creator: snapshot},
	})
	s.apiMux = http.NewServeMux()
	s.apiMux.HandleFunc("POST /api/terminals", s.createTerminal)
	s.handlerOnce.Do(func() { s.handler = s.apiMux })
	s.approvals, err = openAgentApprovals(s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.approvals.close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	execute := func(id string) {
		t.Helper()
		item, err := s.approvals.decide(id, true)
		if err != nil {
			t.Fatal(err)
		}
		response, executeErr := s.executeApproval(ctx, item)
		finished, err := s.approvals.finish(item, response, executeErr)
		if err != nil || finished.Status != approvalExecuted || response.Status != http.StatusOK {
			t.Fatalf("approved execution: %+v %v %v", finished, err, executeErr)
		}
		if _, err := s.approvals.decide(id, true); err == nil {
			t.Fatal("duplicate approval executed")
		}
	}
	receiptID := func(raw []byte) string {
		t.Helper()
		var receipt struct {
			Pending bool
			ID      string
		}
		if err := json.Unmarshal(raw, &receipt); err != nil || !receipt.Pending || receipt.ID == "" {
			t.Fatalf("missing pending receipt: %s %v", raw, err)
		}
		return receipt.ID
	}
	for _, action := range []string{"new", "split"} {
		t.Run("main UI "+action, func(t *testing.T) {
			req := control.Request{Method: "ui.terminal." + action, Run: run, Peer: os.Getpid()}
			if err := s.ControlGate(os.Getpid(), &req); err != nil || !req.Agent || req.Task != "" {
				t.Fatalf("main Agent gate: %+v %v", req, err)
			}
			calls := 0
			s.TerminalNew = func(_ context.Context, caller control.Caller, id, cwd, title string, focus bool) (any, error) {
				if action != "new" || caller.Run != run || id != ws.ID || cwd != root || title != "approved title" || !focus {
					t.Error("new lost caller or UI arguments")
				}
				calls++
				return map[string]string{"terminal": "mock-result"}, nil
			}
			s.TerminalSplit = func(_ context.Context, caller control.Caller, targetWS, id, direction string) (any, error) {
				if action != "split" || caller.Run != run || targetWS != ws.ID || id != "mock-source" || direction != "down" {
					t.Error("split lost caller or UI arguments")
				}
				calls++
				return map[string]string{"terminal": "mock-result"}, nil
			}
			ev := uibus.Event{Op: "terminal." + action, WS: ws.ID, Cwd: root, Title: "approved title", Focus: true, TargetTerminal: "mock-source", Direction: "down"}
			value, err := s.ApproveUITerminal(ctx, req, ev)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			id := receiptID(raw)
			if calls != 0 || writes.Load() != 0 {
				t.Fatal("UI or PTY ran before approval")
			}
			execute(id)
			if calls != 1 || writes.Load() != 0 {
				t.Fatalf("approved UI calls=%d, PTY writes=%d", calls, writes.Load())
			}
		})
	}
	t.Run("ordinary approval preserves creator", func(t *testing.T) {
		req := control.Request{Method: "cli.request", Run: run, Peer: os.Getpid()}
		if err := s.ControlGate(os.Getpid(), &req); err != nil {
			t.Fatal(err)
		}
		caller, err := s.resolveCLICaller(ctx, req, false)
		if err != nil {
			t.Fatal(err)
		}
		// A trusted context snapshot exercises provenance transport, separately
		// from the real task gate below. Request JSON cannot set this field.
		caller.Creator = snapshot
		raw, _ := json.Marshal(terminalRequest{WS: ws.ID, CWD: root})
		response, err := s.cliRequest(ctx, s.apiMux, argocli.Request{Method: "POST", Path: "/api/terminals", Body: raw}, caller)
		if err != nil || response.Status != http.StatusAccepted || writes.Load() != 0 {
			t.Fatalf("ordinary create must wait for approval: %+v %v", response, err)
		}
		id := receiptID(response.Body)
		// Round-trip the pending snapshot through the actual private state file.
		s.approvals.close()
		s.approvals, err = openAgentApprovals(s)
		if err != nil {
			t.Fatal(err)
		}
		execute(id)
		spec := <-created
		if writes.Load() != 1 || spec.Creator == nil || *spec.Creator != *snapshot || spec.WS != ws.ID {
			t.Fatalf("approved create lost provenance or scope: %+v writes=%d", spec, writes.Load())
		}
	})
	t.Run("user remains immediate", func(t *testing.T) {
		raw, _ := json.Marshal(terminalRequest{WS: ws.ID, CWD: root})
		w := httptest.NewRecorder()
		s.createTerminal(w, httptest.NewRequest("POST", "/api/terminals", strings.NewReader(string(raw))))
		if w.Code != http.StatusOK {
			t.Fatalf("user create: %d %s", w.Code, w.Body.String())
		}
		if spec := <-created; spec.Creator != nil || writes.Load() != 2 || len(s.approvals.pending()) != 0 {
			t.Fatalf("user acquired creator or pending approval: %+v", spec)
		}
		scopeMembers = func(int) (string, []int, error) { return userscope.TerminalUnit("mock-source"), nil, nil }
		defer func() { scopeMembers = func(int) (string, []int, error) { return "", nil, nil } }()
		for _, action := range []string{"new", "split"} {
			req := control.Request{Method: "ui.terminal." + action, Terminal: "mock-source", Peer: os.Getpid()}
			if err := s.ControlGate(os.Getpid(), &req); err != nil || req.Agent || req.Run != "" {
				t.Fatalf("creator changed plain user's UI gate: %+v %v", req, err)
			}
		}
	})
	t.Run("task reads creator but cannot create", func(t *testing.T) {
		meta := providers.TaskMeta{ID: "integration-background", Run: run, PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Status: providers.TaskRunning, Autonomy: providers.AutonomyFull}
		putTaskMeta(t, meta)
		for _, action := range []string{"new", "split"} {
			req := control.Request{Method: "ui.terminal." + action, Run: run, Peer: os.Getpid()}
			if err := s.ControlGate(os.Getpid(), &req); err == nil || control.ExitCode(err) != control.CodeFailed || req.Task != meta.ID || req.Run != "" {
				t.Fatalf("task UI bypassed gate: %+v %v", req, err)
			}
		}
		req := control.Request{Method: "cli.request", Run: run, Peer: os.Getpid()}
		if err := s.ControlGate(os.Getpid(), &req); err != nil || req.Task != meta.ID || req.Run != "" || req.TaskRun != run {
			t.Fatalf("task identity: %+v %v", req, err)
		}
		caller, err := s.resolveCLICaller(ctx, req, false)
		if err != nil || caller.Task != meta.ID || caller.Workspace != ws.ID {
			t.Fatalf("task caller: %+v %v", caller, err)
		}
		for _, creator := range []*ptyd.TerminalCreator{nil, snapshot} {
			caller.Creator = creator
			for _, direction := range []string{"", "right"} {
				raw, _ := json.Marshal(terminalRequest{WS: ws.ID, CWD: root, SourceTerminal: "mock-source", SplitDirection: direction})
				_, err := s.cliRequest(ctx, s.apiMux, argocli.Request{Method: "POST", Path: "/api/terminals", Body: raw}, caller)
				if err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "后台任务不能新建") {
					t.Fatalf("task creator metadata granted creation: %v", err)
				}
			}
		}
		readReq := control.Request{Method: "terminal.list", Run: run, Peer: os.Getpid()}
		if err := s.ControlGate(os.Getpid(), &readReq); err != nil || readReq.TaskRun != run {
			t.Fatalf("task read gate: %+v %v", readReq, err)
		}
		list, err := s.terminalReadList(ctx, readReq)
		if err != nil || len(list.Terminals) != 1 || list.Terminals[0].ID != "mock-source" {
			t.Fatalf("same-root workspace boundary: %+v %v", list, err)
		}
		row := list.Terminals[0]
		masked := model.OneLine(redact.Text(sample))
		if masked == sample || row.Creator == nil || row.Creator.Execution != snapshot.Execution || row.Creator.State != "unknown" || row.Creator.Name != masked || row.Creator.Error != masked || !row.Alive || row.Status != "running" {
			t.Fatalf("creator error/redaction changed terminal state: %+v", row)
		}
		if _, err := s.readableTerminal(ctx, readReq, "mock-foreign"); err == nil {
			t.Fatal("creator granted access to another workspace with the same root")
		}
		if writes.Load() != 2 || len(s.approvals.pending()) != 0 || snapshot.Name != sample {
			t.Fatal("task or creator projection changed resources, approval state or stored snapshot")
		}
	})
	t.Log("main new/split: pending then one UI callback; ordinary approval: persisted creator; user immediate; task create/split/new refused with zero resource delta; same-workspace creator unknown/error redacted; foreign workspace refused")
}

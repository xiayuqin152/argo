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

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestAgentCloneDefaultsDeniedAndStatusWriteExcluded(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ws := e.workspace(sessionRoot(t, e, "clone-gate"))
	caller := cliCaller{Run: "clone-agent", Workspace: ws, Agent: true}
	e.s.Handler()
	clone := argocli.Request{Method: "POST", Path: "/api/repositories/clone"}
	if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, clone, caller); err == nil {
		t.Fatal("Agent entered repository clone instead of the default refusal")
	}
	if len(e.s.approvals.pending()) != 0 {
		t.Fatal("default-denied clone incorrectly created an approval")
	}
	// An external user terminal keeps the existing route: validation, not the
	// Agent default refusal, responds to the missing clone URL.
	user := e.do("POST", "/api/repositories/clone", nil, bearer)
	if user.Code != http.StatusBadRequest {
		t.Fatalf("external user clone was blocked by the Agent rule: %d %s", user.Code, user.Body)
	}
	response := agentCLI(t, e, caller, "POST", "/api/projects/import", map[string]any{"name": "pending-import", "paths": []string{}})
	if response.Status != http.StatusAccepted {
		t.Fatalf("project import did not use write-global approval: %d %s", response.Status, response.Body)
	}
	response = agentCLI(t, e, caller, "GET", "/api/repositories/scan", nil)
	if response.Status != http.StatusBadRequest {
		t.Fatalf("repository scan was not admitted as a read: %d %s", response.Status, response.Body)
	}
	if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "PUT", Path: "/api/workspaces/" + ws + "/status", Body: []byte(`{"status":"completed"}`)}, caller); err == nil {
		t.Fatal("Agent transport admitted a manual workspace-status write")
	}
	response = agentCLI(t, e, caller, "GET", "/api/workspaces", nil)
	if response.Status != http.StatusOK {
		t.Fatalf("workspace status read was not admitted: %d %s", response.Status, response.Body)
	}
	if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "POST", Path: "/api/tasks/task-1/stop", Body: []byte(`{}`)}, caller); err == nil {
		t.Fatal("Agent transport admitted a resource-kill task stop")
	}
}

func TestCLIRegisterCloneGateRefusesUnmanagedAndExternalAgents(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("unmanaged-agent-task-and-human-via-RegisterCLIControl", func(t *testing.T) {
		e := newEnv(t)
		root := sessionRoot(t, e, "clone-gate-register")
		ws := e.workspace(root)
		var term terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
		for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
			t.Setenv(key, "")
		}

		var gateMode string
		c := control.NewServer()
		t.Cleanup(func() { c.Close() })
		c.SetGate(func(peer int, req *control.Request) error {
			switch gateMode {
			case "unmanaged":
				req.Agent = true
				req.Terminal = term.ID
				req.Run = ""
				req.Task = ""
				return nil
			case "detached-agent":
				req.Agent = true
				req.Terminal = ""
				req.Run = ""
				req.Task = ""
				return nil
			case "human":
				return e.s.ControlGate(peer, req)
			default:
				return errors.New("unexpected gate mode")
			}
		})
		e.s.RegisterCLIControl(c)
		socket, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Listen(socket); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Unmanaged Agents (in plain Argo terminals or detached agent scopes) must be
		// refused upfront without creating guaranteed-to-fail approval cards.
		for _, mode := range []string{"unmanaged", "detached-agent"} {
			gateMode = mode
			for _, p := range []string{"/api/repositories/clone", "/api/repositories/%63lone"} {
				var out argocli.Response
				err := control.Call(ctx, "cli.request", argocli.Request{
					Method: http.MethodPost,
					Path:   p,
					Body:   json.RawMessage(`{"url":"https://example.com/repo.git","parent":"/tmp"}`),
				}, &out)
				var ce *control.Error
				if !errors.As(err, &ce) || ce.Code != control.CodeUsage || !strings.Contains(ce.Msg, "write-global") {
					t.Fatalf("mode=%s path=%s: resp=%+v err=%v, want CodeUsage write-global refusal", mode, p, out, err)
				}
				if pending := e.s.approvals.pending(); len(pending) != 0 {
					t.Fatalf("mode=%s path=%s: created bogus approval card %+v", mode, p, pending)
				}
			}
		}

		// Plain human user CLI caller must still reach the clone handler (returning 400 validation,
		// not the Agent default refusal).
		gateMode = "human"
		var humanOut argocli.Response
		if err := control.Call(ctx, "cli.request", argocli.Request{
			Method: http.MethodPost,
			Path:   "/api/repositories/clone",
			Body:   json.RawMessage(`{}`),
		}, &humanOut); err != nil || humanOut.Status != http.StatusBadRequest {
			t.Fatalf("human user clone: resp=%+v err=%v, want status 400", humanOut, err)
		}
		if pending := e.s.approvals.pending(); len(pending) != 0 {
			t.Fatalf("human user clone created approval: %+v", pending)
		}
	})

	t.Run("external-tmux-hosted-agent-via-RegisterCLIControl", func(t *testing.T) {
		f := newHostedFixture(t, "claude")
		c := control.NewServer()
		t.Cleanup(func() { c.Close() })
		c.SetGate(f.e.s.ControlGate)
		f.e.s.RegisterCLIControl(c)
		socket, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Listen(socket); err != nil {
			t.Fatal(err)
		}

		probe := filepath.Join(f.e.home, "clone_probe.py")
		outFile := filepath.Join(f.e.home, "clone_probe.json")
		write(t, probe, `import json, socket, sys
sock, out_path = sys.argv[1], sys.argv[2]
def call(method, params=None):
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(10)
        conn.connect(sock)
        with conn.makefile('rwb') as stream:
            stream.write((json.dumps({'id': 1, 'method': method, 'params': params}) + '\n').encode())
            stream.flush()
            return json.loads(stream.readline())
res = {
    'context': call('cli.context'),
    'clone': call('cli.request', {'method': 'POST', 'path': '/api/repositories/clone', 'body': {'url': 'https://example.com/repo.git', 'parent': '/tmp'}}),
    'encoded': call('cli.request', {'method': 'POST', 'path': '/api/repositories/%63lone', 'body': {'url': 'https://example.com/repo.git', 'parent': '/tmp'}}),
}
with open(out_path, 'w') as fh:
    json.dump(res, fh)
`)
		write(t, f.control, "run:exec "+shellQuote([]string{"python3", probe, socket, outFile}))
		waitFile(t, outFile)

		raw, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		var res struct {
			Context struct {
				Result map[string]any `json:"result"`
				Error  string         `json:"error"`
			} `json:"context"`
			Clone struct {
				Error string `json:"error"`
				Code  int    `json:"code"`
			} `json:"clone"`
			Encoded struct {
				Error string `json:"error"`
				Code  int    `json:"code"`
			} `json:"encoded"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("decode probe output %s: %v", raw, err)
		}
		if res.Context.Error != "" || res.Context.Result["external"] == nil {
			t.Fatalf("hosted probe did not resolve as external peer: %s", raw)
		}
		for _, tc := range []struct {
			name, errMsg string
			code         int
		}{
			{"clone", res.Clone.Error, res.Clone.Code},
			{"encoded", res.Encoded.Error, res.Encoded.Code},
		} {
			if tc.code != control.CodeUsage || !strings.Contains(tc.errMsg, "write-global") {
				t.Fatalf("external hosted agent %s: code=%d err=%q (raw=%s), want CodeUsage write-global refusal", tc.name, tc.code, tc.errMsg, raw)
			}
		}
		if pending := f.e.s.approvals.pending(); len(pending) != 0 {
			t.Fatalf("external hosted agent created bogus approval card(s): %+v", pending)
		}
	})
}

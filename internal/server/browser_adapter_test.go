package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/browser"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestBrowserCallerWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		u := strings.ToUpper(key)
		if strings.HasPrefix(u, "LOOM_") || strings.HasPrefix(u, "CLAUDE") || strings.HasPrefix(u, "CODEX") || strings.HasPrefix(u, "OPENAI") {
			t.Setenv(key, "")
		}
	}
	e := newEnv(t)
	ws1, err := workspacetest.Create(e.s.WS, "one", []workspace.Root{{Path: e.home, Name: "one", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	// A second workspace in the same explicit Project shares the same root;
	// callers must still stay scoped to their own workspace identity.
	ws2, err := e.s.WS.Create("two", ws1.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Create(model.Manifest{Version: 1, ID: "browser-run", Created: time.Now(), WorkspaceID: ws1.ID}); err != nil {
		t.Fatal(err)
	}
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1.ID, CWD: e.home, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(term.ID)
	for _, c := range []control.Caller{{}, {Run: "browser-run"}, {Terminal: term.ID}, {Run: "browser-run", Terminal: term.ID}} {
		explicit := ws1.ID
		if c.Run != "" || c.Terminal != "" {
			explicit = ""
		}
		got, err := e.s.CallerWorkspace(context.Background(), c, explicit)
		if err != nil || got != ws1.ID {
			t.Fatal(c, got, err)
		}
	}
	for _, test := range []struct {
		Caller control.Caller
		WS     string
	}{{control.Caller{}, ""}, {control.Caller{Run: "browser-run"}, ws2.ID}, {control.Caller{Terminal: term.ID}, ws2.ID}, {control.Caller{Run: "missing"}, ws1.ID}, {control.Caller{Terminal: "missing"}, ws1.ID}} {
		if _, err = e.s.CallerWorkspace(context.Background(), test.Caller, test.WS); err == nil {
			t.Fatal("accepted untrusted scope", test)
		}
	}
}

func TestBrowserUploadPaths(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	root := filepath.Join(e.home, "workspace")
	write(t, filepath.Join(root, "docs", "a.png"), "png")
	ws := e.workspace(root)
	agentCWD := filepath.Join(e.home, "agent-cwd")
	write(t, filepath.Join(agentCWD, "out", "report.pdf"), "pdf")
	write(t, filepath.Join(e.home, "elsewhere.txt"), "x")
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(root, "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(browser.MaxUploadFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	agent, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: agentCWD, Command: []string{"/bin/cat"}, Agent: json.RawMessage(`{"run":"fake-run","engine":"other"}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(agent.ID)
	shell, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: agentCWD, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(shell.ID)

	ctx := context.Background()
	got, err := e.s.BrowserUpload(ctx, browser.Caller{WS: ws, Terminal: agent.ID},
		[]string{filepath.Join(root, "docs", "a.png"), filepath.Join(agentCWD, "out", "report.pdf")})
	if err != nil {
		t.Fatal(err)
	}
	want := []browser.UploadFile{
		{Path: filepath.Join(root, "docs", "a.png"), Name: "a.png", Size: 3},
		{Path: filepath.Join(agentCWD, "out", "report.pdf"), Name: "report.pdf", Size: 3, Terminal: agent.ID},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	for _, tc := range []struct {
		caller browser.Caller
		path   string
		code   int
	}{
		{browser.Caller{WS: ws, Terminal: shell.ID}, filepath.Join(agentCWD, "out", "report.pdf"), 1}, // a shell's cwd does not widen access
		{browser.Caller{WS: ws}, filepath.Join(agentCWD, "out", "report.pdf"), 1},
		{browser.Caller{WS: ws, Terminal: agent.ID}, filepath.Join(e.home, "elsewhere.txt"), 1},
		{browser.Caller{WS: ws, Terminal: agent.ID}, filepath.Join(root, "missing.png"), 2},
		{browser.Caller{WS: ws, Terminal: agent.ID}, filepath.Join(agentCWD, "missing.png"), 2},
		{browser.Caller{WS: ws}, filepath.Join(root, "dir"), 2},
		{browser.Caller{WS: ws}, big, 2},
	} {
		_, err := e.s.BrowserUpload(ctx, tc.caller, []string{tc.path})
		var f *browser.Fault
		code := control.ExitCode(err)
		if errors.As(err, &f) {
			code = f.Exit
		}
		if err == nil || code != tc.code {
			t.Errorf("%s via %+v: %v (exit %d, want %d)", tc.path, tc.caller, err, code, tc.code)
		}
	}
	// What upload accepts, the Mac's GET /api/download serves (same scope).
	w, err := e.s.workspaceOf(ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range got {
		if _, _, err := e.s.downloadPath(w, f.Path, f.Terminal); err != nil {
			t.Errorf("upload accepted %s but download refuses it: %v", f.Path, err)
		}
	}
	// An Agent that cd's elsewhere does not widen the scope: only the
	// directory it was created in counts, as for /api/download.
	moved := filepath.Join(e.home, "moved")
	write(t, filepath.Join(moved, "later.txt"), "x")
	walker, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: agentCWD, Command: []string{"/bin/sh", "-c", "cd " + moved + " && exec cat"}, Agent: json.RawMessage(`{"run":"fake-run-2","engine":"other"}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(walker.ID)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if info, err := e.s.PTY.Get(walker.ID); err == nil && info.CwdNow == moved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent never reported its new cwd")
		}
	}
	_, err = e.s.BrowserUpload(ctx, browser.Caller{WS: ws, Terminal: walker.ID}, []string{filepath.Join(moved, "later.txt")})
	if f := (*browser.Fault)(nil); !errors.As(err, &f) || f.Exit != 1 {
		t.Errorf("a file in the Agent's later cwd was accepted: %v", err)
	}
	if _, err := e.s.BrowserUpload(ctx, browser.Caller{WS: ws, Terminal: walker.ID}, []string{filepath.Join(agentCWD, "out", "report.pdf")}); err != nil {
		t.Errorf("a file in the Agent's start directory was refused: %v", err)
	}
}

func TestBrowserAgentLabel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	if err := store.Create(model.Manifest{Version: 1, ID: "label-run", Created: time.Now(), Title: "修复登录", Profile: model.Profile{Name: "Claude", Engine: "claude"}}); err != nil {
		t.Fatal(err)
	}
	if got := e.s.BrowserAgentLabel(browser.Caller{Run: "label-run"}); got != "Claude · 修复登录" {
		t.Fatalf("run label %q", got)
	}
	if got := e.s.BrowserAgentLabel(browser.Caller{Run: "missing-run"}); got != "Agent missing-run" {
		t.Fatalf("missing run %q", got)
	}
	if got := e.s.BrowserAgentLabel(browser.Caller{Terminal: "t7"}); got != "终端 t7" {
		t.Fatalf("terminal %q", got)
	}
}

// Agent browser downloads (v1.42) are in the same scope as the workspace:
// upload and /api/download accept them, another workspace does not.
func TestBrowserUploadAcceptsAgentDownloads(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	root := filepath.Join(e.home, "one")
	other := filepath.Join(e.home, "two")
	for _, d := range []string{root, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ws, ws2 := e.workspace(root), e.workspace(other)
	dir, err := paths.BrowserDownloads(ws)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "t1", "report (1).csv")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("a,b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := e.s.BrowserUpload(ctx, browser.Caller{WS: ws}, []string{file})
	if err != nil || len(got) != 1 || got[0].Name != "report (1).csv" || got[0].Size != 4 || got[0].Terminal != "" {
		t.Fatalf("upload of a download: %+v %v", got, err)
	}
	w, err := e.s.workspaceOf(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.s.downloadPath(w, file, ""); err != nil {
		t.Fatalf("download refuses it: %v", err)
	}
	if _, err := e.s.BrowserUpload(ctx, browser.Caller{WS: ws2}, []string{file}); err == nil {
		t.Fatal("another workspace uploaded this workspace's download")
	}
	if _, err := e.s.BrowserUpload(ctx, browser.Caller{WS: ws}, []string{filepath.Join(filepath.Dir(dir), ws2, "t1", "x.txt")}); err == nil {
		t.Fatal("a path under another workspace's downloads was accepted")
	}
}

// Closing an Agent terminal reports its run to the browser hub (OR-025); a
// plain terminal has no run and must not.
func TestDeleteTerminalReportsAgentRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ws, err := workspacetest.Create(e.s.WS, "close-run", []workspace.Root{{Path: e.home, Name: "home", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	e.s.OnAgentTerminalClosed = func(ws, run string) { got = append(got, ws+"/"+run) }

	agentJSON, _ := json.Marshal(map[string]string{"run": "run-close"})
	agent, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: e.home, Command: []string{"/bin/cat"}, Agent: agentJSON})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: e.home, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}

	if w := e.do("DELETE", "/api/terminals/"+agent.ID, nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("delete agent terminal: %d %s", w.Code, w.Body)
	}
	if len(got) != 1 || got[0] != ws.ID+"/run-close" {
		t.Fatalf("关闭 Agent 终端应报告 run：%v", got)
	}
	if w := e.do("DELETE", "/api/terminals/"+plain.ID, nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("delete plain terminal: %d %s", w.Code, w.Body)
	}
	if len(got) != 1 {
		t.Fatalf("普通终端不应报告 run：%v", got)
	}
}

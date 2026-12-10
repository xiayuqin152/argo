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

	"golang.org/x/sys/unix"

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

func TestBrowserScreenshotSavePathAndAtomicWrite(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	root := filepath.Join(e.home, "workspace")
	otherRoot := filepath.Join(e.home, "other-ws")
	outside := filepath.Join(e.home, "outside")
	sibling := filepath.Join(e.home, "workspace-evil")
	agentCWD := filepath.Join(e.home, "agent-cwd")
	moved := filepath.Join(e.home, "moved-cwd")
	for _, d := range []string{root, otherRoot, outside, sibling, agentCWD, moved, filepath.Join(root, "existing-dir"), filepath.Join(root, "real-sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "plain-file.txt"), "hello")
	write(t, filepath.Join(outside, "secret.txt"), "secret")

	// Symlink fixtures: escape dir, dangling dir, intra-workspace dir, leaf symlinks.
	if err := os.Symlink(outside, filepath.Join(root, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "does-not-exist"), filepath.Join(root, "dangling-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real-sub"), filepath.Join(root, "inside-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "leaf-escape.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "plain-file.txt"), filepath.Join(root, "leaf-inside.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "missing.png"), filepath.Join(root, "leaf-dangling.png")); err != nil {
		t.Fatal(err)
	}

	ws := e.workspace(root)
	ws2 := e.workspace(otherRoot)

	agent, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: agentCWD, Command: []string{"/bin/cat"}, Agent: json.RawMessage(`{"run":"shot-run","engine":"other"}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(agent.ID)

	shell, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: agentCWD, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(shell.ID)

	otherTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws2, CWD: otherRoot, Command: []string{"/bin/cat"}, Agent: json.RawMessage(`{"run":"shot-run-2","engine":"other"}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(otherTerm.ID)

	// Agent that cd's elsewhere must keep only creation-time CWD.
	walker, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: agentCWD, Command: []string{"/bin/sh", "-c", "cd " + moved + " && exec cat"}, Agent: json.RawMessage(`{"run":"shot-walk","engine":"other"}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(walker.ID)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if info, err := e.s.PTY.Get(walker.ID); err == nil && info.CwdNow == moved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("walker never reported moved cwd")
		}
	}

	ctx := context.Background()
	png1 := []byte("\x89PNG\r\n\x1a\nfirst-body")
	png2 := []byte("\x89PNG\r\n\x1a\nsecond-body")

	// 1. Workspace nested missing dirs created step-by-step + 0600 file + atomic overwrite.
	nested := filepath.Join(root, "docs", "imgs", "fig1.png")
	if canon, err := e.s.BrowserCheckScreenshotSavePath(ctx, browser.Caller{WS: ws}, nested); err != nil {
		t.Fatalf("check nested workspace path: %v", err)
	} else if !strings.HasSuffix(canon, filepath.Join("docs", "imgs", "fig1.png")) {
		t.Fatalf("unexpected canonical path %q", canon)
	}
	saved, err := e.s.BrowserSaveScreenshot(ctx, browser.Caller{WS: ws}, nested, png1)
	if err != nil {
		t.Fatalf("save nested workspace path: %v", err)
	}
	data, err := os.ReadFile(saved)
	if err != nil || string(data) != string(png1) {
		t.Fatalf("saved bytes = %q, err=%v", data, err)
	}
	fi, err := os.Lstat(saved)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("saved perm = %o, err=%v", fi.Mode().Perm(), err)
	}
	// Overwrite existing regular file atomically and verify no leftover temp files.
	if _, err := e.s.BrowserSaveScreenshot(ctx, browser.Caller{WS: ws}, nested, png2); err != nil {
		t.Fatalf("overwrite regular file: %v", err)
	}
	if data, err := os.ReadFile(saved); err != nil || string(data) != string(png2) {
		t.Fatalf("overwritten bytes = %q, err=%v", data, err)
	}
	entries, err := os.ReadDir(filepath.Dir(saved))
	if err != nil || len(entries) != 1 || entries[0].Name() != "fig1.png" {
		t.Fatalf("unexpected dir entries after atomic save: %v %v", entries, err)
	}

	// 2. Intra-workspace symlink resolves to canonical target inside workspace.
	inLinkTarget := filepath.Join(root, "inside-link", "sub2", "fig2.png")
	savedIn, err := e.s.BrowserSaveScreenshot(ctx, browser.Caller{WS: ws}, inLinkTarget, png1)
	if err != nil {
		t.Fatalf("intra-workspace symlink save failed: %v", err)
	}
	realSub, _ := filepath.EvalSymlinks(filepath.Join(root, "real-sub"))
	if savedIn != filepath.Join(realSub, "sub2", "fig2.png") {
		t.Fatalf("intra-workspace canonical = %q, want under %q", savedIn, realSub)
	}

	// 3. Agent creation-time CWD allowed; BrowserDownloads allowed even before directory exists.
	agentShot := filepath.Join(agentCWD, "captures", "a.png")
	if _, err := e.s.BrowserSaveScreenshot(ctx, browser.Caller{WS: ws, Terminal: agent.ID}, agentShot, png1); err != nil {
		t.Fatalf("agent creation-time CWD save failed: %v", err)
	}
	dlDir, err := paths.BrowserDownloads(ws)
	if err != nil {
		t.Fatal(err)
	}
	dlShot := filepath.Join(dlDir, "shots", "b.png")
	if _, err := e.s.BrowserSaveScreenshot(ctx, browser.Caller{WS: ws}, dlShot, png1); err != nil {
		t.Fatalf("BrowserDownloads save before dir exists failed: %v", err)
	}
	if data, err := os.ReadFile(dlShot); err != nil || string(data) != string(png1) {
		t.Fatalf("BrowserDownloads bytes = %q, err=%v", data, err)
	}

	// 4. Rejections: symlink escapes, dangling symlinks, existing symlink/dir leaf, traversal, outside roots, shell/moved CWD, other workspace downloads.
	dlOther, _ := paths.BrowserDownloads(ws2)
	rejectCases := []struct {
		name   string
		caller browser.Caller
		path   string
		code   int
	}{
		{"relative", browser.Caller{WS: ws}, "rel/a.png", control.CodeUsage},
		{"trailing slash", browser.Caller{WS: ws}, filepath.Join(root, "a.png") + "/", control.CodeUsage},
		{"nul byte", browser.Caller{WS: ws}, filepath.Join(root, "a\x00.png"), control.CodeUsage},
		{"newline", browser.Caller{WS: ws}, filepath.Join(root, "a\n.png"), control.CodeUsage},
		{"dot leaf", browser.Caller{WS: ws}, root + "/.", control.CodeUsage},
		{"dotdot leaf", browser.Caller{WS: ws}, root + "/real-sub/..", control.CodeUsage},
		{"workspace root itself", browser.Caller{WS: ws}, root, control.CodeFailed},
		{"outside root", browser.Caller{WS: ws}, filepath.Join(outside, "pwn.png"), control.CodeFailed},
		{"sibling prefix", browser.Caller{WS: ws}, filepath.Join(sibling, "pwn.png"), control.CodeFailed},
		{"dotdot traversal", browser.Caller{WS: ws}, root + "/real-sub/../../outside/pwn.png", control.CodeFailed},
		{"parent symlink escape", browser.Caller{WS: ws}, filepath.Join(root, "escape-dir", "pwn.png"), control.CodeFailed},
		{"parent symlink escape nested", browser.Caller{WS: ws}, filepath.Join(root, "escape-dir", "newsub", "pwn.png"), control.CodeFailed},
		{"dangling parent symlink", browser.Caller{WS: ws}, filepath.Join(root, "dangling-dir", "pwn.png"), control.CodeFailed},
		{"dangling parent symlink nested", browser.Caller{WS: ws}, filepath.Join(root, "dangling-dir", "newsub", "pwn.png"), control.CodeFailed},
		{"existing leaf symlink outside", browser.Caller{WS: ws}, filepath.Join(root, "leaf-escape.png"), control.CodeFailed},
		{"existing leaf symlink inside", browser.Caller{WS: ws}, filepath.Join(root, "leaf-inside.png"), control.CodeFailed},
		{"existing dangling leaf symlink", browser.Caller{WS: ws}, filepath.Join(root, "leaf-dangling.png"), control.CodeFailed},
		{"existing dir leaf", browser.Caller{WS: ws}, filepath.Join(root, "existing-dir"), control.CodeUsage},
		{"regular file ancestor", browser.Caller{WS: ws}, filepath.Join(root, "plain-file.txt", "shot.png"), control.CodeUsage},
		{"regular file deep ancestor", browser.Caller{WS: ws}, filepath.Join(root, "plain-file.txt", "sub", "shot.png"), control.CodeUsage},
		{"outside regular file ancestor forbidden", browser.Caller{WS: ws}, filepath.Join(outside, "secret.txt", "shot.png"), control.CodeFailed},
		{"outside regular file deep ancestor forbidden", browser.Caller{WS: ws}, filepath.Join(outside, "secret.txt", "sub", "shot.png"), control.CodeFailed},
		{"symlink to outside file ancestor forbidden", browser.Caller{WS: ws}, filepath.Join(root, "leaf-escape.png", "shot.png"), control.CodeFailed},
		{"symlink to outside file deep ancestor forbidden", browser.Caller{WS: ws}, filepath.Join(root, "leaf-escape.png", "sub", "shot.png"), control.CodeFailed},
		{"symlink dir to outside file ancestor forbidden", browser.Caller{WS: ws}, filepath.Join(root, "escape-dir", "secret.txt", "shot.png"), control.CodeFailed},
		{"shell cwd forbidden", browser.Caller{WS: ws, Terminal: shell.ID}, filepath.Join(agentCWD, "shell.png"), control.CodeFailed},
		{"moved agent cwd forbidden", browser.Caller{WS: ws, Terminal: walker.ID}, filepath.Join(moved, "later.png"), control.CodeFailed},
		{"cross workspace terminal", browser.Caller{WS: ws, Terminal: otherTerm.ID}, filepath.Join(root, "x.png"), control.CodeFailed},
		{"other workspace downloads", browser.Caller{WS: ws}, filepath.Join(dlOther, "x.png"), control.CodeFailed},
		{"downloads root itself", browser.Caller{WS: ws}, filepath.Dir(dlDir), control.CodeFailed},
	}
	for _, tc := range rejectCases {
		exitOf := func(err error) int {
			var f *browser.Fault
			if errors.As(err, &f) {
				return f.Exit
			}
			return control.ExitCode(err)
		}
		if _, err := e.s.BrowserCheckScreenshotSavePath(ctx, tc.caller, tc.path); err == nil || exitOf(err) != tc.code {
			t.Errorf("check %s (%s): got %v (exit %d), want exit %d", tc.name, tc.path, err, exitOf(err), tc.code)
		}
		if _, err := e.s.BrowserSaveScreenshot(ctx, tc.caller, tc.path, png1); err == nil || exitOf(err) != tc.code {
			t.Errorf("save %s (%s): got %v (exit %d), want exit %d", tc.name, tc.path, err, exitOf(err), tc.code)
		}
	}
	// Verify outside secret was never touched.
	if b, err := os.ReadFile(filepath.Join(outside, "secret.txt")); err != nil || string(b) != "secret" {
		t.Fatalf("outside secret modified: %q %v", b, err)
	}
}

func TestBrowserScreenshotSaveDirFDPinningTOCTOU(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	root := filepath.Join(e.home, "workspace")
	outside := filepath.Join(e.home, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	outsideSecret := filepath.Join(outside, "secret.txt")
	write(t, outsideSecret, "keep-secret")
	ws := e.workspace(root)
	ctx := context.Background()
	png := []byte("\x89PNG\r\n\x1a\npayload")

	assertForbidden := func(name string, err error) {
		t.Helper()
		var f *browser.Fault
		if !errors.As(err, &f) || f.Code != "forbidden" || f.Status != 403 || f.Exit != 1 {
			t.Fatalf("%s: got %#v, want 403 forbidden browser.Fault", name, err)
		}
	}
	assertUsage := func(name string, err error) {
		t.Helper()
		if err == nil || control.ExitCode(err) != control.CodeUsage {
			t.Fatalf("%s: got %#v (exit %d), want CodeUsage (%d)", name, err, control.ExitCode(err), control.CodeUsage)
		}
	}

	// 1. Ancestor directory in target.realAncestor swapped to symlink -> outside dir.
	subDir := filepath.Join(root, "swap-anc")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(subDir, "newchild", "pwn.png")
	t1, err := e.s.resolveScreenshotSaveTarget(ctx, browser.Caller{WS: ws}, p1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(subDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, subDir); err != nil {
		t.Fatal(err)
	}
	_, err = saveScreenshotToTarget(t1, p1, png)
	assertForbidden("ancestor swapped to symlink dir", err)
	if _, statErr := os.Lstat(filepath.Join(outside, "newchild")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("symlink swap created dir outside root: %v", statErr)
	}

	// 2. Ancestor directory swapped to symlink pointing to outside regular file (ENOTDIR+S_IFLNK -> 403).
	if err := os.Remove(subDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, subDir); err != nil {
		t.Fatal(err)
	}
	_, err = saveScreenshotToTarget(t1, p1, png)
	assertForbidden("ancestor swapped to symlink file", err)

	// 3. Ancestor directory swapped to regular file (non-symlink ENOTDIR -> CodeUsage).
	if err := os.Remove(subDir); err != nil {
		t.Fatal(err)
	}
	write(t, subDir, "plain")
	_, err = saveScreenshotToTarget(t1, p1, png)
	assertUsage("ancestor swapped to regular file", err)

	// 4. Missing directory segment raced to symlink -> outside dir / dangling / regular file.
	missBase := filepath.Join(root, "miss-base")
	if err := os.MkdirAll(missBase, 0o755); err != nil {
		t.Fatal(err)
	}
	p2 := filepath.Join(missBase, "race-seg", "deep", "shot.png")
	t2, err := e.s.resolveScreenshotSaveTarget(ctx, browser.Caller{WS: ws}, p2)
	if err != nil {
		t.Fatal(err)
	}
	raceSeg := filepath.Join(missBase, "race-seg")
	if err := os.Symlink(outside, raceSeg); err != nil {
		t.Fatal(err)
	}
	_, err = saveScreenshotToTarget(t2, p2, png)
	assertForbidden("missing segment raced to symlink dir", err)
	if _, statErr := os.Lstat(filepath.Join(outside, "deep")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing-seg symlink created dir outside root: %v", statErr)
	}
	if err := os.Remove(raceSeg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "dangling-target"), raceSeg); err != nil {
		t.Fatal(err)
	}
	_, err = saveScreenshotToTarget(t2, p2, png)
	assertForbidden("missing segment raced to dangling symlink", err)
	if err := os.Remove(raceSeg); err != nil {
		t.Fatal(err)
	}
	write(t, raceSeg, "not-a-dir")
	_, err = saveScreenshotToTarget(t2, p2, png)
	assertUsage("missing segment raced to regular file", err)

	// 5. Leaf raced to symlink -> outside secret or directory; no temp files leaked.
	leafDir := filepath.Join(root, "leaf-race")
	if err := os.MkdirAll(leafDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p3 := filepath.Join(leafDir, "out.png")
	t3, err := e.s.resolveScreenshotSaveTarget(ctx, browser.Caller{WS: ws}, p3)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, p3); err != nil {
		t.Fatal(err)
	}
	_, err = saveScreenshotToTarget(t3, p3, png)
	assertForbidden("leaf raced to symlink", err)
	if err := os.Remove(p3); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p3, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = saveScreenshotToTarget(t3, p3, png)
	assertUsage("leaf raced to directory", err)
	entries, err := os.ReadDir(leafDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "out.png" {
		t.Fatalf("unexpected temp files left after leaf race: %v %v", entries, err)
	}

	// 6. Once dirfd is pinned, renaming the directory and placing a symlink to outside at
	// the original path cannot redirect temp creation, leaf check, or Renameat into outside.
	pinDir := filepath.Join(root, "pinned")
	movedDir := filepath.Join(root, "pinned-moved")
	if err := os.MkdirAll(pinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p4 := filepath.Join(pinDir, "safe.png")
	t4, err := e.s.resolveScreenshotSaveTarget(ctx, browser.Caller{WS: ws}, p4)
	if err != nil {
		t.Fatal(err)
	}
	dirfd, err := pinScreenshotParentDir(t4, p4)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dirfd)
	if err := os.Rename(pinDir, movedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, pinDir); err != nil {
		t.Fatal(err)
	}
	if err := checkScreenshotLeafAt(dirfd, "safe.png", p4); err != nil {
		t.Fatal(err)
	}
	tmp, tmpBase, err := createScreenshotTempAt(dirfd, t4.realParent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Write(png); err != nil {
		tmp.Close()
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := renameAtIgnoringEINTR(dirfd, tmpBase, dirfd, "safe.png"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "safe.png")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pinned dirfd write leaked into outside: %v", err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(movedDir, "safe.png"))
	if err != nil || string(gotBytes) != string(png) {
		t.Fatalf("pinned dirfd did not write to pinned inode: %q %v", gotBytes, err)
	}

	// Outside secret untouched throughout.
	if b, err := os.ReadFile(outsideSecret); err != nil || string(b) != "keep-secret" {
		t.Fatalf("outside secret modified: %q %v", b, err)
	}
}

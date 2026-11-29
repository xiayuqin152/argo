package vscode

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// reviewE2E supplies the /api/review handler for TestE2EReviewVSCode: the
// review package is not part of this branch, so the integration build sets
// it from a file like
//
//	func init() {
//		reviewE2E = func(t *testing.T, roots []Root, extcli string) (string, http.Handler, func(id, cli, body string) error) {
//			var rs []workspace.Root
//			for _, r := range roots {
//				rs = append(rs, workspace.Root{Path: r.Path, Name: r.Name, Kind: "repo"})
//			}
//			st := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
//			ws, err := workspacetest.Create(st, "e2e", rs)
//			if err != nil {
//				t.Fatal(err)
//			}
//			svc, err := review.New(st, "")
//			if err != nil {
//				t.Fatal(err)
//			}
//			svc.CLI = &review.Extcli{Path: extcli}
//			mux := http.NewServeMux()
//			svc.Register(mux)
//			reply := func(id, cli, body string) error { _, err := svc.Notes.Reply(id, "agent:e2e", cli, body); return err }
//			return ws.ID, mux, reply
//		}
//	}
var reviewE2E func(t *testing.T, roots []Root, extcli string) (wsID string, h http.Handler, agentReply func(id, cli, body string) error)

// fakeExtcli writes a extcli stand-in answering `--json codebase mr …`
// for MR ad/x!3 with the JSON shapes of the real CLI; writes are logged.
func fakeExtcli(t *testing.T, head, base string) (exe, log string) {
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	user := func(u, name string) map[string]any {
		return map[string]any{"Username": u, "DisplayName": map[string]any{"Content": name}}
	}
	get := map[string]any{"status": "success", "data": map[string]any{
		"repository": map[string]any{"path": "ad/x"},
		"merge_request": map[string]any{"Number": 3, "Status": "opened", "Title": "修复问候语", "SourceBranchName": "feature", "TargetBranchName": "main",
			"CreatedBy": user("dev", "开发者"), "Reviewers": []any{map[string]any{"Reviewer": user("rv", "评审人甲")}}, "CheckRunSummaryStatus": "passed",
			"URL": "https://code.example.com/ad/x/merge_requests/3"},
		"version": map[string]any{"SourceCommitId": head, "TargetCommitId": base},
	}}
	comments := map[string]any{"status": "success", "data": map[string]any{
		"threads": []any{map[string]any{"Id": "7001", "Status": "open", "Outdated": false,
			"Comments":  []any{map[string]any{"Id": "8001", "Content": "为什么是 42？", "CreatedAt": "2026-10-31T01:00:00Z", "CreatedBy": user("rv", "评审人甲")}},
			"Positions": []any{map[string]any{"Type": "content", "Side": "new", "Path": "src/extra.go", "StartLine": 4, "EndLine": 4}}}},
		"review_notes": []any{map[string]any{"Id": "9001", "Content": "整体可以", "ReviewStatus": "commented", "Author": user("rv", "评审人甲")}},
	}}
	review := map[string]any{"status": "success", "data": map[string]any{"files": []any{map[string]any{"path": "src/app.go", "viewed": true}}}}
	enc := func(v any) string { b, _ := json.Marshal(v); return strings.ReplaceAll(string(b), "'", "'\\''") }
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\ncase \"$4 $5\" in\n" +
		"'get 3') echo '" + enc(get) + "' ;;\n" +
		"'comment list') echo '" + enc(comments) + "' ;;\n" +
		"'file-review get') echo '" + enc(review) + "' ;;\n" +
		"*) echo '{\"status\":\"success\",\"data\":{}}' ;;\nesac\n"
	exe = filepath.Join(dir, "extcli")
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return exe, log
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// clickAt clicks the centre of the element a page expression returns.
func (c *cdp) clickAt(what, expr string) {
	c.t.Helper()
	var box struct{ X, Y float64 }
	raw := c.eval(`(() => { const e = (` + expr + `); if (!e) return null; e.scrollIntoView({block:'nearest'}); const r = e.getBoundingClientRect(); return {x: r.x + r.width/2, y: r.y + r.height/2} })()`)
	if string(raw) == "null" || json.Unmarshal(raw, &box) != nil {
		c.shot("/tmp/loom-review-failure.png")
		c.t.Fatalf("%s: element not found", what)
	}
	for _, typ := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		c.call("Input.dispatchMouseEvent", map[string]any{"type": typ, "x": box.X, "y": box.Y, "button": "left", "clickCount": 1})
	}
}

// command runs a VS Code command from the command palette by its title.
func (c *cdp) command(title string) {
	c.t.Helper()
	c.key("F1", "F1", 112, 0)
	c.waitTrue("command palette", `!!document.querySelector('.quick-input-widget:not([style*="display: none"]) input')`, 15*time.Second)
	c.call("Input.insertText", map[string]any{"text": title})
	c.waitTrue("command "+title, fmt.Sprintf(`[...document.querySelectorAll('.quick-input-list .monaco-list-row')].some(r => r.getAttribute('aria-label') && r.getAttribute('aria-label').includes(%q))`, title), 15*time.Second)
	time.Sleep(300 * time.Millisecond)
	c.key("Enter", "Enter", 13, 0)
}

const reviewPane = `[...document.querySelectorAll('.pane')].find(p => { const h = p.querySelector('.pane-header'); return h && h.textContent.includes('分支对比') })`

func reviewRows(c *cdp) string {
	return c.evalString(`(() => { const p = ` + reviewPane + `; return p ? [...p.querySelectorAll('.monaco-list-row')].map(r => r.textContent).join('\n') : '' })()`)
}

// TestE2EReviewVSCode drives the 分支对比 view, the multi-file diff and a
// comment thread in the real openvscode-server (api.md v1.9, v1.12):
//
//	LOOM_VSCODE_E2E=1 LOOM_VSCODE_TARBALL=<x64 tarball> LOOM_VSCODE_CHROME=<chrome> go test -run E2EReview ./internal/vscode
//
// Screenshots go to /tmp/loom-review-*.png.
func TestE2EReviewVSCode(t *testing.T) {
	if os.Getenv("LOOM_VSCODE_E2E") != "1" {
		t.Skip("set LOOM_VSCODE_E2E=1 (with LOOM_VSCODE_TARBALL and LOOM_VSCODE_CHROME)")
	}
	if reviewE2E == nil {
		t.Skip("needs the review handler (see reviewE2E)")
	}
	tarball, chrome := os.Getenv("LOOM_VSCODE_TARBALL"), os.Getenv("LOOM_VSCODE_CHROME")
	shots := "/tmp/loom-review-"
	l := testEnv(t)
	if _, err := Install(l, tarball); err != nil {
		t.Fatal(err)
	}

	// A repository: main, a feature branch with production and test
	// changes, and one uncommitted edit.
	repo := filepath.Join(os.Getenv("HOME"), "repo")
	os.MkdirAll(filepath.Join(repo, "src"), 0755)
	os.WriteFile(filepath.Join(repo, "src", "app.go"), []byte(e2eSource), 0644)
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("# repo\n"), 0644)
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-qm", "init")
	gitIn(t, repo, "checkout", "-qb", "feature")
	os.WriteFile(filepath.Join(repo, "src", "app.go"), []byte(strings.Replace(e2eSource, `"hello "`, `"hi there "`, 1)), 0644)
	os.WriteFile(filepath.Join(repo, "src", "app_test.go"), []byte("package main\n\nimport \"testing\"\n\nfunc TestGreet(t *testing.T) {\n\tif (LoomGreeter{}).Greet(\"x\") == \"\" {\n\t\tt.Fatal(\"empty\")\n\t}\n}\n"), 0644)
	os.WriteFile(filepath.Join(repo, "src", "extra.go"), []byte("package main\n\n// Extra is new on the branch.\nfunc Extra() int { return 42 }\n"), 0644)
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-qm", "feature work")
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("# repo\n\nuncommitted line\n"), 0644)
	statusBefore := gitIn(t, repo, "status", "--porcelain")

	roots := []Root{{Path: repo, Name: "repo", Kind: "repo"}}
	gitIn(t, repo, "remote", "add", "origin", "git@code.example.com:ad/x.git")
	extcli, cliLog := fakeExtcli(t, gitIn(t, repo, "rev-parse", "feature"), gitIn(t, repo, "rev-parse", "main"))
	wsID, handler, agentReply := reviewE2E(t, roots, extcli)
	ts := newTestServer(t, Options{Roots: rootsOf(map[string][]Root{wsID: roots}), Review: handler})
	ctxName := "root:" + repo
	status, body, _ := ts.get("/api/vscode/url?ws=" + wsID + "&context=" + url.QueryEscape(ctxName) + "&roots=" + url.QueryEscape(repo))
	if status != 200 {
		t.Fatalf("url: %d %s", status, body)
	}
	var res struct{ URL, Scope string }
	json.Unmarshal(body, &res)
	page := ts.dialBridge(wsID)
	readPage(t, page, "windows")

	port := freePort(t)
	cmd := exec.Command(chrome, "--headless=new", "--no-proxy-server", "--no-sandbox", "--disable-gpu",
		fmt.Sprintf("--remote-debugging-port=%d", port), "--user-data-dir="+t.TempDir(), "--window-size=1600,1000", "about:blank")
	var env []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.EqualFold(name, "http_proxy") || strings.EqualFold(name, "https_proxy") || strings.EqualFold(name, "all_proxy") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
	})
	c := dialCDP(t, port)
	c.call("Page.enable", nil)
	c.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1600, "height": 1000, "deviceScaleFactor": 1, "mobile": false})
	c.call("Page.navigate", map[string]any{"url": ts.srv.URL + "/?t=" + testToken})
	time.Sleep(time.Second)
	c.call("Page.navigate", map[string]any{"url": ts.srv.URL + res.URL})
	first := readPageUntil(t, page, 120*time.Second, func(ev pageEvent) bool {
		return ev.Type == "windows" && len(ev.Windows) == 1 && ev.Windows[0].Context == ctxName
	})
	windowID, pageFolders := first.Windows[0].Window, first.Windows[0].Folders
	pageWrite := func(fields map[string]any) {
		fields["window"], fields["folders"] = windowID, pageFolders
		writePage(t, page, fields)
	}
	c.waitTrue("workbench", `!!document.querySelector('.monaco-workbench .part.editor')`, 60*time.Second)
	time.Sleep(2 * time.Second)

	// 0. Default settings come from configurationDefaults: Default Dark+
	// paints the status bar #007ACC (Dark Modern would be #181818).
	c.waitTrue("Default Dark+ theme", `getComputedStyle(document.querySelector('.part.statusbar')).backgroundColor === 'rgb(0, 122, 204)'`, 20*time.Second)

	// 1. The page opens the view: current branch against main.
	pageWrite(map[string]any{"type": "review", "context": ctxName, "repo": repo, "mode": "branch", "base": "main"})
	c.waitTrue("分支对比 view with files", `(() => { const p = `+reviewPane+`; return !!p && p.textContent.includes('正式') && p.textContent.includes('测试') })()`, 60*time.Second)
	// Collapse the other Source Control views so this one gets the height.
	for _, title := range []string{"Changes", "Graph"} {
		expr := fmt.Sprintf(`[...document.querySelectorAll('.pane-header.expanded')].find(h => h.textContent.toLowerCase().includes(%q) && !h.textContent.includes('分支对比'))`, strings.ToLower(title))
		if string(c.eval("!!("+expr+")")) == "true" {
			c.clickAt(title+" header", expr+".querySelector('.title, h3') || "+expr)
		}
	}
	time.Sleep(500 * time.Millisecond)
	rows := reviewRows(c)
	t.Logf("view rows:\n%s", rows)
	for _, want := range []string{"当前分支相对 main", "含未提交改动", "4 个文件", "正式 +", "测试 +9", "src"} {
		if !strings.Contains(rows, want) {
			c.shot(shots + "failure.png")
			t.Fatalf("view lacks %q:\n%s", want, rows)
		}
	}
	// Directories start collapsed: app.go is not listed yet.
	if strings.Contains(rows, "app_test.go") {
		t.Fatalf("directory src is expanded by default:\n%s", rows)
	}
	c.shot(shots + "view.png")

	// 2. Flat layout lists full paths.
	c.command("Argo: 平铺显示")
	c.waitTrue("flat list", `(() => { const p = `+reviewPane+`; return !!p && p.textContent.includes('src/app_test.go') })()`, 15*time.Second)
	c.shot(shots + "flat.png")

	// 3. 全部打开 opens one multi-file diff editor with every file.
	c.command("Argo: 全部打开")
	c.waitTrue("multi-file diff", `document.querySelectorAll('.multiDiffEditor .monaco-diff-editor').length >= 3`, 30*time.Second)
	time.Sleep(time.Second)
	c.shot(shots + "changes.png")

	// 4. Clicking a file opens its diff (an added file opens as is).
	c.clickAt("app.go row", `[...(`+reviewPane+`).querySelectorAll('.monaco-list-row')].find(r => r.textContent.includes('src/app.go'))`)
	c.waitTrue("app.go diff tab", `!!document.querySelector('.monaco-diff-editor') && [...document.querySelectorAll('.tab.active')].some(e => e.textContent.includes('app.go') && e.textContent.includes('↔ 工作区'))`, 20*time.Second)
	c.shot(shots + "diff.png")

	// 5. A comment on a selection in the working-tree file (Ctrl+Enter).
	pageWrite(map[string]any{"type": "open", "context": ctxName, "path": filepath.Join(repo, "src", "app.go"), "line": 8})
	c.waitTrue("app.go at Ln 8", `(() => { const tab = document.querySelector('.tab.active .label-name'); const pos = document.querySelector('[id="status.editor.selection"]');
		 return !!tab && tab.textContent.trim() === 'app.go' && !!pos && /Ln 8,/.test(pos.textContent) })()`, 30*time.Second)
	c.waitTrue("editor focus", `!!document.activeElement && !!document.activeElement.closest('.monaco-editor')`, 10*time.Second)
	time.Sleep(500 * time.Millisecond)
	c.clickAt("line 8", `[...document.querySelectorAll('.editor-group-container.active .monaco-editor .view-line')].find(e => e.textContent.includes('Greet(name'))`)
	c.key("Home", "Home", 36, 0)
	c.key("Home", "Home", 36, 0)
	c.key("ArrowDown", "ArrowDown", 40, 8)
	c.key("End", "End", 35, 8)
	c.waitTrue("two lines selected", `/selected/.test(document.querySelector('[id="status.editor.selection"]').textContent)`, 10*time.Second)
	// The gutter "+" of the commenting range starts a thread on the selection.
	c.clickAt("comment glyph on line 9", `(() => { const ed = document.querySelector('.editor-group-container.active .monaco-editor');
		const line = [...ed.querySelectorAll('.view-line')].find(e => e.textContent.includes('there')).getBoundingClientRect();
		return [...ed.querySelectorAll('.comment-range-glyph')].find(e => { const r = e.getBoundingClientRect(); return r.height > 0 && Math.abs(r.top - line.top) < 3 }) })()`)
	c.waitTrue("comment box", `!!document.querySelector('.review-widget .comment-form textarea, .review-widget .comment-form .monaco-editor')`, 15*time.Second)
	time.Sleep(500 * time.Millisecond)
	c.call("Input.insertText", map[string]any{"text": "这段是做什么的？"})
	c.key("Enter", "Enter", 13, 2) // Ctrl+Enter
	c.waitTrue("thread with the comment", `[...document.querySelectorAll('.review-widget .comment-body')].some(e => e.textContent.includes('这段是做什么的？'))`, 20*time.Second)
	c.shot(shots + "comment.png")

	// The note reached loomd with the selected lines.
	var notes []struct {
		ID        string `json:"id"`
		Path      string `json:"path"`
		StartLine int    `json:"startLine"`
		EndLine   int    `json:"endLine"`
		Side      string `json:"side"`
		Status    string `json:"status"`
	}
	ext := dialExt(t, l, res.Scope, repo) // a second connection bound to this actual iframe scope
	ext.send(map[string]any{"id": 1, "type": "review", "method": "GET", "path": "/api/review/notes?repo=" + url.QueryEscape(repo)})
	reply := ext.read()
	raw, _ := json.Marshal(reply["result"])
	json.Unmarshal(raw, &notes)
	if len(notes) != 1 || notes[0].Path != "src/app.go" || notes[0].StartLine != 8 || notes[0].EndLine != 9 || notes[0].Side != "new" {
		t.Fatalf("notes %s (%v)", raw, reply["error"])
	}
	ext.conn.Close()

	// 6. 问 Agent: the page picks the Agent, then gets the text for its terminal.
	c.clickAt("问 Agent", `[...document.querySelectorAll('.review-widget a, .review-widget .action-label')].find(a => ((a.getAttribute('aria-label') || '') + (a.getAttribute('title') || '') + (a.getAttribute('custom-hover') || '')).includes('问 Agent'))`)
	pick := readPageUntil(t, page, 20*time.Second, func(ev pageEvent) bool { return ev.Type == "pickAgent" })
	if pick.Context != ctxName || pick.Purpose != "ask" || pick.Repo != repo {
		t.Fatalf("pickAgent %+v", pick)
	}
	pageWrite(map[string]any{"type": "pickedAgent", "context": ctxName, "requestId": pick.RequestID, "target": map[string]any{"kind": "terminal", "terminal": "t1", "name": "kiro"}})
	text := readPageUntil(t, page, 20*time.Second, func(ev pageEvent) bool { return ev.Type == "agentText" })
	if !strings.Contains(text.Text, "File: "+filepath.Join(repo, "src", "app.go")) || !strings.Contains(text.Text, "Lines: 8-9") ||
		!strings.Contains(text.Text, "这段是做什么的？") || !strings.Contains(text.Text, "argo review reply "+notes[0].ID) || !strings.Contains(string(text.Target), `"t1"`) {
		t.Fatalf("agentText %+v", text)
	}
	pageWrite(map[string]any{"type": "agentTextResult", "context": ctxName, "window": text.Window, "folders": text.Folders, "requestId": text.RequestID, "ok": true})

	// 7. The Agent answers through loomd; the thread shows it under the CLI name.
	if err := agentReply(notes[0].ID, "mycc", "它返回问候语。"); err != nil {
		t.Fatal(err)
	}
	c.waitTrue("agent answer in the thread", `[...document.querySelectorAll('.review-widget .comment-body')].some(e => e.textContent.includes('它返回问候语。')) &&
		[...document.querySelectorAll('.review-widget .author')].some(e => e.textContent.includes('mycc'))`, 30*time.Second)
	c.shot(shots + "answer.png")

	// 8. MR mode: header, files at the MR head, existing threads, replies.
	pageWrite(map[string]any{"type": "review", "context": ctxName, "mr": "https://code.example.com/ad/x/merge_requests/3"})
	c.waitTrue("MR header", `(() => { const p = `+reviewPane+`; return !!p && p.textContent.includes('修复问候语') && p.textContent.includes('评审人甲') && p.textContent.includes('不含未提交改动') })()`, 30*time.Second)
	if rows := reviewRows(c); !strings.Contains(rows, "开发者") || !strings.Contains(rows, "3 个文件") {
		t.Fatalf("MR view:\n%s", rows)
	}
	c.shot(shots + "mr.png")
	// The filter narrows the list (the pane is short, rows below are virtual).
	c.command("Argo: 过滤文件")
	c.waitTrue("filter box", `!!document.querySelector('.quick-input-widget:not([style*="display: none"]) input')`, 15*time.Second)
	c.call("Input.insertText", map[string]any{"text": "extra"})
	c.key("Enter", "Enter", 13, 0)
	c.waitTrue("filtered list", `(() => { const p = `+reviewPane+`; return !!p && p.textContent.includes('src/extra.go') && !p.textContent.includes('src/app_test.go') })()`, 15*time.Second)
	c.clickAt("extra.go row", `[...(`+reviewPane+`).querySelectorAll('.monaco-list-row')].find(r => r.textContent.includes('src/extra.go'))`)
	c.waitTrue("MR thread on extra.go", `[...document.querySelectorAll('.review-widget')].some(w => w.textContent.includes('为什么是 42？') && w.textContent.includes('MR · 未解决'))`, 30*time.Second)
	c.clickAt("reply box", `[...document.querySelectorAll('.review-widget')].find(w => w.textContent.includes('为什么是 42？')).querySelector('.comment-form .monaco-editor .view-lines, .comment-form textarea')`)
	time.Sleep(300 * time.Millisecond)
	c.call("Input.insertText", map[string]any{"text": "需求里写的"})
	c.key("Enter", "Enter", 13, 2)
	waitFor(t, "comment reply through extcli", 20*time.Second, func() bool {
		b, _ := os.ReadFile(cliLog)
		return strings.Contains(string(b), "comment reply 3 -R ad/x --thread-id=7001 --body=需求里写的")
	})
	c.shot(shots + "mr-thread.png")

	// 9. Two refs, head not checked out: search runs git grep in head and
	// opens the git: version at the line.
	gitIn(t, repo, "stash", "-q")
	gitIn(t, repo, "checkout", "-q", "main")
	pageWrite(map[string]any{"type": "review", "context": ctxName, "repo": repo, "kind": "refs", "base": "main", "head": "feature", "mode": "direct"})
	c.waitTrue("refs view", `(() => { const p = `+reviewPane+`; return !!p && p.textContent.includes('main ↔ feature') && p.textContent.includes('不含未提交改动') })()`, 30*time.Second)
	c.command("Argo: 在对比版本中搜索")
	c.waitTrue("search box", `!!document.querySelector('.quick-input-widget:not([style*="display: none"]) input')`, 15*time.Second)
	c.call("Input.insertText", map[string]any{"text": "return 42"})
	c.key("Enter", "Enter", 13, 0)
	c.waitTrue("grep result", `[...document.querySelectorAll('.quick-input-list .monaco-list-row')].some(r => r.textContent.includes('src/extra.go:4'))`, 20*time.Second)
	c.shot(shots + "search.png")
	c.key("Enter", "Enter", 13, 0)
	c.waitTrue("extra.go at feature, Ln 4", `(() => { const tab = document.querySelector('.tab.active'); const pos = document.querySelector('[id="status.editor.selection"]');
		 return !!tab && tab.textContent.includes('extra.go') && !!pos && /Ln 4,/.test(pos.textContent) })()`, 20*time.Second)
	c.shot(shots + "search-open.png")
	gitIn(t, repo, "checkout", "-q", "feature")
	gitIn(t, repo, "stash", "pop", "-q")

	// Read-only: git status is what it was.
	if after := gitIn(t, repo, "status", "--porcelain"); after != statusBefore {
		t.Fatalf("git status changed: %q → %q", statusBefore, after)
	}
}

package vscode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// OR-14 (docs/api.md v1.15): in Orca an Agent writing a file made the diff
// steal the focus every 300 ms. In Loom an Agent writes agent.go every
// 300 ms with 「跟随」 on (the page sends open with preview:true for each
// change) while the user types in user.go: the active editor stays user.go
// and every typed character lands there. Once the user has been idle for
// 2 seconds, following opens agent.go again.
//
// Runs the real openvscode-server and headless Chromium, like TestE2ERealVSCode:
//
//	LOOM_VSCODE_E2E=1 LOOM_VSCODE_TARBALL=<x64 tarball> LOOM_VSCODE_CHROME=<chrome> go test -run RegressOR14 ./internal/vscode
//
// Mutation: open preview (follow) messages without the typing check and
// with preserveFocus false in loom-bridge's openFile → red.
func TestRegressOR14FollowNeverStealsTheEditor(t *testing.T) {
	if os.Getenv("LOOM_VSCODE_E2E") != "1" {
		t.Skip("set LOOM_VSCODE_E2E=1 (with LOOM_VSCODE_TARBALL and LOOM_VSCODE_CHROME)")
	}
	tarball, chrome := os.Getenv("LOOM_VSCODE_TARBALL"), os.Getenv("LOOM_VSCODE_CHROME")
	l := testEnv(t)
	if _, err := Install(l, tarball); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(os.Getenv("HOME"), "repo")
	os.MkdirAll(repo, 0755)
	userFile, agentFile := filepath.Join(repo, "user.go"), filepath.Join(repo, "agent.go")
	os.WriteFile(userFile, []byte("package repo\n\n"), 0644)
	os.WriteFile(agentFile, []byte("package repo\n\n// agent\n"), 0644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	ws := map[string][]Root{"w1": {{Path: repo, Name: "repo", Kind: "repo"}}}
	ts := newTestServer(t, Options{Roots: rootsOf(ws)})
	ctxName := "root:" + repo
	status, body, _ := ts.get("/api/vscode/url?ws=w1&context=" + ctxName + "&roots=" + repo)
	if status != 200 {
		t.Fatalf("url: %d %s", status, body)
	}
	var res struct{ URL, Scope string }
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatal(err)
	}
	page := ts.dialBridge("w1")
	readPage(t, page, "windows")

	port := freePort(t)
	cmd := exec.Command(chrome, "--no-proxy-server", "--no-sandbox", "--disable-gpu",
		fmt.Sprintf("--remote-debugging-port=%d", port), "--user-data-dir="+t.TempDir(), "--window-size=1440,900", "about:blank")
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !strings.EqualFold(name, "http_proxy") && !strings.EqualFold(name, "https_proxy") && !strings.EqualFold(name, "all_proxy") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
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
	c.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false})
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
	// From here the page socket is only written; drain what loomd pushes.
	go func() {
		for {
			if _, _, err := page.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	activeTab := `(() => { const t = document.querySelector('.tab.active .label-name'); return t ? t.textContent.trim() : ''; })()`

	// The user opens user.go and clicks into it.
	pageWrite(map[string]any{"type": "open", "context": ctxName, "path": userFile, "line": 3})
	c.waitTrue("user.go open", activeTab+` === 'user.go'`, 30*time.Second)
	c.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": 700, "y": 400, "button": "left", "clickCount": 1})
	c.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": 700, "y": 400, "button": "left", "clickCount": 1})
	c.waitTrue("editor focus", `!!document.activeElement && !!document.activeElement.closest('.monaco-editor')`, 10*time.Second)

	// The Agent writes agent.go every 300 ms and the page follows it, while
	// the user types a character every 100 ms for 4 seconds.
	stop := make(chan struct{})
	agentDone := make(chan int)
	go func() {
		n := 0
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				agentDone <- n
				return
			case <-tick.C:
				n++
				f, _ := os.OpenFile(agentFile, os.O_APPEND|os.O_WRONLY, 0644)
				fmt.Fprintf(f, "// change %d\n", n)
				f.Close()
				b, _ := json.Marshal(map[string]any{"type": "open", "context": ctxName, "window": windowID, "folders": pageFolders, "path": agentFile, "preview": true})
				page.Write(context.Background(), websocket.MessageText, b)
			}
		}
	}()
	var stolen []string
	const typed = 40
	for i := 0; i < typed; i++ {
		c.call("Input.insertText", map[string]any{"text": "k"})
		time.Sleep(100 * time.Millisecond)
		if tab := c.evalString(activeTab); tab != "user.go" {
			stolen = append(stolen, fmt.Sprintf("%dms:%s", i*100, tab))
		}
	}
	close(stop)
	follows := <-agentDone
	c.shot("/tmp/loom-vscode-or14-typing.png")
	if follows < 10 {
		t.Fatalf("only %d follow opens were sent", follows)
	}
	if len(stolen) > 0 {
		t.Fatalf("following the Agent took the editor while the user typed: %v", stolen)
	}
	text := c.evalString(`(() => { const e = document.activeElement && document.activeElement.closest('.monaco-editor'); return e ? e.querySelector('.view-lines').innerText : ''; })()`)
	if got := strings.Count(text, "k") - strings.Count("package repo", "k"); got != typed || !strings.Contains(text, strings.Repeat("k", typed)) {
		t.Fatalf("%d of %d typed characters are in user.go: %q", got, typed, text)
	}

	// Idle for 2 seconds: following works again (as a preview, focus kept).
	time.Sleep(2500 * time.Millisecond)
	pageWrite(map[string]any{"type": "open", "context": ctxName, "path": agentFile, "preview": true})
	c.waitTrue("agent.go followed after the user stopped typing", activeTab+` === 'agent.go'`, 15*time.Second)
	c.shot("/tmp/loom-vscode-or14-follow.png")
}

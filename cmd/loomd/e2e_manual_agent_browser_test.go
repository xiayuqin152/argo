package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Private real-browser acceptance: the real binary, real ptyd and the embedded
// page in headless Chromium, with fake CLI fixtures only (no model call). It
// covers the DOM lifecycle that the pure helpers cannot: delayed wrapper
// startup, two CLIs in one cwd, a pinned rename surviving observation, a
// workspace switch while a terminal refresh is in flight, and Ctrl+C cleanup.
func TestManualAgentBrowserDOM(t *testing.T) {
	// Runs alone before the parallel tests: web/dev/manual-agent-dom.mjs
	// waits for tab/sidebar labels and overview counts after native CLI
	// observations, which can trail under a loaded machine.
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	chrome := os.Getenv("LOOM_CHROME")
	if chrome == "" {
		home, _ := os.UserHomeDir()
		chrome = filepath.Join(home, ".cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell")
	}
	if info, err := os.Stat(chrome); err != nil || info.IsDir() {
		t.Skip("headless Chromium is not installed (set LOOM_CHROME)")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "web", "dev", "manual-agent-dom.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Fatal(err)
	}

	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	bin := filepath.Join(home, "bin")
	a, b := filepath.Join(home, "a"), filepath.Join(home, "b")
	for _, dir := range []string{a, b, bin, filepath.Join(home, ".codex", "sessions", "fixture")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	codexID := "01a191b3-fd10-7ea1-8ee9-e6ed6176c0de"
	claudeID := "11111111-2222-3333-4444-5555555555aa"
	put := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(home, ".codex", "sessions", "fixture", "rollout-"+codexID+".jsonl"),
		`{"type":"session_meta","payload":{"id":"`+codexID+`","cwd":"`+a+`"}}`+"\n"+
			`{"type":"event_msg","timestamp":"2026-11-01T00:00:01Z","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":1234},"model_context_window":8000}}}`+"\n", 0600)
	put(filepath.Join(home, ".codex", "session_index.jsonl"), `{"id":"`+codexID+`","thread_name":"浏览器 Codex"}`+"\n", 0600)
	claudeTrans := filepath.Join(home, ".claude", "projects", browserProjectPath(a), claudeID+".jsonl")
	os.MkdirAll(filepath.Dir(claudeTrans), 0755)
	put(claudeTrans,
		`{"type":"user","sessionId":"`+claudeID+`","cwd":"`+a+`","message":{"content":"hi"}}`+"\n"+
			`{"type":"assistant","sessionId":"`+claudeID+`","cwd":"`+a+`","timestamp":"2026-11-01T00:00:01Z","message":{"usage":{"input_tokens":10,"output_tokens":5},"content":[{"type":"text","text":"ok"}]}}`+"\n"+
			`{"type":"ai-title","sessionId":"`+claudeID+`","aiTitle":"浏览器 Claude"}`+"\n", 0600)
	// Fake TUIs: hold the native record (codex), then read stdin in raw mode
	// and exit on Ctrl+C, like a real interactive CLI.
	tui := "saved=$(stty -g)\nstty raw -echo\nctrl=$(printf '\\003')\nwhile :; do\n  c=$(dd bs=1 count=1 2>/dev/null)\n  [ \"$c\" = \"$ctrl\" ] && break\ndone\nstty \"$saved\"\nexit 0\n"
	put(filepath.Join(bin, "codex"), "#!/bin/sh\nexec 3>>\"$HOME/.codex/sessions/fixture/rollout-$1.jsonl\"\n"+tui, 0755)
	put(filepath.Join(bin, "codex-slow"), "#!/bin/sh\nsleep 10.5\nexec \"$HOME/bin/codex\" \"$@\"\n", 0755)
	put(filepath.Join(bin, "claude"), "#!/bin/sh\n"+tui, 0755)

	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	var wsA, wsB struct {
		ID string `json:"id"`
	}
	if c := e.project("Browser A", []string{a}, &wsA); c != http.StatusOK {
		t.Fatalf("workspace A: %d", c)
	}
	if c := e.project("Browser B", []string{b}, &wsB); c != http.StatusOK {
		t.Fatalf("workspace B: %d", c)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	// Screenshots stay inside this test's private temp dir by default, so any
	// UID can run the test without a shared/root-owned path. Set
	// LOOM_MANUAL_AGENT_SHOTS to an existing writable directory only when a
	// human wants to keep the artifacts; nothing is hardcoded to a user or task.
	shotsDir := t.TempDir()
	if dir := os.Getenv("LOOM_MANUAL_AGENT_SHOTS"); dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatalf("LOOM_MANUAL_AGENT_SHOTS: %v", err)
		}
		shotsDir = dir
	}
	shots := filepath.Join(shotsDir, "manual-agent")
	cmd := exec.CommandContext(ctx, node, script,
		"--base", fmt.Sprintf("http://127.0.0.1:%d", e.port()),
		"--token", e.token,
		"--home", home,
		"--ws-a", wsA.ID,
		"--ws-b", wsB.ID,
		"--cwd-a", a,
		"--codex-id", codexID,
		"--claude-id", claudeID,
		"--shots", shots,
	)
	cmd.Env = append(os.Environ(), "LOOM_CHROME="+chrome)
	output, runErr := cmd.CombinedOutput()
	t.Logf("browser output:\n%s", output)
	if runErr != nil {
		for _, name := range []string{"loomd.log", "ptyd.log"} {
			if b, err := os.ReadFile(filepath.Join(e.base, "state", "loom", name)); err == nil {
				t.Logf("--- %s ---\n%s", name, b)
			}
		}
		t.Fatalf("browser DOM flow: %v", runErr)
	}
	if !strings.Contains(string(output), "MANUAL_AGENT_DOM_OK") {
		t.Fatalf("browser flow did not report success:\n%s", output)
	}
	t.Logf("screenshots: %s-*.png", shots)
}

// browserProjectPath mirrors providers.ClaudeProjectPath for fixtures.
func browserProjectPath(cwd string) string {
	var b strings.Builder
	for _, r := range cwd {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

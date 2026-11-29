package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fake Claude CLI that emits the hook events and transcript records a real
// one writes, one behaviour per working directory name (no model call):
//
//	clear      finishes a turn, then /clear moves it to a new session (#1)
//	interrupt  Esc during a command: only a transcript record, no hook (#3 #4)
//	apierror   the last API retry fails: only transcript records (#3 #4)
//	resume     a resumed session whose old turn died mid-way (#5)
const auditFakeClaude = `#!/bin/sh
SCEN=$(basename "$PWD")
SID=; RES=
while [ $# -gt 0 ]; do
  case "$1" in --session-id) SID=$2; shift;; --resume) RES=$2; shift;; esac
  shift
done
P="$HOME/.claude/projects/$(printf %s "$PWD" | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$P"
now() { date -u +%Y-%m-%dT%H:%M:%S.000Z; }
hook() { printf '{"hook_event_name":"%s","session_id":"%s","transcript_path":"%s/%s.jsonl","source":"%s","cwd":"%s"}' "$1" "$2" "$P" "$2" "$3" "$PWD" | "$LOOMD" hook; }
prompt() { printf '{"type":"user","timestamp":"%s","uuid":"u%s","message":{"role":"user","content":"%s"}}\n' "$(now)" "$RANDOM" "$2" >> "$P/$1.jsonl"; }
reply() { printf '{"type":"assistant","timestamp":"%s","uuid":"a%s","message":{"role":"assistant","stop_reason":"%s","content":[%s]}}\n' "$(now)" "$RANDOM" "$2" "$3" >> "$P/$1.jsonl"; }
raw() { printf '%s\n' "$2" >> "$P/$1.jsonl"; }
TOOL='{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"sleep 100"}}'
printf 'fake claude %s\n' "$SCEN"
case "$SCEN" in
clear)
  S1=$SID; S2=22222222-2222-4222-8222-222222222222
  hook SessionStart $S1 startup
  prompt $S1 "第一个问题"; hook UserPromptSubmit $S1
  sleep 1; reply $S1 end_turn '{"type":"text","text":"好的"}'; hook Stop $S1
  while [ ! -e "$HOME/go-clear" ]; do sleep 0.2; done
  hook SessionStart $S2 clear
  prompt $S2 "清屏后的问题"; hook UserPromptSubmit $S2
  sleep 1; reply $S2 tool_use "$TOOL"
  ;;
interrupt)
  hook SessionStart $SID startup
  prompt $SID "跑一个很久的命令"; hook UserPromptSubmit $SID
  sleep 1; reply $SID tool_use "$TOOL"
  sleep 2; raw $SID "{\"type\":\"user\",\"timestamp\":\"$(now)\",\"uuid\":\"ui\",\"message\":{\"role\":\"user\",\"content\":[{\"type\":\"text\",\"text\":\"[Request interrupted by user]\"}]}}"
  ;;
apierror)
  hook SessionStart $SID startup
  prompt $SID "请求一个会失败的接口"; hook UserPromptSubmit $SID
  sleep 2; raw $SID "{\"type\":\"system\",\"subtype\":\"api_error\",\"timestamp\":\"$(now)\",\"uuid\":\"e1\",\"retryAttempt\":10,\"maxRetries\":10,\"error\":{\"message\":\"API Error: 529 overloaded\"}}"
  ;;
resume)
  hook SessionStart $RES resume
  ;;
esac
exec sleep 600
`

// TestAgentAuditSidebarStates drives the real loomd, ptyd and page with that
// CLI and checks what the sidebar shows for each run (docs: Agent audit #1,
// #3, #4, #5). Screenshots go to LOOM_AUDIT_SHOTS (default: a private temp dir).
func TestAgentAuditSidebarStates(t *testing.T) {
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
	script, err := filepath.Abs(filepath.Join("..", "..", "web", "dev", "agents-audit-dom.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	put := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(e.base, "bin", "fakecc"), e.fakeCLI(auditFakeClaude), 0755)
	put(filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake","engine":"claude","command":"fakecc"}]}`, 0600)
	scenarios := []string{"clear", "interrupt", "apierror", "resume"}
	cwd := map[string]string{}
	var roots []string
	for _, s := range scenarios {
		cwd[s] = filepath.Join(home, s)
		if err := os.MkdirAll(cwd[s], 0755); err != nil {
			t.Fatal(err)
		}
		roots = append(roots, cwd[s])
	}
	// The session the resume run continues: its last turn died mid-way, long
	// ago, in a previous process.
	const resumeID = "33333333-3333-4333-8333-333333333333"
	put(filepath.Join(home, ".claude", "projects", browserProjectPath(cwd["resume"]), resumeID+".jsonl"),
		`{"type":"user","sessionId":"`+resumeID+`","cwd":"`+cwd["resume"]+`","timestamp":"2026-10-30T10:00:00.000Z","uuid":"r1","message":{"role":"user","content":"上次没做完的构建"}}`+"\n"+
			`{"type":"assistant","sessionId":"`+resumeID+`","timestamp":"2026-10-30T10:00:01.000Z","uuid":"r2","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t9","name":"Bash","input":{"command":"make"}}]}}`+"\n", 0600)

	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("audit", roots, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}

	terminals := map[string]string{}
	for _, s := range []string{"clear", "interrupt", "apierror"} {
		var tm term
		if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": cwd[s], "profile": "Fake", "context": "root:" + cwd[s]}, &tm); c != http.StatusOK || tm.Agent == nil {
			t.Fatalf("%s agent: %d %+v", s, c, tm)
		}
		terminals[s] = tm.ID
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/sessions/"+resumeID+"/resume", map[string]any{"ws": ws.ID, "engine": "claude", "profile": "Fake"}, &tm); c != http.StatusOK {
		t.Fatalf("resume session: %d", c)
	}
	terminals["resume"] = tm.ID

	type card struct {
		Terminal string `json:"terminal"`
		Title    string `json:"title"`
		State    string `json:"state"`
		Text     string `json:"stateText"`
		Stuck    *struct {
			Suspected bool `json:"suspected"`
		} `json:"stuck"`
	}
	cards := func() map[string]card {
		var list []card
		e.api(http.MethodGet, "/api/agents?ws="+ws.ID, nil, &list)
		byTerminal := map[string]card{}
		for _, c := range list {
			byTerminal[c.Terminal] = c
		}
		return byTerminal
	}
	waitCard := func(scenario, what string, ok func(card) bool) card {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			c, found := cards()[terminals[scenario]]
			if found && ok(c) {
				return c
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s; card now %+v (found=%v)", scenario, what, c, found)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	// #1: after /clear the run follows the new session.
	waitCard("clear", "finished first turn", func(c card) bool { return c.State == "done" && strings.Contains(c.Title, "第一个问题") })
	if err := os.WriteFile(filepath.Join(home, "go-clear"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitCard("clear", "follows /clear into the new session", func(c card) bool { return c.State == "working" && strings.Contains(c.Title, "清屏后的问题") })
	// #3/#4: an interrupt and a failed final retry are visible without hooks.
	waitCard("interrupt", "Esc ends the turn", func(c card) bool { return c.State == "done" && c.Text == "已中断" })
	waitCard("apierror", "last retry failed", func(c card) bool { return c.State == "error" })
	// #5: a resumed session retains the interrupted previous turn.
	time.Sleep(3 * time.Second)
	waitCard("resume", "interrupted in the new process", func(c card) bool {
		return c.State == "done" && c.Text == "已中断" && (c.Stuck == nil || !c.Stuck.Suspected)
	})

	expect := map[string]map[string]string{}
	for s, id := range terminals {
		c := cards()[id]
		expect[id] = map[string]string{"scenario": s, "state": c.Text, "title": c.Title}
	}
	shots := os.Getenv("LOOM_AUDIT_SHOTS")
	if shots == "" {
		shots = t.TempDir()
	}
	if err := os.MkdirAll(shots, 0755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(expect)
	expectFile := filepath.Join(e.base, "expect.json")
	if err := os.WriteFile(expectFile, b, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, script, "--base", fmt.Sprintf("http://127.0.0.1:%d", e.port()), "--token", e.token, "--ws", ws.ID, "--expect", expectFile, "--shots", filepath.Join(shots, "agents-audit"))
	cmd.Env = append(os.Environ(), "LOOM_CHROME="+chrome)
	output, runErr := cmd.CombinedOutput()
	t.Logf("browser output:\n%s", output)
	if runErr != nil || !strings.Contains(string(output), "AGENTS_AUDIT_DOM_OK") {
		t.Fatalf("browser: %v", runErr)
	}
}

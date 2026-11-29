package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/testisolate"
)

// TestClaudeNativeTrustConfirmE2E is the real-Claude acceptance path. It is
// opt-in because a developer machine may not have the pinned Claude build,
// but when LOOM_REAL_CLAUDE is set it runs the real binary through loomd's
// normal createAgent -> ptyd -> _agent -> Claude path. No model request is
// made: the provider base URL is a dead loopback endpoint and no prompt is
// submitted.
func TestClaudeNativeTrustConfirmE2E(t *testing.T) {
	realClaude := os.Getenv("LOOM_REAL_CLAUDE")
	if realClaude == "" {
		t.Skip("set LOOM_REAL_CLAUDE to the real Claude executable to run this acceptance test")
	}
	if _, err := os.Stat(realClaude); err != nil {
		t.Fatalf("LOOM_REAL_CLAUDE: %v", err)
	}
	e := newE2E(t)
	defer func() {
		for _, name := range []string{"loomd.log", "ptyd.log"} {
			b, _ := os.ReadFile(filepath.Join(e.base, "state", "loom", name))
			if len(b) > 0 {
				t.Logf("--- %s ---\n%s", name, b)
			}
		}
	}()
	repo := filepath.Join(e.base, "repo")
	repo2 := filepath.Join(e.base, "repo-wrapper")
	repoResume := filepath.Join(e.base, "repo-resume")
	gitRepo := func(dir string) {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		git("init", "-q")
		git("config", "user.email", "fixture@example.invalid")
		git("config", "user.name", "Fixture")
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("fixture\n"), 0644); err != nil {
			t.Fatal(err)
		}
		git("add", "a.txt")
		git("commit", "-qm", "init")
	}
	gitRepo(repo)
	gitRepo(repo2)
	gitRepo(repoResume)

	cfgDir := filepath.Join(e.base, "claude-config")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	const key = "sk-ant-api03-fixture-round4-not-a-real-key"
	global := map[string]any{
		"hasCompletedOnboarding": true, "theme": "dark", "numStartups": 3,
		"customApiKeyResponses": map[string]any{"approved": []string{key[len(key)-20:]}, "rejected": []string{}},
	}
	b, _ := json.Marshal(global)
	if err := os.WriteFile(filepath.Join(cfgDir, ".claude.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	const resumeID = "44444444-5555-4666-8777-888888888888"
	resumeDir := filepath.Join(cfgDir, "projects", strings.ReplaceAll(repoResume, "/", "-"))
	if err := os.MkdirAll(resumeDir, 0700); err != nil {
		t.Fatal(err)
	}
	resumeRecords := []map[string]any{
		{"type": "user", "sessionId": resumeID, "cwd": repoResume, "timestamp": "2026-11-01T00:00:00Z",
			"message": map[string]any{"role": "user", "content": "fixture resume prompt"}},
		{"type": "assistant", "sessionId": resumeID, "cwd": repoResume, "timestamp": "2026-11-01T00:00:01Z",
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "fixture resume reply"}}}},
	}
	var resumeJSONL strings.Builder
	for _, rec := range resumeRecords {
		line, _ := json.Marshal(rec)
		resumeJSONL.Write(line)
		resumeJSONL.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(resumeDir, resumeID+".jsonl"), []byte(resumeJSONL.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realClaude, filepath.Join(e.base, "bin", "claude-fixture")); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(e.base, "bin", "claude-wrapper")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+realClaude+" \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	profiles := map[string]any{
		"gateway": map[string]any{"listen": "127.0.0.1:0"},
		"profiles": []any{
			map[string]any{"name": "Real Claude", "engine": "claude", "command": "claude-fixture"},
			map[string]any{"name": "Wrapper Claude", "engine": "claude", "command": "claude-wrapper"},
		},
	}
	b, _ = json.Marshal(profiles)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	e.env = []string{
		"HOME=" + filepath.Join(e.base, "home"),
		"XDG_STATE_HOME=" + filepath.Join(e.base, "state"),
		"XDG_CONFIG_HOME=" + filepath.Join(e.base, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(e.base, "cache"),
		"XDG_DATA_HOME=" + filepath.Join(e.base, "data"),
		"XDG_RUNTIME_DIR=" + filepath.Join(e.base, "runtime"),
		"PATH=" + testisolate.Path(filepath.Join(e.base, "bin")),
		"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=C.UTF-8",
		"CLAUDE_CONFIG_DIR=" + cfgDir,
		"ANTHROPIC_API_KEY=" + key,
		"ANTHROPIC_BASE_URL=http://127.0.0.1:9",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1", "DISABLE_TELEMETRY=1", "DISABLE_ERROR_REPORTING=1",
		"NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost",
	}
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatalf("token: %v %s", err, out)
	}
	e.token = strings.TrimSpace(out)
	var ws struct {
		ID string `json:"id"`
	}
	if code := e.project("claude-trust", []string{repo, repo2, repoResume}, &ws); code != http.StatusOK {
		t.Fatalf("workspace: %d", code)
	}
	var term struct {
		ID    string `json:"id"`
		Agent *struct {
			Run string `json:"run"`
		} `json:"agent"`
	}
	if code := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": repo, "profile": "Real Claude"}, &term); code != http.StatusOK || term.Agent == nil {
		t.Fatalf("agent: %d %+v", code, term)
	}
	conn := e.attach(term.ID)
	defer conn.CloseNow()
	// The trust screen itself must disappear and the normal composer appear.
	screen := e.readClaudeComposer(t, conn, 25*time.Second)
	if !strings.Contains(screen, "auto mode on") && !strings.Contains(screen, "bypass permissions on") && !strings.Contains(screen, "? for shortcuts") {
		t.Fatalf("native Claude did not reach the composer: %q", screen)
	}
	// Native Claude's own writer must have persisted trust for this selected
	// directory; Loom did not write this file.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var cfg struct {
			Projects map[string]map[string]any `json:"projects"`
		}
		b, err := os.ReadFile(filepath.Join(cfgDir, ".claude.json"))
		if err == nil && json.Unmarshal(b, &cfg) == nil {
			if cfg.Projects[repo]["hasTrustDialogAccepted"] == true {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("native Claude did not persist trust for %s: %s", repo, b)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// A second launch into the trusted directory goes straight to the
	// composer; it is not a trust dialog and must not receive another
	// confirmation.
	var second struct {
		ID    string `json:"id"`
		Agent *struct {
			Run string `json:"run"`
		} `json:"agent"`
	}
	if code := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": repo, "profile": "Real Claude"}, &second); code != http.StatusOK || second.Agent == nil {
		t.Fatalf("second agent: %d %+v", code, second)
	}
	conn2 := e.attach(second.ID)
	defer conn2.CloseNow()
	screen2 := e.readClaudeComposer(t, conn2, 25*time.Second)
	if strings.Contains(screen2, "Accessing workspace:") || strings.Contains(screen2, "Yes, I trust this folder") {
		t.Fatalf("already-trusted launch saw a trust dialog again: %q", screen2)
	}
	// The already-trusted launch must not have produced another native trust stage.
	ptydLog, _ := os.ReadFile(filepath.Join(e.base, "state", "loom", "ptyd.log"))
	if got := strings.Count(string(ptydLog), "native trust stage 2 terminal="); got != 1 {
		t.Fatalf("already-trusted launch injected trust input; ptyd log count=%d\n%s", got, ptydLog)
	}

	// A controlled wrapper that execs the same Claude binary is the same
	// native startup contract: untrusted wrapper directory gets one native
	// confirmation, then the composer.
	var wrapped struct {
		ID    string `json:"id"`
		Agent *struct {
			Run string `json:"run"`
		} `json:"agent"`
	}
	if code := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": repo2, "profile": "Wrapper Claude"}, &wrapped); code != http.StatusOK || wrapped.Agent == nil {
		t.Fatalf("wrapper agent: %d %+v", code, wrapped)
	}
	conn3 := e.attach(wrapped.ID)
	defer conn3.CloseNow()
	screen3 := e.readClaudeComposer(t, conn3, 25*time.Second)
	if !strings.Contains(screen3, "auto mode on") && !strings.Contains(screen3, "bypass permissions on") && !strings.Contains(screen3, "? for shortcuts") {
		t.Fatalf("wrapper Claude did not reach the composer: %q", screen3)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		var cfg struct {
			Projects map[string]map[string]any `json:"projects"`
		}
		b, err := os.ReadFile(filepath.Join(cfgDir, ".claude.json"))
		if err == nil && json.Unmarshal(b, &cfg) == nil && cfg.Projects[repo2]["hasTrustDialogAccepted"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("wrapper Claude did not persist trust for %s: %s", repo2, b)
		}
		time.Sleep(50 * time.Millisecond)
	}
	ptydLog, _ = os.ReadFile(filepath.Join(e.base, "state", "loom", "ptyd.log"))
	if got := strings.Count(string(ptydLog), "native trust stage 2 terminal="); got != 2 {
		t.Fatalf("wrapper launch should add exactly one native trust stage; count=%d\n%s", got, ptydLog)
	}

	// Resuming an untrusted directory takes the same native startup dialog.
	// The synthetic transcript is enough for the native resume; it contains
	// no model request and no real user session.
	var resumed struct {
		ID    string `json:"id"`
		Agent *struct {
			Run string `json:"run"`
		} `json:"agent"`
	}
	if code := e.api(http.MethodPost, "/api/sessions/"+resumeID+"/resume",
		map[string]any{"ws": ws.ID, "engine": "claude", "profile": "Real Claude"}, &resumed); code != http.StatusOK || resumed.Agent == nil {
		t.Fatalf("resume: %d %+v", code, resumed)
	}
	conn4 := e.attach(resumed.ID)
	defer conn4.CloseNow()
	screen4 := e.readClaudeComposer(t, conn4, 25*time.Second)
	if !strings.Contains(screen4, "auto mode on") && !strings.Contains(screen4, "bypass permissions on") && !strings.Contains(screen4, "? for shortcuts") {
		t.Fatalf("resumed Claude did not reach the composer: %q", screen4)
	}
	if !strings.Contains(screen4, "fixture") || !strings.Contains(screen4, "reply") {
		t.Fatalf("resumed Claude did not load the synthetic transcript: %q", screen4)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		var cfg struct {
			Projects map[string]map[string]any `json:"projects"`
		}
		b, err := os.ReadFile(filepath.Join(cfgDir, ".claude.json"))
		if err == nil && json.Unmarshal(b, &cfg) == nil && cfg.Projects[repoResume]["hasTrustDialogAccepted"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resumed Claude did not persist trust for %s: %s", repoResume, b)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *e2e) readClaudeComposer(t *testing.T, conn *websocket.Conn, timeout time.Duration) string {
	t.Helper()
	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for Claude composer: %v; got %q", err, out.String())
		}
		if kind == websocket.MessageBinary {
			out.Write(data)
		}
		s := out.String()
		// bypass mode renders its own footer; the ordinary composers render
		// "auto mode on" or "? for shortcuts".
		if strings.Contains(s, "auto mode on") || strings.Contains(s, "bypass permissions on") || strings.Contains(s, "? for shortcuts") {
			return s
		}
	}
}

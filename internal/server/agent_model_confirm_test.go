package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestWaitClaudeModelOutputAutoConfirmsCacheDialogOnce(t *testing.T) {
	oldWait := modelSwitchWait
	modelSwitchWait = 3 * time.Second
	t.Cleanup(func() { modelSwitchWait = oldWait })

	var confirms atomic.Int32
	var polls atomic.Int32
	req := httptest.NewRequest(http.MethodPost, "/api/agents/run-1/model", nil)
	out, ok, cancelled := waitClaudeModelOutput(req, func() (string, bool) {
		polls.Add(1)
		if confirms.Load() >= 1 && polls.Load() >= 3 {
			return "Set model to claude-sonnet-4-6 for this session only", true
		}
		return "", false
	}, func() (string, bool) {
		confirms.Add(1)
		return "", true
	})
	if cancelled || !ok {
		t.Fatalf("waitClaudeModelOutput = (%q, %v, %v), want ok", out, ok, cancelled)
	}
	if !strings.HasPrefix(out, "Set model to") {
		t.Fatalf("out = %q, want Set model to prefix", out)
	}
	if got := confirms.Load(); got != 1 {
		t.Fatalf("confirm called %d times, want exactly 1", got)
	}
}

func TestWaitClaudeModelOutputFailsFastOnHookAsk(t *testing.T) {
	oldWait := modelSwitchWait
	modelSwitchWait = 5 * time.Second
	t.Cleanup(func() { modelSwitchWait = oldWait })

	req := httptest.NewRequest(http.MethodPost, "/api/agents/run-1/model", nil)
	start := time.Now()
	out, ok, cancelled := waitClaudeModelOutput(req, func() (string, bool) {
		return "", false
	}, func() (string, bool) {
		return "PreModelSwitch hook 需要确认，请在终端中完成模型切换", false
	})
	if cancelled || !ok {
		t.Fatalf("waitClaudeModelOutput = (%q, %v, %v), want immediate notice", out, ok, cancelled)
	}
	if !strings.Contains(out, "PreModelSwitch") {
		t.Fatalf("out = %q, want PreModelSwitch notice", out)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("hook ask did not fail fast: took %v", elapsed)
	}
}

func TestWaitClaudeModelOutputRespectsContextCancel(t *testing.T) {
	oldWait := modelSwitchWait
	modelSwitchWait = 5 * time.Second
	t.Cleanup(func() { modelSwitchWait = oldWait })

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/api/agents/run-1/model", nil).WithContext(ctx)
	cancel()
	_, ok, cancelled := waitClaudeModelOutput(req, func() (string, bool) { return "", false }, nil)
	if !cancelled || ok {
		t.Fatalf("expected cancelled=true, ok=false; got ok=%v cancelled=%v", ok, cancelled)
	}
}

func TestConfirmClaudeModelSwitchGuardsScreenAndSendsSingleEnter(t *testing.T) {
	oldScreen := modelSwitchScreen
	t.Cleanup(func() { modelSwitchScreen = oldScreen })

	// 1. PreModelSwitch hook screen fails fast without touching PTY.
	s := &Server{PTY: &ptyd.Client{}}
	modelSwitchScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{
			"Switch model?",
			"A PreModelSwitch hook asked you to confirm",
			"❯ 1. Yes, switch to claude-opus-4-6",
			"  2. No, go back",
		}}, nil
	}
	msg, confirmed := s.confirmClaudeModelSwitch("term-1", "run-1", nil)
	if confirmed || !strings.Contains(msg, "PreModelSwitch") {
		t.Fatalf("hook screen = (%q, %v), want hook notice and confirmed=false", msg, confirmed)
	}

	// 2. Usage credits consent fails fast without touching PTY.
	modelSwitchScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ 1. Continue with usage credits",
			"  2. Stay on Sonnet",
		}}, nil
	}
	msg, confirmed = s.confirmClaudeModelSwitch("term-1", "run-1", nil)
	if confirmed || !strings.Contains(msg, "计费") {
		t.Fatalf("credits screen = (%q, %v), want billing notice and confirmed=false", msg, confirmed)
	}

	// 3. Normal idle screen returns empty/false.
	modelSwitchScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"❯ "}}, nil
	}
	msg, confirmed = s.confirmClaudeModelSwitch("term-1", "run-1", nil)
	if msg != "" || confirmed {
		t.Fatalf("idle screen = (%q, %v), want empty/false", msg, confirmed)
	}
}

func TestAgentModelEndpointAutoConfirmsSwitchDialog(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	oldScreen := modelSwitchScreen
	oldWait := modelSwitchWait
	modelSwitchWait = 5 * time.Second
	t.Cleanup(func() {
		modelSwitchScreen = oldScreen
		modelSwitchWait = oldWait
	})

	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	bin := filepath.Dir(e.s.Exe)
	dialogFlag := filepath.Join(e.home, "model-dialog-open")
	confirmLog := filepath.Join(e.home, "model-confirmed")
	fakeCC := `#!/bin/sh
printf 'ready\n'
waiting_confirm=0
while IFS= read -r line; do
  if [ "$waiting_confirm" = "1" ]; then
    waiting_confirm=0
    rm -f "` + dialogFlag + `"
    printf 'confirmed\n' >> "` + confirmLog + `"
    now=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
    printf '{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"%s"}\n' "$now" >> "$(cat "$HOME/transcript-path")"
    continue
  fi
  case "$line" in *"/model "*)
    waiting_confirm=1
    printf 'open\n' > "` + dialogFlag + `";;
  esac
done
`
	writeExec(t, filepath.Join(bin, "fakecc"), fakeCC)

	modelSwitchScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		if _, err := os.Stat(dialogFlag); err == nil {
			return ptyd.Screen{Lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"This conversation is cached for the current model. Switching to claude-sonnet-4-6 means the full history gets re-read.",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Enter to confirm · Esc to cancel",
			}}, nil
		}
		return idleScreen, nil
	}

	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
	write(t, filepath.Join(e.home, "transcript-path"), transcript)
	write(t, transcript, `{"type":"user","uuid":"u1","timestamp":"2026-12-08T00:00:00Z","message":{"role":"user","content":"hi"}}`+"\n")
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup", "transcript_path": transcript})
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID, "transcript_path": transcript})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })

	origin := managedOrigin(m)
	var res modelSwitch
	e.api(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{
		"model":  "claude-sonnet-4-6",
		"resume": false,
		"target": origin,
	}, &res)
	if !res.Switched || res.Model != "claude-sonnet-4-6" {
		t.Fatalf("model switch result = %+v, want Switched=true Model=claude-sonnet-4-6", res)
	}
	confirmedRaw, err := os.ReadFile(confirmLog)
	if err != nil || strings.TrimSpace(string(confirmedRaw)) != "confirmed" {
		t.Fatalf("expected single Enter confirmation written to PTY, got %q (err=%v)", confirmedRaw, err)
	}
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	var confirmCalls atomic.Int32
	req := httptest.NewRequest(http.MethodPost, "/api/agents/run-1/model", nil)
	out, ok, cancelled := waitClaudeModelOutput(req, func() (string, bool) {
		polls.Add(1)
		if confirms.Load() >= 1 && polls.Load() >= 3 {
			return "Set model to claude-sonnet-4-6 for this session only", true
		}
		return "", false
	}, func(allowConfirm bool) (string, bool) {
		confirmCalls.Add(1)
		if !allowConfirm {
			return "", false
		}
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
		t.Fatalf("confirm entered %d times, want exactly 1", got)
	}
	if got := confirmCalls.Load(); got < 2 {
		t.Fatalf("confirm observer called %d times, want >= 2 so post-confirm hook/consent prompts are checked", got)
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
	}, func(bool) (string, bool) {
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

func TestWaitClaudeModelOutputCancelDuringPollSkipsConfirmation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agents/run-1/model", nil)
	_, ok, cancelled := waitClaudeModelOutput(req, func() (string, bool) {
		cancel()
		return "", false
	}, func(bool) (string, bool) {
		t.Fatal("cancelled model request attempted confirmation")
		return "", false
	})
	if !cancelled || ok {
		t.Fatalf("waitClaudeModelOutput returned ok=%v cancelled=%v", ok, cancelled)
	}
}

func TestConfirmClaudeModelSwitchGuardsScreenAndSendsSingleEnter(t *testing.T) {
	oldScreen := modelSwitchScreen
	t.Cleanup(func() { modelSwitchScreen = oldScreen })

	// 1. PreModelSwitch hook screen fails fast without touching PTY.
	s := &Server{PTY: &ptyd.Client{}}

	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{
			"Switch model?",
			"A PreModelSwitch hook asked you to confirm",
			"❯ 1. Yes, switch to claude-opus-4-6",
			"  2. No, go back",
		}}, nil
	}
	msg, confirmed := s.confirmClaudeModelSwitch(t.Context(), "term-1", modelSwitchTarget{}, true)
	if confirmed || !strings.Contains(msg, "PreModelSwitch") {
		t.Fatalf("hook screen = (%q, %v), want hook notice and confirmed=false", msg, confirmed)
	}

	// 2. Usage credits consent fails fast without touching PTY.
	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{
			"Opus now runs on usage credits. Switch models?",
			"❯ 1. Continue with usage credits",
			"  2. Stay on Sonnet",
		}}, nil
	}
	msg, confirmed = s.confirmClaudeModelSwitch(t.Context(), "term-1", modelSwitchTarget{}, true)
	if confirmed || !strings.Contains(msg, "计费") {
		t.Fatalf("credits screen = (%q, %v), want billing notice and confirmed=false", msg, confirmed)
	}

	// 3. Normal idle screen returns empty/false.
	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"❯ "}}, nil
	}
	msg, confirmed = s.confirmClaudeModelSwitch(t.Context(), "term-1", modelSwitchTarget{}, true)
	if msg != "" || confirmed {
		t.Fatalf("idle screen = (%q, %v), want empty/false", msg, confirmed)
	}
}

func TestModelConfirmationRechecksPromptAfterHello(t *testing.T) {
	for _, mode := range []string{"managed", "manual"} {
		t.Run(mode, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			s.submitLocks = map[string]*submitLock{term.ID: {}}
			command := newModelSwitchTarget(managedOrigin(m), m.LaunchID, providers.RunTranscript(m))
			want := "计费"
			lines := []string{"Opus now runs on usage credits. Switch models?", "❯ 1. Continue with usage credits", "  2. Stay on Sonnet"}
			var gotTerminal, hello atomic.Bool
			var checked, scanned bool
			if mode == "manual" {
				origin := stubManualModel(t)
				term.Agent, term.PID = nil, origin.PID
				_, _, _, _, path := chatLiveUnmanagedIdentity(s, term)
				command = newModelSwitchTarget(origin, "", path)
				// The foreground lookup itself can outlive the cache prompt.
				foreground := chatForegroundProcesses
				chatForegroundProcesses = func(pid int) []providers.ForegroundProcess {
					scanned = checked
					return foreground(pid)
				}
				want = "PreModelSwitch"
				lines = []string{"Switch model?", "A PreModelSwitch hook asked you to confirm", "❯ 1. Yes, switch to Opus", "  2. No, go back"}
			}
			stubModelCachePrompt(t)
			cache := modelSwitchScreen
			modelSwitchScreen = func(c *ptyd.Client, ctx context.Context, id string) (ptyd.Screen, error) {
				checked = hello.Load()
				if checked && (mode == "managed" || scanned) {
					return ptyd.Screen{Lines: lines}, nil
				}
				return cache(c, ctx, id)
			}
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				hello.Store(gotTerminal.Load())
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				if req.Op != "get" {
					t.Errorf("unexpected %s %q", req.Op, req.Data)
				}
				gotTerminal.Store(true)
				return ptyd.Response{OK: true, Terminal: &term}
			})
			msg, confirmed := s.confirmClaudeModelSwitch(t.Context(), term.ID, command, true)
			if confirmed || !strings.Contains(msg, want) {
				t.Fatalf("confirmation = (%q, %v), want %s notice", msg, confirmed, want)
			}
		})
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

	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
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

	// A late hook rebinds this same run and ID during the final screen
	// read. Neither the cache confirmation nor the new record's output
	// belongs to the command we just sent.
	screen := modelSwitchScreen
	other := providers.ClaudeTranscriptPath(t.TempDir(), root, m.RootSessionID)
	reads := 0
	modelSwitchScreen = func(cl *ptyd.Client, ctx context.Context, term string) (ptyd.Screen, error) {
		sc, err := screen(cl, ctx, term)
		if providers.ClaudeModelSwitchPrompt(sc.Lines) == providers.ModelSwitchPromptConfirmCache {
			reads++
			if reads == 2 {
				write(t, other, `{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to another model</local-command-stdout>","timestamp":"`+time.Now().UTC().Format(time.RFC3339Nano)+`"}`+"\n")
				if err := store.Write(run, "binding.json", providers.Binding{SessionID: origin.Session, Transcript: other}); err != nil {
					t.Fatal(err)
				}
			}
		}
		return sc, err
	}
	modelSwitchWait = 2 * time.Second
	var changed modelSwitch
	e.api(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "claude-opus-4-6", "target": origin}, &changed)
	current, err := store.Manifest(run)
	if err != nil || reads < 2 || changed.Switched || changed.Resume != nil || providers.ProfileModel(current.Profile) != res.Model {
		t.Errorf("model followed a different home: reads=%d result=%+v model=%q err=%v", reads, changed, providers.ProfileModel(current.Profile), err)
	}
	stayLog(t, confirmLog, "confirmed\n", 100*time.Millisecond)
}

func TestTerminalModelRejectsReplacedRecordBeforeEnter(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.KnownEnterDelay = 500 * time.Millisecond
	r := newHandRig(t, timing)
	term, log := r.start(" --session-id " + r.id)
	origin, err := r.e.s.captureTerminalOrigin(term, 0)
	if err != nil {
		t.Fatal(err)
	}
	path := providers.ClaudeTranscriptPath(filepath.Join(r.e.home, ".claude"), r.root, r.id)
	write(t, path+".new", readFile(t, path))
	oldWait := modelSwitchWait
	modelSwitchWait = 200 * time.Millisecond
	t.Cleanup(func() { modelSwitchWait = oldWait })
	const id = "claude-opus-4-6"
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- r.e.do(http.MethodPost, "/api/terminals/"+term+"/model", map[string]any{"model": id, "target": origin}, bearer)
	}()
	paste := string(bracketedPaste("/model " + id))
	waitLog(t, log, paste)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	w := <-done
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "session_changed") || strings.Contains(w.Body.String(), "notSent") || r.read(log) != paste {
		t.Fatalf("model submitted to a replaced record: %d %s keys=%q", w.Code, w.Body, r.read(log))
	}
}

// Bug #19 (defect 4): after auto-confirming the cache dialog once, a subsequent
// PreModelSwitch hook ask or billing consent prompt must still fail fast instead
// of waiting out the full 30s timeout, and must never send a second Enter.
func TestWaitClaudeModelOutputFailsFastOnPostConfirmHookOrConsent(t *testing.T) {
	oldWait := modelSwitchWait
	modelSwitchWait = 5 * time.Second
	t.Cleanup(func() { modelSwitchWait = oldWait })

	cases := []struct {
		name     string
		afterMsg string
		wantSub  string
	}{
		{"hook-ask", "PreModelSwitch hook 需要确认，请在终端中完成模型切换", "PreModelSwitch"},
		{"billing-consent", "目标模型需要确认计费或额度授权，请在终端中完成确认", "计费"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var enters atomic.Int32
			var calls atomic.Int32
			req := httptest.NewRequest(http.MethodPost, "/api/agents/run-1/model", nil)
			start := time.Now()
			out, ok, cancelled := waitClaudeModelOutput(req, func() (string, bool) {
				return "", false
			}, func(allowConfirm bool) (string, bool) {
				n := calls.Add(1)
				if n == 1 {
					if !allowConfirm {
						t.Error("expected allowConfirm=true on first call")
					}
					enters.Add(1)
					return "", true
				}
				if allowConfirm {
					t.Error("expected allowConfirm=false after cache dialog was confirmed")
				}
				return tc.afterMsg, false
			})
			if cancelled || !ok || !strings.Contains(out, tc.wantSub) {
				t.Fatalf("post-confirm = (%q, %v, %v), want substring %q", out, ok, cancelled, tc.wantSub)
			}
			if enters.Load() != 1 {
				t.Fatalf("enters = %d, want 1", enters.Load())
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("post-confirm prompt did not fail fast: took %v", elapsed)
			}
		})
	}
}

// Bug #19 (defect 3): confirmClaudeModelSwitch must verify target.Matches(managedOrigin(cur))
// for managed runs before sending Enter, refusing if the run switched sessions meanwhile.
func TestConfirmClaudeModelSwitchChecksManagedTargetIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	oldScreen := modelSwitchScreen
	t.Cleanup(func() { modelSwitchScreen = oldScreen })

	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, _, _, inputLog := queueAgent(t, e, ws, a)
	info, err := e.s.agentTerminal(run)
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	staleTarget := managedOrigin(m)
	staleTarget.Session = "stale-session-id"

	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{
			"Switch model?",
			"This conversation is cached for the current model. Switching to claude-sonnet-4-6 means the full history gets re-read.",
			"❯ 1. Yes, switch to claude-sonnet-4-6",
			"  2. No, go back",
		}}, nil
	}

	msg, confirmed := e.s.confirmClaudeModelSwitch(t.Context(), info.ID, newModelSwitchTarget(staleTarget, m.LaunchID, providers.RunTranscript(m)), true)
	if msg != "" || confirmed {
		t.Fatalf("stale managed target confirmed = (%q, %v), want (\"\", false)", msg, confirmed)
	}
	if b, _ := os.ReadFile(inputLog); len(b) != 0 {
		t.Fatalf("stale managed target wrote bytes to PTY: %q", b)
	}

	// allowConfirm=false on cache dialog must not write Enter either.
	validTarget := managedOrigin(m)
	msg, confirmed = e.s.confirmClaudeModelSwitch(t.Context(), info.ID, newModelSwitchTarget(validTarget, m.LaunchID, providers.RunTranscript(m)), false)
	if msg != "" || confirmed {
		t.Fatalf("allowConfirm=false confirmed = (%q, %v), want (\"\", false)", msg, confirmed)
	}
	if b, _ := os.ReadFile(inputLog); len(b) != 0 {
		t.Fatalf("allowConfirm=false wrote bytes to PTY: %q", b)
	}
}

// Bug #19 (defects 1 & 2): managed /model must (a) refuse state.Working with
// 409 + notSent:true, (b) run draftHold even when target == nil and refuse
// unsent drafts with 409 + notSent:true, and (c) preserve an existing HeldAt
// interrupt hold so held queued messages are not auto-delivered when /model runs.
func TestManagedClaudeModelRefusesWorkingDraftAndPreservesHold(t *testing.T) {
	if isolate(t) {
		return
	}
	oldModelScreen := modelSwitchScreen
	oldWait := modelSwitchWait
	modelSwitchWait = 5 * time.Second
	t.Cleanup(func() {
		modelSwitchScreen = oldModelScreen
		modelSwitchWait = oldWait
	})

	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	bin := filepath.Dir(e.s.Exe)
	inputLog := filepath.Join(e.home, "model-in.log")
	fakeCC := `#!/bin/sh
printf 'ready\n'
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + inputLog + `"
  case "$line" in *"/model "*)
    now=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
    printf '{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"%s"}\n' "$now" >> "$(cat "$HOME/transcript-path")"
    ;;
  esac
done
`
	writeExec(t, filepath.Join(bin, "fakecc"), fakeCC)

	var currentScreen atomic.Pointer[ptyd.Screen]
	idle := idleScreen
	currentScreen.Store(&idle)
	t.Cleanup(swapResumeScreen(func(_ *Server, _ string) (ptyd.Screen, error) { return *currentScreen.Load(), nil }))
	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) { return *currentScreen.Load(), nil }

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

	// 1. While Working: refused with 409 + notSent:true, nothing written to PTY.
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID, "transcript_path": transcript})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	w := e.do(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "claude-sonnet-4-6", "resume": false}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("working /model status = %d %s, want 409", w.Code, w.Body)
	}
	var errBody map[string]any
	if json.Unmarshal(w.Body.Bytes(), &errBody) != nil || errBody["notSent"] != true {
		t.Fatalf("working /model body = %s, want notSent:true", w.Body)
	}
	if b, _ := os.ReadFile(inputLog); len(b) != 0 {
		t.Fatalf("working /model wrote to PTY: %q", b)
	}

	// 2. While Done with an unsent terminal draft and target == nil: refused with 409 + notSent:true.
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID, "transcript_path": transcript})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
	rule := strings.Repeat("─", 40)
	draftSc := ptyd.Screen{Lines: []string{rule, "❯ unsent user draft", rule}, CursorX: 19, CursorY: 1}
	currentScreen.Store(&draftSc)
	w = e.do(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "claude-sonnet-4-6", "resume": false}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("draft /model (target=nil) status = %d %s, want 409", w.Code, w.Body)
	}
	errBody = nil
	if json.Unmarshal(w.Body.Bytes(), &errBody) != nil || errBody["notSent"] != true {
		t.Fatalf("draft /model body = %s, want notSent:true", w.Body)
	}
	if b, _ := os.ReadFile(inputLog); len(b) != 0 {
		t.Fatalf("draft /model wrote to PTY: %q", b)
	}

	// 3. With empty prompt and an interrupt-held queued message: /model switches
	// cleanly while preserving HeldAt so the held queued message stays held.
	currentScreen.Store(&idle)
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	heldAt := time.Now().UTC()
	q.mu.Lock()
	q.doc.Items = append(q.doc.Items, queueItem{ID: "held-1", Text: "must stay held", Submit: true})
	q.doc.HeldAt = heldAt
	q.doc.HeldSession = m.RootSessionID
	if err := q.save(run); err != nil {
		q.mu.Unlock()
		e.s.queue.release(run, q)
		t.Fatal(err)
	}
	q.mu.Unlock()
	e.s.queue.release(run, q)

	var res modelSwitch
	e.api(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{
		"model":  "claude-sonnet-4-6",
		"resume": false,
	}, &res)
	if !res.Switched || res.Model != "claude-sonnet-4-6" {
		t.Fatalf("held /model result = %+v, want Switched=true", res)
	}

	// Deliver tick must still keep the held queued message untouched.
	e.s.queue.deliverAll()
	qv := getQueue(t, e, run)
	if len(qv.Items) != 1 || qv.Items[0].ID != "held-1" || qv.Hold == "" {
		t.Fatalf("HeldAt was cleared by /model: queue view = %+v", qv)
	}
	if b, _ := os.ReadFile(inputLog); strings.Contains(string(b), "must stay held") {
		t.Fatalf("held queued message was delivered after /model: %q", b)
	}
}

// R07: managed /model must catch Claude Ink hidden/parked-cursor drafts,
// refuse q.starting, justSubmitted, fresh disk hooks within the LoadEvery cache
// window, and live ComposerRunning/ComposerBusy screens during cached
// state.Done, while still allowing back-to-back /model switches once transcript
// output advances t.rev.
func TestAgentModelRefusesHiddenDraftStartingJustSubmittedAndLiveRunning(t *testing.T) {
	if isolate(t) {
		return
	}
	oldModelScreen := modelSwitchScreen
	oldWait := modelSwitchWait
	modelSwitchWait = 5 * time.Second
	t.Cleanup(func() {
		modelSwitchScreen = oldModelScreen
		modelSwitchWait = oldWait
	})

	// Use a long LoadEvery (10s) to reproduce the production cache window.
	e := notificationEnvWith(t, Timing{LoadEvery: 10 * time.Second, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	bin := filepath.Dir(e.s.Exe)
	inputLog := filepath.Join(e.home, "model-r07.log")
	fakeCC := `#!/bin/sh
printf 'ready\n'
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + inputLog + `"
  case "$line" in *"/model "*)
    now=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
    printf '{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"%s"}\n' "$now" >> "$(cat "$HOME/transcript-path")"
    ;;
  esac
done
`
	writeExec(t, filepath.Join(bin, "fakecc"), fakeCC)

	var currentScreen atomic.Pointer[ptyd.Screen]
	idle := idleScreen
	currentScreen.Store(&idle)
	t.Cleanup(swapResumeScreen(func(_ *Server, _ string) (ptyd.Screen, error) { return *currentScreen.Load(), nil }))
	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) { return *currentScreen.Load(), nil }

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
	// Force one refresh so cached state is state.Done for the next 10s.
	if entry, err := e.s.agents.entry(run); err == nil {
		entry.mu.Lock()
		entry.loadedAt = time.Time{}
		entry.mu.Unlock()
	}
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })

	rule := strings.Repeat("─", 40)
	assertRefused := func(label string, beforeLen int) {
		t.Helper()
		w := e.do(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "claude-sonnet-4-6", "resume": false}, bearer)
		if w.Code != http.StatusConflict {
			t.Fatalf("%s: status = %d %s, want 409", label, w.Code, w.Body)
		}
		var errBody map[string]any
		if json.Unmarshal(w.Body.Bytes(), &errBody) != nil || errBody["notSent"] != true {
			t.Fatalf("%s: body = %s, want notSent:true", label, w.Body)
		}
		if b, _ := os.ReadFile(inputLog); len(b) != beforeLen {
			t.Fatalf("%s: wrote to PTY: %q", label, b[beforeLen:])
		}
	}

	// 1. Claude Ink hidden/parked-cursor draft must be refused.
	hiddenDraft := ptyd.Screen{
		Lines:        []string{rule, "❯ unsent ink draft", rule, "status"},
		CursorX:      0,
		CursorY:      0,
		CursorHidden: true,
	}
	currentScreen.Store(&hiddenDraft)
	assertRefused("hidden-parked-cursor-draft", 0)

	// 2. Visible parked-cursor draft (y < prompt) must also be refused.
	visibleParkedDraft := ptyd.Screen{
		Lines:        []string{rule, "❯ unsent parked draft", rule, "status"},
		CursorX:      0,
		CursorY:      0,
		CursorHidden: false,
	}
	currentScreen.Store(&visibleParkedDraft)
	assertRefused("visible-parked-cursor-draft", 0)

	// 3. Live running screen during cached state.Done (including parked cursor
	// and >=2 output rows above the input box) must be refused.
	liveRunning := ptyd.Screen{
		Lines: []string{
			"✻ Working… (12s · esc to interrupt)",
			"  ⎿  Running go test ./...",
			"◐ medium · /effort",
			rule,
			"❯ ",
			rule,
			"status",
		},
		CursorX:      0,
		CursorY:      0,
		CursorHidden: true,
	}
	currentScreen.Store(&liveRunning)
	assertRefused("live-running-during-cached-done", 0)

	// 4. q.starting == true during state.Done must be refused.
	currentScreen.Store(&idle)
	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.starting = true
	q.mu.Unlock()
	assertRefused("queue-starting", 0)
	q.mu.Lock()
	q.starting = false
	q.mu.Unlock()
	e.s.queue.release(run, q)

	// 5. justSubmitted right after a prompt submission (before transcript/hooks
	// advance) must be refused.
	if res, err := e.s.Deliver(run, "regular prompt", DeliverOptions{Submit: true, Source: "chat", When: "auto", User: true}); err != nil || !res.Delivered {
		t.Fatalf("Deliver prompt = (%+v, %v), want delivered", res, err)
	}
	waitLog(t, inputLog, string(bracketedPaste("regular prompt"))+"\n")
	afterPromptBytes, _ := os.ReadFile(inputLog)
	assertRefused("justSubmitted-after-prompt", len(afterPromptBytes))

	// 6. Fresh disk hook (UserPromptSubmit -> state.Working) within the 10s
	// LoadEvery cache window must be observed by refreshRev and refused.
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID, "transcript_path": transcript})
	assertRefused("fresh-working-hook-inside-cache-window", len(afterPromptBytes))

	// 7. Once Stop settles to Done, back-to-back /model switches (including with
	// a dim ghost placeholder and hidden cursor) must both succeed within the 10s
	// LoadEvery cache window because refreshRev observes the transcript advance.
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID, "transcript_path": transcript})
	e.s.agents.refreshRev(run)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
	dimIdle := ptyd.Screen{
		Lines:        []string{rule, `❯ Try "explain this file"`, rule, "status"},
		DimRows:      []int{1},
		CursorX:      0,
		CursorY:      0,
		CursorHidden: true,
	}
	currentScreen.Store(&dimIdle)
	var sw1, sw2 modelSwitch
	e.api(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "claude-sonnet-4-6", "resume": false}, &sw1)
	if !sw1.Switched || sw1.Model != "claude-sonnet-4-6" {
		t.Fatalf("first /model after Stop = %+v, want Switched=true", sw1)
	}
	e.api(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "claude-opus-4-6", "resume": false}, &sw2)
	if !sw2.Switched || sw2.Model != "claude-opus-4-6" {
		t.Fatalf("back-to-back second /model = %+v, want Switched=true", sw2)
	}
}

func TestModelCommandAckMatchesSubmissionAcrossReload(t *testing.T) {
	s, m, _ := managedInputFixture(t)
	path := providers.RunTranscript(m)
	command := newModelSwitchTarget(managedOrigin(m), m.LaunchID, path)
	write(t, path, "")
	if !command.matchesRecord(path) {
		t.Fatal("first transcript rejected")
	}
	appendQueueTranscript(t, path, "{}\n")
	if !command.matchesRecord(path) {
		t.Fatal("normal append changed transcript identity")
	}
	now := time.Now().UTC()
	q, err := s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.SubmittedAt = now
	q.doc.SubmittedInput = &queueInput{}
	q.doc.Notice = "unrelated"
	err = q.writeOrdinaryDoc(m.ID)
	q.mu.Unlock()
	s.queue.release(m.ID, q)
	if err != nil {
		t.Fatal(err)
	}
	reloadQueueHub(t, s)
	write(t, path+".new", "{}\n")
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	command.submittedAt = now
	if err := s.queue.ackCommand(command); !errors.Is(err, errWakeOrigin) {
		t.Fatalf("replacement transcript acknowledged submission: %v", err)
	}
	command = newModelSwitchTarget(managedOrigin(m), m.LaunchID, path)
	for _, at := range []time.Time{now.Add(-time.Second), now} {
		command.submittedAt = at
		if err := s.queue.ackCommand(command); err != nil {
			t.Fatal(err)
		}
		var doc queueDoc
		if err := store.Read(m.ID, queueFileName, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Notice != "unrelated" || doc.SubmittedAt.IsZero() != at.Equal(now) || (doc.SubmittedInput == nil) != at.Equal(now) {
			t.Fatalf("receipt %v changed the wrong queue state: %+v", at, doc)
		}
	}
}

func TestModelSwitchPhDropsEarlyKeyGuardAndBoundedRetry(t *testing.T) {
	t.Run("accepts_first_confirm_after_700ms_guard", func(t *testing.T) {
		oldWait, oldScreen := modelSwitchWait, modelSwitchScreen
		modelSwitchWait = 5 * time.Second
		t.Cleanup(func() { modelSwitchWait, modelSwitchScreen = oldWait, oldScreen })

		s, m, term := managedInputFixture(t)
		transcript := providers.RunTranscript(m)
		write(t, transcript, "")

		var mu sync.Mutex
		submittedAt := time.Now()
		firstFrameAt := submittedAt
		dialogOpen := true
		footer := "Enter to confirm · Esc to cancel"
		var keys []string
		var keyTimes []time.Time
		drops := 0

		modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if !dialogOpen {
				return idleScreen, nil
			}
			return ptyd.Screen{Lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"This conversation is cached for the current model. Switching to claude-sonnet-4-6 means the full history gets re-read.",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				footer,
			}}, nil
		}

		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if req.Op == "input-agent" {
				mu.Lock()
				now := time.Now()
				keys = append(keys, string(req.Data))
				keyTimes = append(keyTimes, now)
				if now.Sub(maxTime(submittedAt, firstFrameAt)) < 700*time.Millisecond {
					drops++
					footer = "Not answered yet · wait a second, then press again"
				} else {
					dialogOpen = false
					appendQueueTranscript(t, transcript, `{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"`+now.UTC().Format(time.RFC3339Nano)+`"}`+"\n")
				}
				mu.Unlock()
			}
			return ptyd.Response{OK: true, Terminal: &term}
		})

		command := newModelSwitchTarget(managedOrigin(m), m.LaunchID, transcript)
		command.submittedAt = submittedAt
		req := httptest.NewRequest(http.MethodPost, "/api/agents/"+m.ID+"/model", nil)
		out, ok, cancelled := s.waitModelSwitch(req, term.ID, command)
		if cancelled || !ok || !strings.HasPrefix(out, "Set model to") {
			t.Fatalf("waitModelSwitch = (%q, %v, %v), want Set model to", out, ok, cancelled)
		}
		mu.Lock()
		defer mu.Unlock()
		if drops != 0 || len(keys) != 1 || keys[0] != "\r" {
			t.Fatalf("drops=%d keys=%q, want 0 drops and single \\r", drops, keys)
		}
		if elapsed := keyTimes[0].Sub(firstFrameAt); elapsed < 700*time.Millisecond {
			t.Fatalf("confirm arrived too early: %v < 700ms", elapsed)
		}
	})

	t.Run("retries_once_after_1150ms_on_not_answered_yet", func(t *testing.T) {
		oldWait, oldScreen := modelSwitchWait, modelSwitchScreen
		modelSwitchWait = 6 * time.Second
		t.Cleanup(func() { modelSwitchWait, modelSwitchScreen = oldWait, oldScreen })

		s, m, term := managedInputFixture(t)
		transcript := providers.RunTranscript(m)
		write(t, transcript, "")

		var mu sync.Mutex
		submittedAt := time.Now()
		dialogOpen := true
		footer := "Enter to confirm · Esc to cancel"
		droppedKey := ""
		var droppedAt time.Time
		var keys []string
		var keyTimes []time.Time

		modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if !dialogOpen {
				return idleScreen, nil
			}
			return ptyd.Screen{Lines: []string{
				"Switch model?",
				"This conversation is cached for the current model.",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				footer,
			}}, nil
		}

		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if req.Op == "input-agent" {
				mu.Lock()
				now := time.Now()
				k := string(req.Data)
				keys = append(keys, k)
				keyTimes = append(keyTimes, now)
				if len(keys) == 1 {
					// Simulate Ph.drops() dropping the first \r (e.g. delayed firstFrame.writtenAt):
					// sets B.dropped = "return", extends quiet window to 1000ms, overlays footer.
					droppedKey = k
					droppedAt = now
					footer = "Not answered yet · wait a second, then press again"
				} else if k != droppedKey {
					droppedKey = ""
					footer = "Not answered yet · ↓ after a second"
				} else if now.Sub(droppedAt) < time.Second {
					droppedAt = now
				} else {
					dialogOpen = false
					appendQueueTranscript(t, transcript, `{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"`+now.UTC().Format(time.RFC3339Nano)+`"}`+"\n")
				}
				mu.Unlock()
			}
			return ptyd.Response{OK: true, Terminal: &term}
		})

		command := newModelSwitchTarget(managedOrigin(m), m.LaunchID, transcript)
		command.submittedAt = submittedAt
		req := httptest.NewRequest(http.MethodPost, "/api/agents/"+m.ID+"/model", nil)
		out, ok, cancelled := s.waitModelSwitch(req, term.ID, command)
		if cancelled || !ok || !strings.HasPrefix(out, "Set model to") {
			t.Fatalf("waitModelSwitch retry = (%q, %v, %v), want Set model to", out, ok, cancelled)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(keys) != 2 || keys[0] != "\r" || keys[1] != "\r" {
			t.Fatalf("keys = %q, want two identical \\r confirmations", keys)
		}
		if gap := keyTimes[1].Sub(keyTimes[0]); gap < time.Second {
			t.Fatalf("retry gap = %v, want >= 1s (1150ms configured)", gap)
		}
	})

	t.Run("bounded_at_two_confirms_and_yn_sends_y_return", func(t *testing.T) {
		oldWait, oldDelay, oldRetry, oldScreen := modelSwitchWait, modelSwitchConfirmDelay, modelSwitchConfirmRetryDelay, modelSwitchScreen
		modelSwitchWait = 450 * time.Millisecond
		modelSwitchConfirmDelay = 30 * time.Millisecond
		modelSwitchConfirmRetryDelay = 60 * time.Millisecond
		t.Cleanup(func() {
			modelSwitchWait, modelSwitchConfirmDelay, modelSwitchConfirmRetryDelay, modelSwitchScreen = oldWait, oldDelay, oldRetry, oldScreen
		})

		s, m, term := managedInputFixture(t)
		transcript := providers.RunTranscript(m)
		write(t, transcript, "")

		modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			return ptyd.Screen{Lines: []string{
				"Switch model?",
				"Your next response will be slower and use more tokens",
				"y. Yes, switch to claude-sonnet-4-6",
				"n. No, go back",
				"Enter y/n:",
			}}, nil
		}

		var mu sync.Mutex
		var keys []string
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if req.Op == "input-agent" {
				mu.Lock()
				keys = append(keys, string(req.Data))
				mu.Unlock()
			}
			return ptyd.Response{OK: true, Terminal: &term}
		})

		command := newModelSwitchTarget(managedOrigin(m), m.LaunchID, transcript)
		command.submittedAt = time.Now()
		req := httptest.NewRequest(http.MethodPost, "/api/agents/"+m.ID+"/model", nil)
		_, ok, cancelled := s.waitModelSwitch(req, term.ID, command)
		if ok || cancelled {
			t.Fatalf("expected timeout without receipt, got ok=%v cancelled=%v", ok, cancelled)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(keys) != 2 || keys[0] != "y\r" || keys[1] != "y\r" {
			t.Fatalf("keys = %q, want bounded 2x \"y\\r\"", keys)
		}
	})
}

func TestConfirmClaudeModelSwitchRescreensBlankScreen(t *testing.T) {
	// Keep modelSwitchScreen at its default (*ptyd.Client).ScreenContext.
	s, m, term := managedInputFixture(t)
	var repainted atomic.Bool
	var enters atomic.Int32
	blank := ptyd.Screen{Lines: []string{"", ""}}
	dialog := ptyd.Screen{Lines: []string{
		"Switch model?",
		"This conversation is cached for the current model.",
		"❯ 1. Yes, switch to claude-sonnet-4-6",
		"  2. No, go back",
		"Enter to confirm · Esc to cancel",
	}}

	origRepaint := repaintTerminal
	t.Cleanup(func() { repaintTerminal = origRepaint })
	repaintTerminal = func(_ *Server, id string) error {
		if id != term.ID {
			t.Errorf("repaint id = %q, want %q", id, term.ID)
		}
		repainted.Store(true)
		return nil
	}

	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		sc := blank
		if repainted.Load() {
			sc = dialog
		}
		if req.Op == "input-agent" && string(req.Data) == "\r" {
			enters.Add(1)
		}
		return ptyd.Response{OK: true, Terminal: &term, Screen: &sc}
	})

	command := newModelSwitchTarget(managedOrigin(m), m.LaunchID, providers.RunTranscript(m))
	msg, confirmed := s.confirmClaudeModelSwitch(t.Context(), term.ID, command, true)
	if !repainted.Load() || !confirmed || msg != "" || enters.Load() != 1 {
		t.Fatalf("blank rescreen confirm: repainted=%v confirmed=%v msg=%q enters=%d", repainted.Load(), confirmed, msg, enters.Load())
	}
}

func TestQueuedClaudeModelSwitchAutoConfirmsAfterTurnCompletion(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	oldScreen := modelSwitchScreen
	oldWait := modelSwitchWait
	oldQueuedWait := queuedModelSwitchWait
	oldConfirmDelay := modelSwitchConfirmDelay
	modelSwitchWait = 5 * time.Second
	queuedModelSwitchWait = 5 * time.Second
	modelSwitchConfirmDelay = 250 * time.Millisecond
	t.Cleanup(func() {
		modelSwitchScreen = oldScreen
		modelSwitchWait = oldWait
		queuedModelSwitchWait = oldQueuedWait
		modelSwitchConfirmDelay = oldConfirmDelay
	})

	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	bin := filepath.Dir(e.s.Exe)
	dialogFlag := filepath.Join(e.home, "queued-model-dialog-open")
	confirmLog := filepath.Join(e.home, "queued-model-confirmed")
	inputLog := filepath.Join(e.home, "queued-model-input.log")
	fakeCC := `#!/bin/sh
printf 'ready\n'
waiting_confirm=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + inputLog + `"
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

	modelSwitchScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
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
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID, "transcript_path": transcript})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })

	// Enqueue /model claude-sonnet-4-6 with source:"model" while Working (ChatUI "本轮结束后切换")
	// plus a follow-up prompt behind it.
	origin := managedOrigin(m)
	var qRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
		"text":   "/model claude-sonnet-4-6",
		"submit": true,
		"source": "model",
		"when":   "auto",
		"target": origin,
	}, &qRes)
	if qRes.Delivered {
		t.Fatalf("queued /model was delivered while Working: %+v", qRes)
	}
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
		"text":   "follow up on switched model",
		"submit": true,
		"source": "chat",
		"when":   "auto",
		"target": origin,
	}, &qRes)
	if qRes.Delivered {
		t.Fatalf("follow-up was delivered while Working: %+v", qRes)
	}

	// Complete the turn and trigger queue delivery.
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID, "transcript_path": transcript})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
	e.s.queue.deliverAll()

	// The background watcher auto-confirms the cache dialog, syncs manifest.Profile,
	// publishes an agentEvent, and unblocks the follow-up queued item.
	eventually(t, "queued /model auto-confirmed and manifest synced", func() bool {
		raw, err := os.ReadFile(confirmLog)
		if err != nil || strings.TrimSpace(string(raw)) != "confirmed" {
			return false
		}
		cur, err := store.Manifest(run)
		return err == nil && providers.ProfileModel(cur.Profile) == "claude-sonnet-4-6"
	})
	eventually(t, "follow-up delivered after queued /model ack", func() bool {
		raw, err := os.ReadFile(inputLog)
		return err == nil && strings.Contains(string(raw), "follow up on switched model")
	})
}

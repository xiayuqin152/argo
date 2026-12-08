package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/restore"
	"loom/internal/sessions"
)

func TestFreshEmptyChatAndCodexCleared(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)

	// 1. Fresh managed Claude before transcript exists on disk.
	term, m := notificationAgent(t, e, ws, root)
	for _, query := range []string{"", "?after=0", "?before=0", "?around=0"} {
		var page map[string]any
		e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat"+query, nil, &page)
		if page["waiting"] != nil || page["fresh"] != true {
			t.Fatalf("fresh managed /chat%s = %+v, want fresh=true without waiting", query, page)
		}
		if page["source"] == nil || page["source"] == "" {
			t.Fatalf("fresh managed /chat%s missing source: %+v", query, page)
		}
		if start, ok := page["start"].(float64); !ok || start != 0 {
			t.Fatalf("fresh managed /chat%s start = %#v, want 0", query, page["start"])
		}
		if end, ok := page["end"].(float64); !ok || end != 0 {
			t.Fatalf("fresh managed /chat%s end = %#v, want 0", query, page["end"])
		}
		if items, ok := page["items"].([]any); !ok || len(items) != 0 {
			t.Fatalf("fresh managed /chat%s items = %#v, want []", query, page["items"])
		}
	}
	for _, bad := range []string{"?after=10", "?before=10", "?around=10"} {
		w := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/chat"+bad, nil, bearer)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"bad_cursor"`) {
			t.Fatalf("fresh managed /chat%s = %d %s, want 409 bad_cursor", bad, w.Code, w.Body)
		}
	}
	// Navigation endpoint follows same fresh empty / bad_cursor contract.
	var navFresh map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat/navigation?after=0", nil, &navFresh)
	if navFresh["fresh"] != true || navFresh["waiting"] != nil {
		t.Fatalf("fresh navigation = %+v", navFresh)
	}
	if w := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/chat/navigation?after=10", nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"bad_cursor"`) {
		t.Fatalf("fresh navigation after=10 = %d %s, want 409 bad_cursor", w.Code, w.Body)
	}
	// Bounded endpoint supports "" and "0:0", refuses non-zero cursors with 409.
	var bPage sessions.BoundedChatPage
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?bounded=1&after=0:0", nil, &bPage)
	if !bPage.Bounded || !bPage.Fresh || bPage.Start != "0:0" || bPage.End != "0:0" || len(bPage.Items) != 0 {
		t.Fatalf("fresh bounded after=0:0 = %+v", bPage)
	}
	if w := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/chat?bounded=1&after=10:0", nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"bad_cursor"`) {
		t.Fatalf("fresh bounded after=10:0 = %d %s, want 409 bad_cursor", w.Code, w.Body)
	}
	// Session mismatch is checked first even when file is missing.
	if w := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/chat?session=wrong", nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"session_changed"`) {
		t.Fatalf("fresh session mismatch = %d %s", w.Code, w.Body)
	}
	// Unchanged endpoints: ?identity=1 omits end, /user-turns returns waiting.
	var ident map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1", nil, &ident)
	if _, hasEnd := ident["end"]; hasEnd {
		t.Fatalf("identity=1 on missing transcript must omit end: %+v", ident)
	}
	var turns map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/user-turns", nil, &turns)
	if turns["waiting"] == nil {
		t.Fatalf("user-turns on missing transcript must wait: %+v", turns)
	}

	// 2. Unmanaged Claude with process-session-file before .jsonl exists returns fresh empty page.
	unmanagedSID := "91111111-2222-4333-8444-555555555551"
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nwhile :; do sleep 1; done\n")
	var uTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &uTerm)
	e.api(http.MethodPost, "/api/terminals/"+uTerm.ID+"/input", map[string]any{"data": cli + "\n"}, nil)
	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		info, err := e.s.PTY.Get(uTerm.ID)
		if err == nil && info.Alive {
			for _, p := range providers.ForegroundProcesses(info.PID) {
				if eng, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); eng == "claude" {
					childPID = p.PID
					break
				}
			}
		}
		if childPID > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatal("unmanaged claude child did not start")
	}
	sessFile := filepath.Join(e.home, ".claude", "sessions", fmt.Sprintf("%d.json", childPID))
	write(t, sessFile, fmt.Sprintf(`{"pid":%d,"procStart":%q,"sessionId":%q,"cwd":%q}`, childPID, providers.ProcessStart(childPID), unmanagedSID, root))
	var uFresh map[string]any
	e.api(http.MethodGet, "/api/terminals/"+uTerm.ID+"/chat", nil, &uFresh)
	if uFresh["fresh"] != true || uFresh["waiting"] != nil {
		t.Fatalf("unmanaged process-session-file fresh /chat = %+v, want fresh=true", uFresh)
	}
	if _, err := os.Stat(providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, unmanagedSID)); !os.IsNotExist(err) {
		t.Fatalf("expected transcript file not to exist yet, err=%v", err)
	}

	// 3. Live unbound Codex (managed before first message) returns writable fresh waiting without forged identity.
	fakeCodex := filepath.Join(e.home, "bin", "codex")
	codexLog := filepath.Join(e.home, "codex-input.log")
	writeExec(t, fakeCodex, "#!/bin/sh\nwhile IFS= read -r line; do printf '%s\\n' \"$line\" >> "+codexLog+"; done\n")
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), fmt.Sprintf(`{"profiles":[{"name":"Fake Codex","engine":"codex","command":%q}]}`, fakeCodex))
	var cxTerm terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake Codex"}, &cxTerm)
	cxRun := cxTerm.Agent.Run
	var cxFresh map[string]any
	e.api(http.MethodGet, "/api/terminals/"+cxTerm.ID+"/chat", nil, &cxFresh)
	if cxFresh["waiting"] == nil || cxFresh["writable"] != true || cxFresh["fresh"] != true || cxFresh["engine"] != "codex" || cxFresh["run"] != cxRun {
		t.Fatalf("unbound managed codex /chat = %+v", cxFresh)
	}
	if _, hasIdentity := cxFresh["identity"]; hasIdentity {
		t.Fatalf("unbound codex must never forge identity: %+v", cxFresh)
	}
	var cxBounded map[string]any
	e.api(http.MethodGet, "/api/terminals/"+cxTerm.ID+"/chat?bounded=1", nil, &cxBounded)
	if cxBounded["bounded"] != true || cxBounded["writable"] != true || cxBounded["fresh"] != true || cxBounded["engine"] != "codex" || cxBounded["run"] != cxRun {
		t.Fatalf("unbound managed codex bounded /chat = %+v", cxBounded)
	}

	// 4. Managed Codex /new unlocks cleared empty page, bypasses native queue until new thread binds, and auto-clears.
	oldThread := "thread-old-001"
	newThread := "thread-new-002"
	oldRollout := filepath.Join(e.home, ".codex", "sessions", "2026", "12", "08", "rollout-"+oldThread+".jsonl")
	newRollout := filepath.Join(e.home, ".codex", "sessions", "2026", "12", "08", "rollout-"+newThread+".jsonl")
	write(t, oldRollout, `{"type":"session_meta","payload":{"id":"`+oldThread+`","cwd":"`+root+`"}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"before clear"}]}}`+"\n")
	write(t, newRollout, `{"type":"session_meta","payload":{"id":"`+newThread+`","cwd":"`+root+`"}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"after clear"}]}}`+"\n")
	if err := store.Write(cxRun, "binding.json", providers.Binding{SessionID: oldThread, Transcript: oldRollout}); err != nil {
		t.Fatal(err)
	}
	var nativeCalls atomic.Int32
	e.s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		if providers.CodexSlashCommand(msg.Text) {
			return false, nil
		}
		nativeCalls.Add(1)
		return true, nil
	})
	// Deliver /new to Codex (CodexSlashCommand bypasses Native -> goes to PTY -> marks codexClearedSession).
	var newRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+cxRun+"/queue", map[string]any{"text": "/new", "submit": true, "when": "auto"}, &newRes)
	if !newRes.Delivered || nativeCalls.Load() != 0 {
		t.Fatalf("deliver /new = %+v, nativeCalls=%d", newRes, nativeCalls.Load())
	}
	// Ordinary and bounded /chat now show fresh + cleared empty page instead of old rollout.
	var clearedPage map[string]any
	e.api(http.MethodGet, "/api/terminals/"+cxTerm.ID+"/chat", nil, &clearedPage)
	if clearedPage["fresh"] != true || clearedPage["cleared"] != true {
		t.Fatalf("post-/new codex /chat = %+v, want fresh+cleared", clearedPage)
	}
	if items, ok := clearedPage["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("post-/new codex /chat items = %#v, want []", clearedPage["items"])
	}
	if w := e.do(http.MethodGet, "/api/terminals/"+cxTerm.ID+"/chat?after=10", nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"bad_cursor"`) {
		t.Fatalf("post-/new codex after=10 = %d %s, want 409 bad_cursor", w.Code, w.Body)
	}
	var clearedBounded sessions.BoundedChatPage
	e.api(http.MethodGet, "/api/terminals/"+cxTerm.ID+"/chat?bounded=1", nil, &clearedBounded)
	if !clearedBounded.Fresh || !clearedBounded.Cleared || clearedBounded.Start != "0:0" || len(clearedBounded.Items) != 0 {
		t.Fatalf("post-/new codex bounded = %+v", clearedBounded)
	}
	// Follow-up message immediately after /new bypasses native queue (goes to PTY, NOT blocked 60s by justSubmitted!).
	var followRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+cxRun+"/queue", map[string]any{"text": "hello new conversation", "submit": true, "when": "auto"}, &followRes)
	if !followRes.Delivered || nativeCalls.Load() != 0 {
		t.Fatalf("post-/new follow-up = %+v, nativeCalls=%d (want PTY delivery, 0 native calls)", followRes, nativeCalls.Load())
	}
	// Once Codex opens a new rollout and binding moves to newThread, cleared auto-clears and native delivery resumes.
	if err := store.Write(cxRun, "binding.json", providers.Binding{SessionID: newThread, Transcript: newRollout}); err != nil {
		t.Fatal(err)
	}
	var resumedPage map[string]any
	e.api(http.MethodGet, "/api/terminals/"+cxTerm.ID+"/chat", nil, &resumedPage)
	if resumedPage["cleared"] != nil {
		t.Fatalf("after rebind /chat still cleared: %+v", resumedPage)
	}
	if items, ok := resumedPage["items"].([]any); !ok || len(items) != 1 {
		t.Fatalf("after rebind /chat items = %#v, want 1 item from new rollout", resumedPage["items"])
	}
	var nativeRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+cxRun+"/queue", map[string]any{"text": "via native queue", "submit": true, "when": "auto"}, &nativeRes)
	if nativeCalls.Load() != 1 || nativeRes.Item == nil || nativeRes.Item.Native == nil || nativeRes.Item.Native.State != nativeAccepted {
		t.Fatalf("after rebind native delivery = %+v, nativeCalls=%d", nativeRes, nativeCalls.Load())
	}
	// Verify relaunch (new LaunchID resuming the same thread) clears any stale codexClearedSession mark.
	if err := store.Write(cxRun, "binding.json", providers.Binding{SessionID: oldThread, Transcript: oldRollout}); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPost, "/api/agents/"+cxRun+"/queue", map[string]any{"text": "/clear", "submit": true, "when": "auto"}, &newRes)
	if !e.s.codexSessionCleared(cxRun, oldThread, "") {
		t.Fatal("expected /clear to mark codexSessionCleared")
	}
	if e.s.codexSessionCleared(cxRun, oldThread, "restarted-launch-id") {
		t.Fatal("relaunch with a new LaunchID must auto-clear stale codexSessionCleared")
	}
	_ = m
}

func TestAgentModelAndTerminalModelInPlaceSwitch(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	fakeCCScript := `#!/bin/sh
printf 'ready\n'
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$HOME/agent-input.log"
  case "$line" in *"/model "*)
    out='Set model to ` + "`Sonnet 5.5`" + `'
    case "$line" in *reject-me*) out='Model reject-me not found';; esac
    now=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
    printf '{"type":"system","subtype":"local_command","content":"<local-command-stdout>%s</local-command-stdout>","timestamp":"%s"}\n' "$out" "$now" >> "$(cat "$HOME/transcript-path")";;
  esac
done
`
	writeExec(t, filepath.Join(bin, "fakecc"), fakeCCScript)
	logPath := filepath.Join(e.home, "agent-input.log")
	a, _ := e.repos()
	ws := e.workspace(a)

	// 1. Managed Claude with resume=false, 200-char model validation, target mismatch 409, and manifest ModelSelection sync.
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), a, m.RootSessionID)
	write(t, filepath.Join(e.home, "transcript-path"), transcript)
	write(t, transcript, `{"type":"user","uuid":"u1","timestamp":"2026-12-08T00:00:00Z","message":{"role":"user","content":"hi"}}`+"\n")
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup", "transcript_path": transcript})
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID, "transcript_path": transcript})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })

	origin := managedOrigin(m)
	stale := origin
	stale.Session = "other-session"
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "claude-opus-5-5", "resume": false, "target": stale}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("stale target status = %d %s, want 409", w.Code, w.Body)
	}
	for _, bad := range []string{"", "   ", "-leading-dash", "has space", "wild*card", strings.Repeat("m", 201)} {
		if w := e.do(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": bad, "resume": false}, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid model %q status = %d, want 400", bad, w.Code)
		}
	}
	longValid := "claude-" + strings.Repeat("a", 193) // exact 200 bytes
	var sw modelSwitch
	e.api(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": longValid, "resume": false, "target": origin}, &sw)
	if !sw.Switched || sw.Model != longValid || sw.Resume != nil || !strings.HasPrefix(sw.Message, "Set model to") {
		t.Fatalf("managed resume=false switch = %+v", sw)
	}
	// Verify manifest ModelSelection synced.
	updatedManifest, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	if got := providers.ProfileModel(updatedManifest.Profile); got != longValid {
		t.Fatalf("manifest ModelSelection = %q, want %q", got, longValid)
	}
	// Verify only /model was typed (no resume sentence).
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 || lines[0] != "/model "+longValid {
		t.Fatalf("resume=false input log = %q", lines)
	}
	// Verify POST /api/terminals/{id}/model delegates for managed terminal with resume=false default.
	sw = modelSwitch{}
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/model", map[string]any{"model": "claude-sonnet-5-5", "target": origin}, &sw)
	if !sw.Switched || sw.Model != "claude-sonnet-5-5" || sw.Resume != nil {
		t.Fatalf("managed /terminals/{id}/model = %+v", sw)
	}
	if m2, _ := store.Manifest(run); providers.ProfileModel(m2.Profile) != "claude-sonnet-5-5" {
		t.Fatalf("managed /terminals/{id}/model did not sync manifest: %q", providers.ProfileModel(m2.Profile))
	}

	// 2. Unmanaged pre-first-message Claude via POST /api/terminals/{id}/model.
	uBin := filepath.Join(e.home, "bin", "claude")
	uTranscript := filepath.Join(e.home, ".claude", "projects", "u", "77777777-2222-4333-8444-555555555557.jsonl")
	uSID := "77777777-2222-4333-8444-555555555557"
	write(t, filepath.Join(e.home, "u-transcript-path"), uTranscript)
	writeExec(t, uBin, `#!/bin/sh
while IFS= read -r line; do
  case "$line" in *"/model "*)
    out='Set model to `+"`Opus 5.5`"+`'
    case "$line" in *reject-me*) out='Model reject-me not found';; esac
    now=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
    tp=$(cat "$HOME/u-transcript-path")
    mkdir -p "$(dirname "$tp")"
    printf '{"type":"system","subtype":"local_command","content":"<local-command-stdout>%s</local-command-stdout>","timestamp":"%s"}\n' "$out" "$now" >> "$tp";;
  esac
done
`)
	var uTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &uTerm)
	e.api(http.MethodPost, "/api/terminals/"+uTerm.ID+"/input", map[string]any{"data": uBin + "\n"}, nil)
	var childPID int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		info, err := e.s.PTY.Get(uTerm.ID)
		if err == nil && info.Alive {
			for _, p := range providers.ForegroundProcesses(info.PID) {
				if eng, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); eng == "claude" {
					childPID = p.PID
					break
				}
			}
		}
		if childPID > 0 {
			break
		}
	}
	if childPID == 0 {
		t.Fatal("unmanaged claude did not start")
	}
	canonicalUTranscript := providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), a, uSID)
	write(t, filepath.Join(e.home, "u-transcript-path"), canonicalUTranscript)
	write(t, filepath.Join(e.home, ".claude", "sessions", fmt.Sprintf("%d.json", childPID)), fmt.Sprintf(`{"pid":%d,"procStart":%q,"sessionId":%q,"cwd":%q}`, childPID, providers.ProcessStart(childPID), uSID, a))

	var uIdent struct {
		Identity terminalAgentIdentity `json:"identity"`
	}
	e.api(http.MethodGet, "/api/terminals/"+uTerm.ID+"/chat?identity=1", nil, &uIdent)
	if !uIdent.Identity.Valid() || uIdent.Identity.Run != "" {
		t.Fatalf("unmanaged identity = %+v", uIdent.Identity)
	}
	// Missing target -> 400.
	if w := e.do(http.MethodPost, "/api/terminals/"+uTerm.ID+"/model", map[string]any{"model": "claude-opus-5-5"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unmanaged missing target = %d, want 400", w.Code)
	}
	// Dialog on screen -> 409 code="dialog", notSent=true.
	stubScreen(t, ptyd.Screen{Lines: []string{"", "Do you want to proceed?", "❯ 1. Yes"}, CursorX: 0, CursorY: 2}, nil)
	wDialog := e.do(http.MethodPost, "/api/terminals/"+uTerm.ID+"/model", map[string]any{"model": "claude-opus-5-5", "target": uIdent.Identity}, bearer)
	if wDialog.Code != http.StatusConflict || !strings.Contains(wDialog.Body.String(), `"dialog"`) || !strings.Contains(wDialog.Body.String(), `"notSent":true`) {
		t.Fatalf("unmanaged dialog refusal = %d %s", wDialog.Code, wDialog.Body)
	}
	// Idle screen -> succeeds even before first message (u.State == "") and even
	// when the user has a draft open in the page composer (pageDraftHold).
	stubScreen(t, idleScreen, nil)
	draftSub := &debateSub{hub: e.s.debate(), drafts: map[string]bool{uTerm.ID: true}}
	e.s.debate().mu.Lock()
	e.s.debate().subs[draftSub] = true
	e.s.debate().mu.Unlock()
	t.Cleanup(draftSub.Close)
	sw = modelSwitch{}
	e.api(http.MethodPost, "/api/terminals/"+uTerm.ID+"/model", map[string]any{"model": "claude-opus-5-5", "target": uIdent.Identity}, &sw)
	if !sw.Switched || sw.Model != "claude-opus-5-5" || !strings.HasPrefix(sw.Message, "Set model to") {
		t.Fatalf("unmanaged pre-first-message switch = %+v", sw)
	}
	// Rejected model -> switched: false.
	sw = modelSwitch{}
	e.api(http.MethodPost, "/api/terminals/"+uTerm.ID+"/model", map[string]any{"model": "reject-me", "target": uIdent.Identity}, &sw)
	if sw.Switched || sw.Message != "Model reject-me not found" {
		t.Fatalf("unmanaged rejected model = %+v", sw)
	}
}

func TestTerminalChatModelsDiscoveryAndSecurity(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)

	// Plain shell -> empty engine, candidates, profiles.
	var shell terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &shell)
	var shellResp chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+shell.ID+"/chat/models", nil, &shellResp)
	if shellResp.Engine != "" || shellResp.Managed || len(shellResp.Candidates) != 0 || len(shellResp.Profiles) != 0 {
		t.Fatalf("plain shell /chat/models = %+v", shellResp)
	}
	if w := e.do(http.MethodGet, "/api/terminals/no-such-term/chat/models", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("missing terminal /chat/models = %d, want 404", w.Code)
	}

	// Set up local Claude home, project settings, wrapper script, profiles, and secrets (which must NEVER leak!).
	claudeHome := filepath.Join(e.home, ".claude")
	otherHome := filepath.Join(e.home, ".claude-other")
	write(t, filepath.Join(claudeHome, "settings.json"), `{
		"model": "claude-from-settings",
		"availableModels": ["claude-avail-1"],
		"env": {
			"ANTHROPIC_MODEL": "claude-env-model",
			"ANTHROPIC_API_KEY": "sk-secret-must-not-leak",
			"ANTHROPIC_AUTH_TOKEN": "tok-secret-must-not-leak"
		}
	}`)
	write(t, filepath.Join(root, ".claude", "settings.json"), `{"model": "claude-from-project"}`)
	wrapperPath := filepath.Join(e.home, "bin", "claude-wrap")
	writeExec(t, wrapperPath, "#!/bin/sh\nexport ANTHROPIC_API_KEY=sk-wrapper-secret\nexport ANTHROPIC_DEFAULT_SONNET_MODEL=claude-from-wrapper\nexec sleep 60\n")
	altPath := filepath.Join(e.home, "bin", "claude-alt")
	writeExec(t, altPath, "#!/bin/sh\nexec sleep 60\n")
	otherPath := filepath.Join(e.home, "bin", "claude-other")
	writeExec(t, otherPath, "#!/bin/sh\nexec sleep 60\n")
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	write(t, filepath.Join(cfgDir, "config.json"), fmt.Sprintf(`{"profiles":[
		{"name":"Fake CC","engine":"claude","command":%q,"args":["--model","claude-launch-pick"],"models":["claude-profile-1"],"native_home":%q},
		{"name":"Claude Alt","engine":"claude","command":%q,"models":["claude-alt-1"],"native_home":%q},
		{"name":"Claude OtherHome","engine":"claude","command":%q,"models":["claude-other-1"],"native_home":%q}
	]}`, wrapperPath, claudeHome, altPath, claudeHome, otherPath, otherHome))
	write(t, filepath.Join(cfgDir, "model-tiers.json"), `{"version":1,"tiers":[
		{"id":"Fake CC/claude-from-settings","cli":"Fake CC","model":"claude-from-settings","rank":1,"speed":"fast","quota":"unknown","strengths":"strong","weaknesses":"none","suitable":"coding"}
	]}`)

	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	transcript := providers.ClaudeTranscriptPath(claudeHome, root, m.RootSessionID)
	write(t, transcript, `{"type":"assistant","uuid":"a1","timestamp":"2026-12-08T00:00:00Z","effort":"high","message":{"role":"assistant","model":"claude-observed-now","usage":{"input_tokens":100},"content":[{"type":"text","text":"ok"}]}}`+"\n")

	// Seed two in-memory runs in s.agents: one same-home (should appear as recent_local), one other-home (must NOT leak!).
	e.s.agents.mu.Lock()
	e.s.agents.runs["recent-same-home"] = &agentRun{
		manifest: model.Manifest{ID: "recent-same-home", NativeHome: claudeHome, Profile: model.Profile{Engine: "claude", NativeHome: claudeHome}},
		snap:     model.Snapshot{Agents: []model.Agent{{ID: "lead", Usage: model.Usage{Model: "claude-recent-same"}}}},
		ready:    make(chan struct{}),
	}
	e.s.agents.runs["recent-diff-home"] = &agentRun{
		manifest: model.Manifest{ID: "recent-diff-home", NativeHome: otherHome, Profile: model.Profile{Engine: "claude", NativeHome: otherHome}},
		snap:     model.Snapshot{Agents: []model.Agent{{ID: "lead", Usage: model.Usage{Model: "claude-recent-diff"}}}},
		ready:    make(chan struct{}),
	}
	e.s.agents.mu.Unlock()

	w := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/chat/models", nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("/chat/models = %d %s", w.Code, w.Body)
	}
	bodyStr := w.Body.String()
	for _, secretOrPath := range []string{"sk-secret-must-not-leak", "tok-secret-must-not-leak", "sk-wrapper-secret", e.home, root, claudeHome, wrapperPath} {
		if strings.Contains(bodyStr, secretOrPath) {
			t.Fatalf("/chat/models leaked secret or path %q in %s", secretOrPath, bodyStr)
		}
	}
	var resp chatModelsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Engine != "claude" || !resp.Managed || !resp.CanSwitchInPlace || resp.CanRestartFresh {
		t.Fatalf("unexpected header: %+v", resp)
	}
	if resp.Current.Observed != "claude-observed-now" || resp.Current.Selection != "claude-launch-pick" || resp.Current.Effort != "high" {
		t.Fatalf("unexpected current: %+v", resp.Current)
	}
	byID := map[string]chatModelCandidate{}
	for _, c := range resp.Candidates {
		byID[c.ID] = c
	}
	for id, wantSrc := range map[string]string{
		"claude-observed-now":  "observed",
		"claude-launch-pick":   "launch",
		"claude-profile-1":     "profile",
		"claude-from-settings": "settings",
		"claude-avail-1":       "settings",
		"claude-env-model":     "settings",
		"claude-from-project":  "project_settings",
		"claude-from-wrapper":  "wrapper",
		"claude-recent-same":   "recent_local",
	} {
		c, ok := byID[id]
		if !ok || !slices.Contains(c.Sources, wantSrc) {
			t.Fatalf("candidate %q missing or lacked source %q: got %+v (all=%+v)", id, wantSrc, c, resp.Candidates)
		}
	}
	if _, leaked := byID["claude-recent-diff"]; leaked {
		t.Fatalf("cross-home recent model leaked: %+v", resp.Candidates)
	}
	if c := byID["claude-from-settings"]; c.Rank != 1 || c.Speed != "fast" || c.Strengths != "strong" || c.Suitable != "coding" {
		t.Fatalf("tier metadata not enriched: %+v", c)
	}
	// Compatible profiles: Fake CC (current) + Claude Alt (same home), NOT Claude OtherHome!
	profileNames := map[string]chatModelProfile{}
	for _, p := range resp.Profiles {
		profileNames[p.Name] = p
		if strings.Contains(p.Command, "/") {
			t.Fatalf("profile command leaked path: %+v", p)
		}
	}
	if !profileNames["Fake CC"].Current || profileNames["Claude Alt"].Command != "claude-alt" {
		t.Fatalf("compatible profiles mismatch: %+v", resp.Profiles)
	}
	if _, bad := profileNames["Claude OtherHome"]; bad {
		t.Fatalf("incompatible home profile included: %+v", resp.Profiles)
	}

	// Managed 0-turn Codex: canRestartFresh=true before binding, false after binding; discovers config.toml models.
	codexHome := filepath.Join(e.home, ".codex")
	write(t, filepath.Join(codexHome, "config.toml"), "model = \"gpt-6.1-sol\"\n[profiles.fast]\nmodel = \"gpt-6.1-terra\"\n")
	fakeCodex := filepath.Join(e.home, "bin", "codex")
	writeExec(t, fakeCodex, "#!/bin/sh\nsleep 60\n")
	write(t, filepath.Join(cfgDir, "config.json"), fmt.Sprintf(`{"profiles":[{"name":"Codex Fresh","engine":"codex","command":%q}]}`, fakeCodex))
	var cxTerm terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Codex Fresh"}, &cxTerm)
	var cxResp chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+cxTerm.ID+"/chat/models", nil, &cxResp)
	if cxResp.Engine != "codex" || cxResp.CanSwitchInPlace || !cxResp.CanRestartFresh {
		t.Fatalf("0-turn codex /chat/models = %+v", cxResp)
	}
	foundCodex := map[string]bool{}
	for _, c := range cxResp.Candidates {
		foundCodex[c.ID] = true
	}
	if !foundCodex["gpt-6.1-sol"] || !foundCodex["gpt-6.1-terra"] {
		t.Fatalf("codex config.toml models missing: %+v", cxResp.Candidates)
	}
	if err := store.Write(cxTerm.Agent.Run, "binding.json", providers.Binding{SessionID: "bound-thread"}); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodGet, "/api/terminals/"+cxTerm.ID+"/chat/models", nil, &cxResp)
	if cxResp.CanRestartFresh {
		t.Fatalf("bound codex must report canRestartFresh=false: %+v", cxResp)
	}

	// Unmanaged Claude terminal: managed=false, canSwitchInPlace=true, profiles=[], discovers settings + observed model/effort.
	uBin := filepath.Join(e.home, "bin", "claude")
	writeExec(t, uBin, "#!/bin/sh\nwhile :; do sleep 1; done\n")
	var uTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &uTerm)
	e.api(http.MethodPost, "/api/terminals/"+uTerm.ID+"/input", map[string]any{"data": uBin + "\n"}, nil)
	var uPID int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		info, err := e.s.PTY.Get(uTerm.ID)
		if err == nil && info.Alive {
			for _, p := range providers.ForegroundProcesses(info.PID) {
				if eng, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); eng == "claude" {
					uPID = p.PID
					break
				}
			}
		}
		if uPID > 0 {
			break
		}
	}
	if uPID == 0 {
		t.Fatal("unmanaged claude did not start for /chat/models test")
	}
	uSID := "61111111-2222-4333-8444-555555555556"
	uTrans := providers.ClaudeTranscriptPath(claudeHome, root, uSID)
	write(t, uTrans, `{"type":"assistant","uuid":"ua1","timestamp":"2026-12-08T00:00:00Z","effort":"medium","message":{"role":"assistant","model":"claude-unmanaged-obs","usage":{"input_tokens":50},"content":[{"type":"text","text":"hi"}]}}`+"\n")
	write(t, filepath.Join(claudeHome, "sessions", fmt.Sprintf("%d.json", uPID)), fmt.Sprintf(`{"pid":%d,"procStart":%q,"sessionId":%q,"cwd":%q}`, uPID, providers.ProcessStart(uPID), uSID, root))
	var uResp chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+uTerm.ID+"/chat/models", nil, &uResp)
	if uResp.Managed || uResp.Engine != "claude" || !uResp.CanSwitchInPlace || uResp.CanRestartFresh || len(uResp.Profiles) != 0 {
		t.Fatalf("unmanaged claude /chat/models = %+v", uResp)
	}
	if uResp.Current.Observed != "claude-unmanaged-obs" || uResp.Current.Effort != "medium" {
		t.Fatalf("unmanaged claude current = %+v", uResp.Current)
	}
}

func TestCodexFreshZeroTurnModelRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)

	fakeCodex := filepath.Join(e.home, "bin", "codex")
	writeExec(t, fakeCodex, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$LOOM_RUN_DIR/args.log\"\nsleep 60\n")
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), fmt.Sprintf(`{"profiles":[{"name":"Fresh Codex","engine":"codex","command":%q}]}`, fakeCodex))

	rs := restore.New(restore.Options{PTY: func() *ptyd.Client { return e.s.PTY }, WS: e.s.WS, Launch: e.s.LaunchAgent, WithManifest: e.s.WithManifest})
	e.s.ReopenAgent, e.s.AgentResumable = rs.Reopen, restore.Resumable
	e.s.ReopenAgentWithContext = rs.ReopenWithContext
	e.s.ReopenAgentModel = rs.ReopenWithContextSession
	e.s.ReopenAgentFreshModel = rs.ReopenFreshModel

	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fresh Codex"}, &term)
	run := term.Agent.Run

	// Validation: force+fresh -> 400; fresh without model -> 400.
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/restart", map[string]any{"model": "gpt-6.1-sol", "fresh": true, "force": true}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("force+fresh = %d %s, want 400", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/restart", map[string]any{"fresh": true}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("fresh without model = %d %s, want 400", w.Code, w.Body)
	}
	// Success: 0-turn Codex restarts fresh with new model and resumed=false.
	var res restartResult
	e.api(http.MethodPost, "/api/agents/"+run+"/restart", map[string]any{"model": "gpt-6.1-sol", "fresh": true, "cols": 80, "rows": 24}, &res)
	if res.Resumed || res.Old != term.ID || res.Terminal.ID == "" || res.Terminal.ID == term.ID {
		t.Fatalf("0-turn fresh restart = %+v", res)
	}
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	if got := providers.ProfileModel(m.Profile); got != "gpt-6.1-sol" {
		t.Fatalf("manifest model after fresh restart = %q, want gpt-6.1-sol", got)
	}

	// Once a session exists, fresh=true MUST return 409 Conflict and never discard it.
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: "existing-thread-1"}); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/restart", map[string]any{"model": "gpt-6.1-terra", "fresh": true}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("fresh restart with existing session = %d %s, want 409", w.Code, w.Body)
	}

	// Verify newServer auto-wires ReopenAgentFreshModel when *restore.Service is passed in extras.
	srv, err := New(testToken, e.s.WS, nil, e.s.Web, e.s.Exe, rs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	if srv.ReopenAgentFreshModel == nil {
		t.Fatal("New did not auto-wire ReopenAgentFreshModel from *restore.Service extra")
	}
}

func TestCancelTerminalDialog(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)

	escLog := filepath.Join(e.home, "esc.log")
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{
		"ws": ws, "cwd": root,
		"command": []string{"/bin/sh", "-c", "stty raw -echo; dd bs=1 count=1 2>/dev/null | od -An -tx1 > " + escLog + "; sleep 30"},
	}, &term)
	time.Sleep(100 * time.Millisecond)

	// Idle prompt -> no_dialog, no Esc written.
	stubScreen(t, idleScreen, nil)
	var resp map[string]any
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, &resp)
	if resp["sent"] != false || resp["reason"] != "no_dialog" {
		t.Fatalf("idle cancel-dialog = %+v, want sent=false no_dialog", resp)
	}
	// Running turn -> no_dialog, never interrupts a working turn.
	stubScreen(t, ptyd.Screen{Lines: []string{"Working…", "esc to interrupt"}, CursorX: 0, CursorY: 0}, nil)
	resp = nil
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, &resp)
	if resp["sent"] != false || resp["reason"] != "no_dialog" {
		t.Fatalf("running cancel-dialog = %+v, want sent=false no_dialog", resp)
	}
	// Old scrollback mentioning "press esc" well above the modal footer must not trigger Esc.
	scrollback := []string{
		"Assistant said: Press Esc to close dialogs in Vim.",
		"line 1", "line 2", "line 3", "line 4", "line 5",
		"line 6", "line 7", "line 8", "line 9", "line 10",
	}
	if terminalDialogOpen("claude", ptyd.Screen{Lines: scrollback, CursorX: 0, CursorY: 10}) {
		t.Fatal("old scrollback above bottom 10 lines must not trigger terminalDialogOpen")
	}
	// Target mismatch -> 409.
	if w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{"target": terminalAgentIdentity{Run: "wrong", Engine: "claude", Session: "s1"}}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("target mismatch cancel-dialog = %d %s, want 409", w.Code, w.Body)
	}
	// Confirm nothing written to escLog yet.
	if b, _ := os.ReadFile(escLog); len(strings.TrimSpace(string(b))) != 0 {
		t.Fatalf("unexpected bytes written before dialog: %q", string(b))
	}
	// Dialog on screen -> sends 0x1b (Esc) and returns sent=true.
	stubScreen(t, ptyd.Screen{Lines: []string{"Select model", "❯ 1. Sonnet", "Esc to cancel"}, CursorX: 0, CursorY: 1}, nil)
	resp = nil
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/cancel-dialog", map[string]any{}, &resp)
	if resp["sent"] != true {
		t.Fatalf("dialog cancel-dialog = %+v, want sent=true", resp)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(escLog); err == nil && strings.Contains(string(b), "1b") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := os.ReadFile(escLog)
	t.Fatalf("expected Esc (0x1b) in escLog, got %q", string(b))
}

func TestCompactingEffortAndUnmanagedModelEvents(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	m := model.Manifest{ID: "run-ce", WorkspaceID: "w1", CWD: "/tmp", Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"}}
	snap := model.Snapshot{
		Revision: "rev1",
		Agents: []model.Agent{{
			ID:         "lead",
			Status:     model.Active,
			StatusAt:   now,
			Started:    now,
			Seen:       now,
			Compacting: true,
			Effort:     "high",
			Usage:      model.Usage{Model: "claude-opus-5-5"},
		}},
	}
	tv := buildTeam(m, "t1", snap, now, "")
	if !tv.Compacting || tv.Effort != "high" {
		t.Fatalf("teamView compacting/effort = %v/%q", tv.Compacting, tv.Effort)
	}
	card := summarize(tv)
	if !card.Compacting || card.Effort != "high" {
		t.Fatalf("agentCard compacting/effort = %v/%q", card.Compacting, card.Effort)
	}
	ev1 := newAgentEvent("run-ce", "w1", tv)
	if !ev1.Compacting {
		t.Fatalf("agentEvent compacting = false, want true")
	}
	tv.Compacting = false
	ev2 := newAgentEvent("run-ce", "w1", tv)
	if ev1.sameAs(ev2) {
		t.Fatal("compacting toggle must not be deduplicated by agentEvent.sameAs")
	}

	// Unmanaged fingerprint invalidates on model, compacting, and effort changes.
	base := &terminalUnmanaged{
		Engine: "claude", State: "done",
		Usage:  &usageView{Model: "claude-sonnet-5-5"},
		Effort: "medium",
	}
	fp0 := fingerprintUnmanaged("w1", base)
	mChanged := *base
	mChanged.Usage = &usageView{Model: "claude-opus-5-5"}
	if fingerprintUnmanaged("w1", &mChanged) == fp0 {
		t.Fatal("fingerprintUnmanaged ignored Usage.Model change")
	}
	cChanged := *base
	cChanged.Compacting = true
	if fingerprintUnmanaged("w1", &cChanged) == fp0 {
		t.Fatal("fingerprintUnmanaged ignored Compacting change")
	}
	eChanged := *base
	eChanged.Effort = "high"
	if fingerprintUnmanaged("w1", &eChanged) == fp0 {
		t.Fatal("fingerprintUnmanaged ignored Effort change")
	}
}

func TestWaitSteerDraftClearsTransientAndBlocksPermission(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, logPath := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })

	// 1. Transient draft clears on 2nd poll within steerDraftWait -> steer succeeds!
	origScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = origScreen })
	var reads atomic.Int32
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		if reads.Add(1) == 1 {
			return ptyd.Screen{Lines: []string{"", "❯ previous line still clearing"}, CursorX: 30, CursorY: 1}, nil
		}
		return idleScreen, nil
	}
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "follow up immediately", "submit": true, "source": "composer", "when": "steer"}, &res)
	if !res.Delivered || !res.Steered {
		t.Fatalf("transient draft should succeed once cleared: %+v", res)
	}
	waitLog(t, logPath, ps+"follow up immediately"+pe+"\r")

	// 2. Permission dialog on screen -> steer falls back to queue immediately without writing.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"Bash command", "Do you want to proceed?", "❯ 1. Yes"}, CursorX: 0, CursorY: 2}, nil
	}
	res = DeliverResult{}
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "must queue on dialog", "submit": true, "source": "composer", "when": "steer"}, &res)
	if res.Delivered || res.Steered || res.Item == nil || !strings.Contains(res.Note, "没有插话") {
		t.Fatalf("dialog on screen must queue steer: %+v", res)
	}
}

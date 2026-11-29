package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

// The private CLI creates resumable session metadata only. Received raw PTY
// bytes go to a separate receiver file, never a fabricated provider chat row.
const ptyHistoryClaudeReceiver = `#!/bin/sh
set -e
session=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id|--resume) session="$2"; shift 2 ;;
    *) shift ;;
  esac
done
[ -n "$session" ] || exit 12
python3 - "$session" <<'PY'
import json, os, sys
directory = os.environ['PTY_HISTORY_PROJECT_DIR']
os.makedirs(directory, mode=0o700, exist_ok=True)
path = os.path.join(directory, sys.argv[1] + '.jsonl')
if not os.path.exists(path):
    with open(path, 'x') as stream:
        for record in [
            {'type': 'system', 'subtype': 'synthetic_metadata_only', 'sessionId': sys.argv[1], 'cwd': os.getcwd()},
            {'type': 'custom-title', 'sessionId': sys.argv[1], 'customTitle': 'Synthetic stable Claude resume fixture'},
        ]:
            stream.write(json.dumps(record, separators=(',', ':')) + '\n')
PY
stty raw -echo
printf notify-ready
exec cat > "$HOME/input-$LOOM_RUN_ID"
`

func TestRestoredPTYUnknownKeepsOriginalReadOnlySource(t *testing.T) {
	if isolate(t) {
		return
	}
	var inputs, nativeCalls atomic.Int32
	timing := Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond}
	e := newEnvUsing(t, func(token string, ws *workspace.Store, client *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
		proxy := &ptyd.Client{Socket: mobileLostPTYAck(t, client.Socket, "enter", &inputs)}
		return newServer(timing, token, ws, proxy, web, exe, extras...)
	})
	fakeAgent(t, e)
	writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), ptyHistoryClaudeReceiver)
	root, _ := e.repos()
	ws := e.workspace(root)
	projectDir := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root))
	e.s.AgentEnv = func(model.Manifest) ([]string, error) {
		return []string{"PTY_HISTORY_PROJECT_DIR=" + projectDir}, nil
	}
	e.s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
		nativeCalls.Add(1)
		return false, nil
	})
	terminal, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(m.NativeHome, root, m.RootSessionID)
	metadata, err := os.ReadFile(transcript)
	if err != nil || bytes.Contains(metadata, []byte(`"message"`)) || bytes.Contains(metadata, []byte(`"role"`)) {
		t.Fatalf("private CLI metadata-only session missing or contains provider body: %v", err)
	}
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcript})
	indexed, found, err := e.s.sessions.Lookup(context.Background(), "claude", m.RootSessionID)
	if err != nil || !found || indexed.Transcript != transcript {
		t.Fatalf("fixture is not a production-indexed stable Claude session: found=%v err=%v", found, err)
	}
	if matches, err := providers.MatchesNativeSession(m, "claude", indexed.Home, indexed.ID); err != nil || !matches {
		t.Fatalf("indexed session changed original native home/identity: matches=%v err=%v", matches, err)
	}
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
	var originalChat struct{ Identity terminalAgentIdentity }
	e.api(http.MethodGet, "/api/terminals/"+terminal.ID+"/chat", nil, &originalChat)
	original := originalChat.Identity
	if !original.Valid() || original.Run != m.ID || original.Engine != "claude" || original.Session != m.RootSessionID {
		t.Fatalf("not a stable managed Claude native session: %+v", original)
	}
	stubScreen(t, idleScreen, nil)
	const text = "synthetic stable Claude PTY unknown across resume"
	const attempt = "restored-pty-unknown-original"
	oldURL := "/api/agents/" + m.ID + "/queue"
	body := map[string]any{"text": text, "submit": true, "source": "ios", "target": original}
	post := func() *DeliverResult {
		t.Helper()
		w := e.do(http.MethodPost, oldURL, body, bearer, func(r *http.Request) { r.Header.Set(attemptHeader, attempt) })
		var result DeliverResult
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Delivered || result.Item == nil ||
			result.Item.Native != nil || result.Item.DeliveryUnknown == "" || result.Item.Text != text || result.Item.Target == nil || !result.Item.Target.Matches(original) {
			t.Fatalf("original PTY unknown outcome lost: HTTP %d %+v", w.Code, result)
		}
		return &result
	}
	result := post()
	wantInput := ps + text + pe + "\r"
	waitNotificationInput(t, e, m.ID, wantInput)
	if inputs.Load() != 2 || nativeCalls.Load() != 0 {
		t.Fatalf("expected one PTY paste/Enter and no native handoff: PTY=%d native=%d", inputs.Load(), nativeCalls.Load())
	}
	checkpoint, _ := sessionQueuePath(m.ID)
	before, err := os.ReadFile(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodDelete, "/api/terminals/"+terminal.ID, nil, nil)
	var restored terminalView
	e.api(http.MethodPost, "/api/sessions/"+original.Session+"/resume", map[string]any{"ws": ws, "engine": "claude"}, &restored)
	if restored.Agent == nil || restored.Agent.Run == m.ID {
		t.Fatal("resume did not start a distinct managed run")
	}
	run := restored.Agent.Run
	currentURL := "/api/agents/" + run + "/queue"
	assertSource := func(count int) {
		t.Helper()
		for _, suffix := range []string{"", "?bounded=1"} {
			var view queueView
			e.api(http.MethodGet, currentURL+suffix, nil, &view)
			if view.Run != run || len(view.Items)+len(view.Later) != 0 || view.Pending != 0 || view.NativeHistory != count || len(view.NativeSources) != count {
				t.Fatalf("restored read-only PTY source count=%d: %+v", count, view)
			}
			if count == 1 && (view.NativeSources[0].SourceRun != m.ID || view.NativeSources[0].Target != original || view.NativeSources[0].NativeHistory != 1) {
				t.Fatalf("original target/run rebound: %+v", view.NativeSources[0])
			}
		}
	}
	assertSource(1)
	var sourceView queuePreviewView
	e.api(http.MethodGet, oldURL+"?bounded=1", nil, &sourceView)
	if sourceView.Run != m.ID || sourceView.WS != ws || sourceView.Identity != original || sourceView.Pending != 1 || sourceView.NativeHistory != 0 || len(sourceView.Items) != 1 ||
		sourceView.Items[0].ID != result.Item.ID || sourceView.Items[0].Native != nil || sourceView.Items[0].DeliveryUnknown == "" {
		t.Fatalf("source queue changed the original ordinary PTY category/counts: %+v", sourceView)
	}
	var full queueItemView
	e.api(http.MethodGet, oldURL+"/"+result.Item.ID, nil, &full)
	if full.Run != m.ID || full.WS != ws || full.Item.Text != text || full.Item.Native != nil || full.Item.DeliveryUnknown == "" || full.Item.Target == nil || *full.Item.Target != original {
		t.Fatalf("full original PTY unknown lost body/warning/identity: %+v", full)
	}
	if w := e.do(http.MethodGet, currentURL+"/"+result.Item.ID, nil, bearer); w.Code != http.StatusNotFound {
		t.Fatal("original item became part of the resumed send queue")
	}
	var cards []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	foundCard := false
	for _, card := range cards {
		if card.Run == m.ID {
			t.Fatal("closed original terminal still has a card")
		}
		if card.Run == run {
			foundCard = card.Queued == 0 && card.NativeHistory == 1
		}
	}
	if !foundCard {
		t.Fatal("resumed card lacks the read-only PTY unknown entry")
	}
	if after, err := os.ReadFile(checkpoint); err != nil || !bytes.Equal(before, after) {
		t.Fatal("resume/read changed the original durable body/attempt/target")
	}
	if w := e.do(http.MethodDelete, oldURL+"/"+result.Item.ID+"/native", nil, bearer); w.Code != http.StatusConflict {
		t.Fatal("ordinary PTY unknown was disguised as a native handoff")
	}
	sub, unsubscribe := e.s.agents.subscribe()
	defer unsubscribe()
	e.api(http.MethodDelete, oldURL+"/"+result.Item.ID+"?bounded=1", nil, nil)
	assertSource(0)
	notified := false
	for len(sub.C) > 0 {
		if event := <-sub.C; event.Run == run && event.WS == ws && event.Revision == "" && !event.Removed {
			notified = true
		}
	}
	if !notified {
		t.Fatal("removing the original PTY record did not refresh the resumed badge")
	}
	// Drop the queue reading and HTTP cache: the original attempt must now
	// replay from the hidden on-disk receipt, not an in-memory response.
	q, err := e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.loaded = false
	q.mu.Unlock()
	e.s.queue.release(m.ID, q)
	e.s.attempts = newAttemptCache()
	if replay := post(); replay.Item.ID != result.Item.ID || len(replay.Queue.Items) != 0 {
		t.Fatal("removed original attempt became a new visible item")
	}
	assertSource(0)
	for range 2 {
		e.s.queue.deliverAll()
	}
	oldInput, err := os.ReadFile(filepath.Join(e.home, "input-"+m.ID))
	if err != nil || string(oldInput) != wantInput || inputs.Load() != 2 || nativeCalls.Load() != 0 {
		t.Fatalf("resume/read/remove/attempt replay repeated original input: PTY=%d native=%d", inputs.Load(), nativeCalls.Load())
	}
	waitNotificationInput(t, e, run, "")
	var chat struct {
		Identity terminalAgentIdentity
		Items    []providers.ChatItem
	}
	e.api(http.MethodGet, "/api/terminals/"+restored.ID+"/chat", nil, &chat)
	if chat.Identity.Run != run || chat.Identity.Session != original.Session || len(chat.Items) != 0 {
		t.Fatalf("resume changed session or manufactured provider chat: %+v", chat)
	}
	if after, err := os.ReadFile(transcript); err != nil || !bytes.Equal(metadata, after) {
		t.Fatal("resume or read-only actions changed provider metadata")
	}
	t.Log("stable Claude PTY unknown: source history=1→0; original attempt replayed from disk; input frames=2→2; native calls=0; provider body rows=0")
}

package sessions_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/notify"
	"loom/internal/server"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

// A real-shaped Codex 0.163 rollout crosses every production adapter:
// native parser -> shared Live -> ObserveExternalSessions -> PollExternalOnce.
// Only /proc and its binding evidence are fixtures; no actual CLI is launched.
func TestExternalCodexQuestionReachesOutbox(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME"} {
		t.Setenv(name, filepath.Join(root, name))
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SHELL", "/bin/false")
	cwd := filepath.Join(root, "project")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	store := workspace.OpenAt(filepath.Join(root, "workspaces.json"))
	_, ws, err := store.CreateProject("通知演示", cwd)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../agent/providers/testdata/codex-async-ask.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	start := time.Now().UTC()
	var id string
	askAt := start.Add(time.Second)
	askIndex, replyIndex := -1, -1
	for i, line := range lines {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		payload := event["payload"].(map[string]any)
		if event["type"] == "session_meta" {
			id, payload["cwd"] = payload["id"].(string), cwd
		}
		at := start.Add(-time.Second)
		if strings.Contains(line, `"name":"request_user_input_async"`) {
			askIndex = i
		}
		if askIndex >= 0 {
			at = askAt
		}
		if replyIndex < 0 && strings.Contains(line, "<send_user_message_question_reply>") {
			replyIndex = i
		}
		if replyIndex >= 0 {
			at = askAt.Add(time.Second)
		}
		event["timestamp"] = at.Format(time.RFC3339Nano)
		b, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		lines[i] = string(b)
	}
	if askIndex < 0 || replyIndex <= askIndex {
		t.Fatal("fixture lost its native question/reply")
	}
	rollout := filepath.Join(os.Getenv("HOME"), ".codex", "sessions", "2026", "11", "12", "rollout-"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(end int) {
		t.Helper()
		if err := os.WriteFile(rollout, []byte(strings.Join(lines[:end], "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(askIndex)
	available := sessions.ExternalProcessFixture(t, providers.ManualSession{Engine: "codex", ID: id, CWD: cwd, Transcript: rollout, Binding: "process-fd"})
	web := fstest.MapFS{"index.html": {Data: []byte("<!doctype html><html><head><!--loom:importmap--><!--loom:boot--></head><body></body></html>")}}
	srv, err := server.New(strings.Repeat("a", 64), store, nil, web, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	var calls atomic.Int32
	webhook := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer webhook.Close()
	notices, err := notify.New(notify.Options{
		ConfigFile: filepath.Join(root, "notify.json"), Client: webhook.Client(),
		Now: func() time.Time { return start }, External: srv.ObserveExternalSessions, OutboxPoll: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer notices.Close()
	yes, no := true, false
	if _, err := notices.SetTargets(nil, []notify.TargetRequest{{ID: "fixture", Name: "本地测试", Kind: notify.KindJSON, URL: webhook.URL,
		Events: []string{notify.EventAgentQuestion}, IncludeBody: &yes, Enabled: &yes, OnlyWhenAway: &no}}); err != nil {
		t.Fatal(err)
	}
	observe := func(status string) []notify.ExternalSession {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			list, err := srv.ObserveExternalSessions(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(list) == 1 && list[0].Status == status {
				return list
			}
		}
		t.Fatalf("native state never became %q", status)
		return nil
	}
	observe("busy")
	notices.PollExternalOnce()
	if h := notices.History("", "", 0, time.Time{}); h.Total != 0 {
		t.Fatalf("busy session sent a question: %+v", h)
	}
	write(replyIndex)
	list := observe("waiting")
	if list[0].WS != ws.ID || list[0].WaitingFor != "Pick a color" || !list[0].StatusAt.Equal(askAt) {
		t.Fatalf("native question lost its identity: %+v", list)
	}
	notices.PollExternalOnce()
	available(false)
	if _, err := srv.ObserveExternalSessions(context.Background()); err == nil {
		t.Error("process-list failure returned an empty successful observation")
	}
	notices.PollExternalOnce()
	available(true)
	notices.PollExternalOnce()
	notices.PollExternalOnce()
	if h := notices.History("", "", 0, time.Time{}); h.Total != 1 || h.Records[0].Payload.Event != notify.EventAgentQuestion || !strings.Contains(h.Records[0].Payload.Body, "Pick a color") {
		t.Fatalf("one waiting episode must decide one outbox event: %+v", h)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if calls.Load() == 1 && notices.History("", "sent", 0, time.Time{}).Total == 1 {
			break
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("webhook received %d events, want 1", calls.Load())
	}
	write(len(lines))
	observe("idle")
	notices.PollExternalOnce()
	if h := notices.History("", "", 0, time.Time{}); h.Total != 1 {
		t.Fatalf("answering a question changed the event count: %+v", h)
	}
}

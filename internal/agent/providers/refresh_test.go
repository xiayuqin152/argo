package providers

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func replaceFile(t *testing.T, path string, lines ...any) {
	t.Helper()
	tmp := path + ".new"
	writeLines(t, tmp, lines...)
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func codexRefreshRun(t *testing.T) (model.Manifest, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	path := filepath.Join(home, "rollout-root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		native("event_msg", object{"type": "task_complete", "last_agent_message": "first"}, 2))
	m := model.Manifest{ID: store.NewID(), RootSessionID: "root", Transcript: path, NativeHome: home, Profile: model.Profile{Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m, path
}

// A transcript that was replaced, truncated or rebound is parsed from its first
// byte again. Refresh must not do that: it reports it and leaves its parsed
// state alone, so the caller can read the file elsewhere while the last
// snapshot stays on screen. Load still rebuilds, as it always did.
func TestRefreshLeavesAWholeReadToTheCaller(t *testing.T) {
	if isolate(t) {
		return
	}
	m, path := codexRefreshRun(t)
	var l Loader
	first, ok := l.Refresh(m)
	if !ok || first.Agents[0].Status != model.Done {
		t.Fatalf("a Loader that parsed nothing reads normally: ok=%v %+v", ok, first.Agents[0])
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"event_msg","timestamp":"2026-01-01T00:00:05Z","payload":{"type":"task_started","turn_id":"t2"}}` + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := l.Refresh(m); !ok || s.Agents[0].Status != model.Active {
		t.Fatalf("appended records are an incremental read: ok=%v %+v", ok, s.Agents[0])
	}

	replaceFile(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "x1"}, 1),
		native("event_msg", object{"type": "task_complete", "last_agent_message": "replaced", "error": object{"message": "boom"}}, 2),
		native("event_msg", object{"type": "task_started", "turn_id": "x2"}, 3))
	for i := 0; i < 2; i++ { // asking again does not consume anything either
		if s, ok := l.Refresh(m); ok {
			t.Fatalf("a replaced rollout was parsed again inside Refresh: %+v", s.Agents[0])
		}
	}
	if s := l.Load(m); s.Agents[0].Status != model.Active {
		t.Fatalf("Load must still rebuild from the replaced file: %+v", s.Agents[0])
	}
	if s, ok := l.Refresh(m); !ok || s.Agents[0].Status != model.Active {
		t.Fatalf("after the rebuild the new file reads incrementally: ok=%v %+v", ok, s.Agents[0])
	}

	// Truncated in place: smaller than what was read.
	if err := os.Truncate(path, 10); err != nil {
		t.Fatal(err)
	}
	if _, ok := l.Refresh(m); ok {
		t.Fatal("a truncated rollout was parsed again inside Refresh")
	}
}

func TestRefreshLeavesAReboundSessionToTheCaller(t *testing.T) {
	if isolate(t) {
		return
	}
	m, _ := codexRefreshRun(t)
	var l Loader
	if _, ok := l.Refresh(m); !ok {
		t.Fatal("first read")
	}
	other := filepath.Join(filepath.Dir(m.Transcript), "rollout-other.jsonl")
	writeLines(t, other, object{"type": "session_meta", "payload": object{"id": "other", "session_id": "other", "source": "cli"}},
		native("event_msg", object{"type": "task_started", "turn_id": "o1"}, 1))
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "other", Transcript: other}); err != nil {
		t.Fatal(err)
	}
	if s, ok := l.Refresh(m); ok {
		t.Fatalf("a rebound run was read from the start of its new session inside Refresh: %+v", s.Agents[0])
	}
	if s := l.Load(m); s.Agents[0].ID != "other" || s.Agents[0].Status != model.Active {
		t.Fatalf("Load follows the new session: %+v", s.Agents[0])
	}
}

func TestRefreshLeavesAReplacedClaudeTranscriptToTheCaller(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	path := filepath.Join(home, "session.jsonl")
	writeLines(t, path, claudePrompt("2026-01-01T00:00:01Z", "hi"),
		claudeAssistant("2026-01-01T00:00:02Z", "end_turn", object{"type": "text", "text": "hello"}))
	m := model.Manifest{ID: store.NewID(), RootSessionID: "sess", Transcript: path, NativeHome: home, CWD: home, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var l Loader
	if _, ok := l.Refresh(m); !ok {
		t.Fatal("first read")
	}
	replaceFile(t, path, claudePrompt("2026-01-01T00:01:01Z", "again"))
	if _, ok := l.Refresh(m); ok {
		t.Fatal("a replaced Claude transcript was parsed again inside Refresh")
	}
	if s := l.Load(m); len(s.Agents) == 0 || s.Agents[0].Status != model.Active {
		t.Fatalf("Load must rebuild from the replaced file: %+v", s.Agents)
	}
}

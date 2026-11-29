package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func nativeRecord(uuid, text string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "assistant", "uuid": uuid, "timestamp": "2026-10-31T10:00:00Z",
		"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}},
	})
	return string(b)
}

func writeNativeTranscript(t *testing.T, path string, records ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(records, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func (e *env) nativeRun(t *testing.T, name string, records ...string) (model.Manifest, string) {
	t.Helper()
	root := filepath.Join(e.home, name)
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(root, "session.jsonl")
	writeNativeTranscript(t, transcript, records...)
	var ws wsView
	e.createProject(name, []string{root}, &ws)
	m := model.Manifest{
		Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: root, WorkspaceID: ws.ID,
		RootSessionID: "sess-" + name, Transcript: transcript, Profile: model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m, transcript
}

func TestAgentNoticeKeepsRecordedIdentityWithoutTerminal(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(map[bool]string{false: "native-title", true: "manual-title"}[manual], func(t *testing.T) {
			e := newEnv(t)
			m, _ := e.nativeRun(t, "通知工作区", `{"type":"user","timestamp":"2026-11-03T10:00:00Z","message":{"role":"user","content":"整理今天的待办"}}`)
			if manual {
				m.Title = "手动 Agent 名"
				if err := store.Write(m.ID, "manifest.json", m); err != nil {
					t.Fatal(err)
				}
			}
			v, err := e.s.agents.team(m.ID, "")
			if err != nil || v.Title == "" || !strings.Contains(v.Title, map[bool]string{false: "整理今天的待办", true: m.Title}[manual]) {
				t.Fatalf("canonical title: %+v %v", v, err)
			}
			ws, err := e.s.WS.Get(m.WorkspaceID)
			if err != nil {
				t.Fatal(err)
			}
			for _, offline := range []bool{false, true} {
				client := e.s.PTY
				if offline {
					client = &ptyd.Client{Socket: filepath.Join(filepath.Dir(e.home), "unavailable.sock")}
				}
				s := &Server{PTY: client, WS: e.s.WS, ctx: e.s.ctx}
				s.agents, s.continues, s.ends = newAgentHub(s), newContinueEngine(s), newEndRecorder(s)
				s.trust = newTrustNotices()
				info, ok := s.AgentNotice(m.ID)
				if !ok || info.WS != m.WorkspaceID || info.WSName != ws.Name || info.Run != m.ID || info.Title != v.Title || info.Terminal != "" {
					t.Fatalf("identity without terminal (offline=%v): %+v, found=%v, want title=%q workspace=%q", offline, info, ok, v.Title, ws.Name)
				}
				if _, ok := s.AgentNotice("missing-run"); ok {
					t.Fatal("unknown run has a display identity")
				}
			}
		})
	}
}

// The member card is bounded: a long native answer is clipped to 12000 runes.
func TestAgentMemberCardClipsLongNativeAnswer(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	long := strings.Repeat("完整的回答段落。", 4000) // 32000 runes, well over the 12000 cap
	m, transcript := e.nativeRun(t, "native",
		nativeRecord("msg-long", long),
		nativeRecord("msg-other", "另一条回答"),
		nativeRecord("msg-repeat-a", "重复的文本"),
		nativeRecord("msg-repeat-b", "重复的文本"),
	)
	// A subagent's own transcript: the same reader must use its binding, not
	// the lead's.
	subDir := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeNativeTranscript(t, filepath.Join(subDir, "agent-child.jsonl"), nativeRecord("sub-msg", "子成员的完整回答"))

	member, ok, err := e.s.agents.member(context.Background(), m.ID, m.RootSessionID)
	if err != nil || !ok {
		t.Fatalf("member: %+v %v %v", member, ok, err)
	}
	var card *processItem
	for i := range member.Process {
		if strings.HasPrefix(member.Process[i].Text, "完整的回答段落。") {
			card = &member.Process[i]
		}
	}
	if card == nil {
		t.Fatalf("no card for the long answer in %+v", member.Process)
	}
	if got := len([]rune(card.Text)); got != 12000 {
		t.Fatalf("card summary = %d runes, want 12000", got)
	}
}

// A codex exec background task (v1.23 task:<id>) is a real member: its
// answer comes from the task's events.jsonl (top-level item.completed /
// agent_message), not from a Claude transcript, so the same identity path
// must work there without mixing tasks that reuse an item id.
func TestCodexExecTaskAnswerHasAnIdentityAndStaysInItsTask(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	long := strings.Repeat("外派任务的完整回答。", 2000) // 20000 runes, over the card cap
	m, _ := e.nativeRun(t, "tasks", nativeRecord("lead-msg", "主 Agent 回答"))

	writeTask := func(id, events, output string, extra map[string]any) {
		t.Helper()
		dir, err := providers.TasksDir()
		if err != nil {
			t.Fatal(err)
		}
		dir = filepath.Join(dir, id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		meta := map[string]any{
			"id": id, "name": "任务 " + id, "cli": "codex-alt", "engine": "codex", "run": m.ID,
			"workdir": m.CWD, "status": "completed", "created": "2026-10-31T10:00:00Z",
		}
		for k, v := range extra {
			meta[k] = v
		}
		b, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("后台任务"), 0600); err != nil {
			t.Fatal(err)
		}
		if events != "" {
			if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(events+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if output != "" {
			if err := os.WriteFile(filepath.Join(dir, "output.md"), []byte(output), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	event := func(id, text string) string {
		b, _ := json.Marshal(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"type": "agent_message", "id": id, "text": text},
		})
		return string(b)
	}
	writeTask("t1", event("exec-msg", long), "", nil)
	// The same item id in another task is a different message in a different
	// events.jsonl.
	writeTask("t2", event("exec-msg", "第二个任务的回答"), "", nil)
	// A runner answer with no native message: output.md is the only source and
	// has no identity, so a long one is clearly unreadable, not guessed.
	writeTask("t3", "", long, nil)
	// When the native answer exists, output.md is not used at all.
	writeTask("t4", event("exec-native", "原生回答"), "runner 的 fallback", nil)

	card := func(id string) processItem {
		t.Helper()
		v, ok, err := e.s.agents.member(context.Background(), m.ID, id)
		if err != nil || !ok {
			t.Fatalf("%s: %+v %v %v", id, v, ok, err)
		}
		for i := len(v.Process) - 1; i >= 0; i-- {
			if v.Process[i].Role == "assistant" {
				return v.Process[i]
			}
		}
		t.Fatalf("%s: no answer in %+v", id, v.Process)
		return processItem{}
	}

	c1 := card("task:t1")
	if len([]rune(c1.Text)) != 12000 {
		t.Fatalf("t1 card = %+v", c1)
	}
	// output.md fallback: a real answer, bounded like any card.
	c3 := card("task:t3")
	if len([]rune(c3.Text)) != 12000 {
		t.Fatalf("t3 card = %+v", c3)
	}
	// And with a native answer, the fallback file does not take over.
	c4 := card("task:t4")
	if c4.Text != "原生回答" {
		t.Fatalf("t4 card = %+v", c4)
	}
}

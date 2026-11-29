package server

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/store"
)

// FT16-02: resuming a closed Agent's session starts a new run. The user's
// messages still queued for the old run move to the new one (automation
// items stay where they were), the old queue says where they went, and the
// new run holds them until its CLI is ready. A failed write of the old queue
// moves nothing, so a later resume moves them once. A message pasted into
// the old CLI's input box (BG129-01) moves as an ordinary one.
func TestResumeMovesTheClosedRunsQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond})
	fakeAgent(t, e)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-7777-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, id, "排查登录失败", "原生标题")
	resume := func() terminalView {
		t.Helper()
		var v terminalView
		e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &v)
		if v.Agent == nil {
			t.Fatalf("resume: %+v", v)
		}
		return v
	}
	ids := func(items []queueItem) []string {
		out := []string{}
		for _, it := range items {
			out = append(out, it.ID)
		}
		return out
	}
	oldDoc := func(run string) queueDoc {
		t.Helper()
		var d queueDoc
		if err := store.Read(run, queueFileName, &d); err != nil {
			t.Fatal(err)
		}
		return d
	}

	first := resume()
	run1 := first.Agent.Run
	e.api(http.MethodDelete, "/api/terminals/"+first.ID, nil, nil)
	if err := store.Write(run1, queueFileName, queueDoc{Items: []queueItem{
		{ID: "u1", Text: "引用 a.go#L1-2", Source: "reference", Pasted: &pastedMark{At: time.Now()}},
		{ID: "a1", Text: "CI 失败", Submit: true, Source: "automation"},
		{ID: "u2", Text: "做完跑单测", Submit: true, Source: "composer"},
	}}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour).UTC()
	if err := store.Write(run1, laterFileName, laterDoc{Version: laterVersion, Items: []queueItem{{ID: "l1", Text: "7 点跑全量", Submit: true, Source: "composer", NotBefore: at}}}); err != nil {
		t.Fatal(err)
	}

	// The old run's directory refuses the write: the new run gets nothing.
	dir1, err := store.Dir(run1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir1, 0500); err != nil {
		t.Fatal(err)
	}
	second := resume()
	if err := os.Chmod(dir1, 0700); err != nil {
		t.Fatal(err)
	}
	if v := getQueue(t, e, second.Agent.Run); len(v.Items)+len(v.Later) != 0 {
		t.Fatalf("a failed move left items in the new run: %+v", v)
	}
	if got := ids(oldDoc(run1).Items); !reflect.DeepEqual(got, []string{"u1", "a1", "u2"}) {
		t.Fatalf("a failed move changed the old queue: %v", got)
	}

	e.api(http.MethodDelete, "/api/terminals/"+second.ID, nil, nil)
	third := resume()
	run3 := third.Agent.Run
	v := getQueue(t, e, run3)
	// BG129-01: the old CLI's input box held u1; the new one does not.
	if got := ids(v.Items); !reflect.DeepEqual(got, []string{"u1", "u2"}) || v.Items[0].Pasted != nil || !strings.Contains(v.Hold, "启动") || len(v.Later) != 1 || !v.Later[0].NotBefore.Equal(at) {
		t.Fatalf("new run's queue: %v hold %q later %+v", got, v.Hold, v.Later)
	}
	d := oldDoc(run1)
	if got := ids(d.Items); !reflect.DeepEqual(got, []string{"a1"}) || d.Moved == nil || d.Moved.Run != run3 || d.Moved.Count != 3 {
		t.Fatalf("old queue after the move: %v moved %+v", got, d.Moved)
	}

	if _, err := os.Stat(filepath.Join(dir1, laterFileName)); !os.IsNotExist(err) {
		t.Fatalf("the old run kept its scheduled file: %v", err)
	}

	// The CLI reports its start: the hold lifts and the queue rules apply.
	m3, err := store.Manifest(run3)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run3)
	t.Setenv("LOOM_LAUNCH_ID", m3.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": id, "source": "resume"})
	waitQueue(t, e, run3, func(v queueView) bool { return v.Hold != startingHold })
}

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/testisolate"
)

func taskBoardWriterProcess(t *testing.T) model.Runtime {
	t.Helper()
	cmd := exec.Command("/bin/cat")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { input.Close(); cmd.Wait() })
	rt := model.Runtime{PID: cmd.Process.Pid, ProcessStart: providers.ProcessStart(cmd.Process.Pid), Started: time.Now()}
	if rt.ProcessStart == "" {
		t.Fatal("fixture process has no start identity")
	}
	return rt
}

// Exercise the actual Web handlers without a browser or listening socket.
// One occupied slot keeps accepted rounds queued; native execution and
// runner autocontinue are exercised by the providers process fixtures.
func TestTaskBoardResumedWriterContinuation(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TASK_ID", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", dir)
	if err := os.Mkdir(filepath.Join(dir, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("PATH", testisolate.Path(dir))
	write(t, filepath.Join(dir, "config", "loom", "config.json"), `{"profiles":[
{"name":"Claude Code","engine":"claude","command":"claude"},
{"name":"Gemini CC","engine":"claude","command":"gemcc"}],"tasks":{"limit":1}}`)
	for _, cli := range []string{"claude", "gemcc", "systemd-run"} {
		if err := os.WriteFile(filepath.Join(dir, cli), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	old := model.Manifest{Version: 1, ID: "old-lead", Created: time.Now().Add(-time.Hour), WorkspaceID: "ws", CWD: dir,
		Profile: model.Profile{Engine: "codex", Command: "codex"}, NativeHome: filepath.Join(dir, ".codex"), Leader: true,
		RootSessionID: "native-lead", Transcript: filepath.Join(dir, ".codex", "sessions", "native-lead.jsonl")}
	if err := store.Create(old); err != nil {
		t.Fatal(err)
	}
	resumed := old
	resumed.ID, resumed.Created, resumed.Resume, resumed.TeamID = "resumed-lead", old.Created.Add(time.Minute), true, old.ID
	if err := store.Create(resumed); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(resumed.ID, "runtime.json", taskBoardWriterProcess(t)); err != nil {
		t.Fatal(err)
	}
	if run, err := providers.AgentRunFromPeer(os.Getpid()); err != nil || run != "" {
		t.Fatalf("handler fixture is itself a Lead: %q %v", run, err)
	}
	busy := taskBoardWriterProcess(t)
	protocolTaskFixture(t, providers.TaskMeta{ID: "occupied-slot", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "claude",
		Autonomy: providers.AutonomyReadonly, Workdir: t.TempDir(), Status: providers.TaskRunning, Created: time.Now(),
		PID: busy.PID, ProcessStart: busy.ProcessStart, RunnerPID: busy.PID, RunnerStart: busy.ProcessStart}, "")
	s := &Server{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/tasks/{id}/send", s.sendTask)
	mux.HandleFunc("POST /api/tasks/{id}/handoff", s.handoffTask)
	for _, action := range []string{"send", "handoff"} {
		t.Run(action, func(t *testing.T) {
			id := "writer-" + action
			parent, level := "original-parent", 2
			protocolTaskFixture(t, providers.TaskMeta{ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion, Run: old.ID, Team: "named-team",
				ParentTaskID: &parent, Level: &level, Engine: "claude", CLI: "claude", Profile: "Claude Code", Autonomy: providers.AutonomyFull,
				NativeHome: filepath.Join(dir, ".claude"), SessionID: id + "-native", Workdir: dir, Status: providers.TaskDone, Created: time.Now()}, "")
			body := `{"text":"continue after review"}`
			if action == "handoff" {
				body = `{"cli":"gemcc"}`
			}
			request := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/tasks/"+id+"/"+action, strings.NewReader(body)))
				return w
			}
			w := request()
			var reply struct{ ID, Status string }
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
				t.Fatalf("%s refused: %d %s", action, w.Code, w.Body)
			}
			next, err := providers.ReadTask(reply.ID)
			if err != nil || next.Status != providers.TaskQueued || next.Run != old.ID || providers.FamilyID(next) != id || next.ForceShared ||
				next.Team != "named-team" || next.ParentTaskID == nil || *next.ParentTaskID != parent || next.Level == nil || *next.Level != level {
				t.Fatalf("handler changed continuation identity: %+v %v", next, err)
			}
			if action == "send" && next.Prev != id || action == "handoff" && (next.Again != id || next.CLI != "gemcc") {
				t.Fatalf("wrong continuation path: %+v", next)
			}
			if err := providers.StopTask(next.ID); err != nil {
				t.Fatal(err)
			}
			if err := providers.DrainQueue(); err != nil {
				t.Fatal(err)
			}
			other := old
			other.ID, other.WorkspaceID = "unrelated-"+action, "unrelated-workspace"
			if err := store.Create(other); err != nil {
				t.Fatal(err)
			}
			rt := taskBoardWriterProcess(t)
			if err := store.Write(other.ID, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
			w = request()
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "write_conflict") || !strings.Contains(w.Body.String(), other.ID) {
				t.Fatalf("handler admitted another writer: %d %s", w.Code, w.Body)
			}
			ended := time.Now()
			rt.Exited = &ended
			if err := store.Write(other.ID, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
		})
	}
}

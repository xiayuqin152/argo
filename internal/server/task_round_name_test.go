package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/testisolate"
)

// Use the existing occupied-slot fixture: the real handler/provider creates
// queued records only, without a listener, PTY or native agent execution.
func TestTaskSendRoundNameHTTP(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("PATH", testisolate.Path(dir))
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := filepath.Join(home, ".codex")
	if err := os.MkdirAll(nativeHome, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "config", "loom", "config.json"), `{"profiles":[{"name":"Codex","engine":"codex","command":"codex"}],"tasks":{"limit":1}}`)
	for _, cli := range []string{"codex", "systemd-run"} {
		if err := os.WriteFile(filepath.Join(dir, cli), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	busy := taskBoardWriterProcess(t)
	protocolTaskFixture(t, providers.TaskMeta{ID: "occupied-slot", Engine: "codex", CLI: "codex", Status: providers.TaskRunning,
		Autonomy: providers.AutonomyReadonly, Workdir: t.TempDir(), Created: time.Now(),
		PID: busy.PID, ProcessStart: busy.ProcessStart, RunnerPID: busy.PID, RunnerStart: busy.ProcessStart}, "")
	s := &Server{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/tasks/{id}/send", s.sendTask)
	request := func(id string, body map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/tasks/"+id+"/send", strings.NewReader(string(data))))
		return w
	}
	for _, tc := range []struct {
		name, roundName, want string
		omit                  bool
	}{
		{"named", "实现与补验收", "实现与补验收", false},
		{"empty", "", "原轮名称", false},
		{"whitespace", " \t ", "原轮名称", false},
		{"omitted", "", "原轮名称", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, parent, level := "original-"+tc.name, "original-parent", 2
			orig := providers.TaskMeta{ID: id, TaskID: id, Name: "原轮名称", ProtocolVersion: providers.TaskProtocolVersion,
				Run: "lead", Team: "team", ParentTaskID: &parent, Level: &level, Role: "worker", Model: "gpt-6.1-sol",
				Engine: "codex", CLI: "codex", Profile: "Codex", Autonomy: providers.AutonomyReadonly,
				NativeHome: nativeHome, SessionID: id + "-native", Workdir: dir,
				Status: providers.TaskDone, Created: time.Now()}
			protocolTaskFixture(t, orig, "")
			body := map[string]string{"text": "继续新目标，保留旧成果"}
			if !tc.omit {
				body["roundName"] = tc.roundName
			}
			w := request(id, body)
			var reply struct{ ID, Status string }
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
				t.Fatalf("send refused: %d %s", w.Code, w.Body)
			}
			next, err := providers.ReadTask(reply.ID)
			if err != nil || next.Status != providers.TaskQueued || next.PID != 0 || next.RunnerPID != 0 || next.Name != tc.want ||
				next.Prev != id || providers.FamilyID(next) != id || next.SessionID != orig.SessionID || !next.Resume ||
				next.Profile != orig.Profile || next.Model != orig.Model || next.Role != orig.Role || next.Autonomy != orig.Autonomy ||
				next.Run != orig.Run || next.Team != orig.Team || next.Workdir != orig.Workdir || next.NativeHome != orig.NativeHome || next.ForceShared ||
				next.ParentTaskID == nil || *next.ParentTaskID != parent || next.Level == nil || *next.Level != level {
				t.Fatalf("named continuation identity: %+v, %v", next, err)
			}
			for taskID, prompt := range map[string]string{id: "fixture", next.ID: body["text"]} {
				path, err := providers.TaskFile(taskID, "prompt.md")
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != prompt {
					t.Fatalf("%s prompt: %q, %v", taskID, got, err)
				}
			}
			old, err := providers.ReadTask(id)
			if err != nil || old.Name != orig.Name || old.SessionID != orig.SessionID {
				t.Fatalf("old round changed: %+v, %v", old, err)
			}
			if w := request(id, body); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "session_busy") {
				t.Fatalf("queued session owner was not preserved: %d %s", w.Code, w.Body)
			}
			if err := providers.StopTask(next.ID); err != nil {
				t.Fatal(err)
			}
			if err := providers.DrainQueue(); err != nil {
				t.Fatal(err)
			}
			if stopped, err := providers.ReadTask(next.ID); err != nil || stopped.Status != providers.TaskCancelled {
				t.Fatalf("queued cancellation was not reconciled: %+v, %v", stopped, err)
			}
			if w := request(id, body); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "successor") {
				t.Fatalf("old execution accepted a second successor after the first ended: %d %s", w.Code, w.Body)
			}
		})
	}
	if w := request("occupied-slot", map[string]string{"text": "continue", "roundName": "must not rename"}); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "still running") {
		t.Fatalf("running execution accepted: %d %s", w.Code, w.Body)
	}
	if w := request("occupied-slot", map[string]string{"text": " ", "roundName": "name only"}); w.Code != http.StatusBadRequest {
		t.Fatalf("name replaced required text: %d %s", w.Code, w.Body)
	}
}

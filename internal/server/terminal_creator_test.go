package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/redact"
)

func TestTerminalCreatorViewCachesStateAndFailures(t *testing.T) {
	old := readTerminalTask
	defer func() { readTerminalTask = old }()
	reads := map[string]int{}
	readTerminalTask = func(id string) (providers.TaskMeta, error) {
		reads[id]++
		if id == "broken" {
			return providers.TaskMeta{}, errors.New("meta missing")
		}
		return providers.TaskMeta{ID: id, Name: "current worker", Status: providers.TaskDone, Outcome: providers.OutcomeBlocked}, nil
	}
	cache := newSetupSummaryCache()
	stored := &ptyd.TerminalCreator{Execution: "exec-1", Name: "snapshot worker"}
	for range 2 {
		got := terminalCreatorView(stored, cache)
		if got == nil || got.Execution != "exec-1" || got.Name != "current worker" || got.State != providers.TaskDone || got.Outcome != providers.OutcomeBlocked || got.Error != "" {
			t.Fatalf("current creator state: %+v", got)
		}
	}
	if reads["exec-1"] != 1 {
		t.Fatalf("one execution was read %d times in one list", reads["exec-1"])
	}
	for range 2 {
		got := terminalCreatorView(&ptyd.TerminalCreator{Execution: "broken", Name: "snapshot"}, cache)
		if got == nil || got.State != "unknown" || got.Name != "snapshot" || !strings.Contains(got.Error, "meta missing") {
			t.Fatalf("read failure must remain explicit unknown: %+v", got)
		}
	}
	if reads["broken"] != 1 {
		t.Fatalf("failed execution was read %d times in one list", reads["broken"])
	}
	if got := terminalCreatorView(nil, cache); got != nil {
		t.Fatalf("legacy record gained a creator: %+v", got)
	}
}

func TestTerminalViewIncludesCreatorWithoutPTY(t *testing.T) {
	old := readTerminalTask
	defer func() { readTerminalTask = old }()
	readTerminalTask = func(id string) (providers.TaskMeta, error) {
		return providers.TaskMeta{ID: id, Name: "visible worker", Status: providers.TaskDone, Outcome: providers.OutcomePartial}, nil
	}
	code := 0
	info := ptyd.Info{ID: "t1", WS: "w1", CWD: t.TempDir(), Alive: false, ExitCode: &code,
		Creator: &ptyd.TerminalCreator{Execution: "exec-visible", Name: "snapshot"}}
	v := (&Server{}).terminalViewCached(info, newSetupSummaryCache(), time.Now().Add(time.Second))
	if v.Alive || v.ExitCode == nil || *v.ExitCode != 0 {
		t.Fatalf("terminal lifecycle changed: %+v", v)
	}
	if v.Creator == nil || v.Creator.Execution != "exec-visible" || v.Creator.Name != "visible worker" || v.Creator.State != providers.TaskDone || v.Creator.Outcome != providers.OutcomePartial {
		t.Fatalf("terminalView lost creator or task state: %+v", v.Creator)
	}

	readTerminalTask = func(string) (providers.TaskMeta, error) {
		t.Fatal("legacy terminal must not read a task")
		return providers.TaskMeta{}, nil
	}
	legacy := (&Server{}).terminalViewCached(ptyd.Info{ID: "old", WS: "w1", CWD: t.TempDir()}, nil, time.Now().Add(time.Second))
	if legacy.Creator != nil {
		t.Fatalf("legacy terminalView gained a creator: %+v", legacy.Creator)
	}
}

func TestTerminalCreatorCLIRequestKeepsTaskRefusal(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home+"/state")
	putTaskMeta(t, providers.TaskMeta{ID: "exec-cli", Name: "CLI worker", Run: "lead", Status: providers.TaskRunning,
		PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Autonomy: providers.AutonomyFull, Created: time.Now()})

	s := &Server{Token: "fixture-token"}
	mux := http.NewServeMux()
	handled := false
	mux.HandleFunc("POST /api/terminals", func(w http.ResponseWriter, r *http.Request) {
		handled = true
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	// Creator provenance cannot grant the task permission to create a tab.
	caller := cliCaller{Task: "exec-cli", Run: "lead", Workspace: "w1", Agent: true, Peer: os.Getpid(),
		Creator: &ptyd.TerminalCreator{Execution: "exec-cli", Name: "CLI worker"}}
	_, err := s.cliRequest(context.Background(), mux, argocli.Request{Method: "POST", Path: "/api/terminals",
		Body: json.RawMessage(`{"ws":"w1","cwd":"/tmp"}`)}, caller)
	if err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "后台任务不能新建") {
		t.Fatalf("creator bypassed task creation refusal: %v", err)
	}
	if handled {
		t.Fatal("refused task reached creation handler")
	}
}

func TestTerminalCreatorProjectionMasksDisplayText(t *testing.T) {
	original := readTerminalTask
	defer func() { readTerminalTask = original }()
	const sample = "review password=fixture-only-value"
	masked := model.OneLine(redact.Text(sample))
	if masked == sample {
		t.Fatal("invalid fixture: existing redaction rule did not recognize sample")
	}
	for _, scenario := range []string{"current name", "stored name", "read error"} {
		t.Run(scenario, func(t *testing.T) {
			readTerminalTask = func(id string) (providers.TaskMeta, error) {
				if scenario == "current name" {
					return providers.TaskMeta{ID: id, Name: sample, Status: providers.TaskDone}, nil
				}
				return providers.TaskMeta{}, errors.New(sample)
			}
			got := terminalCreatorView(&ptyd.TerminalCreator{Execution: "fixture-execution", Name: sample}, nil)
			if got == nil {
				t.Fatal("missing creator")
			}
			if got.Execution != "fixture-execution" {
				t.Fatalf("redaction changed execution identity: %q", got.Execution)
			}
			value := got.Name
			if scenario == "read error" {
				value = got.Error
			}
			if value != masked {
				t.Fatalf("CREATOR_DISPLAY_REDACTION: %s bypasses the existing display redaction rule", scenario)
			}
		})
	}
}

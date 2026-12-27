package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
)

func stopActiveFixture(id, run string) providers.TaskMeta {
	m := summaryTestMeta(id)
	m.Run, m.Status, m.Prev, m.Again = run, providers.TaskStarting, "", ""
	return m
}

func TestTaskStopActiveParserRejectsMixedArgs(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	writeTeamTask(t, providers.TaskMeta{ID: "id", Run: "other", Status: providers.TaskQueued, ProtocolVersion: 1})
	for _, args := range [][]string{
		{}, {"two", "ids"},
		{"id", "--run", "team"}, {"--run=", "id"}, {"--active=false", "--run", "team", "id"},
		{"--team", "name", "id"},
		{"id", "--family", "family"}, {"--name", "name", "id"},
		{"--active"}, {"--active", "--run", ""},
		{"--active", "--run", "team", "id"},
		{"--active", "--run", "team", "--family", "family"},
		{"--active", "--run", "team", "--family", ""},
		{"--active", "--run", "team", "--name", "name"},
		{"--active", "--run", "team", "--name", ""},
		{"--active", "--run", "team", "--team", "name"},
		{"--active", "--run", "team", "--team", ""},
		{"--active", "--run", "team", "--team="},
	} {
		before := inboxState(t, state)
		out, err := capture(t, func() error { return taskStop(args) })
		unchanged := reflect.DeepEqual(before, inboxState(t, state))
		if control.ExitCode(err) != 2 || out != "" || !unchanged {
			t.Fatalf("usage %v: exit=%d unchanged=%t output=%q err=%v", args, control.ExitCode(err), unchanged, out, err)
		}
	}
	if err := taskStop([]string{"id", "--active=false"}); err != nil {
		t.Fatalf("single stop with batch mode disabled: %v", err)
	}
}

func TestTaskStopActiveEmptySelectionExitsZero(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	out, err := capture(t, func() error { return taskStop([]string{"--active", "--run", "empty"}) })
	if err != nil || !strings.Contains(out, "No active executions") || !strings.Contains(out, "empty") {
		t.Fatalf("empty selection must exit 0 with a friendly note: %q %v", out, err)
	}
}

func TestTaskStopActiveVerifiesCallerRun(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	writeTeamTask(t, stopActiveFixture("ours", "team"))
	t.Setenv("LOOM_RUN_ID", "forged")
	out, err := capture(t, func() error { return taskStop([]string{"--active", "--run", "other"}) })
	if err == nil || control.ExitCode(err) == 2 || out != "" {
		t.Fatalf("forged run must be refused with a non-usage error: %q %v", out, err)
	}
	if meta, err := providers.ReadTask("ours"); err != nil || meta.StopRequested {
		t.Fatalf("refused stop changed the team task: %+v %v", meta, err)
	}
	if _, err := providers.SelectActiveTaskIDs("other", false); err == nil {
		t.Fatal("environment run override accepted")
	}
}

func TestTaskStopActiveStopsRunningAndQueuedOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	team := model.Manifest{ID: "team", WorkspaceID: "ws", NativeHome: state, RootSessionID: "native",
		Transcript: state + "/sessions/native.jsonl", Profile: model.Profile{Engine: "codex"}, Created: time.Now().Add(-time.Hour)}
	if err := store.Create(team); err != nil {
		t.Fatal(err)
	}
	running := stopActiveFixture("running-1", team.ID)
	running.RunnerPID, running.RunnerStart = os.Getpid(), providers.ProcessStart(os.Getpid())
	queued := stopActiveFixture("queued-1", team.ID)
	queued.Status, queued.Executable, queued.Workdir = providers.TaskQueued, "/bin/false", state
	foreign := stopActiveFixture("foreign-1", "other-run")
	for _, task := range []providers.TaskMeta{running, queued, foreign} {
		writeTeamTask(t, task)
	}
	out, err := capture(t, func() error { return taskStop([]string{"--active", "--run", team.ID}) })
	if err != nil {
		t.Fatalf("batch stop: %v\n%s", err, out)
	}
	for _, want := range []string{"stopped running-1", "stopped queued-1", "stopped 2 active execution(s)", team.ID} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, "foreign-1") {
		t.Fatalf("foreign team task must never be selected: %q", out)
	}
	got, err := providers.ReadTask("running-1")
	if err != nil || !got.StopRequested || got.Ended() {
		t.Fatalf("running task only gets a stop request: %+v %v", got, err)
	}
	got, err = providers.ReadTask("queued-1")
	if err != nil || got.Status != providers.TaskCancelled || !got.StopRequested || !got.Ended() {
		t.Fatalf("queued task must settle as cancelled: %+v %v", got, err)
	}
	got, err = providers.ReadTask("foreign-1")
	if err != nil || got.StopRequested {
		t.Fatalf("foreign task must stay untouched: %+v %v", got, err)
	}
}

func TestTaskStopActiveDiscoverableInHelpAndSchema(t *testing.T) {
	if isolate(t) {
		return
	}
	if !strings.Contains(taskHelp, "task stop --active --run RUN") {
		t.Fatal("active stop missing from task help")
	}
	var doc struct {
		Commands []struct {
			Command string `json:"command"`
			Flags   []struct {
				Name       string `json:"name"`
				Type       string `json:"type"`
				TakesValue bool   `json:"takesValue"`
			} `json:"flags"`
		} `json:"commands"`
	}
	var schema bytes.Buffer
	if err := argoAgentContext([]string{"--group", "task"}, &schema, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(schema.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, cmd := range doc.Commands {
		if cmd.Command != "task stop" {
			continue
		}
		for _, flag := range cmd.Flags {
			if flag.Name == "--family" || flag.Name == "--name" || flag.Name == "--team" {
				t.Fatalf("task stop advertises unsupported selector %s", flag.Name)
			}
			if flag.Name == "--active" && flag.Type == "boolean" && !flag.TakesValue {
				count++
			}
		}
	}
	if count != 1 {
		t.Fatal("task stop schema must advertise --active exactly once")
	}
}

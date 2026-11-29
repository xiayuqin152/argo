package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/statefile"
)

func assertTaskCountsJSON(t *testing.T, out, want string) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal([]byte(out), &gotValue); err != nil {
		t.Fatalf("invalid counts JSON: %v: %q", err, out)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("counts:\n got %s\nwant %s", out, want)
	}
}

func TestTaskListCountsCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	at := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	original := model.Manifest{ID: "original", WorkspaceID: "ws", NativeHome: state, RootSessionID: "native", Transcript: filepath.Join(state, "native.jsonl"), Profile: model.Profile{Engine: "codex"}, Created: at}
	resumed := original
	resumed.ID, resumed.Resume, resumed.Created = "resumed", true, at.Add(time.Minute)
	for _, m := range []model.Manifest{original, resumed} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	base := providers.TaskMeta{Run: original.ID, Team: "team", CLI: "codex", Profile: "Codex", Model: "gpt-6-astra", Status: providers.TaskRunning, Created: at}
	for _, row := range []struct {
		id, family, run, team, profile, model, status string
	}{
		{"family", "family", original.ID, "team", "Codex", "gpt-6-astra", providers.TaskRunning},
		{"round-2", "family", resumed.ID, "team", "Codex", "gpt-6.1-sol", providers.TaskDone},
		{"starting", "starting", original.ID, "team", "Codex", "gpt-6-astra", providers.TaskStarting},
		{"queued", "queued", resumed.ID, "team", "Codex", "gpt-6.1-sol", providers.TaskQueued},
		{"unknown", "unknown", resumed.ID, "team", "", "", providers.TaskRunning},
		{"unknown-model", "unknown-model", original.ID, "team", "Codex", "", providers.TaskRunning},
		{"foreign-run", "foreign-run", "outside", "team", "Foreign", "other", providers.TaskFailed},
		{"foreign-team", "foreign-team", resumed.ID, "outside", "Foreign", "other", providers.TaskCancelled},
	} {
		m := base
		m.ID, m.TaskID, m.Run, m.Team, m.Profile, m.Model, m.Status = row.id, row.family, row.run, row.team, row.profile, row.model, row.status
		m.Name = "misleading gpt-6.1-sol title"
		if m.ID == "round-2" {
			m.Created, m.Prev = at.Add(time.Second), "family"
		}
		writeTeamTask(t, m)
	}
	// An accidental DrainQueue fails before it can start any worker.
	dir, _ := providers.TasksDir()
	if err := os.Mkdir(filepath.Join(dir, ".queue.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	before := inboxState(t, state)
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"executions", nil, `{"unit":"executions","total":6,"by_status":{"running":3,"starting":1,"queued":1,"done":1},"by_profile_model":[{"profile":null,"model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":"gpt-6-astra","total":2,"by_status":{"running":1,"starting":1,"queued":0}},{"profile":"Codex","model":"gpt-6.1-sol","total":2,"by_status":{"running":0,"starting":0,"queued":1,"done":1}}]}`},
		{"families", []string{"--latest"}, `{"unit":"families","total":5,"by_status":{"running":2,"starting":1,"queued":1,"done":1},"by_profile_model":[{"profile":null,"model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":"gpt-6-astra","total":1,"by_status":{"running":0,"starting":1,"queued":0}},{"profile":"Codex","model":"gpt-6.1-sol","total":2,"by_status":{"running":0,"starting":0,"queued":1,"done":1}}]}`},
		{"active-executions", []string{"--active", "--json"}, `{"unit":"executions","total":5,"by_status":{"running":3,"starting":1,"queued":1},"by_profile_model":[{"profile":null,"model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":"gpt-6-astra","total":2,"by_status":{"running":1,"starting":1,"queued":0}},{"profile":"Codex","model":"gpt-6.1-sol","total":1,"by_status":{"running":0,"starting":0,"queued":1}}]}`},
		{"active-families", []string{"--latest", "--active"}, `{"unit":"families","total":4,"by_status":{"running":2,"starting":1,"queued":1},"by_profile_model":[{"profile":null,"model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":"gpt-6-astra","total":1,"by_status":{"running":0,"starting":1,"queued":0}},{"profile":"Codex","model":"gpt-6.1-sol","total":1,"by_status":{"running":0,"starting":0,"queued":1}}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"list", "--counts", "--run", resumed.ID, "--team", "team"}, tt.args...)
			out, err := capture(t, func() error { return taskCommand(args) })
			if err != nil {
				t.Fatal(err)
			}
			assertTaskCountsJSON(t, out, tt.want)
		})
	}
	for _, tt := range []struct {
		run, team, status string
	}{
		{"outside", "team", "failed"},
		{resumed.ID, "outside", "cancelled"},
	} {
		out, err := capture(t, func() error { return taskList([]string{"--counts", "--run", tt.run, "--team", tt.team}) })
		if err != nil {
			t.Fatal(err)
		}
		assertTaskCountsJSON(t, out, `{"unit":"executions","total":1,"by_status":{"running":0,"starting":0,"queued":0,"`+tt.status+`":1},"by_profile_model":[{"profile":"Foreign","model":"other","total":1,"by_status":{"running":0,"starting":0,"queued":0,"`+tt.status+`":1}}]}`)
	}
	if !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatal("counts changed task metadata or queue state")
	}
	// Latest is selected globally before intersecting run/team/active filters.
	writeTeamTask(t, providers.TaskMeta{ID: "moved", TaskID: "family", Run: "outside", Team: "outside", Status: providers.TaskDone, Created: at.Add(time.Minute)})
	before = inboxState(t, state)
	out, err := capture(t, func() error {
		return taskList([]string{"--counts", "--run", resumed.ID, "--team", "team", "--latest"})
	})
	if err != nil {
		t.Fatal(err)
	}
	assertTaskCountsJSON(t, out, `{"unit":"families","total":4,"by_status":{"running":2,"starting":1,"queued":1},"by_profile_model":[{"profile":null,"model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":null,"total":1,"by_status":{"running":1,"starting":0,"queued":0}},{"profile":"Codex","model":"gpt-6-astra","total":1,"by_status":{"running":0,"starting":1,"queued":0}},{"profile":"Codex","model":"gpt-6.1-sol","total":1,"by_status":{"running":0,"starting":0,"queued":1}}]}`)
	if !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatal("counts changed task metadata or queue state")
	}
}

func TestTaskListCountsReadOnlyDamageAndUnknown(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	for _, m := range []providers.TaskMeta{
		{ID: "lost", Status: providers.TaskStarting, Created: time.Now().Add(-time.Hour)},
		{ID: "known-model", Status: providers.TaskQueued, CLI: "codex", Model: "gpt-6.1-sol"},
		{ID: "literal-unknown", Status: providers.TaskCancelled, Profile: "unknown", Model: "unknown"},
		{ID: "crashed", Status: providers.TaskCrashed},
		{ID: "legacy", Status: "completed", ReportFile: "report.md"},
	} {
		writeTeamTask(t, m)
	}
	dir, _ := providers.TasksDir()
	if err := os.Mkdir(filepath.Join(dir, ".queue.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"report.md", "events.jsonl", "output.txt", "result.txt"} {
		path, _ := providers.TaskFile("legacy", name)
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A readable future-version record stays visible without publishing a
	// global health warning, matching the existing metadata decoder.
	futurePath, _ := providers.TaskFile("crashed", "meta.json")
	if err := os.WriteFile(futurePath, []byte(`{"version":999,"id":"crashed","status":"crashed"}`), 0600); err != nil {
		t.Fatal(err)
	}
	before := inboxState(t, state)
	warnings := statefile.Warnings()
	out, err := capture(t, func() error { return taskList([]string{"--counts"}) })
	if err != nil {
		t.Fatal(err)
	}
	want := `{"unit":"executions","total":5,"by_status":{"running":0,"starting":1,"queued":1,"done":1,"cancelled":1,"crashed":1},"by_profile_model":[{"profile":null,"model":null,"total":3,"by_status":{"running":0,"starting":1,"queued":0,"done":1,"crashed":1}},{"profile":null,"model":"gpt-6.1-sol","total":1,"by_status":{"running":0,"starting":0,"queued":1}},{"profile":"unknown","model":"unknown","total":1,"by_status":{"running":0,"starting":0,"queued":0,"cancelled":1}}]}`
	assertTaskCountsJSON(t, out, want)
	if !reflect.DeepEqual(before, inboxState(t, state)) || !reflect.DeepEqual(warnings, statefile.Warnings()) {
		t.Fatal("counts refreshed, migrated or opened task bodies")
	}
	writeTeamTask(t, providers.TaskMeta{ID: "broken"})
	path, _ := providers.TaskFile("broken", "meta.json")
	if err := os.WriteFile(path, []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	before = inboxState(t, state)
	out, err = capture(t, func() error { return taskList([]string{"--counts"}) })
	if control.ExitCode(err) != 1 {
		t.Fatalf("unreadable task must exit 1: %v", err)
	}
	assertTaskCountsJSON(t, out, want)
	if !reflect.DeepEqual(before, inboxState(t, state)) || !reflect.DeepEqual(warnings, statefile.Warnings()) {
		t.Fatal("damaged metadata query published warnings or rewrote state")
	}
	for _, args := range [][]string{{"--counts", "--run", "absent"}, {"--counts", "--team", "absent", "--active", "--latest"}} {
		out, err = capture(t, func() error { return taskList(args) })
		if control.ExitCode(err) != 1 {
			t.Fatalf("filtered damaged task must still report incomplete: %v", err)
		}
		unit := "executions"
		if args[len(args)-1] == "--latest" {
			unit = "families"
		}
		assertTaskCountsJSON(t, out, `{"unit":"`+unit+`","total":0,"by_status":{"running":0,"starting":0,"queued":0},"by_profile_model":[]}`)
	}
}

func TestTaskListCountsEmptyAndUsage(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	before := inboxState(t, state)
	for _, tt := range []struct {
		args []string
		unit string
	}{
		{[]string{"--counts"}, "executions"},
		{[]string{"--counts", "--run", "absent", "--team", "absent", "--latest", "--active"}, "families"},
	} {
		out, err := capture(t, func() error { return taskList(tt.args) })
		if err != nil {
			t.Fatal(err)
		}
		assertTaskCountsJSON(t, out, `{"unit":"`+tt.unit+`","total":0,"by_status":{"running":0,"starting":0,"queued":0},"by_profile_model":[]}`)
	}
	out, err := capture(t, func() error { return taskList([]string{"--counts", "--summary"}) })
	if control.ExitCode(err) != 2 || out != "" || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("incompatible output modes: %q %v", out, err)
	}
	out, err = capture(t, func() error { return taskList([]string{"--counts", "unexpected"}) })
	if control.ExitCode(err) != 2 || out != "" {
		t.Fatalf("unexpected positional argument: %q %v", out, err)
	}
	if !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatal("empty/usage query changed state")
	}
}

func TestTaskListCountsHelpAndSchema(t *testing.T) {
	if !strings.Contains(taskHelp, "--counts") {
		t.Fatal("task help does not advertise --counts")
	}
	for _, args := range [][]string{nil, {"--group", "task"}} {
		var out strings.Builder
		if err := argoAgentContext(args, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Commands []struct {
				Command string `json:"command"`
				Flags   []struct {
					Name       string `json:"name"`
					Type       string `json:"type"`
					TakesValue bool   `json:"takesValue"`
				} `json:"flags"`
			} `json:"commands"`
		}
		if err := json.Unmarshal([]byte(out.String()), &schema); err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, command := range schema.Commands {
			for _, flag := range command.Flags {
				if command.Command == "task list" && flag.Name == "--counts" && flag.Type == "boolean" && !flag.TakesValue {
					found++
				}
			}
		}
		if found != 1 {
			t.Fatalf("--counts must appear exactly once as a boolean: %d", found)
		}
	}
}

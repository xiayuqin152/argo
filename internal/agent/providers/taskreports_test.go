package providers

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func reportRecord(t *testing.T, meta TaskMeta) {
	t.Helper()
	path, err := TaskFile(meta.ID, "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(taskFile{Version: 2, TaskMeta: meta})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func reportState(t *testing.T, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		state[path] = info.Mode().String() + info.ModTime().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			state[path] += string(data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestReadPreviousTaskReports(t *testing.T) {
	if isolate(t) {
		return
	}
	root := taskTestEnvironment(t)
	for _, m := range []model.Manifest{{ID: "run", WorkspaceID: "ws"}, {ID: "other-run", WorkspaceID: "other-ws"}} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	code := 7
	report := func(a bool) *TaskReport {
		return &TaskReport{Status: "partial", Summary: "same summary", Changed: []string{"old.go"}, Commits: []string{},
			Verified: []VerifiedStep{{Cmd: "A", OK: a}, {Cmd: "B", OK: !a}}, Assumptions: []string{}, Blockers: []string{"still open"}}
	}
	previous := TaskMeta{ID: "previous", TaskID: "family", Run: "run", Status: TaskDone, Report: report(false),
		Crosscheck: []VerifiedCrosscheck{{Cmd: "A", Found: CrossFailed, ExitCode: &code}, {Cmd: "B", Found: CrossOK}}}
	current := TaskMeta{ID: "current", TaskID: "family", Run: "run", Prev: previous.ID, Status: TaskStarting, Report: report(true),
		Crosscheck: []VerifiedCrosscheck{{Cmd: "A", Found: CrossOK}, {Cmd: "B", Found: CrossFailed, ExitCode: &code}}}
	reportRecord(t, previous)
	reportRecord(t, current)
	// FIFO traps make an accidental stream/artifact/other-task read fail the
	// bounded test. None are opened by the production comparison entry point.
	for _, id := range []string{previous.ID, current.ID, "unrelated", "latest"} {
		for _, file := range []string{"events.jsonl", "output.md", "prompt.md", "runner.log", "report.md"} {
			path, _ := TaskFile(id, file)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	trap, _ := TaskFile("unrelated", "meta.json")
	if err := syscall.Mkfifo(trap, 0600); err != nil {
		t.Fatal(err)
	}
	current.ReportFile, _ = TaskFile("current", "report.md")
	reportRecord(t, current)
	before := reportState(t, root)
	view, err := ReadPreviousTaskReports("run", "ws", "current")
	if err != nil || view.Previous == nil || view.Previous.ExecutionID != "previous" || view.Current.ExecutionID != "current" {
		t.Fatalf("pair: %+v %v", view, err)
	}
	if view.Current.Report.Status != "partial" || view.Previous.Report.Summary != "same summary" || !view.Current.Report.Verified[0].OK || view.Previous.Report.Verified[0].OK || view.Current.Report.Verified[1].OK || !view.Previous.Report.Verified[1].OK {
		t.Fatalf("equal aggregates hid swapped failures: %+v", view)
	}
	if !reflect.DeepEqual(view.Current.Crosscheck, current.Crosscheck) || !reflect.DeepEqual(view.Previous.Crosscheck, previous.Crosscheck) {
		t.Fatal("lost per-execution crosschecks")
	}
	if !reflect.DeepEqual(before, reportState(t, root)) {
		t.Fatal("comparison changed stored state")
	}
	// A successor has appeared; asking for current still returns the same pair.
	reportRecord(t, TaskMeta{ID: "latest", TaskID: "family", Run: "run", Prev: "current", Report: &TaskReport{Summary: "DO_NOT_RETURN_LATEST"}})
	newView, err := ReadPreviousTaskReports("run", "ws", "current")
	if err != nil || !reflect.DeepEqual(view, newView) {
		t.Fatalf("latest changed the exact pair: %+v %v", newView, err)
	}
	for _, tc := range []struct {
		name string
		edit func(*TaskMeta, *TaskMeta)
		code string
	}{
		{"no prev (ignore again)", func(c, p *TaskMeta) { c.Prev, c.Again = "", p.ID }, "no_previous"},
		{"missing prev", func(c, p *TaskMeta) { c.Prev = "missing" }, "not_found"},
		{"invalid prev", func(c, p *TaskMeta) { c.Prev = "../escape" }, "invalid_id"},
		{"self prev", func(c, p *TaskMeta) { c.Prev = c.ID }, "previous_is_current"},
		{"wrong family", func(c, p *TaskMeta) { p.TaskID = "foreign-family" }, "family_mismatch"},
		{"wrong run/workspace", func(c, p *TaskMeta) { p.Run = "other-run" }, "run_mismatch"},
		{"wrong team", func(c, p *TaskMeta) { p.Team = "foreign-team" }, "run_mismatch"},
		{"wrong recorded ID", func(c, p *TaskMeta) { c.Prev = "wrong-id" }, "id_mismatch"},
		{"unreadable prev", func(c, p *TaskMeta) { c.Prev = "broken" }, "unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, p := current, previous
			tc.edit(&c, &p)
			p.Report = &TaskReport{Summary: "FOREIGN_REPORT_MUST_NOT_LEAK"}
			reportRecord(t, c)
			reportRecord(t, p)
			wrong, _ := TaskFile("wrong-id", "meta.json")
			if err := os.MkdirAll(filepath.Dir(wrong), 0700); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(taskFile{Version: 2, TaskMeta: p})
			if err := os.WriteFile(wrong, data, 0600); err != nil {
				t.Fatal(err)
			}
			broken, _ := TaskFile("broken", "meta.json")
			if err := os.MkdirAll(filepath.Dir(broken), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(broken, []byte("{broken"), 0600); err != nil {
				t.Fatal(err)
			}
			before := reportState(t, root)
			v, err := ReadPreviousTaskReports("run", "ws", c.ID)
			if err != nil || v.Unavailable == nil || v.Unavailable.Code != tc.code || v.Previous != nil {
				t.Fatalf("unavailable: %+v %v, want %s", v, err, tc.code)
			}
			wire, _ := json.Marshal(v)
			if strings.Contains(string(wire), "FOREIGN_REPORT_MUST_NOT_LEAK") || !reflect.DeepEqual(before, reportState(t, root)) {
				t.Fatal("unavailable previous leaked metadata or wrote state")
			}
		})
	}
	for _, missing := range []string{"current", "previous"} {
		t.Run("missing report "+missing, func(t *testing.T) {
			c, p := current, previous
			if missing == "current" {
				c.Report = nil
			} else {
				p.Report = nil
			}
			reportRecord(t, c)
			reportRecord(t, p)
			v, err := ReadPreviousTaskReports("run", "ws", "current")
			if err != nil || v.Previous == nil || v.Verified != nil || (missing == "current" && v.Current.Report != nil) || (missing == "previous" && v.Previous.Report != nil) {
				t.Fatalf("missing report is not unknown: %+v %v", v, err)
			}
		})
	}
	reportRecord(t, current)
	for _, tc := range []struct{ run, ws, id, code string }{
		{"", "ws", "current", "scope_missing"}, {"run", "other-ws", "current", "workspace_mismatch"},
		{"other-run", "other-ws", "current", "run_mismatch"}, {"run", "ws", "missing", "not_found"}, {"run", "ws", "..", "invalid_id"},
	} {
		v, err := ReadPreviousTaskReports(tc.run, tc.ws, tc.id)
		var issue *TaskReportProblem
		if !errors.As(err, &issue) || issue.Code != tc.code || v.Current.Report != nil {
			t.Fatalf("current boundary %+v: %+v %v", tc, v, err)
		}
	}
}

func TestAlignReportSteps(t *testing.T) {
	previous := []VerifiedStep{{Cmd: "A"}, {Cmd: "repeat", OK: true}, {Cmd: "repeat"}, {Cmd: "old"}, {Cmd: "echo old"}}
	current := []VerifiedStep{{Cmd: "repeat"}, {Cmd: "A", OK: true}, {Cmd: "repeat", OK: true}, {Cmd: "echo  old"}, {Cmd: "repeat"}}
	rows := alignReportSteps(previous, current)
	want := [][2]int{{1, 0}, {0, 1}, {2, 2}, {-1, 3}, {-1, 4}, {3, -1}, {4, -1}}
	if len(rows) != len(want) {
		t.Fatalf("rows=%+v", rows)
	}
	for i, row := range rows {
		got := [2]int{-1, -1}
		if row.PreviousIndex != nil {
			got[0] = *row.PreviousIndex
		}
		if row.CurrentIndex != nil {
			got[1] = *row.CurrentIndex
		}
		if got != want[i] {
			t.Fatalf("row %d: %v, want %v", i, got, want[i])
		}
	}
}

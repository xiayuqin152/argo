package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/statefile"
)

func inboxEnvironment(t *testing.T) string {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	return state
}

func inboxMessage(id, kind string, seq uint64) providers.TaskMessage {
	return providers.TaskMessage{
		TaskFrame: providers.TaskFrame{Version: 1, Kind: kind, Summary: kind + " summary"},
		ID:        fmt.Sprintf("%s:r0:%d", id, seq), Seq: seq, At: time.Date(2026, 11, 16, 0, 0, 0, 123, time.UTC),
	}
}

func inboxRecord(id, run string, messages ...providers.TaskMessage) providers.TaskMeta {
	return providers.TaskMeta{ID: id, Run: run, ProtocolVersion: 1, Status: providers.TaskDone,
		Coordination: &providers.TaskCoordination{Sequence: 10, Messages: messages}}
}

func readInboxCLI(t *testing.T, args ...string) (providers.TaskInboxView, string, error) {
	t.Helper()
	out, err := capture(t, func() error { return taskCommand(append([]string{"inbox", "--json"}, args...)) })
	var view providers.TaskInboxView
	if out != "" {
		if decodeErr := json.Unmarshal([]byte(out), &view); decodeErr != nil {
			t.Fatalf("inbox JSON: %v: %s", decodeErr, out)
		}
	}
	return view, out, err
}

// Snapshot only this test's fixture state, including file metadata. FIFOs make
// an accidental transcript/report read block until the bounded test timeout.
func inboxState(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		value := fmt.Sprintf("%v %v", info.Mode(), info.ModTime())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += string(data)
		}
		out[path] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTaskInboxHistoryPaginationAndReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	oldRun := model.Manifest{ID: "old-run", WorkspaceID: "ws", NativeHome: state, RootSessionID: "native", Transcript: filepath.Join(state, "sessions", "native.jsonl"), Profile: model.Profile{Engine: "codex"}, Created: time.Now().Add(-time.Hour)}
	resumed := oldRun
	resumed.ID, resumed.Resume, resumed.Created = "resumed", true, time.Now()
	for _, m := range []model.Manifest{oldRun, resumed} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		// Historical v0 manifest: readers upgrade it only in memory.
		dir, _ := store.Dir(m.ID)
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	acked := inboxMessage("old", "blocked", 1)
	question := inboxMessage("old", "question", 2)
	question.Question = &providers.TaskQuestion{Text: "decision?", Blocking: true}
	result := inboxMessage("old", "result", 4)
	result.ID, result.Source.Retry = "old:r2:4", 2
	result.Report = &providers.TaskReport{Status: "done", Summary: "\x1b[31m中文\n" + strings.Repeat("界", 250), Changed: []string{"NOT_PROJECTED"}, Verified: []providers.VerifiedStep{{Cmd: "fixture", OK: true}}}
	result.ReportFile = "research/" + strings.Repeat("long-path/", 30) + "report.md"
	old := inboxRecord("old", oldRun.ID, result, acked, question) // deliberate storage disorder
	old.TaskID, old.Attempts, old.Report, old.ReportFile = "family", 2, result.Report, "latest-report.md"
	old.Coordination.AckedThrough = 1
	old.Coordination.NativeComplete = true
	progress := inboxMessage("old", "progress", 3)
	progress.Summary = "PROGRESS_NOT_IN_INBOX"
	old.Coordination.Progress = &progress
	latest := inboxRecord("latest", resumed.ID, inboxMessage("latest", "result", 1))
	latest.TaskID, latest.Prev, latest.Coordination.AckedThrough = "family", old.ID, 1
	first := inboxRecord("z-earlier", resumed.ID, inboxMessage("z-earlier", "blocked", 1))
	first.Coordination.Messages[0].At = first.Coordination.Messages[0].At.Add(-time.Second)
	queued := inboxRecord("queued", resumed.ID)
	queued.Status, queued.Created = providers.TaskQueued, time.Now().Add(-time.Hour)
	lost := inboxRecord("lost-runner", resumed.ID)
	lost.Status, lost.Created = providers.TaskStarting, time.Now().Add(-time.Hour)
	for _, task := range []providers.TaskMeta{old, latest, first, queued, lost, inboxRecord("foreign", "other", inboxMessage("foreign", "result", 1))} {
		writeTeamTask(t, task)
	}
	// Future foreign metadata must not publish global health warnings or leak
	// the foreign record's path while identifying this command's caller.
	foreignPath, _ := providers.TaskFile("foreign", "meta.json")
	if err := os.WriteFile(foreignPath, []byte(`{"version":999,"id":"foreign","run":"other"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(model.Manifest{ID: "foreign-run"}); err != nil {
		t.Fatal(err)
	}
	foreignDir, _ := store.Dir("foreign-run")
	if err := os.WriteFile(filepath.Join(foreignDir, "manifest.json"), []byte(`{"version":999,"id":"foreign-run"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"events.jsonl", "output.txt", "result.txt", "latest-report.md"} {
		path, _ := providers.TaskFile(old.ID, name)
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"review.json", "runtime.json"} {
		path, _ := providers.TaskFile(old.ID, name)
		if err := os.WriteFile(path, []byte("fixture unchanged"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := inboxState(t, state)
	warnings := statefile.Warnings()
	var items []providers.TaskInboxItem
	cursor := ""
	for page := 0; page < 3; page++ {
		view, _, err := readInboxCLI(t, "--run", resumed.ID, "--limit", "1", "--after", cursor)
		if err != nil || view.Incomplete || len(view.Items) != 1 || view.HasMore != (page < 2) {
			t.Fatalf("page %d: %+v %v", page, view, err)
		}
		items = append(items, view.Items...)
		cursor = view.NextCursor
	}
	if got := []string{items[0].MessageID, items[1].MessageID, items[2].MessageID}; !slices.Equal(got, []string{"z-earlier:r0:1", question.ID, result.ID}) {
		t.Fatalf("history/retry/order: %v", got)
	}
	if items[1].TaskID != "family" || items[1].Retry != 0 || items[2].Retry != 2 || items[2].Run != oldRun.ID || items[2].ResultStatus != "done" || items[2].Outcome != providers.OutcomeReportedDone || items[2].ReportFile != result.ReportFile || items[1].ReportFile != "" {
		t.Fatalf("message projection: %+v", items)
	}
	if utf8.RuneCountInString(items[2].Summary) != 200 || !strings.HasSuffix(items[2].Summary, "…") || strings.ContainsAny(items[2].Summary, "\n\x1b") || !strings.HasPrefix(items[2].Summary, "中文 ") {
		t.Fatalf("summary: %q", items[2].Summary)
	}
	text, err := capture(t, func() error { return taskCommand([]string{"inbox", "--run", resumed.ID}) })
	if err != nil || !strings.Contains(text, result.ID) || !strings.Contains(text, result.ReportFile) || strings.Contains(text, "NOT_PROJECTED") || strings.Contains(text, progress.Summary) {
		t.Fatalf("compact text: %s %v", text, err)
	}
	if after := inboxState(t, state); !reflect.DeepEqual(before, after) {
		t.Fatal("inbox changed fixture state (including queue, ack, review or runtime)")
	}
	if !reflect.DeepEqual(warnings, statefile.Warnings()) {
		t.Fatal("inbox published unscoped global health warnings")
	}
	// v2 readers leave history untouched; its first actual rewrite backs it up.
	legacy, err := store.Manifest(oldRun.ID)
	if err != nil || legacy.Version != 2 || legacy.LeadPrompt != nil {
		t.Fatalf("ordinary lazy decode: %+v %v", legacy, err)
	}
	if !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatal("ordinary lazy read changed historical state")
	}
	legacy.Title = "updated after observation"
	if err := store.Write(oldRun.ID, "manifest.json", legacy); err != nil {
		t.Fatal(err)
	}
	oldDir, _ := store.Dir(oldRun.ID)
	backups, err := filepath.Glob(filepath.Join(oldDir, "manifest.json.pre-v2-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("first manifest write lost migration backup: %v %v", backups, err)
	}
	if _, err := store.Manifest("foreign-run"); err != nil {
		t.Fatal(err)
	}
	if len(statefile.Warnings()) != len(warnings)+1 {
		t.Fatal("ordinary future manifest read lost its health warning")
	}
}

// Each page observes current metadata in time order. A new sweep must
// include late unacknowledged receipts, even before the previous cursor.
func TestTaskInboxNewSweepIncludesLateMessages(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	first := inboxMessage("running", "blocked", 1)
	second := inboxMessage("running", "blocked", 2)
	second.At = first.At.Add(time.Second)
	task := inboxRecord("running", "run", first, second)
	task.Status, task.Coordination.Sequence = providers.TaskRunning, second.Seq
	writeTeamTask(t, task)
	page, _, err := readInboxCLI(t, "--run", "run", "--limit", "1")
	if err != nil || len(page.Items) != 1 || page.Items[0].MessageID != first.ID || page.NextCursor == "" {
		t.Fatalf("first page: %+v %v", page, err)
	}

	late := inboxMessage(task.ID, "blocked", 3)
	late.At = first.At.Add(-time.Second)
	task.Coordination.Sequence = late.Seq
	task.Coordination.Messages = append(task.Coordination.Messages, late)
	writeTeamTask(t, task)
	other := inboxMessage("late", "blocked", 1)
	other.At = late.At.Add(-time.Second)
	writeTeamTask(t, inboxRecord("late", "run", other))
	if _, err := providers.AckTask(task.ID, first.ID, task.Run); err != nil {
		t.Fatal(err)
	}

	before := inboxState(t, state)
	fresh, _, err := readInboxCLI(t, "--run", "run")
	var got []string
	for _, item := range fresh.Items {
		got = append(got, item.MessageID)
	}
	if err != nil || !slices.Equal(got, []string{other.ID, late.ID, second.ID}) || !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatalf("read-only sweep after ack: messages=%v err=%v", got, err)
	}
}

func TestTaskInboxDiagnosticsAndResultEvidence(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	for _, status := range []string{"done", "partial", "blocked"} {
		m := inboxMessage(status, "result", 1)
		m.Report = &providers.TaskReport{Status: status, Summary: "worker " + status}
		task := inboxRecord(status, "run", m)
		task.Report = m.Report
		task.Coordination.NativeComplete = true
		if status == "done" {
			task.Report = nil
			task.Coordination.Error = "important message limit reached (128); messages retained"
		}
		writeTeamTask(t, task)
	}
	missing := inboxRecord("missing", "run")
	missing.Coordination = nil
	legacy := inboxRecord("legacy", "run")
	legacy.ProtocolVersion = 0
	invalid := inboxMessage("bad-message", "blocked", 1)
	invalid.ID = ""
	for _, task := range []providers.TaskMeta{missing, legacy, inboxRecord("bad-message", "run", invalid), inboxRecord("foreign-private-id", "foreign-private-run")} {
		writeTeamTask(t, task)
	}
	path, _ := providers.TaskFile("secret-damaged-record", "meta.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"run":"foreign-private-run", broken`), 0600); err != nil {
		t.Fatal(err)
	}
	view, out, err := readInboxCLI(t, "--run", "run")
	var failure *control.Error
	if !errors.As(err, &failure) || failure.Code != control.CodeFailed || !view.Incomplete || len(view.Items) != 3 || len(view.Diagnostics) != 5 {
		t.Fatalf("incomplete protocol: %+v %v", view, err)
	}
	for _, secret := range []string{"secret-damaged-record", "foreign-private", filepath.Dir(path)} {
		if strings.Contains(out, secret) || strings.Contains(err.Error(), secret) {
			t.Fatalf("unknown/foreign ownership leaked %q", secret)
		}
	}
	for _, item := range view.Items {
		if item.Summary != "worker "+item.ResultStatus {
			t.Fatalf("lost report summary: %+v", item)
		}
		if item.ResultStatus == "done" && (item.ProtocolError == "" || item.Outcome != providers.OutcomeProtocolError) {
			t.Fatalf("receipt evidence became acceptance: %+v", item)
		}
		if item.ResultStatus == "partial" && item.Outcome != providers.OutcomePartial || item.ResultStatus == "blocked" && item.Outcome != providers.OutcomeBlocked {
			t.Fatalf("result outcome changed: %+v", item)
		}
	}
	text, err := capture(t, func() error { return taskInbox([]string{"--run", "run"}) })
	if err == nil || !strings.Contains(text, "receipt evidence") || !strings.Contains(text, "incomplete:") {
		t.Fatalf("text lost diagnostics: %s %v", text, err)
	}
}

func TestTaskInboxCallerIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	caller := inboxRecord("caller", "own", inboxMessage("caller", "blocked", 1))
	caller.Status, caller.PID, caller.ProcessStart = providers.TaskRunning, os.Getpid(), providers.ProcessStart(os.Getpid())
	writeTeamTask(t, caller)
	writeTeamTask(t, inboxRecord("outside", "other", inboxMessage("outside", "blocked", 1)))
	view, _, err := readInboxCLI(t)
	if err != nil || view.Run != "own" || len(view.Items) != 1 || view.Items[0].ExecutionID != caller.ID {
		t.Fatalf("verified caller: %+v %v", view, err)
	}
	for _, claimed := range []string{"", "other"} {
		t.Setenv("LOOM_RUN_ID", claimed)
		t.Setenv("LOOM_TASK_ID", "outside")
		_, out, err := readInboxCLI(t, "--run", "other")
		if err == nil || out != "" {
			t.Fatalf("explicit run bypassed caller: %s %v", out, err)
		}
	}
	if _, out, err := readInboxCLI(t); err == nil || out != "" {
		t.Fatalf("forged environment admitted: %s %v", out, err)
	}
	caller.Status, caller.PID, caller.ProcessStart = providers.TaskDone, 0, ""
	writeTeamTask(t, caller)
	if _, out, err := readInboxCLI(t); err == nil || out != "" {
		t.Fatalf("unaffiliated environment claim admitted: %s %v", out, err)
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	if _, out, err := readInboxCLI(t); err == nil || out != "" {
		t.Fatalf("missing identity became global list: %s %v", out, err)
	}
	view, _, err = readInboxCLI(t, "--run", "other")
	if err != nil || len(view.Items) != 1 || view.Items[0].ExecutionID != "outside" {
		t.Fatalf("explicit unaffiliated user: %+v %v", view, err)
	}
}

func TestTaskInboxLimitsCursorsAndEmpty(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	view, out, err := readInboxCLI(t, "--run", "empty")
	if err != nil || view.Items == nil || len(view.Items) != 0 || view.HasMore || view.Incomplete || !strings.Contains(out, `"items":[]`) {
		t.Fatalf("empty inbox: %s %v", out, err)
	}
	text, err := capture(t, func() error { return taskInbox([]string{"--run", "empty"}) })
	if err != nil || !strings.Contains(text, "No unacknowledged messages") {
		t.Fatalf("empty text: %s %v", text, err)
	}
	for _, args := range [][]string{
		{"--limit", "0"}, {"--limit", "201"}, {"--limit", "-1"}, {"--limit", "1.5"},
		{"--after", "not-base64!"}, {"--after", base64.RawURLEncoding.EncodeToString([]byte(`{}`))}, {"unexpected"}, {"--unknown"},
	} {
		_, out, err := readInboxCLI(t, append([]string{"--run", "empty"}, args...)...)
		var usage *control.Error
		if !errors.As(err, &usage) || usage.Code != control.CodeUsage || out != "" {
			t.Fatalf("bad args %v: %q %v", args, out, err)
		}
	}
	var messages []providers.TaskMessage
	for seq := uint64(1); seq <= 128; seq++ {
		messages = append(messages, inboxMessage("many", "blocked", seq))
	}
	task := inboxRecord("many", "run", messages...)
	task.Coordination.Sequence = 128
	writeTeamTask(t, task)
	page, _, err := readInboxCLI(t, "--run", "run")
	if err != nil || len(page.Items) != 50 || !page.HasMore || page.NextCursor == "" {
		t.Fatalf("default bound: %+v %v", page, err)
	}
	// Acknowledging the cursor message between reads does not invalidate the key.
	task.Coordination.AckedThrough = 50
	writeTeamTask(t, task)
	next, _, err := readInboxCLI(t, "--run", "run", "--limit", "200", "--after", page.NextCursor)
	if err != nil || len(next.Items) != 78 || next.Items[0].Seq != 51 || next.HasMore || next.NextCursor != "" {
		t.Fatalf("cursor after collection: %+v %v", next, err)
	}
	if _, out, err := readInboxCLI(t, "--run", "empty", "--after", page.NextCursor); err == nil || out != "" {
		t.Fatalf("foreign cursor accepted: %s %v", out, err)
	}
}

func TestTaskInboxDiscovery(t *testing.T) {
	if argocli.NativeCapabilities["task"]["inbox"] != argocli.Read || !slices.Contains(argocli.NativeSubcommands["task"], "inbox") || !strings.Contains(taskHelp, "argo task inbox") {
		t.Fatal("inbox missing from read capability/help registry")
	}
	found := false
	for _, spec := range argoCustomSchema {
		if spec.command == "task inbox" {
			found = spec.flags == "run limit:n after children:b json:b"
		}
	}
	if !found {
		t.Fatal("inbox schema missing")
	}
}

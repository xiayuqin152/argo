package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func ledgerCLIFixture(t *testing.T, run, session string) model.Manifest {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lead.jsonl")
	m := model.Manifest{ID: run, RootSessionID: session, Transcript: path, WorkspaceID: "workspace-" + session,
		Profile: model.Profile{Engine: "claude"}, Leader: true}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	ledgerCLIAppend(t, m, "u1", "first requirement", 1)
	ledgerCLIAppend(t, m, "u2", "second requirement", 2)
	return m
}

func ledgerCLIAppend(t *testing.T, m model.Manifest, id, text string, second int) {
	t.Helper()
	f, err := os.OpenFile(m.Transcript, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = json.NewEncoder(f).Encode(map[string]any{"type": "user", "uuid": id, "sessionId": m.RootSessionID,
		"timestamp": time.Date(2026, 1, 1, 0, 0, second, 0, time.UTC).Format(time.RFC3339),
		"message":   map[string]any{"role": "user", "content": text}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLedgerCLIStatusSplitAndReplay(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "own-run")
	m := ledgerCLIFixture(t, "own-run", "root")
	command := func(args ...string) string {
		t.Helper()
		out, err := capture(t, func() error { return ledgerCommand(args) })
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	command("list", "--json")
	for _, args := range [][]string{
		{"set", "1", "--status", "done"},
		{"set", "1", "--status", "declined"},
		{"set", "1", "--status", "superseded", "--reason", "replacement", "--by", "99"},
	} {
		if _, err := capture(t, func() error { return ledgerCommand(args) }); err == nil {
			t.Fatalf("accepted missing evidence/replacement: %v", args)
		}
	}
	command("set", "1", "--status", "done", "--evidence", "isolated verification")
	command("split", "2", "-t", "part one", "-t", "part two")
	command("set", "2.1", "--status", "doing")
	command("set", "2.2", "--status", "dismissed", "--reason", "not a requirement")
	before, err := ledger.Load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Items) != 4 || before.Open() != 1 || before.Items[0].Evidence != "isolated verification" ||
		before.Items[1].SupersededBy != "2.1" || before.Items[2].Parent != "2" || before.Items[3].Reason != "not a requirement" {
		t.Fatalf("status/split evidence: %+v", before)
	}
	out := command("list", "--open", "--json")
	var listed struct{ Items []ledger.Item }
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed.Items) != 1 || listed.Items[0].ID != "2.1" {
		t.Fatalf("open list: %s %v", out, err)
	}
	after, err := ledger.Load(m.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("resync changed stored evidence: %+v %v", after, err)
	}
	// A newly appended prompt gets the next original-message ID, leaving
	// split children and existing status/evidence in their original positions.
	ledgerCLIAppend(t, m, "u3", "new requirement", 3)
	command("list", "--json")
	after, err = ledger.Load(m.ID)
	if err != nil || len(after.Items) != 5 || after.Items[4].ID != "3" || after.Items[4].NativeID != "u3" || !reflect.DeepEqual(before.Items, after.Items[:4]) {
		t.Fatalf("append: %+v %v", after, err)
	}
}

func TestLedgerCLIRejectsIgnoredFields(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "own-run")
	m := ledgerCLIFixture(t, "own-run", "root")
	if _, err := capture(t, func() error {
		return ledgerSet([]string{"1", "--status", "done", "--evidence", "retained proof"})
	}); err != nil {
		t.Fatal(err)
	}
	before := ledgerCLIListItems(t)
	for _, status := range []string{"open", "doing"} {
		for _, flag := range []string{"--evidence", "--task", "--reason", "--by"} {
			t.Run(status+"/"+flag, func(t *testing.T) {
				out, err := capture(t, func() error { return ledgerSet([]string{"1", "--status", status, flag, "2"}) })
				if !errors.Is(err, ledger.ErrInvalid) || !strings.Contains(err.Error(), flag) || strings.Contains(out, "已更新") {
					t.Errorf("must reject unsupported field without reporting success: out=%q err=%v", out, err)
				}
				if after := ledgerCLIListItems(t); !reflect.DeepEqual(before, after) {
					t.Errorf("rejected change altered CLI readback for %s: %+v", m.ID, after)
				}
			})
		}
	}
}

func TestLedgerCLIAutoRecordFailureAndWrongRunLeaveLedgerAlone(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "own-run")
	m := ledgerCLIFixture(t, "own-run", "root")
	if err := syncLedgerFromNative(m.ID); err != nil {
		t.Fatal(err)
	}
	path, _ := ledger.Path(m.ID)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ledgerCLIAppend(t, m, "auto", "继续", 11)
	ledgerCLIAppend(t, m, "user", "继续", 40)
	dir, _ := store.Dir(m.ID)
	auto := filepath.Join(dir, store.AutoInputsFile)
	if err := os.WriteFile(auto, []byte("{\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := capture(t, func() error { return ledgerSet([]string{"1", "--status", "done", "--evidence", "must not apply"}) }); err == nil || !strings.Contains(err.Error(), "暂停同步") {
		t.Fatalf("unreadable auto record: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatalf("auto failure changed ledger: %v", err)
	}
	if _, err := capture(t, func() error {
		return ledgerSet([]string{"1", "--run", "foreign", "--status", "done", "--evidence", "wrong owner"})
	}); err == nil || !strings.Contains(err.Error(), "cannot override") {
		t.Fatalf("wrong run accepted: %v", err)
	}
	if err := os.Remove(auto); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAutoInput(m.ID, model.AutoInput{At: time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC), Text: "继续", Reason: model.AutoErrorResume}); err != nil {
		t.Fatal(err)
	}
	if err := syncLedgerFromNative(m.ID); err != nil {
		t.Fatal(err)
	}
	l, err := ledger.Load(m.ID)
	if err != nil || len(l.Items) != 3 || l.Items[2].NativeID != "user" {
		t.Fatalf("auto/user separation: %+v %v", l, err)
	}
	// A transcript in another workspace/session must not update this run.
	m.RootSessionID = "foreign-session"
	ledgerCLIAppend(t, m, "foreign", "foreign requirement", 41)
	before, _ = os.ReadFile(path)
	if _, err := capture(t, func() error { return ledgerSet([]string{"1", "--status", "done", "--evidence", "wrong workspace"}) }); err == nil {
		t.Fatal("foreign transcript accepted")
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("scope failure changed ledger")
	}
}

func TestLedgerCLIHostStateIsolation(t *testing.T) {
	t.Setenv("LOOM_RUN_ID", "same-run")
	firstState := t.TempDir()
	t.Setenv("XDG_STATE_HOME", firstState)
	first := ledgerCLIFixture(t, "same-run", "first-workspace")
	if err := syncLedgerFromNative(first.ID); err != nil {
		t.Fatal(err)
	}
	firstPath, _ := ledger.Path(first.ID)
	before, _ := os.ReadFile(firstPath)
	// Local CLI resolution stays in this host's state root, even if a
	// different host has the same run and native message IDs.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	second := ledgerCLIFixture(t, "same-run", "second-workspace")
	if _, err := capture(t, func() error { return ledgerSet([]string{"1", "--status", "done", "--evidence", "second host"}) }); err != nil {
		t.Fatal(err)
	}
	l, err := ledger.Load(second.ID)
	if err != nil || l.Items[0].Evidence != "second host" {
		t.Fatalf("second state: %+v %v", l, err)
	}
	if after, _ := os.ReadFile(firstPath); string(after) != string(before) {
		t.Fatal("other host state changed")
	}
}

func ledgerCLIListItems(t *testing.T) []ledger.Item {
	t.Helper()
	out, err := capture(t, func() error { return ledgerList([]string{"--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Items []ledger.Item }
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	return got.Items
}

func TestLedgerCLIClaudePendingTranscriptTransitions(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)
	t.Setenv("LOOM_RUN_ID", "waiting-run")
	m := model.Manifest{ID: "waiting-run", RootSessionID: "before-first", CWD: base, NativeHome: filepath.Join(base, "native"),
		Profile: model.Profile{Engine: "claude"}, Leader: true}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if items := ledgerCLIListItems(t); len(items) != 0 {
		t.Fatalf("before first message: %+v", items)
	}
	ledgerPath, _ := ledger.Path(m.ID)
	if _, err := os.Stat(ledgerPath); !os.IsNotExist(err) {
		t.Fatalf("empty wait created a ledger: %v", err)
	}

	writer := m
	writer.Transcript = providers.ClaudeRunTranscript(m)
	if err := os.MkdirAll(filepath.Dir(writer.Transcript), 0700); err != nil {
		t.Fatal(err)
	}
	ledgerCLIAppend(t, writer, "first-user", "first original requirement", 1)
	items := ledgerCLIListItems(t)
	if len(items) != 1 || items[0].NativeID != "first-user" || items[0].Text != "first original requirement" {
		t.Fatalf("first native message: %+v", items)
	}
	if _, err := capture(t, func() error { return ledgerSet([]string{"1", "--status", "done", "--evidence", "retained proof"}) }); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	ledgerCLIAppend(t, writer, "stale-user", "must stay in the prior session", 2)
	currentPath := filepath.Join(base, "after-clear.jsonl")
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "after-clear", Transcript: currentPath}); err != nil {
		t.Fatal(err)
	}
	items = ledgerCLIListItems(t)
	if len(items) != 1 || items[0].Status != ledger.StatusDone || items[0].Evidence != "retained proof" {
		t.Fatalf("pending binding changed prior content: %+v", items)
	}
	if after, err := os.ReadFile(ledgerPath); err != nil || string(after) != string(before) {
		t.Fatalf("pending binding rewrote ledger: %v", err)
	}

	writer.RootSessionID, writer.Transcript = "after-clear", currentPath
	ledgerCLIAppend(t, writer, "current-user", "new bound requirement", 3)
	items = ledgerCLIListItems(t)
	if len(items) != 2 || items[1].ID != "2" || items[1].NativeID != "current-user" || items[1].Text != "new bound requirement" || items[0].Evidence != "retained proof" {
		t.Fatalf("new binding first message: %+v", items)
	}
	before, _ = os.ReadFile(ledgerPath)
	ledgerCLIListItems(t)
	if after, _ := os.ReadFile(ledgerPath); string(after) != string(before) {
		t.Fatal("repeated read rewrote ledger")
	}
}

func TestLedgerCLIClaudePendingTranscriptSetAndSplit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "pending-mutations")
	m := ledgerCLIFixture(t, "pending-mutations", "old-session")
	if err := syncLedgerFromNative(m.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "new-session", Transcript: filepath.Join(t.TempDir(), "not-yet.jsonl")}); err != nil {
		t.Fatal(err)
	}
	if _, err := capture(t, func() error { return ledgerSet([]string{"1", "--status", "done", "--evidence", "pending proof"}) }); err != nil {
		t.Fatal(err)
	}
	if _, err := capture(t, func() error { return ledgerSplit([]string{"2", "-t", "part one", "-t", "part two"}) }); err != nil {
		t.Fatal(err)
	}
	items := ledgerCLIListItems(t)
	if len(items) != 4 || items[0].NativeID != "u1" || items[0].Status != ledger.StatusDone || items[0].Evidence != "pending proof" ||
		items[1].SupersededBy != "2.1" || items[2].Parent != "2" || items[3].Parent != "2" {
		t.Fatalf("pending set/split: %+v", items)
	}
}

func TestLedgerCLIClaudePendingDoesNotHideReadErrors(t *testing.T) {
	for _, fault := range []string{"directory", "corrupt", "foreign", "auto-input"} {
		t.Run(fault, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("LOOM_RUN_ID", "read-error")
			m := ledgerCLIFixture(t, "read-error", "root")
			if err := syncLedgerFromNative(m.ID); err != nil {
				t.Fatal(err)
			}
			ledgerPath, _ := ledger.Path(m.ID)
			before, _ := os.ReadFile(ledgerPath)
			path := filepath.Join(t.TempDir(), "current.jsonl")
			switch fault {
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err := os.WriteFile(path, []byte("{\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "foreign":
				writer := m
				writer.RootSessionID, writer.Transcript = "foreign", path
				ledgerCLIAppend(t, writer, "foreign-user", "foreign requirement", 3)
			case "auto-input":
				dir, _ := store.Dir(m.ID)
				if err := os.WriteFile(filepath.Join(dir, store.AutoInputsFile), []byte("{\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "root", Transcript: path}); err != nil {
				t.Fatal(err)
			}
			if _, err := capture(t, func() error { return ledgerList([]string{"--json"}) }); err == nil {
				t.Fatal("read/scope failure was swallowed")
			}
			if after, err := os.ReadFile(ledgerPath); err != nil || string(after) != string(before) {
				t.Fatalf("failed read changed ledger: %v", err)
			}
		})
	}
}

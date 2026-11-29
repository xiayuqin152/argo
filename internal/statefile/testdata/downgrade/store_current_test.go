package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestCurrentReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	release := os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE")
	// A release whose manifest struct carries Budget writes it back; an older
	// one drops the unknown field on save.
	budgetKept := os.Getenv("ARGO_DOWNGRADE_PREV_MANIFEST_BUDGET") == "1"
	if root == "" || release == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "manifest-state"))
	want := model.Manifest{Version: 1, ID: "budget-downgrade", Title: "预算护栏", LaunchID: "launch-1",
		Created: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC), CWD: "/work/repo", WorkspaceID: "ws-1",
		Profile:       model.Profile{Name: "Codex", Engine: "codex", Command: "codex", Args: []string{"--model", "test"}},
		RootSessionID: "session-1", NativeHome: "/private/codex", Notify: "needs", Leader: true,
		Budget: &model.Budget{Minutes: 25, Tokens: 20000, Cost: 8, Since: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC),
			Notified: map[string]float64{"tokens": 20000}, Notice: &model.BudgetNotice{Kind: "tokens", Value: 20001, Limit: 20000}}}
	dir, err := Dir(want.ID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.json")
	protected := want
	protected.ID = "prompt-downgrade"
	protected.LeadPrompt = &model.LeadPromptSnapshot{Text: "saved LD instructions", Source: "custom"}
	protectedDir, _ := Dir(protected.ID)
	protectedPath := filepath.Join(protectedDir, "manifest.json")
	if os.Getenv("ARGO_DOWNGRADE_PHASE") == "write" {
		// Install an already existing v1 record: simply reading it must not
		// make it unwritable by an older release. New writes use protected v2.
		if err := CreatePending(want.ID); err != nil {
			t.Fatal(err)
		}
		legacy, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, legacy, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Manifest(want.ID); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".before", b, 0600); err != nil {
			t.Fatal(err)
		}
		if err := Create(protected); err != nil {
			t.Fatal(err)
		}
		b, err = os.ReadFile(protectedPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(protectedPath+".before", b, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	before, err := os.ReadFile(path + ".before")
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || bytes.Equal(before, after) {
		t.Fatalf("previous release did not save its edits: %v", err)
	}
	var original model.Manifest
	if err := json.Unmarshal(before, &original); err != nil || original.Version != 1 || original.Budget == nil {
		t.Fatalf("expected writable v1 with a budget before downgrade: %+v, %v", original, err)
	}
	expected := original
	expected.Version = manifestKind.Current // lazy upgrade in memory only
	expected.Title, expected.Notify = "旧版改名", "all"
	if !budgetKept {
		expected.Budget = nil
	}
	got, err := Manifest(want.ID)
	if err != nil || !reflect.DeepEqual(got, expected) {
		t.Fatalf("run after successful old write: %+v, %v; want %+v", got, err, expected)
	}
	var rt model.Runtime
	if err := Read(got.ID, "runtime.json", &rt); err != nil || rt.LaunchID != got.LaunchID || rt.EndReason != model.EndExit || rt.Exited == nil || !rt.Exited.Equal(got.Created.Add(time.Minute)) || rt.ExitCode == nil || *rt.ExitCode != 0 {
		t.Fatalf("old writer could not save run exit state: %+v, %v", rt, err)
	}
	var note model.EndNote
	if err := Read(got.ID, "end_note.json", &note); err != nil || note.LaunchID != got.LaunchID || !note.Dismissed {
		t.Fatalf("old writer could not save end note: %+v, %v", note, err)
	}
	got.Title = "新版改名"
	if err := Write(got.ID, "manifest.json", got); err != nil {
		t.Fatal("current writer cannot write again:", err)
	}
	if budgetKept {
		t.Logf("%s edited the v1 run, runtime and end note and kept the budget", release)
	} else {
		t.Logf("%s edited the v1 run, runtime and end note; only auxiliary budget data was dropped", release)
	}
	before, err = os.ReadFile(protectedPath + ".before")
	if err != nil {
		t.Fatal(err)
	}
	after, err = os.ReadFile(protectedPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("previous release changed the protected prompt: %v", err)
	}
	saved, err := Manifest(protected.ID)
	if err != nil || saved.Version != 2 || !reflect.DeepEqual(saved.LeadPrompt, protected.LeadPrompt) {
		t.Fatalf("protected snapshot was not preserved: %v", err)
	}
	saved.Title = "新版可改名"
	if err := Write(saved.ID, "manifest.json", saved); err != nil {
		t.Fatal(err)
	}
}

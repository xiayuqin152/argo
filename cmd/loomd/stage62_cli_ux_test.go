package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

func TestStage62TaskReadTailAlias(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	meta := providers.TaskMeta{ID: "tail-alias", TaskID: "tail-alias", Engine: "claude", CLI: "claude", Status: providers.TaskDone, Created: time.Now()}
	writeTeamTask(t, meta)
	path, err := providers.TaskFile(meta.ID, "events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	var events strings.Builder
	enc := json.NewEncoder(&events)
	for _, record := range []map[string]any{
		{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "第一行\n第二行"}}}},
		{"type": "result", "is_error": false},
	} {
		if err := enc.Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte(events.String()), 0600); err != nil {
		t.Fatal(err)
	}
	nOut, err := capture(t, func() error { return taskRead([]string{meta.ID, "-n", "2"}) })
	if err != nil {
		t.Fatal(err)
	}
	tailOut, err := capture(t, func() error { return taskRead([]string{meta.ID, "--tail", "2"}) })
	if err != nil || tailOut != nOut || !strings.Contains(tailOut, "第二行") {
		t.Fatalf("--tail mismatch: -n=%q --tail=%q err=%v", nOut, tailOut, err)
	}
	if out, err := capture(t, func() error { return taskRead([]string{meta.ID, "--report", "--tail", "1"}) }); err == nil || out != "" || !strings.Contains(err.Error(), "--report cannot be combined") {
		t.Fatalf("--report --tail: out=%q err=%v", out, err)
	}
}

func TestStage62TaskStatusMultipleIDs(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	makeTask := func(id, summary string) providers.TaskMeta {
		m := providers.TaskMeta{
			ID: id, TaskID: id, Name: summary, Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
			ProtocolVersion: 1, Created: time.Now(),
			Report: &providers.TaskReport{Status: "done", Summary: summary, Changed: []string{}, Commits: []string{}, Verified: []providers.VerifiedStep{{Cmd: "fixture", OK: true}}, Assumptions: []string{}, Blockers: []string{}},
		}
		writeTeamTask(t, m)
		return m
	}
	a := makeTask("multi-a", "first summary")
	b := makeTask("multi-b", "second summary")

	// Single-ID output stays an object.
	singleOut, err := capture(t, func() error { return taskStatus([]string{a.ID, "--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var single providers.TaskMeta
	if err := json.Unmarshal([]byte(singleOut), &single); err != nil || single.ID != a.ID {
		t.Fatalf("single status json: %s %v", singleOut, err)
	}
	singleSummaryOut, err := capture(t, func() error { return taskStatus([]string{a.ID, "--summary"}) })
	if err != nil {
		t.Fatal(err)
	}
	var singleSummary taskSummary
	if err := json.Unmarshal([]byte(singleSummaryOut), &singleSummary); err != nil || singleSummary.ID != a.ID {
		t.Fatalf("single status summary: %s %v", singleSummaryOut, err)
	}

	jsonOut, err := capture(t, func() error { return taskStatus([]string{a.ID, b.ID, "--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var multi []providers.TaskMeta
	if err := json.Unmarshal([]byte(jsonOut), &multi); err != nil || len(multi) != 2 || multi[0].ID != a.ID || multi[1].ID != b.ID {
		t.Fatalf("multi status json: %s %v", jsonOut, err)
	}
	summaryOut, err := capture(t, func() error { return taskStatus([]string{a.ID, b.ID, "--summary"}) })
	if err != nil {
		t.Fatal(err)
	}
	var summaries []taskSummary
	if err := json.Unmarshal([]byte(summaryOut), &summaries); err != nil || len(summaries) != 2 || summaries[0].ID != a.ID || summaries[1].ID != b.ID {
		t.Fatalf("multi status summary: %s %v", summaryOut, err)
	}
	textOut, err := capture(t, func() error { return taskStatus([]string{a.ID, b.ID}) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(textOut, "=== ") || strings.Count(textOut, "\n---\n") != 1 ||
		strings.Count(textOut, a.ID) != 1 || strings.Count(textOut, b.ID) != 1 ||
		!strings.Contains(textOut, "first summary") || !strings.Contains(textOut, "second summary") {
		t.Fatalf("multi status text should print each taskLine once with --- separator:\n%s", textOut)
	}
	// Multi-ID missing precheck fails with usage exit 2 naming the missing ID
	// before any RefreshTask side effect.
	out, err := capture(t, func() error { return taskStatus([]string{a.ID, "multi-missing"}) })
	if out != "" || err == nil {
		t.Fatalf("missing multi status: out=%q err=%v", out, err)
	}
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Code != control.CodeUsage || !strings.Contains(err.Error(), "任务不存在：multi-missing") {
		t.Fatalf("missing multi status error: code=%d err=%v", control.ExitCode(err), err)
	}
}

func TestStage62TaskAckGuidance(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	const id = "ack-guide"
	msgID := id + ":r0:1"
	msg := providers.TaskMessage{
		ID: msgID, Seq: 1, At: time.Now().UTC(),
		TaskFrame: providers.TaskFrame{Version: 1, Kind: "question", Summary: "need input", Question: &providers.TaskQuestion{Text: "input?", Blocking: true}},
	}
	meta := providers.TaskMeta{ID: id, Status: providers.TaskDone, ProtocolVersion: 1, Autonomy: providers.AutonomyFull, Created: time.Now(),
		Coordination: &providers.TaskCoordination{Sequence: 1, Messages: []providers.TaskMessage{msg}}}
	writeTeamTask(t, meta)
	wantCmd := "argo-cli task ack " + id + " --through " + msgID
	for _, args := range [][]string{
		{id},
		{id, "1"},
		{id, "--through", "1"},
	} {
		out, err := capture(t, func() error { return taskAck(args) })
		if out != "" || err == nil {
			t.Fatalf("taskAck(%v) out=%q err=%v", args, out, err)
		}
		var ce *control.Error
		if !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("taskAck(%v) code=%d err=%v", args, control.ExitCode(err), err)
		}
		for _, want := range []string{"--through", msgID, wantCmd, "当前未确认消息"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("taskAck(%v) missing %q in %q", args, want, err.Error())
			}
		}
		after, rerr := providers.ReadTaskReadOnly(id)
		if rerr != nil || after.Coordination == nil || after.Coordination.AckedThrough != 0 {
			t.Fatalf("guidance changed task state: %+v %v", after.Coordination, rerr)
		}
	}
	// The explicit message id still acknowledges normally.
	if _, err := capture(t, func() error { return taskAck([]string{id, "--through", msgID}) }); err != nil {
		t.Fatalf("explicit ack failed: %v", err)
	}
	after, err := providers.ReadTaskReadOnly(id)
	if err != nil || after.Coordination == nil || after.Coordination.AckedThrough != 1 {
		t.Fatalf("ack not recorded: %+v %v", after.Coordination, err)
	}
}

func TestStage62TaskAckGuidanceTeamRun(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	const id = "ack-team"
	msgID := id + ":r0:1"
	msg := providers.TaskMessage{
		ID: msgID, Seq: 1, At: time.Now().UTC(),
		TaskFrame: providers.TaskFrame{Version: 1, Kind: "question", Summary: "need input", Question: &providers.TaskQuestion{Text: "input?", Blocking: true}},
	}
	meta := providers.TaskMeta{ID: id, Run: "team-alpha", Status: providers.TaskDone, ProtocolVersion: 1, Autonomy: providers.AutonomyFull, Created: time.Now(),
		Coordination: &providers.TaskCoordination{Sequence: 1, Messages: []providers.TaskMessage{msg}}}
	writeTeamTask(t, meta)

	// An unaffiliated human terminal gets --run <task run> added so the shown
	// command is directly copyable and succeeds in one paste.
	out, err := capture(t, func() error { return taskAck([]string{id}) })
	if out != "" || err == nil {
		t.Fatalf("human ack hint: out=%q err=%v", out, err)
	}
	wantCmd := "argo-cli task ack " + id + " --through " + msgID + " --run team-alpha"
	if !strings.Contains(err.Error(), wantCmd) {
		t.Fatalf("human ack hint missing %q in %q", wantCmd, err.Error())
	}

	// A caller with a different run must not see the other team's message IDs.
	for _, args := range [][]string{
		{id, "--run", "team-other"},
		{id, "--run", "team-other", "--through", "1"},
	} {
		out, err := capture(t, func() error { return taskAck(args) })
		if out != "" || err == nil {
			t.Fatalf("cross-team ack hint %v: out=%q err=%v", args, out, err)
		}
		var ce *control.Error
		if !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("cross-team ack hint %v code=%d err=%v", args, control.ExitCode(err), err)
		}
		if strings.Contains(err.Error(), msgID) || strings.Contains(err.Error(), "当前未确认消息") {
			t.Fatalf("cross-team hint leaked message ids: %q", err.Error())
		}
		if !strings.Contains(err.Error(), "归属不匹配") {
			t.Fatalf("cross-team hint missing ownership mismatch: %q", err.Error())
		}
		after, rerr := providers.ReadTaskReadOnly(id)
		if rerr != nil || after.Coordination == nil || after.Coordination.AckedThrough != 0 {
			t.Fatalf("cross-team guidance changed state: %+v %v", after.Coordination, rerr)
		}
	}
	// Matching --run still acknowledges normally.
	if _, err := capture(t, func() error { return taskAck([]string{id, "--run", "team-alpha", "--through", msgID}) }); err != nil {
		t.Fatalf("matching team ack failed: %v", err)
	}
}

func TestStage62CLISuggestionEnhancements(t *testing.T) {
	usageErr := func(name string, err error) *control.Error {
		t.Helper()
		var ce *control.Error
		if !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("%s: %v", name, err)
		}
		return ce
	}
	if ce := usageErr("task cancel", taskCommand([]string{"cancel", "t1"})); !strings.Contains(ce.Msg, "task stop") {
		t.Fatalf("task cancel hint: %s", ce.Msg)
	}
	if ce := usageErr("task continue", taskCommand([]string{"continue", "t1"})); !strings.Contains(ce.Msg, "task send") {
		t.Fatalf("task continue hint: %s", ce.Msg)
	}
	for _, tc := range []struct {
		args     []string
		wantSubs []string
	}{
		{[]string{"terminals", "list"}, []string{`你是不是想用 "terminal"`, "argo-cli terminal list"}},
		{[]string{"terminals"}, []string{`你是不是想用 "terminal"`, "argo-cli terminal list"}},
		{[]string{"terminals", "--json"}, []string{`你是不是想用 "terminal"`, "argo-cli terminal list --json"}},
		{[]string{"hosts", "list"}, []string{`你是不是想用 "host"`, "argo-cli host list"}},
		{[]string{"hosts"}, []string{`你是不是想用 "host"`, "argo-cli host list"}},
		{[]string{"hosts", "--json"}, []string{`你是不是想用 "host"`, "argo-cli host list --json"}},
	} {
		err := argoCLI(tc.args, nil, io.Discard, io.Discard)
		ce := usageErr("argo-cli "+strings.Join(tc.args, " "), err)
		for _, want := range tc.wantSubs {
			if !strings.Contains(ce.Msg, want) {
				t.Fatalf("argo-cli %v missing %q in %q", tc.args, want, ce.Msg)
			}
		}
	}
	for _, args := range [][]string{{"cli", "task", "list"}, {"cli", "host", "list"}, {"cli"}} {
		ce := usageErr("argo-cli "+strings.Join(args, " "), argoCLI(args, nil, io.Discard, io.Discard))
		if strings.Contains(ce.Msg, `"api"`) {
			t.Fatalf("argo-cli %v still suggests api: %s", args, ce.Msg)
		}
		if !strings.Contains(ce.Msg, "cli") || !strings.Contains(ce.Msg, "argo-cli") {
			t.Fatalf("argo-cli %v hint: %s", args, ce.Msg)
		}
		if len(args) > 1 && !strings.Contains(ce.Msg, "argo-cli "+strings.Join(args[1:], " ")) {
			t.Fatalf("argo-cli %v missing direct command: %s", args, ce.Msg)
		}
	}
	// Flag-first input must not produce an unparseable top-level command.
	ce := usageErr("argo-cli cli --json task list", argoCLI([]string{"cli", "--json", "task", "list"}, nil, io.Discard, io.Discard))
	if strings.Contains(ce.Msg, "argo-cli --json") {
		t.Fatalf("flag-first cli hint joined invalid top-level flags: %s", ce.Msg)
	}
	if strings.Contains(ce.Msg, `"api"`) || !strings.Contains(ce.Msg, "argo-cli <命令>") || !strings.Contains(ce.Msg, "选项写在子命令之后") {
		t.Fatalf("flag-first cli hint: %s", ce.Msg)
	}
}

package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/agent/usage"
	"loom/internal/logrotate"
)

func TestTaskStreamWriterAvoidsFsyncStorm(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now().UTC()
	meta := TaskMeta{
		ID:        "storm-claude",
		CLI:       "claude",
		Engine:    "claude",
		Workdir:   dir,
		Status:    TaskRunning,
		SessionID: "sess-1",
		Attempts:  1,
		Created:   now,
	}
	taskDir := writeTaskFixture(t, meta, "do work")
	eventsPath := filepath.Join(taskDir, "events.jsonl")
	metaPath := filepath.Join(taskDir, "meta.json")
	f, err := os.Create(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	w := &taskStreamWriter{file: f, task: meta}

	var writeCount int
	var lastStamp string
	statMeta := func() {
		info, err := os.Stat(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		stamp := taskFileStamp(info)
		if lastStamp != "" && stamp != lastStamp {
			writeCount++
		}
		lastStamp = stamp
	}
	statMeta()

	// Feed 500 streaming lines: thinking_tokens, tool_result, plain assistant text
	// (no argo-task frame), 1 argo-task progress frame, and 1 result line.
	bigTool := strings.Repeat("x", 16<<10)
	for i := 0; i < 498; i++ {
		var line string
		switch i % 3 {
		case 0:
			line = fmt.Sprintf(`{"type":"system","subtype":"thinking_tokens","estimated_tokens":%d,"session_id":"sess-1","uuid":"u-%d"}`+"\n", i, i)
		case 1:
			line = fmt.Sprintf(`{"type":"user","session_id":"sess-1","uuid":"tr-%d","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t%d","content":%q}]}}`+"\n", i, i, bigTool)
		case 2:
			line = fmt.Sprintf(`{"type":"assistant","session_id":"sess-1","uuid":"a-%d","message":{"role":"assistant","content":[{"type":"text","text":"working step %d"}]}}`+"\n", i, i)
		}
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
		statMeta()
	}
	frameText := "```argo-task\n{\"v\":1,\"kind\":\"progress\",\"summary\":\"halfway\"}\n```"
	frameLine, _ := json.Marshal(map[string]any{
		"type":       "assistant",
		"session_id": "sess-1",
		"uuid":       "a-frame",
		"message":    map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": frameText}}},
	})
	if _, err := w.Write(append(frameLine, '\n')); err != nil {
		t.Fatal(err)
	}
	statMeta()

	resLine := `{"type":"result","subtype":"success","session_id":"sess-1","is_error":false,"result":"done"}` + "\n"
	if _, err := w.Write([]byte(resLine)); err != nil {
		t.Fatal(err)
	}
	statMeta()

	if writeCount > 3 {
		t.Fatalf("meta.json rewritten %d times for 500 lines, want <= 3", writeCount)
	}
	got, err := ReadTask(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Coordination == nil || !got.Coordination.NativeComplete || got.Coordination.Progress == nil || got.Coordination.Progress.Summary != "halfway" {
		t.Fatalf("coordination = %+v", got.Coordination)
	}

	// Conflicting session_id must still be caught and persisted.
	conflictLine := `{"type":"assistant","session_id":"sess-hijacked","uuid":"a-bad","message":{"role":"assistant","content":[{"type":"text","text":"oops"}]}}` + "\n"
	if _, err := w.Write([]byte(conflictLine)); err != nil {
		t.Fatal(err)
	}
	got, err = ReadTask(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Coordination == nil || got.Coordination.Error != "native session identity changed during execution" {
		t.Fatalf("session conflict not recorded: %+v", got.Coordination)
	}

	// Codex thread.started must persist SessionID on initial empty SessionID, then skip subsequent no-op lines.
	cmeta := TaskMeta{ID: "storm-codex", CLI: "codex", Engine: "codex", Workdir: dir, Status: TaskRunning, Attempts: 1, Created: now}
	ctaskDir := writeTaskFixture(t, cmeta, "codex work")
	cf, err := os.Create(filepath.Join(ctaskDir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	cw := &taskStreamWriter{file: cf, task: cmeta}
	if _, err := cw.Write([]byte(`{"type":"thread.started","thread_id":"th-99"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	cgot, err := ReadTask(cmeta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cgot.SessionID != "th-99" {
		t.Fatalf("codex SessionID = %q, want th-99", cgot.SessionID)
	}
	if cw.sessionID != "th-99" {
		t.Fatalf("cached cw.sessionID = %q, want th-99", cw.sessionID)
	}
}

func BenchmarkTaskStreamWriter500Lines(b *testing.B) {
	dir := b.TempDir()
	b.Setenv("XDG_STATE_HOME", dir)
	b.Setenv("HOME", dir)
	var payload bytes.Buffer
	for i := 0; i < 500; i++ {
		switch i % 3 {
		case 0:
			fmt.Fprintf(&payload, `{"type":"system","subtype":"thinking_tokens","estimated_tokens":%d,"session_id":"sess-bench","uuid":"u-%d"}`+"\n", i, i)
		case 1:
			fmt.Fprintf(&payload, `{"type":"user","session_id":"sess-bench","uuid":"tr-%d","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t%d","content":"ok"}]}}`+"\n", i, i)
		case 2:
			fmt.Fprintf(&payload, `{"type":"assistant","session_id":"sess-bench","uuid":"a-%d","message":{"role":"assistant","content":[{"type":"text","text":"step %d"}]}}`+"\n", i, i)
		}
	}
	data := payload.Bytes()
	meta := TaskMeta{ID: "bench-stream", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskRunning, SessionID: "sess-bench", Attempts: 1, Created: time.Now().UTC()}
	metaPath, err := TaskFile(meta.ID, "meta.json")
	if err != nil {
		b.Fatal(err)
	}
	tdir := filepath.Dir(metaPath)
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		b.Fatal(err)
	}
	raw, _ := json.Marshal(meta)
	if err := os.WriteFile(metaPath, raw, 0o600); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		f, err := os.Create(filepath.Join(tdir, "events.jsonl"))
		if err != nil {
			b.Fatal(err)
		}
		w := &taskStreamWriter{file: f, task: meta}
		if _, err := w.Write(data); err != nil {
			f.Close()
			b.Fatal(err)
		}
		f.Close()
	}
}

func TestHookLogCompactionMatchesFullReplayAcross5000EventsAndRotation(t *testing.T) {
	if isolate(t) {
		return
	}
	oldLog := HookEventsLog
	HookEventsLog = logrotate.Options{MaxSize: 64 << 10, Files: 16}
	t.Cleanup(func() { HookEventsLog = oldLog })

	m := hookRun(t, "hook-compact-equiv")
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	eventsPath := filepath.Join(dir, "events.jsonl")
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

	var all []HookEvent
	tick := 0
	nextAt := func() time.Time {
		tick++
		return base.Add(time.Duration(tick) * 10 * time.Millisecond)
	}
	bg := []HookBackgroundTask{{ID: "bg1", Type: "local_bash", Status: "running", Description: "server"}}
	all = append(all, HookEvent{Received: nextAt(), Event: "SessionStart", SessionID: "root", Source: "clear"})
	all = append(all, HookEvent{Received: nextAt(), Event: "CwdChanged", SessionID: "root", NewCwd: "/repo/a"})
	// 140 turns * ~38 events (>5,300 events) covering PreToolUse/PostToolUse, Stop,
	// StopFailure, SubagentStart/Stop, PreCompact/PostCompact, TaskCreated, idle_prompt.
	for turn := 0; turn < 140; turn++ {
		all = append(all, HookEvent{Received: nextAt(), Event: "UserPromptSubmit", SessionID: "root"})
		for step := 0; step < 18; step++ {
			id := fmt.Sprintf("t%d_%d", turn, step)
			all = append(all,
				HookEvent{Received: nextAt(), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: id, Activity: "读 f.go"},
				HookEvent{Received: nextAt(), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: id},
			)
		}
		if turn%25 == 5 {
			subID := fmt.Sprintf("sub-%d", turn)
			all = append(all,
				HookEvent{Received: nextAt(), Event: "SubagentStart", SessionID: "root", AgentID: subID, AgentType: "explorer"},
				HookEvent{Received: nextAt(), Event: "PreToolUse", SessionID: "root", AgentID: subID, Tool: "Grep", ToolUseID: "sg-" + subID},
				HookEvent{Received: nextAt(), Event: "PostToolUse", SessionID: "root", AgentID: subID, Tool: "Grep", ToolUseID: "sg-" + subID},
				HookEvent{Received: nextAt(), Event: "SubagentStop", SessionID: "root", AgentID: subID},
			)
		}
		if turn%30 == 10 {
			all = append(all,
				HookEvent{Received: nextAt(), Event: "PreCompact", SessionID: "root"},
				HookEvent{Received: nextAt(), Event: "PostCompact", SessionID: "root"},
				HookEvent{Received: nextAt(), Event: "TaskCreated", SessionID: "root", TaskID: "tk1"},
			)
		}
		if turn%40 == 15 {
			all = append(all, HookEvent{Received: nextAt(), Event: "StopFailure", SessionID: "root", Error: "rate_limit", Message: "429 too many"})
		} else {
			all = append(all, HookEvent{Received: nextAt(), Event: "Stop", SessionID: "root", Background: &bg})
		}
	}
	// Active parallel turn at the tail with PermissionRequest + sibling PreToolUse.
	all = append(all,
		HookEvent{Received: nextAt(), Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: nextAt(), Event: "CwdChanged", SessionID: "root", NewCwd: "/repo/b"},
		HookEvent{Received: nextAt(), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "live-b1"},
		HookEvent{Received: nextAt(), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", Message: "要执行：git push"},
		HookEvent{Received: nextAt(), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "live-r1"},
		HookEvent{Received: nextAt(), Event: "Notification", SessionID: "root", NotificationType: "idle_prompt"},
	)

	// Append via logrotate so multiple rotated files are created.
	for _, ev := range all {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if err := logrotate.Append(eventsPath, append(raw, '\n'), HookEventsLog); err != nil {
			t.Fatal(err)
		}
	}

	var live hookLog
	openCalls := map[string]map[string]bool{"": {"live-b1": true}}
	makeSnap := func(status model.Status, statusAt time.Time) model.Snapshot {
		return model.Snapshot{Agents: []model.Agent{{
			ID:       "root",
			Kind:     "claude",
			Status:   status,
			StatusAt: statusAt,
			Seen:     base.Add(5 * time.Second),
			Open:     []model.ToolCall{{ID: "t119_17", Name: "Read", At: base}},
		}}}
	}

	sCompact := makeSnap(model.Active, base)
	readHooksWith(m, &sCompact, &live, openCalls)

	if len(live.events) < 5000 {
		t.Fatalf("expected >= 5000 events, got %d", len(live.events))
	}
	if len(live.tail) > 50 {
		t.Fatalf("compacted tail too large: len(tail)=%d for %d events", len(live.tail), len(live.events))
	}

	// Compare against uncompacted full replay (replayUnordered=true forces full h.events loop).
	full := hookLog{
		file:            live.file,
		events:          live.events,
		rotated:         true,
		latestProgress:  live.latestProgress,
		replayUnordered: true,
	}
	sFull := makeSnap(model.Active, base)
	readHooksWith(m, &sFull, &full, openCalls)

	if !reflect.DeepEqual(sCompact, sFull) {
		b1, _ := json.MarshalIndent(sCompact, "", "  ")
		b2, _ := json.MarshalIndent(sFull, "", "  ")
		if string(b1) != string(b2) {
			l1 := strings.Split(string(b1), "\n")
			l2 := strings.Split(string(b2), "\n")
			for i := 0; i < max(len(l1), len(l2)); i++ {
				var s1, s2 string
				if i < len(l1) {
					s1 = l1[i]
				}
				if i < len(l2) {
					s2 = l2[i]
				}
				if s1 != s2 {
					t.Fatalf("first JSON diff at line %d:\ncompact: %s\nfull:    %s", i+1, s1, s2)
				}
			}
		}
		t.Fatalf("compacted replay diverged from full replay (non-JSON/nil-slice diff): compact=%#v\nfull=%#v", sCompact, sFull)
	}
	if sCompact.Agents[0].Ask == nil || sCompact.Agents[0].Ask.Text != "要执行：git push" {
		t.Fatalf("active parallel permission lost: %+v", sCompact.Agents[0].Ask)
	}
	if sCompact.Agents[0].Cwd != "/repo/b" {
		t.Fatalf("cwd = %q, want /repo/b", sCompact.Agents[0].Cwd)
	}
	if len(sCompact.Agents[0].Open) != 2 {
		t.Fatalf("open tools = %+v, want [live-b1, live-r1] (folded t119_17 settled)", sCompact.Agents[0].Open)
	}
}

func TestReceiveHookTypedWireLargePayloadsAndSemantics(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "receive-hook-wire")
	t.Setenv("LOOM_RUN_ID", m.ID)

	// Invalid JSON must still fail with "invalid native hook JSON".
	if err := ReceiveHook(strings.NewReader(`{broken`)); err == nil || !strings.Contains(err.Error(), "invalid native hook JSON") {
		t.Fatalf("invalid JSON err = %v, want invalid native hook JSON", err)
	}
	if err := ReceiveHook(strings.NewReader(`[1,2,3]`)); err == nil || !strings.Contains(err.Error(), "invalid native hook JSON") {
		t.Fatalf("non-object JSON err = %v, want invalid native hook JSON", err)
	}

	// 4 MiB PostToolUse(Read) tool_response + 2 MiB PreToolUse(Write) tool_input.
	big4M := strings.Repeat("A", 4<<20)
	big2M := strings.Repeat("B", 2<<20)
	payloads := []string{
		fmt.Sprintf(`{"hook_event_name":"PreToolUse","session_id":"root","tool_name":"Write","tool_use_id":"w1","tool_input":{"file_path":"/repo/big.go","content":%q}}`, big2M),
		fmt.Sprintf(`{"hook_event_name":"PostToolUse","session_id":"root","tool_name":"Read","tool_use_id":"r1","tool_input":{"file_path":"/repo/big.go"},"tool_response":{"file":{"content":%q}}}`, big4M),
		`{"hook_event_name":"PostToolUse","session_id":"root","tool_name":"TaskCreate","tool_use_id":"tc1","tool_input":{"subject":"Build feature","owner":"dev","status":"pending"},"tool_response":{"task":{"id":"42"}}}`,
		`{"hook_event_name":"PostToolUse","session_id":"root","tool_name":"TaskUpdate","tool_use_id":"tu1","tool_input":{"taskId":"42","status":"completed"},"tool_response":{"success":true}}`,
		`{"hook_event_name":"PostToolUse","session_id":"root","tool_name":"TaskUpdate","tool_use_id":"tu2","tool_input":{"taskId":"42","status":"completed"},"tool_response":{"success":false}}`,
		`{"hook_event_name":"PermissionRequest","session_id":"root","cwd":"/repo","tool_name":"Write","tool_input":{"file_path":"/outside/x.txt","content":"huge"}}`,
		`{"hook_event_name":"PreToolUse","session_id":"root","tool_name":"AskUserQuestion","tool_use_id":"q1","tool_input":{"questions":[{"question":"Ship?","options":[{"label":"Yes","description":"now"},{"label":"No"}]}]}}`,
		`{"hook_event_name":"SessionStart","session_id":"root","source":"resume","seconds_since_last_response":400,"context_tokens":12000,"prompt_cache_likely_expired":true,"estimated_cache_write_usd":0.15}`,
		`{"hook_event_name":"Stop","session_id":"root","background_tasks":[]}`,
	}
	for _, p := range payloads {
		if err := ReceiveHook(strings.NewReader(p)); err != nil {
			t.Fatalf("ReceiveHook failed on payload %.60s: %v", p, err)
		}
	}
	evs := events(t, m)
	if len(evs) != len(payloads) {
		t.Fatalf("got %d hook events, want %d", len(evs), len(payloads))
	}
	if evs[0].Activity != "改 big.go" {
		t.Fatalf("Write PreToolUse activity = %q, want 改 big.go", evs[0].Activity)
	}
	if evs[2].TaskID != "42" || evs[2].TaskSubject != "Build feature" {
		t.Fatalf("TaskCreate = %+v", evs[2])
	}
	if evs[3].TaskStatus != "completed" || evs[4].TaskStatus != "" {
		t.Fatalf("TaskUpdate success/fail = %q / %q", evs[3].TaskStatus, evs[4].TaskStatus)
	}
	if evs[5].Risk == "" || !strings.Contains(evs[5].Message, "/outside/x.txt") {
		t.Fatalf("PermissionRequest = %+v", evs[5])
	}
	if evs[6].Message != "Ship?" || len(evs[6].Options) != 2 || len(evs[6].OptionNotes) != 2 {
		t.Fatalf("AskUserQuestion = %+v", evs[6])
	}
	if evs[7].Recache == nil || evs[7].Recache.Tokens != 12000 || evs[7].Recache.Idle == nil || *evs[7].Recache.Idle != 400 {
		t.Fatalf("SessionStart(resume) recache = %+v", evs[7].Recache)
	}
	if evs[8].Background == nil || len(*evs[8].Background) != 0 {
		t.Fatalf("Stop empty background_tasks must preserve non-nil empty slice, got %+v", evs[8].Background)
	}
}

func BenchmarkReceiveHook4MiBPostToolUse(b *testing.B) {
	dir := b.TempDir()
	b.Setenv("XDG_STATE_HOME", dir)
	b.Setenv("HOME", dir)
	m := model.Manifest{Version: 1, ID: "bench-hook", Profile: model.Profile{Engine: "claude"}, RootSessionID: "root"}
	if err := store.Create(m); err != nil {
		b.Fatal(err)
	}
	b.Setenv("LOOM_RUN_ID", m.ID)
	payload := []byte(fmt.Sprintf(`{"hook_event_name":"PostToolUse","session_id":"root","tool_name":"Read","tool_use_id":"r1","tool_response":{"file":{"content":%q}}}`, strings.Repeat("Z", 4<<20)))
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := ReceiveHook(bytes.NewReader(payload)); err != nil {
			b.Fatal(err)
		}
	}
}

func TestEndedTaskMemberSettledFastPathSkipsFlockAndInvalidates(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC)
	meta := TaskMeta{ID: "settled-1", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Attempts: 1, Created: at}
	taskDir := writeTaskFixture(t, meta, "finish slice")
	if err := os.WriteFile(filepath.Join(taskDir, "output.md"), []byte("done answer"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Poll 1 with detail=false settles without reading events/output.
	member := &taskMember{readOnly: true}
	if err := member.refreshContents(context.Background(), meta.ID, "lead-1", false); err != nil {
		t.Fatal(err)
	}
	if !member.metaRead || member.settledStamp == "" || member.settledDetail {
		t.Fatalf("after detail=false poll: metaRead=%v settledStamp=%q settledDetail=%v", member.metaRead, member.settledStamp, member.settledDetail)
	}

	// Hold an exclusive LOCK_EX flock on tasks/<id>/lock via an independent FD.
	// If Poll 2 attempted withTaskReadLockContext, it would block and cancel!
	lockPath, err := TaskFile(meta.ID, "lock")
	if err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lf.Close()
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := member.refreshContents(ctx, meta.ID, "lead-2", false); err != nil {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		lf.Close()
		t.Fatalf("settled fast path unexpectedly acquired flock or failed: %v", err)
	}
	if !member.metaRead || member.agent.ParentID != "lead-2" {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		lf.Close()
		t.Fatalf("settled fast path did not preserve metaRead/ParentID: metaRead=%v parent=%q", member.metaRead, member.agent.ParentID)
	}

	// Release lock and verify detail escalation false -> true breaks out of fast path and reads output.md.
	_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
	lf.Close()
	if err := member.refreshContents(context.Background(), meta.ID, "lead-2", true); err != nil {
		t.Fatal(err)
	}
	if !member.settledDetail || lastAssistant(member.agent) != "done answer" {
		t.Fatalf("detail escalation did not read output.md: settledDetail=%v assistant=%q", member.settledDetail, lastAssistant(member.agent))
	}

	// Updating meta.json atomically breaks out of settled fast path and picks up changes.
	meta.Name = "Updated Name"
	raw, _ := json.Marshal(meta)
	tmp := filepath.Join(taskDir, "meta.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(taskDir, "meta.json")); err != nil {
		t.Fatal(err)
	}
	if err := member.refreshContents(context.Background(), meta.ID, "lead-2", true); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(member.agent.Name, "Updated Name") {
		t.Fatalf("meta.json update not picked up: name=%q", member.agent.Name)
	}
}

func TestRunStateCachesRuntimeAndStatuslineByStatStamp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{Version: 1, ID: "stat-cache-run", LaunchID: "L1", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s"}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 101, Started: started}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, usage.StatusFile, usage.Status{Received: started, Window: 200000, Context: 12000, Model: "claude-opus"}); err != nil {
		t.Fatal(err)
	}

	var st runState
	rt1, err := st.readLaunchRuntimeCached(m)
	if err != nil || rt1.PID != 101 || !st.runtimeCache.valid {
		t.Fatalf("first runtime read: rt=%+v err=%v valid=%v", rt1, err, st.runtimeCache.valid)
	}
	var u1 model.Usage
	st.applyStatuslineCached(m, &u1, started.Add(time.Second))
	if u1.Context != 12000 || u1.Window != 200000 || !st.statuslineCache.valid {
		t.Fatalf("first statusline read: u=%+v valid=%v", u1, st.statuslineCache.valid)
	}

	// Update both files atomically via store.Write -> cache must invalidate immediately.
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 202, Started: started}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, usage.StatusFile, usage.Status{Received: started.Add(time.Minute), Window: 200000, Context: 55000, Model: "claude-sonnet"}); err != nil {
		t.Fatal(err)
	}
	rt2, err := st.readLaunchRuntimeCached(m)
	if err != nil || rt2.PID != 202 {
		t.Fatalf("updated runtime not observed: rt=%+v err=%v", rt2, err)
	}
	var u2 model.Usage
	st.applyStatuslineCached(m, &u2, started.Add(2*time.Minute))
	if u2.Context != 55000 || u2.Model != "claude-sonnet" {
		t.Fatalf("updated statusline not observed: u=%+v", u2)
	}
}

func TestClaudeStatuslineDoesNotLeakAcrossSessionSwitch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	claudeHome := filepath.Join(home, ".claude")
	workdir := filepath.Join(home, "repo")
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		t.Fatal(err)
	}

	s1Path := ClaudeTranscriptPath(claudeHome, workdir, "S1")
	s2Path := ClaudeTranscriptPath(claudeHome, workdir, "S2")
	s3Path := ClaudeTranscriptPath(claudeHome, workdir, "S3")
	if err := os.MkdirAll(filepath.Dir(s1Path), 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-time.Minute)
	t0 := now.Add(-10 * time.Minute)
	writeTranscript := func(path, sid string, at time.Time, modelName string, input int) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"type": "assistant", "sessionId": sid, "uuid": "a-" + sid,
			"timestamp": at.Format(time.RFC3339),
			"message": map[string]any{
				"id": "m-" + sid, "role": "assistant", "model": modelName, "stop_reason": "end_turn",
				"usage":   map[string]any{"input_tokens": input},
				"content": []any{map[string]any{"type": "text", "text": "done"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTranscript(s1Path, "S1", t1, "claude-opus-4-6", 180000)
	writeTranscript(s2Path, "S2", t0, "claude-sonnet-4-6", 12000)

	m := model.Manifest{
		Version: 1, ID: "statusline-switch-run", LaunchID: "L1",
		RootSessionID: "S1", CWD: workdir, NativeHome: claudeHome,
		Profile: model.Profile{Engine: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	s1Status := usage.Status{
		Received: t1, SessionID: "S1",
		Context: 180000, Window: 200000, Model: "claude-opus-4-6",
		Cache:  &usage.Cache{Warm: true, Observed: true, HitRatio: 0.85, ExpiresAt: now.Add(time.Hour)},
		Limits: []usage.Limit{{Kind: "five_hour", Percent: 65, ResetsAt: now.Add(time.Hour)}},
	}
	if err := store.Write(m.ID, usage.StatusFile, s1Status); err != nil {
		t.Fatal(err)
	}

	// Warm both Loader and direct runState stat cache while bound to S1.
	var st runState
	var uS1 model.Usage
	st.applyStatuslineCached(m, &uS1, now)
	if uS1.Context != 180000 || uS1.Window != 200000 || uS1.Model != "claude-opus-4-6" || uS1.Cache == nil || !st.statuslineCache.valid {
		t.Fatalf("S1 cached statusline = %+v valid=%v", uS1, st.statuslineCache.valid)
	}
	var loader Loader
	snap1 := loader.Load(m)
	if u := snap1.Agents[0].Usage; u.Context != 180000 || u.Window != 200000 || u.Model != "claude-opus-4-6" || u.Cache == nil {
		t.Fatalf("S1 Loader.Load usage = %+v", u)
	}

	// /clear to a fresh session S3 (no transcript yet); statusline.json still belongs to S1.
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "S3", Transcript: s3Path}); err != nil {
		t.Fatal(err)
	}
	// Stat-cache hit path on st must skip S1's cached statusline.
	var uClearCached model.Usage
	st.applyStatuslineCached(m, &uClearCached, now)
	if uClearCached.Context != 0 || uClearCached.Window != 0 || uClearCached.Model != "" || uClearCached.Cache != nil || len(uClearCached.Limits) != 0 {
		t.Fatalf("cached applyStatuslineCached leaked S1 across /clear: %+v", uClearCached)
	}
	// Both warm Loader and fresh Loader (disk-read path) must stay empty.
	for name, snap := range map[string]model.Snapshot{"warm": loader.Load(m), "fresh": Load(m)} {
		if u := snap.Agents[0].Usage; u.Context != 0 || u.Window != 0 || u.Model != "" || u.Source != "" || u.Cache != nil || len(u.Limits) != 0 {
			t.Fatalf("%s Loader.Load leaked S1 across /clear: %+v", name, u)
		}
	}

	// /resume to an older session S2 whose last native record (t0) predates S1's statusline (t1).
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "S2", Transcript: s2Path}); err != nil {
		t.Fatal(err)
	}
	for name, snap := range map[string]model.Snapshot{"warm": loader.Load(m), "fresh": Load(m)} {
		u := snap.Agents[0].Usage
		if u.Context != 12000 || u.Model != "claude-sonnet-4-6" || u.Window != 0 || u.Source != "" || u.Cache != nil || len(u.Limits) != 0 || !u.At.Equal(t0) {
			t.Fatalf("%s Loader.Load leaked S1 across /resume: %+v", name, u)
		}
	}

	// Frozen ended run keeps checking against its frozen root session ID.
	frozen := runState{
		nativeFrozen: true,
		claude:       &claudeSession{root: model.Agent{ID: "S2"}},
	}
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "S1", Transcript: s1Path}); err != nil {
		t.Fatal(err)
	}
	var uFrozen model.Usage
	frozen.applyStatuslineCached(m, &uFrozen, now)
	if uFrozen.Context != 0 || uFrozen.Model != "" || uFrozen.Cache != nil {
		t.Fatalf("frozen run applied foreign S1 statusline: %+v", uFrozen)
	}

	// Once S2 writes its own statusline.json, Loader.Load merges S2's snapshot.
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "S2", Transcript: s2Path}); err != nil {
		t.Fatal(err)
	}
	s2Status := usage.Status{
		Received: now, SessionID: "S2",
		Context: 15000, Window: 200000, Model: "claude-sonnet-4-6",
		Cache: &usage.Cache{Warm: true, Observed: true, ExpiresAt: now.Add(time.Hour)},
	}
	if err := store.Write(m.ID, usage.StatusFile, s2Status); err != nil {
		t.Fatal(err)
	}
	snapS2 := loader.Load(m)
	if u := snapS2.Agents[0].Usage; u.Context != 15000 || u.Window != 200000 || u.Model != "claude-sonnet-4-6" || u.Source != "statusline" || u.Cache == nil {
		t.Fatalf("S2 own statusline not applied: %+v", u)
	}
}

func TestClaudeApplyWireMatchesApplyRecordEquivalence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude-diff.jsonl")
	ts := func(sec int) string { return time.Date(2026, 11, 9, 8, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	lines := []object{
		{"type": "attachment", "timestamp": ts(0), "attachment": object{"type": "instructions", "files": []any{object{"path": "/repo/CLAUDE.md", "type": "project", "content": "rules text"}}}},
		{"type": "attachment", "timestamp": ts(1), "attachment": object{"type": "hook_non_blocking_error", "command": "loomd hook", "hookEvent": "PreToolUse", "stderr": "boom"}},
		claudePrompt(ts(2), "implement feature X"),
		{"type": "assistant", "timestamp": ts(3), "uuid": "a1", "cwd": "/repo", "message": object{
			"id": "m1", "model": "claude-opus-4", "stop_reason": "tool_use",
			"usage": object{"input_tokens": 1000, "cache_creation_input_tokens": 200, "cache_read_input_tokens": 300},
			"content": []any{
				object{"type": "thinking", "thinking": "internal thought"},
				object{"type": "text", "text": "Checking files"},
				object{"type": "tool_use", "id": "tu_read", "name": "Read", "input": object{"file_path": "/repo/CLAUDE.md"}},
				object{"type": "tool_use", "id": "tu_bash", "name": "Bash", "input": object{"command": "go test ./..."}},
				object{"type": "tool_use", "id": "tu_edit", "name": "Edit", "input": object{"file_path": "/repo/a.go", "old_string": "a\nb", "new_string": "a\nb\nc"}},
				object{"type": "tool_use", "id": "tu_write", "name": "Write", "input": object{"file_path": "/repo/b.go", "content": "line1\nline2"}},
				object{"type": "tool_use", "id": "tu_ag", "name": "Agent", "input": object{"description": "sub worker", "subagent_type": "coder", "prompt": "do work"}},
				object{"type": "tool_use", "id": "tu_todo", "name": "TodoWrite", "input": object{"todos": []any{object{"content": "Step 1", "status": "in_progress"}}}},
				object{"type": "tool_use", "id": "tu_ws", "name": "WebSearch", "input": object{"query": "golang json"}},
				object{"type": "tool_use", "id": "tu_ask", "name": "AskUserQuestion", "input": object{"questions": []any{object{"question": "Confirm?", "options": []any{object{"label": "Yes"}}}}}},
			},
		}},
		claudeRec("user", ts(4), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "tu_read", "content": "rules text updated"},
		}}, object{"toolUseResult": object{"type": "text", "file": object{"filePath": "/repo/CLAUDE.md", "startLine": 1, "numLines": 10, "totalLines": 10, "content": "rules text updated"}}}),
		claudeRec("user", ts(5), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "tu_bash", "content": "ok"},
			object{"type": "tool_result", "tool_use_id": "tu_edit", "content": "edited"},
			object{"type": "tool_result", "tool_use_id": "tu_write", "content": "written"},
			object{"type": "tool_result", "tool_use_id": "tu_ask", "content": "Yes"},
		}}, nil),
		claudeRec("user", ts(6), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "tu_ag", "content": "spawned"},
		}}, object{"toolUseResult": object{"agentId": "child-1", "status": "completed"}}),
		claudeRec("user", ts(7), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "tu_ws", "content": "results"},
		}}, object{"toolUseResult": object{"searchCount": 2}}),
		{"type": "system", "subtype": "compact_boundary", "timestamp": ts(8), "compactMetadata": object{"trigger": "auto"}},
		{"type": "system", "subtype": "model_fallback", "timestamp": ts(9), "originalModel": "claude-opus-4", "fallbackModel": "claude-sonnet-4", "trigger": "overloaded"},
		{"type": "custom-title", "timestamp": ts(10), "customTitle": "My Feature"},
		claudeAssistant(ts(11), "end_turn", object{"type": "text", "text": "All done."}),
		{"type": "system", "subtype": "turn_duration", "timestamp": ts(12)},
		{"type": "user", "isSidechain": true, "timestamp": ts(13), "message": object{"role": "user", "content": "ignored sidechain"}},
	}
	var rawLines [][]byte
	for _, rec := range lines {
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		rawLines = append(rawLines, b)
	}
	if err := os.WriteFile(path, append(bytes.Join(rawLines, []byte("\n")), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	// Path A: production typed applyWire via claudeFile.parse.
	fWire := newClaudeFile(path)
	aWire := model.Agent{ID: "root", Kind: "claude"}
	sWire := model.Snapshot{Agents: []model.Agent{aWire}}
	linksWire := map[string]string{}
	if err := fWire.parse(&aWire, &sWire, linksWire, time.Time{}); err != nil {
		t.Fatal(err)
	}

	// Path B: untyped applyRecord directly on every line.
	fObj := newClaudeFile(path)
	aObj := model.Agent{ID: "root", Kind: "claude"}
	sObj := model.Snapshot{Agents: []model.Agent{aObj}}
	linksObj := map[string]string{}
	for _, line := range rawLines {
		var o object
		if err := json.Unmarshal(line, &o); err != nil {
			t.Fatal(err)
		}
		fObj.applyRecord(o, &aObj, &sObj, linksObj, time.Time{})
	}

	if !reflect.DeepEqual(aWire, aObj) {
		t.Fatalf("Agent mismatch between applyWire and applyRecord:\nwire=%+v\nobj=%+v", aWire, aObj)
	}
	if !reflect.DeepEqual(sWire, sObj) {
		t.Fatalf("Snapshot mismatch:\nwire=%+v\nobj=%+v", sWire, sObj)
	}
	if !reflect.DeepEqual(linksWire, linksObj) {
		t.Fatalf("links mismatch: wire=%v obj=%v", linksWire, linksObj)
	}
	if !reflect.DeepEqual(fWire.rules, fObj.rules) {
		t.Fatalf("rules mismatch: wire=%+v obj=%+v", fWire.rules, fObj.rules)
	}
	if fWire.claudeTitles != fObj.claudeTitles {
		t.Fatalf("titles mismatch: wire=%+v obj=%+v", fWire.claudeTitles, fObj.claudeTitles)
	}
}

func TestNativeTurnsPerSessionConcurrencyNoGlobalBlock(t *testing.T) {
	sA, addA := nativeTurnFixture(t, "claude")
	sB, addB := nativeTurnFixture(t, "claude")
	addA(map[string]any{"type": "assistant", "sessionId": sA.ID, "uuid": "a1", "timestamp": "2026-11-12T00:00:00Z", "message": map[string]any{"role": "assistant", "content": "A done", "stop_reason": "end_turn"}})
	addB(map[string]any{"type": "assistant", "sessionId": sB.ID, "uuid": "b1", "timestamp": "2026-11-12T00:00:00Z", "message": map[string]any{"role": "assistant", "content": "B done", "stop_reason": "end_turn"}})

	var tails NativeTurns
	if _, err := tails.Snapshot(context.Background(), sA); err != nil {
		t.Fatal(err)
	}
	if _, err := tails.Snapshot(context.Background(), sB); err != nil {
		t.Fatal(err)
	}

	// Hold session A's per-entry mutex to simulate session A blocked on disk I/O.
	keyA := sA.Engine + "\x00" + sA.ID + "\x00" + sA.Transcript
	tails.mu.Lock()
	tA := tails.tails[keyA]
	tails.mu.Unlock()

	tA.mu.Lock()
	defer tA.mu.Unlock()

	// Cached(sA) must return false (busy), while Cached(sB) and Snapshot(sB) must succeed without blocking!
	if _, ok := tails.Cached(sA); ok {
		t.Fatal("Cached(sA) succeeded while sA was busy")
	}
	if leadB, ok := tails.Cached(sB); !ok || leadB.Status != model.Done {
		t.Fatalf("Cached(sB) blocked or missed while sA busy: ok=%v status=%s", ok, leadB.Status)
	}
	leadB, err := tails.Snapshot(context.Background(), sB)
	if err != nil || leadB.Status != model.Done {
		t.Fatalf("Snapshot(sB) failed while sA busy: status=%s err=%v", leadB.Status, err)
	}
}

func TestManualTailsCodexMissingSubagentUsesTwoTierLookupAndTTL(t *testing.T) {
	t.Parallel()
	codexHome := t.TempDir()
	day1 := filepath.Join(codexHome, "sessions", "2026", "11", "06")
	if err := os.MkdirAll(day1, 0o700); err != nil {
		t.Fatal(err)
	}
	rootID := "019b0000-0000-7000-8000-000000000001"
	missingID := "019b0000-0000-7000-8000-000000000099"
	rootPath := filepath.Join(day1, "rollout-2026-11-06T06-00-00-"+rootID+".jsonl")
	writeLines(t, rootPath,
		codexMeta(rootID, "", ""),
		native("event_msg", object{"type": "item_completed", "item": object{
			"type": "SubAgentActivity", "id": "sub-1", "kind": "started",
			"agent_thread_id": missingID, "agent_path": "/root/ghost",
		}}, 1),
	)

	var tails ManualTails
	t.Cleanup(tails.Close)
	cs := ManualSession{Engine: "codex", ID: rootID, Transcript: rootPath}
	snap1 := waitManual(t, &tails, cs)
	if len(snap1.Agents) != 2 {
		t.Fatalf("agents = %d, want 2", len(snap1.Agents))
	}

	// Verify missingID is recorded in c.missing with TTL backoff.
	key := cs.Engine + "\x00" + cs.Transcript
	tails.mu.Lock()
	missAt1 := tails.tails[key].codex.missing[missingID]
	tails.mu.Unlock()
	if missAt1.IsZero() {
		t.Fatal("missing Codex subagent was not recorded in codexCollector.missing")
	}

	// Warm poll within TTL must not re-run fallback scan (missAt unchanged) and must reuse cached snapshot.
	snap2, ok := tails.Snapshot(cs)
	if !ok || len(snap2.Agents) != 2 {
		t.Fatalf("warm poll = ok=%v agents=%d", ok, len(snap2.Agents))
	}
	tails.mu.Lock()
	missAt2 := tails.tails[key].codex.missing[missingID]
	tails.mu.Unlock()
	if !missAt2.Equal(missAt1) {
		t.Fatalf("fallback rescanned within TTL: %v -> %v", missAt1, missAt2)
	}

	// Creating child rollout in same rootDir is found immediately on next poll via codexDirJSONL without waiting for fallback TTL.
	childPath := filepath.Join(day1, "rollout-2026-11-06T06-01-00-"+missingID+".jsonl")
	writeLines(t, childPath, codexMeta(missingID, rootID, ""), native("event_msg", object{"type": "task_started", "turn_id": "ct1"}, 2))
	// Bump dir mtime so codexDirJSONL refreshes (guaranteed on file create, bump explicitly for coarse fs clocks).
	future := time.Now().Add(time.Second)
	_ = os.Chtimes(day1, future, future)
	snap3, ok := tails.Snapshot(cs)
	if !ok {
		t.Fatal("third poll failed")
	}
	child := agentOf(snap3, missingID)
	if child == nil || child.Source != childPath || child.Status != model.Active {
		t.Fatalf("same-dir child not discovered via two-tier lookup: %+v", child)
	}
}

func BenchmarkNativeTurns2MiBFilteredTranscript(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "big.jsonl")
	var buf bytes.Buffer
	pad := strings.Repeat("p", 16<<10)
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&buf, `{"type":"progress","sessionId":"s1","data":{"payload":%q}}`+"\n", pad)
	}
	buf.WriteString(`{"type":"user","sessionId":"s1","uuid":"u1","timestamp":"2026-11-12T00:00:00Z","message":{"role":"user","content":"hello"}}` + "\n")
	buf.WriteString(`{"type":"assistant","sessionId":"s1","uuid":"a1","timestamp":"2026-11-12T00:00:01Z","message":{"role":"assistant","stop_reason":"end_turn","usage":{"input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":50}},"content":[{"type":"thinking","thinking":"` + pad + `"},{"type":"text","text":"done"}]}}` + "\n")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	ms := ManualSession{Engine: "claude", ID: "s1", Transcript: path}
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var nt NativeTurns
		if _, err := nt.Snapshot(context.Background(), ms); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkClaudeFileParseWire(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	var buf bytes.Buffer
	ts := time.Date(2026, 11, 9, 8, 0, 0, 0, time.UTC)
	for i := 0; i < 400; i++ {
		t1 := ts.Add(time.Duration(i*3) * time.Second).Format(time.RFC3339)
		t2 := ts.Add(time.Duration(i*3+1) * time.Second).Format(time.RFC3339)
		t3 := ts.Add(time.Duration(i*3+2) * time.Second).Format(time.RFC3339)
		fmt.Fprintf(&buf, `{"type":"assistant","timestamp":%q,"uuid":"a%d","message":{"id":"m%d","model":"claude-opus-4","stop_reason":"tool_use","usage":{"input_tokens":500,"cache_read_input_tokens":1000},"content":[{"type":"tool_use","id":"c%d","name":"Read","input":{"file_path":"/repo/file%d.go"}}]}}`+"\n", t1, i, i, i, i)
		fmt.Fprintf(&buf, `{"type":"user","timestamp":%q,"uuid":"u%d","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c%d","content":"file contents here"}]}}`+"\n", t2, i, i)
		fmt.Fprintf(&buf, `{"type":"system","subtype":"turn_duration","timestamp":%q}`+"\n", t3)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		f := newClaudeFile(path)
		a := model.Agent{ID: "root", Kind: "claude"}
		s := model.Snapshot{Agents: []model.Agent{a}}
		if err := f.parse(&a, &s, map[string]string{}, time.Time{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadHooks5000EventsUnchangedPoll(b *testing.B) {
	dir := b.TempDir()
	b.Setenv("XDG_STATE_HOME", dir)
	b.Setenv("HOME", dir)
	m := model.Manifest{Version: 1, ID: "bench-hooks", Profile: model.Profile{Engine: "claude"}, RootSessionID: "root"}
	if err := store.Create(m); err != nil {
		b.Fatal(err)
	}
	runDir, err := store.Dir(m.ID)
	if err != nil {
		b.Fatal(err)
	}
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	tick := 0
	emit := func(ev HookEvent) {
		tick++
		ev.Received = base.Add(time.Duration(tick) * time.Millisecond)
		raw, _ := json.Marshal(ev)
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	for turn := 0; turn < 250; turn++ {
		emit(HookEvent{Event: "UserPromptSubmit", SessionID: "root"})
		for step := 0; step < 9; step++ {
			id := fmt.Sprintf("c%d_%d", turn, step)
			emit(HookEvent{Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: id, Activity: "读 f.go"})
			emit(HookEvent{Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: id})
		}
		emit(HookEvent{Event: "Stop", SessionID: "root"})
	}
	if err := os.WriteFile(filepath.Join(runDir, "events.jsonl"), buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	var hl hookLog
	warm := model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude"}}}
	readHooksWith(m, &warm, &hl, nil)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s := model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude"}}}
		readHooksWith(m, &s, &hl, nil)
	}
}

func assertHookCompactMatchesFull(t *testing.T, m model.Manifest, eventsPath string, events []HookEvent, makeSnap func() model.Snapshot, openCalls map[string]map[string]bool) model.Snapshot {
	t.Helper()
	var buf bytes.Buffer
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(eventsPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	var live hookLog
	sCompact := makeSnap()
	readHooksWith(m, &sCompact, &live, openCalls)

	liveCompactOnly := hookLog{compactOnly: true}
	sCompactOnly := makeSnap()
	readHooksWith(m, &sCompactOnly, &liveCompactOnly, openCalls)

	full := hookLog{
		file:            live.file,
		events:          live.events,
		rotated:         true,
		latestProgress:  live.latestProgress,
		replayUnordered: true,
	}
	sFull := makeSnap()
	readHooksWith(m, &sFull, &full, openCalls)

	if !reflect.DeepEqual(sCompact, sFull) {
		b1, _ := json.MarshalIndent(sCompact, "", "  ")
		b2, _ := json.MarshalIndent(sFull, "", "  ")
		t.Fatalf("compacted hook replay diverged from full replay:\ncompact=%s\nfull=%s", b1, b2)
	}
	if !reflect.DeepEqual(sCompactOnly, sFull) {
		b1, _ := json.MarshalIndent(sCompactOnly, "", "  ")
		b2, _ := json.MarshalIndent(sFull, "", "  ")
		t.Fatalf("compactOnly hook replay diverged from full replay:\ncompactOnly=%s\nfull=%s", b1, b2)
	}
	return sCompact
}

func TestHookLogCompactionPreservesBarrierChronology(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "hook-barrier-chronology")
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	eventsPath := filepath.Join(dir, "events.jsonl")
	base := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	makeSnap := func() model.Snapshot {
		return model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base}}}
	}

	usd1, usd3 := 1.5, 0.25
	// Launch 1 emits recache, clear, ExitPlanMode(plan-1), StopFailure("launch 1"), then SessionEnd.
	// Launch 2 clears recache to nil, advances Cleared, folds ExitPlanMode(plan-2) and StopFailure("launch 2"),
	// and raises PermissionRequest(ExitPlanMode).
	launch1And2 := []HookEvent{
		{Received: at(1), Event: "SessionStart", SessionID: "root", Source: "resume", Recache: &HookRecache{Tokens: 50000, USD: &usd1}},
		{Received: at(2), Event: "SessionStart", SessionID: "root", Source: "clear"},
		{Received: at(3), Event: "PreToolUse", SessionID: "root", Tool: "ExitPlanMode", ToolUseID: "plan-1"},
		{Received: at(4), Event: "StopFailure", SessionID: "root", Error: "rate_limit", Message: "launch 1 error"},
		{Received: at(5), Event: "SessionEnd", SessionID: "root"},
		{Received: at(6), Event: "SessionStart", SessionID: "root", Source: "startup", Recache: nil},
		{Received: at(7), Event: "SessionStart", SessionID: "root", Source: "clear"},
		{Received: at(8), Event: "UserPromptSubmit", SessionID: "root"},
		{Received: at(9), Event: "PreToolUse", SessionID: "root", Tool: "ExitPlanMode", ToolUseID: "plan-2"},
		{Received: at(10), Event: "PostToolUse", SessionID: "root", Tool: "ExitPlanMode", ToolUseID: "plan-2"},
		{Received: at(11), Event: "StopFailure", SessionID: "root", Error: "overloaded", Message: "launch 2 error"},
		{Received: at(12), Event: "UserPromptSubmit", SessionID: "root"},
		{Received: at(13), Event: "PermissionRequest", SessionID: "root", Tool: "ExitPlanMode", Message: "Approve plan 2"},
	}

	got2 := assertHookCompactMatchesFull(t, m, eventsPath, launch1And2, makeSnap, nil)
	if got2.Agents[0].Usage.Recache != nil {
		t.Fatalf("launch 2 Recache resurrected stale launch 1 Recache: %+v", got2.Agents[0].Usage.Recache)
	}
	if !got2.Cleared.Equal(at(7)) {
		t.Fatalf("launch 2 Cleared = %v, want %v", got2.Cleared, at(7))
	}
	if got2.Agents[0].Ask == nil || got2.Agents[0].Ask.Plan != "plan-2" {
		t.Fatalf("launch 2 ExitPlanMode ask = %+v, want plan-2", got2.Agents[0].Ask)
	}
	if len(got2.Agents[0].Entries) != 2 || got2.Agents[0].Entries[0].Text != "launch 1 error" || got2.Agents[0].Entries[1].Text != "launch 2 error" {
		t.Fatalf("launch 2 StopFailure entry chronology wrong: %+v", got2.Agents[0].Entries)
	}

	// Launch 3 across a second barrier (loom:interrupted) verifies multi-segment ordering too.
	launch3 := append(append([]HookEvent(nil), launch1And2...),
		HookEvent{Received: at(14), Event: interruptedEvent, SessionID: "root"},
		HookEvent{Received: at(15), Event: "SessionStart", SessionID: "root", Source: "resume", Recache: &HookRecache{Tokens: 1234, USD: &usd3}},
		HookEvent{Received: at(16), Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: at(17), Event: "StopFailure", SessionID: "root", Error: "api_error", Message: "launch 3 error"},
		HookEvent{Received: at(18), Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: at(19), Event: "PreToolUse", SessionID: "root", Tool: "ExitPlanMode", ToolUseID: "plan-3"},
		HookEvent{Received: at(20), Event: "PostToolUse", SessionID: "root", Tool: "ExitPlanMode", ToolUseID: "plan-3"},
		HookEvent{Received: at(21), Event: "PermissionRequest", SessionID: "root", Tool: "ExitPlanMode", Message: "Approve plan 3"},
	)

	got3 := assertHookCompactMatchesFull(t, m, eventsPath, launch3, makeSnap, nil)
	if got3.Agents[0].Usage.Recache == nil || got3.Agents[0].Usage.Recache.Tokens != 1234 {
		t.Fatalf("launch 3 Recache = %+v, want tokens=1234", got3.Agents[0].Usage.Recache)
	}
	if got3.Agents[0].Ask == nil || got3.Agents[0].Ask.Plan != "plan-3" {
		t.Fatalf("launch 3 ExitPlanMode ask = %+v, want plan-3", got3.Agents[0].Ask)
	}
	if len(got3.Agents[0].Entries) != 3 || got3.Agents[0].Entries[2].Text != "launch 3 error" {
		t.Fatalf("launch 3 StopFailure entry chronology wrong: %+v", got3.Agents[0].Entries)
	}
}

func TestHookLogCompactionPreservesSettleToolsAndOutOfOrderExitPlanMode(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "hook-settle-and-plan")
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	eventsPath := filepath.Join(dir, "events.jsonl")
	base := time.Date(2026, 11, 12, 11, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	t.Run("foldedUserPromptSubmitSettlesPriorTurnTools", func(t *testing.T) {
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{
				{
					ID:       "root",
					Kind:     "claude",
					Status:   model.Active,
					StatusAt: at(5000),
					Open:     []model.ToolCall{{ID: "c0", Name: "Bash", At: at(500)}},
				},
				{
					ID:       "sub-1",
					ParentID: "root",
					Kind:     "worker",
					Status:   model.Active,
					StatusAt: at(5000),
					Open:     []model.ToolCall{{ID: "sc0", Name: "Read", At: at(500)}},
				},
			}}
		}
		events := []HookEvent{
			{Received: at(800), Event: "SubagentStart", SessionID: "root", AgentID: "sub-1", AgentType: "worker"},
			{Received: at(1000), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(1000), Event: "UserPromptSubmit", SessionID: "root", AgentID: "sub-1"},
			{Received: at(2000), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "c1"},
			{Received: at(2000), Event: "PreToolUse", SessionID: "root", AgentID: "sub-1", Tool: "Grep", ToolUseID: "sc1"},
			{Received: at(3000), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "c1"},
			{Received: at(3000), Event: "PostToolUse", SessionID: "root", AgentID: "sub-1", Tool: "Grep", ToolUseID: "sc1"},
			{Received: at(4000), Event: "Stop", SessionID: "root"},
			{Received: at(4000), Event: "SubagentStop", SessionID: "root", AgentID: "sub-1"},
		}
		got := assertHookCompactMatchesFull(t, m, eventsPath, events, makeSnap, nil)
		if len(got.Agents[0].Open) != 0 {
			t.Fatalf("lead stale native tool not settled after folded UserPromptSubmit: %+v", got.Agents[0].Open)
		}
		if len(got.Agents[1].Open) != 0 {
			t.Fatalf("subagent stale native tool not settled after folded UserPromptSubmit: %+v", got.Agents[1].Open)
		}
	})

	t.Run("outOfOrderPostToolUseExitPlanModePreservesLatestPlanID", func(t *testing.T) {
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base}}}
		}
		events := []HookEvent{
			{Received: at(1000), Event: "PreToolUse", SessionID: "root", Tool: "ExitPlanMode", ToolUseID: "plan-1"},
			{Received: at(2000), Event: "PreToolUse", SessionID: "root", Tool: "ExitPlanMode", ToolUseID: "plan-2"},
			{Received: at(3000), Event: "PostToolUse", SessionID: "root", Tool: "ExitPlanMode", ToolUseID: "plan-2"},
			{Received: at(4000), Event: "PermissionRequest", SessionID: "root", Tool: "ExitPlanMode", Message: "Approve plan 2"},
		}
		got := assertHookCompactMatchesFull(t, m, eventsPath, events, makeSnap, nil)
		if got.Agents[0].Ask == nil || got.Agents[0].Ask.Plan != "plan-2" {
			t.Fatalf("out-of-order ExitPlanMode ask = %+v, want plan-2", got.Agents[0].Ask)
		}
	})
}

func TestHookLogCompactionPreservesAskClearingAndNotificationContext(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "hook-ask-clear-parity")
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	eventsPath := filepath.Join(dir, "events.jsonl")
	base := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	t.Run("crossToolPermissionRequestClearedBySubsequentCompletedTool", func(t *testing.T) {
		// Native Seen is <= ask.At (base), so only PreToolUse clearing removes the
		// earlier cross-tool PermissionRequest. Folding Read PreToolUse+PostToolUse
		// into hookActiveMarker would skip clearHookAsksForPreToolUse and leave a
		// phantom Waiting permission dialog.
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{
				ID:       "root",
				Kind:     "claude",
				Status:   model.Active,
				StatusAt: base,
				Seen:     base,
			}}}
		}
		events := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1"},
			{Received: at(3), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", ToolUseID: "b1", Message: "要执行：git push"},
			{Received: at(4), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
			{Received: at(5), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
		}
		got := assertHookCompactMatchesFull(t, m, eventsPath, events, makeSnap, nil)
		if got.Agents[0].Ask != nil {
			t.Fatalf("phantom permission Ask survived cross-tool PreToolUse+PostToolUse: %+v", got.Agents[0].Ask)
		}
		if got.Agents[0].Status != model.Active {
			t.Fatalf("status = %v, want Active", got.Agents[0].Status)
		}
	})

	t.Run("crossToolAskUserQuestionClearedBySubsequentCompletedTool", func(t *testing.T) {
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{
				ID:       "root",
				Kind:     "claude",
				Status:   model.Active,
				StatusAt: base,
				Seen:     base,
			}}}
		}
		events := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "PreToolUse", SessionID: "root", Tool: "AskUserQuestion", ToolUseID: "q1", Message: "Continue?"},
			{Received: at(3), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
			{Received: at(4), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
		}
		got := assertHookCompactMatchesFull(t, m, eventsPath, events, makeSnap, nil)
		if got.Agents[0].Ask != nil {
			t.Fatalf("phantom AskUserQuestion survived cross-tool PreToolUse+PostToolUse: %+v", got.Agents[0].Ask)
		}
		if got.Agents[0].Status != model.Active {
			t.Fatalf("status = %v, want Active", got.Agents[0].Status)
		}
	})

	t.Run("liveParallelOpenCallsPreservedAcrossSiblingCompletion", func(t *testing.T) {
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{
				ID:       "root",
				Kind:     "claude",
				Status:   model.Active,
				StatusAt: base,
				Seen:     base,
			}}}
		}
		events := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1"},
			{Received: at(3), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", ToolUseID: "b1", Message: "要执行：git push"},
			{Received: at(4), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
			{Received: at(5), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
		}
		openCalls := map[string]map[string]bool{"": {"b1": true}}
		got := assertHookCompactMatchesFull(t, m, eventsPath, events, makeSnap, openCalls)
		if got.Agents[0].Ask == nil || got.Agents[0].Ask.Text != "要执行：git push" {
			t.Fatalf("live parallel openCalls permission ask lost: %+v", got.Agents[0].Ask)
		}
		if len(got.Agents[0].Open) != 1 || got.Agents[0].Open[0].ID != "b1" {
			t.Fatalf("open tools = %+v, want [b1]", got.Agents[0].Open)
		}
	})

	t.Run("preToolUseBeforeNotificationPreservesOpenToolContext", func(t *testing.T) {
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{
				ID:       "root",
				Kind:     "claude",
				Status:   model.Active,
				StatusAt: base,
				Seen:     base,
			}}}
		}
		// Notification arrives while b1 is open (matching open tool b1), then b1 finishes
		// with PostToolUse which closes b1 and clears its matched Notification ask.
		// Folding b1's PreToolUse+PostToolUse would strip b1 from target.Open when
		// Notification runs, leaving an orphaned unmatched permission ask.
		events := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1", Activity: "跑 deploy"},
			{Received: at(3), Event: "Notification", SessionID: "root", NotificationType: "permission_prompt", Message: "Needs permission"},
			{Received: at(4), Event: "PostToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1"},
		}
		got := assertHookCompactMatchesFull(t, m, eventsPath, events, makeSnap, nil)
		if got.Agents[0].Ask != nil {
			t.Fatalf("notification matched to completed tool leaked as phantom ask: %+v", got.Agents[0].Ask)
		}
		if got.Agents[0].Status != model.Active {
			t.Fatalf("status = %v, want Active", got.Agents[0].Status)
		}
	})
}

func TestTaskMemberRetryAfterEndedReconcilesOnFirstPoll(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, detail := range []bool{false, true} {
		t.Run(fmt.Sprintf("detail=%v", detail), func(t *testing.T) {
			dir := taskTestEnvironment(t)
			old := time.Now().UTC().Add(-StartTimeout - 2*time.Minute)
			meta := TaskMeta{
				ID:       fmt.Sprintf("retry-reconcile-%v", detail),
				CLI:      "claude",
				Engine:   "claude",
				Workdir:  dir,
				Status:   TaskDone,
				Attempts: 1,
				Created:  old,
			}
			taskDir := writeTaskFixture(t, meta, "do work")

			// Poll 1: non-readOnly member caches ended state and settledStamp.
			member := &taskMember{readOnly: false}
			if err := member.refreshContents(context.Background(), meta.ID, "lead-1", detail); err != nil {
				t.Fatal(err)
			}
			if member.stamp == "" || !member.meta.Ended() {
				t.Fatalf("after poll 1: stamp=%q status=%q", member.stamp, member.meta.Status)
			}

			// Simulate a retry whose attempt is stuck past StartTimeout (reconciles to TaskCrashed immediately).
			staleDispatched := time.Now().UTC().Add(-StartTimeout - time.Minute)
			retried := meta
			retried.Status = TaskStarting
			retried.Attempts = 2
			retried.Dispatched = &staleDispatched
			retried.Finished = nil
			raw, err := json.Marshal(retried)
			if err != nil {
				t.Fatal(err)
			}
			tmp := filepath.Join(taskDir, "meta.json.tmp")
			if err := os.WriteFile(tmp, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, filepath.Join(taskDir, "meta.json")); err != nil {
				t.Fatal(err)
			}

			// Single poll after retry must read the changed meta.json pre-lock and reconcile immediately.
			if err := member.refreshContents(context.Background(), meta.ID, "lead-1", detail); err != nil {
				t.Fatal(err)
			}
			if member.meta.Status != TaskCrashed || member.agent.Status != model.Failed {
				t.Fatalf("first poll after retry did not reconcile: meta.Status=%q agent.Status=%v", member.meta.Status, member.agent.Status)
			}

			// Also verify a retry to TaskRunning with a dead runner begins missingSince tracking on poll 1.
			running := retried
			running.Status = TaskRunning
			running.Attempts = 3
			running.RunnerPID = 999999999
			running.Finished = nil
			running.Error = ""
			raw2, err := json.Marshal(running)
			if err != nil {
				t.Fatal(err)
			}
			tmp2 := filepath.Join(taskDir, "meta.json.tmp2")
			if err := os.WriteFile(tmp2, raw2, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp2, filepath.Join(taskDir, "meta.json")); err != nil {
				t.Fatal(err)
			}
			if err := member.refreshContents(context.Background(), meta.ID, "lead-1", detail); err != nil {
				t.Fatal(err)
			}
			if member.missingSince.IsZero() {
				t.Fatalf("first poll after retry to TaskRunning skipped reconcileTaskContext (missingSince is zero)")
			}
		})
	}
}

var _ = io.EOF

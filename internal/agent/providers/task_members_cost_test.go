package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestTaskThinkingTelemetryKeepsRecordState(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	meta := TaskMeta{ID: "telemetry", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: at}
	task := writeTaskFixture(t, meta, "prompt")
	// These records have no modeled state. A field on one of them must not
	// leak into the following assistant record when its decode map is reused.
	heartbeat := `{"type":"system","subtype":"thinking_tokens","estimated_tokens":3,"parent_tool_use_id":"child"}` + "\n"
	prefix := strings.Repeat(heartbeat, 512)
	answer := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"text","text":"fixture answer"}]}}`+"\n", at.Format(time.RFC3339))
	// A timestamp on this otherwise unused subtype is still activity.
	stamp := fmt.Sprintf(`{"type":"system","subtype":"thinking_tokens","timestamp":%q}`+"\n", at.Add(time.Minute).Format(time.RFC3339))
	data := prefix + answer + stamp
	path := filepath.Join(task, "events.jsonl")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	member := &taskMember{readOnly: true}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if len(member.agent.Entries) != 1 || lastAssistant(member.agent) != "fixture answer" || member.agent.Entries[0].NativeID != taskRecordID(0, int64(len(prefix))) {
		t.Fatal("telemetry changed the answer or its byte-based identity")
	}
	if !member.agent.Seen.Equal(at.Add(time.Minute)) || member.events.offset != int64(len(data)) {
		t.Fatal("timestamped activity or the consumed byte offset was lost")
	}
	if err := member.refresh(meta.ID, "lead"); err != nil || len(member.agent.Entries) != 1 {
		t.Fatal("unchanged refresh duplicated a record")
	}
	more := []byte(heartbeat + answer)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(more)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := member.refresh(meta.ID, "lead"); err != nil || member.events.offset != int64(len(data)+len(more)) {
		t.Fatal("appended records did not continue at the prior byte offset")
	}
}

func TestTaskThinkingTelemetryKeepsParseWarnings(t *testing.T) {
	if isolate(t) {
		return
	}
	for name, record := range map[string]string{
		"malformed":      `{"type":"system","subtype":"thinking_tokens",broken` + "\n",
		"numberOverflow": `{"type":"system","subtype":"thinking_tokens","estimated_tokens":1e400}` + "\n",
		"oversized":      `{"type":"system","subtype":"thinking_tokens","padding":"` + strings.Repeat("x", maxRecord) + "\"}\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			meta := TaskMeta{ID: "bad-telemetry", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: time.Now()}
			task := writeTaskFixture(t, meta, "prompt")
			if err := os.WriteFile(filepath.Join(task, "events.jsonl"), []byte(record), 0600); err != nil {
				t.Fatal(err)
			}
			member := &taskMember{readOnly: true}
			if err := member.refresh(meta.ID, "lead"); err == nil {
				t.Fatal("unused telemetry hid a native record warning")
			}
		})
	}
}

func TestTaskMembersOutputMDReadOnceAndInvalidation(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	meta := TaskMeta{ID: "output-once", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Attempts: 1, Created: at}
	task := writeTaskFixture(t, meta, "prompt")
	// First refresh: ended task without events.jsonl and without output.md -> caches outputReadStamp.
	member := &taskMember{readOnly: true}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if member.stamp == "" || member.outputReadStamp != member.stamp {
		t.Fatalf("expected outputReadStamp=%q, got %q", member.stamp, member.outputReadStamp)
	}
	if lastAssistant(member.agent) != "" {
		t.Fatalf("unexpected assistant entry: %+v", member.agent.Entries)
	}
	// Adding output.md without changing meta.json stamp must not trigger a re-read.
	outPath := filepath.Join(task, "output.md")
	if err := os.WriteFile(outPath, []byte("late output without meta change"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if lastAssistant(member.agent) != "" {
		t.Fatalf("output.md was re-read despite unchanged meta stamp: %+v", member.agent.Entries)
	}

	writeMetaAtomic := func(m TaskMeta) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		tmp := filepath.Join(task, "meta.json.tmp")
		if err := os.WriteFile(tmp, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(task, "meta.json")); err != nil {
			t.Fatal(err)
		}
	}

	// Updating meta.json invalidates stamp and triggers reading output.md.
	finished := at.Add(time.Minute)
	meta.Finished = &finished
	writeMetaAtomic(meta)
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistant(member.agent); got != "late output without meta change" {
		t.Fatalf("after meta change, assistant = %q", got)
	}

	// Generation change resets outputReadStamp and re-reads output.md for the new attempt.
	meta.Attempts = 2
	writeMetaAtomic(meta)
	if err := os.WriteFile(outPath, []byte("attempt 2 answer"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistant(member.agent); got != "attempt 2 answer" {
		t.Fatalf("after generation change, assistant = %q", got)
	}

	// Transient permission error on output.md must not cache outputReadStamp.
	if os.Geteuid() != 0 {
		meta.Attempts = 3
		writeMetaAtomic(meta)
		if err := os.Chmod(outPath, 0000); err != nil {
			t.Fatal(err)
		}
		if err := member.refresh(meta.ID, "lead"); err != nil {
			_ = os.Chmod(outPath, 0600)
			t.Fatal(err)
		}
		if member.outputReadStamp != "" {
			_ = os.Chmod(outPath, 0600)
			t.Fatalf("permission error cached outputReadStamp=%q", member.outputReadStamp)
		}
		if err := os.Chmod(outPath, 0600); err != nil {
			t.Fatal(err)
		}
		if err := member.refresh(meta.ID, "lead"); err != nil {
			t.Fatal(err)
		}
		if got := lastAssistant(member.agent); got != "attempt 2 answer" {
			t.Fatalf("did not recover after output.md became readable: %q", got)
		}
	}
}

func TestTaskMembersReadOnlyMissingMeta(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	// First read of a nonexistent readOnly task must return ErrNotExist without creating a lock file.
	member := &taskMember{readOnly: true}
	err := member.refresh("does-not-exist", "lead")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing task err = %v, want os.ErrNotExist", err)
	}
	tasksDir, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(tasksDir, "does-not-exist")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("readOnly missing task created task dir or lock: %v", statErr)
	}

	// Subsequent read after meta.json is deleted must also return ErrNotExist (not swallowed) and clear stamp.
	meta := TaskMeta{ID: "vanish-task", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: time.Now()}
	task := writeTaskFixture(t, meta, "prompt")
	ro := &taskMember{readOnly: true}
	if err := ro.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if ro.stamp == "" {
		t.Fatal("expected populated stamp after initial read")
	}
	if err := os.Remove(filepath.Join(task, "meta.json")); err != nil {
		t.Fatal(err)
	}
	if err := ro.refresh(meta.ID, "lead"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted meta.json err = %v, want os.ErrNotExist", err)
	}
	if ro.stamp != "" {
		t.Fatalf("expected cleared stamp after failed read, got %q", ro.stamp)
	}

	// Cancelled context on an ended non-readOnly task must still honor cancellation.
	meta2 := TaskMeta{ID: "cancel-ended", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta2, "prompt")
	rw := &taskMember{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rw.refreshContents(ctx, meta2.ID, "lead", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ended task err = %v, want context.Canceled", err)
	}
}

func TestTaskMembersClaudeNilLinksSubagent(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	meta := TaskMeta{ID: "nil-links-subagent", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: at}
	task := writeTaskFixture(t, meta, "prompt")
	// A Claude task event with tool_result carrying toolUseResult.agentId exercises
	// applyRecord's links[childID] = title branch with links == nil.
	toolCall := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"tu1","name":"Agent","input":{"description":"child work"}}]}}`+"\n", at.Format(time.RFC3339))
	toolResult := fmt.Sprintf(`{"type":"user","timestamp":%q,"toolUseResult":{"agentId":"sub-42","status":"completed"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"done"}]}}`+"\n", at.Add(time.Second).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(task, "events.jsonl"), []byte(toolCall+toolResult), 0600); err != nil {
		t.Fatal(err)
	}
	member := &taskMember{readOnly: true}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatalf("refresh with subagent tool_result and nil links failed: %v", err)
	}
}

func TestTaskMembersThinkingTelemetryZeroAlloc(t *testing.T) {
	valid := []byte(`{"type":"system","subtype":"thinking_tokens","estimated_tokens":123,"estimated_tokens_delta":45,"session_id":"01234567-89ab-cdef-0123-456789abcdef","uuid":"fedcba98-7654-3210-fedc-ba9876543210"}` + "\n")
	if !taskThinkingTelemetry(valid) {
		t.Fatal("valid thinking telemetry rejected")
	}
	for _, bad := range []string{
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":01,"estimated_tokens_delta":45,"session_id":"01234567-89ab-cdef-0123-456789abcdef","uuid":"fedcba98-7654-3210-fedc-ba9876543210"}` + "\n",
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":123,"estimated_tokens_delta":45,"session_id":"01234567-89ab-cdef-0123-456789abcde","uuid":"fedcba98-7654-3210-fedc-ba9876543210"}` + "\n",
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":123,"estimated_tokens_delta":45,"session_id":"01234567-89ab-cdef-0123-456789abcdef","uuid":"fedcba98-7654-3210-fedc-ba9876543210","extra":1}` + "\n",
	} {
		if taskThinkingTelemetry([]byte(bad)) {
			t.Fatalf("invalid thinking telemetry accepted: %s", bad)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = taskThinkingTelemetry(valid) }); allocs != 0 {
		t.Fatalf("taskThinkingTelemetry allocs = %v, want 0", allocs)
	}
	// hasEntry skips Clean/ClipMasked when no entry has the requested role.
	a := model.Agent{Entries: []model.Entry{{Role: "assistant", Text: "hello"}}}
	if hasEntry(a, "error", "boom") {
		t.Fatal("hasEntry matched wrong role")
	}
	a.Entries = append(a.Entries, model.Entry{Role: "error", Text: "boom"})
	if !hasEntry(a, "error", "boom") {
		t.Fatal("hasEntry missed matching role")
	}
}

func TestTaskMemberRetryGenerationRolloverResetsPerAttemptStateAndLoopAlerts(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			now := time.Now().UTC().Truncate(time.Second)
			taskID := "rollover-" + engine
			meta := TaskMeta{
				ID:          taskID,
				Name:        "worker",
				CLI:         engine,
				Engine:      engine,
				Autonomy:    AutonomyFull,
				Workdir:     dir,
				Status:      TaskRunning,
				Attempts:    0,
				Created:     now.Add(-time.Minute),
				Started:     &now,
				RunnerPID:   os.Getpid(),
				RunnerStart: ProcessStart(os.Getpid()),
			}
			taskDir := writeTaskFixture(t, meta, "fix build")
			eventsPath := filepath.Join(taskDir, "events.jsonl")

			writeAttemptEvents := func(count int, startSec int) {
				t.Helper()
				var lines []string
				for i := 0; i < count; i++ {
					at := now.Add(time.Duration(startSec+i) * time.Second).Format(time.RFC3339Nano)
					id := fmt.Sprintf("call_%d_%d", startSec, i)
					if engine == "claude" {
						lines = append(lines,
							fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"role":"assistant","model":"claude-opus-4","usage":{"input_tokens":500,"output_tokens":100},"content":[{"type":"tool_use","id":%q,"name":"Bash","input":{"command":"go test ./x"}}]}}`, at, id),
							fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"is_error":true,"content":"Exit code 1\nFAIL\tx"}]}}`, at, id),
						)
					} else {
						lines = append(lines,
							fmt.Sprintf(`{"type":"item.started","item":{"id":%q,"type":"command_execution","command":"/bin/bash -lc 'go test ./x'","aggregated_output":"","exit_code":null,"status":"in_progress"}}`, id),
							fmt.Sprintf(`{"type":"item.completed","item":{"id":%q,"type":"command_execution","command":"/bin/bash -lc 'go test ./x'","aggregated_output":"FAIL","exit_code":1,"status":"failed"}}`, id),
						)
					}
				}
				if err := os.WriteFile(eventsPath, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			// Attempt 0: 5 failing commands (one short of the 6-failure loop threshold)
			// plus extra per-attempt fields that previously leaked across retries.
			writeAttemptEvents(5, 0)

			var agents TaskAgents
			if st, err := agents.Stuck(taskID); err != nil || st != nil {
				t.Fatalf("attempt 0 with 5 failures: stuck=%+v err=%v, want nil", st, err)
			}

			// Seed remaining per-attempt fields on the cached member to verify full wipe.
			agents.mu.Lock()
			member := agents.known[taskID]
			member.agent.Usage.Context = 42000
			member.agent.Usage.Compactions = 4
			member.agent.WebSearch = model.SearchStats{Known: 3, Empty: 1}
			member.agent.EphemeralEnvs = []model.EphemeralEnv{{ID: "99001", Deployed: true}}
			member.agent.EphemeralDeployed = true
			member.agent.Upstream = true
			member.agent.Quota = true
			member.agent.QuotaResetsAt = now.Add(time.Hour)
			member.agent.FailKind = "invalid"
			member.agent.FailNote = "400 invalid"
			member.agent.Plan = &model.Plan{Total: 2, Done: 1}
			member.agent.Reply = "stale reply"
			member.agent.ReplyAt = now
			member.agent.ActivityAt = now
			member.agent.Seen = now
			agents.mu.Unlock()

			// Roll over attempt 0 -> 1 with a fresh events.jsonl containing 1 failure.
			// If attempt 0's 5 failures leaked, 5+1=6 would trigger a false Stuck loop alert!
			meta.Attempts = 1
			meta.Status = TaskRunning
			raw, err := json.Marshal(meta)
			if err != nil {
				t.Fatal(err)
			}
			tmp := filepath.Join(taskDir, "meta.json.tmp")
			if err := os.WriteFile(tmp, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, filepath.Join(taskDir, "meta.json")); err != nil {
				t.Fatal(err)
			}
			writeAttemptEvents(1, 30)

			if st, err := agents.Stuck(taskID); err != nil || st != nil {
				t.Fatalf("attempt 1 triggered false stuck loop from prior attempt: stuck=%+v err=%v", st, err)
			}

			agents.mu.Lock()
			got := agents.known[taskID].agent.Clone()
			agents.mu.Unlock()
			if len(got.Results) != 1 {
				t.Fatalf("attempt 1 Results len = %d, want 1 (prior attempt leaked)", len(got.Results))
			}
			wantContext := 0
			if engine == "claude" {
				wantContext = 500
			}
			if got.Usage.Context != wantContext || got.Usage.Compactions != 0 || got.WebSearch.Known != 0 || got.WebSearch.Empty != 0 || len(got.EphemeralEnvs) != 0 || got.EphemeralDeployed {
				t.Fatalf("per-attempt usage/websearch/ephemeral leaked: %+v", got)
			}
			if got.Upstream || got.Quota || !got.QuotaResetsAt.IsZero() || got.FailKind != "" || got.FailNote != "" || got.Plan != nil || got.Reply != "" || !got.ReplyAt.IsZero() {
				t.Fatalf("per-attempt failure/plan/reply leaked: upstream=%v quota=%v fail=%q plan=%+v reply=%q", got.Upstream, got.Quota, got.FailKind, got.Plan, got.Reply)
			}
			if got.Task != "fix build" || got.ID != TaskMemberID(taskID) {
				t.Fatalf("task-level identity fields lost on rollover: ID=%q Task=%q", got.ID, got.Task)
			}

			// Verify !detail poll on rollover 1 -> 2 resets cached per-attempt state immediately
			// without advancing generation so a later detail=true poll parses attempt 2 from byte 0.
			meta.Attempts = 2
			raw2, _ := json.Marshal(meta)
			tmp2 := filepath.Join(taskDir, "meta.json.tmp2")
			if err := os.WriteFile(tmp2, raw2, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp2, filepath.Join(taskDir, "meta.json")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(eventsPath); err != nil {
				t.Fatal(err)
			}

			agents.mu.Lock()
			m2 := agents.known[taskID]
			agents.mu.Unlock()
			if err := m2.refreshContents(context.Background(), taskID, "lead", false); err != nil {
				t.Fatalf("!detail rollover refresh failed: %v", err)
			}
			if len(m2.agent.Results) != 0 || m2.agent.LastCheck != nil || len(m2.agent.Commands) != 0 {
				t.Fatalf("!detail rollover leaked prior-attempt fields: results=%+v lastCheck=%+v cmds=%+v", m2.agent.Results, m2.agent.LastCheck, m2.agent.Commands)
			}
			if m2.events != nil || m2.claude != nil || m2.generation != 1 {
				t.Fatalf("!detail rollover state unexpected: events=%v claude=%v generation=%d (want nil, nil, 1)", m2.events, m2.claude, m2.generation)
			}
			writeAttemptEvents(1, 60)
			if err := m2.refreshContents(context.Background(), taskID, "lead", true); err != nil {
				t.Fatalf("detail=true after !detail rollover failed: %v", err)
			}
			if m2.generation != 2 || len(m2.agent.Results) != 1 {
				t.Fatalf("after detail=true on attempt 2: generation=%d results=%d", m2.generation, len(m2.agent.Results))
			}

			// Verify !detail-only member (events == nil) whose prior attempt recorded a
			// meta.Error entry clears that stale error entry when Attempts rolls over.
			errTaskID := "rollover-nodetail-" + engine
			finished := now.Add(time.Second)
			errMeta := TaskMeta{
				ID:          errTaskID,
				Name:        "worker-nd",
				CLI:         engine,
				Engine:      engine,
				Autonomy:    AutonomyFull,
				Workdir:     dir,
				Status:      TaskFailed,
				Error:       "attempt 0 exploded",
				Attempts:    0,
				Created:     now.Add(-time.Minute),
				Started:     &now,
				Finished:    &finished,
				RunnerPID:   os.Getpid(),
				RunnerStart: ProcessStart(os.Getpid()),
			}
			errTaskDir := writeTaskFixture(t, errMeta, "fix nodetail")
			nd := &taskMember{}
			if err := nd.refreshContents(context.Background(), errTaskID, "lead", false); err != nil {
				t.Fatalf("!detail initial failed refresh: %v", err)
			}
			if nd.events != nil || !hasEntry(nd.agent, "error", "attempt 0 exploded") {
				t.Fatalf("expected events==nil and recorded error entry, got events=%v entries=%+v", nd.events, nd.agent.Entries)
			}
			errMeta.Attempts = 1
			errMeta.Status = TaskRunning
			errMeta.Error = ""
			errMeta.Finished = nil
			rawND, _ := json.Marshal(errMeta)
			tmpND := filepath.Join(errTaskDir, "meta.json.tmp")
			if err := os.WriteFile(tmpND, rawND, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmpND, filepath.Join(errTaskDir, "meta.json")); err != nil {
				t.Fatal(err)
			}
			if err := nd.refreshContents(context.Background(), errTaskID, "lead", false); err != nil {
				t.Fatalf("!detail retry refresh: %v", err)
			}
			if len(nd.agent.Entries) != 0 || nd.agent.Status != model.Active {
				t.Fatalf("!detail rollover with events==nil leaked prior error entry: status=%v entries=%+v", nd.agent.Status, nd.agent.Entries)
			}
		})
	}
}

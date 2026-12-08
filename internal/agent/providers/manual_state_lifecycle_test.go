package providers

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
)

type manualBarrierReader struct {
	ctx     context.Context
	file    *os.File
	release <-chan struct{}
	started chan<- string
	once    sync.Once
}

func (r *manualBarrierReader) Read(p []byte) (int, error) {
	r.once.Do(func() { r.started <- r.file.Name() })
	select {
	case <-r.release:
		return r.file.Read(p)
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	}
}

func TestManualTailsBoundInFlight(t *testing.T) {
	dir := t.TempDir()
	release := make(chan struct{})
	started := make(chan string, maxManualTails+16)
	var tails ManualTails
	tails.reader = func(ctx context.Context, f *os.File) io.Reader {
		return &manualBarrierReader{ctx: ctx, file: f, release: release, started: started}
	}
	// Always release, then join actual parser workers, including on Fatal.
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer func() { unblock(); tails.Close() }()
	var list []ManualSession
	for i := 0; i < maxManualTails+2; i++ {
		id := fmt.Sprintf("s%d", i)
		path := filepath.Join(dir, id+".jsonl")
		writeLines(t, path, codexMeta(id, "", ""))
		list = append(list, ManualSession{Engine: "codex", ID: id, Transcript: path})
	}
	for _, s := range list {
		tails.Snapshot(s)
	}
	seen := map[string]int{}
	for i := 0; i < maxManualTails; i++ {
		select {
		case path := <-started:
			seen[path]++
		case <-time.After(3 * time.Second):
			t.Fatal("admitted parser never reached real record reader")
		}
	}
	tails.mu.Lock()
	for _, tail := range tails.tails {
		tail.used = time.Now().Add(-2 * manualTailIdle)
	}
	tails.mu.Unlock()
	for round := 0; round < 3; round++ {
		for _, s := range list {
			tails.Snapshot(s)
		}
	}
	select {
	case path := <-started:
		t.Fatalf("in-flight limit escaped through loading eviction: extra reader %s, already started=%d", filepath.Base(path), len(seen))
	case <-time.After(100 * time.Millisecond):
	}
	for path, n := range seen {
		if n != 1 {
			t.Errorf("same path started %d readers: %s", n, path)
		}
	}
	unblock()
	tails.workers.Wait()
	// Deferred paths must progress after real readers finish, without a queue.
	for _, s := range list[maxManualTails:] {
		snap := waitManual(t, &tails, s)
		if len(snap.Agents) != 1 || snap.Agents[0].ID != s.ID {
			t.Fatalf("deferred path did not progress: %+v", snap)
		}
	}
}

// A cancellation-aware reader still holds its final return behind a barrier:
// Close must join that return, not just set a cancelled flag.
type manualCloseReader struct {
	ctx                context.Context
	file               *os.File
	started, cancelled chan struct{}
	release            <-chan struct{}
	once               sync.Once
}

func (r *manualCloseReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.ctx.Done()
	close(r.cancelled)
	<-r.release
	return 0, r.ctx.Err()
}

func TestManualTailsCloseAndIdentity(t *testing.T) {
	for _, changeID := range []bool{false, true} {
		t.Run(fmt.Sprintf("changeID=%v", changeID), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "s.jsonl")
			writeLines(t, path, codexMeta("old", "", ""))
			started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var unblock sync.Once
			releaseAll := func() { unblock.Do(func() { close(release) }) }
			var other ManualTails
			defer other.Close()
			otherPath := filepath.Join(dir, "independent.jsonl")
			writeLines(t, otherPath, codexMeta("independent", "", ""))
			independent := ManualSession{Engine: "codex", ID: "independent", Transcript: otherPath}
			waitManual(t, &other, independent)
			var tails ManualTails
			tails.reader = func(ctx context.Context, f *os.File) io.Reader {
				return &manualCloseReader{ctx: ctx, file: f, started: started, cancelled: cancelled, release: release}
			}
			defer func() { releaseAll(); tails.Close(); tails.workers.Wait() }()
			old := ManualSession{Engine: "codex", ID: "old", Transcript: path}
			tails.Snapshot(old)
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("parser not at reader")
			}
			joined := make(chan struct{})
			next := old
			next.ID = "new"
			if changeID {
				tails.Snapshot(next)
			} else {
				go func() { tails.Close(); close(joined) }()
			}
			select {
			case <-cancelled:
			case <-time.After(3 * time.Second):
				t.Fatal("parser context not cancelled")
			}
			// No new reader or session may replace the still-exiting old parser.
			if _, ok := tails.Snapshot(next); ok {
				t.Error("returned new identity before old parser exit")
			}
			if snap, ready := other.Snapshot(independent); !ready || snap.Agents[0].ID != "independent" {
				t.Error("closing owner affected independent parser")
			}
			if !changeID {
				select {
				case <-joined:
					t.Error("Close returned before real reader exited")
				default:
				}
			}
			releaseAll()
			if changeID {
				tails.workers.Wait()
				tails.reader = nil
				writeLines(t, path, codexMeta("new", "", ""), call("q", "request_user_input", object{"questions": []any{object{"question": "new question"}}}, 1))
				snap := waitManual(t, &tails, next)
				if len(snap.Agents) != 1 || snap.Agents[0].ID != "new" || snap.Agents[0].Ask == nil {
					t.Fatalf("new identity was not parsed: %+v", snap)
				}
			} else {
				select {
				case <-joined:
				case <-time.After(3 * time.Second):
					t.Fatal("Close did not join parser")
				}
				if _, ok := tails.Snapshot(old); ok {
					t.Error("closed owner admitted read")
				}
			}
			waitManual(t, &other, independent)
		})
	}
}

func TestManualTailsFailedReadAndCloseStart(t *testing.T) {
	var tails ManualTails
	defer tails.Close()
	// A failed real open still joins and permits later records to be read.
	path := filepath.Join(t.TempDir(), "missing.jsonl")
	s := ManualSession{Engine: "codex", ID: "s", Transcript: path}
	tails.Snapshot(s)
	tails.workers.Wait()
	writeLines(t, path, codexMeta("s", "", ""))
	waitManual(t, &tails, s)
	start := make(chan struct{})
	var calls sync.WaitGroup
	for i := 0; i < 32; i++ {
		calls.Add(1)
		go func() { defer calls.Done(); <-start; tails.Snapshot(s) }()
	}
	closed := make(chan struct{})
	go func() { <-start; tails.Close(); close(closed) }()
	close(start)
	calls.Wait()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("close/start did not join")
	}
	if _, ok := tails.Snapshot(s); ok {
		t.Fatal("read admitted after Close")
	}
}

func TestManualTailsColdWarmupSurvivesTransientCallerCancel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cold.jsonl")
	writeLines(t, path, codexMeta("cold-1", "", ""), call("q1", "request_user_input", object{"questions": []any{object{"question": "proceed?"}}}, 1))

	started := make(chan string, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	var tails ManualTails
	tails.reader = func(ctx context.Context, f *os.File) io.Reader {
		return &manualBarrierReader{ctx: ctx, file: f, release: release, started: started}
	}
	defer func() { unblock(); tails.Close() }()

	ms := ManualSession{Engine: "codex", ID: "cold-1", Transcript: path}
	reqCtx, reqCancel := context.WithCancel(context.Background())
	if _, ready := tails.SnapshotContext(reqCtx, ms); ready {
		t.Fatal("cold SnapshotContext must not return ready synchronously")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("cold background reader never started")
	}
	// Simulate HTTP handler returning 200 OK and immediately canceling r.Context().
	reqCancel()
	time.Sleep(20 * time.Millisecond)

	// Release the reader: background warmup must complete instead of aborting.
	unblock()
	tails.workers.Wait()

	snap, ready := tails.SnapshotContext(context.Background(), ms)
	if !ready || len(snap.Agents) != 1 || snap.Agents[0].ID != "cold-1" || snap.Agents[0].Ask == nil || snap.Agents[0].Ask.Text != "proceed?" {
		t.Fatalf("cold warmup did not survive transient caller cancel: ready=%v snap=%+v", ready, snap)
	}

	// Already-canceled caller context is still rejected at admission for a brand-new cold path.
	path2 := filepath.Join(dir, "cold2.jsonl")
	writeLines(t, path2, codexMeta("cold-2", "", ""))
	if _, ready := tails.SnapshotContext(reqCtx, ManualSession{Engine: "codex", ID: "cold-2", Transcript: path2}); ready {
		t.Fatal("already-canceled context must not be admitted")
	}
}

func TestManualTailsWarmCallerCancelPreservesStateAndSurfacesProgress(t *testing.T) {
	ts := func(sec int) string { return time.Date(2026, 11, 6, 8, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	t.Run("claude", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "s.jsonl")
		subDir := filepath.Join(dir, "s", "subagents")
		subPath := filepath.Join(subDir, "agent-sub1.jsonl")
		writeLines(t, path,
			claudePrompt(ts(0), "initial prompt"),
			claudeAssistant(ts(1), "end_turn", object{"type": "text", "text": "initial reply"}),
		)

		var tails ManualTails
		defer tails.Close()
		ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
		snap1 := waitManual(t, &tails, ms)
		if len(snap1.Agents) != 1 || snap1.Agents[0].Status != model.Done {
			t.Fatalf("warm snap1 = %+v", snap1.Agents)
		}

		// Append new turn to main AND create a subagent. Let main read advance offset,
		// then block on subagent read and cancel the transient caller context.
		appendFile(t, path, jsonLine(t, claudePrompt(ts(10), "second prompt")))
		appendFile(t, subPath, jsonLine(t, object{
			"type": "user", "isSidechain": true, "agentId": "sub1", "timestamp": ts(11), "uuid": "su1",
			"message": object{"role": "user", "content": "sub work"},
		}))

		blocked := make(chan string, 4)
		release := make(chan struct{})
		defer close(release)
		tails.reader = func(ctx context.Context, f *os.File) io.Reader {
			if filepath.Base(f.Name()) == "agent-sub1.jsonl" {
				return &manualBarrierReader{ctx: ctx, file: f, release: release, started: blocked}
			}
			return f
		}

		reqCtx, reqCancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() {
			_, ok := tails.SnapshotContext(reqCtx, ms)
			done <- ok
		}()
		select {
		case <-blocked:
		case <-time.After(3 * time.Second):
			t.Fatal("subagent read never reached barrier")
		}
		reqCancel()
		if ok := <-done; ok {
			t.Fatal("canceled warm SnapshotContext returned ok=true")
		}

		key := ms.Engine + "\x00" + ms.Transcript
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		tails.mu.Lock()
		tail := tails.tails[key]
		ready, dirty := tail.ready, tail.dirty
		hasParser := tail.claude != nil
		var mainOffset int64
		if tail.claude != nil {
			mainOffset = tail.claude.main.jsonl.offset
		}
		tails.mu.Unlock()
		if !ready || !dirty || !hasParser || mainOffset != info.Size() {
			t.Fatalf("warm cancel did not preserve parser state: ready=%v dirty=%v hasParser=%v offset=%d want=%d", ready, dirty, hasParser, mainOffset, info.Size())
		}

		// Clear test reader (also verifies stale sub.file.jsonl.reader is cleared on next read).
		tails.reader = nil
		// Without writing any further bytes, next warm poll must surface BOTH the
		// pre-cancel main turn (Active) and the subagent via dirty -> forceSnap.
		snap2, ok := tails.SnapshotContext(context.Background(), ms)
		if !ok {
			t.Fatal("recovery warm SnapshotContext returned ok=false")
		}
		if snap2.Agents[0].Status != model.Active {
			t.Fatalf("pre-cancel main progress lost: lead status = %v, want Active", snap2.Agents[0].Status)
		}
		if agentOf(snap2, "sub1") == nil {
			t.Fatalf("subagent missing after recovery: %+v", snap2.Agents)
		}
		tails.mu.Lock()
		stillDirty := tails.tails[key].dirty
		tails.mu.Unlock()
		if stillDirty {
			t.Fatal("dirty flag was not cleared after successful recovery commit")
		}
	})

	t.Run("codex", func(t *testing.T) {
		dir := t.TempDir()
		rootID := "019b0000-0000-7000-8000-000000000101"
		childID := "019b0000-0000-7000-8000-000000000102"
		rootPath := filepath.Join(dir, "rollout-"+rootID+".jsonl")
		childPath := filepath.Join(dir, "rollout-"+childID+".jsonl")
		writeLines(t, rootPath,
			codexMeta(rootID, "", ""),
			native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
			native("event_msg", object{"type": "task_complete"}, 2),
		)

		var tails ManualTails
		defer tails.Close()
		ms := ManualSession{Engine: "codex", ID: rootID, Transcript: rootPath}
		snap1 := waitManual(t, &tails, ms)
		if len(snap1.Agents) != 1 || snap1.Agents[0].Status != model.Done {
			t.Fatalf("warm codex snap1 = %+v", snap1.Agents)
		}

		// Append new turn + subagent spawn to root, and create child rollout.
		appendFile(t, rootPath,
			jsonLine(t, native("event_msg", object{"type": "task_started", "turn_id": "t2"}, 10))+
				jsonLine(t, native("event_msg", object{"type": "item_completed", "item": object{
					"type": "SubAgentActivity", "id": "sa1", "kind": "started",
					"agent_thread_id": childID, "agent_path": "/root/helper",
				}}, 11)))
		writeLines(t, childPath,
			codexMeta(childID, rootID, ""),
			native("event_msg", object{"type": "task_started", "turn_id": "ct1"}, 12),
		)

		blocked := make(chan string, 4)
		release := make(chan struct{})
		defer close(release)
		tails.reader = func(ctx context.Context, f *os.File) io.Reader {
			if f.Name() == childPath {
				return &manualBarrierReader{ctx: ctx, file: f, release: release, started: blocked}
			}
			return f
		}

		reqCtx, reqCancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() {
			_, ok := tails.SnapshotContext(reqCtx, ms)
			done <- ok
		}()
		select {
		case <-blocked:
		case <-time.After(3 * time.Second):
			t.Fatal("codex child read never reached barrier")
		}
		reqCancel()
		if ok := <-done; ok {
			t.Fatal("canceled warm codex SnapshotContext returned ok=true")
		}

		key := ms.Engine + "\x00" + ms.Transcript
		info, err := os.Stat(rootPath)
		if err != nil {
			t.Fatal(err)
		}
		tails.mu.Lock()
		tail := tails.tails[key]
		ready, dirty := tail.ready, tail.dirty
		hasCodex := tail.codex != nil
		var rootOffset int64
		if tail.codex != nil && tail.codex.files[rootID] != nil {
			rootOffset = tail.codex.files[rootID].jsonl.offset
		}
		tails.mu.Unlock()
		if !ready || !dirty || !hasCodex || rootOffset != info.Size() {
			t.Fatalf("warm codex cancel did not preserve parser state: ready=%v dirty=%v hasCodex=%v offset=%d want=%d", ready, dirty, hasCodex, rootOffset, info.Size())
		}

		tails.reader = nil
		snap2, ok := tails.SnapshotContext(context.Background(), ms)
		if !ok {
			t.Fatal("codex recovery SnapshotContext returned ok=false")
		}
		if snap2.Agents[0].Status != model.Active {
			t.Fatalf("pre-cancel codex root progress lost: status=%v want Active", snap2.Agents[0].Status)
		}
		child := agentOf(snap2, childID)
		if child == nil || child.Status != model.Active {
			t.Fatalf("codex child missing or unread after recovery: %+v", child)
		}
	})
}

func TestManualTailsWarmCancelAfterTruncationWipesCleanly(t *testing.T) {
	ts := func(sec int) string { return time.Date(2026, 11, 6, 9, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "trunc.jsonl")
			id := "trunc-" + engine
			if engine == "claude" {
				writeLines(t, path,
					claudePrompt(ts(0), strings.Repeat("long-initial-prompt-", 30)),
					claudeAssistant(ts(1), "end_turn", object{"type": "text", "text": "done"}),
				)
			} else {
				writeLines(t, path,
					codexMeta(id, "", ""),
					native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
					native("response_item", object{"type": "message", "id": "m1", "role": "assistant", "content": []any{object{"type": "output_text", "text": strings.Repeat("long-reply-", 30)}}}, 2),
					native("event_msg", object{"type": "task_complete"}, 3),
				)
			}

			var tails ManualTails
			defer tails.Close()
			ms := ManualSession{Engine: engine, ID: id, Transcript: path}
			waitManual(t, &tails, ms)

			// Truncate file to a shorter replacement so errTruncated triggers reset=true.
			if engine == "claude" {
				writeLines(t, path, claudePrompt(ts(5), "short"))
			} else {
				writeLines(t, path, codexMeta(id, "", ""), native("event_msg", object{"type": "task_started", "turn_id": "t2"}, 5))
			}

			blocked := make(chan string, 4)
			release := make(chan struct{})
			defer close(release)
			tails.reader = func(ctx context.Context, f *os.File) io.Reader {
				return &manualBarrierReader{ctx: ctx, file: f, release: release, started: blocked}
			}

			reqCtx, reqCancel := context.WithCancel(context.Background())
			done := make(chan bool, 1)
			go func() {
				_, ok := tails.SnapshotContext(reqCtx, ms)
				done <- ok
			}()
			select {
			case <-blocked:
			case <-time.After(3 * time.Second):
				t.Fatal("post-truncation reread never reached barrier")
			}
			reqCancel()
			if ok := <-done; ok {
				t.Fatal("canceled post-truncation SnapshotContext returned ok=true")
			}

			key := ms.Engine + "\x00" + ms.Transcript
			tails.mu.Lock()
			tail := tails.tails[key]
			wiped := !tail.ready && !tail.dirty && tail.claude == nil && tail.codex == nil
			tails.mu.Unlock()
			if !wiped {
				t.Fatalf("errTruncated + cancel did not wipe cleanly: ready=%v dirty=%v claude=%v codex=%v", tail.ready, tail.dirty, tail.claude != nil, tail.codex != nil)
			}

			// Recovery must cold-read the truncated file cleanly from byte 0.
			tails.reader = nil
			snap := waitManual(t, &tails, ms)
			if len(snap.Agents) != 1 || snap.Agents[0].Status != model.Active {
				t.Fatalf("post-wipe recovery snap = %+v, want Active", snap.Agents)
			}
		})
	}
}

func TestManualTailsWorkflowCancelOnLastAgentDoesNotLatchSettled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	runID := "wf_cancel_last"
	wfDir := filepath.Join(session, "subagents", "workflows", runID)
	summaryPath := filepath.Join(session, "workflows", runID+".json")
	ts := func(sec int) string { return time.Date(2026, 11, 6, 10, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	writeLines(t, path,
		claudePrompt(ts(0), "launch workflow"),
		claudeAssistant(ts(1), "tool_use", object{"type": "tool_use", "id": "wf1", "name": "Workflow", "input": object{"script": testWorkflowScript}}),
		claudeRec("user", ts(2), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "wf1", "content": "launched"},
		}}, object{"toolUseResult": object{"taskId": "tw1", "runId": runID}}),
		claudeAssistant(ts(3), "end_turn", object{"type": "text", "text": "dispatched"}),
	)
	appendFile(t, filepath.Join(wfDir, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+
			`{"type":"started","key":"v2:k1","agentId":"wfa1","label":"facts:a1","phase":"Facts"}`+"\n")
	appendFile(t, filepath.Join(wfDir, "agent-wfa1.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "wfa1", "timestamp": ts(4), "uuid": "wu1", "message": object{"role": "user", "content": "a1"}}))

	var tails ManualTails
	defer tails.Close()
	ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	initial := waitManual(t, &tails, ms)
	if len(initial.Workflows) != 1 || initial.Workflows[0].Status != model.WorkflowRunning {
		t.Fatalf("initial workflow = %+v", initial.Workflows)
	}

	// Now workflow adds a second (last) agent wfa2 and writes a terminal completed summary.
	appendFile(t, filepath.Join(wfDir, "journal.jsonl"),
		`{"type":"started","key":"v2:k2","agentId":"wfa2","label":"facts:a2","phase":"Facts"}`+"\n")
	appendFile(t, filepath.Join(wfDir, "agent-wfa2.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "wfa2", "timestamp": ts(10), "uuid": "wu2", "message": object{"role": "user", "content": "a2"}})+
			jsonLine(t, object{"type": "assistant", "isSidechain": true, "agentId": "wfa2", "timestamp": ts(11), "uuid": "wa2", "message": object{"role": "assistant", "stop_reason": "end_turn", "content": []any{object{"type": "text", "text": "wfa2 final answer"}}}}))
	if err := os.MkdirAll(filepath.Dir(summaryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	startMs := time.Date(2026, 11, 6, 10, 0, 1, 0, time.UTC).UnixMilli()
	summaryJSON := fmt.Sprintf(`{"status":"completed","taskId":"tw1","startTime":%d,"timestamp":%q}`, startMs, ts(15))
	if err := os.WriteFile(summaryPath, []byte(summaryJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Bump wfDir mtime so dirChanged is guaranteed even on coarse clocks.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(wfDir, future, future)

	blocked := make(chan string, 4)
	release := make(chan struct{})
	defer close(release)
	tails.reader = func(ctx context.Context, f *os.File) io.Reader {
		if filepath.Base(f.Name()) == "agent-wfa2.jsonl" {
			return &manualBarrierReader{ctx: ctx, file: f, release: release, started: blocked}
		}
		return f
	}

	reqCtx, reqCancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() {
		_, ok := tails.SnapshotContext(reqCtx, ms)
		done <- ok
	}()
	select {
	case <-blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("last workflow agent wfa2 never reached barrier")
	}
	reqCancel()
	if ok := <-done; ok {
		t.Fatal("canceled workflow read returned ok=true")
	}

	key := ms.Engine + "\x00" + ms.Transcript
	tails.mu.Lock()
	tail := tails.tails[key]
	run := tail.claude.runs[runID]
	settledAfterCancel := run != nil && run.settled
	readyAfterCancel := tail.ready
	dirtyAfterCancel := tail.dirty
	tails.mu.Unlock()
	if !readyAfterCancel || !dirtyAfterCancel {
		t.Fatalf("warm workflow cancel lost tail state: ready=%v dirty=%v", readyAfterCancel, dirtyAfterCancel)
	}
	if settledAfterCancel {
		t.Fatal("workflow r.settled latched true despite cancel on last agent wfa2")
	}

	// Next warm poll without any further disk changes must read wfa2 and settle cleanly.
	tails.reader = nil
	snap, ok := tails.SnapshotContext(context.Background(), ms)
	if !ok {
		t.Fatal("recovery workflow SnapshotContext returned ok=false")
	}
	a2 := agentOf(snap, "wfa2")
	if a2 == nil || a2.Reply != "wfa2 final answer" {
		t.Fatalf("wfa2 was not read after recovery: %+v", a2)
	}
	tails.mu.Lock()
	settledNow := tails.tails[key].claude.runs[runID].settled
	tails.mu.Unlock()
	if !settledNow {
		t.Fatal("workflow did not settle after completing wfa2")
	}
}

func TestManualTailsWarmCancelOnCloseAndIdentityStillWipes(t *testing.T) {
	for _, mode := range []string{"close", "identity"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "warm.jsonl")
			writeLines(t, path, codexMeta("old", "", ""), native("event_msg", object{"type": "task_complete"}, 1))

			var tails ManualTails
			defer tails.Close()
			old := ManualSession{Engine: "codex", ID: "old", Transcript: path}
			waitManual(t, &tails, old)

			// Trigger a warm incremental read that blocks inside the reader.
			appendFile(t, path, jsonLine(t, native("event_msg", object{"type": "task_started", "turn_id": "t2"}, 2)))
			started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var unblock sync.Once
			releaseAll := func() { unblock.Do(func() { close(release) }) }
			defer releaseAll()
			tails.reader = func(ctx context.Context, f *os.File) io.Reader {
				return &manualCloseReader{ctx: ctx, file: f, started: started, cancelled: cancelled, release: release}
			}

			readDone := make(chan bool, 1)
			go func() {
				_, ok := tails.SnapshotContext(context.Background(), old)
				readDone <- ok
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("warm read never reached reader")
			}

			var closeDone chan struct{}
			if mode == "identity" {
				next := old
				next.ID = "new"
				if _, ok := tails.SnapshotContext(context.Background(), next); ok {
					t.Fatal("identity replacement returned ok while old warm read still loading")
				}
			} else {
				closeDone = make(chan struct{})
				go func() { tails.Close(); close(closeDone) }()
			}
			select {
			case <-cancelled:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s did not cancel warm reader", mode)
			}
			releaseAll()
			if ok := <-readDone; ok {
				t.Fatalf("%s canceled warm read returned ok=true", mode)
			}
			if closeDone != nil {
				select {
				case <-closeDone:
				case <-time.After(3 * time.Second):
					t.Fatal("Close did not join warm reader")
				}
			}

			key := old.Engine + "\x00" + old.Transcript
			tails.mu.Lock()
			tail := tails.tails[key]
			wiped := tail == nil || (!tail.ready && !tail.dirty && tail.codex == nil)
			tails.mu.Unlock()
			if !wiped {
				t.Fatalf("%s did not wipe warm tail: ready=%v dirty=%v codex=%v", mode, tail.ready, tail.dirty, tail.codex != nil)
			}
		})
	}
}

func TestManualTailsIdleRetention24h(t *testing.T) {
	dir := t.TempDir()
	pKeep := filepath.Join(dir, "keep.jsonl")
	pOld := filepath.Join(dir, "old.jsonl")
	pTrigger := filepath.Join(dir, "trigger.jsonl")
	writeLines(t, pKeep, codexMeta("keep", "", ""))
	writeLines(t, pOld, codexMeta("old", "", ""))
	writeLines(t, pTrigger, codexMeta("trigger", "", ""))

	var tails ManualTails
	defer tails.Close()
	sKeep := ManualSession{Engine: "codex", ID: "keep", Transcript: pKeep}
	sOld := ManualSession{Engine: "codex", ID: "old", Transcript: pOld}
	sTrigger := ManualSession{Engine: "codex", ID: "trigger", Transcript: pTrigger}
	waitManual(t, &tails, sKeep)
	waitManual(t, &tails, sOld)

	kKeep := sKeep.Engine + "\x00" + sKeep.Transcript
	kOld := sOld.Engine + "\x00" + sOld.Transcript
	tails.mu.Lock()
	tails.tails[kKeep].used = time.Now().Add(-30 * time.Minute)
	tails.tails[kOld].used = time.Now().Add(-manualTailIdle - time.Minute)
	tails.mu.Unlock()

	waitManual(t, &tails, sTrigger)

	tails.mu.Lock()
	_, keepExists := tails.tails[kKeep]
	_, oldExists := tails.tails[kOld]
	tails.mu.Unlock()
	if !keepExists {
		t.Fatal("manual tail idle for 30m was evicted early under 24h manualTailIdle")
	}
	if oldExists {
		t.Fatal("manual tail idle past 24h was not evicted")
	}
}

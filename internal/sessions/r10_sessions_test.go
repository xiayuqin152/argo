package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/procid"
)

func TestLiveExternalCodexWithSubagentProjectsBusyWaitingIdle(t *testing.T) {
	ix, home, _ := newIndex(t)
	codexHome := filepath.Join(home, ".codex")
	dayDir := filepath.Join(codexHome, "sessions", "2026", "11", "15")
	if err := os.MkdirAll(dayDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rootID := "019c0000-0000-7000-8000-000000000001"
	childID := "019c0000-0000-7000-8000-000000000002"
	rootPath := filepath.Join(dayDir, "rollout-2026-11-15T10-00-00-"+rootID+".jsonl")
	childPath := filepath.Join(dayDir, "rollout-2026-11-15T10-00-05-"+childID+".jsonl")

	base := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	ts := func(sec int) string { return base.Add(time.Duration(sec) * time.Second).Format(time.RFC3339) }
	line := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}

	// Lead finishes its turn (Done/idle), while child subagent is actively working -> status must be "busy".
	writeFile(t, rootPath,
		line(map[string]any{"type": "session_meta", "timestamp": ts(0), "payload": map[string]any{"id": rootID, "cwd": "/work/repo", "source": "cli"}})+
			line(map[string]any{"type": "event_msg", "timestamp": ts(1), "payload": map[string]any{"type": "task_started", "turn_id": "t1"}})+
			line(map[string]any{"type": "event_msg", "timestamp": ts(2), "payload": map[string]any{"type": "item_completed", "item": map[string]any{
				"type": "SubAgentActivity", "id": "sub-1", "kind": "started", "agent_thread_id": childID, "agent_path": "/root/worker",
			}}})+
			line(map[string]any{"type": "event_msg", "timestamp": ts(3), "payload": map[string]any{"type": "task_complete", "last_agent_message": "waiting on subagent"}}),
	)
	writeFile(t, childPath,
		line(map[string]any{"type": "session_meta", "timestamp": ts(4), "payload": map[string]any{"id": childID, "parent_thread_id": rootID, "cwd": "/work/repo"}})+
			line(map[string]any{"type": "event_msg", "timestamp": ts(5), "payload": map[string]any{"type": "task_started", "turn_id": "ct1"}}),
	)

	fakeProcesses(t,
		procid.Info{PID: 500, PPID: 1, PGID: 500, Session: 500, TPGID: 500, Name: "codex", Argv: []string{"codex"}, Start: "cx500"},
	)
	oldBind := bindSession
	bindSession = func(engine string, fg []providers.ForegroundProcess) (providers.ManualSession, bool) {
		if engine == "codex" {
			return providers.ManualSession{Engine: "codex", ID: rootID, PID: 500, CWD: "/work/repo", Transcript: rootPath, Binding: "process-fd"}, true
		}
		return providers.ManualSession{}, false
	}
	t.Cleanup(func() { bindSession = oldBind })

	src := NewLive(ix)
	t.Cleanup(src.Close)

	pollStatus := func(now time.Time, wantStatus string) External {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			rep, err := src.External(context.Background(), nil, now)
			if err != nil {
				t.Fatal(err)
			}
			row, ok := byID(rep)[rootID]
			if ok && row.Status == wantStatus {
				return row
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for status=%q, last row=%+v (ok=%v)", wantStatus, row, ok)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// (1) Lead idle + child active -> "busy".
	busyRow := pollStatus(base.Add(30*time.Second), "busy")
	if busyRow.Status != "busy" || busyRow.StatusAt.IsZero() {
		t.Fatalf("busyRow = %+v", busyRow)
	}

	// (2) Child asks a question -> "waiting" with WaitingFor and StatusAt.
	askAt := base.Add(10 * time.Second)
	appendFile(t, childPath, line(map[string]any{
		"type": "response_item", "timestamp": ts(10),
		"payload": map[string]any{
			"type": "function_call", "call_id": "q-child", "name": "request_user_input",
			"arguments": `{"questions":[{"question":"Approve child action?"}]}`,
		},
	}))
	waitRow := pollStatus(base.Add(35*time.Second), "waiting")
	if waitRow.WaitingFor != "Approve child action?" || !waitRow.StatusAt.Equal(askAt) {
		t.Fatalf("waitRow = %+v, want WaitingFor='Approve child action?' at %v", waitRow, askAt)
	}

	// (3) Child question answered and child completes its turn -> both lead and child done -> "idle".
	appendFile(t, childPath,
		line(map[string]any{
			"type": "response_item", "timestamp": ts(12),
			"payload": map[string]any{"type": "function_call_output", "call_id": "q-child", "output": "approved"},
		})+
			line(map[string]any{
				"type": "event_msg", "timestamp": ts(15),
				"payload": map[string]any{"type": "task_complete", "last_agent_message": "done"},
			}),
	)
	idleRow := pollStatus(base.Add(40*time.Second), "idle")
	if idleRow.Status != "idle" || idleRow.WaitingFor != "" {
		t.Fatalf("idleRow = %+v", idleRow)
	}
}

func TestLiveExternalDoesNotHoldLiveMuDuringHostResolution(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := filepath.Join(home, ".claude")
	sid := "55555555-0000-4000-8000-000000000001"
	register(t, claude, 601, map[string]any{"sessionId": sid, "cwd": "/work/a", "procStart": "s601"})
	fakeProcesses(t,
		procid.Info{PID: 600, PPID: 1, PGID: 600, Session: 600, TPGID: 601, Name: "zsh", Start: "s600"},
		procid.Info{PID: 601, PPID: 600, PGID: 601, Session: 600, TPGID: 601, Name: "claude", Argv: []string{"claude"}, Start: "s601"},
	)

	entered := make(chan struct{})
	release := make(chan struct{})
	var blocked atomic.Bool
	oldEnv := processEnv
	t.Cleanup(func() { processEnv = oldEnv })
	processEnv = func(pid int, _ string, keys ...string) (map[string]string, bool) {
		// hostOf queries TERM_PROGRAM / SSH_CONNECTION (not LOOM_TERMINAL_ID).
		for _, k := range keys {
			if k == "TERM_PROGRAM" {
				if blocked.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
				return map[string]string{"TERM_PROGRAM": "orca"}, true
			}
		}
		return map[string]string{}, true
	}

	src := NewLive(ix)
	t.Cleanup(src.Close)
	now := time.Now()

	done1 := make(chan ExternalReport, 1)
	go func() {
		rep, err := src.External(context.Background(), nil, now)
		if err != nil {
			t.Errorf("External 1: %v", err)
		}
		done1 <- rep
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("External 1 never reached hostOf")
	}

	// While External 1 is blocked inside hostOf, Live.mu MUST NOT be held, so a
	// second concurrent External call can proceed immediately without waiting!
	done2 := make(chan ExternalReport, 1)
	go func() {
		rep, err := src.External(context.Background(), nil, now.Add(time.Second))
		if err != nil {
			t.Errorf("External 2: %v", err)
		}
		done2 <- rep
	}()

	select {
	case rep2 := <-done2:
		if _, ok := byID(rep2)[sid]; !ok {
			t.Fatalf("External 2 missing session: %+v", rep2.Sessions)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("External 2 was blocked on Live.mu while External 1 ran hostOf")
	}

	close(release)
	rep1 := <-done1
	if row := byID(rep1)[sid]; row.Host != "Orca 终端" {
		t.Fatalf("External 1 host = %q, want Orca 终端", row.Host)
	}
}

func TestIndexParallelScanEquivalenceAndTypedParse(t *testing.T) {
	ix, home, _ := newIndex(t)
	claudeDir := filepath.Join(home, ".claude", "projects", "-work-repo")
	codexDir := filepath.Join(home, ".codex", "sessions", "2026", "11", "10")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}

	const count = 40
	var indexLines string
	for i := 0; i < count; i++ {
		cid := fmt.Sprintf("claude-%03d", i)
		ts1 := time.Date(2026, 11, 10, 10, 0, i, 0, time.UTC).Format(time.RFC3339)
		ts2 := time.Date(2026, 11, 10, 10, 1, i, 0, time.UTC).Format(time.RFC3339)
		writeFile(t, filepath.Join(claudeDir, cid+".jsonl"),
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/repo","entrypoint":"cli","uuid":"u1","timestamp":%q,"message":{"role":"user","content":"claude prompt %d"}}`+"\n", cid, ts1, i)+
				fmt.Sprintf(`{"type":"assistant","sessionId":%q,"uuid":"a1","timestamp":%q,"message":{"role":"assistant","content":[{"type":"text","text":"claude reply %d"}]}}`+"\n", cid, ts2, i)+
				fmt.Sprintf(`{"type":"ai-title","timestamp":%q,"aiTitle":"Title %d"}`+"\n", ts2, i),
		)

		xid := fmt.Sprintf("codex-%03d", i)
		writeFile(t, filepath.Join(codexDir, "rollout-"+xid+".jsonl"),
			fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":%q,"cwd":"/work/repo","originator":"codex_cli_rs"}}`+"\n", ts1, xid)+
				fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"task_started","turn_attribution":{"turn_trigger":"user"}}}`+"\n", ts1)+
				fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex prompt %d"}]}}`+"\n", ts1, i)+
				fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"am1","content":[{"type":"output_text","text":"codex reply %d"}]}}}`+"\n", ts2, i),
		)
		indexLines += fmt.Sprintf(`{"id":%q,"thread_name":"Codex Thread %d"}`+"\n", xid, i)
	}
	writeFile(t, filepath.Join(home, ".codex", "session_index.jsonl"), indexLines)

	// Parallel scan (defaultRecordReader).
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	parList, parStatus := ix.Snapshot()
	if len(parList) != count*2 || parStatus.Scanned != count*2 || parStatus.Total != count*2 {
		t.Fatalf("parallel scan: len=%d status=%+v", len(parList), parStatus)
	}

	// Verify single-pass headHash matches headHash() for cold files.
	samplePath := filepath.Join(claudeDir, "claude-000.jsonl")
	wantHead, err := headHash(samplePath)
	if err != nil {
		t.Fatal(err)
	}
	ix.mu.Lock()
	gotHead := ix.states[samplePath].Head
	ix.mu.Unlock()
	if gotHead != wantHead {
		t.Fatalf("single-pass headHash = %q, want %q", gotHead, wantHead)
	}

	// Compare parallel typed scan against serial untyped parseLineObject.
	for _, s := range parList {
		if s.Engine == "claude" {
			if s.FirstReply == "" || s.Messages != 1 || s.Title == "" {
				t.Fatalf("claude session incomplete: %+v", s)
			}
		} else {
			if s.FirstReply == "" || s.Messages != 1 || s.NativeTitle == "" || s.Kind != KindInteractive {
				t.Fatalf("codex session incomplete: %+v", s)
			}
		}
	}

	// Verify parseLine (typed) produces identical fileState as parseLineObject (untyped) on all lines.
	for _, tc := range []struct {
		engine string
		path   string
	}{
		{"claude", filepath.Join(claudeDir, "claude-001.jsonl")},
		{"codex", filepath.Join(codexDir, "rollout-codex-001.jsonl")},
	} {
		stTyped := &fileState{Path: tc.path, Engine: tc.engine, Root: tc.engine == "claude"}
		stUntyped := &fileState{Path: tc.path, Engine: tc.engine, Root: tc.engine == "claude"}
		if _, err := consume(context.Background(), tc.path, 0, func(line []byte) {
			parseLine(tc.engine, stTyped, line)
			if relevant(tc.engine, stUntyped, line) {
				parseLineObject(tc.engine, stUntyped, line)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(stTyped, stUntyped) {
			t.Fatalf("%s typed vs untyped mismatch:\ntyped  =%+v\nuntyped=%+v", tc.engine, stTyped, stUntyped)
		}
	}
}

func BenchmarkIndexScan500Transcripts(b *testing.B) {
	home := b.TempDir()
	cache := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	b.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))

	claudeDir := filepath.Join(home, ".claude", "projects", "-bench")
	codexDir := filepath.Join(home, ".codex", "sessions", "2026", "11", "10")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 250; i++ {
		cid := fmt.Sprintf("c-%04d", i)
		p := filepath.Join(claudeDir, cid+".jsonl")
		data := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work","entrypoint":"cli","uuid":"u1","timestamp":"2026-11-10T10:00:00Z","message":{"role":"user","content":"prompt %d"}}`+"\n"+
			`{"type":"assistant","sessionId":%q,"uuid":"a1","timestamp":"2026-11-10T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"reply %d"}]}}`+"\n", cid, i, cid, i)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			b.Fatal(err)
		}
		xid := fmt.Sprintf("x-%04d", i)
		xp := filepath.Join(codexDir, "rollout-"+xid+".jsonl")
		xdata := fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-11-10T10:00:00Z","payload":{"id":%q,"cwd":"/work","originator":"codex_cli_rs"}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-11-10T10:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex %d"}]}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-11-10T10:00:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done %d"}]}}`+"\n", xid, i, i)
		if err := os.WriteFile(xp, []byte(xdata), 0o600); err != nil {
			b.Fatal(err)
		}
	}

	b.Run("cold", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ix := New(Options{CacheDir: b.TempDir()})
			if err := ix.Scan(context.Background()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("incremental-warm", func(b *testing.B) {
		ix := New(Options{CacheDir: cache})
		if err := ix.Scan(context.Background()); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := ix.Scan(context.Background()); err != nil {
				b.Fatal(err)
			}
		}
	})
}

type checkpointScanCtx struct {
	context.Context
	ix       *Index
	cancel   context.CancelFunc
	sawMid   bool
	cancelAt int
	midPoint int
}

func (c *checkpointScanCtx) Err() error {
	_, status := c.ix.Snapshot()
	if status.Scanning && status.Scanned == c.midPoint {
		c.sawMid = true
	}
	if status.Scanned >= c.cancelAt {
		c.cancel()
	}
	return c.Context.Err()
}

func TestIndexParallelScanHonorsPerFileCtxCheckpoints(t *testing.T) {
	ix, home, _ := newIndex(t)
	claudeDir := filepath.Join(home, ".claude", "projects", "-work-ckpt")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const count = 40
	for i := 0; i < count; i++ {
		cid := fmt.Sprintf("ckpt-%03d", i)
		ts := time.Date(2026, 11, 10, 10, 0, i, 0, time.UTC).Format(time.RFC3339)
		writeFile(t, filepath.Join(claudeDir, cid+".jsonl"),
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/ckpt","entrypoint":"cli","uuid":"u1","timestamp":%q,"message":{"role":"user","content":"prompt %d"}}`+"\n", cid, ts, i),
		)
	}

	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	cctx := &checkpointScanCtx{Context: base, ix: ix, cancel: cancel, midPoint: 17, cancelAt: 32}
	err := ix.Scan(cctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Scan error = %v, want context.Canceled", err)
	}
	_, status := ix.Snapshot()
	if !cctx.sawMid {
		t.Fatalf("custom ctx.Err() missed intermediate checkpoint Scanned=%d", cctx.midPoint)
	}
	if status.Scanned != 32 || status.Scanning {
		t.Fatalf("scan stopped at Scanned=%d Scanning=%v, want exact Scanned=32 Scanning=false", status.Scanned, status.Scanning)
	}

	if err := ix.Scan(context.Background()); err != nil {
		t.Fatalf("resumed full scan failed: %v", err)
	}
	list, final := ix.Snapshot()
	if len(list) != count || final.Scanned != count || final.Total != count {
		t.Fatalf("final scan: len=%d status=%+v", len(list), final)
	}
}

func TestLiveExternalCanceledDuringLockFreePhasesReleasesColdTouch(t *testing.T) {
	t.Run("needHosts", func(t *testing.T) {
		ix, home, _ := newIndex(t)
		claude := filepath.Join(home, ".claude")
		sid1 := "66666666-0000-4000-8000-000000000001"
		sid2 := "66666666-0000-4000-8000-000000000002"
		register(t, claude, 701, map[string]any{"sessionId": sid1, "cwd": "/work/h1", "procStart": "s701"})
		register(t, claude, 702, map[string]any{"sessionId": sid2, "cwd": "/work/h2", "procStart": "s702"})
		ts := time.Date(2026, 11, 15, 11, 0, 0, 0, time.UTC).Format(time.RFC3339)
		path1 := filepath.Join(claude, "projects", providers.ClaudeProjectPath("/work/h1"), sid1+".jsonl")
		path2 := filepath.Join(claude, "projects", providers.ClaudeProjectPath("/work/h2"), sid2+".jsonl")
		writeFile(t, path1, fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/h1","timestamp":%q,"message":{"role":"user","content":"cold title one"}}`+"\n", sid1, ts))
		writeFile(t, path2, fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/h2","timestamp":%q,"message":{"role":"user","content":"cold title two"}}`+"\n", sid2, ts))
		fakeProcesses(t,
			procid.Info{PID: 700, PPID: 1, PGID: 700, Session: 700, TPGID: 701, Name: "zsh", Start: "s700"},
			procid.Info{PID: 701, PPID: 700, PGID: 701, Session: 700, TPGID: 701, Name: "claude", Argv: []string{"claude"}, Start: "s701"},
			procid.Info{PID: 702, PPID: 700, PGID: 702, Session: 700, TPGID: 702, Name: "claude", Argv: []string{"claude"}, Start: "s702"},
		)

		ctx1, cancel1 := context.WithCancel(context.Background())
		var canceledOnce atomic.Bool
		oldEnv := processEnv
		t.Cleanup(func() { processEnv = oldEnv })
		processEnv = func(pid int, _ string, keys ...string) (map[string]string, bool) {
			for _, k := range keys {
				if k == "TERM_PROGRAM" {
					// Cancel during the first session's host lookup so the next
					// needHosts iteration hits ctx.Err() and returns early.
					if canceledOnce.CompareAndSwap(false, true) {
						cancel1()
					}
					return map[string]string{"TERM_PROGRAM": "orca"}, true
				}
			}
			return map[string]string{}, true
		}

		src := NewLive(ix)
		t.Cleanup(src.Close)
		now := time.Now()

		if _, err := src.External(ctx1, nil, now); !errors.Is(err, context.Canceled) {
			t.Fatalf("External 1 error = %v, want context.Canceled", err)
		}
		src.mu.Lock()
		for _, p := range []string{path1, path2} {
			if rec, ok := src.touched[p]; ok && rec.loading {
				src.mu.Unlock()
				t.Fatalf("cold touch entry stranded with loading=true for %s", p)
			}
		}
		src.mu.Unlock()

		// Subsequent External must load both cold transcripts' metadata cleanly.
		rep, err := src.External(context.Background(), nil, now.Add(time.Second))
		if err != nil {
			t.Fatalf("External 2 error: %v", err)
		}
		rows := byID(rep)
		if rows[sid1].Title != "cold title one" || rows[sid2].Title != "cold title two" {
			t.Fatalf("cold titles not loaded after cancellation: s1=%+v s2=%+v", rows[sid1], rows[sid2])
		}

		// After processes exit, touched entries must be prunable (no leak).
		fakeProcesses(t)
		if _, err := src.External(context.Background(), nil, now.Add(2*time.Second)); err != nil {
			t.Fatalf("External 3 error: %v", err)
		}
		src.mu.Lock()
		remaining := len(src.touched)
		src.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("touched leaked %d entries after process exit", remaining)
		}
	})

	t.Run("codexStates", func(t *testing.T) {
		ix, home, _ := newIndex(t)
		codexHome := filepath.Join(home, ".codex")
		dayDir := filepath.Join(codexHome, "sessions", "2026", "11", "15")
		if err := os.MkdirAll(dayDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cid := "019c0000-0000-7000-8000-000000000099"
		cpath := filepath.Join(dayDir, "rollout-2026-11-15T11-00-00-"+cid+".jsonl")
		ts := time.Date(2026, 11, 15, 11, 0, 0, 0, time.UTC).Format(time.RFC3339)
		writeFile(t, cpath,
			fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":%q,"cwd":"/work/cx","source":"cli"}}`+"\n", ts, cid)+
				fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"cold codex prompt"}]}}`+"\n", ts),
		)
		fakeProcesses(t,
			procid.Info{PID: 710, PPID: 1, PGID: 710, Session: 710, TPGID: 710, Name: "codex", Argv: []string{"codex"}, Start: "cx710"},
		)
		oldBind := bindSession
		bindSession = func(engine string, fg []providers.ForegroundProcess) (providers.ManualSession, bool) {
			if engine == "codex" {
				return providers.ManualSession{Engine: "codex", ID: cid, PID: 710, CWD: "/work/cx", Transcript: cpath, Binding: "process-fd"}, true
			}
			return providers.ManualSession{}, false
		}
		t.Cleanup(func() { bindSession = oldBind })

		ctx1, cancel1 := context.WithCancel(context.Background())
		var canceledOnce atomic.Bool
		oldEnv := processEnv
		t.Cleanup(func() { processEnv = oldEnv })
		processEnv = func(pid int, _ string, keys ...string) (map[string]string, bool) {
			for _, k := range keys {
				if k == "TERM_PROGRAM" {
					// Cancel during the sole needHosts call so the codexStates loop
					// immediately observes ctx.Err() and returns early.
					if canceledOnce.CompareAndSwap(false, true) {
						cancel1()
					}
					return map[string]string{"TERM_PROGRAM": "orca"}, true
				}
			}
			return map[string]string{}, true
		}

		src := NewLive(ix)
		t.Cleanup(src.Close)
		now := time.Now()

		if _, err := src.External(ctx1, nil, now); !errors.Is(err, context.Canceled) {
			t.Fatalf("External 1 error = %v, want context.Canceled", err)
		}
		src.mu.Lock()
		if rec, ok := src.touched[cpath]; ok && rec.loading {
			src.mu.Unlock()
			t.Fatalf("cold codex touch entry stranded with loading=true")
		}
		src.mu.Unlock()

		rep, err := src.External(context.Background(), nil, now.Add(time.Second))
		if err != nil {
			t.Fatalf("External 2 error: %v", err)
		}
		if row := byID(rep)[cid]; row.Title != "cold codex prompt" {
			t.Fatalf("cold codex title not loaded after cancellation: %+v", row)
		}
	})
}

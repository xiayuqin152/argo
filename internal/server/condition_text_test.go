package server

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile"
)

func textReplay(from int64, raw string, open bool) conditionReplay {
	return conditionReplay{replay: replay{from: from, raw: []byte(raw)}, end: from + int64(len(raw)), open: open}
}

func TestConditionTextScan(t *testing.T) {
	now := time.Now()
	t.Run("new-only", func(t *testing.T) {
		c := wakeCondition{Kind: "text", Pattern: "OLD_READY", Since: 9}
		if got := scanConditionText(&c, textReplay(0, "OLD_READYnew-only\n", true), now); got != "" || strings.Contains(c.Context, "OLD_READY") {
			t.Fatalf("matched historical partial line: %+v %s", c, got)
		}
	})
	t.Run("new-same-line", func(t *testing.T) {
		c := wakeCondition{Kind: "text", Pattern: "^new", Since: 9}
		if got := scanConditionText(&c, textReplay(0, "OLD_READYnew-only\n", true), now); got != "met" {
			t.Fatalf("lost post-registration text on old line: %s", got)
		}
	})
	t.Run("cross-lines-restart", func(t *testing.T) {
		c := wakeCondition{Kind: "text", Pattern: "partition\\nregistered"}
		if got := scanConditionText(&c, textReplay(0, "partition\n", true), now); got != "" || c.Offset != 10 || c.Context != "partition\n" {
			t.Fatalf("first slice: %+v %s", c, got)
		}
		b, _ := json.Marshal(c)
		var restored wakeCondition
		if err := json.Unmarshal(b, &restored); err != nil {
			t.Fatal(err)
		}
		if got := scanConditionText(&restored, textReplay(restored.Offset, "registered\n", true), now); got != "met" {
			t.Fatalf("lost cross-line context on restart: %+v %s", restored, got)
		}
	})
	t.Run("unfinished-line", func(t *testing.T) {
		c := wakeCondition{Kind: "text", Pattern: "partition registered"}
		if got := scanConditionText(&c, textReplay(0, "parti", true), now); got != "" || c.Offset != 0 {
			t.Fatalf("advanced past unfinished line: %+v %s", c, got)
		}
		if got := scanConditionText(&c, textReplay(0, "partition registered\n", true), now); got != "met" {
			t.Fatal(got)
		}
	})
	t.Run("quiet-prompt", func(t *testing.T) {
		c := wakeCondition{Kind: "text", Pattern: "ready"}
		r := textReplay(0, "ready", true)
		if got := scanConditionText(&c, r, now); got != "" {
			t.Fatal("matched an unstable partial line")
		}
		if got := scanConditionText(&c, r, now.Add(time.Second)); got != "met" {
			t.Fatalf("stable prompt did not match: %+v %s", c, got)
		}
	})
	t.Run("secret-registration-boundary", func(t *testing.T) {
		c := wakeCondition{Kind: "text", Pattern: "hidden-sample", Since: 9}
		if got := scanConditionText(&c, textReplay(0, "password=hidden-sample\n", true), now); got != "" || strings.Contains(c.Context, "hidden-sample") || !strings.Contains(c.Context, "***") {
			t.Fatalf("secret confirmed or persisted: %+v %s", c, got)
		}
	})
	t.Run("private-key-split", func(t *testing.T) {
		c := wakeCondition{Kind: "text", Pattern: "AbCdEfGhIjKlMnOpQrStUvWx12345678"}
		first := "-----BEGIN PRIVATE KEY-----\nAbCdEfGhIjKlMnOpQrStUvWx12345678\n"
		if got := scanConditionText(&c, textReplay(0, first, true), now); got != "" || c.Offset != 0 || c.Context != "" {
			t.Fatalf("private block split: %+v %s", c, got)
		}
		if got := scanConditionText(&c, textReplay(0, first+"-----END PRIVATE KEY-----\n", true), now); got != "" || strings.Contains(c.Context, "AbCd") {
			t.Fatalf("private key confirmed or saved: %+v %s", c, got)
		}
	})
	for _, tc := range []struct {
		name string
		c    wakeCondition
		r    conditionReplay
	}{
		{"gap", wakeCondition{Pattern: "ready", Offset: 2}, textReplay(3, "ready\n", true)},
		{"rewound", wakeCondition{Pattern: "ready", Offset: 20}, textReplay(0, "ready\n", true)},
		{"long-line", wakeCondition{Pattern: "ready"}, textReplay(0, strings.Repeat("a", maxPendingLine+1), true)},
		{"long-escape", wakeCondition{Pattern: "ready"}, textReplay(0, "\x1b]"+strings.Repeat("x\n", maxPendingEscape), true)},
		{"long-block", wakeCondition{Pattern: "ready"}, textReplay(0, "-----BEGIN PRIVATE KEY-----\n"+strings.Repeat("AbCdEfGhIjKlMnOpQrStUvWx12345678\n", 300), true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scanConditionText(&tc.c, tc.r, now); got != "gap" {
				t.Fatalf("got %s", got)
			}
		})
	}
	t.Run("bounded-context", func(t *testing.T) {
		c := wakeCondition{Pattern: "never matches"}
		if got := scanConditionText(&c, textReplay(0, strings.Repeat("row data A\nrow data B\n", 10000), true), now); got != "" || len(c.Context) > waitContext {
			t.Fatalf("unbounded context: %d %s", len(c.Context), got)
		}
	})
}

func postTextCondition(t *testing.T, e *env, source terminalView, target, pattern string) terminalWake {
	t.Helper()
	caller := cliCaller{Terminal: source.ID, Workspace: source.WS, Agent: true, Peer: wakeOrigin(t, e, source.ID).PID}
	r := agentCLI(t, e, caller, "POST", "/api/terminals/"+source.ID+"/wakes", map[string]any{"text": "检查条件结果", "condition": conditionRequest{Terminal: target, Kind: "text", Pattern: pattern, MaxWaitMS: 3600000}})
	var it terminalWake
	decodeAgentResponse(t, r, &it)
	if r.Status != 200 {
		t.Fatalf("text registration: %d %s", r.Status, r.Body)
	}
	return it
}

func TestConditionalWakeTextLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	e, source, log, _ := conditionalFixture(t)
	target := readTerm(t, e, source.WS, `printf OLD_READY; while IFS= read -r line; do printf '%s\n' "$line"; done`)
	waitScreen(t, e, target, "OLD_READY")
	old := postTextCondition(t, e, source, target, "OLD_READY")
	it := postTextCondition(t, e, source, target, "partition registered")
	if old.Condition.Since <= 0 || old.Condition.Offset > old.Condition.Since {
		t.Fatalf("missing registration mark: %+v", old)
	}
	if err := e.s.PTY.Input(target, []byte("new-only\n")); err != nil {
		t.Fatal(err)
	}
	waitScreen(t, e, target, "new-only")
	e.s.wakes.advanceConditions(time.Now())
	if got := e.s.wakes.list(source.ID)[0]; got.Status != "observing" {
		t.Fatalf("historical output matched: %+v", got)
	}
	if err := e.s.wakes.cancel(source.ID, old.ID); err != nil {
		t.Fatal(err)
	}
	e.s.wakes.reload()
	if err := e.s.PTY.Input(target, []byte("partition registered\n")); err != nil {
		t.Fatal(err)
	}
	waitScreen(t, e, target, "partition registered")
	finishCondition(t, e, source, time.Now(), "met")
	wakeCommand(t, e, source.ID, "work")
	waitUnmanaged(t, e, source.ID, func(u *terminalUnmanaged) bool { return u.State == "working" })
	e.s.wakes.deliverDue(time.Now())
	if got := e.s.wakes.list(source.ID)[1]; got.Status != "pending" || got.ID != it.ID {
		t.Fatalf("busy source lost text outcome: %+v", got)
	}
	assertWakeAbsent(t, log, "[Argo 条件]")
	e.s.wakes.reload()
	wakeCommand(t, e, source.ID, "done")
	waitUnmanaged(t, e, source.ID, func(u *terminalUnmanaged) bool { return u.State == "done" })
	e.s.wakes.deliverDue(time.Now())
	waitWakeText(t, log, "[Argo 条件] 条件已满足")
	b, _ := os.ReadFile(log)
	if strings.Contains(string(b), "registered") || strings.Count(string(b), "[Argo 条件]") != 1 {
		t.Fatalf("pattern/output leaked or result duplicated: %s", b)
	}
}

func TestConditionalWakeTextValidationAndPurge(t *testing.T) {
	if isolate(t) {
		return
	}
	e, source, _, _ := conditionalFixture(t)
	target := readTerm(t, e, source.WS, "echo READY; read x")
	waitScreen(t, e, target, "READY")
	caller := cliCaller{Terminal: source.ID, Workspace: source.WS, Agent: true, Peer: wakeOrigin(t, e, source.ID).PID}
	for _, pattern := range []string{"", "[", "(?=ready)", strings.Repeat("x", waitMaxPattern+1)} {
		r := agentCLI(t, e, caller, "POST", "/api/terminals/"+source.ID+"/wakes", map[string]any{"text": "check", "condition": conditionRequest{Terminal: target, Kind: "text", Pattern: pattern, MaxWaitMS: 1000}})
		if r.Status != 400 {
			t.Fatalf("invalid RE2: %d %s", r.Status, r.Body)
		}
	}
	for _, method := range []string{"lock", "external"} {
		it := postTextCondition(t, e, source, target, "internal.example")
		rewrite := func() error {
			b, err := os.ReadFile(e.s.wakes.path)
			if err != nil {
				return err
			}
			b, _ = statefile.RedactStrings(b, func(s string) string { return strings.ReplaceAll(s, "internal.example", "[已清理]") })
			return os.WriteFile(e.s.wakes.path, b, 0600)
		}
		if method == "lock" {
			if err := terminalWakesState.WithTextLock(e.s.wakes.path, rewrite); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := rewrite(); err != nil {
				t.Fatal(err)
			}
			statefile.TextRewritten()
		}
		for _, got := range e.s.wakes.list(source.ID) {
			if got.ID == it.ID && (got.Status != "cancelled" || got.Condition.Context != "" || !strings.Contains(got.Reason, "清理")) {
				t.Fatalf("purge rearmed condition: %+v", got)
			}
		}
	}
	// Offline purge has no running owner to compare old strings with. On a
	// cold load the persisted definition must still refuse the rewritten RE2.
	it := postTextCondition(t, e, source, target, "internal.example")
	h := e.s.wakes
	h.writeMu.Lock()
	b, err := os.ReadFile(h.path)
	if err == nil {
		b, _ = statefile.RedactStrings(b, func(s string) string { return strings.ReplaceAll(s, "internal.example", "[已清理]") })
		err = os.WriteFile(h.path, b, 0600)
	}
	h.mu.Lock()
	h.items = nil // no pre-purge in-memory copy survives a daemon restart
	h.mu.Unlock()
	h.reloadLocked()
	h.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	h.advanceConditions(time.Now())
	for _, got := range h.list(source.ID) {
		if got.ID == it.ID && (got.Status != "cancelled" || got.Reason != errConditionContent.Error()) {
			t.Fatalf("cold load resumed a rewritten condition: %+v", got)
		}
		if got.ID == it.ID {
			if err := e.s.conditionSource(&got); err == nil {
				t.Fatal("rewritten result accepted for delivery before observation")
			}
		}
	}
}

func TestConditionTextSharedSubscriptionAndBudget(t *testing.T) {
	if isolate(t) {
		return
	}
	e, source, _, _ := conditionalFixture(t)
	target := readTerm(t, e, source.WS, `echo READY; read x; for i in $(seq 1 40000); do echo 'row with data'; done; read x`)
	waitScreen(t, e, target, "READY")
	hub := newConditionHub(e.s)
	streams := map[string]*conditionOutput{}
	items := []terminalWake{{Source: conditionSource, Status: "observing", Condition: wakeCondition{Terminal: target, Kind: "text"}}, {Source: conditionSource, Status: "observing", Condition: wakeCondition{Terminal: target, Kind: "text"}}}
	hub.syncText(items, streams)
	owned := []*conditionOutput{streams[target]}
	hub.syncText(items, streams)
	owned = append(owned, streams[target])
	t.Cleanup(func() {
		for _, out := range owned {
			out.stream.Close()
		}
	})
	if len(streams) != 1 {
		t.Fatalf("one stream per wait: %d", len(streams))
	}
	if info, err := e.s.PTY.Get(target); err != nil || info.Clients != 1 {
		t.Fatalf("duplicate subscription after refresh: %+v %v", info, err)
	}
	defer hub.syncText(nil, streams)
	if err := e.s.PTY.Input(target, []byte("go\n")); err != nil {
		t.Fatal(err)
	}
	var mark conditionReplay
	deadline := time.Now().Add(10 * time.Second)
	for {
		var err error
		mark, err = e.s.readConditionReplay(target, -1, 0)
		if err == nil && mark.end > readMaxBytes*2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("burst was not emitted: %+v %v", mark, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, err := e.s.readConditionReplay(target, mark.from, readMaxBytes)
	if err != nil || len(r.raw) != readMaxBytes || !r.more {
		t.Fatalf("unbounded replay: length=%d from=%d end=%d more=%v %v", len(r.raw), r.from, r.end, r.more, err)
	}
	select {
	case <-hub.kickCh:
	case <-time.After(3 * time.Second):
		t.Fatal("output event did not invalidate shared observer")
	}
	hub.syncText(nil, streams)
	if len(streams) != 0 {
		t.Fatal("cancel kept output subscription")
	}
	for {
		info, _ := e.s.PTY.Get(target)
		if info.Clients == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("subscription not detached: %+v", info)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestConditionalWakeTextExitAfterNonMatchingOutput(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name     string
		script   string
		preStep  bool
		wantText string
	}{
		{
			name:     "with-newline",
			script:   `echo READY; read x; printf 'error: build failed\n'`,
			wantText: "build failed",
		},
		{
			name:     "without-newline",
			script:   `echo READY; read x; printf 'error: build failed'`,
			wantText: "build failed",
		},
		{
			name:     "after-prior-context",
			script:   `echo READY; read x; printf 'step one\n'; read x; printf 'error: build failed\n'`,
			preStep:  true,
			wantText: "build failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, source, log, _ := conditionalFixture(t)
			target := readTerm(t, e, source.WS, tc.script)
			waitScreen(t, e, target, "READY")
			it := postTextCondition(t, e, source, target, "MATCH_NEVER")

			if tc.preStep {
				if err := e.s.PTY.Input(target, []byte("first\n")); err != nil {
					t.Fatal(err)
				}
				waitScreen(t, e, target, "step one")
				e.s.wakes.advanceConditions(time.Now())
				got := e.s.wakes.list(source.ID)[0]
				if got.Status != "observing" || !strings.Contains(got.Condition.Context, "step one") {
					t.Fatalf("pre-step did not populate rolling context: %+v", got)
				}
			}

			if err := e.s.PTY.Input(target, []byte("go\n")); err != nil {
				t.Fatal(err)
			}
			waitScreen(t, e, target, tc.wantText)
			deadline := time.Now().Add(5 * time.Second)
			for {
				info, err := e.s.PTY.Get(target)
				if err == nil && !info.Alive {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("target did not exit")
				}
				time.Sleep(10 * time.Millisecond)
			}

			// First pass scans non-matching output and resolves the text wake as exited.
			e.s.wakes.advanceConditions(time.Now())
			got := e.s.wakes.list(source.ID)[0]
			if got.ID != it.ID || got.Status != "pending" || got.Condition.Outcome != "exited" || got.Condition.Context != "" {
				t.Fatalf("resolved wake corrupted or retained context: %+v", got)
			}
			if got.Condition.Content != conditionContent(got) {
				t.Fatalf("resolved wake persisted mismatched content digest: %+v", got)
			}
			if got.Condition.Offset <= it.Condition.Offset {
				t.Fatalf("expected scanConditionText to advance offset before exit: before=%d after=%d", it.Condition.Offset, got.Condition.Offset)
			}

			// Second advanceConditions pass (matching h.changed self-kick) and reload
			// must not misclassify the resolved wake as tampered content.
			e.s.wakes.advanceConditions(time.Now())
			e.s.wakes.reload()
			got = e.s.wakes.list(source.ID)[0]
			if got.Status != "pending" || got.Reason != "" || got.Condition.Context != "" {
				t.Fatalf("resolved wake lost after follow-up advance/reload: %+v", got)
			}

			// Digest check must still detect tampering on Text/Pattern after resolution.
			tampered := got
			tampered.Text = "[已清理]"
			if err := e.s.conditionSource(&tampered); !errors.Is(err, errConditionContent) {
				t.Fatalf("tampered resolved wake was not rejected: %v", err)
			}

			e.s.wakes.deliverDue(time.Now())
			waitWakeText(t, log, "[Argo 条件] 目标已退出，条件未满足")
			got = e.s.wakes.list(source.ID)[0]
			if got.Status != "delivered" || got.Condition.Context != "" {
				t.Fatalf("exited wake not delivered cleanly: %+v", got)
			}
		})
	}
}

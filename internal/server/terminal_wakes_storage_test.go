package server

import (
	"bytes"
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

	"loom/internal/argocli"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/workspace"
)

func storedWakeOrigin() terminalAgentIdentity {
	return terminalAgentIdentity{Engine: "codex", PID: 42, Start: "fixture-process", Started: time.Unix(1000, 0).UTC(), Session: "fixture-session"}
}

func readWakeFile(t *testing.T, path string) []terminalWake {
	t.Helper()
	b, err := os.ReadFile(path)
	var f terminalWakesFile
	if err != nil || json.Unmarshal(b, &f) != nil {
		t.Fatalf("read wake file: %v %s", err, b)
	}
	return f.Items
}

func installWakeHistory(t *testing.T, h *terminalWakes, items []terminalWake) {
	t.Helper()
	if err := terminalWakesState.Write(h.path, terminalWakesFile{Version: terminalWakesState.Current, Items: items}); err != nil {
		t.Fatal(err)
	}
	h.reload()
	if h.loadErr != nil {
		t.Fatal(h.loadErr)
	}
}

func TestTerminalWakesRetention(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("bounded-history-after-add-and-cancel", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		now := time.Now().UTC()
		pending := terminalWake{ID: "still-pending", Terminal: "other-terminal", Origin: storedWakeOrigin(), Text: "keep waiting", Source: "approval", Status: "pending", CreatedAt: now.Add(-30 * 24 * time.Hour), NotBefore: now.Add(time.Hour)}
		items := []terminalWake{pending}
		for i := 0; i < 1010; i++ {
			items = append(items, terminalWake{ID: fmt.Sprint(i), Terminal: "history", Text: fmt.Sprintf("history text %d", i), Source: []string{"wake", "approval"}[i%2], Status: []string{"delivered", "cancelled", "discarded"}[i%3], FinishedAt: now.Add(-time.Hour + time.Duration(i)*time.Second)})
		}
		installWakeHistory(t, h, items)
		var latest terminalWake
		for i := 0; i < 12; i++ {
			it, err := h.add("live-terminal", storedWakeOrigin(), fmt.Sprintf("new text %d", i), "wake", now.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if err := h.cancel(it.Terminal, it.ID); err != nil {
				t.Fatal(err)
			}
			latest = it
		}
		got := readWakeFile(t, h.path)
		// The user-visible contract is at most 1000 completed receipts across
		// terminals/sources, plus every pending item and live cooldown receipt.
		if len(got) != 1001 || got[0] != pending {
			t.Fatalf("history was not bounded without losing pending: count=%d", len(got))
		}
		if slices.ContainsFunc(got, func(it terminalWake) bool { return it.ID == "0" || it.ID == "21" }) {
			t.Fatal("old completed messages and their text are still retained")
		}
		if it := got[len(got)-1]; it.ID != latest.ID || it.Status != "cancelled" || it.Text != latest.Text || it.FinishedAt.IsZero() {
			t.Fatalf("latest cancellation audit lost: %+v", it)
		}
		reopened, err := openTerminalWakes(e.s)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.untext()
		if v := reopened.list(pending.Terminal); !reflect.DeepEqual(v, []terminalWake{pending}) {
			t.Fatalf("pending changed across reopen: %+v", v)
		}
		if v := reopened.list(latest.Terminal); len(v) != 12 || v[11].ID != latest.ID || v[11].Status != "cancelled" {
			t.Fatalf("recent receipts changed across reopen: %+v", v)
		}
	})
	t.Run("idle-expiry-keeps-recent-and-undated-audit", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		now := time.Now().UTC()
		cutoff := now.Add(-7 * 24 * time.Hour)
		items := []terminalWake{
			{ID: "old-pending", Terminal: "t", Status: "pending", Text: "never expire pending", Source: "wake", CreatedAt: now.Add(-30 * 24 * time.Hour), NotBefore: now.Add(time.Hour)},
			{ID: "expired-delivery", Terminal: "t", Status: "delivered", Text: "expire body", FinishedAt: cutoff.Add(-time.Nanosecond)},
			{ID: "expired-cancel", Terminal: "t", Status: "cancelled", FinishedAt: cutoff.Add(-time.Hour)},
			{ID: "expired-discard", Terminal: "t", Status: "discarded", FinishedAt: cutoff.Add(-time.Hour)},
			{ID: "boundary", Terminal: "t", Status: "discarded", FinishedAt: cutoff},
			{ID: "recent-finish", Terminal: "t", Status: "cancelled", CreatedAt: now.Add(-30 * 24 * time.Hour), FinishedAt: now.Add(-time.Hour)},
			{ID: "legacy-undated", Terminal: "t", Status: "discarded", Text: "legacy audit", Reason: "旧版缺少会话身份"},
			{ID: "legacy-old-created", Terminal: "t", Status: "discarded", Text: "migration explanation", Reason: "旧版缺少会话身份", CreatedAt: now.Add(-30 * 24 * time.Hour)},
		}
		installWakeHistory(t, h, items)
		h.deliverDue(now) // No due items: periodic cleanup must still run.
		want := []terminalWake{items[0], items[4], items[5], items[6], items[7]}
		if got := readWakeFile(t, h.path); !reflect.DeepEqual(got, want) {
			t.Fatalf("idle retention changed pending/recent audit or kept expired text: %+v", got)
		}
		h.reload()
		if got := h.list("t"); !reflect.DeepEqual(got, want) {
			t.Fatalf("retention not persisted: %+v", got)
		}
		if v := h.summary("t"); v == nil || v.Count != 1 || !v.Next.Equal(items[0].NotBefore) {
			t.Fatalf("pending summary lost: %+v", v)
		}
	})
	t.Run("live-cooldown-receipts-outlive-cap", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		now := time.Now().UTC()
		var items []terminalWake
		for i := 0; i < 1002; i++ {
			items = append(items, terminalWake{ID: fmt.Sprint(i), Terminal: fmt.Sprint(i), Status: "delivered", Source: "approval", FinishedAt: now})
		}
		installWakeHistory(t, h, items)
		h.deliverDue(now.Add(time.Nanosecond))
		if got := readWakeFile(t, h.path); !reflect.DeepEqual(got, items) {
			t.Fatalf("a live terminal cooldown receipt was evicted: %d remain", len(got))
		}
		h.deliverDue(now.Add(queueSettle))
		if got := readWakeFile(t, h.path); len(got) != 1000 || got[0].ID != "2" {
			t.Fatalf("receipts still exceed cap after cooldown: %d remain", len(got))
		}
	})
}

func TestTerminalWakesPersistence(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("readers-do-not-wait-for-disk-and-mutations-stay-ordered", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		at := time.Now().Add(time.Hour)
		first, err := h.add("t", storedWakeOrigin(), "first", "wake", at)
		if err != nil {
			t.Fatal(err)
		}
		pipe := filepath.Join(t.TempDir(), "blocked-state.json")
		if err := syscall.Mkfifo(pipe, 0600); err != nil {
			t.Fatal(err)
		}
		h.path = pipe
		cancelled := make(chan error, 1)
		go func() { cancelled <- h.cancel("t", first.ID) }()
		// Writable reads the current version before replacing the file. Opening
		// the writer pairs with that read, which now waits for these bytes/EOF.
		writer, err := os.OpenFile(pipe, os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		view := make(chan *wakeSummary, 1)
		go func() { view <- h.summary("t") }()
		select {
		case v := <-view:
			if v == nil || v.Count != 1 || !v.Next.Equal(at.UTC()) {
				t.Errorf("uncommitted cancellation became visible: %+v", v)
			}
		case <-time.After(time.Second):
			t.Error("terminal summary is blocked by a state-file write")
		}
		added := make(chan error, 1)
		go func() { _, err := h.add("t", storedWakeOrigin(), "second", "approval", at); added <- err }()
		select {
		case err := <-added:
			t.Fatalf("later mutation overtook the blocked write: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		if _, err := fmt.Fprintf(writer, `{"version":%d,"items":[]}`, terminalWakesState.Current); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		for _, result := range []<-chan error{cancelled, added} {
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("mutation did not finish after releasing disk IO")
			}
		}
		h.reload()
		got := h.list("t")
		if len(got) != 2 || got[0].ID != first.ID || got[0].Status != "cancelled" || got[1].Text != "second" || got[1].Status != "pending" || !reflect.DeepEqual(readWakeFile(t, h.path), got) {
			t.Fatalf("serialized writes lost a cancellation or later addition: %+v", got)
		}
	})
	t.Run("failed-write-does-not-commit-or-prune", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		now := time.Now().UTC()
		items := []terminalWake{{ID: "p", Terminal: "t", Status: "pending", NotBefore: now.Add(time.Hour)}, {ID: "old", Terminal: "t", Status: "cancelled", FinishedAt: now.Add(-8 * 24 * time.Hour)}}
		installWakeHistory(t, h, items)
		h.path = t.TempDir() // An actual EISDIR, independent of uid/permissions.
		if _, err := h.add("t", storedWakeOrigin(), "unsaved", "approval", now); err == nil {
			t.Fatal("failed addition reported success")
		}
		if err := h.cancel("t", "p"); err == nil {
			t.Fatal("failed cancellation reported success")
		}
		if got := h.list("t"); !reflect.DeepEqual(got, items) {
			t.Fatalf("failed write changed cached pending/history: %+v", got)
		}
	})
	t.Run("text-rewrite-serializes-and-reloads-before-next-mutation", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		at := time.Now().Add(time.Hour)
		if _, err := h.add("t", storedWakeOrigin(), "sensitive text", "wake", at); err != nil {
			t.Fatal(err)
		}
		added := make(chan error, 1)
		if err := terminalWakesState.WithTextLock(h.path, func() error {
			if !h.mu.TryLock() {
				t.Error("text rewrite holds the list/summary lock")
			} else {
				h.mu.Unlock()
			}
			go func() { _, err := h.add("t", storedWakeOrigin(), "next message", "wake", at); added <- err }()
			select {
			case err := <-added:
				t.Fatalf("a mutation overtook the text rewrite: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			items := readWakeFile(t, h.path)
			items[0].Text = "[已清理]"
			return terminalWakesState.Write(h.path, terminalWakesFile{Version: terminalWakesState.Current, Items: items})
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-added:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("addition did not resume after text rewrite")
		}
		want := readWakeFile(t, h.path)
		if len(want) != 2 || want[0].Text != "[已清理]" || want[1].Text != "next message" || !reflect.DeepEqual(h.list("t"), want) {
			t.Fatalf("later mutation restored old text or lost new message: %+v", want)
		}
	})
}

func TestDeferredOriginNewerStateBoot(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, names := range [][]string{{"terminal-wakes"}, {"agent-approvals"}, {"terminal-wakes", "agent-approvals"}} {
		t.Run(strings.Join(names, "+"), func(t *testing.T) {
			original := []byte(`{"version":4,"items":[{"id":"future-pending","terminal":"future-terminal","status":"pending","text":"must not send","body":{}}],"future":"retain bytes"}`)
			files := map[string]string{}
			e := newEnvUsing(t, func(token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
				for _, name := range names {
					path, err := paths.State(name + ".json")
					if err != nil {
						return nil, err
					}
					write(t, path, string(original))
					files[name] = path
				}
				return newServer(Timing{QueueEvery: time.Hour}, token, ws, pty, web, exe, extras...)
			})
			var health struct{ Warnings []statefile.Warning }
			e.api("GET", "/api/health", nil, &health)
			for name, path := range files {
				var ro *statefile.ReadOnlyError
				if name == "terminal-wakes" {
					_, err := e.s.wakes.add("future-terminal", storedWakeOrigin(), "refused", "approval", time.Now())
					if !errors.As(err, &ro) {
						t.Fatalf("future wake store accepted a write: %v", err)
					}
					e.s.wakes.deliverDue(time.Now().Add(time.Hour))
					if len(e.s.wakes.list("future-terminal")) != 0 {
						t.Fatal("future pending data was interpreted for delivery")
					}
				} else {
					_, err := e.s.approvals.create(t.Context(), argocli.Request{Method: "POST", Path: "/api/workspaces", Body: json.RawMessage(`{}`)}, argocli.Route{Pattern: "POST /api/workspaces", Capability: argocli.WriteGlobal}, cliCaller{Run: "fixture-run", Agent: true})
					if !errors.As(err, &ro) {
						t.Fatalf("future approval store accepted a write: %v", err)
					}
					if len(e.s.approvals.pending()) != 0 {
						t.Fatal("future approvals were interpreted as actionable")
					}
				}
				if !slices.ContainsFunc(health.Warnings, func(w statefile.Warning) bool {
					return w.Component == name && w.Reason == "newer-version" && strings.Contains(w.Message, path)
				}) {
					t.Fatalf("read-only warning missing from health: %+v", health.Warnings)
				}
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(original, after) {
					t.Fatalf("future document changed: %v %s", err, after)
				}
			}
		})
	}
}

func TestTerminalWakesIdleFastPath(t *testing.T) {
	if isolate(t) {
		return
	}
	assertIdleSkipsWriteMu := func(t *testing.T, h *terminalWakes, now time.Time) {
		t.Helper()
		h.writeMu.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.deliverDue(now)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			h.writeMu.Unlock()
			t.Fatal("deliverDue blocked on writeMu instead of taking idle fast path")
		}
		h.writeMu.Unlock()
	}

	t.Run("exact-ttl-boundary-and-needsPrune-clear", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		items := []terminalWake{
			{ID: "fin", Terminal: "t", Status: "discarded", FinishedAt: t0},
		}
		installWakeHistory(t, h, items)
		// First tick clears needsPrune without rewriting.
		h.deliverDue(t0.Add(time.Hour))
		// Subsequent tick before TTL must take O(1) idle fast path.
		assertIdleSkipsWriteMu(t, h, t0.Add(terminalWakeHistoryTTL-time.Nanosecond))
		// Exact TTL boundary: slow path runs once and keeps the item.
		h.deliverDue(t0.Add(terminalWakeHistoryTTL))
		if got := h.list("t"); len(got) != 1 || got[0].ID != "fin" {
			t.Fatalf("exact TTL boundary dropped item prematurely: %+v", got)
		}
		// One nanosecond past TTL: drops the item.
		h.deliverDue(t0.Add(terminalWakeHistoryTTL + time.Nanosecond))
		if got := h.list("t"); len(got) != 0 {
			t.Fatalf("past TTL boundary kept expired item: %+v", got)
		}
		if got := readWakeFile(t, h.path); len(got) != 0 {
			t.Fatalf("persisted file still has expired item: %+v", got)
		}
	})

	t.Run("queueSettle-cooldown-and-unsettled-retry-no-spin", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		var items []terminalWake
		for i := 0; i < terminalWakeHistoryMax+2; i++ {
			items = append(items, terminalWake{
				ID:         fmt.Sprintf("d-%d", i),
				Terminal:   fmt.Sprintf("term-%d", i),
				Status:     "delivered",
				Source:     "approval",
				FinishedAt: t0,
			})
		}
		installWakeHistory(t, h, items)
		h.deliverDue(t0.Add(time.Nanosecond))
		// Before queueSettle expires, idle fast path skips writeMu.
		assertIdleSkipsWriteMu(t, h, t0.Add(queueSettle-time.Nanosecond))
		// At queueSettle, excess receipts drop to cap.
		h.deliverDue(t0.Add(queueSettle))
		if got := readWakeFile(t, h.path); len(got) != terminalWakeHistoryMax {
			t.Fatalf("expected %d retained after queueSettle, got %d", terminalWakeHistoryMax, len(got))
		}

		// Now test >1000 finished items kept alive by unsettled auto-continue receipts:
		// nextPrune must not stay stuck in the past after queueSettle passes.
		var retryItems []terminalWake
		for i := 0; i < terminalWakeHistoryMax+2; i++ {
			retryItems = append(retryItems, terminalWake{
				ID:         fmt.Sprintf("r-%d", i),
				Terminal:   fmt.Sprintf("rterm-%d", i),
				Status:     "delivered",
				Source:     terminalContinueSource,
				FinishedAt: t0,
				Retry:      terminalRetry{ErrorAt: t0.Add(-time.Second), AutoRound: 1, AutoLimit: 3, Settled: false},
			})
		}
		installWakeHistory(t, h, retryItems)
		// Tick past queueSettle: items are retained because Retry.Settled is false,
		// and nextPrune must advance to TTL so subsequent ticks take the fast path.
		h.deliverDue(t0.Add(queueSettle + time.Second))
		if got := readWakeFile(t, h.path); len(got) != terminalWakeHistoryMax+2 {
			t.Fatalf("unsettled retry receipts were evicted: got %d", len(got))
		}
		assertIdleSkipsWriteMu(t, h, t0.Add(queueSettle+2*time.Second))
	})

	t.Run("zero-notBefore-pending-delivers", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		h := e.s.wakes
		now := time.Now().UTC()
		items := []terminalWake{
			{ID: "zero-nb", Terminal: "missing-term", Origin: storedWakeOrigin(), Text: "hi", Source: "wake", Status: "pending", CreatedAt: now},
		}
		installWakeHistory(t, h, items)
		// Clear needsPrune explicitly via save so fast path relies on hasPending + zero NotBefore.
		h.writeMu.Lock()
		if err := h.save(items, now); err != nil {
			h.writeMu.Unlock()
			t.Fatal(err)
		}
		h.writeMu.Unlock()
		h.deliverDue(now)
		got := h.list("missing-term")
		if len(got) != 1 || got[0].Status != "discarded" {
			t.Fatalf("zero NotBefore pending wake was not processed: %+v", got)
		}
	})
}

func TestTerminalWakesIndexParity(t *testing.T) {
	h := newContinueServer(t).wakes
	now := time.Now().UTC()
	originA := storedWakeOrigin()
	originB := terminalAgentIdentity{Engine: "claude", PID: 99, Start: "other", Started: time.Unix(2000, 0).UTC(), Session: "sess-b"}

	// Empty store invariants.
	if got := h.list("t1"); got == nil || len(got) != 0 {
		t.Fatalf("empty list must return non-nil empty slice: %#v", got)
	}
	if got := h.summary("t1"); got != nil {
		t.Fatalf("empty summary must be nil: %+v", got)
	}
	if got := h.continueView("t1", originA, deliveryDestination{}); got != nil {
		t.Fatalf("empty continueView must be nil: %+v", got)
	}

	items := []terminalWake{
		{ID: "w1", Terminal: "t1", Origin: originA, Text: "later", Source: "wake", Status: "pending", NotBefore: now.Add(2 * time.Hour)},
		{ID: "w2", Terminal: "t1", Origin: originA, Text: "earlier", Source: "wake", Status: "pending", NotBefore: now.Add(time.Hour)},
		{ID: "c1", Terminal: "t1", Origin: originA, Text: "cond", Source: conditionSource, Status: "observing"},
		{ID: "r1", Terminal: "t1", Origin: originA, Text: "retry1", Source: terminalContinueSource, Status: "discarded", Retry: terminalRetry{AutoRound: 1, AutoLimit: 3}},
		{ID: "r2", Terminal: "t1", Origin: originA, Text: "retry2", Source: terminalContinueSource, Status: "pending", NotBefore: now.Add(30 * time.Minute), Retry: terminalRetry{AutoRound: 2, AutoLimit: 3}},
		{ID: "r3", Terminal: "t1", Origin: originB, Text: "settled", Source: terminalContinueSource, Status: "delivered", Retry: terminalRetry{AutoRound: 1, AutoLimit: 3, Settled: true}},
		{ID: "o1", Terminal: "t2", Origin: originB, Text: "other", Source: "wake", Status: "pending", NotBefore: now.Add(3 * time.Hour)},
	}
	installWakeHistory(t, h, items)

	if got := h.list("t1"); len(got) != 6 || got[0].ID != "w1" || got[5].ID != "r3" {
		t.Fatalf("list(t1) mismatch: %+v", got)
	}
	if got := h.list("t2"); len(got) != 1 || got[0].ID != "o1" {
		t.Fatalf("list(t2) mismatch: %+v", got)
	}
	if got := h.list("absent"); got == nil || len(got) != 0 {
		t.Fatalf("list(absent) must be non-nil empty slice: %#v", got)
	}

	sum := h.summary("t1")
	if sum == nil || sum.Count != 3 || sum.Conditions != 1 || !sum.Next.Equal(now.Add(time.Hour)) {
		t.Fatalf("summary(t1) mismatch: %+v", sum)
	}
	if got := h.summary("absent"); got != nil {
		t.Fatalf("summary(absent) must be nil: %+v", got)
	}

	cvA := h.continueView("t1", originA, deliveryDestination{})
	if cvA == nil || cvA.ID != "r2" || cvA.AutoRound != 2 || !cvA.WakeAt.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("continueView(t1, originA) mismatch: %+v", cvA)
	}
	if cvB := h.continueView("t1", originB, deliveryDestination{}); cvB != nil {
		t.Fatalf("settled continueView(t1, originB) must be nil: %+v", cvB)
	}

	// White-box guard when h.items is cleared directly.
	h.mu.Lock()
	h.items = nil
	h.mu.Unlock()
	if got := h.list("t1"); got == nil || len(got) != 0 {
		t.Fatalf("cleared h.items list must return non-nil empty slice: %#v", got)
	}
	if got := h.summary("t1"); got != nil {
		t.Fatalf("cleared h.items summary must be nil: %+v", got)
	}
	if got := h.continueView("t1", originA, deliveryDestination{}); got != nil {
		t.Fatalf("cleared h.items continueView must be nil: %+v", got)
	}
}

func TestSchemaCorruptWakesAndApprovalsQuarantineOnBootAndReload(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name      string
		component string
		file      string
		payload   string
	}{
		{"terminal-wakes-v3", "terminal-wakes", "terminal-wakes.json", `{"version":3,"items":"corrupt"}`},
		{"terminal-wakes-v2", "terminal-wakes", "terminal-wakes.json", `{"version":2,"items":"corrupt"}`},
		{"agent-approvals-v2", "agent-approvals", "agent-approvals.json", `{"version":2,"items":"corrupt"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statePath string
			e := newEnvUsing(t, func(token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
				var err error
				statePath, err = paths.State(tc.file)
				if err != nil {
					return nil, err
				}
				write(t, statePath, tc.payload)
				return newServer(Timing{QueueEvery: time.Hour}, token, ws, pty, web, exe, extras...)
			})

			// File must be quarantined (original removed, .invalid-* backup present).
			if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("corrupt %s remained unquarantined on disk: %v", statePath, err)
			}
			matches, err := filepath.Glob(statePath + ".invalid-*")
			if err != nil || len(matches) != 1 {
				t.Fatalf("quarantine backup for %s = %v, %v; want 1 match", statePath, matches, err)
			}
			if tc.name != "terminal-wakes-v2" {
				// v3/v2 direct loads preserve the exact original corrupt bytes in .invalid-*.
				if got, err := os.ReadFile(matches[0]); err != nil || string(got) != tc.payload {
					t.Fatalf("quarantined bytes = %q, %v; want %q", got, err, tc.payload)
				}
			}

			// /api/health must surface a warning for the quarantined component.
			var health struct{ Warnings []statefile.Warning }
			e.api("GET", "/api/health", nil, &health)
			if !slices.ContainsFunc(health.Warnings, func(w statefile.Warning) bool {
				return w.Component == tc.component && strings.Contains(w.Message, matches[0])
			}) {
				t.Fatalf("health warnings missing %s quarantine warning: %+v", tc.component, health.Warnings)
			}

			// Store must start empty and accept subsequent writes cleanly.
			if tc.component == "terminal-wakes" {
				if _, err := e.s.wakes.add("term-after", storedWakeOrigin(), "after quarantine", "wake", time.Now().Add(time.Hour)); err != nil {
					t.Fatalf("wakes.add after quarantine failed: %v", err)
				}
				if got := e.s.wakes.list("term-after"); len(got) != 1 {
					t.Fatalf("wakes.list after quarantine = %+v, want 1 item", got)
				}
			} else {
				if len(e.s.approvals.pending()) != 0 {
					t.Fatalf("approvals.pending after quarantine = %+v, want empty", e.s.approvals.pending())
				}
				if _, err := e.s.approvals.create(t.Context(), argocli.Request{Method: "POST", Path: "/api/workspaces", Body: json.RawMessage(`{}`)}, argocli.Route{Pattern: "POST /api/workspaces", Capability: argocli.WriteGlobal}, cliCaller{Run: "run-after", Agent: true}); err != nil {
					t.Fatalf("approvals.create after quarantine failed: %v", err)
				}
				if len(e.s.approvals.pending()) != 1 {
					t.Fatalf("approvals.pending after new create = %d, want 1", len(e.s.approvals.pending()))
				}
			}
		})
	}

	t.Run("runtime-reload-clears-stale-items", func(t *testing.T) {
		e := newEnvWith(t, Timing{QueueEvery: time.Hour})
		if _, err := e.s.wakes.add("term-stale", storedWakeOrigin(), "before corrupt", "wake", time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.approvals.create(t.Context(), argocli.Request{Method: "POST", Path: "/api/workspaces", Body: json.RawMessage(`{}`)}, argocli.Route{Pattern: "POST /api/workspaces", Capability: argocli.WriteGlobal}, cliCaller{Run: "run-stale", Agent: true}); err != nil {
			t.Fatal(err)
		}
		if len(e.s.wakes.list("term-stale")) != 1 || len(e.s.approvals.pending()) != 1 {
			t.Fatal("failed to seed wakes and approvals before runtime reload")
		}

		write(t, e.s.wakes.path, `{"version":3,"items":"corrupt-reload"}`)
		e.s.wakes.reload()
		if got := e.s.wakes.list("term-stale"); len(got) != 0 {
			t.Fatalf("wakes retained stale items after schema-corrupt reload: %+v", got)
		}
		if matches, _ := filepath.Glob(e.s.wakes.path + ".invalid-*"); len(matches) != 1 {
			t.Fatalf("wakes runtime reload quarantine matches = %v, want 1", matches)
		}
		if _, err := e.s.wakes.add("term-fresh", storedWakeOrigin(), "after reload", "wake", time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("wakes.add after runtime reload quarantine failed: %v", err)
		}

		write(t, e.s.approvals.path, `{"version":2,"items":"corrupt-reload"}`)
		e.s.approvals.reload()
		if got := e.s.approvals.pending(); len(got) != 0 {
			t.Fatalf("approvals retained stale pending items after schema-corrupt reload: %+v", got)
		}
		if matches, _ := filepath.Glob(e.s.approvals.path + ".invalid-*"); len(matches) != 1 {
			t.Fatalf("approvals runtime reload quarantine matches = %v, want 1", matches)
		}
		if _, err := e.s.approvals.create(t.Context(), argocli.Request{Method: "POST", Path: "/api/workspaces", Body: json.RawMessage(`{}`)}, argocli.Route{Pattern: "POST /api/workspaces", Capability: argocli.WriteGlobal}, cliCaller{Run: "run-fresh", Agent: true}); err != nil {
			t.Fatalf("approvals.create after runtime reload quarantine failed: %v", err)
		}
	})
}

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

const (
	codexStarted  = `{"timestamp":"2026-11-01T10:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}` + "\n"
	codexComplete = `{"timestamp":"2026-11-01T10:00:01Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"done"}}` + "\n"
)

func codexMetaLine(session string) string {
	return `{"type":"session_meta","payload":{"id":"` + session + `","session_id":"` + session + `"}}` + "\n"
}

// codexAgentTerminal records a Codex run from a rollout holding body and gives
// it a live terminal, the way a launched Agent has one.
func codexAgentTerminal(t *testing.T, e *env, ws, cwd, session, body string) (model.Manifest, ptyd.Info, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	if err := os.WriteFile(path, []byte(codexMetaLine(session)+body), 0600); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: cwd, RootSessionID: session, Transcript: path, NativeHome: dir, Profile: model.Profile{Name: "Codex", Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "Codex", Engine: "codex"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: cwd, Command: []string{"/bin/cat"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })
	return m, term, path
}

// holdWholeLoad blocks the whole-transcript reads of run, after letting the
// first skip of them through, until release is called. started reports that a
// read is held.
func holdWholeLoad(t *testing.T, run string, skip int) (started <-chan struct{}, release func()) {
	t.Helper()
	hold := make(chan struct{})
	began := make(chan struct{}, 8)
	var once sync.Once
	var seen atomic.Int32
	old := wholeLoad.Load()
	hooked := func(l *providers.Loader, m model.Manifest) model.Snapshot {
		if m.ID == run && int(seen.Add(1)) > skip {
			began <- struct{}{}
			<-hold
		}
		return defaultWholeLoad(l, m)
	}
	wholeLoad.Store(&hooked)
	release = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(func() { release(); wholeLoad.Store(old) })
	return began, release
}

// timed runs fn and fails the test when it has not returned within limit: a
// listing that waits for a held read would otherwise hang the whole test.
func timed(t *testing.T, what string, limit time.Duration, fn func()) time.Duration {
	t.Helper()
	start := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(limit):
		var stacks strings.Builder
		pprof.Lookup("goroutine").WriteTo(&stacks, 1)
		t.Fatalf("%s still waiting after %s\n%s", what, limit, stacks.String())
	}
	return time.Since(start)
}

// A huge rollout's first read takes seconds. While it runs, the page's
// terminal list and the menu bar's attention snapshot must answer at once —
// the run as 「正在读取」 — and the run reaches the event stream the moment the
// read finishes, not a poll tick later.
func TestListingsAnswerWhileAHugeTranscriptIsFirstRead(t *testing.T) {
	if isolate(t) {
		return
	}
	// A poll tick far longer than the test: only the read's own wake can deliver.
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 30 * time.Second, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	a, _ := e.repos()
	ws := e.workspace(a)
	big, bigTerm, _ := codexAgentTerminal(t, e, ws, a, "01a08f44-4c96-7df0-9d4a-e4d99c22aea8", codexStarted+codexComplete)
	small, smallTerm, _ := codexAgentTerminal(t, e, ws, a, "01b08f44-4c96-7df0-9d4a-e4d99c22aea9", codexStarted)
	started, release := holdWholeLoad(t, big.ID, 0)

	events, _, err := e.dial("/api/agents/events?ws="+ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer events.CloseNow()
	<-started // the big read is in flight (the events socket's snapshot started it)
	for deadline := time.Now().Add(5 * time.Second); !e.s.agents.ensureLoadedBy(small.ID, time.Now().Add(firstLoadWait)); {
		if time.Now().After(deadline) {
			t.Fatal("the small run was not read while the big read was held")
		}
		time.Sleep(time.Millisecond)
	}

	var terms []terminalView
	elapsed := timed(t, "GET /api/terminals", 5*time.Second, func() { e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &terms) })
	if elapsed > time.Second {
		t.Fatalf("/api/terminals took %s while one transcript was being read", elapsed)
	}
	byRun := map[string]terminalView{}
	for _, v := range terms {
		if v.Agent != nil {
			byRun[v.Agent.Run] = v
		}
	}
	if v := byRun[big.ID]; v.Agent == nil || v.Agent.Status != model.Unknown || v.Agent.State != "" || v.Agent.Text != agentLoadingText || v.ID != bigTerm.ID {
		t.Fatalf("the run being read is not reported as 正在读取: %+v", v.Agent)
	}
	if v := byRun[small.ID]; v.Agent == nil || v.Agent.State != "working" || v.ID != smallTerm.ID {
		t.Fatalf("the other run is not served meanwhile: %+v", v.Agent)
	}

	var snapshot struct {
		Waiting []attentionQuestion `json:"waiting"`
		Errors  int                 `json:"errors"`
		Loading int                 `json:"loading"`
	}
	elapsed = timed(t, "GET /api/attention", 5*time.Second, func() { e.api(http.MethodGet, "/api/attention", nil, &snapshot) })
	if elapsed > time.Second {
		t.Fatalf("/api/attention took %s while one transcript was being read", elapsed)
	}
	if snapshot.Loading != 1 || snapshot.Errors != 0 || len(snapshot.Waiting) != 0 {
		t.Fatalf("attention does not say one run is still being read: %+v", snapshot)
	}

	// The read holds no lock of the run: renaming it, which takes the lock, is
	// not held up either.
	timed(t, "renaming the run whose transcript is being read", 5*time.Second, func() {
		e.api(http.MethodPut, "/api/agents/"+big.ID, map[string]string{"title": "renamed"}, nil)
	})
	// Waiting is only for a read that may still be an ordinary short one: once
	// it has run longer than firstLoadWait, a listing that offers to wait ten
	// seconds still gets its answer at once.
	time.Sleep(firstLoadWait + 50*time.Millisecond)
	if elapsed := timed(t, "a listing joining a long read", 5*time.Second, func() { e.s.agents.ensureLoadedBy(big.ID, time.Now().Add(10*time.Second)) }); elapsed > time.Second {
		t.Fatalf("a request joining a read that had run for %s waited %s", firstLoadWait+50*time.Millisecond, elapsed)
	}

	release()
	deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, data, err := events.Read(deadline)
		if err != nil {
			t.Fatalf("no event for the run after its read finished (a 30 s poll tick is too late): %v", err)
		}
		var ev agentEvent
		if json.Unmarshal(data, &ev) == nil && ev.Run == big.ID && ev.State == "done" {
			break
		}
	}
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &terms)
	for _, v := range terms {
		if v.Agent != nil && v.Agent.Run == big.ID && (v.Agent.State != "done" || v.Agent.Text == agentLoadingText) {
			t.Fatalf("the finished read is not shown: %+v", v.Agent)
		}
	}
	snapshot.Loading = 0 // omitted from the JSON when zero
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if snapshot.Loading != 0 {
		t.Fatalf("attention still reports a read in flight: %+v", snapshot)
	}
}

// The same wait applies when the transcript is replaced or truncated, or the
// CLI moves to another session: the whole file is read again, and that read
// must not hold up the run's views, the other Agents or the poll. The last
// snapshot stays until the new one lands.
func TestReplacedTranscriptIsReadAgainInTheBackground(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 30 * time.Second, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	a, _ := e.repos()
	ws := e.workspace(a)
	m, term, path := codexAgentTerminal(t, e, ws, a, "01a08f44-4c96-7df0-9d4a-e4d99c22aea8", codexStarted+codexComplete)
	h := e.s.agents
	if v, err := h.team(m.ID, term.ID); err != nil || v.State != "done" {
		t.Fatalf("first view: %+v %v", v.View, err)
	}

	started, release := holdWholeLoad(t, m.ID, 0)
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(codexMetaLine(m.RootSessionID)+codexStarted), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	// The view is refreshed once LoadEvery has passed; every call meanwhile
	// answers at once with the last snapshot.
	deadline := time.Now().Add(5 * time.Second)
	for begun := false; !begun; {
		var v teamView
		var err error
		elapsed := timed(t, "team() of a run whose rollout was replaced", 5*time.Second, func() { v, err = h.team(m.ID, term.ID) })
		if err != nil || v.State != "done" || elapsed > time.Second {
			t.Fatalf("the run must keep its last view (%s) while the new rollout is read: %+v %v", elapsed, v.View, err)
		}
		select {
		case <-started:
			begun = true
		case <-time.After(5 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("the replaced rollout was not read in the background")
			}
		}
	}
	// Other callers of the same run are not held up either.
	timed(t, "terminal list during the re-read", 5*time.Second, func() {
		var terms []terminalView
		e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &terms)
	})
	release()
	deadline = time.Now().Add(5 * time.Second)
	for {
		if v, err := h.team(m.ID, term.ID); err == nil && v.State == "working" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the re-read rollout never replaced the old view")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// engine=other Agents have no native evidence: their working state starts at
// the terminal's latest output. Output that never stops must not make the hub
// publish an event per poll.
func TestGenericAgentOutputDoesNotPublishAnEventPerPoll(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 10 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	a, _ := e.repos()
	ws := e.workspace(a)
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: a, Profile: model.Profile{Name: "Other", Engine: "other"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "Other", Engine: "other"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{"/bin/sh", "-c", "while :; do echo output; sleep 0.005; done"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })

	sub, cancel := e.s.agents.subscribe()
	defer cancel()
	var mu sync.Mutex
	var seen []agentEvent
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case ev := <-sub.C:
				if ev.Run == m.ID {
					mu.Lock()
					seen = append(seen, ev)
					mu.Unlock()
				}
			case <-stop:
				return
			}
		}
	}()
	// 80 polls' worth of unbroken output (a minute at the production 1 s tick).
	time.Sleep(800 * time.Millisecond)
	close(stop)
	<-done
	mu.Lock()
	defer mu.Unlock()
	// On a busy machine the first poll can read the run before the shell's
	// first line arrives: that publishes the run's initial state once, then
	// the output turns it working. Count from the first working event.
	first := slices.IndexFunc(seen, func(ev agentEvent) bool { return ev.State == "working" })
	if first < 0 || first > 1 || len(seen)-first != 1 {
		t.Fatalf("a run that only keeps printing published %d events, want one working event (after at most one initial state): %+v", len(seen), seen)
	}
	if seen[first].at.IsZero() {
		t.Fatal("the event lost its evidence time")
	}
}

// agentEventSent drops a repeat of an event the socket already carried. The
// evidence time travels with the event but never makes a different one.
func TestEventIdentityIgnoresTheEvidenceTime(t *testing.T) {
	first := agentEvent{Run: "r", WS: "w", Revision: "rev", State: "working", at: time.Unix(1, 0)}
	again := first
	again.at = time.Unix(2, 0)
	if !first.sameAs(again) {
		t.Fatal("two events that differ only in their evidence time are the same event")
	}
	again.Revision = "other"
	if first.sameAs(again) {
		t.Fatal("a new revision is a new event")
	}
	sent := agentEventSent{}
	sent.record(first)
	repeat := first
	repeat.at = time.Unix(3, 0)
	if !sent.duplicate(repeat) {
		t.Fatal("a repeat with a moved evidence time was sent again")
	}
}

// A terminal whose transcript is still being read for the first time names
// what its manifest alone decides: the current native session (the web's
// recently-closed list reopens exactly it, v1.41), Leader, fork and created
// (the sidebar's order key, OR-006). Under load a
// first read easily outlasts the listing's wait; these fields must not depend on
// it finishing.
func TestTerminalViewNamesManifestFieldsAndCreatedWhileTheFirstReadRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 30 * time.Second, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	a, _ := e.repos()
	ws := e.workspace(a)
	root, current := "01a08f44-4c96-7df0-9d4a-e4d99c22aea8", "01c08f44-4c96-7df0-9d4a-e4d99c22aeaa"
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	if err := os.WriteFile(path, []byte(codexMetaLine(root)+codexStarted), 0600); err != nil {
		t.Fatal(err)
	}
	// Created well before the terminal, so the terminal's own creation time
	// cannot pass for it.
	created := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: a, RootSessionID: root, Transcript: path, NativeHome: dir, Leader: true, ForkRunID: "run-source", Created: created, Profile: model.Profile{Name: "Codex", Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// The CLI moved to another conversation (/new): binding.json names it.
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: current, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	// Launch metadata of an older loomd: no Leader, no fork.
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "Codex", Engine: "codex"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{"/bin/cat"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })
	started, release := holdWholeLoad(t, m.ID, 0)

	check := func(what string, v terminalView, loading bool) {
		t.Helper()
		if v.Agent == nil {
			t.Fatalf("%s: no agent: %+v", what, v)
		}
		if loading && v.Agent.Text != agentLoadingText {
			t.Fatalf("%s: the held read is not reported as 正在读取: %+v", what, v.Agent)
		}
		if v.Agent.Session != current || !v.Agent.Leader || v.Agent.Fork != "run-source" {
			t.Fatalf("%s: session=%q leader=%v fork=%q, want %q true %q", what, v.Agent.Session, v.Agent.Leader, v.Agent.Fork, current, "run-source")
		}
		if !v.Agent.Created.Equal(created) {
			t.Fatalf("%s: created=%v, want the manifest's %v (terminal created %v)", what, v.Agent.Created, created, term.Created)
		}
	}
	var one terminalView
	timed(t, "GET /api/terminals/{id}", 5*time.Second, func() { e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &one) })
	<-started
	check("terminal", one, true)
	var list []terminalView
	timed(t, "GET /api/terminals", 5*time.Second, func() { e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list) })
	if len(list) != 1 {
		t.Fatalf("listing: %+v", list)
	}
	check("listing", list[0], true)

	// The finished read keeps the same answer.
	release()
	for deadline := time.Now().Add(5 * time.Second); !e.s.agents.ensureLoadedBy(m.ID, time.Now().Add(firstLoadWait)); {
		if time.Now().After(deadline) {
			t.Fatal("the read never finished")
		}
		time.Sleep(time.Millisecond)
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &one)
	if one.Agent == nil || one.Agent.State == "" || one.Agent.Text == agentLoadingText {
		t.Fatalf("after the read: %+v", one.Agent)
	}
	check("after the read", one, false)
}

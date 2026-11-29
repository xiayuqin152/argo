package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/events"
	"loom/internal/sessions"
)

type externalSink struct {
	sent atomic.Int32
	data chan []byte
}

func (s *externalSink) Send(data []byte) bool {
	s.sent.Add(1)
	s.data <- data
	return true
}
func (s *externalSink) End(code, message string) { panic(code + ": " + message) }

func TestExternalFeedOnlyScansWhileSubscribedAndSharesChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{ExternalEvery: 15 * time.Millisecond})
	root := sessionRoot(t, e, "external")
	ws := e.workspace(root)
	var calls atomic.Int32
	var mu sync.Mutex
	rep := sessions.ExternalReport{Supported: true, Sessions: []sessions.External{{Engine: "claude", ID: "external-1", CWD: root, Live: true, Status: "busy"}}}
	started, release := make(chan struct{}), make(chan struct{})
	e.s.external.observe = func(ctx context.Context) (sessions.ExternalReport, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		mu.Lock()
		defer mu.Unlock()
		out := rep
		out.Sessions = append([]sessions.External{}, rep.Sessions...)
		return out, nil
	}
	// The native attention consumer and managed Agent feed grant no external
	// subscription. Neither a page boot nor attention reads scan this source.
	win := e.window(t)
	win.Subscribe("agents", "", nil)
	for i := 0; i < 3; i++ {
		e.api("GET", "/api/attention", nil, nil)
	}
	time.Sleep(4 * e.s.external.every)
	if calls.Load() != 0 {
		t.Fatal("external source scanned without a page subscriber")
	}
	sink := func() *externalSink { return &externalSink{data: make(chan []byte, 16)} }
	a, b := sink(), sink()
	first, err := (externalFeed{e.s}).Open(events.Request{WS: ws}, a)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("subscribing did not start observation")
	}
	second, err := (externalFeed{e.s}).Open(events.Request{WS: ws}, b)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("two viewers started two scans")
	}
	close(release)
	eventually(t, "both first snapshots", func() bool { return a.sent.Load() == 1 && b.sent.Load() == 1 })
	eventually(t, "three observation rounds", func() bool { return calls.Load() >= 3 })
	if a.sent.Load() != 1 || b.sent.Load() != 1 {
		t.Fatal("unchanged observations were pushed again")
	}
	mu.Lock()
	rep.Sessions[0].Status, rep.Sessions[0].WaitingFor = "waiting", "input needed"
	mu.Unlock()
	eventually(t, "waiting change", func() bool { return a.sent.Load() == 2 && b.sent.Load() == 2 })
	before := calls.Load()
	for i := 0; i < 3; i++ {
		var attention struct {
			Waiting []attentionQuestion `json:"waiting"`
			Working int                 `json:"working"`
		}
		e.api("GET", "/api/attention", nil, &attention)
		if len(attention.Waiting) != 1 || attention.Working != 0 {
			t.Fatalf("external waiting/working: %+v", attention)
		}
	}
	first.Close()
	eventually(t, "one subscriber left", func() bool {
		e.s.external.mu.Lock()
		defer e.s.external.mu.Unlock()
		return len(e.s.external.subs) == 1
	})
	eventually(t, "remaining viewer still observes", func() bool { return calls.Load() > before })
	second.Close()
	eventually(t, "last unsubscribe stops observer", func() bool {
		e.s.external.mu.Lock()
		defer e.s.external.mu.Unlock()
		return e.s.external.cancel == nil && !e.s.external.ready
	})
	// Allow an observation already in progress at Close to return, then prove
	// the observer has no timer left to start another scan.
	eventually(t, "external loop exited", func() bool { return len(goroutinesIn("server.(*externalWatch).loop")) == 0 })
	stopped := calls.Load()
	time.Sleep(5 * e.s.external.every)
	if calls.Load() != stopped {
		t.Fatalf("source kept scanning after close: %d -> %d", stopped, calls.Load())
	}
}

func TestExternalSessionAPITranscriptAttentionAndOccupiedResume(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{ExternalEvery: 20 * time.Millisecond})
	fakeAgent(t, e)
	root := sessionRoot(t, e, "external")
	ws := e.workspace(root)
	id := "5f0c6a7e-3333-4000-8000-000000000099"
	transcript := writeLongClaudeSession(t, e.home, root, id, 2)
	outside := exec.Command("sleep", "600")
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { outside.Process.Kill(); outside.Wait() })
	pid := outside.Process.Pid
	start := providers.ProcessStart(pid)
	if start == "" {
		t.Fatal("outside process has no start identity")
	}
	home := filepath.Join(e.home, ".claude")
	var fixture atomic.Pointer[sessions.External]
	statusAt := time.Now().Add(-time.Minute).UnixMilli()
	registration := func(status string, updated int64) {
		row := sessions.External{Engine: "claude", CLI: "claude", ID: id, CWD: root, Home: home, Transcript: transcript,
			PID: pid, ProcessStart: start, Live: true, Evidence: "fixture", Entrypoint: "cli", Status: status, Updated: time.UnixMilli(updated)}
		if status == "waiting" {
			row.WaitingFor = "input needed"
		}
		if statusAt != 0 {
			row.StatusAt = time.UnixMilli(statusAt)
		}
		fixture.Store(&row)
	}
	registration("busy", time.Now().UnixMilli())
	// Replace discovery itself: filtering a live scanner's return value is
	// too late for its early publish callback, and still reads unrelated CLIs.
	// Both publication paths use an immutable private fixture; reply parsing,
	// feeds, attention and transcript APIs remain real.
	var observation atomic.Uint64
	e.s.external.observe = func(ctx context.Context) (sessions.ExternalReport, error) {
		rep := sessions.ExternalReport{Observation: observation.Add(1), Supported: true, Sessions: []sessions.External{*fixture.Load()}}
		e.s.external.publishLive(rep)
		e.s.external.observeReply(ctx, &rep.Sessions[0])
		return rep, ctx.Err()
	}
	// Resume has a separate process-discovery entrypoint. Give it only the
	// private writer too, while checking that writer's real start identity.
	previousOwner := providers.RegisterExternalSessionOwner(func(engine, nativeHome, session string, skip func(int) bool) (providers.ExternalSessionError, bool) {
		row := *fixture.Load()
		if engine != row.Engine || nativeHome != row.Home || session != row.ID || (skip != nil && skip(row.PID)) || providers.ProcessStart(row.PID) != row.ProcessStart {
			return providers.ExternalSessionError{}, false
		}
		return providers.ExternalSessionError{PID: row.PID, Where: providers.OwnerExternal, Evidence: row.Evidence}, true
	})
	t.Cleanup(func() { providers.RegisterExternalSessionOwner(previousOwner) })
	var listed externalList
	w := e.do("GET", "/api/sessions/external?ws="+ws, nil, bearer)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &listed) != nil {
		t.Fatalf("external list: %d %s", w.Code, w.Body)
	}
	row := slices.IndexFunc(listed.Sessions, func(r externalSessionView) bool { return r.ID == id })
	if row < 0 || listed.Sessions[row].Context != "root:"+root || !listed.Sessions[row].Live {
		t.Fatal("the external API did not resolve its fixture session to the workspace")
	}
	if strings.Contains(w.Body.String(), transcript) || strings.Contains(w.Body.String(), `"transcript"`) || strings.Contains(w.Body.String(), `"home"`) {
		t.Fatalf("HTTP leaked a transcript path: %s", w.Body)
	}
	if forbidden := e.do("GET", "/api/sessions/external?ws="+ws, nil); forbidden.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated external list: %d", forbidden.Code)
	}
	native, _, err := e.dial("/api/agents/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer native.CloseNow()
	readExternalSignal := func() {
		for {
			var signal map[string]any
			readJSON(t, native, &signal)
			if signal["external"] == true {
				return
			}
		}
	}
	conn := e.feed(t, "external", ws, nil)
	defer conn.CloseNow()
	readJSON(t, conn, &listed)
	readExternalSignal()
	var attention struct {
		Waiting []attentionQuestion `json:"waiting"`
		Agents  []attentionAgent    `json:"agents"`
		Working int                 `json:"working"`
	}
	// Both publication paths now use the private fixture above. Keep the
	// attention assertions on the complete response, without filtering rows.
	attend := func() {
		e.api("GET", "/api/attention", nil, &attention)
	}
	attend()
	seen := slices.IndexFunc(attention.Agents, func(a attentionAgent) bool { return a.Run == externalRun("claude", id) })
	if attention.Working != 0 || seen < 0 || attention.Agents[seen].State != "unknown" || len(attention.Waiting) != 0 {
		t.Fatalf("busy external process must prime notifications without entering Agent work: working=%d seen=%d agents=%+v waiting=%+v", attention.Working, seen, attention.Agents, attention.Waiting)
	}
	var managed []any
	e.api("GET", "/api/agents?ws="+ws, nil, &managed)
	if len(managed) != 0 {
		t.Fatalf("external row entered managed Agent list: %+v", managed)
	}
	registration("waiting", time.Now().UnixMilli())
	// The feed may still deliver an observation from before the registration
	// changed; attention reads the same snapshot once the feed shows waiting.
	for {
		readJSON(t, conn, &listed)
		if i := slices.IndexFunc(listed.Sessions, func(r externalSessionView) bool { return r.ID == id }); i >= 0 && listed.Sessions[i].Status == "waiting" {
			break
		}
	}
	attend()
	if len(attention.Waiting) != 1 || attention.Working != 0 {
		t.Fatalf("external waiting notification: %+v", attention)
	}
	q := attention.Waiting[0]
	if q.Run != externalRun("claude", id) || q.TerminalOnly == "" || q.Question != "input needed" || q.QuestionID == "" {
		t.Fatalf("external question: %+v", q)
	}
	// Registry heartbeats and repeat snapshots keep the notification identity.
	registration("waiting", time.Now().Add(time.Second).UnixMilli())
	readJSON(t, conn, &listed)
	attend()
	if len(attention.Waiting) != 1 || attention.Waiting[0].QuestionID != q.QuestionID {
		t.Fatalf("same question got a second notification identity: %+v", attention)
	}
	var page sessionPageView
	e.api("GET", "/api/sessions/"+id+"/transcript?engine=claude&ws="+ws+"&external=1", nil, &page)
	if len(page.Items) == 0 || page.CWD != root {
		t.Fatalf("read-only transcript: %+v", page)
	}
	before, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	refused := e.do("POST", "/api/sessions/"+id+"/resume", map[string]any{"ws": ws, "engine": "claude"}, bearer)
	if refused.Code != http.StatusConflict || !strings.Contains(refused.Body.String(), fmt.Sprint(pid)) {
		t.Fatalf("occupied resume: %d %s", refused.Code, refused.Body)
	}
	after, err := store.List()
	if err != nil || len(after) != len(before) {
		t.Fatalf("occupied resume created a run: %d -> %d (%v)", len(before), len(after), err)
	}
	if providers.ProcessStart(pid) != start {
		t.Fatal("view/resume changed the outside process")
	}
	// Opening a row outside the selected workspace remains read-only. The
	// normal workspace transcript endpoint and resume retain their scope.
	other := sessionRoot(t, e, "elsewhere")
	otherWS := e.workspace(other)
	otherBase := "/api/sessions/" + id + "/transcript?engine=claude&ws=" + otherWS
	if got := e.do("GET", otherBase, nil, bearer); got.Code != http.StatusNotFound {
		t.Fatalf("ordinary transcript crossed workspace: %d", got.Code)
	}
	e.api("GET", otherBase+"&external=1", nil, &page)
	if page.Context != "" || len(page.Items) == 0 {
		t.Fatalf("outside read-only page: %+v", page)
	}
	var raw map[string]json.RawMessage
	e.api("GET", "/api/sessions/external?ws="+otherWS, nil, &raw)
	if strings.Contains(string(raw["sessions"]), root) {
		t.Fatal("outside row leaked full cwd")
	}
	// A live CLI with no registered state timestamp may hold an old idle
	// transcript open all day; only ended rows use the activity window.
	old := time.Now().Add(-31 * time.Minute)
	id = "5f0c6a7e-3333-4000-8000-000000000100"
	transcript = writeLongClaudeSession(t, e.home, root, id, 1)
	if err := os.Chtimes(transcript, old, old); err != nil {
		t.Fatal(err)
	}
	statusAt = 0
	registration("idle", old.UnixMilli())
	e.api("GET", "/api/sessions/external?ws="+ws, nil, &listed)
	if !slices.ContainsFunc(listed.Sessions, func(r externalSessionView) bool { return r.ID == id && r.Live }) {
		t.Fatal("an idle live external session disappeared after 30 minutes")
	}
}

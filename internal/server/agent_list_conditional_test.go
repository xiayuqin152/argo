package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/auth"
	"loom/internal/phone"
)

// GET /api/agents lists every hosted run on each 200 ms event-burst reread.
// The ETag validates the complete encoded representation, so an unchanged
// team answers 304 without transferring the body.
func conditionalAgentsFixture(t *testing.T) *env {
	t.Helper()
	v := teamView{Run: store.NewID(), WS: "conditional-ws", Leader: true,
		Members: []memberView{{ID: "native", Name: "native", Status: model.Active, Usage: usageView{Model: "detail-model"}}}}
	snap := model.Snapshot{Revision: "conditional-test", Agents: []model.Agent{{ID: "native", Status: model.Active}}}
	return agentListSummaryFixture(t, v, snap)
}

func conditionalAgentsRead(t *testing.T, e *env, target, etag string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(http.MethodGet, target, nil, bearer, func(r *http.Request) {
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
	})
}

func TestListAgentsConditionalRead(t *testing.T) {
	if isolate(t) {
		return
	}
	e := conditionalAgentsFixture(t)
	for _, target := range []string{"/api/agents?ws=conditional-ws", "/api/agents?ws=conditional-ws&members=summary"} {
		t.Run(target, func(t *testing.T) {
			first := conditionalAgentsRead(t, e, target, "")
			if first.Code != http.StatusOK || !json.Valid(first.Body.Bytes()) {
				t.Fatalf("initial read: %d %s", first.Code, first.Body)
			}
			etag := first.Header().Get("ETag")
			if want := fmt.Sprintf(`"%x"`, sha256.Sum256(first.Body.Bytes())); etag != want {
				t.Fatalf("ETag must hash the exact complete representation: got %q, want %q", etag, want)
			}
			if first.Header().Get("Cache-Control") != "private, no-cache" ||
				!strings.Contains(first.Header().Get("Vary"), "Cookie") ||
				!strings.Contains(first.Header().Get("Vary"), "Authorization") {
				t.Fatalf("private credential-scoped response headers: %v", first.Header())
			}
			for _, validator := range []string{etag, "W/" + etag, `"different", W/` + etag, "*"} {
				second := conditionalAgentsRead(t, e, target, validator)
				if second.Code != http.StatusNotModified || second.Body.Len() != 0 || second.Header().Get("ETag") != etag {
					t.Fatalf("unchanged %q: status=%d bytes=%d ETag=%q", validator, second.Code, second.Body.Len(), second.Header().Get("ETag"))
				}
			}
			again := conditionalAgentsRead(t, e, target, `"different"`)
			if again.Code != http.StatusOK || again.Body.String() != first.Body.String() {
				t.Fatalf("a non-matching validator must return the full body: %d", again.Code)
			}
		})
	}
}

func TestListAgentsConditionalChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	e := conditionalAgentsFixture(t)
	target := "/api/agents?ws=conditional-ws&members=summary"
	first := conditionalAgentsRead(t, e, target, "")
	if first.Code != http.StatusOK {
		t.Fatalf("first read: %d %s", first.Code, first.Body)
	}
	// Nothing changes in the hub between two reads: the second answer is 304.
	idle := conditionalAgentsRead(t, e, target, first.Header().Get("ETag"))
	if idle.Code != http.StatusNotModified || idle.Body.Len() != 0 {
		t.Fatalf("unchanged team must answer 304: %d %s", idle.Code, idle.Body)
	}
	// A rename rewrites the manifest and the cached view, so the encoded
	// representation changes and the old validator can no longer match.
	var run string
	for id := range e.s.agents.runs {
		run = id
	}
	if run == "" {
		t.Fatal("conditional fixture registered no agent run")
	}
	e.api(http.MethodPut, "/api/agents/"+run, map[string]string{"title": "renamed team"}, nil)
	changed := conditionalAgentsRead(t, e, target, first.Header().Get("ETag"))
	if changed.Code != http.StatusOK || !json.Valid(changed.Body.Bytes()) {
		t.Fatalf("renamed team must answer 200: %d %s", changed.Code, changed.Body)
	}
	if changed.Header().Get("ETag") == first.Header().Get("ETag") || changed.Body.String() == first.Body.String() {
		t.Fatalf("changed representation kept the old validator/body")
	}
	// The new representation is itself stable: its validator answers 304.
	settled := conditionalAgentsRead(t, e, target, changed.Header().Get("ETag"))
	if settled.Code != http.StatusNotModified || settled.Body.Len() != 0 || settled.Header().Get("ETag") != changed.Header().Get("ETag") {
		t.Fatalf("the new representation must validate on the next read: %d %s", settled.Code, settled.Body)
	}
}

func TestListAgentsConditionalClients(t *testing.T) {
	s, terms := agentListSnapshot(t, 2, 2)
	e := s.agents.runs["agent-000"]
	s.PhoneWaits = func(run string) []phone.AgentWait {
		return []phone.AgentWait{{ID: "first", Started: e.manifest.Created}, {ID: "second", Started: e.manifest.Created}}
	}
	s.BrowserSessions = auth.MemorySessions(testToken)
	page := (&env{t: t, s: s}).pageCookie()
	handler := auth.New(testToken, s.BrowserSessions).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.writeAgentList(w, r, terms, 1)
	}))
	read := func(cred reqOpt, tag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/agents?ws=bench&members=summary", nil)
		r.Host = "127.0.0.1:21600"
		cred(r)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("status = %d, want %d: %s", w.Code, want, w.Body)
		}
		return w
	}
	first := read(bearer, "", http.StatusOK)
	tag := first.Header().Get("ETag")
	if tag != fmt.Sprintf(`"%x"`, sha256.Sum256(first.Body.Bytes())) {
		t.Fatal("wrong list validator")
	}
	missingKey := func(r *http.Request) { page(r); r.Header.Del(auth.PageKeyHeader) }
	if w := read(missingKey, tag, http.StatusUnauthorized); w.Header().Get("ETag") != "" {
		t.Fatal("a validator without a page key exposed the response")
	}
	if w := read(page, "W/"+tag, http.StatusNotModified); w.Body.Len() != 0 || w.Header().Get("ETag") != tag {
		t.Fatal("reading from a second client changed the waiting questions")
	}
	// Acknowledge just one question of one run, without a transcript revision.
	e.mu.Lock()
	err := e.acknowledgeWaiting([]string{"first"})
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	next := read(page, tag, http.StatusOK)
	var cards []agentSummaryCard
	if err := json.Unmarshal(next.Body.Bytes(), &cards); err != nil {
		t.Fatal(err)
	}
	if len(cards) != 2 || cards[0].Run != "agent-001" || !slices.Equal(cards[0].WaitingIDs, []string{"first", "second"}) ||
		cards[1].Run != e.manifest.ID || !slices.Equal(cards[1].WaitingIDs, []string{"second"}) ||
		!cards[1].Unread || cards[1].Ask == nil || cards[1].Ask.Unread {
		t.Fatal("read marks crossed runs or swallowed a different question")
	}
	if w := read(bearer, tag, http.StatusOK); w.Header().Get("ETag") != next.Header().Get("ETag") {
		t.Fatal("authenticated clients disagree about the same run's seen mark")
	}
	e.view.Usage.Cache = &cacheView{HitRatio: math.NaN()}
	if w := read(page, "*", http.StatusInternalServerError); w.Header().Get("ETag") != "" {
		t.Fatal("an encoding error must precede conditional validation")
	}
}

func TestListAgentsSummaryFollowsCurrentMembers(t *testing.T) {
	s, terms := agentListSnapshot(t, 1, 2)
	const run = "agent-000"
	e := s.agents.runs[run]
	at := e.snap.Agents[1].StatusAt
	e.snap.Agents[1].Ask = &model.Ask{ID: "prompt", Kind: "permission", Text: "Allow?", At: at}
	read := func(tag string, ask bool, modelName string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/agents?members=summary", nil)
		req.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		s.writeAgentList(w, req, terms, 1)
		var cards []agentSummaryCard
		if err := json.Unmarshal(w.Body.Bytes(), &cards); err != nil || w.Code != http.StatusOK || len(cards) != 1 || len(cards[0].Members) != 2 {
			t.Fatalf("expected a fresh summary: %d %v", w.Code, err)
		}
		if m := cards[0].Members[0]; m.Ask != ask || m.Model != modelName || (cards[0].Ask != nil) != ask {
			t.Fatalf("stale member or card after reconciliation: %+v", m)
		}
		return w.Header().Get("ETag")
	}
	tag := read("", true, "example")
	// PTY input reconciles the cached member without rebuilding the view.
	info := terms[run]
	info.InputAt = at.Add(time.Second)
	terms[run] = info
	tag = read(tag, false, "example")
	if !e.view.Members[0].Ask {
		t.Fatal("the request modified the cached roster")
	}
	info.InputAt = time.Time{}
	terms[run] = info
	tag = read(tag, true, "example")
	e.snap.Agents[1].Usage.Model = "new-model"
	e.snap.Revision = "changed"
	read(tag, true, "new-model")
}

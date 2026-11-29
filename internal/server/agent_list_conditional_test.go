package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// GET /api/agents lists every hosted run on each 200 ms event-burst reread.
// The ETag validates the complete encoded representation, so an unchanged
// team answers 304 and skips the re-encode; the tasks listing and the agent
// detail endpoint already follow the same contract.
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

package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/usagestats"
)

// feat/mew-borrow A3: an Agent (or the user's shell) reads the token usage
// through the CLI transport. The page's tz parameter is a write (the handler
// persists it as the user's observed zone), so the transport refuses it and
// the real handler never sees it.
func TestUsageSummaryThroughCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	var seen []string
	svc, err := usagestats.New(usagestats.Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"),
		Homes:     []usagestats.Home{},
		// The handler calls this on every read; an empty name is "no report" (usertz ignores it).
		ObserveTZ: func(tz string) {
			if tz != "" {
				seen = append(seen, tz)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, svc)
	root := filepath.Join(e.home, "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("usage", []string{root}, &ws)
	for name, caller := range map[string]cliCaller{
		"agent": {Run: "agent-usage", Workspace: ws.ID, Agent: true},
		"user":  {},
	} {
		t.Run(name, func(t *testing.T) {
			seen = nil
			ok := agentCLI(t, e, caller, "GET", "/api/usage/summary?days=3", nil)
			if ok.Status != http.StatusOK {
				t.Fatalf("read: %d %s", ok.Status, ok.Body)
			}
			var summary usagestats.Summary
			decodeAgentResponse(t, ok, &summary)
			if summary.Days != 3 || len(summary.Daily) != 3 || summary.Timezone == "" {
				t.Fatalf("summary shape: %+v", summary)
			}
			refreshed := agentCLI(t, e, caller, "GET", "/api/usage/summary?days=1&refresh=1", nil)
			if refreshed.Status != http.StatusOK {
				t.Fatalf("refresh=1 stays a read: %d %s", refreshed.Status, refreshed.Body)
			}
			if len(seen) != 0 {
				t.Fatalf("a plain read reported a zone: %v", seen)
			}
			bad := agentCLI(t, e, caller, "GET", "/api/usage/summary?days=3&tz=Asia%2FTokyo", nil)
			if bad.Status != http.StatusBadRequest || !strings.Contains(string(bad.Body), "tz") {
				t.Fatalf("tz must be refused: %d %s", bad.Status, bad.Body)
			}
			if len(seen) != 0 {
				t.Fatalf("the refused tz still reached the handler: %v", seen)
			}
		})
	}
	// The page's own request keeps reporting its zone (the daemon follows it).
	rec := e.do("GET", "/api/usage/summary?days=1&tz=Asia%2FTokyo", nil, bearer)
	if rec.Code != http.StatusOK || len(seen) != 1 || seen[0] != "Asia/Tokyo" {
		t.Fatalf("page read: %d, observed %v", rec.Code, seen)
	}
}

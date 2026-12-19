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
	home := t.TempDir()
	const a = `{"type":"event_msg","ordinal":5,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":2,"cached_input_tokens":4,"cache_write_input_tokens":2}}}}`
	const b = `{"type":"event_msg","ordinal":7,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"output_tokens":1,"cached_input_tokens":3,"cache_write_input_tokens":1}}}}`
	write(t, filepath.Join(home, "sessions", "rollout-root.jsonl"), strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"root","model":"A"}}`, a,
		`{"type":"turn_context","payload":{"model":"B"}}`, b, a, "",
	}, "\n"))
	config := filepath.Join(home, "config.json")
	write(t, config, `{"usage":{"pricing":{
		"A":{"input":1000000,"output":2000000,"cache_read":3000000,"cache_write":5000000},
		"B":{"input":11000000,"output":13000000,"cache_read":17000000,"cache_write":19000000}
	}}}`)
	var seen []string
	svc, err := usagestats.New(usagestats.Options{
		StateFile:  filepath.Join(t.TempDir(), "usage-stats.json"),
		ConfigFile: config,
		Homes:      []usagestats.Home{{Engine: "codex", Path: home}},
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
	t.Cleanup(svc.Close)
	e := newHandlerEnv(t, New, svc)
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
			if got := summary.Totals; got.Requests != 2 || got.Total != 20 || got.Cost == nil || *got.Cost != 146 || got.CostPartial {
				t.Fatalf("replay of ordinal 5 changed the bill: %+v", got)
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

			upOK := agentCLI(t, e, caller, "GET", "/api/usage/upstream?days=3", nil)
			if upOK.Status != http.StatusOK {
				t.Fatalf("upstream read: %d %s", upOK.Status, upOK.Body)
			}
			upRefresh := agentCLI(t, e, caller, "GET", "/api/usage/upstream?days=1&refresh=1", nil)
			if upRefresh.Status != http.StatusOK {
				t.Fatalf("upstream refresh=1 stays a read: %d %s", upRefresh.Status, upRefresh.Body)
			}
			if len(seen) != 0 {
				t.Fatalf("plain upstream read reported a zone: %v", seen)
			}
			upBad := agentCLI(t, e, caller, "GET", "/api/usage/upstream?days=3&tz=Pacific%2FHonolulu", nil)
			if upBad.Status != http.StatusBadRequest || !strings.Contains(string(upBad.Body), "tz") {
				t.Fatalf("upstream tz must be refused: %d %s", upBad.Status, upBad.Body)
			}
			if len(seen) != 0 {
				t.Fatalf("refused upstream tz still reached ObserveTZ: %v", seen)
			}
		})
	}
	// The page's own request keeps reporting its zone (the daemon follows it).
	seen = nil
	rec := e.do("GET", "/api/usage/summary?days=1&tz=Asia%2FTokyo", nil, bearer)
	if rec.Code != http.StatusOK || len(seen) != 1 || seen[0] != "Asia/Tokyo" {
		t.Fatalf("page read: %d, observed %v", rec.Code, seen)
	}
	seen = nil
	rec = e.do("GET", "/api/usage/upstream?days=1&tz=Pacific%2FHonolulu", nil, bearer)
	if rec.Code != http.StatusOK || len(seen) != 1 || seen[0] != "Pacific/Honolulu" {
		t.Fatalf("page upstream read: %d, observed %v", rec.Code, seen)
	}
}

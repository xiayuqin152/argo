package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The workspace terminal search endpoint is a thin, validated bridge to ptyd:
// it returns the daemon's grouped matches (including exited terminals) and
// turns client mistakes into 400s instead of an empty list.
func TestSearchTerminalsEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	var created struct {
		Workspace wsView `json:"workspace"`
	}
	e.api(http.MethodPost, "/api/projects", map[string]any{"name": "搜索", "path": a}, &created)
	w := created.Workspace
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{
		"ws": w.ID, "cwd": a, "context": "root:" + a, "title": "alpha",
		"command": []string{"/bin/sh", "-c", "printf 'alpha NEEDLE\\n'; exec sleep 30"},
	}, &term)
	t.Cleanup(func() { e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil) })

	var res struct {
		Terminals []struct {
			ID      string `json:"id"`
			Title   string `json:"title"`
			Alive   bool   `json:"alive"`
			Matches []struct {
				Offset int64    `json:"offset"`
				Line   int      `json:"line"`
				Column int      `json:"column"`
				Text   string   `json:"text"`
				Ranges [][2]int `json:"ranges"`
				Match  string   `json:"match"`
				Alt    bool     `json:"alt"`
			} `json:"matches"`
		} `json:"terminals"`
		Truncated bool  `json:"truncated"`
		Ms        int64 `json:"ms"`
	}
	var got bool
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		e.api(http.MethodGet, "/api/terminals/search?ws="+w.ID+"&q=needle", nil, &res)
		if len(res.Terminals) == 1 && len(res.Terminals[0].Matches) == 1 {
			got = true
			break
		}
	}
	if !got {
		t.Fatalf("search did not see the terminal: %+v", res)
	}
	m := res.Terminals[0].Matches[0]
	if res.Terminals[0].ID != term.ID || res.Terminals[0].Title != "alpha" || !res.Terminals[0].Alive {
		t.Fatalf("terminal group = %+v", res.Terminals[0])
	}
	if m.Text != "alpha NEEDLE" || m.Column != 6 || m.Ranges[0] != [2]int{6, 12} || m.Match != "NEEDLE" || m.Offset <= 0 {
		t.Fatalf("match = %+v", m)
	}

	// Case sensitivity and regular expressions are server-side.
	e.api(http.MethodGet, "/api/terminals/search?ws="+w.ID+"&q=needle&caseSensitive=1", nil, &res)
	if len(res.Terminals) != 0 {
		t.Fatalf("case-sensitive search returned %+v", res.Terminals)
	}
	e.api(http.MethodGet, "/api/terminals/search?ws="+w.ID+"&q="+url.QueryEscape("N[AE]+DLE")+"&regex=1", nil, &res)
	if len(res.Terminals) != 1 {
		t.Fatalf("regex search returned %+v", res.Terminals)
	}

	// A page that gave up (newer search, closed box) aborts the request; its
	// context reaches ptyd and nothing is answered.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := e.do(http.MethodGet, "/api/terminals/search?ws="+w.ID+"&q=needle", nil, bearer, func(r *http.Request) { *r = *r.WithContext(ctx) }); r.Body.Len() != 0 {
		t.Fatalf("aborted search answered %d %s", r.Code, r.Body)
	}

	// Client mistakes are explicit 400s with Chinese messages.
	for _, target := range []string{
		"/api/terminals/search?ws=" + w.ID + "&q=needle&scope=other",
		"/api/terminals/search?ws=" + w.ID,
		"/api/terminals/search?ws=" + w.ID + "&q=" + url.QueryEscape("([") + "&regex=1",
		"/api/terminals/search?q=needle",
		"/api/terminals/search?ws=" + w.ID + "&q=needle&limit=-1",
	} {
		r := e.do(http.MethodGet, target, nil, bearer)
		if r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "error") {
			t.Fatalf("%s: %d %s", target, r.Code, r.Body)
		}
	}
}

// FT10-01: scope=all searches every workspace, the current one first, under
// one shared limit; each terminal keeps its workspace id for grouping.
func TestSearchTerminalsAllWorkspaces(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	var ids []string
	mk := func(name, path string) string {
		var created struct {
			Workspace wsView `json:"workspace"`
		}
		e.api(http.MethodPost, "/api/projects", map[string]any{"name": name, "path": path}, &created)
		var term terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{
			"ws": created.Workspace.ID, "cwd": path, "context": "root:" + path, "title": name,
			"command": []string{"/bin/sh", "-c", "printf 'NEEDLE one\\nNEEDLE two\\n'; exec sleep 30"},
		}, &term)
		ids = append(ids, term.ID)
		return created.Workspace.ID
	}
	first, second := mk("甲", a), mk("乙", b)
	t.Cleanup(func() {
		for _, id := range ids {
			e.api(http.MethodDelete, "/api/terminals/"+id, nil, nil)
		}
	})
	type result struct {
		Terminals []struct {
			ID      string     `json:"id"`
			WS      string     `json:"ws"`
			Total   int        `json:"total"`
			Matches []struct{} `json:"matches"`
		} `json:"terminals"`
		Truncated        bool `json:"truncated"`
		TerminalsMatched int  `json:"terminalsMatched"`
	}
	search := func(target string, want int) result {
		var res result
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			res = result{}
			e.api(http.MethodGet, target, nil, &res)
			n := 0
			for _, term := range res.Terminals {
				n += len(term.Matches)
			}
			if n == want {
				break
			}
		}
		return res
	}
	wsOf := func(res result) (out []string) {
		for _, term := range res.Terminals {
			out = append(out, term.WS)
		}
		return out
	}
	if got := wsOf(search("/api/terminals/search?ws="+second+"&q=needle&scope=all", 4)); strings.Join(got, ",") != second+","+first {
		t.Fatalf("all-workspace order = %v, want current (%s) first then %s", got, second, first)
	}
	if got := wsOf(search("/api/terminals/search?ws="+second+"&q=needle", 2)); strings.Join(got, ",") != second {
		t.Fatalf("default scope searched %v, want only %s", got, second)
	}
	// FT168-01: the limit is shared coverage first: with room for two
	// matches each workspace's terminal shows one, and both are counted.
	res := search("/api/terminals/search?ws="+first+"&q=needle&scope=all&limit=2", 2)
	if got := wsOf(res); strings.Join(got, ",") != first+","+second || !res.Truncated || res.TerminalsMatched != 2 {
		t.Fatalf("limited all-workspace search = %v truncated=%v matched=%d", got, res.Truncated, res.TerminalsMatched)
	}
	// id= asks for one terminal's matches only: the right workspace finds
	// it, another workspace has no such terminal.
	if one := search("/api/terminals/search?ws="+second+"&q=needle&id="+ids[1], 2); len(one.Terminals) != 1 || one.Terminals[0].ID != ids[1] || one.Terminals[0].Total != 2 {
		t.Fatalf("one-terminal search = %+v", one)
	}
	var none result
	e.api(http.MethodGet, "/api/terminals/search?ws="+second+"&q=needle&id="+ids[0], nil, &none)
	if len(none.Terminals) != 0 {
		t.Fatalf("id from another workspace answered %+v", none)
	}
}

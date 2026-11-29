package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/statefile"
)

func searches(at time.Time, prefix string, ran ...bool) model.SearchStats {
	var w model.SearchStats
	for i, r := range ran {
		w.Recent = append(w.Recent, model.Search{ID: fmt.Sprintf("%s%d", prefix, i), At: at.Add(time.Duration(i) * time.Minute), Ran: r})
	}
	return w
}

// FT101-01: a profile is marked when its latest searches all ran none, in
// the last 14 days. BG185-02: the record belongs to one profile (command
// plus arguments): another profile on the same command is not marked, and a
// task member counts for its own profile, not the lead's.
func TestSearchLedgerMarksTrailingEmptySearches(t *testing.T) {
	now := time.Now()
	recent := now.Add(-time.Hour)
	cases := []struct {
		name    string
		agents  []model.Agent // the run's profile is "DSCC Flash" (command dscc --model flash)
		profile string        // the listed profile
		want    *webSearchView
	}{
		{name: "three empty", agents: []model.Agent{{WebSearch: searches(recent, "a", false, false, false)}}, profile: "DSCC Flash",
			want: &webSearchView{Recent: 3, Empty: 3, Unavailable: true}},
		{name: "two empty", agents: []model.Agent{{WebSearch: searches(recent, "a", true, false, false)}}, profile: "DSCC Flash",
			want: &webSearchView{Recent: 3, Empty: 2}},
		{name: "latest ran", agents: []model.Agent{{WebSearch: searches(recent, "a", false, false, false, true)}}, profile: "DSCC Flash",
			want: &webSearchView{Recent: 4}},
		{name: "same command, other profile", agents: []model.Agent{{WebSearch: searches(recent, "a", false, false, false)}}, profile: "DSCC"},
		{name: "task member counts for its profile", agents: []model.Agent{{ID: "lead"}, {Kind: "task:mycc", Profile: "Kiro CC", WebSearch: searches(recent, "k", false, false, false)}}, profile: "Kiro CC",
			want: &webSearchView{Recent: 3, Empty: 3, Unavailable: true}},
		{name: "task member not the lead's", agents: []model.Agent{{ID: "lead"}, {Kind: "task:mycc", Profile: "Kiro CC", WebSearch: searches(recent, "k", false, false, false)}}, profile: "DSCC Flash"},
		{name: "task record without a profile", agents: []model.Agent{{ID: "lead"}, {Kind: "task:mycc", WebSearch: searches(recent, "k", false, false, false)}}, profile: "DSCC Flash"},
		{name: "older than the window", agents: []model.Agent{{WebSearch: searches(now.Add(-15*24*time.Hour), "a", false, false, false)}}, profile: "DSCC Flash"},
		{name: "no searches", agents: []model.Agent{{ID: "lead"}}, profile: "DSCC Flash"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			l := newSearchLedger()
			l.write = func(string, []byte) error { return nil }
			snap := model.Snapshot{Agents: c.agents}
			l.observe("DSCC Flash", snap)
			l.observe("DSCC Flash", snap) // a rebuilt view sees the same calls again
			got := l.view(c.profile, now)
			if (got == nil) != (c.want == nil) {
				t.Fatalf("view = %+v, want %+v", got, c.want)
			}
			if got != nil && (got.Recent != c.want.Recent || got.Empty != c.want.Empty || got.Unavailable != c.want.Unavailable) {
				t.Fatalf("view = %+v, want %+v", got, c.want)
			}
		})
	}
}

// BG185-01 (D68): web-search.json is a registered cache kind at version 1.
func TestSearchLedgerIsARegisteredCache(t *testing.T) {
	for _, k := range statefile.Kinds() {
		if k.Name == "web-search" {
			if !k.Cache || k.Root != statefile.StateRoot || k.Glob != "web-search.json" || k.Current != 1 || k.Text != statefile.NoText {
				t.Fatalf("kind = %+v", *k)
			}
			return
		}
	}
	t.Fatal("web-search is not registered")
}

// The record survives a restart and is saved at its version. A failed save
// is retried by the next read and leaves neither a file nor a temp file. A
// file this build cannot use (another version, the unversioned round-1
// shape, broken bytes) is rebuilt: never set aside, replaced by the next save.
func TestSearchLedgerSaveRetriesAndRebuilds(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path, err := searchLedgerPath()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	observe := func(l *searchLedger, prefix string) {
		l.observe("DSCC", model.Snapshot{Agents: []model.Agent{{WebSearch: searches(now.Add(-time.Minute), prefix, false, false, false)}}})
	}
	l := newSearchLedger()
	fail := true
	l.write = func(p string, b []byte) error {
		if fail {
			return errors.New("disk full")
		}
		return statefile.WriteAtomic(p, b)
	}
	observe(l, "a")
	if v := l.view("DSCC", now); v == nil || !v.Unavailable {
		t.Fatalf("view after a failed save = %+v", v)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 0 {
		t.Fatalf("failed save left %v", entries)
	}
	fail = false
	l.view("DSCC", now)
	if v := newSearchLedger().view("DSCC", now); v == nil || v.Empty != 3 {
		t.Fatalf("after restart = %+v", v)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"version":1`) {
		t.Fatalf("saved without its version: %s", b)
	}
	for _, stale := range []string{
		`{"version":2,"profiles":{"DSCC":[{"ID":"z","At":"` + now.Format(time.RFC3339) + `","Ran":false}]}}`,
		`{"DSCC":[{"ID":"z","At":"` + now.Format(time.RFC3339) + `","Ran":false}]}`,
		`{`,
	} {
		if err := os.WriteFile(path, []byte(stale), 0600); err != nil {
			t.Fatal(err)
		}
		l := newSearchLedger()
		if v := l.view("DSCC", now); v != nil {
			t.Fatalf("%s: stale record used: %+v", stale, v)
		}
		observe(l, "b")
		l.view("DSCC", now)
		if b, _ := os.ReadFile(path); !strings.HasPrefix(string(b), `{"version":1,`) || strings.Contains(string(b), `"z"`) {
			t.Fatalf("%s: not rebuilt: %s", stale, b)
		}
		if matches, _ := filepath.Glob(path + ".*"); len(matches) != 0 {
			t.Fatalf("%s: a cache was set aside: %v", stale, matches)
		}
	}
}

// End to end through the real transcript parser: the team view counts the
// run's empty searches and the profile list marks its profile.
func TestWebSearchReachesTeamViewAndProfiles(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Route CC","engine":"claude","command":"true"}]}`)
	m := model.Manifest{Version: 1, ID: "search-run", Created: time.Now(), CWD: e.home, WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Name: "Route CC", Command: "true", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for i := range 3 {
		at := time.Now().Add(time.Duration(i-10) * time.Second).UTC().Format(time.RFC3339Nano)
		id := fmt.Sprintf("call_0%d", i)
		lines = append(lines,
			`{"type":"assistant","timestamp":"`+at+`","uuid":"a`+id+`","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"`+id+`","name":"WebSearch","input":{"query":"orca release"}}]}}`,
			`{"type":"user","timestamp":"`+at+`","uuid":"u`+id+`","message":{"role":"user","content":[{"tool_use_id":"`+id+`","type":"tool_result","content":"Web search results"}]},"toolUseResult":{"query":"orca release","results":["I'll search."],"durationSeconds":2.6,"searchCount":0}}`)
	}
	transcript := filepath.Join(e.home, "root.jsonl")
	write(t, transcript, strings.Join(lines, "\n")+"\n")
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "root", Transcript: transcript}); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "Route CC", Engine: "claude"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "ws", CWD: e.home, Command: []string{"/bin/sh", "-c", "read ignored"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })
	var team struct {
		WebSearch *searchView `json:"webSearch"`
	}
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	if team.WebSearch == nil || team.WebSearch.Known != 3 || team.WebSearch.Empty != 3 {
		t.Fatalf("team webSearch = %+v", team.WebSearch)
	}
	var profiles []profileView
	e.api(http.MethodGet, "/api/agents/profiles", nil, &profiles)
	for _, p := range profiles {
		if p.Name == "Route CC" {
			if p.WebSearch == nil || !p.WebSearch.Unavailable || p.WebSearch.Empty != 3 {
				t.Fatalf("profile webSearch = %+v", p.WebSearch)
			}
			return
		}
	}
	t.Fatalf("profile missing: %+v", profiles)
}

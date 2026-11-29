package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"loom/internal/digest"
	"loom/internal/usagestats"
	"loom/internal/usertz"
	"loom/internal/workspace"
)

// BG65-01: the review keeps the user's zone (US-07) after the digest-ledger
// merge: settings and 「今天」 follow the zone, and a report request's tz=
// reaches it; time.Local (the dev box, often UTC) is never the answer.
func TestNewDigestFollowsTheUserZone(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	zone, err := usertz.Open(filepath.Join(base, "tz.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := newDigest(&features{zone: zone})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.Register(mux)
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/digest?tz=Pacific/Kiritimati", nil))
	if got := svc.Settings().Timezone; got != "Pacific/Kiritimati" {
		t.Fatalf("observed zone: settings timezone = %q", got)
	}
	if _, err := zone.SetManual("Asia/Tokyo"); err != nil {
		t.Fatal(err)
	}
	if got := svc.Settings().Timezone; got != "Asia/Tokyo" {
		t.Fatalf("manual zone: settings timezone = %q", got)
	}
}

// BG61-03 through the real usage scanner: a workspace's review counts a
// call made in a task worktree that is gone and outside the workspace
// roots, and still leaves out other workspaces' calls.
func TestDigestUsageCountsTheWorkspacesRemovedTaskWorktree(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	wt := filepath.Join(base, "worktrees", "gone") // removed: never created
	rec := func(id, cwd string, input int) string {
		return `{"type":"assistant","timestamp":"2026-11-02T10:00:00+08:00","cwd":"` + cwd + `","uuid":"u-` + id +
			`","message":{"id":"` + id + `","model":"m","usage":{"input_tokens":` + strconv.Itoa(input) + `,"output_tokens":0}}}` + "\n"
	}
	if err := os.MkdirAll(filepath.Join(claude, "projects", "-w"), 0700); err != nil {
		t.Fatal(err)
	}
	body := rec("a", filepath.Join(base, "ws", "repo"), 100) + rec("b", wt, 20) + rec("c", filepath.Join(base, "elsewhere"), 7)
	if err := os.WriteFile(filepath.Join(claude, "projects", "-w", "s.jsonl"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC) }
	usage, err := usagestats.New(usagestats.Options{
		StateFile: filepath.Join(base, "state.json"), ConfigFile: filepath.Join(base, "cfg.json"),
		Location: time.UTC, Now: now, Homes: []usagestats.Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
		Projects: func() ([]usagestats.Project, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := usage.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	in := digest.Input{
		Window: digest.Window{From: now().Add(-6 * time.Hour), To: now(), Loc: time.UTC},
		Tasks:  []digest.Agent{{ID: "t", WorkspaceID: "w1", Dirs: []string{wt}}, {ID: "x", WorkspaceID: "w2", Dirs: []string{filepath.Join(base, "elsewhere")}}},
	}
	var asked []string
	rootsOf := func(ws string) ([]workspace.Root, error) {
		asked = append(asked, ws)
		return []workspace.Root{{Path: filepath.Join(base, "ws")}}, nil
	}
	got, err := digestUsage(rootsOf, usage, in, "w1")
	if err != nil || got.Input != 120 || !reflect.DeepEqual(asked, []string{"w1"}) {
		t.Fatalf("workspace usage = %d (%v), roots asked for %v; want 120 (repo + removed worktree)", got.Input, err, asked)
	}
	if _, err := digestUsage(func(string) ([]workspace.Root, error) { return nil, os.ErrNotExist }, usage, in, "w1"); err == nil {
		t.Fatal("a missing workspace must be an error")
	}
}

// FT24-03 through the real usage scanner: a run's own session counts on its
// Agent row and in 「最多的 5 个 Agent」; a session no run maps to lands in
// 「其他」 under its cwd.
func TestDigestUsagePerAgentAndOther(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	dir := filepath.Join(claude, "projects", "-w")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rec := func(id, cwd string, out int) string {
		return `{"type":"assistant","timestamp":"2026-11-02T10:00:00+08:00","cwd":"` + cwd + `","uuid":"u-` + id +
			`","message":{"id":"` + id + `","model":"m","usage":{"input_tokens":10,"output_tokens":` + strconv.Itoa(out) + `}}}` + "\n"
	}
	runSID, extSID := "5f0c6a7e-2222-4000-8000-000000000301", "5f0c6a7e-2222-4000-8000-000000000302"
	mine, theirs := filepath.Join(base, "ws"), filepath.Join(base, "home", "scratch")
	for sid, body := range map[string]string{runSID: rec("a", mine, 70), extSID: rec("b", theirs, 5)} {
		if err := os.WriteFile(filepath.Join(dir, sid+".jsonl"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	now := func() time.Time { return time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC) }
	usage, err := usagestats.New(usagestats.Options{
		StateFile: filepath.Join(base, "state.json"), ConfigFile: filepath.Join(base, "cfg.json"),
		Location: time.UTC, Now: now, UserHome: filepath.Join(base, "home"),
		Homes:    []usagestats.Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
		Projects: func() ([]usagestats.Project, error) { return nil, nil },
		Runs: func() ([]usagestats.Run, error) {
			return []usagestats.Run{{ID: "r1", Workspace: "w1", CLI: "dscc", Engine: "claude", Sessions: []string{runSID}, Title: "修登录"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := usage.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	in := digest.Input{
		Window: digest.Window{From: now().Add(-6 * time.Hour), To: now(), Loc: time.UTC},
		Agents: []digest.Agent{{ID: "r1", Title: "修登录", WorkspaceID: "w1", State: digest.StateDone, Closed: true,
			Started: now().Add(-3 * time.Hour), Ended: now().Add(-time.Hour)}},
	}
	in.Usage, err = digestUsage(nil, usage, in, "")
	if err != nil {
		t.Fatal(err)
	}
	r := digest.Build(in, now())
	row := r.Workspaces[0].Agents[0]
	if row.OutputTokens == nil || *row.OutputTokens != 70 {
		t.Fatalf("agent row output = %v, want 70", row.OutputTokens)
	}
	top := r.Usage.ByAgent
	if len(top) != 1 || top[0].ID != "r1" || top[0].Session != runSID || !top[0].Closed || top[0].DurationSec != 7200 {
		t.Fatalf("top agents = %+v", top)
	}
	if o := r.Usage.Other; o == nil || o.Output != 5 || len(o.Dirs) != 1 || o.Dirs[0].Name != "~/scratch" {
		t.Fatalf("other = %+v", o)
	}
}

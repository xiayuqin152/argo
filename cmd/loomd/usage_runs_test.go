package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	agentstore "loom/internal/agent/store"
	"loom/internal/tpsmeter"
	"loom/internal/usagestats"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// FT143-03: the usage statistics name each run's worktree from its
// workspace's roots (the sidebar's place) and date it by its manifest, so
// same-titled runs can be told apart.
func TestUsageRunsCarryPlaceAndStart(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	for _, n := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(n, filepath.Join(base, n))
	}
	a, b := filepath.Join(base, "wt", "feat-a"), filepath.Join(base, "wt", "feat-b")
	for _, d := range []string{filepath.Join(a, "sub"), b} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	ws, err := workspacetest.Create(store, "tags", []workspace.Root{{Path: a, Name: "feat-a", Kind: "folder"}, {Path: b, Name: "feat-b", Kind: "folder"}})
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 11, 6, 7, 41, 0, 0, time.UTC)
	home := filepath.Join(base, "native")
	for id, cwd := range map[string]string{"r1": filepath.Join(a, "sub"), "r2": b, "r3": filepath.Join(base, "elsewhere")} {
		m := model.Manifest{Version: 1, ID: id, Created: created, CWD: cwd, WorkspaceID: ws.ID, NativeHome: home, Profile: model.Profile{Name: "dscc", Engine: "claude"}, Title: "fix-card"}
		if err := agentstore.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := usageRuns(store)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range runs {
		if len(r.Sessions) != 0 {
			t.Fatalf("%s has no native session, got %q", r.ID, r.Sessions)
		}
		if r.NativeHome != home {
			t.Fatalf("%s native home = %q, want %q", r.ID, r.NativeHome, home)
		}
		if !r.Started.Equal(created) {
			t.Fatalf("%s started %v", r.ID, r.Started)
		}
		got[r.ID] = r.Place
	}
	if got["r1"] != "feat-a" || got["r2"] != "feat-b" || got["r3"] != "" || len(got) != 3 {
		t.Fatalf("places = %v", got)
	}
	// tpsAgents only needs names: no workspace store, every run, no place.
	if runs, err := usageRuns(nil); err != nil || len(runs) != 3 || runs[0].Place != "" {
		t.Fatalf("without a store: %+v %v", runs, err)
	}
}

func TestUsageRunsBindingFallbackAndLiveUpdate(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	for _, n := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(n, filepath.Join(base, n))
	}
	created := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	manifests := []model.Manifest{
		{
			Version:       1,
			ID:            "run-bound",
			Created:       created,
			CWD:           base,
			Profile:       model.Profile{Name: "claude", Engine: "claude"},
			RootSessionID: "root-1",
			Transcript:    "/tmp/root-1.jsonl",
			Title:         "bound",
		},
		{
			Version:       1,
			ID:            "run-missing-binding",
			Created:       created,
			CWD:           base,
			Profile:       model.Profile{Name: "claude", Engine: "claude"},
			RootSessionID: "root-2",
			Transcript:    "/tmp/root-2.jsonl",
			Title:         "missing",
		},
		{
			Version:       1,
			ID:            "run-empty-binding",
			Created:       created,
			CWD:           base,
			Profile:       model.Profile{Name: "codex", Engine: "codex"},
			RootSessionID: "root-3",
			Transcript:    "/tmp/root-3.jsonl",
			Title:         "empty",
		},
	}
	for _, m := range manifests {
		if err := agentstore.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := agentstore.Write("run-bound", "binding.json", providers.Binding{
		SessionID:  "bound-1",
		Transcript: "/tmp/bound-1.jsonl",
	}); err != nil {
		t.Fatal(err)
	}
	if err := agentstore.Write("run-empty-binding", "binding.json", providers.Binding{Transcript: filepath.Join(base, "ignored.jsonl")}); err != nil {
		t.Fatal(err)
	}

	byID := func() map[string]usagestats.Run {
		t.Helper()
		runs, err := usageRuns(nil)
		if err != nil {
			t.Fatalf("usageRuns: %v", err)
		}
		out := make(map[string]usagestats.Run, len(runs))
		for _, r := range runs {
			out[r.ID] = r
		}
		return out
	}

	got := byID()
	if b := got["run-bound"]; !slices.Equal(b.Sessions, []string{"bound-1", "root-1"}) || b.Transcript != "/tmp/bound-1.jsonl" {
		t.Fatalf("run-bound = %+v", b)
	}
	if b := got["run-missing-binding"]; !slices.Equal(b.Sessions, []string{"root-2"}) || b.Transcript != "/tmp/root-2.jsonl" {
		t.Fatalf("run-missing-binding = %+v", b)
	}
	if b := got["run-empty-binding"]; !slices.Equal(b.Sessions, []string{"root-3"}) || b.Transcript != "/tmp/root-3.jsonl" {
		t.Fatalf("run-empty-binding = %+v", b)
	}

	// Updating binding.json atomically via agentstore.Write must be observed immediately.
	if err := agentstore.Write("run-bound", "binding.json", providers.Binding{
		SessionID:  "bound-2",
		Transcript: "/tmp/bound-2.jsonl",
	}); err != nil {
		t.Fatal(err)
	}
	if err := agentstore.Write("run-missing-binding", "binding.json", providers.Binding{SessionID: "root-2"}); err != nil {
		t.Fatal(err)
	}
	if err := agentstore.Write("run-empty-binding", "binding.json", providers.Binding{SessionID: "bound-3"}); err != nil {
		t.Fatal(err)
	}
	got2 := byID()
	if b := got2["run-bound"]; !slices.Equal(b.Sessions, []string{"bound-2", "root-1"}) || b.Transcript != "/tmp/bound-2.jsonl" {
		t.Fatalf("run-bound after update = %+v", b)
	}
	if b := got2["run-missing-binding"]; !slices.Equal(b.Sessions, []string{"root-2"}) || b.Transcript != "/tmp/root-2.jsonl" {
		t.Fatalf("ID-only binding lost the recorded launch path: %+v", b)
	}
	if b := got2["run-empty-binding"]; !slices.Equal(b.Sessions, []string{"bound-3", "root-3"}) || b.Transcript != "" || b.RootTranscript != "/tmp/root-3.jsonl" {
		t.Fatalf("new session must leave the recorded path with the launch ID: %+v", b)
	}
}

func TestUsageRunsCodexPathOnlyBinding(t *testing.T) {
	if isolate(t) {
		return
	}
	base, err := filepath.EvalSymlinks(cliHome(t))
	if err != nil {
		t.Fatal(err)
	}
	const root = "aaaaaaaa-0000-0000-0000-000000000001"
	const current = "aaaaaaaa-0000-0000-0000-000000000002"
	const archived = "aaaaaaaa-0000-0000-0000-000000000003"
	const child = "aaaaaaaa-0000-0000-0000-000000000004"
	home, other := filepath.Join(base, "native"), filepath.Join(base, "other")
	files := map[string]usagestats.Home{}
	rollout := func(dir, folder, id, extra string) string {
		path := filepath.Join(dir, folder, "rollout-"+id+".jsonl")
		writeFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q%s}}`+"\n", id, extra), 0600)
		files[path] = usagestats.Home{Engine: "codex", Path: dir}
		return path
	}
	launch := rollout(home, "sessions", root, "")
	live := rollout(home, "sessions", current, "")
	archive := rollout(home, "archived_sessions", archived, "")
	foreign := rollout(other, "sessions", root, "")
	member := rollout(home, "sessions", child, `,"source":{"subagent":{"thread_spawn":{}}}`)
	// The launch path is the only record of this run's home.
	m := model.Manifest{Version: 1, ID: "codex-run", Profile: model.Profile{Engine: "codex"}, RootSessionID: root, Transcript: launch}
	if err := agentstore.Create(m); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		sessions   []string
		transcript string
		rejected   bool
	}{
		{"current", live, []string{current, root}, live, false},
		{"archived", archive, []string{archived, root}, archive, false},
		{"foreign copy", foreign, []string{root}, launch, true},
		{"subagent", member, []string{root}, launch, true},
		{"explicitly empty", "", []string{root}, launch, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := agentstore.Write(m.ID, "binding.json", providers.Binding{Transcript: tc.path}); err != nil {
				t.Fatal(err)
			}
			runs, err := usageRuns(nil)
			if err != nil || len(runs) != 1 {
				t.Fatalf("usageRuns = %+v, %v", runs, err)
			}
			if r := runs[0]; !slices.Equal(r.Sessions, tc.sessions) || r.Transcript != tc.transcript || r.RootTranscript != launch {
				t.Fatalf("usage binding = %+v", r)
			}
			owners := usagestats.RunsForTranscripts(runs, files)
			if len(owners) != len(tc.sessions) || owners[launch].ID != m.ID || owners[tc.transcript].ID != m.ID {
				t.Fatalf("transcript owners = %+v", owners)
			}
			if tc.rejected {
				if b := providers.BindExplicit(m); b != (providers.Binding{}) {
					t.Fatalf("rejected path acquired a native binding: %+v", b)
				}
			}
		})
	}
}

// A run moved its binding to another home. Its launch session also exists
// there, under a different run. Exercise the same manifests and transcripts
// through both readers, including profile discovery and a symlinked home.
func TestUsageRunsAcrossHomes(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	a, b, alias := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "alias")
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("CLAUDE_CONFIG_DIR", a)
	t.Setenv("CODEX_HOME", filepath.Join(base, "none"))
	t.Setenv("LOOM_CLI_PATH", base)
	t.Setenv("PATH", base)
	t.Cleanup(providers.WaitDetectedCLIs)
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const root, current = "aaaaaaaa-0000-0000-0000-000000000001", "aaaaaaaa-0000-0000-0000-000000000002"
	now := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute + 20*time.Second)
	record := func(home, sid, message string, tokens int) string {
		path := filepath.Join(home, "projects", "-work", sid+".jsonl")
		write(path, fmt.Sprintf(`{"type":"user","timestamp":"%s"}
{"type":"assistant","timestamp":"%s","message":{"id":"%s","model":"A","usage":{"output_tokens":%d}}}
`, now.Add(-10*time.Second).Format(time.RFC3339), now.Format(time.RFC3339), message, tokens))
		return path
	}
	launch := record(a, root, "first", 40)
	live := record(b, current, "second", 30)
	other := record(b, root, "independent", 20)
	if err := os.Symlink(b, alias); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(base, "config", "loom", "config.json"), fmt.Sprintf(
		`{"profiles":[{"name":"custom","command":"customcc","engine":"claude","native_home":%q}]}`, alias))
	for _, m := range []model.Manifest{
		{Version: 1, ID: "old", Created: now.Add(-time.Minute), Title: "old", RootSessionID: root,
			Profile: model.Profile{Engine: "claude", Name: "custom", NativeHome: alias}},
		{Version: 1, ID: "new", Created: now, Title: "new", RootSessionID: root, NativeHome: a,
			Transcript: launch, Profile: model.Profile{Engine: "claude", Name: "moving"}},
	} {
		if err := agentstore.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := agentstore.Write("new", "binding.json", providers.Binding{SessionID: current, Transcript: live}); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	usage, err := usagestats.New(usagestats.Options{Now: clock, Location: time.UTC, Runs: func() ([]usagestats.Run, error) { return usageRuns(nil) }})
	if err != nil {
		t.Fatal(err)
	}
	defer usage.Close()
	if err := usage.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	sum := usage.Summary(1)
	if sum.Today.Output != 90 || sum.Today.Requests != 3 || len(sum.ByAgent) != 2 ||
		sum.ByAgent[0].Run != "new" || sum.ByAgent[0].Output != 70 || sum.ByAgent[1].Run != "old" || sum.ByAgent[1].Output != 20 {
		t.Errorf("cross-home bills = %+v warnings=%v", sum.ByAgent, sum.Warnings)
	}
	f := &features{usage: usage}
	meter := tpsmeter.New(tpsmeter.Options{Now: clock, Agents: f.tpsAgents})
	defer meter.Close()
	query := tpsmeter.HistoryQuery{Range: 10 * time.Second, Step: 10 * time.Second, Dim: tpsmeter.DimAgent}
	h := meter.History(t.Context(), query)
	if h.Rate.Rate != 9 || h.Stats.Requests != 3 || len(h.Lines) != 2 ||
		h.Lines[0].Run != "new" || h.Lines[0].Values[0] != 7 || h.Lines[1].Run != "old" || h.Lines[1].Values[0] != 2 {
		t.Errorf("cross-home rates = %+v total=%+v err=%s", h.Lines, h.Rate, h.AgentsError)
	}

	// The binding now uses the launch ID in b. Both explicit paths belong
	// to new, and the previous binding must stop contributing immediately.
	if err := agentstore.Write("new", "binding.json", providers.Binding{SessionID: root, Transcript: other}); err != nil {
		t.Fatal(err)
	}
	sum = usage.Summary(1)
	if sum.Today.Output != 90 || len(sum.ByCLI) != 2 || sum.ByCLI[0].Name != "moving" || sum.ByCLI[0].Output != 60 ||
		len(sum.ByAgent) != 2 || sum.ByAgent[0].Run != "new" || sum.ByAgent[0].Session != root ||
		sum.ByAgent[0].Output != 60 || sum.ByAgent[0].Requests != 2 || sum.ByAgent[1].Run != "" {
		t.Errorf("same-ID move: agents=%+v CLI=%+v", sum.ByAgent, sum.ByCLI)
	}
	h = meter.History(t.Context(), query)
	if len(h.Lines) != 2 || h.Lines[0].Run != "new" || h.Lines[0].Values[0] != 6 || h.Lines[1].Run != "" {
		t.Errorf("same-ID rates: %+v", h.Lines)
	}
}

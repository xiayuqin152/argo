package usagestats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDiscoverHomesWrapperKinds covers US-11 and US-04: a wrapper whose
// script names an existing home of its own is scanned under its name; one
// that sets no home shares the default home (and is listed on it, with its
// declared models); one whose home cannot be resolved stays uncovered.
func TestDiscoverHomesWrapperKinds(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CODEX_HOME_ALT", "")
	t.Setenv("PATH", filepath.Join(base, "bin"))
	t.Setenv("LOOM_CLI_PATH", filepath.Join(base, "noci"))
	for _, p := range []string{"bin", "noci", "home/.claude", "home/.codex-alt/jobs", "config/loom"} {
		if err := os.MkdirAll(filepath.Join(base, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	script := func(name, body string) {
		writeFile(t, filepath.Join(base, "bin", name), "#!/bin/sh\n"+body)
		if err := os.Chmod(filepath.Join(base, "bin", name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(base, "home", ".codex-alt", "jobs"), filepath.Join(base, "home", "jobs")); err != nil {
		t.Fatal(err)
	}
	script("codex-alt", "export CODEX_HOME=\"${CODEX_HOME_ALT:-$HOME/jobs/..}\"\nexec codex \"$@\"\n")
	script("mycc", "exec claude --model kiro \"$@\"\n")
	script("tmpcc", "export CLAUDE_CONFIG_DIR=\"$(mktemp -d)\"\nexec claude \"$@\"\n")
	writeFile(t, filepath.Join(base, "config", "loom", "config.json"), `{"profiles":[`+
		`{"name":"alt","engine":"codex","command":"codex-alt"},`+
		`{"name":"Native","engine":"codex","command":"codex"},`+
		`{"name":"Shell","engine":"codex","command":"codex","alias":true,"models":["vendor/x"]},`+
		`{"name":"kiro","engine":"claude","command":"mycc","models":["kiro/*"]},`+
		`{"name":"tmp","engine":"claude","command":"tmpcc"}]}`)

	homes, uncovered, warnings := discoverHomes()
	if len(warnings) != 0 {
		t.Fatalf("warnings: %v", warnings)
	}
	byPath := map[string]Home{}
	for _, h := range homes {
		byPath[h.Path] = h
	}
	alt := byPath[filepath.Join(base, "home", ".codex-alt")]
	if alt.Engine != "codex" || alt.Label != "alt" {
		t.Fatalf("codex-alt home not scanned: %+v", homes)
	}
	codex := byPath[filepath.Join(base, "home", ".codex")]
	if codex.Label != "Native" || len(codex.Wrappers) != 1 || codex.Wrappers[0].Name != "Shell" || codex.Wrappers[0].Command != "" {
		t.Fatalf("shell alias displaced native label or offered a file edit: %+v", codex)
	}
	if name, declared, _ := cliOf(&fileState{Engine: "codex"}, codex, Run{}, false, "vendor/x"); name != "Shell" || !declared {
		t.Fatalf("lost model attribution for an alias sharing the native home: %q", name)
	}
	claude := byPath[filepath.Join(base, "home", ".claude")]
	if len(claude.Wrappers) != 1 || claude.Wrappers[0].Name != "kiro" || len(claude.Wrappers[0].Models) != 1 || claude.Wrappers[0].Models[0] != "kiro/*" {
		t.Fatalf("shared default home: %+v", claude)
	}
	if len(uncovered) != 1 || uncovered[0].Name != "tmp" {
		t.Fatalf("uncovered: %+v", uncovered)
	}
}

func TestSessionOf(t *testing.T) {
	for _, tc := range []struct{ engine, path, want string }{
		{"claude", "/c/projects/-w/0a1b2c3d-1111-2222-3333-444455556666.jsonl", "0a1b2c3d-1111-2222-3333-444455556666"},
		{"claude", "/c/projects/-w/0a1b2c3d-1111-2222-3333-444455556666/subagents/agent-a1.jsonl", "0a1b2c3d-1111-2222-3333-444455556666"},
		{"claude", "/c/projects/-w/0a1b2c3d-1111-2222-3333-444455556666/subagents/workflows/wf_1/agent-a1.jsonl", "0a1b2c3d-1111-2222-3333-444455556666"},
		{"claude", "/c/projects/-w/0a1b2c3d-1111-2222-3333-444455556666/subagents/workflows/wf_1/journal.jsonl", ""},
		{"codex", "/x/sessions/2026/11/02/rollout-2026-11-02T10-00-00-019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b.jsonl", "019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b"},
		{"codex", "/x/sessions/2026/11/02/rollout-usage.jsonl", ""},
		{"claude", "/c/projects/-w/notes.jsonl", ""},
	} {
		if got := SessionOf(tc.engine, tc.path); got != tc.want {
			t.Errorf("%s %s: %q, want %q", tc.engine, tc.path, got, tc.want)
		}
	}
}

// TestAttributionBySessionRunAndDeclaredModel covers US-04 and US-08. On a
// home shared by wrapper CLIs, a session Argo started is its run's CLI, an
// external session whose model a wrapper declared is that wrapper (marked
// declared), and the rest is 「Claude 系（未区分）」. byAgent lists each run with
// its title and session, and external usage per cwd.
func TestAttributionBySessionRunAndDeclaredModel(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	dir := filepath.Join(claude, "projects", "-w")
	const runSID, extSID = "aaaaaaaa-0000-0000-0000-000000000001", "bbbbbbbb-0000-0000-0000-000000000002"
	writeFile(t, filepath.Join(dir, runSID+".jsonl"), claudeRecord("r1", "2026-11-02T10:00:00+08:00", "/work/proj-a", "deepseek-v4", 100, 10, 0, 0))
	writeFile(t, filepath.Join(dir, runSID, "subagents", "agent-x.jsonl"), claudeRecord("r2", "2026-11-02T10:01:00+08:00", "/work/proj-a", "deepseek-v4", 5, 0, 0, 0))
	writeFile(t, filepath.Join(dir, extSID+".jsonl"),
		claudeRecord("e1", "2026-11-02T11:00:00+08:00", "/work/other", "kiro/claude-opus-5-5", 40, 4, 0, 0)+
			claudeRecord("e2", "2026-11-02T11:01:00+08:00", "/work/other", "claude-opus-5-5", 20, 2, 0, 0))
	var asked []string
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"), Location: fixedNow().Location(), Now: fixedNow,
		Homes: []Home{
			{Path: claude, Engine: "claude", Label: "Claude Code", Wrappers: []Wrapper{{Name: "dscc"}, {Name: "mycc", Models: []string{"kiro/*"}}}},
			{Path: codex, Engine: "codex", Label: "Codex"},
		},
		Runs: func() ([]Run, error) {
			return []Run{{ID: "run-1", Workspace: "ws1", CLI: "dscc", Engine: "claude", Sessions: []string{runSID}}}, nil
		},
		AgentTitle: func(run string) string { asked = append(asked, run); return "改登录" },
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	svc.Summary(1) // queues the run's title (BG101-01)
	waitTitles(t, svc)
	sum := svc.Summary(1)
	cli := map[string]Rank{}
	for _, r := range sum.ByCLI {
		cli[r.Name] = r
	}
	if got := cli["dscc"]; got.Input != 105 || got.Declared {
		t.Errorf("run session: %+v", got)
	}
	if got := cli["mycc"]; got.Input != 40 || !got.Declared {
		t.Errorf("declared model: %+v", got)
	}
	if got := cli["Claude 系（未区分）"]; got.Input != 20 {
		t.Errorf("unattributed: %+v (all %+v)", got, sum.ByCLI)
	} else if got.Claim == nil || got.Claim.Engine != "claude" || len(got.Claim.Models) != 1 || got.Claim.Models[0].Name != "claude-opus-5-5" || got.Claim.Models[0].Input != 20 {
		t.Errorf("unattributed model detail: %+v", got.Claim)
	}
	for _, row := range sum.ByCLI {
		if row.Name != "Claude 系（未区分）" && row.Claim != nil {
			t.Errorf("classified row %s has claim detail: %+v", row.Name, row.Claim)
		}
	}
	if len(sum.ByAgent) != 2 {
		t.Fatalf("byAgent: %+v", sum.ByAgent)
	}
	run, ext := sum.ByAgent[0], sum.ByAgent[1]
	if run.Kind != "agent" || run.Run != "run-1" || run.Name != "改登录" || run.Workspace != "ws1" || run.Session != runSID || run.Engine != "claude" || run.CLI != "dscc" || run.Input != 105 || run.Requests != 2 {
		t.Errorf("run row: %+v", run)
	}
	if ext.Kind != "external" || ext.Name != "/work/other" || ext.Run != "" || ext.Input != 60 {
		t.Errorf("external row: %+v", ext)
	}
	if len(asked) != 1 {
		t.Errorf("titles asked for %v, want the one run with usage, once", asked)
	}

	// Saving an exact model into dscc's profile changes the next summary's
	// attribution without rescanning or duplicating the model's own bucket.
	svc.mu.Lock()
	home := svc.homeSet[homeKey{"claude", claude}]
	for i := range home.Wrappers {
		if home.Wrappers[i].Name == "dscc" {
			home.Wrappers[i].Models = []string{"claude-opus-5-5"}
		}
	}
	svc.homeSet[homeKey{"claude", claude}] = home
	svc.mu.Unlock()
	claimed := svc.Summary(1)
	byCLI := map[string]Rank{}
	for _, row := range claimed.ByCLI {
		byCLI[row.Name] = row
	}
	if got := byCLI["dscc"]; got.Input != 125 || !got.Declared || got.Claim != nil {
		t.Fatalf("claimed exact model: %+v", got)
	}
	if _, ok := byCLI["Claude 系（未区分）"]; ok {
		t.Fatalf("claimed model remains unclassified: %+v", claimed.ByCLI)
	}
	if got := byCLI["mycc"]; got.Input != 40 {
		t.Fatalf("exact claim captured a different model: %+v", got)
	}
}

func TestAttributionByNativeHome(t *testing.T) {
	base := t.TempDir()
	const sid = "019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b"
	const stamp = "2026-11-02T10:00:00+08:00"
	rollout := filepath.Join("sessions", "2026", "11", "02", "rollout-"+sid+".jsonl")
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	homes := []Home{
		{Engine: "codex", Path: a, Label: "home-a"},
		{Engine: "codex", Path: b, Label: "home-b"},
		{Engine: "codex", Path: filepath.Join(base, "c"), Label: "external"},
	}
	for i, tokens := range []int64{3_000_000, 2_000_000, 1_000_000} {
		writeFile(t, filepath.Join(homes[i].Path, rollout), codexTurn(stamp, base, "gpt-5")+codexTokens(stamp, tokens, 0, 0))
	}
	// An alias encountered first must not hide the named rollout or its
	// session binding, even when the profile enumeration order changes.
	links := filepath.Join(base, "0-links")
	if err := os.MkdirAll(filepath.Join(links, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(a, rollout), filepath.Join(links, "sessions", "copy.jsonl")); err != nil {
		t.Fatal(err)
	}
	homes = append([]Home{{Engine: "codex", Path: links, Label: "links"}}, homes...)
	appendFile(t, filepath.Join(a, rollout), line(map[string]any{"type": "event_msg", "timestamp": stamp,
		"payload": map[string]any{"type": "task_complete", "turn_id": "a", "error": map[string]any{"message": "429 Too Many Requests"}}}))
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config.json")
	writeFile(t, config, `{"usage":{"pricing":{"gpt-5":{"input":1}}}}`)
	svc, err := New(Options{
		StateFile: filepath.Join(base, "usage.json"), ConfigFile: config, Homes: homes,
		Location: fixedNow().Location(), Now: fixedNow,
		Runs: func() ([]Run, error) {
			return []Run{
				{ID: "new", CLI: "cli-b", Engine: "codex", Sessions: []string{sid}, NativeHome: b},
				{ID: "old", CLI: "cli-a", Engine: "codex", Sessions: []string{sid}, Transcript: filepath.Join(alias, rollout), NativeHome: b},
				{ID: "previous", CLI: "previous-b", Engine: "codex", Sessions: []string{sid}, Transcript: filepath.Join(b, rollout)},
				{ID: "unknown", CLI: "unbound", Engine: "codex", Sessions: []string{sid}},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	sum := svc.Summary(1)
	if sum.Totals.Cost == nil || *sum.Totals.Cost != 6 || sum.Totals.Requests != 3 {
		t.Fatalf("totals: %+v", sum.Totals)
	}
	if len(sum.ByAgent) != 3 || len(sum.ByCLI) != 3 {
		t.Fatalf("same session across homes: byAgent=%+v byCLI=%+v", sum.ByAgent, sum.ByCLI)
	}
	for i, want := range []struct {
		run, cli string
		cost     float64
	}{{"old", "cli-a", 3}, {"new", "cli-b", 2}, {"", "external", 1}} {
		agent, cli := sum.ByAgent[i], sum.ByCLI[i]
		if agent.Run != want.run || agent.Cost == nil || *agent.Cost != want.cost ||
			cli.Name != want.cli || cli.Cost == nil || *cli.Cost != want.cost {
			t.Errorf("want %+v, got agent=%+v cli=%+v", want, agent, cli)
		}
	}
	if got := svc.UpstreamStatus(1).ByCLI; len(got) != 1 || got[0].Name != "cli-a" || got[0].Requests != 1 {
		t.Errorf("upstream CLI: %+v", got)
	}
}

// TestRunsFailureKeepsHomeLabels: a run list that cannot be read is a
// warning; usage still counts under the home's label.
func TestRunsFailureKeepsHomeLabels(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	writeFile(t, filepath.Join(claude, "projects", "-w", "s.jsonl"), claudeRecord("a", "2026-11-02T10:00:00+08:00", "/w", "m1", 1, 0, 0, 0))
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"), Location: fixedNow().Location(), Now: fixedNow,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
		Runs:  func() ([]Run, error) { return nil, os.ErrPermission },
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	sum := svc.Summary(1)
	if len(sum.ByCLI) != 1 || sum.ByCLI[0].Name != "Claude Code" || sum.ByCLI[0].Input != 1 {
		t.Fatalf("byCli: %+v", sum.ByCLI)
	}
	found := false
	for _, w := range sum.Warnings {
		found = found || strings.Contains(w, "读取 Agent 记录失败")
	}
	if !found {
		t.Fatalf("warnings: %v", sum.Warnings)
	}
}

// TestOtherGroupsByTopLevelDirectory covers UD-10: usage outside every
// Project is listed per top-level directory: the first directory below the
// user's home (either spelling of a symlinked home), else the first path
// component. Only a directory below home that exists can be added as a
// Project.
func TestOtherGroupsByTopLevelDirectory(t *testing.T) {
	base := t.TempDir()
	realHome := filepath.Join(base, "srvdata", "u")
	for _, d := range []string{"style_demand/sub", "proj-a"} {
		if err := os.MkdirAll(filepath.Join(realHome, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Join(base, "home-u")
	if err := os.Symlink(realHome, home); err != nil {
		t.Fatal(err)
	}
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	writeFile(t, filepath.Join(claude, "projects", "-w", "s.jsonl"),
		claudeRecord("a", "2026-11-02T10:00:00+08:00", filepath.Join(realHome, "style_demand", "sub"), "m1", 30, 0, 0, 0)+
			claudeRecord("b", "2026-11-02T10:01:00+08:00", filepath.Join(home, "style_demand"), "m1", 5, 0, 0, 0)+
			claudeRecord("c", "2026-11-02T10:02:00+08:00", "/tmp/claude-x1/y", "m1", 7, 0, 0, 0)+
			claudeRecord("d", "2026-11-02T10:03:00+08:00", filepath.Join(realHome, "gone", "z"), "m1", 2, 0, 0, 0)+
			claudeRecord("e", "2026-11-02T10:04:00+08:00", filepath.Join(realHome, "proj-a"), "m1", 100, 0, 0, 0))
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"), Location: fixedNow().Location(), Now: fixedNow, UserHome: home,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
		Projects: func() ([]Project, error) {
			return []Project{{Name: "A", Roots: []string{filepath.Join(realHome, "proj-a")}}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	got := svc.Summary(1).ByOther
	want := []OtherRank{
		{Name: "~/style_demand", Path: filepath.Join(home, "style_demand"), Addable: true},
		{Name: "/tmp", Path: "/tmp"},
		{Name: "~/gone", Path: filepath.Join(home, "gone")},
	}
	if len(got) != len(want) {
		t.Fatalf("byOther: %+v", got)
	}
	// External sessions in 按 Agent show a cwd below home as ~/….
	names := map[string]bool{}
	for _, r := range svc.Summary(1).ByAgent {
		names[r.Name] = true
	}
	if !names["~/style_demand/sub"] || !names["~/style_demand"] || !names["/tmp/claude-x1/y"] {
		t.Errorf("external names: %v", names)
	}
	inputs := []int64{35, 7, 2}
	for i, w := range want {
		g := got[i]
		if g.Name != w.Name || g.Path != w.Path || g.Addable != w.Addable || g.Input != inputs[i] {
			t.Errorf("row %d: %+v, want %+v input %d", i, g, w, inputs[i])
		}
	}
}

// With no process HOME, only explicit absolute directories are discoverable.
// The two engines have different transcript roots even in one directory.
func TestDiscoverHomesWithoutUserHome(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if _, err := New(Options{}); err == nil {
		t.Fatal("created usage state without HOME or an absolute XDG root")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("PATH", base)
	t.Setenv("LOOM_CLI_PATH", base)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	const sid = "aaaaaaaa-0000-0000-0000-000000000010"
	const stamp = "2026-11-02T10:00:00+08:00"
	home := filepath.Join(base, "native")
	writeFile(t, filepath.Join(home, "projects", "-w", sid+".jsonl"), claudeRecord("cc", stamp, base, "A", 10, 1, 0, 0))
	writeFile(t, filepath.Join(home, "sessions", "rollout-"+sid+".jsonl"), codexTurn(stamp, base, "B")+codexTokens(stamp, 20, 2, 0))
	config := filepath.Join(base, "config", "loom", "config.json")
	svc, err := New(Options{Location: fixedNow().Location(), Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	scan(t, svc)
	if empty := svc.Summary(1); len(empty.Coverage.Sources) != 0 || empty.Totals.Total != 0 || len(empty.Warnings) == 0 {
		t.Fatalf("without native homes: %+v, %+v warnings=%v", empty.Coverage, empty.Totals, empty.Warnings)
	}
	writeFile(t, config, `{"profiles":[{"name":"profile-cc","engine":"claude","command":"cc","native_home":"`+home+`"}]}`)
	scan(t, svc)
	first := svc.Summary(1)
	if len(first.Coverage.Sources) != 1 || first.Today.Input != 10 || len(first.Warnings) == 0 {
		t.Fatalf("without HOME: %+v, %+v warnings=%v", first.Coverage, first.Today, first.Warnings)
	}
	t.Setenv("CODEX_HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	scan(t, svc)
	got := svc.Summary(1)
	if len(got.Warnings) > 0 || len(got.Coverage.Sources) != 2 || len(got.ByCLI) != 2 ||
		got.Today.Requests != 2 || got.Today.Input != 28 || got.Today.CacheRead != 2 {
		t.Fatalf("two engines sharing an explicit directory: %+v, %+v warnings=%v", got.Coverage, got.ByCLI, got.Warnings)
	}
}

// Only a subagent in the binding's home is recent. A different copy of
// the session in the launch home must not take that agent's name.
func TestRunsForRecentTranscripts(t *testing.T) {
	const sid = "aaaaaaaa-0000-0000-0000-000000000012"
	a, b := t.TempDir(), t.TempDir()
	main := filepath.Join(a, "projects", "-w", sid+".jsonl")
	sub := filepath.Join(a, "projects", "-w", sid, "subagents", "agent-a.jsonl")
	other := filepath.Join(b, "projects", "-w", sid+".jsonl")
	files := map[string]Home{sub: {Engine: "claude", Path: a}, other: {Engine: "claude", Path: b}}
	legacy := Run{ID: "legacy", Engine: "claude", Sessions: []string{sid}}
	bound := Run{ID: "bound", Engine: "claude", Sessions: []string{sid}, NativeHome: b, Transcript: main}
	if got := RunsForTranscripts([]Run{bound, legacy}, files); len(got) != 1 || got[sub].ID != "bound" {
		t.Errorf("subagent with inactive main: %+v", got)
	}
	delete(files, sub)
	if got := RunsForTranscripts([]Run{bound}, files); len(got) != 0 {
		t.Errorf("absent bound home charged to launch home: %+v", got)
	}
	if got := RunsForTranscripts([]Run{legacy}, files); len(got) != 1 || got[other].ID != "legacy" {
		t.Errorf("unambiguous historical run: %+v", got)
	}
	// An older explicit owner still wins when narrowing the live window
	// makes this session look unique to a newer, pathless manifest.
	for _, explicit := range []Run{
		{ID: "path", Engine: "claude", Sessions: []string{sid}, Transcript: other},
		{ID: "home", Engine: "claude", Sessions: []string{sid}, NativeHome: b},
	} {
		if got := RunsForTranscripts([]Run{legacy, explicit}, files); got[other].ID != explicit.ID {
			t.Errorf("legacy shadowed %s: %+v", explicit.ID, got)
		}
	}
	legacy.NativeHome = a
	if got := RunsForTranscripts([]Run{legacy}, files); len(got) != 0 {
		t.Errorf("explicit home mismatch: %+v", got)
	}

	// The selected path can be a different hard link of the same native
	// file. A matching ID alone was insufficient above.
	writeFile(t, other, "{}\n")
	root := t.TempDir()
	if err := os.Symlink(root, filepath.Join(a, "projects")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(main), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, main); err != nil {
		t.Fatal(err)
	}
	if got := RunsForTranscripts([]Run{bound}, files); got[other].ID != bound.ID {
		t.Errorf("lost hard-linked binding: %+v", got)
	}
	// Only a subagent is active and the CLI reported the resolved main
	// path under a symlinked projects/ root.
	bound.Transcript = filepath.Join(root, "-w", sid+".jsonl")
	files = map[string]Home{sub: {Engine: "claude", Path: a}}
	if got := RunsForTranscripts([]Run{bound}, files); got[sub].ID != bound.ID {
		t.Errorf("lost subagent of linked root: %+v", got)
	}
}

func TestClaudeWorkflowSubagentDiscoveryAndAttribution(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	dir := filepath.Join(claude, "projects", "-w")
	const runSID = "cccccccc-0000-0000-0000-000000000001"
	mainPath := filepath.Join(dir, runSID+".jsonl")
	wfDir := filepath.Join(dir, runSID, "subagents", "workflows", "wf_1")
	wfA1 := filepath.Join(wfDir, "agent-a1.jsonl")
	wfA2 := filepath.Join(wfDir, "agent-a2.jsonl")
	journal := filepath.Join(wfDir, "journal.jsonl")

	writeFile(t, mainPath, claudeRecord("m1", "2026-11-02T10:00:00+08:00", "/work/proj-wf", "claude-opus-5-5", 100, 10, 0, 0))
	writeFile(t, wfA1, claudeRecord("w1", "2026-11-02T10:01:00+08:00", "/work/proj-wf", "claude-opus-5-5", 40, 4, 0, 0))
	writeFile(t, wfA2, claudeRecord("w2", "2026-11-02T10:02:00+08:00", "/work/proj-wf", "claude-opus-5-5", 30, 3, 0, 0))
	// Non-transcript workflow journal must be excluded even if it looks like JSONL.
	writeFile(t, journal, `{"type":"launched","runId":"wf_1"}`+"\n")

	root := TranscriptRoot("claude", claude)
	if !IsTranscript(root, wfA1) {
		t.Fatalf("IsTranscript(%s) = false, want true", wfA1)
	}
	if IsTranscript(root, journal) {
		t.Fatalf("IsTranscript(%s) = true, want false", journal)
	}
	listed := ListTranscripts("claude", claude)
	if len(listed) != 3 {
		t.Fatalf("ListTranscripts = %v, want 3 transcripts (excluding journal.jsonl)", listed)
	}
	for _, p := range listed {
		if strings.HasSuffix(p, "journal.jsonl") {
			t.Fatalf("ListTranscripts included workflow journal: %v", listed)
		}
	}

	home := Home{Path: claude, Engine: "claude", Label: "Claude Code", Wrappers: []Wrapper{{Name: "dscc"}}}
	run := Run{ID: "run-wf", Workspace: "ws1", CLI: "dscc", Engine: "claude", Sessions: []string{runSID}}
	matched := RunsForTranscripts([]Run{run}, map[string]Home{wfA1: home, wfA2: home})
	if matched[wfA1].ID != "run-wf" || matched[wfA2].ID != "run-wf" {
		t.Fatalf("RunsForTranscripts missed workflow subagents: %+v", matched)
	}

	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"),
		Location:  fixedNow().Location(),
		Now:       fixedNow,
		Homes:     []Home{home},
		Runs:      func() ([]Run, error) { return []Run{run}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	sum := svc.Summary(1)
	if len(sum.ByCLI) != 1 || sum.ByCLI[0].Name != "dscc" || sum.ByCLI[0].Input != 170 || sum.ByCLI[0].Output != 17 || sum.ByCLI[0].Requests != 3 {
		t.Fatalf("ByCLI misattributed workflow agents: %+v", sum.ByCLI)
	}
	if len(sum.ByAgent) != 1 || sum.ByAgent[0].Kind != "agent" || sum.ByAgent[0].Run != "run-wf" || sum.ByAgent[0].Input != 170 || sum.ByAgent[0].Requests != 3 {
		t.Fatalf("ByAgent misattributed workflow agents as external: %+v", sum.ByAgent)
	}
}

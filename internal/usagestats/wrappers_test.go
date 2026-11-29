package usagestats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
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
	for _, p := range []string{"bin", "noci", "home/.claude", "home/.codex-alt", "config/loom"} {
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
	script("codex-alt", "export CODEX_HOME=\"${CODEX_HOME_ALT:-$HOME/.codex-alt}\"\nexec codex \"$@\"\n")
	script("mycc", "exec claude --model kiro \"$@\"\n")
	script("tmpcc", "export CLAUDE_CONFIG_DIR=\"$(mktemp -d)\"\nexec claude \"$@\"\n")
	writeFile(t, filepath.Join(base, "config", "loom", "config.json"), `{"profiles":[`+
		`{"name":"alt","engine":"codex","command":"codex-alt"},`+
		`{"name":"kiro","engine":"claude","command":"mycc","models":["kiro/*"]},`+
		`{"name":"tmp","engine":"claude","command":"tmpcc"}]}`)
	t.Cleanup(providers.DetectCLIsNow)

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
	home := svc.homeSet[claude]
	for i := range home.Wrappers {
		if home.Wrappers[i].Name == "dscc" {
			home.Wrappers[i].Models = []string{"claude-opus-5-5"}
		}
	}
	svc.homeSet[claude] = home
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

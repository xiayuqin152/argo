package main

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/usagestats"
)

// FT56-04: a member's usage comes from its own session, in the home it ran
// with (declared, else the CLI's default) and the worktree it ran in.
func TestRaceMemberUsageFindsTheMembersOwnSession(t *testing.T) {
	const sid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	wt := filepath.Join(t.TempDir(), "wt", "race", "r", "cc")
	write := func(home, input string) {
		path := filepath.Join(home, "projects", providers.ClaudeProjectPath(wt), sid+".jsonl")
		os.MkdirAll(filepath.Dir(path), 0700)
		line := `{"type":"assistant","cwd":"` + wt + `","message":{"id":"m","model":"m","usage":{"input_tokens":` + input + `,"output_tokens":3}}}` + "\n"
		if err := os.WriteFile(path, []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
	}
	declared, defaulted := t.TempDir(), t.TempDir()
	write(declared, "7")
	write(defaulted, "70")
	// The default home is reached through a symlink, as macOS /tmp is.
	link := filepath.Join(t.TempDir(), "claude-home")
	if err := os.Symlink(defaulted, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", link)
	svc, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(t.TempDir(), "s.json"), Homes: []usagestats.Home{}})
	if err != nil {
		t.Fatal(err)
	}
	member := providers.TaskMeta{Engine: "claude", SessionID: sid, Workdir: "/elsewhere", Worktree: &providers.TaskWorktree{Path: wt}}
	for home, input := range map[string]int64{declared: 7, "": 70} {
		member.NativeHome = home
		u, err := raceMemberUsage(svc, member)
		if err != nil || u == nil || u.Input != input || u.Output != 3 || u.Requests != 1 || u.Cost != nil {
			t.Fatalf("native home %q: %+v %v", home, u, err)
		}
	}
	member.NativeHome = t.TempDir() // a home without this session
	if u, err := raceMemberUsage(svc, member); u != nil || err != nil {
		t.Fatalf("no transcript: %+v %v", u, err)
	}
	member.SessionID = ""
	if u, _ := raceMemberUsage(svc, member); u != nil {
		t.Fatalf("no session: %+v", u)
	}
}

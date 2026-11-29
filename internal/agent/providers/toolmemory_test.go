package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The grammar is Claude Code 2.1.289's (powers of 1024, optional b/ib, any
// case); below 256M is refused.
func TestParseToolMemoryLimit(t *testing.T) {
	for in, want := range map[string]int64{"8G": 8 << 30, " 8gib ": 8 << 30, "512M": 512 << 20, "1.5g": 3 << 29, "8 GB": 8 << 30, "1t": 1 << 40, "268435456": 256 << 20} {
		if got, err := ParseToolMemoryLimit(in); err != nil || got != want {
			t.Errorf("%q = %d %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "8", "100M", "8 gigs", "-1G", "8x", "none", "0", "8G8"} {
		if got, err := ParseToolMemoryLimit(in); err == nil {
			t.Errorf("%q accepted as %d", in, got)
		}
	}
}

// Only Claude-engine launches get the saved limit; no file or an empty
// setting adds nothing; a hand-broken file is an error, not a guess.
func TestToolMemoryEnv(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	file := filepath.Join(dir, "loom", "automation.json")
	os.MkdirAll(filepath.Dir(file), 0700)
	for _, tc := range []struct {
		file, engine string
		want         string
		err          bool
	}{
		{"", "claude", "", false},
		{`{"version":1,"crossReview":true}`, "claude", "", false},
		{`{"version":1,"toolMemoryLimit":"8G"}`, "claude", ToolMemoryVar + "=8G", false},
		{`{"version":1,"toolMemoryLimit":"8G"}`, "codex", "", false},
		{`{"version":1,"toolMemoryLimit":"8G"}`, "", "", false},
		{`{"version":1,"toolMemoryLimit":"8"}`, "claude", "", true},
		{`{"version":1,"toolMemoryLimit":`, "claude", "", true},
	} {
		os.Remove(file)
		if tc.file != "" {
			os.WriteFile(file, []byte(tc.file), 0600)
		}
		env, err := ToolMemoryEnv(tc.engine)
		if got := strings.Join(env, " "); got != tc.want || (err != nil) != tc.err {
			t.Errorf("%s %s: %q %v", tc.file, tc.engine, got, err)
		}
	}
}

// A task's Claude CLI runs with the limit saved when the runner starts it;
// a broken setting is said in stderr.log and the task still runs.
func TestTaskGetsTheToolMemoryLimit(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	file := filepath.Join(dir, "config", "loom", "automation.json")
	seen := filepath.Join(dir, "seen")
	runner := testRunner(t, dir)
	for _, tc := range []struct{ file, want, stderr string }{
		{`{"version":1,"toolMemoryLimit":"8G"}`, "8G", ""},
		{`{"version":1,"toolMemoryLimit":"8"}`, "unset", "单条命令内存上限这次没有设置"},
	} {
		os.WriteFile(file, []byte(tc.file), 0600)
		fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "",
			`printf %s "${`+ToolMemoryVar+`-unset}" > "`+seen+`"`, 0)
		task := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "x"}, runner))
		if b, _ := os.ReadFile(seen); string(b) != tc.want {
			t.Errorf("%s: CLI saw %q", tc.file, b)
		}
		errPath, _ := TaskFile(task.ID, "stderr.log")
		if b, _ := os.ReadFile(errPath); !strings.Contains(string(b), tc.stderr) {
			t.Errorf("%s: stderr.log %q", tc.file, b)
		}
	}
}

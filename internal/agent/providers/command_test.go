package providers

import (
	"slices"
	"testing"
	"time"
)

func TestDescribeCommandShowsWhatTheAgentDoes(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]string{
		"cd /repo/worktrees/opt && go test ./internal/tui/...":                     "跑测试 ./internal/tui/...",
		"export PATH=/usr/local/go/bin:$PATH; go test ./internal/providers -run X": "跑测试 ./internal/providers",
		"cd /repo && make check":                                                    "跑测试",
		"GOTOOLCHAIN=local go build ./...":                                          "编译",
		"sed -n 150,330p internal/tui/record.go":                                    "读 record.go",
		"cat a.go b.go | head":                                                      "读 a.go 等 2 项",
		"cat > /tmp/probe/main_test.go <<'EOF'\nx":                                  "写 main_test.go",
		"grep -rn \"SubagentStop\" internal | head":                                 "搜 SubagentStop",
		"python3 - <<'E'\nprint(1)\nE":                                              "跑脚本",
		"cd /repo; git status --short":                                              "看 git status",
		"timeout 30 strace -f -c -p 1":                                              "性能采样",
		"curl -s https://example.com/api | jq .":                                    "请求 example.com",
		`sed -i 's/a = 1/a = 2/; s/x$/y/' internal/tui/overview.go; grep -n x a.go`: "改 overview.go",
		"bash -lc 'cd /repo && go test ./...'":                                      "跑测试",
		"cd /tmp":                                                                   "",
		"frobnicate --all && echo done":                                             "$ frobnicate --all",
		"frobnicate --all\nmore":                                                    "$ frobnicate --all …",
		"gemcc-task start --name a -f p.md":                                      "gemcc-task start",
		"~/.local/bin/altcc-task status x":                                       "altcc-task status",
		// FT33-04: commands that change the shared checkout's state say so.
		"git switch master":               "切分支 master",
		"git -C /repo checkout -b feat/x": "切分支 feat/x",
		"git checkout -- 'a [1]*.go'":     "撤销改动 a [1]*.go",
		"git stash":                       "暂存改动",
		"git stash push -m wip":           "暂存改动",
		"git stash pop":                   "取回暂存",
		"git stash list":                  "看 git stash",
		"git reset --hard HEAD~1":         "重置",
		// BG67-02: without "--" a path is a path, not a branch.
		"git checkout .":                  "撤销改动 .",
		"git checkout handler.go":         "撤销改动 handler.go",
		"git checkout HEAD~1 a.go b.go":   "撤销改动 a.go",
		"git checkout release/v1.2":       "切分支 release/v1.2",
		"git restore src/x.go":            "撤销改动 src/x.go",
		"git restore --staged x.go":       "取消暂存 x.go",
		"git add -A && git commit -m 'x'": "git add",
	} {
		if got := describeCommand(command); got != want {
			t.Errorf("describeCommand(%q) = %q, want %q", command, got, want)
		}
	}
}

// EX1-02: waits say what they wait for, and how long the command declares.
func TestCommandWaitsSayWhatAndHowLong(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]struct {
		text            string
		sleep, declared time.Duration
	}{
		"sleep 300":                                                                      {"等待 5 分", 5 * time.Minute, 5 * time.Minute},
		"sleep 1.5m 30; tail -3 /tmp/x.log":                                              {"等待 2 分", 2 * time.Minute, 2 * time.Minute},
		"cd /repo && sleep 90 && cat a.log":                                              {"等待 1 分 30 秒", 90 * time.Second, 90 * time.Second},
		"timeout 60 sleep 600":                                                           {"等待 10 分", time.Minute, time.Minute},
		"sleep $T":                                                                       {"等待", 0, 0},
		"gemcc-task wait task_ab12 2>&1 | tail -5":                                    {"等 worker task_ab12", 0, 0},
		"altcc-task wait -t 900 review":                                               {"等 worker review", 0, 15 * time.Minute},
		"argo task wait a b --timeout 10m --json > /tmp/o":                               {"等 worker a 等 2 项", 0, 10 * time.Minute},
		"argo task wait --any a b c --timeout=540":                                       {"等任一 worker（3 个）", 0, 9 * time.Minute},
		"agentdesk task wait t1 --timeout 120":                                           {"等 worker t1", 0, 2 * time.Minute},
		"sleep 120; argo task wait t1 --timeout 300":                                     {"等待 2 分", 2 * time.Minute, 7 * time.Minute},
		"bash -lc 'sleep 400'":                                                           {"等待 6 分 40 秒", 400 * time.Second, 400 * time.Second},
		"while ! grep -q done x.log; do sleep 30; done":                                  {"轮询等待", 0, 0},
		"until test -f /tmp/ok\ndo\n  sleep 5\ndone":                                     {"轮询等待", 0, 0},
		"go build ./... && sleep 300":                                                    {"编译", 0, 5 * time.Minute},
		"gemcc-task start --name x \"prompt\"":                                        {"gemcc-task start", 0, 0},
		"while true; do date; sleep 30; done":                                            {"轮询等待", 0, 0},
		"for i in $(seq 1 60); do grep -q rc= x.log && break; sleep 10; done":            {"轮询等待", 0, 0},
		"for id in t1 t2; do agentdesk task wait $id --timeout 90m > /tmp/$id.out; done": {"等 worker", 0, 0},
		"while read l; do echo $l; done < f":                                             {"$ while read l", 0, 0},
	} {
		got, w := describeCommand(command), waitOf(command)
		if got != want.text || w.Sleep != want.sleep || w.Declared != want.declared {
			t.Errorf("%q: text %q sleep %s declared %s, want %q %s %s", command, got, w.Sleep, w.Declared, want.text, want.sleep, want.declared)
		}
	}
}

// EX1-05: ssh and unrecognized CLIs read safely without leaking option values.
func TestDescribeCommandReadsSSHAndUnknownCLIs(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]string{
		"ssh -o BatchMode=yes 198.51.100.1 \"cd /x && ls\"":  "在 198.51.100.1 上执行",
		"ssh -i ~/.ssh/key -p 2222 deploy@build.example.com": "登录 build.example.com",
		"ssh -J jump.example.com host1 uptime":               "在 host1 上执行",
		"style-cli stylex list rules":                        "$ style-cli stylex list rules",
	} {
		if got := describeCommand(command); got != want {
			t.Errorf("describeCommand(%q) = %q, want %q", command, got, want)
		}
	}
}

func TestCommandShellWordsAndSplitParity(t *testing.T) {
	t.Parallel()
	wordCases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"   \t  ", nil},
		{`"" ''`, []string{"", ""}},
		{`a"b"c`, []string{"abc"}},
		{`a$(echo hi)"b"`, []string{"a$(echo hi)b"}},
		{`"a"$(echo hi)`, []string{"a$(echo hi)"}},
		{`abc\`, []string{`abc\`}},
		{`a\bc\`, []string{`abc\`}},
		{`"a\"b" 'c\'`, []string{`a"b`, `c\`}},
		{`T=$(mktemp -d "x y") foo`, []string{`T=$(mktemp -d "x y")`, "foo"}},
		{`a$(x 'y' z)b`, []string{`a$(x 'y' z)b`}},
		{`a\ b c`, []string{"a b", "c"}},
	}
	for _, tc := range wordCases {
		got := shellWords(tc.in)
		if !slices.Equal(got, tc.want) {
			t.Errorf("shellWords(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}

	splitCases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{";;; && ||", nil},
		{"cd /a && go test ./... | tail -5; echo done", []string{"cd /a", "go test ./...", "tail -5", "echo done"}},
		{`echo "a && b" || echo $(c | d); ls`, []string{`echo "a && b"`, `echo $(c | d)`, "ls"}},
		{`echo a\;b && ls`, []string{`echo a\;b`, "ls"}},
	}
	for _, tc := range splitCases {
		got := splitCommands(tc.in)
		if !slices.Equal(got, tc.want) {
			t.Errorf("splitCommands(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}

	// Edge cases in knownCommand: quoted empty args and go test flag ordering.
	if got := describeCommand(`cp "" dst`); got != "cp ." {
		t.Fatalf("describeCommand(cp empty) = %q, want %q", got, "cp .")
	}
	if got := describeCommand(`git checkout "" a.go`); got != "撤销改动 a.go" {
		t.Fatalf("describeCommand(git checkout empty a.go) = %q, want %q", got, "撤销改动 a.go")
	}
}

func TestCommandZeroAllocFastPaths(t *testing.T) {
	if allocs := testing.AllocsPerRun(100, func() {
		if e := commandEffects("cd /repo && go test ./internal/agent/providers"); e.Kind != "" {
			t.Fatalf("unexpected effect: %+v", e)
		}
	}); allocs != 0 {
		t.Fatalf("commandEffects(single-line) allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if got := describeCommand("cd /repo && go build ./..."); got != "编译" {
			t.Fatalf("unexpected describeCommand: %q", got)
		}
	}); allocs != 0 {
		t.Fatalf("describeCommand(go build) allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if !hasFlag([]string{"--force-with-lease=refs/heads/main"}, "--force-with-lease", 0) {
			t.Fatal("expected flag match")
		}
	}); allocs != 0 {
		t.Fatalf("hasFlag allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if !underTemp("/tmp/scratch/out") {
			t.Fatal("expected underTemp")
		}
	}); allocs != 0 {
		t.Fatalf("underTemp allocs = %v, want 0", allocs)
	}
}

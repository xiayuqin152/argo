package worktrees

// Occupancy decisions without a real process table: attribution, agent
// classification, host labels and idle time are pure functions of one
// snapshot, so these run on every platform.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/paths"
	"loom/internal/procid"
)

// Fake pids are far above any real one, so procid.Tree(os.Getpid()) can never
// contain them.
const fakePIDBase = 900000000

func noEnv(int, string, ...string) (map[string]string, bool) { return nil, false }

func newTestOccupantScanner(t *testing.T) *OccupantScanner {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	return NewOccupantScanner()
}

func TestOccupantScanKeepsPartialSnapshotAfterReadDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{2 * occupantScanTimeout, 400 * time.Millisecond} {
		t.Run(timeout.String(), func(t *testing.T) {
			root := t.TempDir()
			scanner := newTestOccupantScanner(t)
			scanner.env = noEnv
			scanner.args = func(int) []string { return nil }
			scanner.startOf = func(int) string { return "s" }
			outer, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			partial := errors.New("partially readable cwd table")
			done := make(chan struct{})
			var outerAtReadEnd error
			scanner.snapshot = func(read context.Context) (procid.Snapshot, error) {
				defer close(done)
				// Like lsof: one complete Agent cwd was read before the read
				// blocks until its own deadline. The outer deadline must leave
				// time to classify that record and propagate the partial error.
				<-read.Done()
				outerAtReadEnd = outer.Err()
				return procid.Snapshot{
					Processes: []procid.Info{{PID: fakePIDBase + 1, PPID: 1, UID: uint32(os.Getuid()), Start: "s", Name: "claude"}},
					Cwds:      map[int]string{fakePIDBase + 1: root},
				}, errors.Join(partial, read.Err())
			}
			started := time.Now()
			got, err := scanner.Scan(outer, []string{root}, nil)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("snapshot reader did not finish after cancellation")
			}
			if rows := got[root]; len(rows) != 1 || !rows[0].Agent || rows[0].PID != fakePIDBase+1 {
				t.Fatalf("known Agent was lost with the partial read: %+v", got)
			}
			if !errors.Is(err, partial) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("partial read error was lost: %v", err)
			}
			if outerAtReadEnd != nil || outer.Err() != nil {
				t.Fatalf("snapshot consumed the caller's entire deadline: at read end=%v, after Scan=%v", outerAtReadEnd, outer.Err())
			}
			if time.Since(started) > occupantScanTimeout+time.Second {
				t.Fatal("partial classification exceeded the public scan bound")
			}
		})
	}
}

func TestOccupantScanAttributesToDeepestWorktree(t *testing.T) {
	base := t.TempDir()
	outer := filepath.Join(base, "outer")
	inner := filepath.Join(outer, "inner")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	scanner := newTestOccupantScanner(t)
	scanner.env = noEnv
	// The fake pids do not exist in /proc; their start identity is the one the
	// snapshot carries, so the argv recheck behaves as for a live process.
	starts := map[int]string{
		fakePIDBase + 1: "1", fakePIDBase + 2: "2", fakePIDBase + 3: "3", fakePIDBase + 4: "4",
	}
	scanner.startOf = func(pid int) string { return starts[pid] }
	scanner.args = func(int) []string { return nil }
	scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
		return procid.Snapshot{
			Processes: []procid.Info{
				{PID: fakePIDBase + 1, PPID: fakePIDBase + 9, UID: uid, Start: "1", Name: "bash", TTY: 1, CPUTicks: 10},
				{PID: fakePIDBase + 2, PPID: fakePIDBase + 1, UID: uid, Start: "2", Name: "claude", TTY: 1, CPUTicks: 20},
				{PID: fakePIDBase + 3, PPID: fakePIDBase + 9, UID: uid, Start: "3", Name: "python3", TTY: 1, CPUTicks: 30},
				{PID: fakePIDBase + 4, PPID: fakePIDBase + 3, UID: uid, Start: "4", Name: "node", TTY: 1, CPUTicks: 40},
				{PID: fakePIDBase + 5, PPID: fakePIDBase + 1, UID: uid + 1, Start: "5", Name: "claude", TTY: 1},
				{PID: os.Getpid(), PPID: fakePIDBase + 9, UID: uid, Start: "self", Name: "go", TTY: 1},
			},
			Cwds: map[int]string{
				fakePIDBase + 1: inner,
				fakePIDBase + 2: inner + string(filepath.Separator) + "src",
				fakePIDBase + 3: outer,
				fakePIDBase + 4: outer,
				fakePIDBase + 5: outer,
				os.Getpid():     outer,
			},
		}, nil
	}

	got, err := scanner.Scan(context.Background(), []string{outer, inner}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The bash above claude is its host, not a separate occupant. A process in
	// the nested inner worktree is also an occupant of the outer worktree:
	// deleting outer would remove inner too. The pid is not duplicated inside
	// either row.
	if len(got[outer]) != 3 || len(got[inner]) != 1 {
		t.Fatalf("分组不对：outer=%+v inner=%+v", got[outer], got[inner])
	}
	outerHasClaude := false
	for _, o := range got[outer] {
		if o.PID == fakePIDBase+2 && o.Agent {
			outerHasClaude = true
		}
	}
	if !outerHasClaude {
		t.Fatalf("outer 没有包含嵌套 worktree 的 Agent：%+v", got[outer])
	}
	var claude, node *Occupant
	for i := range got[inner] {
		if got[inner][i].PID == fakePIDBase+2 {
			claude = &got[inner][i]
		}
	}
	for i := range got[outer] {
		if got[outer][i].PID == fakePIDBase+4 {
			node = &got[outer][i]
		}
	}
	if claude == nil || !claude.Agent || claude.Engine != "claude" || claude.Command != "claude" {
		t.Fatalf("子目录里的 claude 没被识别为 Agent：%+v", got[inner])
	}
	if claude.Host != "terminal" {
		t.Fatalf("终端里的宿主类型 = %q", claude.Host)
	}
	if node == nil || node.Agent || node.Host != "script" {
		t.Fatalf("python 启动的进程应标为脚本、不是 Agent：%+v", got[outer])
	}
	for _, o := range append(got[outer], got[inner]...) {
		if o.PID == fakePIDBase+5 {
			t.Fatalf("其他用户的进程被算成占用者：%+v", o)
		}
		if o.PID == os.Getpid() {
			t.Fatalf("自己的进程被算成占用者：%+v", o)
		}
	}
}

// Argo's own terminals are already reported as terminals: the shell and the
// CLI below it must not come back as outside occupants.
func TestOccupantScanExcludesGivenTrees(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "wt")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	scanner := newTestOccupantScanner(t)
	scanner.env = noEnv
	scanner.startOf = func(pid int) string { return "s" }
	scanner.args = func(int) []string { return nil }
	scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
		return procid.Snapshot{
			Processes: []procid.Info{
				{PID: fakePIDBase + 31, PPID: 1, UID: uid, Start: "s", Name: "bash", TTY: 1},
				{PID: fakePIDBase + 32, PPID: fakePIDBase + 31, UID: uid, Start: "s", Name: "claude", TTY: 1},
				{PID: fakePIDBase + 33, PPID: 1, UID: uid, Start: "s", Name: "sleep", TTY: 1},
			},
			Cwds: map[int]string{
				fakePIDBase + 31: root, fakePIDBase + 32: root, fakePIDBase + 33: root,
			},
		}, nil
	}
	got, err := scanner.Scan(context.Background(), []string{root}, []int{fakePIDBase + 31})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[root]) != 1 || got[root][0].PID != fakePIDBase+33 {
		t.Fatalf("只应剩下终端之外的进程：%+v", got[root])
	}
}

// The shell or terminal wrapper above an Agent is not listed: the Agent is
// what the user has running. A shell with nothing below it stays.
func TestOccupantScanDropsHostsAboveAgents(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "wt")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	scanner := newTestOccupantScanner(t)
	scanner.env = noEnv
	scanner.startOf = func(int) string { return "s" }
	scanner.args = func(int) []string { return nil }
	scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
		return procid.Snapshot{
			Processes: []procid.Info{
				// script → bash → claude (a CLI typed into another terminal).
				{PID: fakePIDBase + 41, PPID: 1, UID: uid, Start: "s", Name: "script", TTY: 1},
				{PID: fakePIDBase + 42, PPID: fakePIDBase + 41, UID: uid, Start: "s", Name: "bash", TTY: 1},
				{PID: fakePIDBase + 43, PPID: fakePIDBase + 42, UID: uid, Start: "s", Name: "claude", TTY: 1},
				// A plain shell with nothing below it.
				{PID: fakePIDBase + 44, PPID: 1, UID: uid, Start: "s", Name: "zsh", TTY: 1},
			},
			Cwds: map[int]string{
				fakePIDBase + 41: root, fakePIDBase + 42: root, fakePIDBase + 43: root, fakePIDBase + 44: root,
			},
		}, nil
	}
	got, err := scanner.Scan(context.Background(), []string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got[root]) != 2 {
		t.Fatalf("应只剩 claude 和 zsh：%+v", got[root])
	}
	if !got[root][0].Agent || got[root][0].Command != "claude" {
		t.Fatalf("第一行应是 Agent：%+v", got[root])
	}
	if got[root][1].Command != "zsh" {
		t.Fatalf("没有子进程的 shell 应保留：%+v", got[root])
	}
}

func TestOccupantHostLabels(t *testing.T) {
	cases := []struct {
		name   string
		env    map[string]string
		tty    uint64
		parent string
		want   string
	}{
		{"tmux", map[string]string{"TMUX": "/tmp/tmux-1000/default,1,0"}, 1, "bash", "tmux"},
		{"screen", map[string]string{"STY": "1234.pts-0.host"}, 1, "bash", "screen"},
		{"vscode", map[string]string{"TERM_PROGRAM": "vscode"}, 1, "bash", "vscode"},
		{"orca", map[string]string{"TERM_PROGRAM": "Orca"}, 1, "bash", "orca"},
		{"background script", nil, 0, "python3", "script"},
		{"iterm", map[string]string{"TERM_PROGRAM": "iTerm.app"}, 1, "bash", "iterm"},
		{"other terminal program", map[string]string{"TERM_PROGRAM": "SomeTerm"}, 1, "bash", "terminal"},
		{"no tty", nil, 0, "systemd", "background"},
		{"script parent", nil, 1, "python3.11", "script"},
		{"node parent", nil, 1, "node", "script"},
		{"shell parent", nil, 1, "bash", "terminal"},
	}
	for _, c := range cases {
		env := c.env
		envOf := func(int, string, ...string) (map[string]string, bool) { return env, env != nil }
		p := &procid.Info{PID: 1, Start: "s", TTY: c.tty, Name: "claude"}
		if got := occupantHost(p, c.parent, envOf); got != c.want {
			t.Errorf("%s: host = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestOccupantScanReportsIdleFromCPUSamples(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "wt")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	pid := fakePIDBase + 21
	ticks := uint64(7)
	scanner := newTestOccupantScanner(t)
	scanner.env = noEnv
	now := time.Unix(1_700_000_000, 0)
	scanner.now = func() time.Time { return now }
	scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
		return procid.Snapshot{
			Processes: []procid.Info{{PID: pid, PPID: 1, UID: uint32(os.Getuid()), Start: "s", Name: "sleep", TTY: 1, CPUTicks: ticks}},
			Cwds:      map[int]string{pid: root},
		}, nil
	}

	first, err := scanner.Scan(context.Background(), []string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := first[root][0].IdleSeconds; got != -1 {
		t.Fatalf("第一次观察的空闲时长 = %d，应为未知（-1）", got)
	}
	now = now.Add(90 * time.Second)
	second, err := scanner.Scan(context.Background(), []string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := second[root][0].IdleSeconds; got != 90 {
		t.Fatalf("CPU 未变 90 秒后空闲时长 = %d，应为 90", got)
	}
	ticks++
	third, err := scanner.Scan(context.Background(), []string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := third[root][0].IdleSeconds; got != 0 {
		t.Fatalf("CPU 变化后空闲时长 = %d，应为 0", got)
	}
	// A process that exited no longer occupies the tracker.
	scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
		return procid.Snapshot{}, nil
	}
	if _, err := scanner.Scan(context.Background(), []string{root}, nil); err != nil {
		t.Fatal(err)
	}
	if len(scanner.seen) != 0 {
		t.Fatalf("退出的进程应离开观察表：%v", scanner.seen)
	}
}

func TestOccupantText(t *testing.T) {
	if got := (Occupant{PID: 4242, Command: "claude"}).Text(); got != "claude（pid 4242）" {
		t.Fatalf("Text() = %q", got)
	}
	if got := (Occupant{PID: 7}).Text(); got != "进程（pid 7）" {
		t.Fatalf("空命令的 Text() = %q", got)
	}
}

// ---- the row and removal decisions with a synthetic process table ----

func agentOccupant(path string) func(context.Context, []string, []int) (map[string][]Occupant, error) {
	return func(context.Context, []string, []int) (map[string][]Occupant, error) {
		return map[string][]Occupant{path: {{PID: 4242, Command: "claude", Agent: true, Engine: "claude", Host: "terminal", IdleSeconds: 30}}}, nil
	}
}

func shellOccupant(path string) func(context.Context, []string, []int) (map[string][]Occupant, error) {
	return func(context.Context, []string, []int) (map[string][]Occupant, error) {
		return map[string][]Occupant{path: {{PID: 4343, Command: "sleep", Host: "terminal", IdleSeconds: -1}}}, nil
	}
}

func TestListMarksOutsideAgentRunningAndRefusesDelete(t *testing.T) {
	f := newFixture(t)
	path := f.add("outside-agent")
	f.occupants = agentOccupant(path)

	e := entryOf(t, f.listed(t), path)
	if !e.Running || e.Safe || e.GitSafe {
		t.Fatalf("外部 Agent 应让条目运行中且不安全：%+v", e)
	}
	if len(e.Occupants) != 1 || !e.Occupants[0].Agent {
		t.Fatalf("条目没有带上占用者：%+v", e.Occupants)
	}
	if !strings.Contains(e.Unremovable, "claude") || !strings.Contains(e.Unremovable, "4242") {
		t.Fatalf("不可删除原因没有列出占用者：%q", e.Unremovable)
	}
	if !strings.Contains(strings.Join(e.Reasons(), "、"), "外部 Agent 正在运行") {
		t.Fatalf("Reasons 没有外部 Agent：%v", e.Reasons())
	}

	// Even a forced, confirmed delete refuses and names the process.
	_, err := f.service().Remove(context.Background(), RemoveRequest{
		Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint,
	})
	if !errors.Is(err, ErrRunning) {
		t.Fatalf("强制删除外部 Agent 的 err = %v，应为 ErrRunning", err)
	}
	if !strings.Contains(err.Error(), "claude") || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("拒绝信息没有列出 Agent：%v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("被拒绝后工作树不应消失：%v", statErr)
	}
}

func TestOtherOccupantNeedsExplicitForce(t *testing.T) {
	f := newFixture(t)
	path := f.add("outside-shell")
	f.occupants = shellOccupant(path)

	e := entryOf(t, f.listed(t), path)
	if e.Running || e.Safe || e.GitSafe {
		t.Fatalf("shell 占用应让条目不安全但不是运行中：%+v", e)
	}
	if len(e.Occupants) != 1 || e.Occupants[0].Agent {
		t.Fatalf("条目没有带上 shell 占用者：%+v", e.Occupants)
	}
	if !strings.Contains(strings.Join(e.Reasons(), "、"), "其他进程") {
		t.Fatalf("Reasons 没有列出其他进程：%v", e.Reasons())
	}
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path}); !errors.As(err, new(*ForceRequired)) {
		t.Fatalf("不带 force 删除 shell 占用的工作树 err = %v，应为 ForceRequired", err)
	}
	// The explicit occupant confirmation covers a process that is not an Agent;
	// Force alone (Git/ignored files) is not that confirmation.
	if _, err := f.service().Remove(context.Background(), RemoveRequest{
		Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint, IgnoreOccupants: true,
	}); err != nil {
		t.Fatalf("确认后仍不能删除：%v", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("确认后工作树应已删除：%v", statErr)
	}
}

func TestRemoveSafeKeepsOccupiedWorktree(t *testing.T) {
	f := newFixture(t)
	clean := f.add("clean")
	busy := f.add("busy")
	f.occupants = func(context.Context, []string, []int) (map[string][]Occupant, error) {
		return map[string][]Occupant{busy: {{PID: 4343, Command: "sleep", Host: "terminal", IdleSeconds: -1}}}, nil
	}
	o := f.withHeads(BatchOptions{Paths: []string{clean, busy}})
	res, err := f.service().RemoveSafe(context.Background(), f.project.ID, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Path != clean {
		t.Fatalf("批量删除应只删没有占用的那个：%+v / %+v", res.Removed, res.Failed)
	}
	if len(res.Failed) != 1 || res.Failed[0].Path != busy {
		t.Fatalf("有占用的工作树应计入 failed：%+v", res.Failed)
	}
	if !strings.Contains(res.Failed[0].Error, "其他进程") && !strings.Contains(res.Failed[0].Error, "sleep") {
		t.Fatalf("失败原因没有列出占用者：%q", res.Failed[0].Error)
	}
	if _, statErr := os.Stat(busy); statErr != nil {
		t.Fatalf("有占用的工作树不应被删除：%v", statErr)
	}
}

func TestOccupantsUnknownIsReportedButNotPermanent(t *testing.T) {
	f := newFixture(t)
	path := f.add("unknown")
	f.occupants = func(context.Context, []string, []int) (map[string][]Occupant, error) {
		return nil, errors.New("读不到进程列表")
	}
	res := f.listed(t)
	e := entryOf(t, res, path)
	if !e.OccupantsUnknown {
		t.Fatalf("读不到进程时应标为未知：%+v", e)
	}
	if e.Safe || e.GitSafe {
		t.Fatalf("读不到进程不能算作安全可删：%+v", e)
	}
	if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, " "), "无法读取工作树里的进程") {
		t.Fatalf("没有说明无法判断：%v", res.Warnings)
	}
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path}); !errors.As(err, new(*ForceRequired)) {
		t.Fatalf("进程占用未知时需要明确确认：%v", err)
	}
	removed, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint, IgnoreOccupants: true})
	if err != nil {
		t.Fatalf("读不到进程时删除应继续：%v", err)
	}
	if !strings.Contains(removed.Message, "没能读取") {
		t.Fatalf("删除结果没有说明占用未知：%q", removed.Message)
	}
}

func TestRemovalRechecksOccupants(t *testing.T) {
	for _, kind := range []string{"shell", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			path := f.add("late-" + kind)
			late := false
			f.occupants = func(context.Context, []string, []int) (map[string][]Occupant, error) {
				if !late {
					return nil, nil
				}
				if kind == "unknown" {
					return nil, errors.New("进程读取失败")
				}
				return shellOccupant(path)(context.Background(), nil, nil)
			}
			f.hook = func(context.Context, BeforeRemoveRequest) error { late = true; return nil }
			e := entryOf(t, f.listed(t), path)
			_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint})
			var changed *ChangedSinceConfirm
			if !errors.As(err, &changed) {
				t.Fatalf("确认后出现新占用或读不到进程时应重新复核：%v", err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("重新复核前工作树应保留：%v", err)
			}
			// A fresh confirmation still permits a non-Agent or an unknown read.
			if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path, Force: true, Fingerprint: changed.Entry.Fingerprint, IgnoreOccupants: true}); err != nil {
				t.Fatalf("重新确认后应允许删除：%v", err)
			}
		})
	}
}

func TestOccupantScanPartialAndBounded(t *testing.T) {
	t.Run("partial snapshot retains known agents", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		t.Setenv("XDG_CONFIG_HOME", root)
		scanner := newTestOccupantScanner(t)
		scanner.env = noEnv
		scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
			return procid.Snapshot{Processes: []procid.Info{{PID: fakePIDBase + 81, UID: uint32(os.Getuid()), Start: "s", Name: "claude"}}, Cwds: map[int]string{fakePIDBase + 81: root}}, errors.New("另一个进程读不到")
		}
		got, err := scanner.Scan(context.Background(), []string{root}, nil)
		if err == nil || len(got[root]) != 1 || !got[root][0].Agent {
			t.Fatalf("部分读取失败仍需保留已确认的 Agent：%+v, %v", got, err)
		}
	})
	t.Run("blocked read returns within the caller deadline", func(t *testing.T) {
		scanner := newTestOccupantScanner(t)
		release := make(chan struct{})
		entered := make(chan struct{})
		scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
			close(entered)
			<-release
			return procid.Snapshot{}, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		root := t.TempDir()
		go func() { _, err := scanner.Scan(ctx, []string{root}, nil); done <- err }()
		<-entered
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("扫描应说明超时：%v", err)
			}
		case <-time.After(200 * time.Millisecond):
			t.Error("扫描超时仍未返回")
		}
		close(release)
	})
}

func TestListRetainsAgentWhenOtherProcessesAreUnreadable(t *testing.T) {
	f := newFixture(t)
	path := f.add("partial")
	f.occupants = func(context.Context, []string, []int) (map[string][]Occupant, error) {
		known, _ := agentOccupant(path)(context.Background(), nil, nil)
		return known, errors.New("部分进程读不到")
	}
	e := entryOf(t, f.listed(t), path)
	if !e.Running || !e.OccupantsUnknown || len(e.Occupants) != 1 {
		t.Fatalf("部分读取失败时应保留 Agent 并显示未知：%+v", e)
	}
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint}); !errors.Is(err, ErrRunning) {
		t.Fatalf("已确认的 Agent 应始终拒绝删除：%v", err)
	}
}

func TestOccupantProcessIdentity(t *testing.T) {
	root := t.TempDir()
	scanner := newTestOccupantScanner(t)
	scanner.env = noEnv
	pid := fakePIDBase + 91
	start := "first"
	name := "sleep"
	now := time.Unix(1700000000, 0)
	scanner.now = func() time.Time { return now }
	scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
		return procid.Snapshot{Processes: []procid.Info{{PID: pid, UID: uint32(os.Getuid()), Start: start, Name: name}}, Cwds: map[int]string{pid: root}}, nil
	}
	first, err := scanner.Scan(context.Background(), []string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	second, err := scanner.Scan(context.Background(), []string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if second[root][0].IdleSeconds != 60 || occupancyRevision(first[root], false) != occupancyRevision(second[root], false) {
		t.Fatal("空闲时长变化不应使同一进程的删除确认失效")
	}
	start = "reused"
	third, err := scanner.Scan(context.Background(), []string{root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if third[root][0].IdleSeconds != -1 || occupancyRevision(first[root], false) == occupancyRevision(third[root], false) {
		t.Fatal("pid 复用应重置空闲时长并要求重新确认")
	}
	// Reuse while an interpreter's argv is read must drop the attribution.
	name = "node"
	scanner.args = func(int) []string { return []string{"node", "/tmp/node_modules/@openai/codex/bin/codex.js"} }
	scanner.startOf = func(int) string { return "newer" }
	last, err := scanner.Scan(context.Background(), []string{root}, nil)
	if err != nil || len(last[root]) != 0 {
		t.Fatalf("读取 argv 期间 pid 复用后不能归属旧进程：%+v, %v", last, err)
	}
}

func TestAgentAppearingDuringDeleteIsRefused(t *testing.T) {
	f := newFixture(t)
	path := f.add("late-agent")
	calls := 0
	f.occupants = func(context.Context, []string, []int) (map[string][]Occupant, error) {
		calls++
		if calls <= 2 { // the listing the user confirmed, then the removal lookup
			return nil, nil
		}
		return map[string][]Occupant{path: {{PID: 5151, Command: "codex", Agent: true, Engine: "codex", Host: "terminal"}}}, nil
	}
	e := entryOf(t, f.listed(t), path)
	_, err := f.service().Remove(context.Background(), RemoveRequest{
		Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint,
	})
	if !errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("确认之后才启动的 Agent 应拒绝并点名：%v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("工作树应保留：%v", statErr)
	}
}

func TestExcludedDescendantsSemantics(t *testing.T) {
	// Chain of 66 nodes: 1000 (depth 0) -> 1001 (depth 1) -> ... -> 1065 (depth 65).
	byPID := make(map[int]*procid.Info, 100)
	byPID[1000] = &procid.Info{PID: 1000, PPID: 1}
	for i := 1; i <= 65; i++ {
		byPID[1000+i] = &procid.Info{PID: 1000 + i, PPID: 1000 + i - 1}
	}
	// Missing root (2000 not in byPID), child 2001 -> 2002.
	byPID[2001] = &procid.Info{PID: 2001, PPID: 2000}
	byPID[2002] = &procid.Info{PID: 2002, PPID: 2001}
	// Overlapping root: 3000 -> ... -> 3010 (also excluded) -> ... -> 3070 (depth 60 from 3010, 70 from 3000).
	byPID[3000] = &procid.Info{PID: 3000, PPID: 1}
	for i := 1; i <= 70; i++ {
		byPID[3000+i] = &procid.Info{PID: 3000 + i, PPID: 3000 + i - 1}
	}
	// Cycle: 4001 -> 4002 -> 4003 -> 4001 (root 4001 excluded).
	byPID[4001] = &procid.Info{PID: 4001, PPID: 4003}
	byPID[4002] = &procid.Info{PID: 4002, PPID: 4001}
	byPID[4003] = &procid.Info{PID: 4003, PPID: 4002}
	// Unrelated cycle: 5001 <-> 5002 (neither excluded).
	byPID[5001] = &procid.Info{PID: 5001, PPID: 5002}
	byPID[5002] = &procid.Info{PID: 5002, PPID: 5001}

	own := excludedDescendants(byPID, 1000, []int{2000, 3000, 3010, 4001, 0, -5, 1000})

	// Depth 0..63 excluded, 64..65 kept.
	for d := 0; d <= 63; d++ {
		if !own[1000+d] {
			t.Fatalf("depth %d should be excluded", d)
		}
	}
	if own[1064] || own[1065] {
		t.Fatalf("depth 64/65 should not be excluded: 64=%v 65=%v", own[1064], own[1065])
	}
	// Missing root's descendants excluded.
	if !own[2001] || !own[2002] {
		t.Fatalf("descendants of missing root 2000 should be excluded: 2001=%v 2002=%v", own[2001], own[2002])
	}
	// Overlapping root resets depth at 3010 -> 3070 (distance 60 from 3010) excluded.
	if !own[3070] {
		t.Fatal("overlapping root descendant 3070 (depth 60 from 3010) should be excluded")
	}
	// Cycles terminate and mark only reachable cycle members.
	if !own[4001] || !own[4002] || !own[4003] {
		t.Fatalf("cycle members under 4001 should be excluded: %v %v %v", own[4001], own[4002], own[4003])
	}
	if own[5001] || own[5002] {
		t.Fatalf("unrelated cycle should not be excluded: %v %v", own[5001], own[5002])
	}
}

func TestPathCanonicalizerParity(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real", "nested")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	regularFile := filepath.Join(realDir, "file.txt")
	if err := os.WriteFile(regularFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(base, "dir-link")
	if err := os.Symlink(realDir, dirLink); err != nil {
		t.Fatal(err)
	}
	fileLink := filepath.Join(base, "file-link")
	if err := os.Symlink(regularFile, fileLink); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "does-not-exist"), dangling); err != nil {
		t.Fatal(err)
	}
	loopA := filepath.Join(base, "loop-a")
	loopB := filepath.Join(base, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}

	canon := newPathCanonicalizer()
	inputs := []string{
		"",
		"/",
		base,
		realDir,
		filepath.Join(realDir, "missing", "deep"),
		regularFile,
		filepath.Join(regularFile, "child", "leaf"),
		dirLink,
		filepath.Join(dirLink, "file.txt"),
		filepath.Join(dirLink, "missing", "child"),
		filepath.Join(dirLink, "..", "nested"),
		fileLink,
		filepath.Join(fileLink, "child"),
		dangling,
		filepath.Join(dangling, "child"),
		loopA,
		filepath.Join(loopA, "child"),
		"relative/sub/dir",
	}
	for _, in := range inputs {
		got := canon.Canonical(in)
		want := paths.Canonical(in)
		if got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
		// Second call exercises memoized cache hit and must return identical result.
		if got2 := canon.Canonical(in); got2 != want {
			t.Errorf("cached Canonical(%q) = %q, want %q", in, got2, want)
		}
	}
}

func TestOccupantScanDefersEnvPastDroppedHosts(t *testing.T) {
	base := t.TempDir()
	outer := filepath.Join(base, "outer")
	inner := filepath.Join(outer, "inner")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	scanner := newTestOccupantScanner(t)
	envCalls := map[int]int{}
	scanner.env = func(pid int, start string, keys ...string) (map[string]string, bool) {
		envCalls[pid]++
		return map[string]string{"TERM_PROGRAM": "vscode"}, true
	}
	scanner.startOf = func(int) string { return "s" }
	scanner.args = func(int) []string { return nil }
	shellPID := fakePIDBase + 201
	agentPID := fakePIDBase + 202
	scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
		return procid.Snapshot{
			Processes: []procid.Info{
				// shell above agent will be dropped by dropHostsAboveAgents
				{PID: shellPID, PPID: 1, UID: uid, Start: "s", Name: "bash", TTY: 1},
				// agent inside nested inner worktree appears in both outer and inner
				{PID: agentPID, PPID: shellPID, UID: uid, Start: "s", Name: "claude", TTY: 1},
			},
			Cwds: map[int]string{
				shellPID: inner,
				agentPID: inner,
			},
		}, nil
	}

	got, err := scanner.Scan(context.Background(), []string{outer, inner}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if envCalls[shellPID] != 0 {
		t.Fatalf("dropped shell pid %d invoked envOf %d times, want 0", shellPID, envCalls[shellPID])
	}
	if envCalls[agentPID] != 1 {
		t.Fatalf("nested agent pid %d invoked envOf %d times, want 1 (cached across roots)", agentPID, envCalls[agentPID])
	}
	if len(got[outer]) != 1 || got[outer][0].Host != "vscode" || len(got[inner]) != 1 || got[inner][0].Host != "vscode" {
		t.Fatalf("unexpected hosts: outer=%+v inner=%+v", got[outer], got[inner])
	}

	// Context cancellation during main loop populates non-empty fallback Host
	// without calling envOf and without pruning existing seen entries.
	ctx, cancel := context.WithCancel(context.Background())
	p1 := fakePIDBase + 203
	p2 := fakePIDBase + 204
	envCalls = map[int]int{}
	scanner.seen[procKey{pid: fakePIDBase + 299, start: "old"}] = cpuSample{ticks: 1}
	scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
		return procid.Snapshot{
			Processes: []procid.Info{
				{PID: p1, PPID: 1, UID: uid, Start: "s", Name: "sleep", TTY: 1},
				{PID: p2, PPID: 1, UID: uid, Start: "s", Name: "sleep", TTY: 0},
			},
			Cwds: map[int]string{p1: outer, p2: outer},
		}, nil
	}
	scanner.now = func() time.Time {
		cancel()
		return time.Now()
	}
	partial, err := scanner.scan(ctx, ctx, []string{outer}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(partial[outer]) != 1 || partial[outer][0].Host != "terminal" {
		t.Fatalf("canceled partial occupant should have fallback Host: %+v", partial[outer])
	}
	if len(envCalls) != 0 {
		t.Fatalf("canceled scan should not call envOf: %v", envCalls)
	}
	if _, ok := scanner.seen[procKey{pid: fakePIDBase + 299, start: "old"}]; !ok {
		t.Fatal("canceled scan should not prune o.seen")
	}
}

func TestScriptInterpreterMatches(t *testing.T) {
	for name, want := range map[string]bool{
		"python":     true,
		"PYTHON3":    true,
		"python3.12": true,
		"python2.7":  true,
		"python-3":   true,
		"node":       true,
		"nodejs":     true,
		"node-20":    true,
		"ruby":       true,
		"perl":       true,
		"php":        true,
		"bun":        true,
		"deno":       true,
		"java":       true,
		"  Node  ":   true,
		"pythonx":    false,
		"nodes":      false,
		"bash":       false,
		"zsh":        false,
		"":           false,
	} {
		if got := scriptInterpreter(name); got != want {
			t.Errorf("scriptInterpreter(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestOccupantScanFiltersExcludedUnreadableProcesses(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "wt")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())

	t.Run("own and excluded descendants are ignored", func(t *testing.T) {
		scanner := newTestOccupantScanner(t)
		scanner.env = noEnv
		scanner.args = func(int) []string { return nil }
		scanner.startOf = func(int) string { return "s" }
		excludedRoot := fakePIDBase + 403
		excludedChild := fakePIDBase + 404
		selfChild := fakePIDBase + 401
		visible := fakePIDBase + 402
		scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
			return procid.Snapshot{
				Processes: []procid.Info{
					{PID: os.Getpid(), PPID: 1, UID: uid, Start: "self", Name: "go", TTY: 1},
					{PID: selfChild, PPID: os.Getpid(), UID: uid, Start: "s", Name: "helper", TTY: 1},
					{PID: excludedRoot, PPID: 1, UID: uid, Start: "s", Name: "bash", TTY: 1},
					{PID: excludedChild, PPID: excludedRoot, UID: uid, Start: "s", Name: "helper", TTY: 1},
					{PID: visible, PPID: 1, UID: uid, Start: "s", Name: "sleep", TTY: 1},
				},
				Cwds: map[int]string{visible: root},
			}, errors.Join(
				&procid.UnreadableProcess{PID: selfChild, Comm: "helper", Err: errors.New("permission denied")},
				&procid.UnreadableProcess{PID: excludedChild, Comm: "helper", Err: errors.New("permission denied")},
			)
		}
		got, err := scanner.Scan(context.Background(), []string{root}, []int{excludedRoot})
		if err != nil {
			t.Fatalf("已排除进程树中的不可读进程不应让占用未知：%v", err)
		}
		if len(got[root]) != 1 || got[root][0].PID != visible {
			t.Fatalf("可见占用者丢失：%+v", got[root])
		}
	})

	t.Run("external unreadable process keeps unknown and names pid comm", func(t *testing.T) {
		scanner := newTestOccupantScanner(t)
		scanner.env = noEnv
		scanner.args = func(int) []string { return nil }
		scanner.startOf = func(int) string { return "s" }
		excludedChild := fakePIDBase + 406
		external := fakePIDBase + 405
		scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
			return procid.Snapshot{
				Processes: []procid.Info{
					{PID: fakePIDBase + 407, PPID: 1, UID: uid, Start: "s", Name: "bash", TTY: 1},
					{PID: excludedChild, PPID: fakePIDBase + 407, UID: uid, Start: "s", Name: "helper", TTY: 1},
					{PID: external, PPID: 1, UID: uid, Start: "s", Name: "secret", TTY: 1},
				},
			}, errors.Join(
				&procid.UnreadableProcess{PID: excludedChild, Comm: "helper", Err: errors.New("permission denied")},
				&procid.UnreadableProcess{PID: external, Comm: "secret", Err: errors.New("permission denied")},
			)
		}
		_, err := scanner.Scan(context.Background(), []string{root}, []int{fakePIDBase + 407})
		if err == nil {
			t.Fatal("外部不可读进程必须保持占用未知")
		}
		var up *procid.UnreadableProcess
		if !errors.As(err, &up) || up.PID != external {
			t.Fatalf("外部不可读进程应保留在错误中：%v", err)
		}
		want := fmt.Sprintf("%d(secret)", external)
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误文案没有具体 pid(comm)：%v", err)
		}
		if strings.Contains(err.Error(), fmt.Sprintf("%d(helper)", excludedChild)) {
			t.Fatalf("已排除的不可读进程仍留在错误里：%v", err)
		}
	})

	t.Run("reused exclude pid is not trusted", func(t *testing.T) {
		scanner := newTestOccupantScanner(t)
		scanner.env = noEnv
		scanner.args = func(int) []string { return nil }
		reused := fakePIDBase + 408
		scanner.startOf = func(pid int) string {
			if pid == reused {
				return "new-incarnation"
			}
			return "s"
		}
		scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
			return procid.Snapshot{
				Processes: []procid.Info{
					{PID: reused, PPID: 1, UID: uid, Start: "old-incarnation", Name: "oldterm", TTY: 1},
				},
			}, &procid.UnreadableProcess{PID: reused, Comm: "external", Err: errors.New("permission denied")}
		}
		_, err := scanner.Scan(context.Background(), []string{root}, []int{reused})
		if err == nil {
			t.Fatal("PID 复用的排除根不可过滤其不可读进程")
		}
		var up *procid.UnreadableProcess
		if !errors.As(err, &up) || up.PID != reused {
			t.Fatalf("复用的排除 PID 不可读进程应保留：%v", err)
		}
	})
}

func TestDropHostsAboveAgentsPerRootAndPreservesParentAgent(t *testing.T) {
	base := t.TempDir()
	outer := filepath.Join(base, "outer")
	inner := filepath.Join(outer, "inner")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())

	t.Run("nested_shell_in_inner_with_child_agent_in_outer", func(t *testing.T) {
		scanner := newTestOccupantScanner(t)
		scanner.env = noEnv
		scanner.startOf = func(int) string { return "s" }
		scanner.args = func(int) []string { return nil }
		shellPID := fakePIDBase + 301
		agentPID := fakePIDBase + 302
		scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
			return procid.Snapshot{
				Processes: []procid.Info{
					{PID: shellPID, PPID: 1, UID: uid, Start: "s", Name: "bash", TTY: 1},
					{PID: agentPID, PPID: shellPID, UID: uid, Start: "s", Name: "claude", TTY: 1},
				},
				Cwds: map[int]string{
					shellPID: inner,
					agentPID: outer,
				},
			}, nil
		}
		got, err := scanner.Scan(context.Background(), []string{outer, inner}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got[inner]) != 1 || got[inner][0].PID != shellPID {
			t.Fatalf("inner occupants = %+v, want shell pid %d kept", got[inner], shellPID)
		}
		if len(got[outer]) != 1 || got[outer][0].PID != agentPID {
			t.Fatalf("outer occupants = %+v, want only child agent pid %d", got[outer], agentPID)
		}
	})

	t.Run("nested_agent_in_inner_with_child_agent_in_outer", func(t *testing.T) {
		scanner := newTestOccupantScanner(t)
		scanner.env = noEnv
		scanner.startOf = func(int) string { return "s" }
		scanner.args = func(int) []string { return nil }
		parentAgentPID := fakePIDBase + 303
		childAgentPID := fakePIDBase + 304
		scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
			return procid.Snapshot{
				Processes: []procid.Info{
					{PID: parentAgentPID, PPID: 1, UID: uid, Start: "s", Name: "claude", TTY: 1},
					{PID: childAgentPID, PPID: parentAgentPID, UID: uid, Start: "s", Name: "codex", TTY: 1},
				},
				Cwds: map[int]string{
					parentAgentPID: inner,
					childAgentPID:  outer,
				},
			}, nil
		}
		got, err := scanner.Scan(context.Background(), []string{outer, inner}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got[inner]) != 1 || got[inner][0].PID != parentAgentPID || !got[inner][0].Agent {
			t.Fatalf("inner occupants = %+v, want parent agent pid %d", got[inner], parentAgentPID)
		}
		if len(got[outer]) != 2 {
			t.Fatalf("outer occupants = %+v, want both parent and child agents", got[outer])
		}
	})

	t.Run("parent_agent_spawning_child_agent_in_same_worktree", func(t *testing.T) {
		scanner := newTestOccupantScanner(t)
		scanner.env = noEnv
		scanner.startOf = func(int) string { return "s" }
		scanner.args = func(int) []string { return nil }
		parentAgentPID := fakePIDBase + 305
		childAgentPID := fakePIDBase + 306
		scanner.snapshot = func(context.Context) (procid.Snapshot, error) {
			return procid.Snapshot{
				Processes: []procid.Info{
					{PID: parentAgentPID, PPID: 1, UID: uid, Start: "s", Name: "claude", TTY: 1},
					{PID: childAgentPID, PPID: parentAgentPID, UID: uid, Start: "s", Name: "codex", TTY: 1},
				},
				Cwds: map[int]string{
					parentAgentPID: outer,
					childAgentPID:  outer,
				},
			}, nil
		}
		got, err := scanner.Scan(context.Background(), []string{outer}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got[outer]) != 2 {
			t.Fatalf("outer occupants = %+v, want both parent and child agents preserved", got[outer])
		}
		foundParent, foundChild := false, false
		for _, o := range got[outer] {
			if o.PID == parentAgentPID && o.Agent {
				foundParent = true
			}
			if o.PID == childAgentPID && o.Agent {
				foundChild = true
			}
		}
		if !foundParent || !foundChild {
			t.Fatalf("expected both parent %d and child %d agents in %+v", parentAgentPID, childAgentPID, got[outer])
		}
	})
}

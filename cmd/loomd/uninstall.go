package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/binname"
	"loom/internal/gitx"
	"loom/internal/herdrcore"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/supervise"
)

// `loomd uninstall` (IN-14): stop loomd, turn autostart off and delete only
// the directories Argo owns. It lists everything first; --dry-run stops
// there, otherwise the user types yes. Nothing outside Argo's own paths is
// touched: ~/.local/bin/rg may be the user's own ripgrep, repositories and
// worktrees are the user's work, and the CLIs keep their own sessions.
// BG97-01: git checkouts inside Argo's directories (task and race worktrees
// default to $XDG_DATA_HOME/loom/worktrees) are the user's work too: they are
// listed with what deleting them would lose and kept unless the user passes
// --delete-worktrees and confirms a second time.
const uninstallHelp = `Usage:
  argo uninstall [--dry-run] [--delete-worktrees]
                       list what would be stopped and deleted, then ask for
                       "yes"; --dry-run only lists. Deletes Argo's own
                       directories (~/.local/share/loom, ~/.local/state/loom,
                       ~/.config/loom, ~/.cache/loom, $XDG_RUNTIME_DIR/loom)
                       and the ~/.local/bin/argo link; keeps ~/.local/bin/rg,
                       repositories and the CLIs' own data. Git worktrees and
                       repositories inside those directories (task worktrees
                       by default) are kept; --delete-worktrees deletes them
                       too after a second confirmation.
`

type uninstallPlan struct {
	serve, supervisor, ptydPID int
	terminalPIDs               []int    // leader PIDs of live terminals in ptyd
	terminals                  []string // still running in ptyd
	units                      []string // systemd unit files (argo.service, and loomd.service of 1.0.9)
	cron                       bool     // crontab @reboot line present (either marker)
	links                      []string // ~/.local/bin/argo and the 1.0.9 loomd, each when it points into the data dir
	cliLink                    string   // owned argo-cli alias beside those links
	aliases                    []string // /tmp/loom-<uid>-* socket aliases into owned dirs
	dirs                       []ownedDir
	checkouts                  []checkout // git work inside dirs (BG97-01)
	deleteCheckouts            bool
	keep                       []string
}

type ownedDir struct {
	path, what string
	size       int64  // what would be deleted: kept checkouts excluded
	link       string // the target when the root itself is a symlink
}

func uninstallCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprint(stdout, uninstallHelp)
		return flag.ErrHelp
	}
	f := flag.NewFlagSet("argo uninstall", flag.ContinueOnError)
	dryRun := f.Bool("dry-run", false, "只列出将要停止和删除的内容，不做任何改动")
	deleteCheckouts := f.Bool("delete-worktrees", false, "连 Argo 目录里的 git 工作树和仓库一起删除（需要再次确认）")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo uninstall [--dry-run] [--delete-worktrees]"))
	}
	plan, err := planUninstall()
	if err != nil {
		return err
	}
	plan.deleteCheckouts = *deleteCheckouts
	plan.print(stdout)
	if *dryRun {
		fmt.Fprintln(stdout, "\n--dry-run：没有做任何改动。")
		return nil
	}
	// Ending ptyd ends this shell too when it runs in an Argo terminal; the
	// command would die halfway, with loomd stopped and nothing deleted.
	if plan.callerInsideArgoTerminal(os.Getpid()) {
		return errors.New("这个终端由 Argo 的 ptyd 托管，卸载会结束它；请在 Argo 之外的 SSH 终端里执行 argo uninstall")
	}
	// BG97-03: the same for a shell under a program from Argo's directories
	// (the built-in VS Code's terminal), which the stop does not end.
	if exe := ancestorIn(plan.dirs); exe != "" {
		return fmt.Errorf("这个终端运行在 Argo 目录里的 %s 下（例如内置 VS Code 的终端），卸载会结束它；请在 Argo 之外的 SSH 终端里执行 argo uninstall", exe)
	}
	in := bufio.NewReader(stdin)
	fmt.Fprint(stdout, "\n确认卸载？输入 yes 继续，其它任意输入取消：")
	if answer, _ := in.ReadString('\n'); strings.TrimSpace(answer) != "yes" {
		fmt.Fprintln(stdout, "\n已取消，没有做任何改动。")
		return nil
	}
	if plan.deleteCheckouts && len(plan.checkouts) > 0 {
		fmt.Fprintf(stdout, "\n还会删除上面列出的 %d 个工作树/仓库（%d 个有会丢失的改动或提交），删除后无法恢复。输入 delete-worktrees 确认，其它任意输入取消：",
			len(plan.checkouts), countLosing(plan.checkouts))
		if answer, _ := in.ReadString('\n'); strings.TrimSpace(answer) != "delete-worktrees" {
			fmt.Fprintln(stdout, "\n已取消，没有做任何改动。")
			return nil
		}
	}
	return plan.run(stdout)
}

func planUninstall() (*uninstallPlan, error) {
	p := &uninstallPlan{}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	data, err := paths.DataDir()
	if err != nil {
		return nil, err
	}
	state, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	p.serve, _, _, err = readServeRecord()
	if err != nil {
		return nil, err
	}
	if p.serve == 0 {
		if s, err := readLocalStatus(); err == nil {
			p.serve = s.PID
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	p.supervisor, err = supervise.RunningPID(filepath.Join(state, "supervise"))
	if err != nil {
		return nil, err
	}
	config, err := paths.ConfigDir()
	if err != nil {
		return nil, err
	}
	candidates := []ownedDir{
		{path: data, what: "Argo 各版本、内置 VS Code 与其数据"},
		{path: state, what: "终端与 Agent 记录、日志、浏览器数据、更新包"},
		{path: config, what: "配置、网关证书与已配对的 Mac"},
	}
	if cache, err := os.UserCacheDir(); err == nil {
		candidates = append(candidates, ownedDir{path: filepath.Join(cache, "loom"), what: "下载缓存、会话索引"})
	}
	if run := os.Getenv("XDG_RUNTIME_DIR"); run != "" && filepath.IsAbs(run) {
		candidates = append(candidates, ownedDir{path: filepath.Join(run, "loom"), what: "上传的临时文件"})
	}
	for _, d := range candidates {
		d.path = filepath.Clean(d.path)
		// Every owned root is ".../loom"; anything else is a bug, never a
		// directory to delete.
		if filepath.Base(d.path) != "loom" || d.path == filepath.Clean(home) {
			return nil, fmt.Errorf("内部错误：%s 不是 Argo 自己的目录", d.path)
		}
		info, err := os.Lstat(d.path)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			// RemoveAll removes the link only; what it points at stays.
			d.link, _ = os.Readlink(d.path)
		} else {
			found := findCheckouts(d.path)
			p.checkouts = append(p.checkouts, found...)
			d.size = treeSize(d.path, checkoutPaths(found))
		}
		p.dirs = append(p.dirs, d)
	}

	// The link is argo now; an Argo 1.0.9 installation left a loomd one.
	for _, name := range []string{binname.Name, binname.Legacy} {
		link := filepath.Join(home, ".local", "bin", name)
		if target, err := os.Readlink(link); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(link), target)
			}
			if within(target, data) {
				p.links = append(p.links, link)
			} else {
				p.keep = append(p.keep, fmt.Sprintf("%s：指向 %s，不在 Argo 的目录里", tilde(link, home), target))
			}
		} else if _, err := os.Lstat(link); err == nil {
			p.keep = append(p.keep, tilde(link, home)+"：不是 argo install 建的链接")
		}
	}
	if len(p.links) > 0 {
		alias := filepath.Join(home, ".local", "bin", "argo-cli")
		if target, err := os.Readlink(alias); err == nil && (binname.Is(target) || slices.Contains(p.links, target)) {
			p.cliLink = alias
		}
	}
	p.aliases = socketAliases(p.dirs)

	if socket, err := ptyd.SocketPath(); err == nil {
		c := &ptyd.Client{Socket: socket}
		if list, pid, err := c.ListWithPID(); err == nil {
			p.ptydPID = pid
			for _, t := range list {
				if t.Alive && !t.External {
					p.terminals = append(p.terminals, terminalLabel(t))
					if t.PID > 0 {
						p.terminalPIDs = append(p.terminalPIDs, t.PID)
					}
				}
			}
		}
	}

	for _, name := range []string{unitName, legacyUnitName} {
		if unit, err := unitFile(name); err == nil {
			if _, err := os.Stat(unit); err == nil {
				p.units = append(p.units, unit)
			}
		}
	}
	if tab, err := readCrontabIfAny(); err == nil {
		p.cron = hasMarker(tab)
	}

	if rg := filepath.Join(home, ".local", "bin", "rg"); fileExists(rg) {
		p.keep = append(p.keep, tilde(rg, home)+"：可能是你自己装的 ripgrep；确认是 argo setup 装的后可手动删除")
	}
	if hcBin := filepath.Join(home, ".local", "bin", "herdr-core"); fileExists(hcBin) {
		p.keep = append(p.keep, tilde(hcBin, home)+"：可能是与 Herdr App 共用的 herdr-core；确认不再使用后可手动删除")
	}
	p.keep = append(p.keep, "Argo 目录以外的代码仓库和工作树、~/.claude、~/.codex 等 CLI 自己的配置与会话")
	return p, nil
}

func (p *uninstallPlan) print(w io.Writer) {
	home, _ := os.UserHomeDir()
	fmt.Fprintln(w, "argo uninstall 将会：")
	var stop []string
	if p.serve > 0 {
		stop = append(stop, fmt.Sprintf("argo serve（pid %d）", p.serve))
	}
	if p.supervisor > 0 {
		stop = append(stop, fmt.Sprintf("看护进程（pid %d）", p.supervisor))
	}
	if p.ptydPID > 0 {
		stop = append(stop, fmt.Sprintf("ptyd（pid %d）", p.ptydPID))
	}
	if len(stop) == 0 {
		fmt.Fprintln(w, "  停止：没有在运行的 Argo")
	} else {
		fmt.Fprintln(w, "  停止："+strings.Join(stop, "、"))
	}
	if len(p.terminals) > 0 {
		fmt.Fprintf(w, "  结束 %d 个仍在运行的终端（含其中的 Agent）：\n", len(p.terminals))
		for _, t := range p.terminals {
			fmt.Fprintln(w, "    "+t)
		}
	}
	var unitNames []string
	for _, u := range p.units {
		unitNames = append(unitNames, tilde(u, home))
	}
	switch {
	case len(p.units) > 0 && p.cron:
		fmt.Fprintf(w, "  关闭自启动：systemd 用户服务（%s）和 crontab 里的 @reboot 行\n", strings.Join(unitNames, "、"))
	case len(p.units) > 0:
		fmt.Fprintf(w, "  关闭自启动：systemd 用户服务（%s）\n", strings.Join(unitNames, "、"))
	case p.cron:
		fmt.Fprintln(w, "  关闭自启动：crontab 里的 @reboot 行")
	}
	fmt.Fprintln(w, "  删除：")
	for _, link := range p.links {
		fmt.Fprintf(w, "    %-28s 安装链接\n", tilde(link, home))
	}
	if p.cliLink != "" {
		fmt.Fprintf(w, "    %-28s Argo CLI 链接\n", tilde(p.cliLink, home))
	}
	for _, a := range p.aliases {
		fmt.Fprintf(w, "    %-28s socket 短路径链接\n", a)
	}
	for _, d := range p.dirs {
		if d.link != "" {
			fmt.Fprintf(w, "    %-28s 符号链接，指向 %s：只删除链接，指向的目录保留\n", tilde(d.path, home), tilde(d.link, home))
			continue
		}
		what := d.what
		if n := len(checkoutsIn(p.checkouts, d.path)); n > 0 && !p.deleteCheckouts {
			what += fmt.Sprintf("（保留其中 %d 个 git 工作树/仓库）", n)
		} else if n > 0 {
			what += fmt.Sprintf("（连同其中 %d 个 git 工作树/仓库）", n)
		}
		fmt.Fprintf(w, "    %-28s %9s  %s\n", tilde(d.path, home), humanSize(d.size), what)
	}
	if len(p.links) == 0 && len(p.aliases) == 0 && len(p.dirs) == 0 {
		fmt.Fprintln(w, "    （没有 Argo 的目录）")
	}
	if len(p.checkouts) > 0 {
		if p.deleteCheckouts {
			fmt.Fprintln(w, "  工作树和仓库（--delete-worktrees：会删除，需要再次确认）：")
		} else {
			fmt.Fprintln(w, "  工作树和仓库（默认保留，加 --delete-worktrees 才删除）：")
		}
		red := isTerminal(w)
		for _, c := range p.checkouts {
			line := fmt.Sprintf("    %s  %s", tilde(c.path, home), c.describe())
			if red && c.losing() {
				line = "\x1b[31m" + line + "\x1b[0m"
			}
			fmt.Fprintln(w, line)
		}
	}
	fmt.Fprintln(w, "  保留（不是 Argo 自己的）：")
	for _, k := range p.keep {
		fmt.Fprintln(w, "    "+k)
	}
	fmt.Fprintln(w, "  Mac 上：配对凭据随 ~/.config/loom 一起删除，Mac 之后连不上这台远程；在 Argo 的「管理远程…」里删除它即可。")
}

func (p *uninstallPlan) run(w io.Writer) error {
	// BG97-03: a program from Argo's directories that the stop below does
	// not end would make the deletion refuse after loomd is already down.
	if left := processesIn(p.dirs, p.stopping()); len(left) > 0 {
		return fmt.Errorf("没有停止任何进程、没有删除任何文件：这些进程在运行 Argo 目录里的程序，先结束它们再重试：%s", strings.Join(left, "；"))
	}
	// Stop first and keep every file when anything refuses: a half-removed
	// install under a running serve is worse than no change.
	if p.serve > 0 || p.supervisor > 0 {
		if err := stopCommand(); err != nil {
			return fmt.Errorf("没有删除任何文件：%w", err)
		}
	}
	if p.ptydPID > 0 {
		if err := stopPTYD(p.ptydPID); err != nil {
			return fmt.Errorf("没有删除任何文件：%w", err)
		}
		fmt.Fprintf(w, "已停止 ptyd（pid %d）\n", p.ptydPID)
	}
	stopOwnedOrIdleDataDirHerdrCore(p.dirs)
	if left := processesIn(p.dirs, nil); len(left) > 0 {
		return fmt.Errorf("没有删除任何文件：这些进程仍在运行 Argo 目录里的程序，先结束它们再重试：%s", strings.Join(left, "；"))
	}
	// Nothing Argo runs can touch the checkouts any more: look again. A
	// default uninstall keeps whatever is there now; a deleting one must
	// delete exactly what the user confirmed.
	var now []checkout
	for _, d := range p.dirs {
		if d.link == "" {
			now = append(now, findCheckouts(d.path)...)
		}
	}
	if p.deleteCheckouts && !sameCheckouts(now, p.checkouts) {
		return errors.New("工作树在确认后有变化（新出现的或改动有变化），没有删除任何文件；Argo 已停止，重新执行 argo uninstall 查看最新清单，或 argo serve --daemon 恢复")
	}
	keep := checkoutPaths(now)
	if p.deleteCheckouts {
		keep = nil
	}
	if len(p.units) > 0 || p.cron {
		if err := autostartDisable(os.Stdout); err != nil {
			return fmt.Errorf("关闭自启动失败，没有删除任何文件：%w", err)
		}
	}
	var failed []string
	remove := func(path string, all bool) {
		var err error
		if all {
			err = os.RemoveAll(path)
		} else {
			err = os.Remove(path)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = append(failed, fmt.Sprintf("%s：%v", path, err))
		}
	}
	for _, link := range p.links {
		remove(link, false)
	}
	if p.cliLink != "" {
		remove(p.cliLink, false)
	}
	for _, a := range p.aliases {
		remove(a, false) // the symlink, never its target
	}
	for _, d := range p.dirs {
		if d.link != "" || len(keep) == 0 {
			remove(d.path, true) // RemoveAll on a symlinked root removes the link only
			continue
		}
		failed = append(failed, removeExcept(d.path, keep)...)
	}
	if p.deleteCheckouts {
		pruneWorktrees(now)
	}
	if len(failed) > 0 {
		return fmt.Errorf("部分文件没有删除：%s；工作树没有动，修好后重新执行 argo uninstall", strings.Join(failed, "；"))
	}
	fmt.Fprintln(w, "已卸载 Argo。")
	if len(keep) > 0 {
		home, _ := os.UserHomeDir()
		fmt.Fprintf(w, "保留了 %d 个工作树/仓库（不再需要时在它们的仓库里用 git worktree remove 删除）：\n", len(keep))
		for _, k := range keep {
			fmt.Fprintln(w, "  "+tilde(k, home))
		}
	}
	return nil
}

func (p *uninstallPlan) callerInsideArgoTerminal(caller int) bool {
	if p.ptydPID > 0 && inTree(p.ptydPID, caller) {
		return true
	}
	for _, tpid := range p.terminalPIDs {
		if tpid > 0 && inTree(tpid, caller) {
			return true
		}
	}
	return false
}

// stopping is every process the stop ends: serve, the supervisor, ptyd, its
// live terminals, and any owned/idle herdr-core running inside Argo's data dir.
func (p *uninstallPlan) stopping() map[int]bool {
	out := map[int]bool{}
	roots := append([]int{p.serve, p.supervisor, p.ptydPID}, p.terminalPIDs...)
	for _, root := range roots {
		for _, pid := range procid.Tree(root) {
			out[pid] = true
		}
	}
	for _, pid := range ownedHerdrCorePIDsInDirs(p.dirs) {
		for _, child := range procid.Tree(pid) {
			out[child] = true
		}
	}
	return out
}

func ownedHerdrCorePIDsInDirs(dirs []ownedDir) []int {
	sock, owned, err := herdrcore.ResolveSocketReadOnly()
	if err != nil || sock == "" {
		return nil
	}
	ownedCopy := owned
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: sock, Owned: &ownedCopy, AutoStart: false})
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := cl.ServerStatus(ctx)
	if err != nil || st == nil {
		return nil
	}
	var candidatePIDs []int
	if st.PID > 0 {
		candidatePIDs = append(candidatePIDs, int(st.PID))
	}
	for _, h := range st.Holders {
		if h.PID > 0 {
			candidatePIDs = append(candidatePIDs, int(h.PID))
		}
	}
	if owned {
		return candidatePIDs
	}
	// Shared (!owned): only count herdr-core if its binary lives inside Argo's
	// owned dirs (e.g. extracted seed) and will be idle once Argo terminals stop.
	var matched []int
	for _, pid := range candidatePIDs {
		exe := procid.Executable(pid)
		for _, d := range dirs {
			if exe != "" && within(exe, d.path) {
				matched = append(matched, pid)
				break
			}
		}
	}
	return matched
}

func stopOwnedOrIdleDataDirHerdrCore(dirs []ownedDir) {
	sock, owned, err := herdrcore.ResolveSocketReadOnly()
	if err != nil || sock == "" {
		return
	}
	ownedCopy := owned
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: sock, Owned: &ownedCopy, AutoStart: false})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if owned {
		_, _ = cl.ServerStop(ctx)
		return
	}
	st, err := cl.ServerStatus(ctx)
	if err != nil || st == nil || st.Live > 0 {
		return
	}
	exe := procid.Executable(int(st.PID))
	for _, d := range dirs {
		if exe != "" && within(exe, d.path) {
			_, _ = cl.ServerStop(ctx)
			return
		}
	}
}

// ancestorIn is the executable of this process's nearest ancestor that runs
// from an owned directory, "" when none does.
func ancestorIn(dirs []ownedDir) string {
	for pid, seen := os.Getppid(), 0; pid > 1 && seen < 64; seen++ {
		if exe := procid.Executable(pid); exe != "" {
			for _, d := range dirs {
				if within(exe, d.path) {
					return exe
				}
			}
		}
		st, ok := procid.Stat(pid)
		if !ok {
			break
		}
		pid = st.PPID
	}
	return ""
}

// removeExcept deletes everything under root except the kept paths and the
// directories leading to them.
func removeExcept(root string, keep []string) []string {
	var failed []string
	entries, err := os.ReadDir(root)
	if err != nil {
		return []string{fmt.Sprintf("%s：%v", root, err)}
	}
	for _, e := range entries {
		path := filepath.Join(root, e.Name())
		switch {
		case slices.Contains(keep, path):
		case slices.ContainsFunc(keep, func(k string) bool { return within(k, path) }) && e.IsDir():
			failed = append(failed, removeExcept(path, keep)...)
		default:
			if err := os.RemoveAll(path); err != nil {
				failed = append(failed, fmt.Sprintf("%s：%v", path, err))
			}
		}
	}
	return failed
}

// stopPTYD ends this user's verified `loomd ptyd`; its SIGTERM hangs up the
// terminals and waits for them, so the wait covers their kill grace.
func stopPTYD(pid int) error {
	return stopPTYDStarted(pid, procid.Start(pid))
}

// stopPTYDStarted also requires the incarnation the restart caller confirmed.
// Keep the same verified-stop/wait path as uninstall, without its deletion.
func stopPTYDStarted(pid int, start string) error {
	if start == "" || !isLoomdSubcommand(pid, "ptyd") || procid.Start(pid) != start {
		return fmt.Errorf("ptyd（pid %d）身份或启动代次无法验证，没有结束它", pid)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if procid.Start(pid) != start || procid.Zombie(pid) {
			return nil
		}
	}
	return fmt.Errorf("ptyd（pid %d）30 秒内没有退出", pid)
}

// processesIn lists this user's processes (other than this one and those in
// skip) whose executable lives in an owned directory: VS Code server, an
// Agent wrapper, a loomd the stop above could not see.
func processesIn(dirs []ownedDir, skip map[int]bool) []string {
	entries, _ := os.ReadDir("/proc")
	var out []string
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() || skip[pid] {
			continue
		}
		exe := procid.Executable(pid)
		if exe == "" {
			continue
		}
		for _, d := range dirs {
			if within(exe, d.path) {
				out = append(out, fmt.Sprintf("pid %d %s", pid, exe))
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// socketAliases are the /tmp/loom-<uid>-<hash> symlinks paths.EnsureSocketPath
// creates for long socket paths; only those pointing into an owned
// directory are Argo's.
func socketAliases(dirs []ownedDir) []string {
	var out []string
	seen := map[string]bool{}
	for _, base := range []string{os.TempDir(), "/tmp"} {
		matches, _ := filepath.Glob(filepath.Join(base, "loom-"+strconv.Itoa(os.Getuid())+"-*"))
		for _, m := range matches {
			target, err := os.Readlink(m)
			if err != nil || seen[m] {
				continue
			}
			for _, d := range dirs {
				if within(target, d.path) {
					seen[m] = true
					out = append(out, m)
					break
				}
			}
		}
	}
	return out
}

func inTree(root, pid int) bool {
	for _, p := range procid.Tree(root) {
		if p == pid {
			return true
		}
	}
	return false
}

func terminalLabel(t ptyd.Info) string {
	title := t.Title
	if title == "" {
		title = t.ID
	}
	if t.CWD != "" {
		return title + "（" + t.CWD + "）"
	}
	return title
}

// readCrontabIfAny is readCrontab without a crontab binary: none installed
// means no @reboot line.
func readCrontabIfAny() (string, error) {
	if _, err := exec.LookPath("crontab"); err != nil {
		return "", nil
	}
	return readCrontab()
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel)
}

// treeSize counts regular files under root, outside the skipped paths.
func treeSize(root string, skip []string) int64 {
	var n int64
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && slices.Contains(skip, path) {
			return fs.SkipDir
		}
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

func tilde(path, home string) string {
	if home != "" && within(path, home) {
		if rel, _ := filepath.Rel(home, path); rel != "." {
			return "~/" + rel
		}
		return "~"
	}
	return path
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// checkout is a git working tree found inside an owned directory: a linked
// worktree (`.git` is a file; its commits live in the main repository) or a
// standalone repository (`.git` is a directory; its commits live only here).
type checkout struct {
	path, branch string
	linked       bool
	commonDir    string // linked: the main repository's git directory
	changes      int    // uncommitted changes, untracked files included
	ignored      int    // files or directories .gitignore hides (BG107-02)
	unpushed     int    // standalone: commits on no remote
	stashes      int    // standalone: stash entries (BG232-01)
	refsOnly     string // standalone: "N 个提交只在 <ref> 上" for non-branch refs (BG232-01)
	detached     int    // linked on a detached HEAD: commits on no branch, tag or remote
	unreadable   bool   // git could not read it: treated as losing work
}

func (c checkout) losing() bool {
	return c.unreadable || c.changes > 0 || c.ignored > 0 || c.unpushed > 0 || c.detached > 0 ||
		c.stashes > 0 || c.refsOnly != ""
}

func (c checkout) describe() string {
	if c.unreadable {
		return "git 读不到它的状态，按有改动处理"
	}
	parts := []string{"分支 " + c.branch}
	if c.branch == "HEAD" {
		parts = []string{"分离 HEAD"}
	}
	if c.changes > 0 {
		parts = append(parts, fmt.Sprintf("有 %d 处未提交的改动", c.changes))
	} else {
		parts = append(parts, "没有未提交的改动")
	}
	if c.ignored > 0 {
		parts = append(parts, fmt.Sprintf("%d 个被 .gitignore 忽略的文件或目录", c.ignored))
	}
	if c.unpushed > 0 {
		parts = append(parts, fmt.Sprintf("%d 个提交不在任何远程上", c.unpushed))
	}
	if c.detached > 0 {
		parts = append(parts, fmt.Sprintf("%d 个提交不在任何分支上", c.detached))
	}
	if c.stashes > 0 {
		parts = append(parts, fmt.Sprintf("%d 条 stash", c.stashes))
	}
	if c.refsOnly != "" {
		parts = append(parts, c.refsOnly)
	}
	return strings.Join(parts, "，")
}

// findCheckouts walks root without following symlinks and stops descending
// at the first directory that holds a .git entry.
func findCheckouts(root string) []checkout {
	var out []checkout
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		info, err := os.Lstat(filepath.Join(path, ".git"))
		if err != nil {
			return nil
		}
		out = append(out, readCheckout(path, info.Mode().IsRegular()))
		return fs.SkipDir
	})
	return out
}

func readCheckout(path string, linked bool) checkout {
	c := checkout{path: path, linked: linked}
	ctx := context.Background()
	// An unborn HEAD (no commit yet) has no revision to name; its branch is
	// still the symbolic ref. "HEAD" means detached.
	born := true
	branch, err := gitx.Run(ctx, path, nil, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		if unborn, uerr := gitx.Run(ctx, path, nil, "symbolic-ref", "--short", "-q", "HEAD"); uerr == nil {
			branch, err, born = unborn, nil, false
		}
	}
	// Ignored entries are listed per directory (matching), so a large
	// node_modules is one line, not one per file.
	status, err2 := gitx.Run(ctx, path, nil, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching")
	if err != nil || err2 != nil {
		c.unreadable = true
		return c
	}
	c.branch = strings.TrimSpace(string(branch))
	for _, line := range strings.Split(string(status), "\n") {
		switch {
		case strings.HasPrefix(line, "!! "):
			c.ignored++
		case line != "":
			c.changes++
		}
	}
	if linked {
		if out, err := gitx.Run(ctx, path, nil, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
			c.commonDir = strings.TrimSpace(string(out))
		}
		// A linked worktree's commits live in the main repository, but on a
		// detached HEAD only this worktree's HEAD (and its reflog, which
		// prune removes) points at them.
		if c.branch == "HEAD" {
			out, err := gitx.Run(ctx, path, nil, "rev-list", "--count", "HEAD", "--not", "--branches", "--tags", "--remotes")
			if err != nil {
				c.unreadable = true
				return c
			}
			c.detached, _ = strconv.Atoi(strings.TrimSpace(string(out)))
		}
	} else {
		// Everything here goes with the directory: branch and tag commits
		// and a detached HEAD's, minus what a remote keeps. An unborn HEAD
		// (an orphan branch) still leaves the other branches to count.
		args := []string{"rev-list", "--count", "--branches", "--tags"}
		if born {
			args = append(args, "HEAD")
		}
		out, err := gitx.Run(ctx, path, nil, append(args, "--not", "--remotes")...)
		if err != nil {
			c.unreadable = true
			return c
		}
		c.unpushed, _ = strconv.Atoi(strings.TrimSpace(string(out)))
	}
	if !linked && !readKeptRefs(ctx, &c) {
		c.unreadable = true
	}
	return c
}

// readKeptRefs counts what else a standalone repository keeps that the
// branch/tag/HEAD count misses: stash entries, and commits only a non-branch
// ref holds (refs/argo/abort-backup/*, refs/notes/*, ...). A linked
// worktree's refs live in the main repository and survive its deletion.
func readKeptRefs(ctx context.Context, c *checkout) bool {
	stash, err := gitx.Run(ctx, c.path, nil, "stash", "list", "--format=%H")
	if err != nil {
		return false
	}
	c.stashes = len(strings.Fields(string(stash)))
	refs, err := gitx.Run(ctx, c.path, nil, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return false
	}
	var parts []string
	for _, ref := range strings.Fields(string(refs)) {
		if ref == "refs/stash" || strings.HasPrefix(ref, "refs/heads/") ||
			strings.HasPrefix(ref, "refs/tags/") || strings.HasPrefix(ref, "refs/remotes/") {
			continue
		}
		out, err := gitx.Run(ctx, c.path, nil, "rev-list", "--count", ref, "--not", "--branches", "--tags", "--remotes")
		if err != nil {
			return false
		}
		if n, _ := strconv.Atoi(strings.TrimSpace(string(out))); n > 0 {
			parts = append(parts, fmt.Sprintf("%d 个提交只在 %s 上", n, ref))
		}
	}
	c.refsOnly = strings.Join(parts, "，")
	return true
}

func checkoutPaths(cs []checkout) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.path
	}
	return out
}

func checkoutsIn(cs []checkout, dir string) []checkout {
	var out []checkout
	for _, c := range cs {
		if within(c.path, dir) {
			out = append(out, c)
		}
	}
	return out
}

func countLosing(cs []checkout) int {
	n := 0
	for _, c := range cs {
		if c.losing() {
			n++
		}
	}
	return n
}

// sameCheckouts: the same paths with the same state the user confirmed.
func sameCheckouts(a, b []checkout) bool {
	return slices.Equal(a, b)
}

// pruneWorktrees drops the deleted linked worktrees from their main
// repositories' lists; prune only touches entries whose directory is gone.
func pruneWorktrees(cs []checkout) {
	seen := map[string]bool{}
	for _, c := range cs {
		if !c.linked || c.commonDir == "" || seen[c.commonDir] {
			continue
		}
		seen[c.commonDir] = true
		gitx.Run(context.Background(), "", nil, "--git-dir="+c.commonDir, "worktree", "prune")
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

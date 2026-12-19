package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/worktrees"
	"loom/internal/worktreesetup"
)

const worktreeHelp = `argo worktree — list, clean and initialise Git worktrees of a Project

  argo worktree list [--project ID|all] [--json]
      Lists every worktree of every Git repository in the current Project
      (or --project ID / all). Only repositories added to a Project are read;
      no directory is scanned. Each row shows branch, HEAD, whether it is
      merged into its base, ahead/behind, tracked and untracked changes, last
      commit time, disk usage (bounded; "—" when it cannot be measured), the
      Argo tasks/races/terminals using it, other live processes working in it
      (a CLI typed by hand, a script, another terminal multiplexer) and whether
      it is locked or prunable.
  argo worktree remove <path> [--project ID] [--force] [--ignore-protection] [--ignore-occupants] [--delete-branch]
      Removes one worktree. Without --force the command refuses unless the
      worktree has no running Agent/terminal, no other live process working in
      it, no changes, is merged into base and is not locked. A live Agent
      outside Argo always refuses, even with --force/--ignore-occupants; other
      processes (a shell, an editor) are removed only after --ignore-occupants
      confirms it (the refusal lists them; --force alone is not that
      confirmation). Non-Git keep state read from serve (unsaved editor
      changes, review comments, Tracker/MR links) keeps it too; the refusal lists
      it and --ignore-protection confirms deleting it. A main checkout is never
      removed. The branch is kept unless --delete-branch is given, and then
      only when it is merged.
  argo worktree prune [--project ID] [--rescue] [<path>...]
      Without paths, lists the stale records (directory gone) and clears
      nothing. With paths, clears only those records, one by one. A record
      whose HEAD commit no branch or tag contains is kept unless --rescue
      first saves it under refs/argo/rescue/.
  argo worktree setup show <path> [--json]
      Shows a repository's worktree copy/init/archive settings and, when
      <path> is a worktree, its state and port segment.
  argo worktree setup set <path> [--copy PATTERN]... [--init CMD] [--archive CMD]
                             [--check CMD] [--timeout 10m] [--port-base 20000] [--json]
      Saves initialisation settings in Argo's state directory; no repository
      file is written. --copy replaces the list; repeat it or use commas.
      --check is the default Argo check of background tasks in this repository
      (see argo task start --check); --check '' clears it.
  argo worktree setup run <path> [--json]
      Runs copy + init in an existing worktree now and waits for the result.
  argo worktree external [--project ID] [--json]
      Lists the worktrees found under the Project's scan roots, plus the ones
      the user showed or adopted. Everything there is hidden by default and
      Argo never deletes it.
  argo worktree check [--project ID|all] [--base REF] [--json]
      Read-only merge preflight. For every worktree it predicts, with
      git merge-tree (temporary object directory; no work tree, index or ref
      is written), whether merging its HEAD into --base (default: each
      repository's own base branch) is clean, and warns when two or more
      worktrees of one repository carry changes to the same file (uncommitted
      changes included). Exit code 1 when any merge is predicted to conflict.
  argo worktree scan-root list|add|remove [<dir>] [--project ID] [--json]
      A scan root is a directory the user explicitly added; only those are
      read (up to depth 8 and 20000 directories), and no git process starts.
  argo worktree show|hide|adopt|release <path> [--project ID]
      show: make an external worktree visible in Argo; hide: hide it again;
      adopt: keep it visible and never delete it (task cleanup included);
      release: drop that protection, still visible. None of them touches the
      checkout; to delete it use git worktree remove yourself.

Exit codes: 0 success, 1 refused/failed, 2 usage error, 124 timeout.
`

func worktreeCommand(args []string) error {
	if len(args) == 0 {
		fmt.Print(worktreeHelp)
		return usageError(errors.New("缺少子命令；运行 argo worktree --help"))
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(worktreeHelp)
		return nil
	}
	switch args[0] {
	case "list", "ls":
		return worktreeList(args[1:])
	case "check":
		return worktreeCheck(args[1:])
	case "remove", "rm", "delete":
		return worktreeRemove(args[1:])
	case "prune":
		return worktreePrune(args[1:])
	case "external":
		return worktreeExternal(args[1:])
	case "scan-root":
		return worktreeScanRoot(args[1:])
	case "show":
		return worktreeExternalSet(args[1:], workspace.ExternalShown)
	case "hide":
		return worktreeExternalSet(args[1:], workspace.ExternalHidden)
	case "adopt":
		return worktreeExternalSet(args[1:], workspace.ExternalAdopted)
	case "release":
		return worktreeExternalSet(args[1:], workspace.ExternalShown)
	case "setup":
		return worktreeSetupCommand(args[1:], os.Stdout)
	}
	return suggestSubcommandError("worktree", args[0], nativeSubcommandNames("worktree"))
}

func worktreeService(store *workspace.Store) *worktrees.Service {
	return worktrees.New(worktrees.Options{
		Store:     store,
		Terminals: cliWorktreeTerminals,
		// Processes outside Argo (a CLI typed by hand, a script, another
		// terminal multiplexer) are read from the process table; the scanner
		// lives for this command, so idle time is unknown on the first read.
		Occupants: worktrees.NewOccupantScanner().Scan,
		// The non-Git keep state lives in serve (M4); ask it instead of
		// deleting on the assumption that nothing would be lost.
		Protect:      cliWorktreeProtection,
		SetupBusy:    worktreesetup.Busy, // BG3-03
		ReadStatus:   worktreesetup.ReadWorkTreeStatus,
		DetachShared: worktreesetup.DetachSharedLinks,
		BeforeRemove: func(ctx context.Context, req worktrees.BeforeRemoveRequest) error {
			return worktreesetup.BeforeRemoveContext(ctx, req.Path)
		},
		AfterRemove: func(_ context.Context, req worktrees.BeforeRemoveRequest) {
			if err := worktreesetup.Release(req.Path); err != nil {
				fmt.Fprintf(os.Stderr, "回收 %s 的端口段失败：%v\n", req.Path, err)
			}
		},
	})
}

// cliWorktreeTerminals reads ptyd directly. A daemon that is not running has
// no terminals; any other failure is returned so removal can refuse to guess.
func cliWorktreeTerminals() ([]worktrees.Terminal, error) {
	socket, err := ptyd.SocketPath()
	if err != nil {
		return nil, err
	}
	list, err := (&ptyd.Client{Socket: socket}).List()
	if errors.Is(err, ptyd.ErrUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]worktrees.Terminal, 0, len(list))
	for _, info := range list {
		t := worktrees.Terminal{ID: info.ID, WS: info.WS, Title: info.Title, CWD: info.CWD, CwdNow: info.CwdNow, Alive: info.Alive, PID: info.PID}
		if len(info.Agent) > 0 {
			var m struct {
				Run     string `json:"run"`
				Profile string `json:"profile"`
			}
			if json.Unmarshal(info.Agent, &m) == nil && m.Run != "" {
				t.AgentRun, t.AgentProfile = m.Run, m.Profile
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// worktreeDefaultProject infers the current Project from the cwd, or uses the
// only Project. Anything ambiguous asks for --project instead of guessing.
func worktreeDefaultProject(store *workspace.Store) (string, error) {
	projects, err := store.Projects()
	if err != nil {
		return "", err
	}
	if len(projects) == 0 {
		return "", errors.New("还没有项目；先在 Argo 里添加项目")
	}
	if len(projects) == 1 {
		return projects[0].ID, nil
	}
	cwd, err := os.Getwd()
	if err == nil {
		cwd = filepath.Clean(cwd)
		var hits []string
		for _, p := range projects {
			for _, r := range p.Roots {
				if withinPath(cwd, r.Path) {
					hits = append(hits, p.ID)
					break
				}
			}
		}
		if len(hits) == 1 {
			return hits[0], nil
		}
	}
	return "", errors.New("有多个项目，请用 --project 指定（或 --project all 查看全部）")
}

func withinPath(path, root string) bool {
	if path == root {
		return true
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

func worktreeList(args []string) error {
	f := flag.NewFlagSet("worktree list", flag.ContinueOnError)
	project := f.String("project", "", "project id, or \"all\" for every project")
	asJSON := f.Bool("json", false, "print the listing as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo worktree list [--project ID|all] [--json]"))
	}
	store, err := workspace.Open()
	if err != nil {
		return worktreeErr(err)
	}
	id := *project
	if id == "" {
		if id, err = worktreeDefaultProject(store); err != nil {
			return usageError(err)
		}
	}
	svc := worktreeService(store)
	res, err := svc.List(context.Background(), id)
	if err != nil {
		return worktreeErr(err)
	}
	annotateCLIWorktrees(&res)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	if len(res.Worktrees) == 0 {
		fmt.Println("没有 Git 工作树")
		return nil
	}
	fmt.Printf("项目 %s · 仓库 %d · 工作树 %d · 可安全删除 %d · 失效 %d\n",
		projectNames(res.Projects), len(res.Repos), len(res.Worktrees), res.SafeCount, res.PrunableCount)
	for _, e := range res.Worktrees {
		fmt.Printf("%s %s\n", worktreeMark(e), e.Path)
		meta := []string{}
		if e.Branch != "" {
			meta = append(meta, "分支 "+e.Branch)
		} else if e.Detached {
			meta = append(meta, "分离 HEAD")
		}
		if e.Main {
			meta = append(meta, "主检出")
		} else {
			if e.Merged {
				meta = append(meta, "已合入 "+e.Base)
			} else if e.Base != "" {
				meta = append(meta, "未合入 "+e.Base)
			}
			if e.Ahead > 0 {
				meta = append(meta, fmt.Sprintf("ahead %d", e.Ahead))
			}
			if e.Behind > 0 {
				meta = append(meta, fmt.Sprintf("behind %d", e.Behind))
			}
		}
		if e.Tracked+e.Untracked > 0 {
			meta = append(meta, fmt.Sprintf("改动 %d 已跟踪 / %d 未跟踪", e.Tracked, e.Untracked))
		}
		if e.Locked {
			meta = append(meta, "已锁"+lockSuffix(e.LockReason))
		}
		if e.Prunable || e.Missing {
			meta = append(meta, "失效"+pruneSuffix(e.PruneReason))
		}
		if e.SizeBytes != nil {
			meta = append(meta, humanSize(*e.SizeBytes))
		} else if e.SizeNote != "" {
			meta = append(meta, "大小 —（"+e.SizeNote+"）")
		}
		if !e.LastCommit.IsZero() {
			meta = append(meta, "最后提交 "+e.LastCommit.Format("2006-01-02 15:04"))
		}
		if e.PortRange != "" {
			meta = append(meta, "端口段 "+e.PortRange)
		}
		if e.SetupState != "" && e.SetupState != "none" {
			meta = append(meta, "初始化 "+setupStateText(e.SetupState))
		}
		if e.OccupantsUnknown {
			meta = append(meta, "占用未知（读不到进程）")
		}
		if len(e.Occupants) > 0 {
			texts := make([]string, len(e.Occupants))
			for i, o := range e.Occupants {
				texts[i] = o.Text()
			}
			meta = append(meta, "占用 "+strings.Join(texts, "、"))
		}
		for _, a := range e.Associations {
			meta = append(meta, "关联 "+a.Label)
		}
		// Non-Git keep state comes from serve; show what keeps an entry or
		// why the state is unknown, so "safe" never silently turns into a
		// guess (M4).
		if e.ProtectionError != "" {
			meta = append(meta, "非 Git 状态读取失败")
		}
		for _, r := range e.KeepReasons {
			meta = append(meta, "保留 "+r.Label)
		}
		fmt.Println("    " + strings.Join(meta, " · "))
	}
	for _, w := range res.Warnings {
		fmt.Println("注意：" + w)
	}
	return nil
}

// worktreeCheck is the read-only merge preflight (featscan4 #5): it predicts
// each worktree's merge into --base and reports files changed in several
// worktrees at once. A predicted conflict makes it exit 1 so merge scripts
// can stop before attempting the real merge.
func worktreeCheck(args []string) error {
	f := flag.NewFlagSet("worktree check", flag.ContinueOnError)
	project := f.String("project", "", "project id, or \"all\" for every project")
	base := f.String("base", "", "target ref; default: each repository's own base branch")
	asJSON := f.Bool("json", false, "print the preflight as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo worktree check [--project ID|all] [--base REF] [--json]"))
	}
	if strings.HasPrefix(*base, "-") {
		return usageError(errors.New("base 不合法"))
	}
	store, err := workspace.Open()
	if err != nil {
		return worktreeErr(err)
	}
	id := *project
	if id == "" {
		if id, err = worktreeDefaultProject(store); err != nil {
			return usageError(err)
		}
	}
	svc := worktreeService(store)
	res, err := svc.Precheck(context.Background(), id, *base)
	if err != nil {
		return worktreeErr(err)
	}
	// The conflict verdict is the same in text and JSON mode: the structured
	// answer is always written first, and only then does the conflict status
	// become the process exit code (1), so JSON callers keep a machine-readable
	// stdout while merge scripts can still gate on the status.
	conflicts := 0
	for _, m := range res.Merges {
		if m.Supported && !m.Clean && m.Error == "" {
			conflicts++
		}
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return err
		}
	} else {
		if !res.Supported {
			fmt.Printf("git 版本 %s 不支持 merge-tree --write-tree（需要 2.38+），跳过合并预测；同改文件仍给出。\n", res.Git)
		}
		baseLabel := res.Base
		if baseLabel == "" {
			baseLabel = "各仓库默认 base"
		}
		for _, m := range res.Merges {
			switch {
			case m.Error != "":
				fmt.Printf("? %s：%s\n", m.Path, m.Error)
			case !m.Supported:
				// no merge prediction on this git; nothing to print per row
			case m.Clean:
				fmt.Printf("✓ %s → %s：干净\n", m.Path, m.Base)
			default:
				fmt.Printf("✗ %s（%s）→ %s：冲突 %d 个文件：%s\n", m.Path, firstNonEmptyStr(m.Branch, shortRef(m.Head)), m.Base, len(m.Conflicts), strings.Join(m.Conflicts, "、"))
			}
		}
		if len(res.SameFiles) > 0 {
			fmt.Printf("同改文件 %d 个：\n", len(res.SameFiles))
			for _, w := range res.SameFiles {
				names := make([]string, len(w.Worktrees))
				for i, p := range w.Worktrees {
					names[i] = filepath.Base(p)
				}
				fmt.Printf("  %s：%s\n", w.Path, strings.Join(names, "、"))
			}
		}
		for _, warning := range res.Warnings {
			fmt.Println("注意：" + warning)
		}
		fmt.Printf("基准 %s · 工作树 %d 个 · 预测冲突的工作树 %d 个 · 同改文件 %d 个\n",
			baseLabel, len(res.Merges), conflicts, len(res.SameFiles))
	}
	if conflicts > 0 {
		return fmt.Errorf("预测到 %d 个工作树合入会冲突，请先处理", conflicts)
	}
	return nil
}

func shortRef(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// annotateCLIWorktrees mirrors the API: the manager's listing shows the
// v1.43 segment and initialisation state for Argo worktrees.
func annotateCLIWorktrees(res *worktrees.ListResult) {
	cache := map[string]worktreesetup.Config{}
	for i := range res.Worktrees {
		e := &res.Worktrees[i]
		if st, ok := worktreesetup.StatusForPath(e.Path); ok {
			e.PortRange, e.SetupState, e.SetupError = st.PortRange, st.State, st.Error
		}
		cfg, ok := cache[e.Repo]
		if !ok {
			if c, _, err := worktreesetup.LoadConfig(e.Repo); err == nil {
				cfg = c
			}
			cache[e.Repo] = cfg
		}
		e.ArchiveCommand = cfg.Archive
	}
}

func setupStateText(state string) string {
	switch state {
	case "pending", "running":
		return "中"
	case "failed":
		return "失败"
	case "succeeded":
		return "完成"
	default:
		return state
	}
}

func worktreeMark(e worktrees.Entry) string {
	switch {
	case e.Main:
		return "·"
	case e.Safe:
		return "✓"
	case e.Prunable || e.Missing:
		return "!"
	default:
		return "·"
	}
}

func projectNames(ps []worktrees.ProjectRef) string {
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = p.Name
	}
	sort.Strings(names)
	return strings.Join(names, "、")
}

func lockSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return "（" + reason + "）"
}

func pruneSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return "（" + reason + "）"
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func worktreeRemove(args []string) error {
	// The documented form puts the path first (remove <path> [--force]), but
	// Go's flag package stops at the first positional. Take that path out
	// before parsing so both flag orders work.
	var path string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		path, args = args[0], args[1:]
	}
	f := flag.NewFlagSet("worktree remove", flag.ContinueOnError)
	project := f.String("project", "", "project id (inferred from the path when omitted)")
	force := f.Bool("force", false, "delete even with changes or unmerged commits, after the caller confirmed")
	ignoreProtection := f.Bool("ignore-protection", false, "delete even when non-Git work (unsaved editor changes, unresolved or unsent review comments, Tracker/MR links) would be lost; the refusal lists it")
	ignoreOccupants := f.Bool("ignore-occupants", false, "delete despite normal/unknown outside processes in the worktree; the refusal lists them. A live Agent always refuses")
	deleteBranch := f.Bool("delete-branch", false, "also delete the branch when it is merged")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if path == "" {
		if f.NArg() == 1 {
			path = f.Arg(0)
		} else {
			return usageError(errors.New("usage: argo worktree remove <path> [--project ID] [--force] [--ignore-protection] [--ignore-occupants] [--delete-branch]"))
		}
	} else if f.NArg() != 0 {
		return usageError(errors.New("usage: argo worktree remove <path> [--project ID] [--force] [--ignore-protection] [--ignore-occupants] [--delete-branch]"))
	}
	if !filepath.IsAbs(path) {
		return usageError(errors.New("需要一个绝对路径"))
	}
	if err := requireOperatorCLI("argo worktree remove", false, "删除工作树属于 destructive，仅允许用户交互终端直接执行（后台任务工作树请用 argo task worktree remove）"); err != nil {
		return err
	}
	store, err := workspace.Open()
	if err != nil {
		return worktreeErr(err)
	}
	svc := worktreeService(store)
	id := *project
	if id == "" {
		if id, err = svc.FindProject(context.Background(), path); err != nil {
			return worktreeErr(err)
		}
	}
	res, err := svc.Remove(context.Background(), worktrees.RemoveRequest{Project: id, Path: path, Force: *force, IgnoreProtection: *ignoreProtection, IgnoreOccupants: *ignoreOccupants, DeleteBranch: *deleteBranch})
	if err != nil {
		var fr *worktrees.ForceRequired
		if errors.As(err, &fr) {
			printForceDetails(os.Stderr, fr.Entry)
		}
		return worktreeErr(err)
	}
	fmt.Printf("已删除 %s", res.Path)
	if res.Branch != "" {
		if res.BranchDeleted {
			fmt.Printf("，并删除分支 %s", res.Branch)
		} else {
			fmt.Printf("（分支 %s 保留", res.Branch)
			if res.BranchError != "" {
				fmt.Printf("：%s", res.BranchError)
			}
			fmt.Print("）")
		}
	}
	fmt.Println()
	if len(res.Tasks) > 0 {
		fmt.Printf("已标记任务记录：%s\n", strings.Join(res.Tasks, "、"))
	}
	if res.Message != "" {
		fmt.Println(res.Message)
	}
	return nil
}

func printForceDetails(w *os.File, e worktrees.Entry) {
	fmt.Fprintf(w, "拒绝删除 %s：%s\n", e.Path, strings.Join(e.Reasons(), "、"))
	if len(e.Changed) > 0 {
		fmt.Fprintln(w, "会丢失这些改动：")
		for _, p := range e.Changed {
			fmt.Fprintln(w, "  "+p)
		}
		if e.ChangedMore {
			fmt.Fprintln(w, "  …")
		}
	}
	if !e.Merged && e.Ahead > 0 {
		fmt.Fprintf(w, "有 %d 个未合入的提交。\n", e.Ahead)
	}
	if e.Ignored > 0 {
		sample := strings.Join(e.IgnoredSample, "、")
		if e.Ignored > len(e.IgnoredSample) {
			sample += "…"
		}
		fmt.Fprintf(w, "包含 %d 个被 .gitignore 忽略的文件", e.Ignored)
		if sample != "" {
			fmt.Fprintf(w, "（如 %s）", sample)
		}
		fmt.Fprintln(w, "，删除后无法恢复。")
	}
	if len(e.Occupants) > 0 || e.OccupantsUnknown {
		fmt.Fprintln(w, "外部进程不由 --force 覆盖：确认要连同它们一起删除，加 --ignore-occupants；外部 Agent 始终拒绝。")
	}
	if len(e.KeepReasons) > 0 && e.GitSafe && e.Ignored == 0 {
		fmt.Fprintln(w, "以上非 Git 内容不由 --force 覆盖：确认要连同它们一起删除，加 --ignore-protection 重新执行；也可先到「工作树管理」复核。")
		return
	}
	if len(e.KeepReasons) > 0 {
		fmt.Fprintln(w, "以上非 Git 内容不由 --force 覆盖：要连同它们一起删除时再加 --ignore-protection；也可先到「工作树管理」复核。")
	}
	fmt.Fprintln(w, "确认内容后加 --force 重新执行。")
}

// worktreePrune lists the stale records without arguments; it clears only
// the paths named on the command line (BG80-01). --rescue first saves an
// unreferenced HEAD commit under refs/argo/rescue/.
func worktreePrune(args []string) error {
	f := flag.NewFlagSet("worktree prune", flag.ContinueOnError)
	project := f.String("project", "", "project id (inferred when omitted)")
	rescue := f.Bool("rescue", false, "save unreferenced HEAD commits under refs/argo/rescue/ before clearing")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	paths := make([]string, 0, f.NArg())
	for _, p := range f.Args() {
		abs, err := filepath.Abs(p)
		if err != nil {
			return usageError(err)
		}
		paths = append(paths, abs)
	}
	if len(paths) > 0 {
		if err := requireOperatorCLI("argo worktree prune", false, "清理失效工作树记录属于 destructive，仅允许用户交互终端直接执行"); err != nil {
			return err
		}
	}
	store, err := workspace.Open()
	if err != nil {
		return worktreeErr(err)
	}
	id := *project
	if id == "" {
		if id, err = worktreeDefaultProject(store); err != nil {
			return usageError(err)
		}
	}
	if len(paths) == 0 {
		prunable, err := worktrees.New(worktrees.Options{Store: store}).ListPrunable(context.Background(), id)
		if err != nil {
			return worktreeErr(err)
		}
		for _, e := range prunable {
			line := "  " + e.Path
			if e.Branch != "" {
				line += "（分支 " + e.Branch + "）"
			} else {
				line += "（分离 HEAD " + e.Head + "）"
			}
			if e.Unreferenced {
				line += " · HEAD 的提交没有分支或标签引用，需加 --rescue 先保存"
			}
			fmt.Println(line)
		}
		if len(prunable) == 0 {
			fmt.Println("没有失效的工作树记录")
			return nil
		}
		return fmt.Errorf("以上 %d 个失效记录未清理；确认后把要清理的路径作为参数重新执行（argo worktree prune <路径>…）", len(prunable))
	}
	svc := worktreeService(store)
	req := worktrees.PruneRequest{Project: id, Paths: paths}
	if *rescue {
		req.Rescue = paths
	}
	res, err := svc.Prune(context.Background(), req)
	if err != nil {
		return worktreeErr(err)
	}
	for _, r := range res.Rescued {
		fmt.Printf("已保存 %s 的提交 %s 到 %s\n", r.Path, r.Commit, r.Ref)
	}
	fmt.Printf("已清理 %d 个失效记录\n", res.RemovedCount)
	for _, r := range res.Repos {
		for _, p := range r.Removed {
			fmt.Println("  " + p)
		}
		if r.Error != "" {
			fmt.Fprintf(os.Stderr, "%s：%s\n", r.Repo, r.Error)
		}
	}
	for _, x := range res.Failed {
		fmt.Fprintf(os.Stderr, "未清理 %s：%s\n", x.Path, x.Error)
	}
	if len(res.Failed) > 0 {
		return fmt.Errorf("%d 个路径未清理", len(res.Failed))
	}
	return nil
}

// worktreeErr keeps the documented exit statuses: context deadlines are 124,
// everything else the control package's failure status.
// worktreeExternal lists the Project's scan roots and the worktrees found
// under them, with the state the user chose for each (2026-11-10).
func worktreeExternal(args []string) error {
	f := flag.NewFlagSet("worktree external", flag.ContinueOnError)
	project := f.String("project", "", "project id")
	asJSON := f.Bool("json", false, "print as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo worktree external [--project ID] [--json]"))
	}
	store, err := workspace.Open()
	if err != nil {
		return worktreeErr(err)
	}
	id := *project
	if id == "" {
		if id, err = worktreeDefaultProject(store); err != nil {
			return usageError(err)
		}
	}
	svc := worktreeService(store)
	entries, warnings, err := svc.ScanExternal(context.Background(), id)
	if err != nil {
		return worktreeErr(err)
	}
	roots, err := cliScanRoots(store, id)
	if err != nil {
		return worktreeErr(err)
	}
	if *asJSON {
		printJSON(struct {
			ScanRoots []string                  `json:"scanRoots"`
			External  []worktrees.ExternalEntry `json:"external"`
			Warnings  []string                  `json:"warnings,omitempty"`
		}{roots, entries, warnings})
		return nil
	}
	fmt.Printf("扫描根 %d 个", len(roots))
	if len(roots) > 0 {
		fmt.Printf("（%s）", strings.Join(roots, "、"))
	}
	fmt.Printf(" · 外部工作树 %d 个（默认隐藏；Argo 不会删除它们）\n", len(entries))
	for _, e := range entries {
		state := map[string]string{workspace.ExternalShown: "已显示", workspace.ExternalAdopted: "已接管", workspace.ExternalHidden: "隐藏"}[e.State]
		if state == "" {
			state = e.State
		}
		fmt.Printf("%s %s\n", stateMark(e.State), e.Path)
		meta := []string{state}
		if e.RepoName != "" {
			meta = append(meta, "仓库 "+e.RepoName)
		}
		if e.Branch != "" {
			meta = append(meta, "分支 "+e.Branch)
		} else if e.Detached {
			meta = append(meta, "分离 HEAD")
		}
		if e.ScanRoot != "" {
			meta = append(meta, "扫描根 "+e.ScanRoot)
		}
		if e.Missing {
			meta = append(meta, "目录已不存在")
		}
		if e.Error != "" && !e.Missing {
			meta = append(meta, e.Error)
		}
		fmt.Println("    " + strings.Join(meta, " · "))
	}
	for _, w := range warnings {
		fmt.Println("注意：" + w)
	}
	return nil
}

func stateMark(state string) string {
	switch state {
	case workspace.ExternalAdopted:
		return "◆"
	case workspace.ExternalShown:
		return "✓"
	default:
		return "·"
	}
}

func cliScanRoots(store *workspace.Store, id string) ([]string, error) {
	p, err := store.GetProject(id)
	if err != nil {
		return nil, err
	}
	return p.ScanRoots, nil
}

func worktreeScanRoot(args []string) error {
	if len(args) == 0 {
		return usageError(errors.New("usage: argo worktree scan-root list|add|remove [<dir>] [--project ID]"))
	}
	action := args[0]
	switch action {
	case "-h", "--help", "help":
		fmt.Print(worktreeHelp)
		return nil
	case "list", "ls", "add", "remove", "rm":
	default:
		return usageError(fmt.Errorf("unknown scan-root action %q; use list, add or remove", action))
	}
	f := flag.NewFlagSet("worktree scan-root", flag.ContinueOnError)
	project := f.String("project", "", "project id")
	asJSON := f.Bool("json", false, "print as JSON")
	pos, err := parseInterspersed(f, args[1:])
	if err != nil {
		return err
	}
	switch action {
	case "list", "ls":
		if len(pos) != 0 {
			return usageError(errors.New("usage: argo worktree scan-root list [--project ID] [--json]"))
		}
	case "add", "remove", "rm":
		if len(pos) != 1 {
			return usageError(errors.New("usage: argo worktree scan-root add|remove <目录> [--project ID]"))
		}
		if _, err := filepath.Abs(pos[0]); err != nil {
			return usageError(err)
		}
		actionName := "argo worktree scan-root remove"
		if action == "add" {
			actionName = "argo worktree scan-root add"
		}
		if err := requireOperatorCLI(actionName, false, "扫描根修改属于 write-global，请改用 argo-cli api POST /api/projects/<ID>/worktrees/scan-roots（或 /remove）提交用户审批"); err != nil {
			return err
		}
	}
	store, err := workspace.Open()
	if err != nil {
		return worktreeErr(err)
	}
	id := *project
	if id == "" {
		if id, err = worktreeDefaultProject(store); err != nil {
			return usageError(err)
		}
	}
	switch action {
	case "list", "ls":
		roots, err := cliScanRoots(store, id)
		if err != nil {
			return worktreeErr(err)
		}
		if *asJSON {
			printJSON(roots)
			return nil
		}
		if len(roots) == 0 {
			fmt.Println("没有扫描根；用 argo worktree scan-root add <目录> 添加")
			return nil
		}
		for _, root := range roots {
			fmt.Println(root)
		}
		return nil
	case "add", "remove", "rm":
		path, err := filepath.Abs(pos[0])
		if err != nil {
			return usageError(err)
		}
		svc := worktreeService(store)
		var p workspace.Project
		if action == "add" {
			p, err = svc.AddScanRoot(id, path)
		} else {
			p, err = svc.RemoveScanRoot(id, path)
		}
		if err != nil {
			return worktreeErr(err)
		}
		if action == "add" {
			fmt.Printf("已添加扫描根 %s（共 %d 个）\n", path, len(p.ScanRoots))
		} else {
			fmt.Printf("已移除扫描根 %s（剩 %d 个）\n", path, len(p.ScanRoots))
		}
		return nil
	}
	return usageError(fmt.Errorf("unknown scan-root action %q; use list, add or remove", action))
}

// worktreeExternalSet shows, hides, adopts or releases one external worktree.
func worktreeExternalSet(args []string, state string) error {
	var path string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		path, args = args[0], args[1:]
	}
	f := flag.NewFlagSet("worktree external", flag.ContinueOnError)
	project := f.String("project", "", "project id (inferred from the path when omitted)")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if path == "" && f.NArg() == 1 {
		path = f.Arg(0)
	} else if path != "" && f.NArg() != 0 {
		return usageError(errors.New("usage: argo worktree show|hide|adopt|release <path> [--project ID]"))
	}
	if path == "" {
		return usageError(errors.New("usage: argo worktree show|hide|adopt|release <path> [--project ID]"))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return usageError(err)
	}
	actionName := "argo worktree external"
	switch state {
	case workspace.ExternalShown:
		actionName = "argo worktree show"
	case workspace.ExternalHidden:
		actionName = "argo worktree hide"
	case workspace.ExternalAdopted:
		actionName = "argo worktree adopt"
	}
	if err := requireOperatorCLI(actionName, false, "外部工作树状态修改属于 write-global，请改用 argo-cli api POST /api/projects/<ID>/worktrees/external 提交用户审批"); err != nil {
		return err
	}
	store, err := workspace.Open()
	if err != nil {
		return worktreeErr(err)
	}
	svc := worktreeService(store)
	id := *project
	if id == "" {
		if id, err = svc.ExternalProject(abs); err != nil {
			return usageError(err)
		}
	}
	if _, err := svc.SetExternal(context.Background(), id, abs, state); err != nil {
		return worktreeErr(err)
	}
	switch state {
	case workspace.ExternalHidden:
		fmt.Printf("已隐藏 %s（目录没有改动）\n", abs)
	case workspace.ExternalAdopted:
		fmt.Printf("已接管 %s：Argo 不会删除它；需要时用 git worktree remove 自己删除\n", abs)
	case workspace.ExternalShown:
		fmt.Printf("已显示 %s（未接管，可随时隐藏）\n", abs)
	}
	return nil
}

func worktreeErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return &control.Error{Msg: err.Error(), Code: control.CodeWaitTimeout}
	}
	return err
}

// stringList collects a repeatable, comma/newline separated flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		part = strings.TrimSpace(part)
		if part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}

func worktreeSetupCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(out, worktreeHelp)
		return usageError(errors.New("缺少子命令；运行 argo worktree --help"))
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprint(out, worktreeHelp)
		return nil
	case "show":
		return worktreeSetupShow(rest, out)
	case "set":
		return worktreeSetupSet(rest, out)
	case "run":
		return worktreeSetupRun(rest, out)
	default:
		return usageError(fmt.Errorf("未知的 worktree setup 子命令 %q", sub))
	}
}

func worktreeSetupShow(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("worktree setup show", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	path, args, err := splitPath(args)
	if err != nil {
		return err
	}
	if err := parseCommand(fs, args); err != nil {
		return err
	}
	if path == "" {
		if fs.NArg() != 1 {
			return usageError(errors.New("用法：argo worktree setup show <path> [--json]"))
		}
		path = fs.Arg(0)
	} else if fs.NArg() != 0 {
		return usageError(errors.New("用法：argo worktree setup show <path> [--json]"))
	}
	view, err := worktreesetup.LoadConfigView(path)
	if err != nil {
		return err
	}
	cfg := view.Config
	var st worktreesetup.Status
	if view.Worktree != "" {
		st, _ = worktreesetup.StatusForDir(view.Worktree)
	}
	if *asJSON {
		payload := map[string]any{"repo": view.Repo, "portBase": view.PortBase, "config": cfg, "supported": true}
		if view.Worktree != "" {
			payload["worktree"] = view.Worktree
			payload["status"] = st
		}
		b, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Fprintln(out, string(b))
		return nil
	}
	fmt.Fprintf(out, "仓库：%s\n", view.Repo)
	if view.Worktree != "" {
		fmt.Fprintf(out, "工作树：%s\n", view.Worktree)
		fmt.Fprintf(out, "状态：%s\n", st.State)
		if st.PortRange != "" {
			fmt.Fprintf(out, "端口段：%s（ARGO_PORT=%d）\n", st.PortRange, st.Port)
		}
		if st.Error != "" {
			fmt.Fprintf(out, "错误：%s\n", st.Error)
		}
		if st.LogPath != "" {
			fmt.Fprintf(out, "日志：%s\n", st.LogPath)
		}
	}
	fmt.Fprintf(out, "端口起点：%d\n", view.PortBase)
	if len(cfg.Copy) == 0 {
		fmt.Fprintln(out, "复制文件：（无）")
	} else {
		fmt.Fprintf(out, "复制文件：%s\n", strings.Join(cfg.Copy, ", "))
	}
	fmt.Fprintf(out, "初始化命令：%s\n", emptyDash(cfg.Init))
	fmt.Fprintf(out, "归档命令：%s\n", emptyDash(cfg.Archive))
	fmt.Fprintf(out, "Argo 复核命令：%s\n", emptyDash(cfg.Check))
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = worktreesetup.DefaultTimeout
	}
	fmt.Fprintf(out, "超时：%s\n", timeout)
	return nil
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "（无）"
	}
	return s
}

func worktreeSetupSet(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("worktree setup set", flag.ContinueOnError)
	var copy stringList
	fs.Var(&copy, "copy", "file or glob relative to the primary checkout; repeatable")
	initCmd := fs.String("init", "", "initialisation command run in the new worktree")
	archiveCmd := fs.String("archive", "", "archive command run before Argo removes the worktree")
	checkCmd := fs.String("check", "", "default Argo check for background tasks in this repository (empty clears it)")
	timeout := fs.String("timeout", "", "command timeout, e.g. 10m or 600")
	portBase := fs.Int("port-base", 0, "first candidate port segment start (default 20000)")
	asJSON := fs.Bool("json", false, "JSON output")
	path, rest, err := splitPath(args)
	if err != nil {
		return err
	}
	if err := parseCommand(fs, rest); err != nil {
		return err
	}
	if path == "" {
		if fs.NArg() != 1 {
			return usageError(errors.New("用法：argo worktree setup set <path> [flags]"))
		}
		path = fs.Arg(0)
	} else if fs.NArg() != 0 {
		return usageError(errors.New("用法：argo worktree setup set <path> [flags]"))
	}
	provided := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	var timeoutSeconds int
	if provided["timeout"] {
		timeoutSeconds, err = parseSeconds(*timeout)
		if err != nil {
			return err
		}
	}
	if !provided["port-base"] {
		portBase = nil
	}
	if err := requireOperatorCLI("argo worktree setup set", false, "工作树初始化配置属于 write-global，请改用 argo-cli settings set worktree --repo <仓库绝对路径> --data <JSON> 提交用户审批"); err != nil {
		return err
	}
	view, err := worktreesetup.UpdateConfig(path, portBase, func(cfg *worktreesetup.Config) {
		if provided["copy"] {
			cfg.Copy = copy
			if len(cfg.CopyModes) > 0 {
				kept := make(map[string]bool, len(copy))
				for _, p := range copy {
					if p = strings.TrimSpace(p); p != "" {
						kept[p] = true
					}
				}
				pruned := map[string]worktreesetup.CopyMode{}
				for k, mode := range cfg.CopyModes {
					if trimmed := strings.TrimSpace(k); kept[trimmed] {
						pruned[trimmed] = mode
					}
				}
				if len(pruned) == 0 {
					cfg.CopyModes = nil
				} else {
					cfg.CopyModes = pruned
				}
			}
		}
		if provided["init"] {
			cfg.Init = *initCmd
		}
		if provided["archive"] {
			cfg.Archive = *archiveCmd
		}
		if provided["check"] {
			cfg.Check = *checkCmd
		}
		if provided["timeout"] {
			cfg.TimeoutSeconds = timeoutSeconds
		}
	})
	if err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{"repo": view.Repo, "portBase": view.PortBase, "config": view.Config}, "", "  ")
		fmt.Fprintln(out, string(b))
		return nil
	}
	fmt.Fprintf(out, "已保存 %s 的工作树初始化配置\n", view.Repo)
	return nil
}

func parseSeconds(v string) (int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, errors.New("超时不能为空")
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n <= 0 {
			return 0, errors.New("超时必须大于 0")
		}
		return n, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("超时格式不对 %q（如 10m 或 600）", v)
	}
	if d <= 0 {
		return 0, errors.New("超时必须大于 0")
	}
	return int(d / time.Second), nil
}

func worktreeSetupRun(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("worktree setup run", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	path, rest, err := splitPath(args)
	if err != nil {
		return err
	}
	if err := parseCommand(fs, rest); err != nil {
		return err
	}
	if path == "" {
		if fs.NArg() != 1 {
			return usageError(errors.New("用法：argo worktree setup run <path> [--json]"))
		}
		path = fs.Arg(0)
	} else if fs.NArg() != 0 {
		return usageError(errors.New("用法：argo worktree setup run <path> [--json]"))
	}
	if err := requireOperatorCLI("argo worktree setup run", false, "运行工作树初始化命令属于 write-global，仅允许用户交互终端直接执行"); err != nil {
		return err
	}
	st, err := worktreesetup.RunSync("", path)
	if *asJSON {
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Fprintln(out, string(b))
	} else if st.Worktree != "" {
		fmt.Fprintf(out, "工作树：%s\n状态：%s\n", st.Worktree, st.State)
		if st.PortRange != "" {
			fmt.Fprintf(out, "端口段：%s\n", st.PortRange)
		}
		if st.LogPath != "" {
			fmt.Fprintf(out, "日志：%s\n", st.LogPath)
		}
		if err != nil && st.LogTail != "" {
			fmt.Fprintf(out, "日志尾部：\n%s\n", st.LogTail)
		}
	}
	return err
}

// splitPath accepts the documented path-first form while still allowing
// flags before the path. A flag value is never mistaken for the path because
// only the first argument is considered here.
func splitPath(args []string) (string, []string, error) {
	if len(args) > 0 && (!strings.HasPrefix(args[0], "-") || args[0] == "-") {
		return args[0], args[1:], nil
	}
	return "", args, nil
}

// BG2-02: task worktree removal (task worktree remove, race pick) refuses a
// checkout with a live terminal in it; every loomd process reads ptyd.
// WF-FF: the safe fast-forward of a local default branch asks the same
// question about the main checkout, plus the running tasks.
func init() {
	providers.TerminalsIn = terminalsIn
	providers.OccupantsIn = func(ctx context.Context, roots []string, exclude []int) (map[string][]providers.OccupantInfo, error) {
		terms, err := cliWorktreeTerminals()
		if err != nil {
			return nil, err
		}
		for _, t := range terms {
			if t.Alive && t.PID > 0 {
				exclude = append(exclude, t.PID)
			}
		}
		scanner := worktrees.NewOccupantScanner()
		got, err := scanner.Scan(ctx, roots, exclude)
		out := make(map[string][]providers.OccupantInfo, len(got))
		for root, list := range got {
			rows := make([]providers.OccupantInfo, len(list))
			for i, o := range list {
				rows[i] = providers.OccupantInfo{PID: o.PID, Command: o.Command, Agent: o.Agent, Engine: o.Engine, Host: o.Host, IdleSeconds: o.IdleSeconds}
			}
			out[root] = rows
		}
		return out, err
	}
	workspace.WritersIn = providers.LiveWritersIn
}

func terminalsIn(path string) ([]string, error) {
	list, err := cliWorktreeTerminals()
	if err != nil {
		return nil, err
	}
	return terminalsUnder(list, path), nil
}

// terminalsUnder names the live terminals that started or now are in path.
func terminalsUnder(list []worktrees.Terminal, path string) []string {
	// Either side may be spelled through a symlink (macOS /tmp, a linked
	// home): compare resolved paths.
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	root := real(path)
	var names []string
	for _, t := range list {
		in := func(p string) bool { return p != "" && withinPath(real(p), root) }
		if !t.Alive || !(in(t.CWD) || in(t.CwdNow)) {
			continue
		}
		name := t.Title
		if name == "" {
			name = t.ID
		}
		names = append(names, name)
	}
	return names
}

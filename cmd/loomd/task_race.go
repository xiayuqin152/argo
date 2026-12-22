package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/install"
	"loom/internal/paths"
)

const raceHelp = `  argo task race start --name <N> (--cli a,b,c | --role <角色> --count <k>) [-w <repo>]
      (-f <提示词文件> | PROMPT) [--with FILE …] [--base <ref>] [--autonomy …]
      [--check "<shell 命令>" [--check-timeout 10m]]
      Same task, several CLIs: one worktree task per member on branch
      race/<N>/<member>, all from one base commit (--base resolved once). A
      validation failure creates nothing; a member that fails to start rolls
      back the ones already created by this command. --check runs once in each
      member's worktree after it reports_done (/bin/sh -c, default timeout 10m,
      output in the task directory); a failing check never changes the task.
      A prompt from -f or stdin is limited to 16 MiB (usage error above that).
  argo task race status <N> [--json]    Comparison table: state, duration, commits,
                                         files and +/- against the base (committed /
                                         uncommitted), check result, worker summary.
  argo task race pick <N> <member> [--merge [--into <worktree>]] [--force] [--ignore-protection] [--ignore-occupants]
      Records the winner and removes the losers' clean worktrees (branches are
      always kept). A loser with files matched by .gitignore is kept and named
      in the refusal; --force confirms deleting those files too. Non-Git keep
      state read from serve (unsaved editor changes, review comments, Tracker/MR
      links) is listed in the refusal and kept; --ignore-protection confirms
      deleting it too. Other live processes are listed in the refusal;
      --ignore-occupants confirms deleting the directory under them, while a
      live Agent always refuses. --merge first
      runs git merge --no-ff on the winner's branch
      in the repo's main checkout, only when that checkout is clean and on the
      base branch and the winner's worktree is fully committed; a conflict is
      aborted and reported. Any refusal changes nothing and prints the manual
      merge command. Without --merge the repo checkout is not touched.
      --into merges into that integration checkout of the repository
      instead (clean, on a branch, no unfinished writer task in it).
`

func taskRace(args []string) error {
	if len(args) == 0 {
		return usageError(errors.New("usage: argo task race start|status|pick …\n\n" + raceHelp))
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Print(raceHelp)
		return nil
	case "start":
		return raceStart(args[1:])
	case "status":
		return raceStatus(args[1:])
	case "pick":
		return racePick(args[1:])
	}
	return suggestSubcommandError("task race", args[0], nativeSubcommandNames("task race"))
}

// raceError reports a refusal: bad requests are usage errors (exit 2), the
// rest (a pick that refuses, git failing) exit 1.
func raceError(err error) error {
	var re *providers.RaceError
	if errors.As(err, &re) && re.Kind == "invalid" {
		return usageError(err)
	}
	return err
}

// raceStartError maps every validation refusal of `race start` to exit 2.
// Unlike a pick, which reports an operation failure (exit 1), a start that
// refuses because its name exists or a branch is taken is the documented
// usage class: nothing was created and retrying the same command cannot work.
func raceStartError(err error) error {
	var re *providers.RaceError
	if errors.As(err, &re) && (re.Kind == "invalid" || re.Kind == "conflict") {
		return usageError(err)
	}
	return err
}

func raceStart(args []string) error {
	f := flag.NewFlagSet("task race start", flag.ContinueOnError)
	name := f.String("name", "", "race name (also the branch prefix race/<name>/)")
	clis := f.String("cli", "", "comma-separated CLIs, one member each")
	role := f.String("role", "", "role whose CLI every member uses")
	count := f.Int("count", 0, "number of members with --role")
	workdir := f.String("w", "", "repository (default: the current directory)")
	file := f.String("f", "", "read the prompt from this file (- for stdin)")
	base := f.String("base", "", "base ref (default: the repository's current branch), resolved once")
	sparse := f.String("sparse", "", "check out only a saved sparse preset (by name) or a comma-separated list of repository-relative directories in every member")
	check := f.String("check", "", "shell command run in each member's worktree after it reports_done")
	checkTimeout := f.String("check-timeout", "", "limit for one check run (default 10m)")
	autonomy := f.String("autonomy", "", "explicit capability: full, workspace-shell, workspace, readonly")
	var withFiles []string
	f.Func("with", "shared rule file prepended to the prompt (repeatable)", func(v string) error {
		withFiles = append(withFiles, v)
		return nil
	})
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if *name == "" {
		return usageError(errors.New("--name is required"))
	}
	var list []string
	for _, c := range strings.Split(*clis, ",") {
		if c = strings.TrimSpace(c); c != "" {
			list = append(list, c)
		}
	}
	prompt, err := readPrompt(*file, f.Args())
	if err != nil {
		return err
	}
	executable, err := paths.Executable()
	if err != nil {
		return err
	}
	rec, err := providers.StartRace(providers.RaceSpec{
		Name: *name, CLIs: list, Role: *role, Count: *count, Workdir: *workdir, Prompt: prompt, With: withFiles,
		Base: *base, Check: *check, CheckTimeout: *checkTimeout, Autonomy: *autonomy, Sparse: *sparse,
	}, install.StablePath(executable))
	if err != nil {
		return raceStartError(err)
	}
	fmt.Println(rec.ID)
	fmt.Printf("已启动同题比较「%s」：%d 个成员，base %s（%s），仓库 %s\n", rec.ID, len(rec.Members), rec.Base, shortHash(rec.BaseCommit), rec.Repo)
	for _, m := range rec.Members {
		fmt.Printf("  %-12s %s  %s  %s\n", m.Name, m.Task, m.CLI, m.Branch)
	}
	fmt.Printf("对比：argo task race status %s；选定：argo task race pick %s <成员> [--merge]\n", rec.ID, rec.ID)
	return nil
}

func raceStatus(args []string) error {
	f := flag.NewFlagSet("task race status", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print the comparison as JSON")
	ids, err := manyIDs(f, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil || len(ids) != 1 {
		return usageError(errors.New("usage: argo task race status <name> [--json]"))
	}
	v, err := providers.RaceStatus(ids[0])
	if err != nil {
		return raceError(err)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	printRace(v)
	return nil
}

func changeText(c providers.RaceChange) string { return fmt.Sprintf("+%d/-%d", c.Added, c.Deleted) }

// CheckText is the check column; the same words the page shows.
func checkText(c providers.RaceCheckView) string {
	switch c.State {
	case "none":
		return "未设置检查"
	case "waiting":
		return "等待完成"
	case "checking":
		return "检查中"
	case "passed":
		return fmt.Sprintf("通过（%s）", (time.Duration(c.DurationMs) * time.Millisecond).Round(100*time.Millisecond))
	case "failed":
		code := -1
		if c.ExitCode != nil {
			code = *c.ExitCode
		}
		return fmt.Sprintf("失败 exit %d", code)
	case "timeout":
		return "超时"
	case "skipped":
		return "未运行"
	}
	return "出错"
}

func printRace(v providers.RaceView) {
	fmt.Printf("同题比较 %s · base %s（%s）· %s\n", v.ID, v.Base, shortHash(v.BaseCommit), v.Repo)
	if v.Check != "" {
		fmt.Printf("检查：%s\n", v.Check)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "成员\tCLI\t状态/结果\t用时\t提交\t文件\t+/-\t已提交\t未提交\t检查\t汇报")
	for _, m := range v.Members {
		name := m.Name
		if m.Winner {
			name += " ★"
		}
		state := m.State
		if m.Outcome != "" && m.Outcome != m.State {
			state += "/" + m.Outcome
		}
		took := "-"
		if m.DurationSec > 0 || m.State == providers.TaskDone {
			took = (time.Duration(m.DurationSec) * time.Second).String()
		}
		uncommitted := fmt.Sprintf("%d 文件 %s", m.Uncommitted.Files, changeText(m.Uncommitted))
		if m.WorktreeRemoved {
			uncommitted = "工作树已删除"
		}
		summary := m.Summary
		if m.Error != "" {
			summary = "出错：" + m.Error
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%s\t%d 文件 %s\t%s\t%s\t%s\n", name, m.CLI, state, took, m.Commits, m.Total.Files, changeText(m.Total),
			m.Committed.Files, changeText(m.Committed), uncommitted, checkText(m.Check), model.Clip(summary, 80))
	}
	tw.Flush()
	for _, m := range v.Members {
		switch m.Check.State {
		case "failed", "timeout", "error":
			fmt.Printf("\n%s 的检查%s（日志 %s）：\n", m.Name, checkText(m.Check), m.Check.Log)
			if m.Check.Error != "" {
				fmt.Println("  " + model.OneLine(m.Check.Error))
			}
			for _, l := range m.Check.Tail {
				fmt.Println("  " + l)
			}
		}
	}
	if v.Winner != "" {
		fmt.Printf("\n已选：%s", v.Winner)
		if v.Merged != nil {
			fmt.Printf("，已合并到 %s（%s）", v.Base, shortHash(v.Merged.Commit))
		}
		fmt.Println()
	} else if v.Settled {
		fmt.Printf("\n选定：argo task race pick %s <成员> [--merge]\n", v.ID)
	}
}

func racePick(args []string) error {
	f := flag.NewFlagSet("task race pick", flag.ContinueOnError)
	merge := f.Bool("merge", false, "merge the winner into the base branch of the repo's main checkout (git merge --no-ff)")
	force := f.Bool("force", false, "also delete loser worktrees that contain files matched by .gitignore")
	ignoreProtection := f.Bool("ignore-protection", false, "delete loser worktrees even when non-Git work (unsaved editor changes, unresolved or unsent review comments, Tracker/MR links) would be lost; the refusal lists it")
	ignoreOccupants := f.Bool("ignore-occupants", false, "delete loser worktrees despite normal/unknown outside processes; the refusal lists them. A live Agent always refuses")
	into := f.String("into", "", "with --merge: merge into this integration checkout of the repository instead of the main checkout")
	ids, err := manyIDs(f, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil || len(ids) != 2 {
		return usageError(errors.New("usage: argo task race pick <name> <member> [--merge [--into <worktree>]] [--force] [--ignore-protection] [--ignore-occupants]"))
	}
	if *into != "" && !*merge {
		return usageError(errors.New("--into 只能和 --merge 一起使用"))
	}
	res, err := providers.PickRaceInto(ids[0], ids[1], *merge, *into, providers.RemoveOptions{Force: *force, IgnoreProtection: *ignoreProtection, IgnoreOccupants: *ignoreOccupants})
	if err != nil {
		return raceError(err)
	}
	fmt.Printf("已选择 %s（分支 %s）\n", res.Winner, res.Branch)
	for _, r := range res.Removed {
		fmt.Printf("已删除败者工作树：%s（%s）\n", r.Member, r.Path)
	}
	fmt.Printf("分支全部保留：%s\n", strings.Join(res.Kept, "、"))
	if res.Merged != nil && res.Merged.Into != "" {
		fmt.Printf("已合并到 %s：%s\n", res.Merged.Into, shortHash(res.Merged.Commit))
	} else if res.Merged != nil {
		fmt.Printf("已合并到 base：%s\n", shortHash(res.Merged.Commit))
	}
	return nil
}

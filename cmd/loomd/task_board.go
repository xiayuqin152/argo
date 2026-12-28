package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
)

const boardHelp = `  argo task board [<id…>] [--run RUN] [--team NAME] [--parent ID|--children] [-w DIR] [--since 24h] [--json]
      The review board (UT-07): one line per task family (a start and all its
      send/answer/--again rounds) with rounds, state and outcome, commits,
      files and +/- lines of its worktree against base (committed and
      uncommitted), and the latest report's summary. Select by execution or
      family ids, by --run (default LOOM_RUN_ID when nothing else is given),
      by --team (tasks without a lead started with --team), by --parent ID or
      --children (only direct child families of ID or the calling task/Lead),
      or by -w DIR (workdir or worktree repository inside DIR). --since
      leaves out families that ended before then. Read-only apart from
      reconciling unfinished rounds, like task list.
  argo task preflight [<id…>] [--run RUN] [--parent ID|--children] [-w DIR] [--into REF] [--json]
      Merge preflight (FT30-02) of the same families: for every ended one
      with a worktree, whether its branch merges cleanly into REF (default:
      its own base ref) and which files conflict, then each pair of branches
      of one repository against each other. Uses git merge-tree (git 2.38+;
      older git prints that it cannot check). Committed work only; nothing
      in any checkout or the repository changes. Exit 1 when anything conflicts.
  argo task review <id> [--state pending|changes|accepted|merged] [--head REF]
      [--merge REF] [--notes FILE] [--json]
      The LD's review state of the task family (UT-09); without --state it
      prints it (and reports stale if the branch's tree SHA changed since
      accepted). accepted without --head records the branch tip and tree SHA.
      --notes copies FILE (≤1 MiB) and sends it once, before the text of the
      family's next send or answer (the record keeps its sha256).
  argo task merge <id> --into <worktree> [--require-reviewed] [--json]
      Merges the family's branch (git merge --no-ff) into an integration
      checkout of the same repository (UT-10): its latest round must have
      ended with everything committed; the target must be clean, on a branch
      and not written by an unfinished task. --require-reviewed refuses unless
      the family holds an accepted review matching its current branch tree SHA.
      A conflict is aborted and named. Records the family as merged with the commit.
  --family <id> / --name <名字> [--run RUN] [--team NAME]
      send, wait, status, diff, read and result also take a family instead of
      an execution id and act on its latest round: --family takes the
      family id (the first round's id, or any of its execution ids), --name
      the first-round family name or latest round name among the tasks of --run
      (default LOOM_RUN_ID; empty means tasks without a lead), narrowed by --team.
      A name shared by several families is an error that lists their ids.
`

// taskRefs are the --family/--name/--run flags of commands that address a
// task family's latest round instead of one execution (UT-03).
type taskRefs struct {
	families, names []string
	run, team       string
}

func addTaskRefs(f *flag.FlagSet) *taskRefs {
	r := &taskRefs{}
	f.Func("family", "act on the latest round of this task family (repeatable for wait)", func(v string) error {
		r.families = append(r.families, v)
		return nil
	})
	f.Func("name", "act on the latest round of the task family with this name (repeatable for wait)", func(v string) error {
		r.names = append(r.names, v)
		return nil
	})
	f.StringVar(&r.run, "run", os.Getenv("LOOM_RUN_ID"), "team whose task names --name looks up (default LOOM_RUN_ID; empty: tasks without a lead)")
	f.StringVar(&r.team, "team", "", "with --name: only tasks started with this --team")
	return r
}

// ids parses args and returns the execution ids they name: positional ids
// as given, then each --family and --name resolved to its latest round.
func (r *taskRefs) ids(f *flag.FlagSet, args []string, many bool) ([]string, error) {
	ids, err := collectIDs(f, args)
	if err != nil {
		return nil, err
	}
	return r.resolve(f, ids, many)
}

func (r *taskRefs) resolve(f *flag.FlagSet, ids []string, many bool) ([]string, error) {
	for _, fam := range r.families {
		t, err := providers.ResolveTaskRef(providers.TaskRef{Family: fam})
		if err != nil {
			return nil, err
		}
		ids = append(ids, t.ID)
	}
	for _, name := range r.names {
		t, err := providers.ResolveTaskRef(providers.TaskRef{Name: name, Run: r.run, Team: r.team})
		if err != nil {
			return nil, err
		}
		ids = append(ids, t.ID)
	}
	if len(ids) == 0 || !many && len(ids) != 1 {
		what := "<id>"
		if many {
			what = "<id…>"
		}
		return nil, usageError(fmt.Errorf("usage: argo %s %s（或 --family <id> / --name <名字>）", f.Name(), what))
	}
	return ids, nil
}

func taskBoard(args []string) error {
	f := flag.NewFlagSet("task board", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print the rows as JSON")
	rows, err := boardRows(f, args)
	if rows == nil && err != nil {
		return err
	}
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(rows); err != nil {
			return err
		}
	} else {
		printBoard(rows)
	}
	return damagedTasks(err)
}

func taskPreflight(args []string) error {
	f := flag.NewFlagSet("task preflight", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print the preflight as JSON")
	into := f.String("into", "", "branch or ref to merge into (default: each task's base ref)")
	rows, err := boardRows(f, args)
	if rows == nil && err != nil {
		return err
	}
	p := providers.MergePreflight(rows, *into)
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(p); err != nil {
			return err
		}
	} else {
		printPreflight(p)
	}
	if err := damagedTasks(err); err != nil {
		return err
	}
	if !p.Supported {
		return &control.Error{Msg: "这台主机的 git 太旧（需要 2.38+），无法预检：" + p.Git, Code: control.CodeFailed}
	}
	for _, r := range p.Rows {
		if len(r.Conflicts) > 0 || r.Error != "" {
			return &control.Error{Msg: "task preflight: 有冲突或无法预检的分支", Code: control.CodeFailed}
		}
	}
	if len(p.Pairs) > 0 {
		return &control.Error{Msg: "task preflight: 有互相冲突的分支", Code: control.CodeFailed}
	}
	return nil
}

func printPreflight(p providers.Preflight) {
	if !p.Supported {
		fmt.Println("这台主机的 git 太旧（需要 2.38+），无法预检：" + p.Git)
		return
	}
	if len(p.Rows) == 0 {
		fmt.Println("没有已结束、带工作树的任务")
		return
	}
	for _, r := range p.Rows {
		switch {
		case r.Error != "":
			fmt.Printf("%s %s → %s：无法预检：%s\n", r.Family, r.Branch, r.Into, r.Error)
		case len(r.Conflicts) > 0:
			fmt.Printf("%s %s → %s：冲突 %d 个文件：%s\n", r.Family, r.Branch, r.Into, len(r.Conflicts), strings.Join(r.Conflicts, "、"))
		default:
			fmt.Printf("%s %s → %s：可以干净合并\n", r.Family, r.Branch, r.Into)
		}
	}
	for _, x := range p.Pairs {
		if x.Error != "" {
			fmt.Printf("%s × %s：无法预检：%s\n", x.A, x.B, x.Error)
			continue
		}
		fmt.Printf("%s × %s：互相冲突 %d 个文件：%s\n", x.A, x.B, len(x.Files), strings.Join(x.Files, "、"))
	}
}

// boardRows parses the board's selection flags on f and reads its rows.
func boardRows(f *flag.FlagSet, args []string) ([]providers.BoardRow, error) {
	run := f.String("run", "", "families with a round in this team/run")
	team := f.String("team", "", "families started with this --team (tasks without a lead)")
	parent := f.String("parent", "", "only direct child families of this parent task id")
	children := f.Bool("children", false, "only direct child families of the calling task (or Lead run)")
	dir := f.String("w", "", "families whose workdir or worktree repository is inside this directory")
	since := f.String("since", "", "leave out families that ended before this long ago (e.g. 24h)")
	ids, err := collectIDs(f, args)
	if err != nil {
		return nil, err
	}
	parentID := strings.TrimSpace(*parent)
	if *children && parentID != "" {
		return nil, usageError(errors.New("--children 和 --parent 不能同时使用"))
	}
	filter := providers.BoardFilter{IDs: ids, Run: *run, Team: *team, Parent: parentID}
	if *children {
		scope, err := providers.CallerChildScope(*run)
		if err != nil {
			return nil, err
		}
		filter.Run = scope.Run
		if filter.Team == "" {
			filter.Team = scope.Team
		}
		if scope.LeadChildren {
			filter.LeadChildren = true
		} else {
			filter.Parent = firstNonEmptyStr(scope.CallerFamilyID, scope.CallerTaskID)
		}
	}
	if filter.Run == "" && filter.Team == "" && len(ids) == 0 && *dir == "" && filter.Parent == "" && !filter.LeadChildren {
		filter.Run = os.Getenv("LOOM_RUN_ID")
	}
	if *dir != "" {
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return nil, err
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		filter.Dir = abs
	}
	if *since != "" {
		d, err := time.ParseDuration(*since)
		if err != nil || d <= 0 {
			return nil, usageError(fmt.Errorf("invalid --since %q (a duration like 24h)", *since))
		}
		filter.Since = time.Now().Add(-d)
	}
	return providers.TaskBoard(filter, true)
}

// damagedTasks reports the damaged task records a listing skipped.
func damagedTasks(err error) error {
	if err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			fmt.Fprintln(os.Stderr, "argo: 跳过损坏的任务记录："+line)
		}
		return &control.Error{Msg: "部分后台任务记录无法读取，审阅台跳过了这些项（原文件保持原样）；每条后面写了只换回那一条的恢复命令", Code: control.CodeFailed}
	}
	return nil
}

func printBoard(rows []providers.BoardRow) {
	if len(rows) == 0 {
		fmt.Println("没有符合条件的任务")
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "任务族\t名字\tCLI\t轮次\t状态/结果\t提交\t文件\t+/-\t未提交\t汇报")
	for _, r := range rows {
		state := r.State
		if r.Outcome != "" && r.Outcome != r.State {
			state += "/" + r.Outcome
		}
		commits, files, total, uncommitted := "-", "-", "-", "-"
		if w := r.Worktree; w != nil && r.StatsError == "" {
			commits, files, total = fmt.Sprint(w.Commits), fmt.Sprint(w.Total.Files), changeText(w.Total)
			uncommitted = fmt.Sprintf("%d 文件 %s", w.Uncommitted.Files, changeText(w.Uncommitted))
			if w.Removed {
				uncommitted = "工作树已删除"
			}
		}
		summary := r.Summary
		switch {
		case r.StatsError != "":
			summary = "改动统计失败：" + r.StatsError
		case summary == "" && r.Error != "":
			summary = "出错：" + r.Error
		case summary == "" && r.ReportError != "" && providers.TaskMeta{Status: r.State}.Ended():
			summary = r.ReportError
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Family, model.Clip(r.Name, 24), r.CLI, r.Rounds, state, commits, files, total, uncommitted, model.Clip(model.OneLine(summary), 80))
	}
	tw.Flush()
	for _, r := range rows {
		if w := r.Worktree; w != nil {
			fmt.Printf("%s 最新 %s · 分支 %s（base %s %s）· %s\n", r.Family, r.Latest, w.Branch, w.Base, shortHash(w.BaseCommit), w.Path)
		} else if r.Latest != r.Family {
			fmt.Printf("%s 最新 %s · %s\n", r.Family, r.Latest, r.Workdir)
		}
	}
}

func taskReview(args []string) error {
	f := flag.NewFlagSet("task review", flag.ContinueOnError)
	state := f.String("state", "", "pending, changes, accepted or merged")
	head := f.String("head", "", "accepted head (default: the branch tip)")
	merge := f.String("merge", "", "merge commit")
	notes := f.String("notes", "", "review notes sent once with the next send")
	asJSON := f.Bool("json", false, "print the record as JSON")
	ids, err := addTaskRefs(f).ids(f, args, false)
	if err != nil {
		return err
	}
	var (
		r           *providers.TaskReview
		stale       bool
		staleReason string
	)
	if *state == "" {
		if *head != "" || *merge != "" || *notes != "" {
			return usageError(errors.New("--head/--merge/--notes 需要 --state"))
		}
		if err := providers.AuthorizeTaskObservationReadOnly(ids[0]); err != nil {
			return err
		}
		t, err := providers.ReadTask(ids[0])
		if err != nil {
			return err
		}
		if r, err = providers.ReadTaskReview(providers.FamilyID(t)); err != nil {
			return err
		}
		if r != nil && r.State == providers.ReviewAccepted {
			w := t.Worktree
			if w == nil {
				if tasks, lerr := providers.ListTasksReadOnly(); lerr == nil {
					for _, rt := range tasks {
						if providers.FamilyID(rt) == providers.FamilyID(t) && rt.Worktree != nil {
							w = rt.Worktree
						}
					}
				}
			}
			stale, staleReason = providers.TaskReviewFreshness(r, w)
		}
	} else {
		v, err := providers.SetTaskReview(ids[0], providers.ReviewChange{State: *state, Head: *head, Merge: *merge, Notes: *notes})
		if err != nil {
			return err
		}
		r = &v
	}
	if *asJSON {
		if r != nil && stale {
			view := struct {
				providers.TaskReview
				Stale       bool   `json:"stale,omitempty"`
				StaleReason string `json:"stale_reason,omitempty"`
			}{TaskReview: *r, Stale: stale, StaleReason: staleReason}
			return json.NewEncoder(os.Stdout).Encode(view)
		}
		return json.NewEncoder(os.Stdout).Encode(r)
	}
	if r == nil {
		fmt.Println("没有审查记录")
		return nil
	}
	text := reviewText(*r)
	if stale {
		text += " · 已失效（" + staleReason + "）"
	}
	fmt.Println(text)
	return nil
}

func reviewText(r providers.TaskReview) string {
	words := map[string]string{providers.ReviewPending: "待审", providers.ReviewChanges: "打回", providers.ReviewAccepted: "已验收", providers.ReviewMerged: "已合入"}
	text := words[r.State]
	if r.Head != "" {
		text += " · head " + shortHash(r.Head)
	}
	if r.TreeSHA != "" {
		text += " · tree " + shortHash(r.TreeSHA)
	}
	if r.Merge != "" {
		text += " · merge " + shortHash(r.Merge)
	}
	if r.Into != "" {
		text += " · 合到 " + r.Into
	}
	if n := r.Notes; n != nil {
		if n.Attached != "" {
			text += " · 审查意见已随 " + n.Attached + " 发出"
		} else {
			text += " · 审查意见待随下一次 send 发出"
		}
	}
	return text
}

func taskMerge(args []string) error {
	f := flag.NewFlagSet("task merge", flag.ContinueOnError)
	into := f.String("into", "", "integration checkout to merge into")
	requireReviewed := f.Bool("require-reviewed", false, "require an accepted review matching the current branch tree SHA")
	asJSON := f.Bool("json", false, "print the result as JSON")
	ids, err := addTaskRefs(f).ids(f, args, false)
	if err != nil {
		return err
	}
	if *into == "" {
		return usageError(errors.New("usage: argo task merge <id> --into <worktree>"))
	}
	res, err := providers.MergeTaskWithOptions(ids[0], *into, providers.MergeOptions{RequireReviewed: *requireReviewed})
	if err != nil {
		return raceError(err)
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(res)
	}
	fmt.Printf("已把 %s 合并到 %s（%s）：%s；审查状态记为已合入\n", res.Branch, res.Into, res.Target, shortHash(res.Commit))
	return nil
}

// collectIDs parses flags mixed with zero or more ids; "--" ends the flags.
func collectIDs(f *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := parseCommand(f, args); err != nil {
			return nil, err
		}
		rest := f.Args()
		if len(rest) == 0 {
			break
		}
		if endedWithDoubleDash(f, args[:len(args)-len(rest)]) {
			return append(pos, rest...), nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
	return pos, nil
}

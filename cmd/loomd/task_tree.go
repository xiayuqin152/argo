package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
)

func taskTree(args []string) error {
	f := flag.NewFlagSet("task tree", flag.ContinueOnError)
	parent := f.String("parent", "", "only direct child subtrees of this parent execution id (or 'lead')")
	run := f.String("run", "", "filter by team/run identity")
	team := f.String("team", "", "filter by --team name")
	active := f.Bool("active", false, "keep only active branches and unsettled blockers")
	allRounds := f.Bool("all-rounds", false, "include historical rounds under each family")
	asJSON := f.Bool("json", false, "print the hierarchy tree and rollup as JSON")
	ids, err := collectIDs(f, args)
	if err != nil {
		return err
	}
	if len(ids) > 1 {
		return usageError(errors.New("usage: argo task tree [<id>] [--parent ID] [--run RUN] [--team NAME] [--active] [--all-rounds] [--json]"))
	}
	if len(ids) == 1 && strings.TrimSpace(*parent) != "" {
		return usageError(errors.New("task tree: positional <id> and --parent cannot be used together"))
	}
	rootID := ""
	if len(ids) == 1 {
		rootID = ids[0]
	}
	selectedRun := strings.TrimSpace(*run)
	trimmedParent := strings.TrimSpace(*parent)
	if selectedRun == "" && strings.TrimSpace(*team) == "" && rootID == "" &&
		(trimmedParent == "" || strings.EqualFold(trimmedParent, "lead") || strings.EqualFold(trimmedParent, "l0")) {
		selectedRun = strings.TrimSpace(os.Getenv("LOOM_RUN_ID"))
	}
	var runs map[string]bool
	if selectedRun != "" {
		runs, err = providers.TeamRuns(selectedRun)
		if err != nil {
			return err
		}
	}
	tasks, listErr := providers.ListTasksReadOnlyUnordered()
	if listErr != nil {
		for _, line := range strings.Split(listErr.Error(), "\n") {
			if line != "" {
				fmt.Fprintln(os.Stderr, "argo: 跳过损坏的任务记录："+line)
			}
		}
	}
	tasks, err = providers.FilterVisibleTasksForCaller(tasks)
	if err != nil {
		return err
	}
	roots, rollup, buildErr := providers.BuildTaskTree(tasks, runs, providers.TaskTreeOptions{
		RootID:     rootID,
		ParentID:   strings.TrimSpace(*parent),
		Run:        selectedRun,
		Team:       strings.TrimSpace(*team),
		ActiveOnly: *active,
		AllRounds:  *allRounds,
	})
	if buildErr != nil {
		if errors.Is(buildErr, os.ErrNotExist) {
			return usageError(buildErr)
		}
		return buildErr
	}
	if *asJSON {
		out := struct {
			Run    string                    `json:"run,omitempty"`
			Roots  []*providers.TaskTreeNode `json:"roots"`
			Rollup providers.TaskTreeRollup  `json:"rollup"`
		}{Run: selectedRun, Roots: roots, Rollup: rollup}
		if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
			return err
		}
	} else {
		printTaskTreeText(roots, rollup, selectedRun)
	}
	if listErr != nil {
		return &control.Error{
			Msg:  "部分后台任务记录无法读取，层级树跳过了这些项（原文件保持原样）",
			Code: control.CodeFailed,
		}
	}
	return nil
}

func printTaskTreeText(roots []*providers.TaskTreeNode, rollup providers.TaskTreeRollup, run string) {
	if len(roots) == 0 {
		fmt.Println("没有符合条件的任务层级节点")
		return
	}
	header := "L0 Lead"
	if run != "" {
		header += " (" + run + ")"
	}
	if summary := formatTreeRollup(rollup); summary != "" {
		header += " · " + summary
	}
	fmt.Println(header)
	var visit func(nodes []*providers.TaskTreeNode, prefix string)
	visit = func(nodes []*providers.TaskTreeNode, prefix string) {
		for i, n := range nodes {
			last := i == len(nodes)-1
			branch, nextPrefix := "├── ", prefix+"│   "
			if last {
				branch, nextPrefix = "└── ", prefix+"    "
			}
			lvl := "[L?]"
			if n.History {
				lvl = fmt.Sprintf("[第%d/%d轮]", n.Round, n.Rounds)
			} else if n.Level != nil && *n.Level >= 1 {
				lvl = fmt.Sprintf("[L%d]", *n.Level)
			}
			state := n.Status
			if n.Outcome != "" && n.Outcome != n.Status {
				state += "/" + n.Outcome
			}
			roleCLI := n.CLI
			if n.Role != "" {
				roleCLI = n.Role + "/" + n.CLI
			}
			line := fmt.Sprintf("%s%s%s %s %q (%s · %s)", prefix, branch, lvl, n.ID, model.OneLineBounded(n.Name, 36), roleCLI, state)
			if !n.History && n.Rounds > 1 {
				line += fmt.Sprintf(" · 共%d轮", n.Rounds)
			}
			if n.ParentUnrecorded && !n.History {
				line += " · (父级未记录)"
			}
			if sub := formatTreeRollup(n.Subtree); sub != "" && !n.History {
				line += " · [" + sub + "]"
			}
			fmt.Println(line)
			if len(n.Children) > 0 {
				visit(n.Children, nextPrefix)
			}
		}
	}
	visit(roots, "")
}

func formatTreeRollup(r providers.TaskTreeRollup) string {
	if r.Total == 0 {
		return ""
	}
	var parts []string
	if r.Running > 0 {
		parts = append(parts, fmt.Sprintf("%d 运行", r.Running))
	}
	if r.Starting > 0 {
		parts = append(parts, fmt.Sprintf("%d 启动", r.Starting))
	}
	if r.Queued > 0 {
		parts = append(parts, fmt.Sprintf("%d 排队", r.Queued))
	}
	if r.Waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d 受阻", r.Waiting))
	}
	if r.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d 失败", r.Failed))
	}
	if r.Done > 0 {
		parts = append(parts, fmt.Sprintf("%d 完成", r.Done))
	}
	if r.Cancelled > 0 {
		parts = append(parts, fmt.Sprintf("%d 取消", r.Cancelled))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("子树 %d", r.Total)
	}
	return fmt.Sprintf("子树 %d：%s", r.Total, strings.Join(parts, "，"))
}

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
)

func taskDU(args []string) error {
	f := flag.NewFlagSet("task du", flag.ContinueOnError)
	var run string
	f.Func("run", "only executions with this exact recorded run", func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("--run requires a non-empty run ID")
		}
		run = s
		return nil
	})
	asJSON := f.Bool("json", false, "print logical byte counts and paths as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo task du [--run RUN] [--json]"))
	}
	usage, err := providers.ReadTaskDiskUsage(run)
	if err != nil {
		return err
	}
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(usage); err != nil {
			return err
		}
	} else {
		printDiskGroup("任务记录", usage.Records)
		printDiskGroup("独立工作树", usage.Worktrees)
	}
	if usage.UnreadableRecords != 0 {
		return fmt.Errorf("%d 条任务记录无法读取，未纳入统计", usage.UnreadableRecords)
	}
	return nil
}

func printDiskGroup(title string, group providers.TaskDiskGroup) {
	fmt.Printf("%s %d · 已统计 %s · 进行中 %s · 已结束 %s · 无法统计 %d",
		title, len(group.Items)-group.Missing, humanSize(group.Bytes), humanSize(group.ActiveBytes), humanSize(group.EndedBytes), group.Unavailable)
	if group.Missing != 0 {
		fmt.Printf(" · 缺失 %d", group.Missing)
	}
	fmt.Println()
	for _, item := range group.Items {
		if item.Missing {
			continue
		}
		state := "已结束"
		if item.Active {
			state = "进行中"
		}
		if item.Adopted {
			state += " · 接管"
		}
		if len(item.IDs) > 1 {
			state += " · 共享"
		}
		size := "— " + model.OneLine(item.Error)
		if item.Bytes != nil {
			size = humanSize(*item.Bytes)
		}
		fmt.Printf("  %s  %s  %s  %s\n", size, state, model.OneLine(strings.Join(item.IDs, ",")), model.OneLine(item.Path))
	}
}

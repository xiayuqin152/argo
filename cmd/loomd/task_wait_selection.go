package main

import (
	"errors"
	"flag"
	"fmt"

	"loom/internal/agent/providers"
)

func activeWaitIDs(f *flag.FlagSet, refs *taskRefs, ids []string, processOnly bool) ([]string, error) {
	if err := rejectActiveRefs(f, refs, ids, "task wait --active"); err != nil {
		return nil, err
	}
	return providers.SelectActiveTaskIDs(refs.run, processOnly)
}

func activeChildWaitIDs(f *flag.FlagSet, refs *taskRefs, ids []string, processOnly bool) ([]string, error) {
	explicitRun := ""
	mixedRef, emptyExplicitRun := false, false
	f.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "run":
			explicitRun = refs.run
			if explicitRun == "" {
				emptyExplicitRun = true
			}
		case "team", "family", "name":
			mixedRef = true
		}
	})
	if len(ids) > 0 || mixedRef || emptyExplicitRun {
		return nil, usageError(errors.New("task wait --children cannot mix with ids, --family, --name, --team, or empty --run"))
	}
	return providers.SelectActiveChildTaskIDs(explicitRun, processOnly)
}

// Distinct IDs can converge on one automatic successor. Keep its first
// position, preferring a ready observation over one held by an ancestor's
// runner lock so --any never asks the caller to collect it twice.
func uniqueWaitExecutions(tasks []providers.TaskMeta, processOnly bool) []providers.TaskMeta {
	positions := make(map[string]int, len(tasks))
	out := tasks[:0]
	for _, t := range tasks {
		if i, seen := positions[t.ID]; seen {
			if providers.TaskReady(t, processOnly) {
				out[i] = t
			}
			continue
		}
		positions[t.ID] = len(out)
		out = append(out, t)
	}
	return out
}

func rejectActiveRefs(f *flag.FlagSet, refs *taskRefs, ids []string, what string) error {
	// Presence, not value: an explicit --team= / --team "" still mixes an
	// incompatible ref even though its value is empty and indistinguishable
	// from the default. --family/--name are tracked the same way so every
	// mutually exclusive ref shares one presence-based rule.
	explicitRun, mixedRef := false, false
	f.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "run":
			explicitRun = true
		case "team", "family", "name":
			mixedRef = true
		}
	})
	if !explicitRun || refs.run == "" || len(ids) > 0 || mixedRef {
		return usageError(errors.New(what + " requires explicit --run RUN and cannot mix with ids, --family, --name or --team"))
	}
	return nil
}

// An observation-only wait prints published metadata. Native transcript reads
// acquire generation locks, and status/check views may converge old records.
func printActiveWaitTask(t providers.TaskMeta) {
	row := summarizeTaskMode(t, true)
	fmt.Println(taskLine(t))
	if row.Progress != "" {
		fmt.Println("progress:", row.Progress)
	}
	if row.Report != nil {
		fmt.Printf("worker report: %s — %s\n", row.Report.Status, row.Report.Summary)
	}
	for _, question := range row.Questions {
		fmt.Printf("question: %s %s\n", question.ID, question.Text)
	}
	for _, blocker := range row.Blockers {
		fmt.Println("blocked:", blocker)
	}
	if row.ProtocolError != "" {
		fmt.Println("protocol_error:", row.ProtocolError)
	}
	if row.ReportFile != "" {
		fmt.Printf("report_file: %s (argo task read %s --report)\n", row.ReportFile, t.ID)
	}
}

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
)

func taskInbox(args []string) error {
	f := flag.NewFlagSet("task inbox", flag.ContinueOnError)
	run := f.String("run", "", "team for an unaffiliated user terminal; cannot override verified identity")
	limit := f.Int("limit", 50, "maximum messages per page (1–200)")
	after := f.String("after", "", "next_cursor from an earlier inbox page")
	children := f.Bool("children", false, "only direct child executions of the calling task/Leader")
	asJSON := f.Bool("json", false, "print items, pagination and completeness diagnostics")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo task inbox [--run RUN] [--children] [--limit 50] [--after CURSOR] [--json]"))
	}
	view, err := providers.ReadTaskInboxWithOptions(providers.TaskInboxOptions{
		Run:      *run,
		Limit:    *limit,
		After:    *after,
		Children: *children,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(view); err != nil {
			return err
		}
	} else {
		for _, item := range view.Items {
			fmt.Printf("%s %s %s family=%s process=%s outcome=%s", item.At.Format(time.RFC3339Nano), model.OneLine(item.MessageID), item.Kind, model.OneLine(item.TaskID), item.Status, item.Outcome)
			if item.ResultStatus != "" {
				fmt.Printf(" result=%s", item.ResultStatus)
			}
			fmt.Printf(" %s\n", item.Summary)
			if item.ReportFile != "" {
				fmt.Println("  report_file:", model.OneLine(item.ReportFile))
			}
			if item.ProtocolError != "" {
				fmt.Println("  protocol_error (receipt evidence):", item.ProtocolError)
			}
		}
		if len(view.Items) == 0 {
			fmt.Println("No unacknowledged messages in this page.")
		}
		if view.HasMore {
			fmt.Println("next_cursor:", view.NextCursor)
		}
		for _, diagnostic := range view.Diagnostics {
			fmt.Printf("incomplete: %s (%d): %s\n", diagnostic.Code, diagnostic.Count, diagnostic.Message)
		}
	}
	if view.Incomplete {
		return &control.Error{Msg: "task inbox is incomplete; see diagnostics", Code: control.CodeFailed}
	}
	return nil
}

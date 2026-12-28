package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"

	"loom/internal/agent/providers"
)

func taskCompareReports(args []string) error {
	f := flag.NewFlagSet("task compare-reports", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print both complete structured reports and per-index crosschecks")
	run := f.String("run", "", "run for an unaffiliated user terminal; cannot override the caller")
	ids, err := collectIDs(f, args)
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return usageError(errors.New("usage: argo task compare-reports <execution-id> [--run RUN] [--json]"))
	}
	if err := providers.AuthorizeTaskObservationReadOnly(ids[0]); err != nil {
		return err
	}
	// The declaration only selects the request. The existing socket gate
	// authenticates it and the HTTP handler enforces the caller's run/workspace.
	// Avoid cli.context, whose general-purpose read can migrate old manifests.
	declared := os.Getenv("LOOM_RUN_ID")
	if *run != "" && declared != "" && *run != declared {
		return usageError(errors.New("--run cannot override LOOM_RUN_ID"))
	}
	if *run == "" {
		*run = declared
	}
	if *run == "" {
		return usageError(errors.New("需要明确的 run；用户终端可传 --run RUN"))
	}
	path := "/api/agents/" + url.PathEscape(*run) + "/task-reports/" + url.PathEscape(ids[0]) + "/previous"
	raw, err := argoRequest("GET", path, nil)
	if err != nil {
		return err
	}
	var view providers.PreviousTaskReports
	if err := json.Unmarshal(raw, &view); err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(view)
	}
	fmt.Println("prev 仅表示续接；验收范围需看双方摘要。未列出不表示已解决、通过或失败。")
	for _, side := range []struct {
		label string
		value *providers.TaskReportSnapshot
	}{{"上一轮", view.Previous}, {"本轮", &view.Current}} {
		fmt.Println(side.label + "：")
		if side.value == nil {
			fmt.Printf("  %s：%s\n", view.PreviousID, view.Unavailable.Message)
			continue
		}
		fmt.Println("  execution:", side.value.ExecutionID)
		if side.value.Report == nil {
			fmt.Println("  report: 未知（缺少结构化汇报）", side.value.ReportError)
			continue
		}
		// Full original fields (including each verification index) remain in
		// JSON form in the readable output too; no aggregate hides failed swaps.
		data, err := json.MarshalIndent(side.value, "  ", "  ")
		if err != nil {
			return err
		}
		fmt.Println("  " + string(data))
	}
	if view.Verified != nil {
		data, err := json.Marshal(view.Verified)
		if err != nil {
			return err
		}
		fmt.Println("验收配对（原索引从 0 开始，null 为未列出）：", string(data))
	}
	return nil
}

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"loom/internal/agent/ledger"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

const ledgerHelp = `argo ledger — the team run's requirement ledger (docs/api.md v1.33)

  argo ledger list [--open] [--run RUN] [--json]
      Lists this run's requirement items, newest messages as items. --open keeps
      open/doing only. The run defaults to LOOM_RUN_ID; a lead can only read and
      change its own run.
  argo ledger set <item> --status open|doing
  argo ledger set <item> --status done [--evidence TEXT] [--task ID]
  argo ledger set <item> --status declined|dismissed --reason TEXT
  argo ledger set <item> --status superseded --reason TEXT --by ITEM
      Updates one item; all set forms accept --run RUN. done needs evidence
      text or a task id (both may be supplied). --evidence/--task are only for
      done; --reason is only for declined/dismissed/superseded; --by is only
      for superseded. Non-empty fields for other statuses are rejected.
      open/doing clear prior evidence, task, reason and replacement records.
      dismissed is a message that is not a requirement (a greeting): it
      leaves the open count.
  argo ledger split <item> -t TEXT [-t TEXT …]
      Splits one message item into its individual requirements. The original is
      kept as superseded and points at the first new item.

Before claiming work is complete, run ` + "`argo ledger list --open`" + ` and handle every
item. After a context compaction, read the ledger first: it is the durable copy
of what the user actually asked for.
`

func ledgerCommand(args []string) error {
	if len(args) == 0 {
		fmt.Print(ledgerHelp)
		return usageError(errors.New("缺少子命令；运行 argo ledger --help"))
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(ledgerHelp)
		return nil
	}
	switch args[0] {
	case "list", "ls":
		return ledgerList(args[1:])
	case "set":
		return ledgerSet(args[1:])
	case "split":
		return ledgerSplit(args[1:])
	}
	return suggestSubcommandError("ledger", args[0], nativeSubcommandNames("ledger"))
}

func ledgerRunIdentity(explicit string) (string, error) {
	claimed := os.Getenv("LOOM_RUN_ID")
	pid := os.Getpid()

	// Background workers (including same-team, readonly, and L3 workers) are
	// not Leads and may never read or mutate any run's requirement ledger.
	task, err := providers.TaskCallerOf(pid)
	if err != nil {
		return "", err
	}
	if task != nil {
		return "", fmt.Errorf("background task %s cannot access or modify a team run's requirement ledger", task.ID)
	}

	if claimed != "" && explicit != "" && claimed != explicit {
		return "", usageError(errors.New("--run cannot override the current LOOM_RUN_ID"))
	}

	// Interactive Agent callers are strictly bound to their own exact run:
	// ledgers are per-run (resumed Leads get their own copy via ledger.Carry),
	// so passing another or predecessor run must refuse rather than redirect.
	peerRun, err := providers.AgentRunFromPeerReadOnly(pid)
	if err != nil {
		return "", err
	}
	if peerRun != "" {
		if explicit != "" && explicit != peerRun {
			return "", fmt.Errorf("run %q does not match the calling agent run %q", explicit, peerRun)
		}
		if claimed != "" && claimed != peerRun {
			return "", fmt.Errorf("LOOM_RUN_ID=%s does not match the calling agent run %q", claimed, peerRun)
		}
		return peerRun, nil
	}

	// Unaffiliated user terminals must select a run via --run; an environment
	// claim alone is never evidence of run membership.
	if claimed != "" {
		return "", fmt.Errorf("LOOM_RUN_ID=%s does not belong to the calling process; use --run from a user terminal", claimed)
	}
	if explicit == "" {
		return "", usageError(errors.New("需要 LOOM_RUN_ID 或 --run 指定团队 run"))
	}
	return explicit, nil
}

// syncLedgerFromNative reuses the native user-turn parser: no second
// transcript parser exists for the ledger.
func syncLedgerFromNative(run string) error {
	m, err := store.Manifest(run)
	if err != nil {
		return err
	}
	turns, err := providers.LoadUserTurns(m)
	if err != nil {
		return err
	}
	_, err = ledger.Sync(run, turns)
	return err
}

func ledgerList(args []string) error {
	f := flag.NewFlagSet("ledger list", flag.ContinueOnError)
	open := f.Bool("open", false, "only open/doing items")
	runFlag := f.String("run", "", "team run; defaults to LOOM_RUN_ID")
	asJSON := f.Bool("json", false, "print items as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo ledger list [--open] [--run RUN] [--json]"))
	}
	run, err := ledgerRunIdentity(*runFlag)
	if err != nil {
		return err
	}
	if err := syncLedgerFromNative(run); err != nil {
		return err
	}
	l, err := ledger.Load(run)
	if err != nil {
		return err
	}
	items := ledger.Filter(l, *open)
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"run": run, "open": l.Open(), "items": items})
	}
	if len(items) == 0 {
		if *open {
			fmt.Println("没有待办台账项")
		} else {
			fmt.Println("台账为空")
		}
		return nil
	}
	fmt.Printf("台账 %s · 待办 %d\n", run, l.Open())
	for _, it := range items {
		fmt.Printf("%s [%s] %s\n", it.ID, it.Status, it.Summary)
		writeLedgerEvidence(it, "  ")
	}
	return nil
}

func writeLedgerEvidence(it ledger.Item, indent string) {
	if it.Evidence != "" {
		fmt.Printf("%s证据：%s\n", indent, it.Evidence)
	}
	if it.Task != "" {
		fmt.Printf("%s任务：%s\n", indent, it.Task)
	}
	if it.Reason != "" {
		fmt.Printf("%s原因：%s\n", indent, it.Reason)
	}
	if it.SupersededBy != "" {
		fmt.Printf("%s取代：%s\n", indent, it.SupersededBy)
	}
}

func ledgerSet(args []string) error {
	f := flag.NewFlagSet("ledger set", flag.ContinueOnError)
	status := f.String("status", "", "open, doing, done, declined, superseded or dismissed")
	evidence := f.String("evidence", "", "completion evidence text (done only)")
	task := f.String("task", "", "completed by this task id (done only)")
	reason := f.String("reason", "", "why declined, superseded or dismissed (only these statuses)")
	by := f.String("by", "", "the item that supersedes this one (superseded only)")
	runFlag := f.String("run", "", "team run; defaults to LOOM_RUN_ID")
	ids, err := manyIDs(f, args)
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return usageError(errors.New("usage: argo ledger set <item> --status ..."))
	}
	if strings.TrimSpace(*status) == "" {
		return usageError(errors.New("--status is required"))
	}
	run, err := ledgerRunIdentity(*runFlag)
	if err != nil {
		return err
	}
	if err := syncLedgerFromNative(run); err != nil {
		return err
	}
	l, err := ledger.Update(run, ids[0], ledger.Change{
		Status: *status, Evidence: *evidence, Task: *task, Reason: *reason, SupersededBy: *by,
	})
	if err != nil {
		return err
	}
	fmt.Printf("台账 %s 已更新：待办 %d\n", run, l.Open())
	return nil
}

func ledgerSplit(args []string) error {
	f := flag.NewFlagSet("ledger split", flag.ContinueOnError)
	var texts []string
	f.Func("t", "one requirement of the split message (repeatable)", func(v string) error {
		texts = append(texts, v)
		return nil
	})
	runFlag := f.String("run", "", "team run; defaults to LOOM_RUN_ID")
	ids, err := manyIDs(f, args)
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return usageError(errors.New("usage: argo ledger split <item> -t TEXT [-t TEXT …]"))
	}
	if len(texts) < 2 {
		return usageError(errors.New("拆分至少需要两条要求：-t TEXT 可重复"))
	}
	run, err := ledgerRunIdentity(*runFlag)
	if err != nil {
		return err
	}
	if err := syncLedgerFromNative(run); err != nil {
		return err
	}
	l, err := ledger.Split(run, ids[0], texts)
	if err != nil {
		return err
	}
	fmt.Printf("台账 %s 已拆分：待办 %d\n", run, l.Open())
	return nil
}

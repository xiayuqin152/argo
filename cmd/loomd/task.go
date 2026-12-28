package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/install"
	"loom/internal/paths"
)

const taskHelp = `argo task — hand work to another CLI in the background

  argo task start (--role <角色> | --cli <CLI> | --tier <ID> | --review-task <id>) [--model <model>] [--name N] [-w DIR] [-f FILE | PROMPT]
      [--worktree <branch> [--base <ref>]] [--with FILE …] [--context-file FILE …] [--after <id>[,<id>]]
      [--add-dir DIR …] [--auto-continue N] [--team NAME] [--priority high|normal]
      [--adopt-worktree [--base <ref>]] [--force-shared]
      Starts the task and prints its id on the first line. --role takes the
      role's CLI and autonomy from the role table (Argo 设置 → 团队角色);
      --cli overrides the CLI. Started from a main agent in a workspace, the
      task joins that main's team in the Agents panel. Workers use argo-task v1
      assistant frames: progress, question, blocked, result. Ordinary missing
      information uses known conditions; real blockers end the round for an answer.
      --tier selects a profile/model from 设置 → Agent → 模型档位; combine
      with --role to keep its responsibility and autonomy. --model selects a
      native model on --cli/--role (Claude --model, Codex -m), overriding only
      the profile's model arguments. --tier and --model are mutually exclusive;
      --cli with --tier must name that tier's profile. send/answer keep the
      original role, profile, model, autonomy and recorded native home; those
      are not override options on send/answer. --again starts a new native
      session and, when no new role/CLI/tier is selected, defaults to the
      original role/profile/model. --model alone overrides only the model.
      A new role/CLI/tier resolves that choice's profile and default model
      instead of retaining the old model. Without --autonomy, --again starts
      with the original autonomy, then intersects it with the selected or
      inherited role's autonomy when a role is present. This can narrow
      autonomy even with an unchanged role. Explicit --autonomy remains
      subject to the caller's capability limit. The new session resolves
      native home from the selected profile, never an automatic fallback to
      another profile.
      --autonomy full|workspace-shell|workspace|readonly explicitly sets
      capability, not authority to commit/push/deploy. workspace-shell edits
      files and runs any shell command (tests, builds) without sub-agent tools
      (Claude: Agent/Task denied; Codex: workspace-write, multi_agent off).
      A task started from inside a task (its systemd scope, LOOM_TASK_ID or
      process tree) never gets more autonomy than that task; omitted, it takes it. Each managed writer needs a separate checkout.
      --worktree creates a new branch and checkout for this task (the repository
      is -w, default cwd) where the page puts one: repos/<repo>/worktrees/<dir>
      beside a repos/<repo>/main checkout, else <repo>-worktrees/<dir>, with
      <dir> the branch with "/" as "-"; tasks.worktreeRoot, when set, gives
      <root>/<repo>-<hash>/<dir> instead. An
      existing branch is an error and is never overwritten. send/--again reuse
      that checkout. Remove it explicitly with argo task worktree remove <id>
      once it is clean and merged. Initialisation configured with
      argo worktree setup set runs before the Agent starts; --skip-setup
      starts anyway when it failed (never while it is still running).
      --adopt-worktree takes the existing linked worktree -w (its top level,
      on a branch, e.g. repos/<repo>/worktrees/<x>) as the task's worktree:
      nothing is created, task diff and 查看改动 compare it with the
      merge-base of --base (default: the main checkout's current branch) and
      its branch, and task worktree remove never deletes it.
      A writer is refused (write_conflict) while a live interactive Argo
      Agent other than the task's own lead works inside its checkout;
      --force-shared starts it anyway and is kept by send/answer/--again.
      --with FILE prepends a shared rule file to the prompt (repeatable, in
      order); meta records each path and SHA-256. send/answer never reattach
      them, and --again reuses the original prompt. --context-file FILE copies a
      regular non-secret file (no symlinks, ≤1 MiB each, ≤4 MiB total) to a 0400
      read-only snapshot under tasks/<id>/context/ and injects only a compact
      path+sha256 pointer block instead of inlining file contents.
      --review-task <id> starts an independent readonly blind review of that
      ended task family's worktree diff (defaults to reviewer role, enforces
      anti-self-review, strips author prompt/report, and includes full/delta diff
      stats plus objective Check/Guard records). A prompt from -f or stdin is
      limited to 16 MiB (usage error above that; use --with or split the task).
      --after <id>[,<id>] runs only after every prerequisite reports
      reported_done. A failed/cancelled/blocked prerequisite turns this task
      blocked with the reason; it stays queued and task wait exits 3. Queued
      tasks still count as continuing (exit 124).
      At most 10 tasks run at once by default. Configure tasks.limit and
      tasks.limits per CLI in ~/.config/loom/config.json; excess tasks queue.
      tasks.maxLoad (default off, e.g. 0.7) also queues new tasks while the
      1-minute load average per CPU is at or above it; running tasks are not
      affected and the queue is rechecked every 30 s. A queued task prints why
      on its second line; status/list show it (JSON queue_reason, queue_message).
      tasks.maxCPU and tasks.maxMem (0–1, default 0.75 and 0.50) are the
      dispatch limits Argo's machine monitor and status bar mark as 偏高; a
      new task also queues while the machine's sampled CPU busy share or real
      used memory (not page cache) is at or above them, and starts when it
      falls. Sampling failure queues and says so. Each host uses its own
      sample and queue.
      --team NAME groups tasks that have no leader run; Argo shows them in the
      workspace's 「后台任务」 sidebar group (collapsed by default) and in
      GET /api/tasks. send/--again keep it.
      --priority high starts the task before normal ones when it has to queue
      (default: the role's priority, else normal; send/--again keep it). A
      normal task queued for tasks.ageAfter (default 15m) counts as high.
      With maxLoad on, two starts (tasks or Argo checks) are at least
      tasks.admitGap (default 20s) apart, so freed slots fill one by one.
      Argo checks also wait for one of tasks.checks (default 2) check slots
      and for maxLoad; the wait does not count against the check's limit.
      --auto-continue N (0–5, default 0 = off) continues the same session by
      itself, at most N times in a row, when a round ends unreported (the
      worker only wrote text) or on an upstream failure (401/503/529…, after
      a 30 s backoff that doubles). Each continuation is a normal successor
      execution; task wait follows it, task stop <any id of the chain> stops
      it for good, and a send renews the budget. Questions, blockers, partial
      results and other failures never continue.
      --add-dir DIR (repeatable, absolute existing directory, Claude CLIs only)
      is passed to the CLI as --add-dir; send/--again keep it. A writer's
      --add-dir must not overlap another writer's checkout.
      Only readonly tasks retry 429/529 up to 3 times. Write tasks never replay
      their prompt automatically after a rate limit.
      --check CMD [--check-timeout 10m] is the Argo check: once the worker
      reported_done, its runner runs CMD with /bin/sh in the task's directory
      (log in the task's check.log) and records passed/failed/timeout beside
      the worker's own ✓; the outcome and exit code stay the worker's. Without
      --check a task that can write takes its repository's default
      (argo worktree setup set --check), else its role's; --check '' turns
      the default off. send/--again/auto-continue keep the check, and task
      wait (not --process-only) returns once the check is recorded.
      A default runs by itself only on tiers that run commands (full,
      workspace-shell), in the task's own isolation (a workspace-shell Codex
      task's check runs in its workspace-write sandbox); on readonly and
      workspace it shows 「未复核」 and waits for argo task check <id> --yes,
      which runs it as you.
  argo task check <id> [--yes]
      Shows the default check a readonly/workspace task left unconfirmed;
      --yes runs it once as you in the task's directory and prints the
      result (exit 0 passed, 1 otherwise).
  argo task check cancel <id>
      Gives up a check that still waits for its slot (tasks.checks, maxLoad,
      admitGap); it never runs. A check that already runs cannot be
      cancelled. Stopping the ended task, a send/--again into its checkout
      and tasks.checkWait (default 30m in the queue) cancel it too.
  argo task start --again <id> [--role R | --cli C] [--handoff]
      Dispatches the same task again (same prompt and directory), e.g. on
      another CLI for comparison. --handoff (UT-11) instead gives the new CLI
      a handoff as its first message: the original task text inline, the
      latest round's report, blockers, failed checks, report file and the
      worktree's diff --stat, in the same worktree; the family's latest round
      must have ended. Changing CLI/role preserves or narrows autonomy;
      use --autonomy only for an explicitly authorized change.
  argo task send <id> -t <追加指令> [-f FILE] [--force-shared] [--round-name N]
      Continues the ended task's native session with more instructions and
      prints the unique successor id. Requires the latest ended execution and
      the original profile, autonomy and matching effective native home. No running steer.
      A home refusal reports the recorded/current values and their sources, and
      whether the recorded directory is unavailable. Restore that recorded home
      through the original profile or environment, or start a new task; Argo
      does not search other homes or copy credentials.
      --round-name sets only the successor's display Name; omitted, it inherits
      the current round's. --name still selects a task family by its name.
      An older round's id is refused with the latest round's id; --family or
      --name (below) always reach the latest round.
  argo task events <id> [--after SEQ] [--wait] [--timeout 540] [--json]
      Reads typed messages and latest progress. --wait observes until new data
      or a semantic stop. Collection does not acknowledge messages.
  argo task inbox [--run RUN] [--children] [--limit 50] [--after CURSOR] [--json]
      Reads this team's unacknowledged result/question/blocked messages across
      all executions and retries, oldest first (--children limits to direct
      child executions of the calling task or Leader). Uses the same caller identity
      as ack/answer. No refresh, queue dispatch, transcript scan or automatic ack.
      --limit is 1–200; --after takes next_cursor. JSON includes items, has_more,
      incomplete and diagnostics. Incomplete observations exit 1, usage errors 2.
      Pages observe current metadata; restart from the first page after collection.
  argo task ack <id> --through <message-id> [--run RUN]
      Confirms receipt through that message; grants no review/merge authority.
      --through is always required; a missing or bare-number value prints the
      task's current unacknowledged message ids with a copyable command.
  argo task answer <id> --question <message-id> (-t TEXT | -f FILE) [--run RUN]
      Answers an ended execution's question in its same native session.
      ack/answer determine identity from the calling process; LOOM_RUN_ID is only
      a declaration checked against it. A user terminal with no associated run
      may use --run; --run cannot override a verified identity.
  argo task wait <id…> [--timeout 540] [--json|--summary] [--process-only] [--any]
  argo task wait --children [--run RUN] [--timeout 540] [--json|--summary] [--process-only] [--any]
  argo task wait --run RUN --active [--timeout 540] [--json|--summary] [--process-only] [--any]
      --active requires an explicit --run and cannot mix with ids, --family,
      --name or --team. It selects the verified team (including trusted resumed
      runs) once: unfinished executions and ones whose runner/check/guard is
      still settling. No family collapse, queue dispatch, metadata convergence,
      new tasks or automatic successors are added to this frozen set.
      A selected execution stays observed when it ends; already settled results
      are outside --active: collect them with task inbox. Empty selection exits
      0 ([] or empty ready/pending). Text uses metadata, not transcript output.
      A lost runner's unchanged record remains pending until --timeout.
      Strict exit codes: 0 worker reported_done, 1 failed/protocol_error/unsupported,
      124 observation timeout (worker continues), 3 blocked/question, 4 partial/unreported.
      Exit 2 is always a usage error (bad flag or --timeout, a missing or cleaned-up
      task: "任务不存在：<id>" on stderr): do not retry the same command.
      A blocker returns all observed tasks immediately. Recheck other running tasks.
      --process-only explicitly waits for process exit without report acceptance.
      --any returns as soon as one task is ready (ended, or a question/blocker):
      it prints only the ready tasks plus "pending: <id…>", and the exit code
      covers the ready ones. --json prints {"ready":[…],"pending":["<id>",…]}.
      Wait again on the pending ids to take the next one.
      A wait that times out adds, for a worker that looks stuck, the line
      status prints (below); it never returns early for it.
  argo task status <id…> [--json|--summary] Prints its process state and report.
      One id keeps the single text/JSON/summary shape; several ids print
      separated blocks and --json/--summary arrays (like task wait).
      wait/status --summary implies JSON, with compact metadata and counts.
      Long text ends in … when clipped; question ids stay complete. For full
      evidence use task status <id> --json and task read <id> --report.
      For a running worker that looks stuck (the page's 卡住检测: the same
      action failing again and again, a call open too long, no output) it
      adds one line, e.g. 「疑似原地打转：跑测试 ./x 失败 8 次（自 07:12 起）」;
      list prints it under the task, --json carries "stuck". It comes from
      serve; without serve it is left out.
  argo task compare-reports <execution-id> [--run RUN] [--json]
      Reads this exact execution and its recorded prev through the read-only
      report API. No refresh, process/transcript/report-file read or ack.
      prev means continuation; acceptance scope comes from both summaries.
  argo task diff <id> [--stat|--name-only] [--json]
                                         Diff of the registered worktree vs base,
                                         with staged/unstaged/untracked changes separate.
                                         Report commit ancestry is shown separately;
                                         delivery coverage is unknown (commits may be evidence).
                                         To review a chosen commit, use argo review
                                         --repo PATH --base REF --head SHA.
                                         --stat counts untracked files; --name-only
                                         lists all paths. JSON keeps every untracked path.
  argo task result <id>                 Prints its answer so far.
  argo task read <id> [-n 60 | --tail 60] [-f]
                                         Prints its transcript (the last n lines; -f follows).
  argo task read <id> --report          Prints its declared report, without a diff scan.
  argo task list [--run RUN] [--team NAME] [--children] [--json|--summary|--counts] [--active] [--latest]
      Lists executions, newest first. --summary prints compact JSON metadata
      (no full report, coordination, guard or transcript); --active keeps
      unfinished processes, --latest only the current round of each family.
      --counts prints JSON totals by status and recorded profile/model (null
      means unrecorded), with running/starting/queued separate, including zeros.
      It counts executions, or families with --latest (latest chosen before
      filtering); --active still includes queued and starting. It only reads
      published metadata: no refresh, queue dispatch or state writes. Cannot
      combine with --summary; --json is optional. For this team's active rounds:
      argo task list --run RUN --active --latest --counts
  argo task tree [<id>] [--parent ID] [--run RUN] [--team NAME] [--active] [--all-rounds] [--json]
      Prints the read-only L0 -> L1 -> L2 -> L3 hierarchy tree with box-drawing
      connectors, recorded level badges and per-subtree status rollups. No
      queue dispatch, reconciliation or state writes.
  argo task du [--run RUN] [--json]
      Measure saved task records and distinct linked worktrees on demand.
      --run matches the recorded run exactly. Lists logical file sizes,
      largest first, with active and ended totals. No symlink following or deletion.
  argo task worktree remove <id> [--force] [--ignore-protection] [--ignore-occupants]
                                         Removes a task's clean, merged worktree
                                         (branch kept). Files matched by
                                         .gitignore need --force; non-Git keep
                                         reasons (unsaved editor changes, review
                                         comments, links) need --ignore-protection;
                                         other live processes need --ignore-occupants.
                                         A live Agent always refuses.
  argo task stop <id> [--keep-children|--cascade]
                                         Requests a stop (TERM, then KILL after 10s),
                                         cascading deepest-first to active descendants
                                         unless --keep-children is given.
  argo task stop --children [--run RUN]  Stops every active descendant execution in
                                         the verified caller's subtree once.
  argo task stop --active --run RUN     Stops every active execution of the
                                         verified team once (same selection and
                                         run checks as task wait --active --run);
                                         explicit --run, no ids/--family/--name/
                                         --team. Empty selection exits 0.
  argo task reparent <id> --to <parent-id|lead> [--json]
                                         Atomically rebinds a task family's parent
                                         and recomputes subtree levels (up to L3).
` + boardHelp + raceHelp

// taskCommand starts and follows background tasks on other CLIs.
func taskCommand(args []string) error {
	if len(args) == 0 {
		fmt.Print(taskHelp)
		return usageError(errors.New("缺少子命令；运行 argo task --help"))
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(taskHelp)
		return nil
	}
	switch args[0] {
	case "start", "run":
		return taskStart(args[1:])
	case "send":
		return taskSend(args[1:])
	case "events":
		return taskEvents(args[1:])
	case "inbox":
		return taskInbox(args[1:])
	case "ack":
		return taskAck(args[1:])
	case "answer":
		return taskAnswer(args[1:])
	case "_run":
		if len(args) != 2 {
			return usageError(errors.New("usage: argo task _run <id>"))
		}
		return providers.RunTask(args[1])
	case "_check":
		if len(args) != 2 {
			return usageError(errors.New("usage: argo task _check <id>"))
		}
		return providers.RunConfirmedCheck(args[1])
	case "check":
		return taskCheck(args[1:])
	case "_mutate":
		if len(args) != 2 {
			return usageError(errors.New("usage: argo task _mutate <id>"))
		}
		return providers.RunTaskMutation(args[1])
	case "_drain":
		once := false
		if len(args) == 2 && args[1] == "--once" {
			once = true
		} else if len(args) != 1 {
			return usageError(errors.New("usage: argo task _drain [--once]"))
		}
		if err := checkTaskDrainCaller(); err != nil {
			return err
		}
		if once {
			return providers.DrainQueue()
		}
		return providers.RunQueueWaker()
	case "wait":
		return taskWait(args[1:])
	case "result":
		f := flag.NewFlagSet("task result", flag.ContinueOnError)
		ids, err := addTaskRefs(f).ids(f, args[1:], false)
		if err != nil {
			return err
		}
		t, err := readRequiredTask(ids[0])
		if err != nil {
			return err
		}
		if err := providers.AuthorizeTaskObservationReadOnly(t.ID); err != nil {
			return err
		}
		return printOutput(t)
	case "status":
		return taskStatus(args[1:])
	case "compare-reports":
		return taskCompareReports(args[1:])
	case "diff":
		return taskDiff(args[1:])
	case "read":
		return taskRead(args[1:])
	case "list", "ls":
		return taskList(args[1:])
	case "tree":
		return taskTree(args[1:])
	case "du":
		return taskDU(args[1:])
	case "board":
		return taskBoard(args[1:])
	case "preflight":
		return taskPreflight(args[1:])
	case "review":
		return taskReview(args[1:])
	case "merge":
		return taskMerge(args[1:])
	case "worktree":
		return taskWorktree(args[1:])
	case "race":
		return taskRace(args[1:])
	case "stop":
		return taskStop(args[1:])
	case "reparent":
		return taskReparent(args[1:])
	}
	switch args[0] {
	case "cancel":
		return suggestSubcommandAliasError("task", args[0], "stop", "task stop <id>")
	case "continue", "resume", "retry":
		return suggestSubcommandAliasError("task", args[0], "send", "task send <id> -t <追加指令>")
	case "show", "get", "info":
		return suggestSubcommandAliasError("task", args[0], "status", "task status <id>")
	case "logs", "log", "tail":
		return suggestSubcommandAliasError("task", args[0], "read", "task read <id>")
	}
	return suggestSubcommandError("task", args[0], nativeSubcommandNames("task"))
}

func checkTaskDrainCaller() error {
	const action = "argo task _drain"
	const hint = "后台任务队列调度仅允许本地队列执行器或用户交互终端执行"
	if scope := peerTaskScope(os.Getpid()); strings.HasPrefix(scope, "argo-runner-") || strings.HasPrefix(scope, "loom-runner-") {
		// Trusted runner/waker scopes (`argo-runner-drain-*.scope` and check
		// runner scopes) fail closed on daemon `cli.operator`, so check only
		// local read-only task/Agent identity here.
		id, err := providers.CallerIdentityReadOnly()
		if err != nil {
			return fmt.Errorf("无法校验任务权限（%s）：%w", action, err)
		}
		if id.Limit != "" && id.Limit != providers.AutonomyFull {
			if id.FromAgent {
				return fmt.Errorf("Agent %s（自主级别 %s）无权执行 %s", id.From, id.Limit, action)
			}
			return fmt.Errorf("后台任务 %s（自主级别 %s）无权执行 %s", id.From, id.Limit, action)
		}
		if id.TaskID != "" {
			return operatorRefusal(fmt.Sprintf("后台任务 %s 不能直接执行 %s", id.TaskID, action), hint)
		}
		if id.RunID != "" {
			return operatorRefusal(fmt.Sprintf("Agent %s 不能直接执行 %s", id.RunID, action), hint)
		}
		return nil
	}
	return requireOperatorCLI(action, false, hint)
}

func taskStatus(args []string) error {
	f := flag.NewFlagSet("task status", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print the task's metadata as JSON")
	summary := f.Bool("summary", false, "print compact JSON state and counts; full evidence: status --json / read --report")
	ids, err := addTaskRefs(f).ids(f, args, true)
	if err != nil {
		return err
	}
	if len(ids) > 1 {
		// Precheck every multi-ID target read-only before RefreshTask can
		// converge or mutate any record; missing IDs are usage errors (exit 2)
		// aligned with task wait.
		for _, id := range ids {
			if _, err := readRequiredTask(id); err != nil {
				return err
			}
		}
	}
	seen := make(map[string]bool, len(ids))
	tasks := make([]providers.TaskMeta, 0, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if err := providers.AuthorizeTaskObservationReadOnly(id); err != nil {
			return err
		}
		t, err := providers.RefreshTask(id)
		if err != nil {
			return err
		}
		tasks = append(tasks, t)
	}
	shown := withStuck(tasks)
	summarize := func(i int) taskSummary {
		row := summarizeTask(tasks[i])
		if shown[i].Stuck != nil {
			stuck := *shown[i].Stuck
			stuck.Action, stuck.Tool = taskSummaryText(stuck.Action), taskSummaryText(stuck.Tool)
			row.Stuck = &stuck
		}
		return row
	}
	if len(tasks) == 1 {
		if *summary {
			return json.NewEncoder(os.Stdout).Encode(summarize(0))
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(shown[0])
		}
		printStatus(tasks[0])
		if shown[0].Stuck != nil {
			fmt.Println(shown[0].Stuck.Line())
		}
		return nil
	}
	if *summary {
		rows := make([]taskSummary, 0, len(tasks))
		for i := range tasks {
			rows = append(rows, summarize(i))
		}
		return json.NewEncoder(os.Stdout).Encode(rows)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(shown)
	}
	for i, t := range tasks {
		if i > 0 {
			fmt.Println("---")
		}
		printStatus(t)
		if shown[i].Stuck != nil {
			fmt.Println(shown[i].Stuck.Line())
		}
	}
	return nil
}

func taskDiff(args []string) error {
	f := flag.NewFlagSet("task diff", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print the whole diff as JSON")
	stat := f.Bool("stat", false, "show diffstat and an untracked file count (JSON keeps all paths)")
	nameOnly := f.Bool("name-only", false, "show changed paths, including every untracked file")
	ids, err := addTaskRefs(f).ids(f, args, false)
	if err != nil {
		return err
	}
	id := ids[0]
	if *stat && *nameOnly {
		return usageError(errors.New("--stat 和 --name-only 只能选一个"))
	}
	mode := "full"
	if *stat {
		mode = "stat"
	} else if *nameOnly {
		mode = "name-only"
	}
	d, err := providers.DiffTask(id, mode)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(d)
	}
	fmt.Printf("任务 %s · 登记工作树差量 · 分支 %s · base %s（%s）· head %s\n", d.Task, d.Branch, d.Base, shortHash(d.BaseCommit), shortHash(d.Source.Head))
	fmt.Printf("登记来源：repo %s · path %s\n", d.Repo, d.Path)
	fmt.Println(d.Source.Message + " " + providers.TaskDiffCoverageNote)
	for _, c := range d.Source.ReportCommits {
		fmt.Printf("  report commit %s：%s\n", model.OneLine(c.Commit), model.OneLine(c.Message))
	}
	if len(d.Source.ReportCommits) > 0 {
		fmt.Println("指定提交审阅：argo review --repo <明确目录> --base <基线> --head <SHA>；新任务可用 --adopt-worktree 登记实际工作树。")
	}
	if len(d.Commits) == 0 {
		fmt.Println("提交：无（分支还没有新提交）")
	} else {
		fmt.Println("提交：")
		for _, c := range d.Commits {
			fmt.Printf("  %s %s（%s，%s）\n", shortHash(c.Hash), c.Subject, c.Author, c.At)
		}
	}
	section := func(label, text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		fmt.Printf("\n== %s ==\n%s", label, text)
		if !strings.HasSuffix(text, "\n") {
			fmt.Println()
		}
	}
	section("已提交改动（base..branch）", d.Committed)
	section("已暂存改动", d.Staged)
	section("未暂存改动", d.Unstaged)
	if len(d.Untracked) > 0 {
		fmt.Println("\n== 未跟踪文件 ==")
		if *stat {
			fmt.Printf("  %d 个未跟踪文件（完整路径：argo task diff %s --name-only）\n", len(d.Untracked), d.Task)
		} else {
			for _, path := range d.Untracked {
				fmt.Println("  " + path)
			}
		}
	}
	section("未跟踪文件内容", d.UntrackedDiff)
	return nil
}

func shortHash(h string) string {
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

// promptLimit bounds a task/race prompt read from a file or stdin. Reading is
// streamed, so an accidentally huge file cannot OOM the CLI; the remainder is
// never buffered.
const promptLimit = 16 << 20

func readPrompt(file string, args []string) (string, error) {
	if file == "-" {
		return readPromptStream(os.Stdin)
	}
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return "", err
		}
		defer f.Close()
		sizeHint := 0
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
			if size := info.Size(); size > promptLimit {
				return "", promptTooLarge()
			} else if size > 0 {
				sizeHint = int(size)
			}
		}
		return readPromptStreamWithHint(f, sizeHint)
	}
	prompt := strings.Join(args, " ")
	if len(prompt) > promptLimit {
		return "", promptTooLarge()
	}
	return prompt, nil
}

func readPromptStream(r io.Reader) (string, error) {
	return readPromptStreamWithHint(r, 0)
}

func readPromptStreamWithHint(r io.Reader, sizeHint int) (string, error) {
	var buf strings.Builder
	if sizeHint > 0 {
		buf.Grow(sizeHint)
	}
	n, err := io.CopyN(&buf, r, promptLimit+1)
	if errors.Is(err, io.EOF) {
		return buf.String(), nil // the whole input fits
	}
	if err != nil {
		return "", err
	}
	if n > promptLimit {
		return "", promptTooLarge()
	}
	return buf.String(), nil
}

func promptTooLarge() error {
	return usageError(errors.New("提示词超过 16 MiB 上限；请用 --with FILE 把大段内容作为附件规则，或拆分成更小的任务"))
}

func taskStart(args []string) error {
	f := flag.NewFlagSet("task start", flag.ContinueOnError)
	cli := f.String("cli", "", "CLI to run the task on: a profile name or command (see `argo-cli profiles`)")
	role := f.String("role", "", "role from the role table: coder, executor, reviewer, researcher, sub-leader, …")
	tier := f.String("tier", "", "model tier ID from 设置 → Agent → 模型档位")
	taskModel := f.String("model", "", "explicit native model on the selected profile")
	again := f.String("again", "", "dispatch this task's prompt again")
	name := f.String("name", "", "short readable task name")
	workdir := f.String("w", "", "working directory / repository (default: the current one; with --worktree the repo to branch from)")
	file := f.String("f", "", "read the prompt from this file (- for stdin)")
	autonomy := f.String("autonomy", "", "explicit capability: full, workspace-shell, workspace, readonly")
	worktree := f.String("worktree", "", "create a new branch and worktree for this task")
	base := f.String("base", "", "base ref for --worktree (default: the repository's current branch)")
	sparse := f.String("sparse", "", "with --worktree: check out only a saved sparse preset (by name) or a comma-separated list of repository-relative directories; ./name forces the literal directory when a preset has that name")
	skipSetup := f.Bool("skip-setup", false, "start even if the new worktree's configured initialisation failed")
	adopt := f.Bool("adopt-worktree", false, "use the existing linked worktree -w as the task's worktree")
	handoff := f.Bool("handoff", false, "with --again: hand the work so far to the new CLI instead of repeating the prompt")
	forceShared := f.Bool("force-shared", false, "start a writer beside a live interactive Agent in the same checkout")
	check := f.String("check", "", "Argo check command run in the task's directory after it reports done ('' turns the repository/role default off)")
	checkTimeout := f.String("check-timeout", "", "time limit of --check, e.g. 10m (default 10m)")
	var withFiles []string
	f.Func("with", "shared rule file prepended to the prompt (repeatable)", func(v string) error {
		withFiles = append(withFiles, v)
		return nil
	})
	var contextFiles []string
	f.Func("context-file", "snapshot a regular non-secret file as 0400 read-only context and pass a compact pointer (repeatable)", func(v string) error {
		contextFiles = append(contextFiles, v)
		return nil
	})
	reviewTask := f.String("review-task", "", "start an independent readonly blind review of this task family's worktree diff")
	autoContinue := -1 // not given: --again keeps the original's, start is off
	f.Func("auto-continue", "continue the session by itself at most N times (0–5) after an unreported round or an upstream failure", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return errors.New("需要 0~5 之间的整数")
		}
		autoContinue = n
		return nil
	})
	team := f.String("team", "", "group the task under this name (shown without a leader run)")
	priority := f.String("priority", "", "high or normal (default: the role's, else normal)")
	var addDirs []string
	f.Func("add-dir", "extra directory passed to a Claude CLI as --add-dir (repeatable, absolute)", func(v string) error {
		addDirs = append(addDirs, v)
		return nil
	})
	var after []string
	f.Func("after", "comma-separated prerequisite execution ids (repeatable)", func(v string) error {
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id != "" {
				after = append(after, id)
			}
		}
		return nil
	})
	if err := parseCommand(f, args); err != nil {
		return err
	}
	executable, err := paths.Executable()
	if err != nil {
		return err
	}
	// The task record and its later runner outlive this invocation: call back
	// through the install link, which pruning does not remove.
	executable = install.StablePath(executable)
	spec := providers.TaskSpec{CLI: *cli, Role: *role, Tier: *tier, Model: *taskModel, Name: *name, Workdir: *workdir, Autonomy: *autonomy, Worktree: *worktree, Base: *base, Sparse: *sparse, With: withFiles, ContextFiles: contextFiles, ReviewTask: *reviewTask, After: after, AddDirs: addDirs, SkipWorktreeSetup: *skipSetup}
	spec.AutoLimit, spec.Team, spec.Priority = autoContinue, *team, *priority
	spec.AdoptWorktree, spec.ForceShared, spec.Handoff = *adopt, *forceShared, *handoff
	if *handoff && *again == "" {
		return usageError(errors.New("--handoff 只能和 --again 一起使用"))
	}
	provided := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { provided[fl.Name] = true })
	if provided["check"] || provided["check-timeout"] {
		spec.Check = &providers.TaskCheckSpec{Command: *check, Timeout: *checkTimeout}
	}
	var t providers.TaskMeta
	if *again != "" {
		if f.NArg() > 0 || *file != "" {
			return errors.New("--again reuses the task's prompt; do not pass another")
		}
		if len(withFiles) > 0 {
			return errors.New("--again reuses the task's prompt, which already contains --with rules; do not pass --with again")
		}
		if len(contextFiles) > 0 {
			return usageError(errors.New("--again 复用原任务的只读上下文快照指针，请勿再次传入 --context-file"))
		}
		if *reviewTask != "" {
			return usageError(errors.New("--again 不能与 --review-task 同时使用"))
		}
		t, err = providers.AgainTask(*again, spec, executable)
	} else {
		if *reviewTask == "" {
			if *cli == "" && *role == "" && *tier == "" {
				return usageError(errors.New("--role, --cli or --tier is required"))
			}
			if spec.Prompt, err = readPrompt(*file, f.Args()); err != nil {
				return err
			}
			if spec.Workdir == "" {
				spec.Workdir = "."
			}
		} else if *file != "" || f.NArg() > 0 {
			if spec.Prompt, err = readPrompt(*file, f.Args()); err != nil {
				return err
			}
		}
		spec.AutoLimit = max(spec.AutoLimit, 0)
		spec.AutoLeft = spec.AutoLimit
		t, err = providers.StartTaskSpec(spec, executable)
	}
	if err != nil {
		return err
	}
	if t.Status == providers.TaskQueued {
		fmt.Printf("%s\n已排队：%s。「%s」(%s) 轮到时会自动启动。等结果：argo task wait %s\n", t.ID, queueText(t), t.Name, who(t), t.ID)
	} else {
		fmt.Printf("%s\n已在后台启动「%s」(%s)。等结果：argo task wait %s --timeout 540\n", t.ID, t.Name, who(t), t.ID)
	}
	if t.FastForward != nil {
		fmt.Println(t.FastForward.Text)
	}
	if note := providers.CodexRulesNote(t); note != "" {
		fmt.Println(note) // FT77-03; the first line stays the execution id
	}
	if t.Worktree != nil && len(t.Worktree.Sparse) > 0 {
		fmt.Printf("部分检出（%s）：%s\n", t.Worktree.Path, strings.Join(t.Worktree.Sparse, "、"))
	}
	return nil
}

// queueText is why a queued task waits, in words.
func queueText(t providers.TaskMeta) string {
	if t.BlockedReason != "" {
		return model.Clean(t.BlockedReason)
	}
	if t.QueueMessage != "" {
		return model.Clean(t.QueueMessage)
	}
	return "等待排队检查"
}

func taskWorktree(args []string) error {
	const usage = "usage: argo task worktree remove <id> [--force] [--ignore-protection] [--ignore-occupants]"
	if len(args) == 0 {
		return usageError(errors.New(usage))
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Println(usage)
		return nil
	}
	if args[0] != "remove" {
		return usageError(errors.New(usage))
	}
	f := flag.NewFlagSet("task worktree remove", flag.ContinueOnError)
	force := f.Bool("force", false, "also delete files matched by .gitignore")
	ignoreProtection := f.Bool("ignore-protection", false, "delete even when non-Git work (unsaved editor changes, unresolved or unsent review comments, Tracker/MR links) would be lost; the refusal lists it")
	ignoreOccupants := f.Bool("ignore-occupants", false, "delete despite normal/unknown outside processes in the worktree; the refusal lists them. A live Agent always refuses")
	id, err := oneID(f, args[1:])
	if err != nil {
		return err
	}
	t, err := providers.RemoveTaskWorktree(id, providers.RemoveOptions{Force: *force, IgnoreProtection: *ignoreProtection, IgnoreOccupants: *ignoreOccupants})
	if err != nil {
		return err
	}
	fmt.Printf("已删除任务 %s 的工作树 %s（分支 %s 保留）\n", t.ID, t.Worktree.Path, t.Worktree.Branch)
	return nil
}

func taskContinuationHelp(f *flag.FlagSet) {
	fmt.Fprintln(f.Output(), "send/answer resume only the original execution and keep its role, profile, model, autonomy and recorded native home. They have no --role/--tier/--model/--autonomy override flags.")
	f.PrintDefaults()
}

func taskSend(args []string) error {
	f := flag.NewFlagSet("task send", flag.ContinueOnError)
	f.Usage = func() { taskContinuationHelp(f) }
	text := f.String("t", "", "the additional instructions")
	file := f.String("f", "", "read the instructions from this file (- for stdin)")
	forceShared := f.Bool("force-shared", false, "continue beside a live interactive Agent in the same checkout")
	roundName := f.String("round-name", "", "display name for only the new successor")
	ids, err := addTaskRefs(f).ids(f, args, false)
	if err != nil {
		return err
	}
	id := ids[0]
	prompt := *text
	if *file != "" {
		if prompt, err = readPrompt(*file, nil); err != nil {
			return err
		}
	}
	if strings.TrimSpace(prompt) == "" {
		return usageError(errors.New("usage: argo task send <id> -t <追加指令>"))
	}
	executable, err := paths.Executable()
	if err != nil {
		return err
	}
	t, err := providers.SendTaskWithRoundName(id, prompt, *roundName, install.StablePath(executable), *forceShared)
	if err != nil {
		return err
	}
	fmt.Printf("%s\n已在 %s 的同一会话里继续（%s）。等结果：argo task wait %s --timeout 540\n", t.ID, id, who(t), t.ID)
	return nil
}

// parseTimeout takes seconds ("540") or a duration ("10m").
func parseTimeout(v string) (time.Duration, error) {
	if v == "" || v == "0" {
		return 0, nil
	}
	duration := v
	if _, err := strconv.ParseInt(v, 10, 64); err == nil {
		duration += "s" // ParseDuration checks overflow when scaling seconds.
	}
	d, err := time.ParseDuration(duration)
	if err != nil || d < 0 {
		return 0, usageError(fmt.Errorf("invalid --timeout %q (seconds, or a duration like 10m)", v))
	}
	return d, nil
}

// usageError reports bad arguments with the usage exit status.
func usageError(err error) error {
	return &control.Error{Msg: err.Error(), Code: control.CodeUsage}
}

// readRequiredTask fails with a usage-class error for an id that has no task
// (never created, or already cleaned up), without the task directory's path.
func readRequiredTask(id string) (providers.TaskMeta, error) {
	t, err := providers.ReadTaskReadOnly(id)
	if errors.Is(err, os.ErrNotExist) {
		return t, &control.Error{Msg: "任务不存在：" + model.OneLine(id), Code: control.CodeUsage}
	}
	return t, err
}

func requireTasks(ids []string) error {
	for _, id := range ids {
		if _, err := readRequiredTask(id); err != nil {
			return err
		}
	}
	return nil
}

// taskStop stops one execution, or freezes the verified --run team's active
// executions once with --active. Each stop also cancels the execution's
// automatic continuation chain; the final drain settles queued records and
// frees slots without dispatching successors.
func taskStop(args []string) error {
	f := flag.NewFlagSet("task stop", flag.ContinueOnError)
	active := f.Bool("active", false, "stop every active execution of the explicit verified --run team once")
	children := f.Bool("children", false, "stop every active execution in the calling task/Leader subtree once")
	cascade := f.Bool("cascade", false, "explicitly cascade stop to active descendants (default)")
	keepChildren := f.Bool("keep-children", false, "stop only the target execution without cascading to its children")
	var run *string // An explicit --run= also conflicts with an execution ID.
	f.Func("run", "team to stop with --active or --children", func(value string) error {
		run = &value
		return nil
	})
	ids, err := collectIDs(f, args)
	if err != nil {
		return err
	}
	if *cascade && *keepChildren {
		return usageError(errors.New("--cascade 和 --keep-children 不能同时使用"))
	}
	switch {
	case *active && !*children && !*cascade && !*keepChildren && run != nil && len(ids) == 0:
		ids, err := providers.StopActiveTasks(*run)
		for _, id := range ids {
			fmt.Printf("stopped %s\n", id)
		}
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			fmt.Printf("No active executions in run %s; nothing to stop\n", *run)
			return nil
		}
		fmt.Printf("stopped %d active execution(s) in run %s\n", len(ids), *run)
	case *children && !*active && !*cascade && !*keepChildren && len(ids) == 0:
		explicitRun := ""
		if run != nil {
			if strings.TrimSpace(*run) == "" {
				return usageError(errors.New("task stop --children: --run 不能为空"))
			}
			explicitRun = *run
		}
		stopped, err := providers.StopActiveChildTasks(explicitRun)
		for _, id := range stopped {
			fmt.Printf("stopped %s\n", id)
		}
		if err != nil {
			return err
		}
		if len(stopped) == 0 {
			fmt.Println("No active child executions; nothing to stop")
			return nil
		}
		fmt.Printf("stopped %d active child execution(s)\n", len(stopped))
	case !*active && !*children && run == nil && len(ids) == 1:
		if _, err := providers.StopTaskWithOptions(ids[0], providers.StopTaskOptions{KeepChildren: *keepChildren}); err != nil {
			return err
		}
	default:
		return usageError(errors.New("usage: argo task stop <id> [--keep-children|--cascade]（或 --children [--run RUN] / --active --run RUN）"))
	}
	// A queued task can stop at once; a running one frees its slot when its
	// runner exits (and drains the queue itself).
	return providers.DrainQueue()
}

func taskReparent(args []string) error {
	f := flag.NewFlagSet("task reparent", flag.ContinueOnError)
	to := f.String("to", "", "new parent execution id or 'lead'")
	asJSON := f.Bool("json", false, "print the updated task record as JSON")
	ids, err := collectIDs(f, args)
	if err != nil {
		return err
	}
	if len(ids) != 1 || strings.TrimSpace(*to) == "" {
		return usageError(errors.New("usage: argo task reparent <id> --to <parent-id|lead> [--json]"))
	}
	updated, err := providers.ReparentTask(ids[0], *to)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(updated)
	}
	parentLabel := "lead (L0)"
	if updated.ParentTaskID != nil && *updated.ParentTaskID != "" {
		parentLabel = *updated.ParentTaskID
	}
	level := 0
	if updated.Level != nil {
		level = *updated.Level
	}
	fmt.Printf("reparented %s -> %s (L%d)\n", updated.ID, parentLabel, level)
	return nil
}

func taskWait(args []string) error {
	f := flag.NewFlagSet("task wait", flag.ContinueOnError)
	timeoutFlag := f.String("timeout", "0", "give up after this many seconds (or a duration like 10m); 0 waits until they end")
	asJSON := f.Bool("json", false, "print all observed execution snapshots")
	summary := f.Bool("summary", false, "print compact JSON state and counts; full evidence: status --json / read --report")
	processOnly := f.Bool("process-only", false, "explicitly wait for process exit only")
	anyReady := f.Bool("any", false, "return as soon as one task is ready")
	active := f.Bool("active", false, "select the explicit verified --run team's active executions once; no queue dispatch or successor following")
	children := f.Bool("children", false, "select active direct child executions of the calling task/Leader once")
	refs := addTaskRefs(f)
	ids, err := collectIDs(f, args)
	if err == nil {
		switch {
		case *active && *children:
			err = usageError(errors.New("task wait: --active 和 --children 不能同时使用"))
		case *active:
			ids, err = activeWaitIDs(f, refs, ids, *processOnly)
		case *children:
			ids, err = activeChildWaitIDs(f, refs, ids, *processOnly)
		default:
			ids, err = refs.resolve(f, ids, true)
		}
	}
	if err != nil {
		return err
	}
	if *summary {
		*asJSON = true
	}
	frozenSet := *active || *children
	if !frozenSet {
		// A name, family and positional ID can select the same execution.
		// Observe it once, preserving the caller's first-occurrence order.
		seen := make(map[string]bool, len(ids))
		ids = slices.DeleteFunc(ids, func(id string) bool {
			duplicate := seen[id]
			seen[id] = true
			return duplicate
		})
		if err := requireTasks(ids); err != nil {
			return err
		}
	}
	timeout, err := parseTimeout(*timeoutFlag)
	if err != nil {
		return err
	}
	wait := providers.WaitTaskResults
	if *processOnly {
		wait = providers.WaitTasks
	}
	if *anyReady {
		wait = func(ids []string, timeout time.Duration) ([]providers.TaskMeta, error) {
			return providers.WaitAnyTask(ids, timeout, *processOnly)
		}
	}
	if frozenSet {
		wait = func(ids []string, timeout time.Duration) ([]providers.TaskMeta, error) {
			return providers.WaitTaskExecutions(ids, timeout, *processOnly, *anyReady)
		}
		if len(ids) == 0 && !*asJSON {
			if *children {
				fmt.Println("No active child executions selected; collect settled results with task inbox --children")
			} else {
				fmt.Println("No active executions selected; collect settled results with task inbox --run", refs.run)
			}
		}
	}
	tasks, err := wait(ids, timeout)
	if errors.Is(err, os.ErrNotExist) {
		// A selected record may have been cleaned up while we waited.
		if missing := requireTasks(ids); missing != nil {
			return missing
		}
	}
	if err != nil && !errors.Is(err, providers.ErrWaitTimeout) {
		return err
	}
	if !frozenSet && len(tasks) > 1 {
		tasks = uniqueWaitExecutions(tasks, *processOnly)
	}
	if !frozenSet && *asJSON && !*summary {
		for i := range tasks { // FT29-05: a dead runner's record reads as an error
			tasks[i].Mutation = providers.MutationView(tasks[i])
		}
	}
	timedOut := errors.Is(err, providers.ErrWaitTimeout)
	// A wait that timed out says which of the still-running ones look stuck
	// (FT129-02); it never returns early for it.
	var stuck map[string]providers.TaskStuck
	if timedOut && !*asJSON && !frozenSet {
		stuck = stuckOf(tasks)
	}
	if *anyReady {
		return printWaitAny(tasks, *asJSON, *summary, *processOnly, timedOut, stuck, frozenSet)
	}
	ready, pending := partitionWaitTasks(tasks, *processOnly, frozenSet)

	if *asJSON {
		var rows any = tasks
		if *summary {
			rows = summarizeTasksMode(tasks, frozenSet)
		}
		if err := json.NewEncoder(os.Stdout).Encode(rows); err != nil {
			return err
		}
	} else {
		for i, t := range tasks {
			if len(tasks) > 1 {
				if i > 0 {
					fmt.Println()
				}
				fmt.Printf("=== %s ===\n", taskLine(t))
			}
			if frozenSet {
				printActiveWaitTask(t)
			} else {
				if err := printOutput(t); err != nil {
					return err
				}
				printStatus(t)
			}
			if s, ok := stuck[t.ID]; ok {
				fmt.Println(s.Line())
			}
		}
	}
	return waitExit(taskWaitCode(ready, *processOnly, timedOut || len(pending) > 0))
}

func waitExit(code int) error {
	if code != 0 {
		return &control.Error{Msg: fmt.Sprintf("task wait: exit %d；检查 status/events；观察超时或其它任务仍运行时继续 wait", code), Code: code}
	}
	return nil
}

// printWaitAny prints the ready tasks of `task wait --any` and the ids still
// pending; the exit code is that of the ready tasks alone.
func printWaitAny(tasks []providers.TaskMeta, asJSON, summary, processOnly, timedOut bool, stuck map[string]providers.TaskStuck, frozen bool) error {
	ready, pending := partitionWaitTasks(tasks, processOnly, frozen)
	if asJSON {
		var rows any = ready
		if summary {
			rows = summarizeTasksMode(ready, frozen)
		}
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"ready": rows, "pending": pending}); err != nil {
			return err
		}
	} else {
		for i, t := range ready {
			if i > 0 {
				fmt.Println()
			}
			fmt.Printf("=== %s ===\n", taskLine(t))
			if frozen {
				printActiveWaitTask(t)
			} else {
				if err := printOutput(t); err != nil {
					return err
				}
				printStatus(t)
			}
		}
		if len(pending) > 0 {
			fmt.Println("pending:", strings.Join(pending, " "))
			for _, id := range pending {
				if s, ok := stuck[id]; ok {
					fmt.Println("  " + id + " " + s.Line())
				}
			}
		}
	}
	return waitExit(taskWaitCode(ready, processOnly, timedOut && len(ready) == 0))
}

// Both wait modes base report exit codes on executions that are ready.
func partitionWaitTasks(tasks []providers.TaskMeta, processOnly, frozen bool) ([]providers.TaskMeta, []string) {
	ready, pending := []providers.TaskMeta{}, []string{}
	isReady := providers.TaskReady
	if frozen {
		isReady = providers.TaskExecutionReady
	}
	for _, t := range tasks {
		if isReady(t, processOnly) {
			ready = append(ready, t)
		} else {
			pending = append(pending, t.ID)
		}
	}
	return ready, pending
}

// Failure > blocker > incomplete report > observation timeout (124). A semantic
// stop in one worker must not hide the snapshots of the rest of a multiwait.
func taskWaitCode(tasks []providers.TaskMeta, processOnly, timedOut bool) int {
	blocked, partial, running := false, false, timedOut
	for _, t := range tasks {
		if t.Status == providers.TaskFailed || t.Status == providers.TaskCrashed || t.Status == providers.TaskCancelled {
			return 1
		}
		if !t.Ended() {
			running = true
		}
		if processOnly {
			continue
		}
		switch t.Outcome {
		case providers.OutcomeFailed, providers.OutcomeCancelled, providers.OutcomeProtocolError, providers.OutcomeUnsupported:
			return 1
		case providers.OutcomeBlocked:
			blocked = true
		case providers.OutcomePartial, providers.OutcomeUnreported:
			partial = true
		}
	}
	if blocked {
		return 3
	}
	if partial {
		return 4
	}
	if running {
		return control.CodeWaitTimeout
	}
	return 0
}

func statusError(t providers.TaskMeta) string {
	if t.Gateway {
		return "网关问题，先检查已执行的操作再决定续跑：" + t.Error
	}
	return t.Error
}

func taskRead(args []string) error {
	f := flag.NewFlagSet("task read", flag.ContinueOnError)
	lines := 60
	f.IntVar(&lines, "n", 60, "print the last n lines (0 for all)")
	f.IntVar(&lines, "tail", 60, "alias of -n: print the last n lines")
	f.IntVar(&lines, "lines", 60, "alias of -n: print the last n lines")
	follow := f.Bool("f", false, "keep printing until the task ends")
	report := f.Bool("report", false, "read the optional declared report_file in full (for structured report use status --json)")
	ids, err := addTaskRefs(f).ids(f, args, false)
	if err != nil {
		return err
	}
	id := ids[0]
	if *report {
		var incompatible bool
		f.Visit(func(option *flag.Flag) {
			if option.Name == "n" || option.Name == "tail" || option.Name == "lines" || option.Name == "f" {
				incompatible = true
			}
		})
		if incompatible {
			return usageError(errors.New("--report cannot be combined with -n/--tail/--lines or -f"))
		}
		if err := providers.AuthorizeTaskObservationReadOnly(id); err != nil {
			return err
		}
		text, err := readTaskReport(id)
		if err != nil {
			return err
		}
		_, err = fmt.Print(text)
		return err
	}
	if err := providers.AuthorizeTaskObservationReadOnly(id); err != nil {
		return err
	}
	t, err := providers.RefreshTask(id)
	if err != nil {
		return err
	}
	var all strings.Builder
	var offset int64
	generation := t.Attempts
	initial := true
	for {
		fresh, chunk, next, err := providers.TaskTranscriptSnapshot(id, offset, generation)
		if err != nil {
			return err
		}
		if fresh.Attempts != generation {
			offset = 0
			if initial {
				all.Reset()
			} else {
				fmt.Printf("\n[retry generation %d]\n", fresh.Attempts)
			}
		}
		t, generation = fresh, fresh.Attempts
		if initial {
			all.WriteString(chunk)
		} else {
			_, _ = os.Stdout.WriteString(chunk)
		}
		// A terminal snapshot can still have more than one chunk to read.
		if next != offset {
			offset = next
			continue
		}
		if initial {
			writeTailLines(os.Stdout, all.String(), lines)
			all.Reset()
			initial = false
		}
		if !*follow || t.Ended() {
			break
		}
		time.Sleep(500 * time.Millisecond)
		if _, err = providers.RefreshTask(id); err != nil {
			return err
		}
	}
	if t.Ended() && (t.Status != providers.TaskDone || *follow) {
		fmt.Println(taskLine(t))
		if t.Error != "" {
			fmt.Println("error:", statusError(t))
		}
	}
	return nil
}

func protocolRecoveryHint(t providers.TaskMeta) string {
	if !t.Ended() || t.Outcome != providers.OutcomeProtocolError || t.Coordination == nil || !t.Coordination.NativeComplete || t.SessionID == "" {
		return ""
	}
	return "protocol recovery: 原生会话已完成；严格报告未接纳，进程状态与格式错误分别保留，这不是权限/额度结论。\n" +
		"  先核对已发生动作、已有产物及真实 done/partial/blocked，原失败保留，已发生的写操作不要重做。\n" +
		"  若 " + t.ID + " 仍是最新已结束 execution，可用 argo task send " + t.ID + " -t '只修协议报告，保留真实 done/partial/blocked 和原失败，不重做写操作' 在同 session 修正；有后继先查后继，有未答 question 用 answer。按原 schema、帧 <64KiB，长文写 report_file；不要用 --again 重放原 prompt，blocked 仍须如实 blocked。\n"
}

func printStatus(t providers.TaskMeta) {
	fmt.Println(taskLine(t))
	if c := t.Coordination; c != nil {
		if c.Progress != nil {
			fmt.Println("progress:", model.Clean(c.Progress.Summary))
		}
		for _, m := range c.Messages {
			if m.Seq > c.AckedThrough {
				fmt.Printf("unacknowledged: %s %s %s\n", m.ID, m.Kind, model.Clean(m.Summary))
			}
			if m.Source.Retry != t.Attempts {
				continue
			}
			if m.Question != nil {
				fmt.Println("question:", model.Clean(m.Question.Text))
			}
			for _, b := range m.Blockers {
				fmt.Println("blocked:", model.Clean(b))
			}
		}
		if c.Error != "" {
			fmt.Println("protocol_error:", model.Clean(c.Error))
		}
	}
	if t.Error != "" {
		fmt.Println("error:", statusError(t))
	}
	if t.CleanupWarning != "" {
		fmt.Println("cleanup_warning:", model.Clean(t.CleanupWarning))
	}
	if t.Level != nil || t.ParentTaskID != nil {
		lvl := "unrecorded"
		if t.Level != nil {
			lvl = fmt.Sprintf("L%d", *t.Level)
		}
		parent := "unrecorded"
		if t.ParentTaskID != nil {
			if *t.ParentTaskID == "" {
				parent = "lead (L0)"
			} else {
				parent = *t.ParentTaskID
			}
		}
		fmt.Printf("hierarchy: %s · parent %s\n", lvl, parent)
	}
	if t.Prev != "" {
		fmt.Println("continues:", t.Prev)
	}
	if t.Again != "" {
		fmt.Println("again of:", t.Again)
	}
	if w := t.Worktree; w != nil {
		adopted := ""
		if w.Adopted {
			adopted = " · 接管的已有工作树"
		}
		fmt.Printf("worktree: %s · %s（base %s）%s\n", w.Path, w.Branch, w.Base, adopted)
		if w.RemovedAt != nil {
			fmt.Println("worktree removed:", w.RemovedAt.Format(time.RFC3339))
		}
	}
	if path := providers.ReportPath(t); path != "" {
		fmt.Println("report file:", path)
	}
	if rt := t.ReviewTarget; rt != nil {
		fmt.Printf("review-task: %s (round %s · head %s · tree %s)\n", rt.TaskID, rt.RoundID, shortHash(rt.Head), shortHash(rt.TreeSHA))
	}
	for _, cf := range t.ContextFiles {
		fmt.Printf("context-file: %s -> %s (%dB sha256:%s)\n", cf.Source, cf.Snapshot, cf.Bytes, shortHash(cf.SHA256))
	}
	if t.ForceShared {
		fmt.Println("force-shared: 与同一检出里的交互 Agent 共用（--force-shared）")
	}
	if len(t.After) > 0 {
		fmt.Println("after:", strings.Join(t.After, ", "))
	}
	if len(t.ActiveChildren) > 0 {
		fmt.Println("active_children:", strings.Join(t.ActiveChildren, ", "))
	}
	if t.BlockedReason != "" {
		fmt.Println("blocked:", model.Clean(t.BlockedReason))
	}
	if t.Status == providers.TaskQueued && t.BlockedReason == "" && t.QueueMessage != "" {
		fmt.Printf("queued: %s（%s）\n", model.Clean(t.QueueMessage), t.QueueReason)
	}
	for _, dir := range t.AddDirs {
		fmt.Println("add-dir:", dir)
	}
	if t.Priority != "" {
		fmt.Println("priority:", t.Priority)
	}
	switch {
	case t.Scope != "":
		fmt.Println("isolation:", t.Scope)
	case t.ScopeError != "":
		fmt.Println("isolation: none —", model.Clean(t.ScopeError))
	}
	if t.AutoRound > 0 {
		fmt.Printf("auto-continue: 第 %d/%d 次（%s）\n", t.AutoRound, t.AutoLimit, t.AutoReason)
	}
	pending, autoErr := providers.AutoState(t)
	if pending {
		fmt.Println("auto-continue: 即将自动续跑")
	}
	if t.AutoNext != "" {
		fmt.Println("auto-continued:", t.AutoNext)
	}
	if autoErr != "" {
		fmt.Println("auto-continue:", model.Clean(autoErr))
	}
	if !t.Ended() {
		return
	}
	if hint := protocolRecoveryHint(t); hint != "" {
		fmt.Print(hint)
	}
	r := t.Report
	unaccepted := providers.UnacceptedTaskResult(t)
	if unaccepted != nil {
		r = unaccepted.Report
	}
	if r == nil {
		fmt.Println("report: none —", t.ReportError)
		return
	}
	if unaccepted != nil {
		fmt.Printf("worker report evidence (未采纳): %s — %s\n", r.Status, model.Clean(r.Summary))
	} else {
		fmt.Printf("worker report: %s — %s\n", r.Status, model.Clean(r.Summary))
	}
	for _, c := range r.Changed {
		fmt.Println("  changed:", c)
	}
	for _, c := range r.Commits {
		fmt.Println("  commit:", c)
	}
	for i, v := range r.Verified {
		mark := "✓"
		if !v.OK {
			mark = "✗"
		}
		note := ""
		if i < len(t.Crosscheck) {
			note = "（" + crosscheckText(t.Crosscheck[i]) + "）"
		}
		fmt.Printf("  %s %s%s\n", mark, v.Cmd, note)
	}
	if n := providers.CrosscheckMismatches(r, t.Crosscheck); n > 0 {
		fmt.Printf("  自报与过程不一致 %d 条\n", n)
	}
	if line := checkLine(t); line != "" {
		fmt.Println(line)
	}
	if m := providers.MutationView(t); m != nil {
		fmt.Println("argo mutation: " + providers.MutationText(m))
	}
	if g := t.Guard; g != nil && (len(g.Hits) > 0 || g.Error != "" || g.UnscannedTotal > 0) {
		if g.Error != "" {
			fmt.Println("guard: 没能扫描改动：" + model.Clean(g.Error))
		} else {
			fmt.Println("guard: 需要你看一眼（工作树含先前/接管/前轮改动）：" + providers.GuardSummary(g))
		}
		for _, h := range g.Hits {
			at := h.Path
			if h.Line > 0 {
				at += ":" + strconv.Itoa(h.Line)
			}
			fmt.Printf("  %s %s\n", at, model.Clip(model.Clean(h.Text), 160))
		}
		if g.Total > len(g.Hits) {
			fmt.Printf("  另 %d 处\n", g.Total-len(g.Hits))
		}
	}
	for _, a := range r.Assumptions {
		fmt.Println("  assumption:", a)
	}
	for _, b := range r.Blockers {
		fmt.Println("  blocker:", b)
	}
}

// manyIDs parses flags mixed with one or more ids.
func manyIDs(f *flag.FlagSet, args []string) ([]string, error) {
	rest, err := collectIDs(f, args)
	if err != nil {
		return nil, err
	}
	if len(rest) == 0 {
		return nil, usageError(fmt.Errorf("usage: argo %s <id…>", f.Name()))
	}
	return rest, nil
}

func oneID(f *flag.FlagSet, args []string) (string, error) {
	ids, err := manyIDs(f, args)
	if errors.Is(err, flag.ErrHelp) {
		return "", err
	}
	if err != nil || len(ids) != 1 {
		return "", usageError(fmt.Errorf("usage: argo %s <id>", f.Name()))
	}
	return ids[0], nil
}

func writeTailLines(w io.StringWriter, text string, lines int) {
	if lines <= 0 {
		_, _ = w.WriteString(text)
		return
	}
	trimmed := strings.TrimRight(text, "\n")
	pos := len(trimmed)
	found := 0
	for found < lines {
		idx := strings.LastIndexByte(trimmed[:pos], '\n')
		if idx < 0 {
			break
		}
		pos = idx
		found++
	}
	if found < lines {
		_, _ = w.WriteString(text)
		return
	}
	if len(trimmed) < len(text) {
		_, _ = w.WriteString(text[pos+1 : len(trimmed)+1])
		return
	}
	_, _ = w.WriteString(trimmed[pos+1:])
	_, _ = w.WriteString("\n")
}

func printOutput(t providers.TaskMeta) error {
	path, err := providers.TaskFile(t.ID, "output.md")
	if err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(b) > 0 {
		_, _ = os.Stdout.Write(b)
		if b[len(b)-1] != '\n' {
			_, _ = os.Stdout.WriteString("\n")
		}
	}
	if t.EmptySearches > 0 {
		fmt.Println(providers.EmptySearchNote(t.EmptySearches))
	}
	return nil
}

func who(t providers.TaskMeta) string {
	if t.Role != "" {
		return t.Role + " · " + t.CLI + " · " + t.Autonomy
	}
	return t.CLI + " · " + t.Autonomy
}

func taskLine(t providers.TaskMeta) string {
	took := ""
	if t.Started != nil {
		end := time.Now()
		if t.Finished != nil {
			end = *t.Finished
		}
		took = " · " + end.Sub(*t.Started).Round(time.Second).String()
	}
	status := t.Status
	if t.StopRequested && !t.Ended() {
		status = "stopping"
	}
	return fmt.Sprintf("%s  %-9s %-9s %s%s · outcome %s", t.ID, status, t.CLI, t.Name, took, t.Outcome)
}

// crosscheckText is what the execution's own process says about one
// verified command (FT29-02).
func crosscheckText(x providers.VerifiedCrosscheck) string {
	switch x.Found {
	case providers.CrossOK:
		return "过程里找到 · 成功"
	case providers.CrossFailed:
		if x.ExitCode != nil {
			return fmt.Sprintf("过程里找到 · 失败，退出码 %d", *x.ExitCode)
		}
		return "过程里找到 · 失败"
	case providers.CrossMissing:
		return "过程里没有这条命令"
	}
	return "无法核对"
}

// checkLine is the Argo check of a task (FT29-01), or "" without one.
func checkLine(t providers.TaskMeta) string {
	if providers.CheckAwaitsConfirm(t) {
		if t.Outcome != providers.OutcomeReportedDone {
			return ""
		}
		return fmt.Sprintf("argo check: 未复核（这一档不允许执行命令）· %s · 确认后以你的身份运行：argo task check %s --yes", model.Clean(t.CheckSpec.Command), t.ID)
	}
	if !providers.HasCheck(t) {
		return ""
	}
	c := t.Check
	switch {
	case c == nil && t.Outcome != providers.OutcomeReportedDone:
		return "argo check: 未运行（worker 没有 reported_done）"
	case c == nil && providers.CheckSettled(t):
		return "argo check: 未运行（runner 已退出）"
	case c != nil && c.State == providers.CheckStateRunning && c.Started.IsZero():
		queue := model.Clean(c.QueueMessage)
		if queue == "" {
			queue = "等待名额"
		}
		return fmt.Sprintf("argo check: 排队中（%s）· 取消：argo task check cancel %s", queue, t.ID)
	case c == nil || c.State == providers.CheckStateRunning:
		return "argo check: 运行中"
	}
	line := fmt.Sprintf("argo check: %s · %s", c.State, model.Clean(c.Command))
	if c.ExitCode != nil {
		line += fmt.Sprintf(" · 退出码 %d", *c.ExitCode)
	}
	if c.Error != "" {
		line += " · " + model.Clean(c.Error)
	}
	if c.State != providers.CheckStatePassed {
		line += "\n  log: " + c.Log
	}
	return line
}

// taskCheckCancel is `loomd task check cancel <id>` (BG192-01): give up a
// check that still waits for its slot.
func taskCheckCancel(args []string) error {
	id, err := oneID(flag.NewFlagSet("task check cancel", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	t, err := providers.CancelTaskCheck(id, "")
	if errors.Is(err, providers.ErrCheckNotQueued) {
		return &control.Error{Msg: "任务 " + id + " 的" + err.Error(), Code: 1}
	}
	if err != nil {
		return err
	}
	fmt.Println(checkLine(t))
	return nil
}

// taskCheck is `loomd task check <id> [--yes]` (D76): the user's own run of
// a default check the task's autonomy did not run by itself.
func taskCheck(args []string) error {
	if len(args) > 0 && args[0] == "cancel" {
		return taskCheckCancel(args[1:])
	}
	f := flag.NewFlagSet("task check", flag.ContinueOnError)
	yes := f.Bool("yes", false, "run it now, as you")
	id, err := oneID(f, args)
	if err != nil {
		return err
	}
	if err := providers.AuthorizeConfirmTaskCheck(id); err != nil {
		return err
	}
	t, err := providers.RefreshTask(id)
	if err != nil {
		return err
	}
	if !providers.CheckAwaitsConfirm(t) {
		return &control.Error{Msg: "任务 " + id + " 没有等待确认的复核", Code: 1}
	}
	if !*yes {
		fmt.Printf("将以你的身份在 %s 运行：\n  %s\n这条命令会执行 worker 可能改过的代码。确认请加 --yes。\n", t.Workdir, t.CheckSpec.Command)
		return usageError(errors.New("需要 --yes 确认"))
	}
	executable, err := paths.Executable()
	if err != nil {
		return err
	}
	if t, err = providers.ConfirmTaskCheck(id, t.CheckSpec.Command, install.StablePath(executable)); err != nil {
		return err
	}
	for !providers.CheckSettled(t) {
		time.Sleep(200 * time.Millisecond)
		if t, err = providers.ReadTask(id); err != nil {
			return err
		}
	}
	if t, err = providers.RereadSettledCheck(t); err != nil {
		return err
	}
	fmt.Println(checkLine(t))
	if t.Check == nil || t.Check.State != providers.CheckStatePassed {
		return &control.Error{Msg: "复核没有通过", Code: 1}
	}
	return nil
}

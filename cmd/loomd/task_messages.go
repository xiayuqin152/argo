package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/install"
	"loom/internal/paths"
)

func taskList(args []string) error {
	f := flag.NewFlagSet("task list", flag.ContinueOnError)
	run := f.String("run", "", "filter by team/run identity")
	team := f.String("team", "", "filter by --team name")
	asJSON := f.Bool("json", false, "print execution snapshots")
	summary := f.Bool("summary", false, "print compact JSON metadata without report/coordination/guard bodies (implies --json)")
	counts := f.Bool("counts", false, "print read-only JSON totals by status and recorded profile/model (implies --json; excludes --summary)")
	active := f.Bool("active", false, "only unfinished process executions (queued, starting or running)")
	latest := f.Bool("latest", false, "only the current latest execution of each task family")
	children := f.Bool("children", false, "only direct child executions of the calling task/Leader")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo task list [--run RUN] [--team NAME] [--children] [--json|--summary|--counts] [--active] [--latest]"))
	}
	if *counts && *summary {
		return usageError(errors.New("task list: --counts and --summary are mutually exclusive"))
	}
	var childScope providers.TaskChildScope
	if *children {
		var err error
		childScope, err = providers.CallerChildScope(*run)
		if err != nil {
			return err
		}
	}
	runs, err := providers.TeamRuns(*run)
	if err != nil {
		return err
	}
	var tasks []providers.TaskMeta
	var drainErr, listErr error
	if *counts {
		tasks, listErr = providers.ListTasksReadOnlyUnordered()
	} else {
		tasks, drainErr, listErr = providers.ListTasksAfterDrain()
	}
	if listErr != nil {
		// One damaged record must not hide the readable tasks; print every
		// broken id and file path and exit 1 after listing the rest.
		for _, line := range strings.Split(listErr.Error(), "\n") {
			if line != "" {
				fmt.Fprintln(os.Stderr, "argo: 跳过损坏的任务记录："+line)
			}
		}
		if drainErr != nil {
			for _, line := range strings.Split(drainErr.Error(), "\n") {
				if line != "" {
					fmt.Fprintln(os.Stderr, "argo: 队列检查失败，未启动排队任务："+line)
				}
			}
		}
	}
	var byID map[string]providers.TaskMeta
	if *children {
		byID = make(map[string]providers.TaskMeta, len(tasks))
		for _, t := range tasks {
			byID[t.ID] = t
		}
	}
	var visibleTasks []providers.TaskMeta
	if !*children {
		var verr error
		visibleTasks, verr = providers.FilterVisibleTasksForCaller(tasks)
		if verr != nil {
			return verr
		}
		tasks = visibleTasks
	}
	var latestIDs map[string]string
	if *summary || *latest {
		latestIDs = taskListLatest(tasks)
	}
	out := tasks[:0]
	for _, t := range tasks {
		if *children {
			if !childScope.MatchesDirectChild(t, byID) || (*team != "" && t.Team != *team) {
				continue
			}
		} else if *run != "" && !runs[t.Run] || *team != "" && t.Team != *team {
			continue
		}
		if !taskListMatches(t, latestIDs, *active, *latest) {
			continue
		}
		if !*counts && !t.Ended() {
			t, err = providers.RefreshTask(t.ID)
			if err != nil {
				return err
			}
		}
		if *active && t.Ended() {
			continue // RefreshTask may have converged a missing runner.
		}
		out = append(out, t)
	}
	if *counts {
		if err := json.NewEncoder(os.Stdout).Encode(countTaskList(out, *latest)); err != nil {
			return err
		}
	} else if *summary {
		if err := json.NewEncoder(os.Stdout).Encode(taskListSummaries(out, latestIDs)); err != nil {
			return err
		}
	} else {
		shown := withStuck(out)
		if *asJSON {
			if err := json.NewEncoder(os.Stdout).Encode(shown); err != nil {
				return err
			}
		} else {
			for _, t := range shown {
				line := taskLine(t.TaskMeta)
				if t.Status == providers.TaskQueued {
					line += " · " + queueText(t.TaskMeta)
				}
				fmt.Println(line)
				if t.Stuck != nil {
					fmt.Println("  " + t.Stuck.Line())
				}
			}
		}
	}
	if listErr != nil && drainErr != nil {
		return &control.Error{
			Msg:  "部分后台任务记录无法读取，已跳过列表中的这些项（原文件保持原样）；每条后面写了只换回那一条的恢复命令；队列检查失败，未启动排队任务：" + model.OneLine(drainErr.Error()),
			Code: control.CodeFailed,
		}
	}
	if listErr != nil {
		return &control.Error{
			Msg:  "部分后台任务记录无法读取，已跳过列表中的这些项（原文件保持原样）；每条后面写了只换回那一条的恢复命令",
			Code: control.CodeFailed,
		}
	}
	if drainErr != nil {
		return &control.Error{
			Msg:  "队列检查失败，未启动排队任务：" + model.OneLine(drainErr.Error()),
			Code: control.CodeFailed,
		}
	}
	return nil
}

// taskListSummary projects the already read/refreshed TaskMeta; it does not
// interpret report text as status or load transcripts, reports or git diffs.
// Unknown ancestry stays null, distinct from a recorded Lead parent ("").
type taskListSummary struct {
	ID           string     `json:"id"`
	TaskID       string     `json:"task_id"`
	Latest       string     `json:"latest"`
	Name         string     `json:"name"`
	CLI          string     `json:"cli"`
	Profile      string     `json:"profile"`
	Engine       string     `json:"engine"`
	Model        string     `json:"model"`
	Role         string     `json:"role,omitempty"`
	Autonomy     string     `json:"autonomy"`
	Run          string     `json:"run"`
	Team         string     `json:"team,omitempty"`
	ParentTaskID *string    `json:"parent_task_id"`
	Level        *int       `json:"level"`
	Workdir      string     `json:"workdir"`
	Status       string     `json:"status"`
	Outcome      string     `json:"outcome"`
	Prev         string     `json:"prev,omitempty"`
	Again        string     `json:"again,omitempty"`
	QueueReason  string     `json:"queue_reason,omitempty"`
	ErrorCode    string     `json:"error_code,omitempty"`
	Summary      string     `json:"summary,omitempty"`
	ReportFile   string     `json:"report_file,omitempty"`
	Created      time.Time  `json:"created"`
	Started      *time.Time `json:"started,omitempty"`
	Finished     *time.Time `json:"finished,omitempty"`
}

func taskListLatest(tasks []providers.TaskMeta) map[string]string {
	rounds := providers.LatestTaskRounds(tasks)
	latest := make(map[string]string, len(rounds))
	for family, t := range rounds {
		latest[family] = t.ID
	}
	return latest
}

func taskListMatches(t providers.TaskMeta, latest map[string]string, active, latestOnly bool) bool {
	return (!active || !t.Ended()) && (!latestOnly || latest[providers.FamilyID(t)] == t.ID)
}

func taskListSummaries(tasks []providers.TaskMeta, latest map[string]string) []taskListSummary {
	out := make([]taskListSummary, 0, len(tasks))
	for _, t := range tasks {
		row := taskListSummary{
			ID: t.ID, TaskID: providers.FamilyID(t), Latest: latest[providers.FamilyID(t)],
			Name: t.Name, CLI: t.CLI, Profile: t.Profile, Engine: t.Engine, Model: t.Model,
			Role: t.Role, Autonomy: t.Autonomy, Run: t.Run, Team: t.Team,
			ParentTaskID: t.ParentTaskID, Level: t.Level, Workdir: t.Workdir,
			Status: t.Status, Outcome: t.Outcome, Prev: t.Prev, Again: t.Again,
			QueueReason: t.QueueReason, ErrorCode: t.ErrorCode, ReportFile: t.ReportFile,
			Created: t.Created, Started: t.Started, Finished: t.Finished,
		}
		if t.Report != nil {
			// Same bounded report-summary projection as the existing task board.
			row.Summary = model.Clip(model.OneLine(t.Report.Summary), 200)
		}
		out = append(out, row)
	}
	return out
}

func taskEvents(args []string) error {
	f := flag.NewFlagSet("task events", flag.ContinueOnError)
	after := f.Uint64("after", 0, "execution-local sequence cursor")
	wait := f.Bool("wait", false, "wait for new data or semantic stop")
	timeoutFlag := f.String("timeout", "0", "observation timeout; 0 waits indefinitely with --wait")
	asJSON := f.Bool("json", false, "print the typed message snapshot")
	id, err := oneID(f, args)
	if err != nil {
		return err
	}
	if err := requireTasks([]string{id}); err != nil {
		return err
	}
	timeout, err := parseTimeout(*timeoutFlag)
	if err != nil {
		return err
	}
	if !*wait {
		timeout = 0
	} else if timeout == 0 {
		timeout = -time.Second
	}
	view, err := providers.EventsTask(id, *after, timeout)
	if err != nil && !errors.Is(err, providers.ErrWaitTimeout) {
		return err
	}
	if *asJSON {
		if encErr := json.NewEncoder(os.Stdout).Encode(view); encErr != nil {
			return encErr
		}
	} else {
		fmt.Printf("%s process=%s outcome=%s cursor=%d acked_through=%d\n", view.ID, view.Status, view.Outcome, view.Cursor, view.AckedThrough)
		if view.Progress != nil {
			fmt.Println("progress:", model.Clean(view.Progress.Summary))
		}
		for _, m := range view.Messages {
			fmt.Printf("%s %s %s\n", m.ID, m.Kind, model.Clean(m.Summary))
			if m.Question != nil {
				fmt.Println("  question:", model.Clean(m.Question.Text))
			}
			if m.Report != nil {
				if view.Error != "" {
					fmt.Println("  worker report evidence (以 outcome/error 为准):", model.Clean(m.Report.Summary))
				} else {
					fmt.Println("  worker report:", model.Clean(m.Report.Summary))
				}
			}
			for _, b := range m.Blockers {
				fmt.Println("  blocked:", model.Clean(b))
			}
			for _, a := range m.Artifacts {
				fmt.Printf("  file: %s (%s)\n", model.Clean(a.Path), model.Clean(a.Label))
			}
		}
		if view.Error != "" {
			fmt.Println("error:", model.Clean(view.Error))
		}
	}
	if err != nil {
		return &control.Error{Msg: "events observation timed out; worker continues", Code: control.CodeWaitTimeout}
	}
	return nil
}

func taskRunIdentity(explicit string) (string, error) {
	return providers.TaskRunIdentity(os.Getpid(), explicit, os.Getenv("LOOM_RUN_ID"))
}

func taskAck(args []string) error {
	f := flag.NewFlagSet("task ack", flag.ContinueOnError)
	through := f.String("through", "", "complete message identity to acknowledge through")
	runFlag := f.String("run", "", "owning run for a user terminal with no associated run; cannot override verified identity")
	pos, err := collectIDs(f, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return usageError(errors.New("usage: argo task ack <id> --through <message-id>"))
	}
	id := pos[0]
	run, err := taskRunIdentity(*runFlag)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return taskAckUsageHint(id, run, "task ack 只接受 1 个任务 ID，多传了位置参数："+strings.Join(pos[1:], " "))
	}
	if *through == "" {
		return taskAckUsageHint(id, run, "task ack 需要显式 --through <完整 message-id>（不会自动确认）")
	}
	if bareMessageNumber(*through) {
		return taskAckUsageHint(id, run, fmt.Sprintf("--through 需要完整消息 ID，不能只传裸数字 %q", *through))
	}
	t, err := providers.AckTask(id, *through, run)
	if err != nil {
		if strings.Contains(err.Error(), "unknown message identity") {
			return taskAckUsageHint(id, run, err.Error())
		}
		return err
	}
	fmt.Printf("%s received through %s; ack is collection only\n", t.ID, *through)
	return nil
}

func bareMessageNumber(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// taskAckUsageHint keeps the explicit --through contract while showing the
// task's current unacknowledged message ids and a directly copyable command.
// A verified caller run that differs from the task's team is refused without
// listing the other team's message ids; an unaffiliated human terminal gets
// --run <task run> added to the copyable command.
func taskAckUsageHint(id, run, problem string) error {
	var hint string
	pending, addRunFlag, hasCoord, mismatch, err := providers.UnacknowledgedTaskMessagesForHint(id, run)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return usageError(errors.New("任务不存在：" + model.OneLine(id)))
	case err != nil:
		hint = "读取当前未确认消息失败：" + model.OneLine(err.Error()) + "；确认任务 ID 后用 argo-cli task events " + id + " 查看消息"
	case mismatch:
		return usageError(errors.New(problem + "。任务 " + id + " 归属不匹配（当前 run 与任务团队不一致），不列出对方任务的消息 ID；请核对任务 ID 与 --run"))
	case !hasCoord:
		hint = "该任务没有消息协调记录；用 argo-cli task events " + id + " 查看消息"
	case len(pending) == 0:
		hint = "当前没有未确认消息；用 argo-cli task events " + id + " 查看消息"
	default:
		command := "argo-cli task ack " + id + " --through " + pending[0]
		if addRunFlag != "" {
			command += " --run " + addRunFlag
		}
		hint = "当前未确认消息：" + strings.Join(pending, "、") + "；可直接执行：" + command
	}
	return usageError(errors.New(problem + "。用法：argo-cli task ack <id> --through <message-id>；" + hint))
}

func taskAnswer(args []string) error {
	f := flag.NewFlagSet("task answer", flag.ContinueOnError)
	f.Usage = func() { taskContinuationHelp(f) }
	question := f.String("question", "", "exact question message identity")
	text := f.String("t", "", "answer text")
	file := f.String("f", "", "read answer from file (- for stdin)")
	runFlag := f.String("run", "", "owning run for a user terminal with no associated run; cannot override verified identity")
	id, err := oneID(f, args)
	if err != nil {
		return err
	}
	run, err := taskRunIdentity(*runFlag)
	if err != nil {
		return err
	}
	if *question == "" {
		return usageError(errors.New("--question <message-id> is required"))
	}
	if *file != "" && *text != "" {
		return errors.New("use either -t or -f")
	}
	prompt := *text
	if *file != "" {
		prompt, err = readPrompt(*file, nil)
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(prompt) == "" {
		return usageError(errors.New("answer text is required"))
	}
	executable, err := paths.Executable()
	if err != nil {
		return err
	}
	t, err := providers.AnswerTask(id, *question, prompt, run, install.StablePath(executable))
	if err != nil {
		return err
	}
	fmt.Printf("%s\n已回答 %s；同 session 后继，继续 argo task wait %s\n", t.ID, *question, t.ID)
	return nil
}

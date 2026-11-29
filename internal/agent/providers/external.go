package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/binname"
)

// External tasks are work a main agent hands to another CLI in the
// background with a `<cli>-task` runner, such as `fake-task start`
// (CLI-10: any CLI of that runner family, not one name). The launching
// command's output names the task; the task's own meta.json under
// ~/.local/share/<cli>-tasks and its native transcript then show it as a
// team member like a native subagent. A name that only looks like a runner
// joins nothing: the task directory must exist.

var externalTaskID = regexp.MustCompile(`\btask_\d{9,11}_[0-9a-f]{6}\b`)

// taskRunnerCommand is `<cli>-task start|run|resume|continue`, the runner
// word at the start of a command word (after a path, a separator or a
// quote).
var taskRunnerCommand = regexp.MustCompile(`(?:^|[\s;&|/("'])([A-Za-z0-9][A-Za-z0-9_.]*(?:-[A-Za-z0-9_.]+)*)-task\s+(?:start|run|resume|continue)\b`)

// externalTaskCLI is the CLI a shell command starts or resumes a task on
// through its `<cli>-task` runner, whose output then carries the task id;
// "" for any other command.
func externalTaskCLI(command string) string {
	if m := taskRunnerCommand.FindStringSubmatch(command); m != nil {
		return m[1]
	}
	return ""
}

// dispatchCommand tells a shell command that hands out work: a `<cli>-task`
// runner start, or `loomd task start|run|send|answer|race` (FT173-01).
func dispatchCommand(command string) bool {
	if !strings.Contains(command, "task") {
		return false // both forms below name a task runner: most commands are not one
	}
	if externalTaskCLI(command) != "" {
		return true
	}
	for _, line := range strings.Split(joinContinued(command), "\n") {
		for _, segment := range splitCommands(line) {
			words, _ := unwrapCommand(shellWords(segment))
			if len(words) > 2 && (binname.IsPath(words[0]) || filepath.Base(words[0]) == "agentdesk") && words[1] == "task" && dispatchWords[words[2]] {
				return true
			}
		}
	}
	return false
}

var dispatchWords = map[string]bool{"start": true, "run": true, "send": true, "answer": true, "race": true}

// externalLaunch is a task id a main agent's command output reported, with
// the CLI whose runner reported it.
type externalLaunch struct {
	ID     string
	CLI    string
	Parent string
	At     time.Time
}

func externalLaunches(output, cli, parent string, at time.Time) []externalLaunch {
	var out []externalLaunch
	seen := map[string]bool{}
	for _, id := range externalTaskID.FindAllString(output, -1) {
		if !seen[id] {
			seen[id] = true
			out = append(out, externalLaunch{ID: id, CLI: cli, Parent: parent, At: at})
		}
	}
	return out
}

// externalTask is one `<cli>-task`'s parsed state between polls.
type externalTask struct {
	launch externalLaunch
	dir    string
	meta   externalTaskMeta
	stamp  string // meta.json size and mtime
	prompt string
	file   *claudeFile
	agent  model.Agent
}

type externalTaskMeta struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	SessionID  string   `json:"session_id"`
	Workdir    string   `json:"workdir"`
	Status     string   `json:"status"`
	Created    float64  `json:"created_at"`
	Started    float64  `json:"started_at"`
	Finished   *float64 `json:"finished_at"`
	ExitCode   *int     `json:"exit_code"`
	ErrorField string   `json:"error"`
}

func unixTime(seconds float64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(seconds*float64(time.Second))).UTC()
}

// externalTaskDir is the directory of the task id that cli's runner keeps
// (LOOM_EXTERNAL_TASKS replaces ~/.local/share in tests).
func externalTaskDir(cli, id string) string {
	root := os.Getenv("LOOM_EXTERNAL_TASKS")
	if root == "" {
		h, _ := os.UserHomeDir()
		root = filepath.Join(h, ".local", "share")
	}
	return filepath.Join(root, cli+"-tasks", id)
}

func externalStatus(meta externalTaskMeta) model.Status {
	switch meta.Status {
	case "pending", "running":
		return model.Active
	case "completed":
		return model.Complete
	case "failed":
		return model.Failed
	case "cancelled", "canceled", "stopped":
		return model.Stopped
	}
	return model.Unknown
}

// externalHome is the Claude home an external task runner writes its
// transcripts to.
func externalHome() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".claude")
}

// loadExternal adds every launched external task to the team. home is the
// Claude home whose projects directory holds the runners' transcripts.
func loadExternal(s *model.Snapshot, launches []externalLaunch, tasks map[string]*externalTask, home string) {
	for _, l := range launches {
		t := tasks[l.ID]
		if t == nil {
			// The runner writes meta.json before it prints the id, so an id
			// without one is only text that looks like a task id.
			dir := externalTaskDir(l.CLI, l.ID)
			if _, err := os.Stat(filepath.Join(dir, "meta.json")); err != nil {
				continue
			}
			t = &externalTask{launch: l, dir: dir}
			t.agent = model.Agent{ID: l.CLI + ":" + l.ID, ParentID: l.Parent, Name: l.ID, Kind: model.ExternalKind + l.CLI, Status: model.Active, Started: l.At, StatusAt: l.At}
			tasks[l.ID] = t
		}
		if err := t.refresh(home); err != nil {
			s.Warnings = append(s.Warnings, "外派任务 "+l.ID+"："+err.Error())
		}
		a := t.agent.Clone()
		if existing := agentByID(s, a.ID); existing != nil {
			*existing = a
		} else {
			s.Agents = append(s.Agents, a)
		}
	}
}

func (t *externalTask) refresh(home string) error {
	path := filepath.Join(t.dir, "meta.json")
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if stamp := fmt.Sprintf("%d/%d", info.Size(), info.ModTime().UnixNano()); stamp != t.stamp {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var meta externalTaskMeta
		if err := json.Unmarshal(b, &meta); err != nil {
			return nil // being rewritten; the next poll reads it whole
		}
		t.meta, t.stamp = meta, stamp
		if t.prompt == "" {
			if b, err := os.ReadFile(filepath.Join(t.dir, "prompt.txt")); err == nil {
				t.prompt = strings.TrimSpace(string(b))
			}
		}
	}
	a := &t.agent
	if t.meta.Name != "" {
		a.Name = t.meta.Name + " · " + t.launch.CLI
	}
	if t.prompt != "" {
		a.Task = t.prompt
	}
	if started := unixTime(t.meta.Created); !started.IsZero() {
		a.Started = started
	}
	if t.file == nil && t.meta.SessionID != "" && t.meta.Workdir != "" {
		source := ClaudeTranscriptPath(home, t.meta.Workdir, t.meta.SessionID)
		t.file = newClaudeFile(source)
		a.Source = source
	}
	if t.file != nil {
		// The task's own transcript: its prompt, steps, usage and answer. It is
		// a separate session, so it starts with no parent or team of its own.
		err := t.file.parse(a, nil, map[string]string{}, time.Time{})
		if errors.Is(err, errTruncated) {
			t.file = newClaudeFile(t.file.jsonl.path)
			a.Entries, a.Steps, a.Effects, a.Changes = nil, nil, nil, nil
			err = t.file.parse(a, nil, map[string]string{}, time.Time{})
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// meta.json is the task runner's own state and decides the lifecycle.
	if status := externalStatus(t.meta); status != model.Unknown {
		at := unixTime(t.meta.Started)
		if t.meta.Finished != nil {
			at = unixTime(*t.meta.Finished)
		}
		a.Status, a.StatusAt = status, at
		if status.Ended() {
			a.Ask = nil
		}
	}
	if t.meta.ErrorField != "" && a.Status == model.Failed {
		a.Entries = model.AddEntry(a.Entries, model.Entry{Time: a.StatusAt, Role: "error", Text: t.meta.ErrorField})
		t.meta.ErrorField = "" // added once per meta revision
	}
	return nil
}

// revision fingerprints the external tasks' inputs.
func externalRevision(b *strings.Builder, tasks map[string]*externalTask, launches []externalLaunch) {
	for _, l := range launches {
		t := tasks[l.ID]
		if t == nil {
			continue // no task directory yet (loadExternal's rule)
		}
		offset := int64(0)
		if t.file != nil {
			offset = t.file.jsonl.offset
		}
		fmt.Fprintf(b, "%s:%s/%d;", l.ID, t.stamp, offset)
	}
}

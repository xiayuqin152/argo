package providers

import (
	"bytes"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// FT48-02: one command structure for every CLI (model.Command). Claude's
// Bash calls and Codex's CommandExecution items both become one; the
// interactive transcript parsers keep them on the agent, a task's own event
// stream keeps them for the crosscheck (FT29-02), and the last check
// (FT29-03) is read from them. Codex code mode runs several commands from
// one exec script, so the script is never matched: each CommandExecution is
// its own command.

// claudeBashCommand is the command of a Claude Bash tool_use part.
func claudeBashCommand(part object, at time.Time, cwd string) (model.Command, bool) {
	in := obj(part["input"])
	if str(part["name"]) != "Bash" || str(in["command"]) == "" {
		return model.Command{}, false
	}
	bg, _ := in["run_in_background"].(bool)
	return model.Command{ID: str(part["id"]), Command: str(in["command"]), Cwd: cwd, Started: at, Background: bg}, true
}

// claudeBashResult ends the command of a tool_result part. A background
// start's result only says it started, so that command stays running.
func claudeBashResult(l model.Commands, part object, at time.Time) *model.Command {
	failed, _ := part["is_error"].(bool)
	return claudeBashResultID(l, str(part["tool_use_id"]), failed, at)
}

func claudeBashResultID(l model.Commands, id string, failed bool, at time.Time) *model.Command {
	for i := len(l) - 1; i >= 0; i-- {
		if l[i].ID == id && l[i].Background {
			return nil
		}
	}
	return l.End(id, failed, nil, at)
}

// shellCall is a Claude Bash call waiting for its result.
type shellCall struct{ command, cwd string }

var claudeExitHeader = regexp.MustCompile(`^Exit code (\d+)(?:\n|$)`)

// claudeExit reads the exit status a failed Bash result opens with ("Exit
// code N", then the output) and whether the command printed nothing after it.
// A result without the header has no status.
func claudeExit(text string) (code *int, silent bool) {
	m := claudeExitHeader.FindStringSubmatch(text)
	if m == nil {
		return nil, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return nil, false
	}
	return &n, strings.TrimSpace(text[len(m[0]):]) == ""
}

// codexCommand is a completed Codex command item: the rollout's
// CommandExecution (argv command, file:// cwd, duration) or codex exec
// --json's command_execution (one "/bin/bash -lc '…'" string), measured on
// codex-cli 0.163.
func codexCommand(item object, at time.Time) model.Command {
	c := model.Command{ID: str(item["id"]), Command: codexScript(item["command"]), At: at, Done: true}
	if cwd := str(item["cwd"]); cwd != "" {
		if u, err := url.Parse(cwd); err == nil && u.Scheme == "file" {
			cwd = u.Path
		}
		c.Cwd = cwd
	}
	if d := obj(item["duration"]); d != nil {
		secs, _ := d["secs"].(float64)
		nanos, _ := d["nanos"].(float64)
		c.Duration = time.Duration(secs)*time.Second + time.Duration(nanos)
	}
	c.Started = at.Add(-c.Duration)
	if v, ok := item["exit_code"].(float64); ok {
		code := int(v)
		c.ExitCode = &code
	}
	c.Failed = c.ExitCode != nil && *c.ExitCode != 0 || str(item["status"]) == "failed"
	return c
}

// exitTimedOut is the exit status shells give a command that ran out of the
// time limit it was started with (timeout(1) and its kin).
const exitTimedOut = 124

// commandEnd is how a shell command ended, as its CLI reports it.
type commandEnd struct {
	Cwd    string
	Code   *int   // the exit code, when the CLI gives one
	Failed bool   // the CLI's own verdict: a non-zero exit code or a failed status
	Silent bool   // it wrote no output
	Reason string // the line a failure card shows
}

// commandResult is how a finished shell command ended, written to
// Agent.Results as Claude's tool_result writes a Bash call's: the 卡住检测
// (原地打转, 巡视) reads only those. Claude, a Codex rollout and `codex exec
// --json` all describe the command with describeCommand, so one failing command
// is one action whichever CLI ran it.
//
// What counts as failed is the CLI's own verdict, never read from the output's
// text, read through what the exit status means rather than that it is not
// zero. Two meanings hold for any command and name none:
//   - exitTimedOut: the command ran out of the time it was given. It did not
//     break, it did not finish: a wait that ended 「not yet」.
//   - 1 without a word: a tool that fails says why. Exit 1 with no output at
//     all is a negative answer (nothing matched, nothing differs), not a
//     broken attempt.
//
// The action is the command line as it was run, in its directory: the same
// summary for a hundred different files is a hundred actions.
func commandResult(command string, at time.Time, end commandEnd) model.ToolResult {
	what := describeCommand(command)
	r := model.ToolResult{Text: what, Action: model.ActionKey(end.Cwd, strings.Join(strings.Fields(command), " ")), At: at, Failed: end.Failed, Wait: waitActivity(what)}
	if end.Failed && end.Code != nil {
		switch {
		case *end.Code == exitTimedOut:
			r.Wait = true
		case *end.Code == 1 && end.Silent:
			r.Failed = false
		}
	}
	r.Dispatch = !r.Failed && dispatchCommand(command)
	if r.Failed {
		r.Error = end.Reason
	}
	return r
}

// commandSilent reports a command item whose output is empty. A Codex
// rollout reader cuts a command's output before decoding and keeps the key
// only when it is blank (dropCommandOutput); a missing key is an output that
// said something.
func commandSilent(item object) bool {
	v, ok := item["aggregated_output"]
	return ok && strings.TrimSpace(str(v)) == ""
}

// noteCheck makes a finished test/build/lint command the agent's last
// check (FT29-03).
func noteCheck(a *model.Agent, c model.Command) {
	if !c.Done {
		return
	}
	if label := CheckLabel(c.Command); label != "" {
		a.LastCheck = &model.CheckRun{Command: c.Command, Label: label, OK: !c.Failed, ExitCode: c.ExitCode, At: c.At}
	}
}

var outputKey = []byte(`"aggregated_output":"`)

// dropCommandOutput removes a command record's aggregated_output before it
// is decoded: real rollouts hold hundreds of MB of it and none reaches the
// snapshot. It scans the JSON string to its closing quote, honouring escapes.
// A blank output stays: it is short, and that nothing was said is what the
// reader asks of it (commandSilent).
func dropCommandOutput(line []byte) []byte {
	i := bytes.Index(line, outputKey)
	if i < 0 {
		return line
	}
	j := i + len(outputKey)
	for j < len(line) && line[j] != '"' {
		if line[j] == '\\' {
			j++
		}
		j++
	}
	if j >= len(line) {
		return line // not a complete string: leave it to the decoder
	}
	if blankOutput(line[i+len(outputKey) : j]) {
		return line // the reader must know the command said nothing (commandSilent)
	}
	j++ // closing quote
	if j < len(line) && line[j] == ',' {
		j++
	} else if i > 0 && line[i-1] == ',' {
		i--
	}
	out := make([]byte, 0, len(line)-(j-i))
	return append(append(out, line[:i]...), line[j:]...)
}

// blankOutput reports the inside of a JSON string that is only white space
// (spaces and \n \r \t escapes). Longer ones are not looked at: an output
// that long is not an empty command's.
func blankOutput(s []byte) bool {
	if len(s) > 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == ' ':
		case s[i] == '\\' && i+1 < len(s) && (s[i+1] == 'n' || s[i+1] == 'r' || s[i+1] == 't'):
			i++
		default:
			return false
		}
	}
	return true
}

// isCommandRecord reports a rollout CommandExecution record from its
// leading fields.
func isCommandRecord(prefix []byte) bool {
	t0, t1, t2 := codexLeadingTypes(prefix)
	return string(t0) == "event_msg" && string(t1) == "item_completed" && string(t2) == "CommandExecution"
}

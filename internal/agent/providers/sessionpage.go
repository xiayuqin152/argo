package providers

import (
	"encoding/json"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// The read-only session page (sessions_ux S1) shows a window of a native
// transcript that can be gigabytes long. It cannot replay the file from the
// start like a live Agent's collector, so every record is applied on its own
// to a fresh agent through the same per-record code the live view uses.

// SessionRecordWanted reports from a record's leading bytes whether it can add
// a message or a tool step; tool output and attachments stay undecoded.
func SessionRecordWanted(engine string, prefix []byte) bool {
	switch engine {
	case "claude":
		return claudeRecord(prefix)
	case "codex":
		// A command item adds neither (FT48-02 decodes it for Commands only).
		return codexRecord(prefix) && !isCommandRecord(prefix)
	}
	return false
}

// SessionRecord returns the messages and tool steps one native record adds.
// Harness-injected user text (reminders, slash-command envelopes, injected
// AGENTS.md) is not a message the user wrote and is dropped.
func SessionRecord(engine string, record map[string]any) (entries, steps []model.Entry) {
	entries, steps, _, _ = NewSessionReader(engine).Record(record)
	return entries, steps
}

// SessionReader applies one transcript's records in order with the CLI's
// call state kept between them, so a tool result is matched to the call it
// ends (FT17-02 「导出会话」 reads a whole session forward). Each record
// still goes to a fresh agent, so nothing accumulates but that state.
type SessionReader struct {
	engine string
	claude *claudeFile
	codex  *codexCollector
	cfile  *codexFile
}

func NewSessionReader(engine string) *SessionReader {
	r := &SessionReader{engine: engine}
	switch engine {
	case "claude":
		r.claude = newClaudeFile("")
	case "codex":
		r.codex = newCodexCollector(model.Agent{ID: sessionReaderID})
		r.cfile = &codexFile{seen: map[string]bool{}}
	}
	return r
}

const sessionReaderID = "session"

// Record is what one record adds: its messages, its tool steps, the
// results of earlier calls it reports (Claude only: Codex runs record no
// results, see FT17-01) and, by step text, the shell command a step runs
// (a step says 「跑测试」 where the export shows the command too).
func (r *SessionReader) Record(record map[string]any) (entries, steps []model.Entry, results []model.ToolResult, commands map[string]string) {
	o := obj(record)
	var a model.Agent
	persona := false
	switch r.engine {
	case "claude":
		side, _ := o["isSidechain"].(bool)
		meta, _ := o["isMeta"].(bool)
		summary, _ := o["isCompactSummary"].(bool)
		persona = isClaudePersonaRecord(o)
		if side || summary || (meta && !persona) {
			return nil, nil, nil, nil
		}
		r.claude.applyRecord(o, &a, nil, map[string]string{}, time.Time{})
	case "codex":
		if str(o["type"]) == "session_meta" {
			return nil, nil, nil, nil
		}
		*r.codex.agents[sessionReaderID] = model.Agent{ID: sessionReaderID}
		r.codex.apply(r.cfile, sessionReaderID, o)
		a = *r.codex.agents[sessionReaderID]
	default:
		return nil, nil, nil, nil
	}
	for _, e := range a.Entries {
		if strings.TrimSpace(e.Text) == "" {
			continue
		}
		if e.Role == "user" && !persona && (isHarnessInjectedUserText(e.Text) || strings.HasPrefix(strings.TrimSpace(e.Text), "# AGENTS.md")) {
			continue
		}
		entries = append(entries, e)
	}
	return entries, a.Steps, a.Results, recordCommands(r.engine, o)
}

// recordCommands maps the step text of each shell call in the record to its
// command, named the way the live collectors name the step.
func recordCommands(engine string, o object) map[string]string {
	out := map[string]string{}
	add := func(activity, command string) {
		if command = strings.TrimSpace(command); command != "" {
			out[model.ClipMasked(model.OneLine(activity), 160)] = command
		}
	}
	switch engine {
	case "claude":
		for _, chunk := range arr(nested(o, "message", "content")) {
			if c := obj(chunk); str(c["type"]) == "tool_use" && str(c["name"]) == "Bash" {
				in := obj(c["input"])
				add(claudeToolActivity("Bash", in), str(in["command"]))
			}
		}
	case "codex":
		p := obj(o["payload"])
		if str(o["type"]) != "response_item" || str(p["type"]) != "function_call" {
			break
		}
		name := str(p["name"])
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		var in object
		_ = json.Unmarshal([]byte(str(p["arguments"])), &in)
		if name == "exec_command" || name == "shell" {
			add(codexCallActivity(name, in), firstNonEmpty(str(in["cmd"]), commandText(in["command"])))
		}
	}
	return out
}

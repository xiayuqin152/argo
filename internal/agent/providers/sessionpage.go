package providers

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
)

// The read-only session page (sessions_ux S1) shows a window of a native
// transcript that can be gigabytes long. It cannot replay the file from the
// start like a live Agent's collector, so every record is applied on its own
// to a fresh agent through the same per-record code the live view uses.

// claudeRecordPrefix classifies a Claude JSONL record from its leading bytes
// without allocating. It walks top-level fields until the record type is known
// and falls back conservatively to true on non-"attachment" nested objects,
// arrays, escaped strings in inspected fields, or truncated prefixes.
func claudeRecordPrefix(b []byte, wantSystemAPIError bool) bool {
	const (
		typeUnknown = iota
		typeAttachment
		typeSystem
	)
	const (
		subUnknown = iota
		subAPIError
		subOther
	)
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return true
	}
	i++
	topType := typeUnknown
	subtype := subUnknown
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return false
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return true
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return true
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return true
		}
		switch b[i] {
		case '"':
			switch string(key) {
			case "type":
				val, next, ok := plainString(b, i)
				if !ok {
					return true
				}
				switch string(val) {
				case "user", "assistant":
					return true
				case "attachment":
					topType = typeAttachment
				case "system":
					if !wantSystemAPIError {
						return false
					}
					if subtype == subAPIError {
						return true
					}
					if subtype == subOther {
						return false
					}
					topType = typeSystem
				default:
					return false
				}
				i = next
			case "subtype":
				if !wantSystemAPIError {
					next, ok := skipJSONString(b, i)
					if !ok {
						return true
					}
					i = next
					break
				}
				val, next, ok := plainString(b, i)
				if !ok {
					return true
				}
				if string(val) == "api_error" {
					if topType == typeSystem {
						return true
					}
					subtype = subAPIError
				} else {
					if topType == typeSystem {
						return false
					}
					subtype = subOther
				}
				i = next
			default:
				next, ok := skipJSONString(b, i)
				if !ok {
					return true
				}
				i = next
			}
		case '{':
			if string(key) == "attachment" {
				attType := sessionPageLeadingType(b[i:])
				return len(attType) == 0 || string(attType) == "queued_command"
			}
			return true
		case '[':
			return true
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return true
			}
			i = j
		}
	}
}

// claudeChatRecordPrefix classifies a Claude JSONL record for Chat projection
// without allocating. In addition to user, assistant, and queued_command
// attachments, it accepts system records ONLY when subtype is
// "compact_boundary" or "local_command", and falls back conservatively to true
// on truncated prefixes, escaped inspected strings, or unexpected nested values.
func claudeChatRecordPrefix(b []byte) bool {
	const (
		typeUnknown = iota
		typeAttachment
		typeSystem
	)
	const (
		subUnknown = iota
		subChatEvent
		subOther
	)
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return true
	}
	i++
	topType := typeUnknown
	subtype := subUnknown
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return false
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return true
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return true
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return true
		}
		switch b[i] {
		case '"':
			switch string(key) {
			case "type":
				val, next, ok := plainString(b, i)
				if !ok {
					return true
				}
				switch string(val) {
				case "user", "assistant":
					return true
				case "attachment":
					topType = typeAttachment
				case "system":
					if subtype == subChatEvent {
						return true
					}
					if subtype == subOther {
						return false
					}
					topType = typeSystem
				default:
					return false
				}
				i = next
			case "subtype":
				val, next, ok := plainString(b, i)
				if !ok {
					return true
				}
				if string(val) == "compact_boundary" || string(val) == "local_command" {
					if topType == typeSystem {
						return true
					}
					subtype = subChatEvent
				} else {
					if topType == typeSystem {
						return false
					}
					subtype = subOther
				}
				i = next
			default:
				next, ok := skipJSONString(b, i)
				if !ok {
					return true
				}
				i = next
			}
		case '{':
			if string(key) == "attachment" {
				attType := sessionPageLeadingType(b[i:])
				return len(attType) == 0 || string(attType) == "queued_command"
			}
			return true
		case '[':
			return true
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return true
			}
			i = j
		}
	}
}

// sessionPageLeadingType returns the leading "type" field of a JSON object as
// a subslice of b without allocating, matching leadingTypes with no descent.
func sessionPageLeadingType(b []byte) []byte {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil
	}
	i++
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return nil
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return nil
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return nil
		}
		switch b[i] {
		case '"':
			value, next, ok := plainString(b, i)
			if !ok {
				return nil
			}
			if string(key) == "type" {
				return value
			}
			i = next
		case '{', '[':
			return nil
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return nil
			}
			i = j
		}
	}
}

// SessionRecordWanted reports from a record's leading bytes whether it can add
// a message or a tool step; tool output and attachments stay undecoded.
func SessionRecordWanted(engine string, prefix []byte) bool {
	switch engine {
	case "claude":
		return claudeRecordPrefix(prefix, true)
	case "codex":
		t := append(leadingTypes(prefix, codexDescend), "", "")
		switch t[0] {
		case "":
			return true
		case "response_item":
			switch t[1] {
			case "", "function_call", "function_call_output", "message", "agent_message", "custom_tool_call":
				return true
			}
		case "event_msg":
			switch t[1] {
			case "", "task_complete":
				return true
			case "item_completed":
				switch t[2] {
				case "", "AgentMessage":
					return true
				}
			}
		}
	}
	return false
}

var (
	claudeSessionReaderPool = sync.Pool{
		New: func() any { return NewSessionReader("claude") },
	}
	codexSessionReaderPool = sync.Pool{
		New: func() any { return NewSessionReader("codex") },
	}
)

// SessionRecord returns one native record's read-only history, including
// PersonaRelay events which are never prompts or part of an export.
// Harness-injected user text (reminders, slash-command envelopes, injected
// AGENTS.md) is not a message the user wrote and is dropped.
func SessionRecord(engine string, record map[string]any) (entries, steps []model.Entry) {
	var pool *sync.Pool
	switch engine {
	case "claude":
		pool = &claudeSessionReaderPool
	case "codex":
		pool = &codexSessionReaderPool
	default:
		return nil, nil
	}
	r := pool.Get().(*SessionReader)
	entries, steps, _, _ = r.record(record, false)
	r.reset()
	pool.Put(r)
	return entries, steps
}

// SessionReader applies one transcript's records in order with the CLI's
// call state kept between them, so a tool result is matched to the call it
// ends (FT17-02 「导出会话」 reads a whole session forward). Each record
// still goes to a fresh agent, so nothing accumulates but that state.
type SessionReader struct {
	engine string
	claude *claudeFile
	links  map[string]string
	codex  *codexCollector
	cfile  *codexFile
}

func NewSessionReader(engine string) *SessionReader {
	r := &SessionReader{engine: engine}
	switch engine {
	case "claude":
		r.claude = newClaudeFile("")
		r.links = map[string]string{}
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
	return r.record(record, true)
}

func (r *SessionReader) record(record map[string]any, exporting bool) (entries, steps []model.Entry, results []model.ToolResult, commands map[string]string) {
	o := obj(record)
	var a model.Agent
	persona := false
	switch r.engine {
	case "claude":
		side, _ := o["isSidechain"].(bool)
		meta, _ := o["isMeta"].(bool)
		summary, _ := o["isCompactSummary"].(bool)
		d := claudePersonaDelivery(o)
		if d.relay {
			if !exporting {
				entries = model.AddEntry(nil, model.Entry{Time: claudeRecordTime(o), Role: PersonaRelay, Text: d.text, NativeID: d.displayID(o)})
			}
			return entries, nil, nil, nil
		}
		_, _, persona = d.owner()
		if side || summary || (meta && !persona) {
			return nil, nil, nil, nil
		}
		if r.links == nil {
			r.links = map[string]string{}
		}
		r.claude.applyRecord(o, &a, nil, r.links, time.Time{})
		if len(r.links) > 0 {
			clear(r.links)
		}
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
		// Codex already filtered the raw blocks before unwrapping pasted logs.
		if r.engine == "claude" && e.Role == "user" && !persona && isHarnessInjectedUserText(e.Text) {
			continue
		}
		entries = append(entries, e)
	}
	if exporting && len(a.Steps) > 0 {
		commands = r.recordCommands(o)
	}
	return entries, a.Steps, a.Results, commands
}

// reset clears all accumulated per-record state so a pooled SessionReader
// starts every SessionRecord call with the exact same state as a fresh reader.
func (r *SessionReader) reset() {
	if r.claude != nil {
		f := r.claude
		if len(f.toolTitles) > 0 {
			clear(f.toolTitles)
		}
		if len(f.taskUpdates) > 0 {
			clear(f.taskUpdates)
		}
		if len(f.edits) > 0 {
			clear(f.edits)
		}
		if len(f.asks) > 0 {
			clear(f.asks)
		}
		if len(f.launchCalls) > 0 {
			clear(f.launchCalls)
		}
		if len(f.ephemeralCalls) > 0 {
			clear(f.ephemeralCalls)
		}
		if len(f.launches) > 0 {
			clear(f.launches)
			f.launches = f.launches[:0]
		}
		if len(f.dispatchCalls) > 0 {
			clear(f.dispatchCalls)
		}
		if len(f.backgroundCalls) > 0 {
			clear(f.backgroundCalls)
		}
		if len(f.calls) > 0 {
			clear(f.calls)
		}
		if len(f.shellCalls) > 0 {
			clear(f.shellCalls)
		}
		if len(f.stopCalls) > 0 {
			clear(f.stopCalls)
		}
		if len(f.backgroundChanges) > 0 {
			clear(f.backgroundChanges)
		}
		if len(f.searches) > 0 {
			clear(f.searches)
		}
		f.claudeTitles = claudeTitles{}
		f.created = time.Time{}
		if len(f.plan.steps) > 0 {
			clear(f.plan.steps)
			f.plan.steps = f.plan.steps[:0]
		}
		if len(f.plan.creates) > 0 {
			clear(f.plan.creates)
		}
		if len(f.plan.updates) > 0 {
			clear(f.plan.updates)
		}
		f.replied = false
		if len(f.rules) > 0 {
			clear(f.rules)
			f.rules = f.rules[:0]
		}
		f.hookSince = time.Time{}
		if len(f.hookFailures) > 0 {
			clear(f.hookFailures)
		}
		f.replyID = ""
		if len(f.workflowCalls) > 0 {
			clear(f.workflowCalls)
		}
		if len(f.workflowRuns) > 0 {
			clear(f.workflowRuns)
		}
		if len(f.workflowTasks) > 0 {
			clear(f.workflowTasks)
		}
		if len(f.workflowStates) > 0 {
			clear(f.workflowStates)
		}
		if len(f.asyncAgents) > 0 {
			clear(f.asyncAgents)
		}
		if len(f.launchedBackground) > 0 {
			clear(f.launchedBackground)
		}
		if len(f.seenCommands) > 0 {
			clear(f.seenCommands)
		}
	}
	if len(r.links) > 0 {
		clear(r.links)
	}
	if r.codex != nil {
		c := r.codex
		root := c.agents[sessionReaderID]
		if len(c.agents) > 1 {
			clear(c.agents)
			if root == nil {
				root = &model.Agent{}
			}
			c.agents[sessionReaderID] = root
		}
		if root != nil {
			*root = model.Agent{ID: sessionReaderID}
		}
		if len(c.order) > 1 {
			clear(c.order[1:])
			c.order = c.order[:1]
		}
		if len(c.order) == 0 {
			c.order = append(c.order, sessionReaderID)
		} else {
			c.order[0] = sessionReaderID
		}
		if len(c.tasks) > 0 {
			clear(c.tasks)
		}
		if len(c.taskOrder) > 0 {
			clear(c.taskOrder)
			c.taskOrder = c.taskOrder[:0]
		}
		if len(c.calls) > 0 {
			clear(c.calls)
		}
		if len(c.aliases) > 0 {
			clear(c.aliases)
		}
		if len(c.assignments) > 0 {
			clear(c.assignments)
		}
		c.rootID = sessionReaderID
		if len(c.turns) > 0 {
			clear(c.turns)
		}
		if len(c.links) > 0 {
			clear(c.links)
		}
		if len(c.completions) > 0 {
			clear(c.completions)
			c.completions = c.completions[:0]
		}
		c.rootAfter = time.Time{}
		if len(c.files) > 0 {
			clear(c.files)
		}
		if len(c.answered) > 0 {
			clear(c.answered)
		}
		if len(c.launchCalls) > 0 {
			clear(c.launchCalls)
		}
		if len(c.ephemeralCalls) > 0 {
			clear(c.ephemeralCalls)
		}
		if len(c.launches) > 0 {
			clear(c.launches)
			c.launches = c.launches[:0]
		}
		if c.execActs != nil {
			if len(c.execActs.m) > 0 {
				clear(c.execActs.m)
			}
			if len(c.execActs.order) > 0 {
				clear(c.execActs.order)
				c.execActs.order = c.execActs.order[:0]
			}
		}
		if c.cells != nil {
			if len(c.cells.m) > 0 {
				clear(c.cells.m)
			}
			if len(c.cells.order) > 0 {
				clear(c.cells.order)
				c.cells.order = c.cells.order[:0]
			}
		}
	}
	if r.cfile != nil {
		cf := r.cfile
		if len(cf.seen) > 0 {
			clear(cf.seen)
		}
		cf.startOrdinal = 0
		cf.metadataSeen = false
		cf.turn = ""
		cf.answerTurn = ""
		cf.pendingAnswer = codexPendingAnswer{}
		cf.turnEvents = false
		cf.created = time.Time{}
		cf.rules = nil
		cf.spend = codexSpend{}
		cf.script = codexScriptCall{}
	}
}

// recordCommands maps the step text of each shell call in the record to its
// command, named the way the live collectors name the step.
func (r *SessionReader) recordCommands(o object) map[string]string {
	var out map[string]string
	add := func(activity, command string) {
		if command = strings.TrimSpace(command); command != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[model.ClipMasked(model.OneLine(activity), 160)] = command
		}
	}
	switch r.engine {
	case "claude":
		for _, chunk := range arr(nested(o, "message", "content")) {
			if c := obj(chunk); str(c["type"]) == "tool_use" && str(c["name"]) == "Bash" {
				in := obj(c["input"])
				var activity string
				if id := str(c["id"]); id != "" && r.claude != nil {
					activity = r.claude.calls[id]
				}
				if activity == "" {
					activity = claudeToolActivity("Bash", in)
				}
				add(activity, str(in["command"]))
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
		if name != "exec_command" && name != "shell" {
			break
		}
		var in object
		var activity string
		if callID := str(p["call_id"]); r.codex != nil {
			if call, ok := r.codex.calls[callID]; ok {
				in = call.Input
				activity = call.Activity
			} else {
				_ = json.Unmarshal([]byte(str(p["arguments"])), &in)
			}
		} else {
			_ = json.Unmarshal([]byte(str(p["arguments"])), &in)
		}
		if activity == "" {
			activity = codexCallActivity(name, in)
		}
		add(activity, firstNonEmpty(str(in["cmd"]), commandText(in["command"])))
	}
	return out
}

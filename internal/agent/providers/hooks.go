package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/agent/usage"
	"loom/internal/browser"
	"loom/internal/install"
	"loom/internal/logrotate"
	"loom/internal/mcpconfig"
	"loom/internal/phone"
	"loom/internal/uimcp"
)

// launchToolArgs registers the session-scoped Argo tool servers (browser,
// phone and ui) that are switched on, and reports every server with whether it was
// registered. Claude gets one --mcp-config containing every server; Codex gets
// one -c per server. Nothing is written to the user's own Claude/Codex
// configuration.
func launchToolArgs(engine, executable string, env map[string]string) ([]string, []model.KitTool, error) {
	servers := map[string]map[string]any{}
	b, err := browser.ServerConfig(executable, env)
	if err != nil {
		return nil, nil, err
	}
	if b != nil {
		servers[browser.MCPServerName] = b
	}
	p, err := phone.ServerConfig(executable, env)
	if err != nil {
		return nil, nil, err
	}
	if p != nil {
		servers[phone.MCPServerName] = p
	}
	u, err := uimcp.ServerConfig(executable, env)
	if err != nil {
		return nil, nil, err
	}
	if u != nil {
		servers[uimcp.MCPServerName] = u
	}
	tools := []model.KitTool{{Name: browser.MCPServerName, Registered: b != nil}, {Name: phone.MCPServerName, Registered: p != nil}, {Name: uimcp.MCPServerName, Registered: u != nil}}
	switch engine {
	case "claude":
		args, err := mcpconfig.ClaudeArgs(servers)
		return args, tools, err
	case "codex":
		return mcpconfig.CodexArgs(executable, servers), tools, nil
	}
	return nil, nil, nil
}

// ToolSwitches is whether each Argo tool server's setting is on now, by MCP
// server name: what a launch started now would register.
func ToolSwitches() (map[string]bool, error) {
	bl, err := browser.DefaultLayout()
	if err != nil {
		return nil, err
	}
	b, err := bl.Settings()
	if err != nil {
		return nil, err
	}
	pl, err := phone.DefaultLayout()
	if err != nil {
		return nil, err
	}
	p, err := pl.Settings()
	if err != nil {
		return nil, err
	}
	u, err := uimcp.AgentTools()
	if err != nil {
		return nil, err
	}
	return map[string]bool{browser.MCPServerName: b.AgentTools, phone.MCPServerName: p.AgentTools, uimcp.MCPServerName: u}, nil
}

// writeKit records the launch's tools and permission source (FT68-02).
func writeKit(m model.Manifest, tools []model.KitTool, perm model.KitPermission, lead *model.KitLead) error {
	return store.WriteKit(m.ID, model.Kit{LaunchID: m.LaunchID, Tools: tools, Permission: perm, Lead: lead})
}

type Binding struct {
	SessionID  string `json:"session_id"`
	Transcript string `json:"transcript_path"`
}

// HookEvent deliberately stores a small allowlist, never environment variables,
// credentials, arbitrary command output or the full hook input.
type HookEvent struct {
	Received    time.Time             `json:"received"`
	Event       string                `json:"hook_event_name"`
	SessionID   string                `json:"session_id,omitempty"`
	Transcript  string                `json:"transcript_path,omitempty"`
	AgentID     string                `json:"agent_id,omitempty"`
	AgentType   string                `json:"agent_type,omitempty"`
	Tool        string                `json:"tool_name,omitempty"`
	ToolUseID   string                `json:"tool_use_id,omitempty"`
	Background  *[]HookBackgroundTask `json:"background_shells,omitempty"`
	TaskID      string                `json:"task_id,omitempty"`
	TaskSubject string                `json:"task_subject,omitempty"`
	TaskOwner   string                `json:"task_owner,omitempty"`
	TaskStatus  string                `json:"task_status,omitempty"`
	// Notification hooks: Claude asks for a permission or other user input.
	Message          string `json:"message,omitempty"`
	NotificationType string `json:"notification_type,omitempty"`
	// PermissionRequest: the request's risk (model.Ask.Risk).
	Risk string `json:"risk,omitempty"`
	// PreToolUse(AskUserQuestion) options, multiSelect and question count;
	// StopFailure's error kind.
	Options []string `json:"options,omitempty"`
	Multi   bool     `json:"multi,omitempty"`
	Preview bool     `json:"preview,omitempty"`
	// OptionNotes: the description under each option (FT76-02).
	OptionNotes []string `json:"option_notes,omitempty"`
	// Items: every question of a request that asks several (FT76-04).
	Items     []model.AskItem `json:"items,omitempty"`
	Questions int             `json:"questions,omitempty"`
	Error     string          `json:"error,omitempty"`
	// CwdChanged's new directory; SessionEnd's and PermissionDenied's reason;
	// PreCompact/PostCompact's trigger.
	NewCwd  string `json:"new_cwd,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Trigger string `json:"trigger,omitempty"`
	// SessionStart's source: startup, resume, clear or fork.
	Source string `json:"source,omitempty"`
	// Elicitation: the MCP server asking the user for input.
	MCPServer string `json:"mcp_server_name,omitempty"`
	// TaskCreated/TeammateIdle: the team member and team involved.
	TaskDescription string `json:"task_description,omitempty"`
	TeammateName    string `json:"teammate_name,omitempty"`
	TeamName        string `json:"team_name,omitempty"`
	// PreToolUse/PostToolUse(Failure): the call id and, on PreToolUse, what
	// the call does (its command or file), for 卡住检测.
	Activity string `json:"activity,omitempty"`
	// PreToolUse(Bash): seconds the call declares (its timeout parameter or
	// what the command sleeps and waits) and the sleep it starts with.
	Expect int `json:"expect,omitempty"`
	Sleep  int `json:"sleep,omitempty"`
	// SessionStart(resume): what Claude Code says about the resumed session
	// (FT149-03); nil when it said nothing (older CLIs).
	Recache *HookRecache `json:"recache,omitempty"`
}

// HookRecache is a resume's staleness and re-cache estimate as Claude Code
// 2.1.251+ sends them; each field is omitted when absent or malformed.
type HookRecache struct {
	Idle    *int     `json:"idle,omitempty"`
	Tokens  int      `json:"tokens,omitempty"`
	Expired *bool    `json:"expired,omitempty"`
	USD     *float64 `json:"usd,omitempty"`
}

// hookRecache reads SessionStart(resume)'s seconds_since_last_response,
// context_tokens, prompt_cache_likely_expired and estimated_cache_write_usd
// (field names from a real 2.1.289 payload, testdata/claude-sessionstart-resume.jsonl).
func hookRecache(raw object) *HookRecache {
	var r HookRecache
	count := func(k string) (int, bool) {
		n, ok := raw[k].(float64)
		return int(n), ok && n >= 0 && n < 1e12
	}
	if n, ok := count("seconds_since_last_response"); ok {
		r.Idle = &n
	}
	if n, ok := count("context_tokens"); ok {
		r.Tokens = n
	}
	if b, ok := raw["prompt_cache_likely_expired"].(bool); ok {
		r.Expired = &b
	}
	if f, ok := raw["estimated_cache_write_usd"].(float64); ok && f >= 0 {
		r.USD = &f
	}
	if r == (HookRecache{}) {
		return nil
	}
	return &r
}

type HookBackgroundTask struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	Description string `json:"description"`
}

// Event names loomd writes itself into events.jsonl.
const interruptedEvent = "loom:interrupted"

// observedHooks are the native hooks the session-scoped observer plugin
// registers. PostToolUse and PostToolUseFailure also track tool completion.
// Older Claude Code versions ignore events they do not know.
var observedHooks = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "PermissionRequest", "PermissionDenied", "PreCompact", "PostCompact", "SessionEnd", "CwdChanged", "Elicitation", "TaskCreated", "TaskCompleted", "TeammateIdle", "SubagentStart", "SubagentStop", "Stop", "StopFailure", "Notification"}

// untimedTools are tool calls that legitimately last as long as the work they
// hand off (a member's whole assignment, a question to the user); an open
// call of these is not a sign of a stuck tool.
var untimedTools = map[string]bool{"Agent": true, "Task": true, "AskUserQuestion": true, "Workflow": true}

// sessionStartSources are the SessionStart sources that begin a session;
// "compact" and unknown sources are not a new start.
var sessionStartSources = map[string]bool{"startup": true, "resume": true, "clear": true, "fork": true}

// rootSwitchSources are the SessionStart sources that move a running Claude
// to another native session (/clear, /resume, a fork); its session id changes.
var rootSwitchSources = map[string]bool{"resume": true, "clear": true, "fork": true}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// LaunchArgs adds the process-scoped observer and, for an agent the user
// started as a team Leader, the lead prompt. Provider configuration, model and
// existing hooks remain under the original CLI's control.
func LaunchArgs(m model.Manifest, executable string, environ ...[]string) ([]string, error) {
	// Everything below reaches back into loomd after this process and its
	// version directory are gone: the observer hooks written to hooks.json, the
	// browser MCP server, the status line and the lead prompt. An upgrade's
	// pruning removes a managed version; the install link does not.
	executable = install.StablePath(executable)
	args := append([]string(nil), m.Profile.Args...)
	if m.Leader && m.Profile.Engine == "codex" {
		if err := m.CodexContext.Validate(); err != nil {
			return nil, err
		}
		args = codexContextArgs(args, m.CodexContext)
	}
	permission, skipDangerous, perm, err := launchPermissionArgs(m, environ...)
	if err != nil {
		return nil, err
	}
	args = append(args, permission...)
	lead := ""
	var kitLead *model.KitLead
	if m.Leader {
		var source string
		var err error
		lead, source, err = launchLeadPrompt(m, executable)
		if err != nil {
			return nil, err
		}
		kitLead = &model.KitLead{Source: source, Chars: utf8.RuneCountInString(lead)}
	}
	command := shellQuote(executable) + " hook"
	if m.Profile.Engine == "codex" {
		// Trust only the directory this launch was started in (and its
		// canonical alias), never the whole filesystem.
		args = append(args, codexTrustArgs(m.CWD)...)
		tools, kit, err := launchToolArgs("codex", executable, nil)
		if err != nil {
			return nil, err
		}
		cliContext, err := argoCLIContext(m, executable, kit)
		if err != nil {
			return nil, err
		}
		if err := writeKit(m, kit, perm, kitLead); err != nil {
			return nil, err
		}
		args = append(args, tools...)
		args, err = appendCodexInstructions(args, codexHome(m), joinPrompts(lead, portNote(m.CWD), strings.TrimSpace(argoToolContext(kit)+" "+cliContext)))
		if err != nil {
			return nil, err
		}
		if m.Resume {
			args = append(args, "resume", m.RootSessionID)
			return args, nil
		}
		if m.ForkSourceID != "" {
			args = append(args, "fork", m.ForkSourceID)
		}
		return args, nil
	}
	if m.Profile.Engine != "claude" {
		return nil, fmt.Errorf("unsupported engine %q", m.Profile.Engine)
	}
	args = append(args, fallbackArgs(m.Profile)...)
	dir, err := store.Dir(m.ID)
	if err != nil {
		return nil, err
	}
	plugin := filepath.Join(dir, "observer")
	for _, sub := range []string{".claude-plugin", "hooks"} {
		if err := os.MkdirAll(filepath.Join(plugin, sub), 0700); err != nil {
			return nil, err
		}
	}
	meta := []byte(`{"name":"argo-observer","version":"0.1.0","description":"Session-scoped Argo activity observer"}` + "\n")
	if err := os.WriteFile(filepath.Join(plugin, ".claude-plugin", "plugin.json"), meta, 0600); err != nil {
		return nil, err
	}
	hooks := map[string]any{}
	for _, name := range observedHooks {
		hooks[name] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 5}}}}
	}
	b, err := json.MarshalIndent(map[string]any{"hooks": hooks}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(plugin, "hooks", "hooks.json"), b, 0600); err != nil {
		return nil, err
	}
	// --mcp-config takes several values: the next argument must be a flag.
	env := map[string]string{"LOOM_RUN_ID": m.ID}
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		env["XDG_STATE_HOME"] = v
	}
	tools, kit, err := launchToolArgs("claude", executable, env)
	if err != nil {
		return nil, err
	}
	cliContext, err := argoCLIContext(m, executable, kit)
	if err != nil {
		return nil, err
	}
	if err := writeKit(m, kit, perm, kitLead); err != nil {
		return nil, err
	}
	args = append(args, tools...)
	if m.Resume && m.RootSessionID != "" {
		// Resume the existing native session; --session-id would create a new
		// one and is invalid together with --resume.
		args = append(args, "--resume", m.RootSessionID, "--plugin-dir", plugin)
	} else {
		args = append(args, "--session-id", m.RootSessionID, "--plugin-dir", plugin)
	}
	status, err := usage.LaunchArgs(m, executable, m.Profile.Command, skipDangerous, environ...)
	if err != nil {
		return nil, err
	}
	args = append(args, status...)
	args = appendClaudePrompt(args, joinPrompts(lead, portNote(m.CWD), strings.TrimSpace(argoToolContext(kit)+" "+cliContext)))
	if m.ForkSourceID != "" {
		args = append(args, "--resume", m.ForkSourceID, "--fork-session")
	}
	return args, nil
}

// Replace only explicitly set session keys in the local argv clone. Preserve
// every other token, including config values belonging to unrelated keys.
func codexContextArgs(args []string, context *model.CodexContext) []string {
	if context == nil {
		return args
	}
	values := map[string]*int64{
		"model_context_window":           context.WindowTokens,
		"model_auto_compact_token_limit": context.AutoCompactTokens,
	}
	out := make([]string, 0, len(args)+4)
	for i := 0; i < len(args); i++ {
		arg, value, separate := args[i], "", false
		switch {
		case (arg == "-c" || arg == "--config") && i+1 < len(args):
			value, separate = args[i+1], true
		case strings.HasPrefix(arg, "--config="):
			value = strings.TrimPrefix(arg, "--config=")
		case strings.HasPrefix(arg, "-c") && len(arg) > 2:
			value = strings.TrimPrefix(arg[2:], "=")
		}
		key, _, assigned := strings.Cut(value, "=")
		if assigned && values[strings.TrimSpace(key)] != nil {
			if separate {
				i++
			}
			continue
		}
		out = append(out, arg)
		// A separate config value is opaque, even when it starts with '-c'.
		if separate {
			i++
			out = append(out, args[i])
		}
	}
	for _, key := range []string{"model_context_window", "model_auto_compact_token_limit"} {
		if value := values[key]; value != nil {
			out = append(out, "-c", fmt.Sprintf("%s=%d", key, *value))
		}
	}
	return out
}

func ReceiveHook(input io.Reader) error {
	id := os.Getenv("LOOM_RUN_ID")
	if id == "" {
		return errors.New("LOOM_RUN_ID is missing")
	}
	m, err := store.Manifest(id)
	if err != nil {
		return err
	}
	if m.LaunchID != "" && os.Getenv("LOOM_LAUNCH_ID") != m.LaunchID {
		return nil // a late event of an earlier launch: dropped, not an error the CLI shows
	}
	dir, err := store.Dir(id)
	if err != nil {
		return err
	}
	// PostToolUse carries the tool's whole response (a large file or command
	// output), and it is registered for every tool so Loom can close the call
	// PreToolUse opened. Only the allowlisted fields below are kept.
	const maxHookInput = 16 << 20
	b, err := io.ReadAll(io.LimitReader(input, maxHookInput+1))
	if err != nil {
		return err
	}
	if len(b) > maxHookInput {
		return errors.New("hook payload exceeds 16 MiB")
	}
	var raw object
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("invalid native hook JSON: %w", err)
	}
	return store.WithRunLock(id, func() error { return recordHook(m, dir, raw) })
}

func recordHook(m model.Manifest, dir string, raw object) error {
	e := HookEvent{
		Received: time.Now().UTC(), Event: str(raw["hook_event_name"]),
		SessionID: str(raw["session_id"]), Transcript: str(raw["transcript_path"]),
		AgentID: str(raw["agent_id"]), AgentType: str(raw["agent_type"]), Tool: str(raw["tool_name"]),
		TaskID: str(raw["task_id"]), TaskSubject: str(raw["task_subject"]), TaskDescription: str(raw["task_description"]),
		NewCwd: str(raw["new_cwd"]), Reason: str(raw["reason"]), Trigger: str(raw["trigger"]),
		MCPServer: str(raw["mcp_server_name"]), TeammateName: str(raw["teammate_name"]), TeamName: str(raw["team_name"]),
	}
	e.ToolUseID = str(raw["tool_use_id"])
	if tasks, ok := raw["background_tasks"].([]any); ok {
		list := make([]HookBackgroundTask, 0, len(tasks))
		for _, task := range tasks {
			t := obj(task)
			list = append(list, HookBackgroundTask{ID: str(t["id"]), Type: str(t["type"]), Status: str(t["status"]), Description: model.Clip(model.OneLine(str(t["description"])), 100)})
		}
		e.Background = &list
	}
	if e.Tool == "TaskUpdate" || e.Tool == "TaskCreate" {
		in := obj(raw["tool_input"])
		e.TaskID = str(in["taskId"])
		e.TaskSubject = str(in["subject"])
		e.TaskOwner = str(in["owner"])
		e.TaskStatus = str(in["status"])
		if e.TaskID == "" {
			e.TaskID = str(nested(raw["tool_response"], "task", "id"))
		}
		if e.Tool == "TaskUpdate" {
			success, _ := obj(raw["tool_response"])["success"].(bool)
			if !success {
				e.TaskStatus = ""
			}
		}
	}
	switch e.Event {
	case "Notification":
		e.Message = model.Clip(model.OneLine(str(raw["message"])), 300)
		e.NotificationType = str(raw["notification_type"])
	case "PermissionRequest":
		text, risk := claudePermission(e.Tool, obj(raw["tool_input"]), str(raw["cwd"]))
		e.Message, e.Risk = model.Clip(model.OneLine(text), 300), risk
	case "PermissionDenied":
		e.Message = model.Clip(model.OneLine(firstNonEmpty(str(raw["reason"]), claudeToolActivity(e.Tool, obj(raw["tool_input"])))), 300)
	case "Elicitation":
		// An MCP server asks the user for input; this blocks the agent like a
		// question.
		e.Message = model.Clip(model.OneLine(str(raw["message"])), 300)
		if e.Message == "" && e.MCPServer != "" {
			e.Message = model.Clip(model.OneLine(e.MCPServer+" 请求输入"), 300)
		}
	case "PreToolUse":
		e.Activity = model.ClipMasked(model.OneLine(claudeToolActivity(e.Tool, obj(raw["tool_input"]))), 160)
		if e.Tool == "Bash" {
			expect, sleep := claudeBashWait(obj(raw["tool_input"]))
			e.Expect, e.Sleep = int(expect/time.Second), int(sleep/time.Second)
		}
		if e.Tool == "AskUserQuestion" {
			if ask := claudeAsk(obj(raw["tool_input"]), e.Received); ask != nil {
				e.Message, e.Options, e.OptionNotes, e.Multi, e.Preview, e.Questions = model.Clip(model.OneLine(ask.Text), 300), ask.Options, ask.OptionNotes, ask.Multi, ask.Preview, ask.Questions
				e.Items = ask.Items
			}
		}
	case "StopFailure":
		e.Error = model.Clip(model.OneLine(str(raw["error"])), 80)
		e.Message = model.Clip(model.OneLine(firstNonEmpty(str(raw["error_details"]), str(raw["last_assistant_message"]))), 300)
	case "SessionStart":
		if !sessionStartSources[str(raw["source"])] {
			return nil // compaction and unknown sources do not start a session
		}
		e.Source = str(raw["source"])
		if e.Source == "resume" {
			e.Recache = hookRecache(raw)
		}
	case "":
		return errors.New("hook_event_name is missing")
	case interruptedEvent:
		return errors.New("reserved hook event name")
	}
	if m.Profile.Engine == "claude" && e.SessionID != "" && e.AgentID == "" && e.SessionID != store.CurrentSession(m) {
		switch {
		case e.Event == "SessionStart" && rootSwitchSources[str(raw["source"])] && claudeTranscriptOf(e.SessionID, e.Transcript):
			// The running CLI moved to another session: it is the run's
			// session from now on. The write is under the run lock, so
			// no hook of the old session binds after it.
			if err := store.Write(m.ID, "binding.json", Binding{SessionID: e.SessionID, Transcript: e.Transcript}); err != nil {
				return err
			}
		case e.Event == "SessionEnd":
			return nil // the end of a session the run already left
		default:
			return errors.New("hook belongs to a different Claude session")
		}
	}
	if e.AgentID == "" && e.SessionID != "" && filepath.IsAbs(e.Transcript) {
		binding := Binding{SessionID: e.SessionID, Transcript: e.Transcript}
		if m.Profile.Engine != "codex" || codexRoot(e.Transcript, e.SessionID) {
			f, err := os.OpenFile(filepath.Join(dir, "binding.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err == nil {
				err = json.NewEncoder(f).Encode(binding)
				closeErr := f.Close()
				if err != nil {
					return err
				}
				if closeErr != nil {
					return closeErr
				}
			} else if !os.IsExist(err) {
				return err
			}
		}
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	return logrotate.Append(filepath.Join(dir, "events.jsonl"), line, HookEventsLog)
}

// HookEventsLog bounds a run's events.jsonl (api.md v1.22 #15); hookLog
// reads the rotated files too, so a rotation loses no state.
var HookEventsLog = logrotate.Options{}

// claudeTranscriptOf reports that path is session id's transcript under a
// Claude projects directory.
func claudeTranscriptOf(id, path string) bool {
	return filepath.IsAbs(path) && filepath.Base(path) == id+".jsonl" && filepath.Base(filepath.Dir(filepath.Dir(path))) == "projects"
}

func codexRoot(path, id string) bool {
	// SessionStart may arrive before the first transcript record is flushed.
	// A child has parent metadata when its record is available. The first root
	// hook owns binding.json via O_EXCL; descendants cannot replace it.
	p, err := readCodexMeta(path)
	return err == nil && str(p["id"]) == id && str(p["parent_thread_id"]) == "" && str(nested(p["source"], "subagent", "thread_spawn", "parent_thread_id")) == ""
}

// hookLog is the run's hook events read so far; each poll decodes only the
// events appended since the previous one.
type hookLog struct {
	file    jsonlFile
	events  []HookEvent
	rotated bool // the rotated files (events.jsonl.N … .1) were read
}

func (h *hookLog) read(path string) error {
	if h.file.path != path {
		*h = hookLog{file: jsonlFile{path: path}}
	}
	visit := func(o object) {
		var e HookEvent
		b, _ := json.Marshal(o)
		if json.Unmarshal(b, &e) == nil {
			h.events = append(h.events, e)
		}
	}
	h.readRotated(path, visit)
	err := h.file.read(nil, visit)
	if errors.Is(err, errTruncated) {
		// Rotated (or replaced): read the whole history again.
		*h = hookLog{file: jsonlFile{path: path}}
		h.readRotated(path, visit)
		err = h.file.read(nil, visit)
	}
	return err
}

// readRotated reads the older files of the log once, oldest first, before
// the current one.
func (h *hookLog) readRotated(path string, visit func(object)) {
	if h.rotated {
		return
	}
	h.rotated = true
	for _, name := range logrotate.Files(path, HookEventsLog) {
		if name != path {
			old := jsonlFile{path: name}
			old.read(nil, visit)
		}
	}
}

// readHooks applies the run's hook events to s; log keeps them between polls
// and may be nil to read the file afresh.
func readHooks(m model.Manifest, s *model.Snapshot, log ...*hookLog) {
	dir, err := store.Dir(m.ID)
	if err != nil {
		return
	}
	h := &hookLog{}
	if len(log) > 0 && log[0] != nil {
		h = log[0]
	}
	err = h.read(filepath.Join(dir, "events.jsonl"))
	// The latest hook of each agent: a question or permission request is
	// pending only while nothing newer happened to that agent.
	latest := map[string]time.Time{}
	for _, e := range h.events {
		if dialogEcho(e) {
			continue // the dialog an earlier event opened, not progress
		}
		if e.Received.After(latest[e.AgentID]) {
			latest[e.AgentID] = e.Received
		}
	}
	// planCalls: each agent's latest ExitPlanMode call. Its PermissionRequest
	// carries no tool_use_id (Claude 2.1.289); the PreToolUse right before it
	// does.
	planCalls := map[string]string{}
	current := store.CurrentSession(m)
	for _, e := range h.events {
		root := &s.Agents[0]
		target := root
		if e.AgentID != "" {
			target = agentByID(s, e.AgentID)
		}
		if target != nil {
			target.NoteHook(e.Received)
		}
		switch e.Event {
		case "UserPromptSubmit", "PreToolUse":
			if target == nil {
				continue
			}
			model.SetAgentStatus(target, model.Active, e.Received)
			if e.Event == "UserPromptSubmit" {
				target.SettleTools(e.Received) // a new prompt: the previous turn's calls are over
			} else if e.Tool != "" {
				if e.Tool == "ExitPlanMode" {
					planCalls[e.AgentID] = e.ToolUseID
				}
				target.OpenTool(model.ToolCall{ID: e.ToolUseID, Name: e.Tool, Activity: e.Activity, At: e.Received, Untimed: untimedTools[e.Tool],
					Expect: time.Duration(e.Expect) * time.Second, Sleep: time.Duration(e.Sleep) * time.Second})
			}
			if e.Event == "PreToolUse" && e.Tool == "AskUserQuestion" && e.Message != "" && pending(target, e, latest) && target.Ask == nil {
				target.Ask = &model.Ask{ID: e.ToolUseID, Kind: "question", Text: e.Message, Options: e.Options, OptionNotes: e.OptionNotes, Multi: e.Multi, Preview: e.Preview, Questions: e.Questions, Items: e.Items, At: e.Received}
			}
		case "PreCompact":
			if target != nil {
				target.Compacting = true
			}
		case "PostCompact":
			if target != nil {
				target.Compacting = false
			}
		case "SessionStart":
			// FT118-04: the lead's current session began with /clear.
			if e.AgentID == "" && e.Source == "clear" && e.SessionID != "" && e.SessionID == current {
				s.Cleared = e.Received
			}
			// FT149-03: the latest start of the lead's session decides: a
			// resume says what it re-caches, any other start brings nothing back.
			if e.AgentID == "" {
				root.Usage.Recache = nil
				if r := e.Recache; r != nil {
					root.Usage.Recache = &model.Recache{At: e.Received, Idle: r.Idle, Tokens: r.Tokens, Expired: r.Expired, USD: r.USD}
				}
			}
		case "CwdChanged":
			// The agent changed directory; later paths and links use the new one.
			if target != nil && e.NewCwd != "" && filepath.IsAbs(e.NewCwd) {
				target.Cwd = e.NewCwd
			}
		case "SessionEnd":
			// The native session ended: every unfinished member, the lead
			// included, is done. Unlike an interruption this is a clean end.
			for i := range s.Agents {
				a := &s.Agents[i]
				a.Compacting = false
				if a.Status.Ended() || a.Status == model.Done || a.StatusAt.After(e.Received) {
					continue
				}
				model.SetAgentStatus(a, model.Done, e.Received)
				if a.Ask != nil && !a.Ask.At.After(e.Received) {
					a.Ask = nil
				}
			}
		case "PostToolUse", "PostToolUseFailure":
			if target != nil {
				target.Note(e.Received)
				target.CloseTool(e.ToolUseID, e.Tool)
			}
		case "Stop":
			// A new turn passes through 运行中 (prompt or tool), so a failure
			// still current is this turn's: Stop must not hide it.
			if target != nil {
				target.Compacting = false
				if target.Status != model.Failed {
					model.SetAgentStatus(target, model.Done, e.Received)
				}
			}
		case "StopFailure":
			// The turn ended on an API error. Only model-service kinds that
			// may clear up on their own are 「上游出错」 and eligible for
			// automatic continuation; authentication, billing and request
			// errors need the user, so they are a plain error with the reason.
			if target != nil {
				target.Compacting = false
				model.SetAgentStatus(target, model.Failed, e.Received)
				if target.StatusAt.Equal(e.Received) {
					// The kind alone calls a 400 "unknown" and a quota
					// "rate_limit"; the message (Claude's last assistant
					// text, the same as the transcript's) tells them apart.
					applyFailure(target, classifyAPIError(e.Error, e.Message, e.Received, false))
				}
				// Claude's own text, the same as the transcript's error
				// entry (the 续跑 sentence quotes its first line, FT100-04);
				// the kind only when there is none. The state label says
				// 「上游出错」 already.
				text := firstNonEmpty(strings.TrimSpace(e.Message), e.Error, "Claude 回合出错")
				target.Entries = model.AddEntry(target.Entries, model.Entry{Time: e.Received, Role: "error", Text: text})
			}
		case "PermissionRequest", "Notification":
			// Claude Code sends idle_prompt after its prompt sat empty for a
			// while. A lead still 运行中 then with nothing newer, no open tool
			// and no question has no turn running: a prompt cancelled before
			// any reply, or a /compact. Its turn is over.
			if target == root && e.Event == "Notification" && e.NotificationType == "idle_prompt" {
				if target.Status == model.Active && len(target.Open) == 0 && target.Ask == nil && pending(target, e, latest) {
					model.SetAgentStatus(target, model.Done, e.Received)
				}
				continue
			}
			// A permission prompt blocks the agent until the user answers; any
			// later native record means it was answered. Claude shows its own
			// questions through the same dialog, so a pending question keeps
			// its text and options.
			if target == nil || e.Event == "Notification" && !waitsForUser(e) || e.Tool == "AskUserQuestion" {
				continue // Claude's own question dialog is the question
			}
			if !pending(target, e, latest) {
				continue
			}
			switch {
			case e.Event == "PermissionRequest" && (target.Ask == nil || target.Ask.Kind == "permission" && target.Ask.At.Before(e.Received)):
				target.Ask = &model.Ask{ID: e.ToolUseID, Kind: "permission", Text: e.Message, Risk: e.Risk, At: e.Received}
				if e.Tool == "ExitPlanMode" {
					target.Ask.Plan = planCalls[e.AgentID]
				}
			case e.Event == "Notification" && target.Ask == nil:
				// A permission notification follows its PermissionRequest
				// seconds later without saying what it is for; it only opens a
				// request no hook described (older Claude Code).
				target.Ask = &model.Ask{ID: e.ToolUseID, Kind: "permission", Text: notificationText(target, e.Message), At: e.Received}
			case target.Ask != nil && target.Ask.Kind == "question" && besideQuestion(e):
				// Another dialog queued in the same terminal (BG1-02).
				target.Permission = &model.Ask{ID: e.ToolUseID, Kind: "permission", Text: e.Message, Risk: e.Risk, At: e.Received}
			}
		case "Elicitation":
			// An MCP server asks the user for input: waiting, like a question.
			if target == nil || !pending(target, e, latest) {
				continue
			}
			text := e.Message
			if text == "" {
				text = "MCP 请求输入"
			}
			target.Ask = &model.Ask{Kind: "question", Text: text, At: e.Received}
		case interruptedEvent:
			// Evidence that nothing runs any more (the PTY exited or its
			// foreground went back to the shell): every unfinished member of
			// the run, the lead included, is done(interrupted).
			for i := range s.Agents {
				a := &s.Agents[i]
				a.Compacting = false
				if a.Status.Ended() || a.Status == model.Done || a.StatusAt.After(e.Received) {
					continue
				}
				model.SetAgentStatus(a, model.Done, e.Received)
				a.Interrupted = true
				if a.Ask != nil && !a.Ask.At.After(e.Received) {
					a.Ask = nil
				}
			}
		case "SubagentStart", "SubagentStop":
			if e.AgentID == "" {
				continue
			}
			a := target
			if a == nil && e.Event == "SubagentStop" {
				// Claude Code also stops internal side agents (prompt
				// suggestions, titles) that never started as team members.
				continue
			}
			if a == nil {
				s.Agents = append(s.Agents, model.Agent{ID: e.AgentID, ParentID: root.ID, Name: e.AgentType, Kind: e.AgentType})
				a = &s.Agents[len(s.Agents)-1]
			}
			a.NoteHook(e.Received)
			if e.Event == "SubagentStart" {
				model.SetAgentStatus(a, model.Active, e.Received)
			} else {
				// A member's turn stop; a parent's completed tool result
				// confirms completion of its assignment.
				model.SetAgentStatus(a, model.Done, e.Received)
			}
		}
	}
	// A call that started before its turn ended is over, whether a hook or
	// the transcript ended the turn (Esc gives no Stop hook).
	for i := range s.Agents {
		if a := &s.Agents[i]; a.Status != model.Active {
			a.SettleTools(a.StatusAt)
		}
	}
	if err != nil && !os.IsNotExist(err) {
		s.Warnings = append(s.Warnings, "观察事件："+err.Error())
	}
}

// pending reports that a question or permission request of hook e is still
// unanswered: nothing newer happened to the agent, natively or by hook.
func pending(a *model.Agent, e HookEvent, latest map[string]time.Time) bool {
	return !a.Seen.After(e.Received) && !latest[e.AgentID].After(e.Received)
}

// besideQuestion: a permission event that is not the waiting question's own
// dialog. Claude asks permission for AskUserQuestion itself (tool_name
// AskUserQuestion, then a plain permission_prompt); another tool's request or
// a worker's prompt in the lead terminal is a separate dialog (measured on
// Claude Code 2.1.289, BG1-02).
func besideQuestion(e HookEvent) bool {
	if e.Event == "PermissionRequest" {
		return e.Tool != "" && e.Tool != "AskUserQuestion"
	}
	return e.NotificationType == "worker_permission_prompt"
}

// dialogEcho reports a hook that shows a dialog an earlier hook already
// opened: a permission notification, or the permission request for Claude's
// own question. It does not make the earlier request answered.
func dialogEcho(e HookEvent) bool {
	return e.Event == "Notification" && waitsForUser(e) || e.Event == "PermissionRequest" && e.Tool == "AskUserQuestion"
}

// genericPermission is Claude Code's permission notification text, which
// names at most the tool.
var genericPermission = regexp.MustCompile(`^Claude needs your permission(?: to use (\S+))?$`)

// notificationText is a waiting notification in the user's words: Claude's
// generic permission text says what the agent's open call does instead.
func notificationText(a *model.Agent, message string) string {
	m := genericPermission.FindStringSubmatch(message)
	if m == nil {
		return message
	}
	if n := len(a.Open); n > 0 && a.Open[n-1].Activity != "" {
		return "等你批准：" + a.Open[n-1].Activity
	}
	if m[1] != "" {
		return "等你批准使用 " + m[1]
	}
	return "等你批准权限"
}

func waitsForUser(e HookEvent) bool {
	switch e.NotificationType {
	case "permission_prompt", "elicitation_dialog", "elicitation_url_dialog", "worker_permission_prompt":
		return true
	case "":
		return strings.Contains(strings.ToLower(e.Message), "permission")
	}
	return false
}

func agentByID(s *model.Snapshot, id string) *model.Agent {
	for i := range s.Agents {
		if s.Agents[i].ID == id {
			return &s.Agents[i]
		}
	}
	return nil
}
func taskByID(s *model.Snapshot, id string) *model.Task {
	for i := range s.Tasks {
		if s.Tasks[i].ID == id {
			return &s.Tasks[i]
		}
	}
	return nil
}

type cachedBinding struct {
	stamp   string
	binding Binding
}

var explicitBindingCache = struct {
	sync.Mutex
	byPath map[string]cachedBinding
}{byPath: map[string]cachedBinding{}}

func bindingReadCached(run string) (Binding, error) {
	dir, err := store.Dir(run)
	if err != nil {
		return Binding{}, err
	}
	path := filepath.Join(dir, "binding.json")
	info, statErr := os.Stat(path)
	if statErr != nil || !info.Mode().IsRegular() {
		explicitBindingCache.Lock()
		delete(explicitBindingCache.byPath, path)
		explicitBindingCache.Unlock()
		if errors.Is(statErr, os.ErrNotExist) {
			return Binding{}, statErr
		}
		var observed Binding
		return observed, store.Read(run, "binding.json", &observed)
	}
	stamp := taskFileStamp(info)
	explicitBindingCache.Lock()
	if ent, ok := explicitBindingCache.byPath[path]; ok && ent.stamp == stamp {
		explicitBindingCache.Unlock()
		return ent.binding, nil
	}
	delete(explicitBindingCache.byPath, path)
	explicitBindingCache.Unlock()

	var observed Binding
	err = store.Read(run, "binding.json", &observed)
	explicitBindingCache.Lock()
	if err == nil {
		if len(explicitBindingCache.byPath) >= 4096 {
			clear(explicitBindingCache.byPath)
		}
		explicitBindingCache.byPath[path] = cachedBinding{stamp: stamp, binding: observed}
	} else {
		delete(explicitBindingCache.byPath, path)
	}
	explicitBindingCache.Unlock()
	return observed, err
}

func bindingReadForTeam(id, name string, value any) error {
	if name == "binding.json" {
		if dst, ok := value.(*Binding); ok {
			b, err := bindingReadCached(id)
			if err != nil {
				return err
			}
			*dst = b
			return nil
		}
	}
	return store.Read(id, name, value)
}

// BindExplicit is the native session and transcript of a run. The observed
// binding wins over the launch manifest: it moves with /clear, /resume and
// /new, while the manifest keeps the session the run started with.
func BindExplicit(m model.Manifest) Binding {
	fallback := Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
	observed, err := bindingReadCached(m.ID)
	if err != nil || observed.SessionID == "" {
		return fallback
	}
	return observed
}

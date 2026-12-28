package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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
	"loom/internal/paths"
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
	// OptionPreviews: the multi-line preview for each option.
	OptionPreviews []string `json:"option_previews,omitempty"`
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
// hand off (a member's whole assignment, a question or plan approval waiting on
// the user); an open call of these is not a sign of a stuck tool.
var untimedTools = map[string]bool{"Agent": true, "Task": true, "AskUserQuestion": true, "ExitPlanMode": true, "Workflow": true}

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
	plugin, err := writeClaudeObserverPlugin(m.ID, executable)
	if err != nil {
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

func writeClaudeObserverPlugin(runID, executable string) (string, error) {
	dir, err := store.Dir(runID)
	if err != nil {
		return "", err
	}
	plugin := filepath.Join(dir, "observer")
	for _, sub := range []string{".claude-plugin", "hooks"} {
		if err := os.MkdirAll(filepath.Join(plugin, sub), 0700); err != nil {
			return "", err
		}
	}
	meta := []byte(`{"name":"argo-observer","version":"0.1.0","description":"Session-scoped Argo activity observer"}` + "\n")
	if err := os.WriteFile(filepath.Join(plugin, ".claude-plugin", "plugin.json"), meta, 0600); err != nil {
		return "", err
	}
	command := shellQuote(executable) + " hook"
	hooks := map[string]any{}
	for _, name := range observedHooks {
		hooks[name] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 5}}}}
	}
	b, err := json.Marshal(map[string]any{"hooks": hooks})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(plugin, "hooks", "hooks.json"), b, 0600); err != nil {
		return "", err
	}
	return plugin, nil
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

type hookBackgroundTaskWire struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	Description string `json:"description"`
}

// hookInputWire decodes only the allowlisted hook fields while leaving
// tool_input and tool_response as zero-copy raw slices so multi-MiB payloads
// (e.g. PostToolUse Read/Bash tool_response or PreToolUse Write content) are
// fast-skipped without allocating maps or strings.
type hookInputWire struct {
	Event            string        `json:"hook_event_name"`
	SessionID        string        `json:"session_id"`
	Transcript       string        `json:"transcript_path"`
	AgentID          string        `json:"agent_id"`
	AgentType        string        `json:"agent_type"`
	Tool             string        `json:"tool_name"`
	ToolUseID        string        `json:"tool_use_id"`
	TaskID           string        `json:"task_id"`
	TaskSubject      string        `json:"task_subject"`
	TaskDescription  string        `json:"task_description"`
	NewCwd           string        `json:"new_cwd"`
	Reason           string        `json:"reason"`
	Trigger          string        `json:"trigger"`
	MCPServer        string        `json:"mcp_server_name"`
	TeammateName     string        `json:"teammate_name"`
	TeamName         string        `json:"team_name"`
	Message          string        `json:"message"`
	NotificationType string        `json:"notification_type"`
	CWD              string        `json:"cwd"`
	Error            string        `json:"error"`
	ErrorDetails     string        `json:"error_details"`
	LastAssistant    string        `json:"last_assistant_message"`
	Source           string        `json:"source"`
	StopHookActive   bool          `json:"stop_hook_active"`
	BackgroundTasks  claudeRawJSON `json:"background_tasks"`
	ToolInput        claudeRawJSON `json:"tool_input"`
	ToolResponse     claudeRawJSON `json:"tool_response"`
	// SessionStart(resume) recache fields: kept raw so malformed values are
	// omitted individually without failing the whole wire decode.
	SecondsSinceLastResponse claudeRawJSON `json:"seconds_since_last_response"`
	ContextTokens            claudeRawJSON `json:"context_tokens"`
	PromptCacheLikelyExpired claudeRawJSON `json:"prompt_cache_likely_expired"`
	EstimatedCacheWriteUSD   claudeRawJSON `json:"estimated_cache_write_usd"`
}

func hookRecacheWire(w *hookInputWire) *HookRecache {
	var r HookRecache
	count := func(raw claudeRawJSON) (int, bool) {
		b := bytes.TrimSpace(raw)
		if len(b) == 0 {
			return 0, false
		}
		var n float64
		if json.Unmarshal(b, &n) != nil {
			return 0, false
		}
		return int(n), n >= 0 && n < 1e12
	}
	if n, ok := count(w.SecondsSinceLastResponse); ok {
		r.Idle = &n
	}
	if n, ok := count(w.ContextTokens); ok {
		r.Tokens = n
	}
	if b := bytes.TrimSpace(w.PromptCacheLikelyExpired); len(b) > 0 {
		var v bool
		if json.Unmarshal(b, &v) == nil {
			r.Expired = &v
		}
	}
	if b := bytes.TrimSpace(w.EstimatedCacheWriteUSD); len(b) > 0 {
		var f float64
		if json.Unmarshal(b, &f) == nil && f >= 0 {
			r.USD = &f
		}
	}
	if r == (HookRecache{}) {
		return nil
	}
	return &r
}

func decodeHookObject(raw claudeRawJSON) object {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] != '{' {
		return nil
	}
	var o object
	if json.Unmarshal(b, &o) != nil {
		return nil
	}
	return o
}

func hookToolActivityWire(name string, raw claudeRawJSON) string {
	b := bytes.TrimSpace(raw)
	isObj := len(b) > 0 && b[0] == '{'
	fallback := func() string {
		return claudeToolActivity(name, decodeHookObject(raw))
	}
	switch name {
	case "Bash":
		if !isObj {
			return describeCommand("")
		}
		var in struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return describeCommand(in.Command)
	case "Read":
		if !isObj {
			return "读 " + filepath.Base("")
		}
		var in struct {
			FilePath string `json:"file_path"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return "读 " + filepath.Base(in.FilePath)
	case "Edit", "MultiEdit", "Write":
		if !isObj {
			return "改 " + filepath.Base("")
		}
		var in struct {
			FilePath string `json:"file_path"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return "改 " + filepath.Base(in.FilePath)
	case "NotebookEdit":
		if !isObj {
			return "改 " + filepath.Base("")
		}
		var in struct {
			NotebookPath string `json:"notebook_path"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return "改 " + filepath.Base(in.NotebookPath)
	case "Grep":
		if !isObj {
			return "搜 "
		}
		var in struct {
			Pattern string `json:"pattern"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return "搜 " + in.Pattern
	case "Glob":
		if !isObj {
			return "找 "
		}
		var in struct {
			Pattern string `json:"pattern"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return "找 " + in.Pattern
	case "Agent", "Task":
		if !isObj {
			return "派出 子 Agent"
		}
		var in struct {
			Description  string `json:"description"`
			SubagentType string `json:"subagent_type"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return "派出 " + firstNonEmpty(in.Description, in.SubagentType, "子 Agent")
	case "WebFetch":
		if !isObj {
			return "读网页"
		}
		var in struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		if u, err := url.Parse(in.URL); err == nil && u.Host != "" {
			return "读网页 " + u.Host
		}
		return "读网页"
	case "WebSearch":
		if !isObj {
			return "搜索 "
		}
		var in struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return "搜索 " + in.Query
	case "TodoWrite", "TaskCreate", "TaskUpdate":
		return "更新任务"
	case "AskUserQuestion":
		return "向你提问"
	case "ExitPlanMode":
		return "提交计划"
	case "Skill":
		if !isObj {
			return "使用技能 "
		}
		var in struct {
			Skill string `json:"skill"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return "使用技能 " + in.Skill
	case "Workflow":
		return workflowActivity(decodeHookObject(raw))
	}
	if server, tool, ok := strings.Cut(strings.TrimPrefix(name, "mcp__"), "__"); ok && strings.HasPrefix(name, "mcp__") {
		return server + " · " + tool
	}
	return name
}

func hookBashPreToolWire(raw claudeRawJSON) (activity string, expect, sleep time.Duration) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] != '{' {
		return describeCommand(""), 0, 0
	}
	var in struct {
		Command         string        `json:"command"`
		Timeout         claudeRawJSON `json:"timeout"`
		RunInBackground claudeRawJSON `json:"run_in_background"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		o := decodeHookObject(raw)
		expect, sleep = claudeBashWait(o)
		return claudeToolActivity("Bash", o), expect, sleep
	}
	activity = describeCommand(in.Command)
	if bgRaw := bytes.TrimSpace(in.RunInBackground); len(bgRaw) > 0 {
		var bg bool
		if json.Unmarshal(bgRaw, &bg) == nil && bg {
			return activity, 0, 0
		}
	}
	var limit time.Duration
	if toRaw := bytes.TrimSpace(in.Timeout); len(toRaw) > 0 {
		if toRaw[0] == '"' {
			var s string
			if json.Unmarshal(toRaw, &s) == nil {
				if ms, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
					limit = time.Duration(ms) * time.Millisecond
				}
			}
		} else {
			var v float64
			if json.Unmarshal(toRaw, &v) == nil {
				limit = time.Duration(v) * time.Millisecond
			}
		}
	}
	w := waitOf(in.Command)
	return activity, max(limit, w.Declared, 0), w.Sleep
}

func hookPermissionWire(name string, raw claudeRawJSON, cwd string) (string, string) {
	b := bytes.TrimSpace(raw)
	isObj := len(b) > 0 && b[0] == '{'
	fallback := func() (string, string) {
		return claudePermission(name, decodeHookObject(raw), cwd)
	}
	switch name {
	case "Bash":
		if !isObj {
			return claudePermission(name, nil, cwd)
		}
		var in struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return claudePermission(name, object{"command": in.Command}, cwd)
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		if !isObj {
			return claudePermission(name, nil, cwd)
		}
		var in struct {
			FilePath     string `json:"file_path"`
			NotebookPath string `json:"notebook_path"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return claudePermission(name, object{"file_path": in.FilePath, "notebook_path": in.NotebookPath}, cwd)
	case "Read":
		if !isObj {
			return claudePermission(name, nil, cwd)
		}
		var in struct {
			FilePath string `json:"file_path"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return claudePermission(name, object{"file_path": in.FilePath}, cwd)
	case "WebFetch":
		if !isObj {
			return claudePermission(name, nil, cwd)
		}
		var in struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return claudePermission(name, object{"url": in.URL}, cwd)
	case "ExitPlanMode":
		if !isObj {
			return claudePermission(name, nil, cwd)
		}
		var in struct {
			Plan string `json:"plan"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fallback()
		}
		return claudePermission(name, object{"plan": in.Plan}, cwd)
	default:
		return hookToolActivityWire(name, raw), ""
	}
}

func ReceiveHook(input io.Reader) error {
	_, err := ReceiveHookForRun(os.Getenv("LOOM_RUN_ID"), os.Getenv("LOOM_LAUNCH_ID"), input)
	return err
}

// ReceiveHookForRun records a native hook payload for run id when launchID
// matches the run's current launch. accepted is false with err == nil when a
// stale launch event is silently dropped.
func ReceiveHookForRun(id, launchID string, input io.Reader) (bool, error) {
	if id == "" {
		return false, errors.New("LOOM_RUN_ID is missing")
	}
	m, err := store.Manifest(id)
	if err != nil {
		return false, err
	}
	if m.LaunchID != "" && launchID != m.LaunchID {
		return false, nil // a late event of an earlier launch: dropped, not an error the CLI shows
	}
	dir, err := store.Dir(id)
	if err != nil {
		return false, err
	}
	// PostToolUse carries the tool's whole response (a large file or command
	// output), and it is registered for every tool so Loom can close the call
	// PreToolUse opened. Only the allowlisted fields below are kept.
	const maxHookInput = 16 << 20
	b, err := io.ReadAll(io.LimitReader(input, maxHookInput+1))
	if err != nil {
		return false, err
	}
	if len(b) > maxHookInput {
		return false, errors.New("hook payload exceeds 16 MiB")
	}
	var w hookInputWire
	if err := json.Unmarshal(b, &w); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			var raw object
			if err := json.Unmarshal(b, &raw); err != nil {
				return false, fmt.Errorf("invalid native hook JSON: %w", err)
			}
			if err := store.WithRunLock(id, func() error { return recordHook(m, dir, raw) }); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, fmt.Errorf("invalid native hook JSON: %w", err)
	}
	if err := store.WithRunLock(id, func() error { return recordHookWire(m, dir, &w) }); err != nil {
		return false, err
	}
	return true, nil
}

// StopHookBlockReason checks whether an L0 Leader session attempting a native
// Claude Stop still has active non-blocked delegated child tasks or unacked
// direct L1 questions/blocked/result messages. It fires at most once per turn
// (`!stop_hook_active`) so the user or Leader is never trapped in a loop.
func StopHookBlockReason(runID string, payload []byte) (string, bool) {
	if runID == "" || len(payload) == 0 {
		return "", false
	}
	var w struct {
		Event          string `json:"hook_event_name"`
		AgentID        string `json:"agent_id"`
		StopHookActive bool   `json:"stop_hook_active"`
	}
	if json.Unmarshal(payload, &w) != nil || w.Event != "Stop" || w.AgentID != "" || w.StopHookActive {
		return "", false
	}
	m, err := store.ManifestReadOnly(runID)
	if err != nil || !m.Leader {
		return "", false
	}
	runs, err := TeamRuns(runID)
	if err != nil || len(runs) == 0 {
		return "", false
	}
	tasks, _, err := scanTaskRecords(true, taskScanLenient)
	if err != nil || len(tasks) == 0 {
		return "", false
	}
	now := time.Now()
	byID := make(map[string]TaskMeta, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	// Propagate transitive --after blocks to fixed point so un-drained blocked
	// dependency chains never falsely block L0 Stop.
	for pass := 0; pass < 8; pass++ {
		changed := false
		for id, t := range byID {
			if t.Status != TaskQueued || t.BlockedReason != "" || len(t.After) == 0 {
				continue
			}
			if _, blocked := afterState(t, byID); blocked != "" {
				t.BlockedReason = blocked
				t.Outcome = OutcomeBlocked
				byID[id] = t
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	latest := LatestTaskRounds(tasks)
	var activeL1IDs []string
	var activeDeepIDs []string
	var unreadIDs []string
	for _, raw := range tasks {
		t := byID[raw.ID]
		if !runs[t.Run] || t.ParentTaskID == nil {
			continue
		}
		if t.StopRequested {
			continue
		}
		isActive := taskActive(t, now) || (t.Status == TaskQueued && t.BlockedReason == "")
		if isActive {
			if *t.ParentTaskID == "" {
				activeL1IDs = append(activeL1IDs, t.ID)
			} else {
				activeDeepIDs = append(activeDeepIDs, t.ID)
			}
			continue
		}
		if *t.ParentTaskID != "" {
			continue
		}
		if t.Status == TaskCancelled || t.Status == TaskFailed || t.Status == TaskCrashed {
			continue
		}
		if cur := latest[FamilyID(t)]; cur == nil || cur.ID != t.ID {
			continue
		}
		if t.ProtocolVersion == TaskProtocolVersion && t.Coordination != nil {
			for _, msg := range t.Coordination.Messages {
				if msg.Seq > t.Coordination.AckedThrough && (msg.Kind == "question" || msg.Kind == "blocked" || msg.Kind == "result") {
					unreadIDs = append(unreadIDs, t.ID)
					break
				}
			}
		}
	}
	sort.Strings(activeL1IDs)
	sort.Strings(activeDeepIDs)
	sort.Strings(unreadIDs)
	clipIDs := func(ids []string) string {
		if len(ids) <= 5 {
			return strings.Join(ids, "、")
		}
		return fmt.Sprintf("%s 等 %d 个", strings.Join(ids[:5], "、"), len(ids))
	}
	var parts []string
	if len(activeL1IDs) > 0 {
		parts = append(parts, fmt.Sprintf("仍有运行中的直属下级任务（%s），请执行 argo task wait --children --any --timeout 540 收割或 argo task stop 停止", clipIDs(activeL1IDs)))
	} else if len(activeDeepIDs) > 0 {
		parts = append(parts, fmt.Sprintf("仍有运行中的下级任务（%s），请执行 argo task wait --active --run %s --any --timeout 540 收割或 argo task stop 停止", clipIDs(activeDeepIDs), runID))
	}
	if len(unreadIDs) > 0 {
		parts = append(parts, fmt.Sprintf("仍有未确认的直属 L1 汇报/提问（%s），请用 argo task inbox --children 查看并 ack/answer", clipIDs(unreadIDs)))
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "；"), true
}

func recordHookWire(m model.Manifest, dir string, w *hookInputWire) error {
	e := HookEvent{
		Received: time.Now().UTC(), Event: w.Event,
		SessionID: w.SessionID, Transcript: w.Transcript,
		AgentID: w.AgentID, AgentType: w.AgentType, Tool: w.Tool,
		TaskID: w.TaskID, TaskSubject: w.TaskSubject, TaskDescription: w.TaskDescription,
		NewCwd: w.NewCwd, Reason: w.Reason, Trigger: w.Trigger,
		MCPServer: w.MCPServer, TeammateName: w.TeammateName, TeamName: w.TeamName,
		ToolUseID: w.ToolUseID,
	}
	if bg := bytes.TrimSpace(w.BackgroundTasks); len(bg) > 0 && bg[0] == '[' {
		var tasks []hookBackgroundTaskWire
		if err := json.Unmarshal(bg, &tasks); err == nil {
			list := make([]HookBackgroundTask, 0, len(tasks))
			for _, t := range tasks {
				list = append(list, HookBackgroundTask{ID: t.ID, Type: t.Type, Status: t.Status, Description: model.Clip(model.OneLine(t.Description), 100)})
			}
			e.Background = &list
		} else {
			var anyTasks []any
			if json.Unmarshal(bg, &anyTasks) == nil {
				list := make([]HookBackgroundTask, 0, len(anyTasks))
				for _, task := range anyTasks {
					t := obj(task)
					list = append(list, HookBackgroundTask{ID: str(t["id"]), Type: str(t["type"]), Status: str(t["status"]), Description: model.Clip(model.OneLine(str(t["description"])), 100)})
				}
				e.Background = &list
			}
		}
	}
	if e.Tool == "TaskUpdate" || e.Tool == "TaskCreate" {
		if rawIn := bytes.TrimSpace(w.ToolInput); len(rawIn) > 0 && rawIn[0] == '{' {
			var in struct {
				TaskID  string `json:"taskId"`
				Subject string `json:"subject"`
				Owner   string `json:"owner"`
				Status  string `json:"status"`
			}
			if json.Unmarshal(rawIn, &in) == nil {
				e.TaskID, e.TaskSubject, e.TaskOwner, e.TaskStatus = in.TaskID, in.Subject, in.Owner, in.Status
			} else {
				o := decodeHookObject(rawIn)
				e.TaskID, e.TaskSubject, e.TaskOwner, e.TaskStatus = str(o["taskId"]), str(o["subject"]), str(o["owner"]), str(o["status"])
			}
		} else {
			e.TaskID, e.TaskSubject, e.TaskOwner, e.TaskStatus = "", "", "", ""
		}
		var respObj object
		getResp := func() object {
			if respObj == nil {
				respObj = decodeHookObject(w.ToolResponse)
			}
			return respObj
		}
		if rawResp := bytes.TrimSpace(w.ToolResponse); len(rawResp) > 0 && rawResp[0] == '{' {
			var resp struct {
				Success claudeRawJSON `json:"success"`
				Task    claudeRawJSON `json:"task"`
			}
			if json.Unmarshal(rawResp, &resp) == nil {
				if e.TaskID == "" {
					if taskRaw := bytes.TrimSpace(resp.Task); len(taskRaw) > 0 && taskRaw[0] == '{' {
						var tk struct {
							ID string `json:"id"`
						}
						if json.Unmarshal(taskRaw, &tk) == nil {
							e.TaskID = tk.ID
						} else {
							e.TaskID = str(nested(getResp(), "task", "id"))
						}
					}
				}
				if e.Tool == "TaskUpdate" {
					var success bool
					if sRaw := bytes.TrimSpace(resp.Success); len(sRaw) > 0 {
						_ = json.Unmarshal(sRaw, &success)
					}
					if !success {
						e.TaskStatus = ""
					}
				}
			} else {
				if e.TaskID == "" {
					e.TaskID = str(nested(getResp(), "task", "id"))
				}
				if e.Tool == "TaskUpdate" {
					success, _ := getResp()["success"].(bool)
					if !success {
						e.TaskStatus = ""
					}
				}
			}
		} else if e.Tool == "TaskUpdate" {
			e.TaskStatus = ""
		}
	}
	switch e.Event {
	case "Notification":
		e.Message = model.Clip(model.OneLine(w.Message), 300)
		e.NotificationType = w.NotificationType
	case "PermissionRequest":
		text, risk := hookPermissionWire(e.Tool, w.ToolInput, w.CWD)
		e.Message, e.Risk = model.Clip(model.OneLine(text), 300), risk
	case "PermissionDenied":
		msg := w.Reason
		if msg == "" {
			msg = hookToolActivityWire(e.Tool, w.ToolInput)
		}
		e.Message = model.Clip(model.OneLine(msg), 300)
	case "Elicitation":
		// An MCP server asks the user for input; this blocks the agent like a
		// question.
		e.Message = model.Clip(model.OneLine(w.Message), 300)
		if e.Message == "" && e.MCPServer != "" {
			e.Message = model.Clip(model.OneLine(e.MCPServer+" 请求输入"), 300)
		}
	case "PreToolUse":
		if e.Tool == "Bash" {
			act, expect, sleep := hookBashPreToolWire(w.ToolInput)
			e.Activity = model.ClipMasked(model.OneLine(act), 160)
			e.Expect, e.Sleep = int(expect/time.Second), int(sleep/time.Second)
		} else {
			e.Activity = model.ClipMasked(model.OneLine(hookToolActivityWire(e.Tool, w.ToolInput)), 160)
		}
		if e.Tool == "AskUserQuestion" {
			if ask := claudeAsk(decodeHookObject(w.ToolInput), e.Received); ask != nil {
				previews := ask.OptionPreviews
				if len(ask.Items) > 0 {
					previews = nil
				}
				e.Message, e.Options, e.OptionNotes, e.OptionPreviews, e.Multi, e.Preview, e.Questions = model.Clip(model.OneLine(ask.Text), 300), ask.Options, ask.OptionNotes, previews, ask.Multi, ask.Preview, ask.Questions
				e.Items = ask.Items
			}
		}
	case "StopFailure":
		e.Error = model.Clip(model.OneLine(w.Error), 80)
		e.Message = model.Clip(model.OneLine(firstNonEmpty(w.ErrorDetails, w.LastAssistant)), 300)
	case "SessionStart":
		if w.Source == "compact" {
			if _, err := os.Stat(filepath.Join(dir, "events.jsonl")); err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			e.Event = "PostCompact"
			e.Transcript = "" // never create binding.json from a compact SessionStart
			break
		}
		if !sessionStartSources[w.Source] {
			return nil // unknown sources do not start a session
		}
		e.Source = w.Source
		if e.Source == "resume" {
			e.Recache = hookRecacheWire(w)
		}
	case "":
		return errors.New("hook_event_name is missing")
	case interruptedEvent:
		return errors.New("reserved hook event name")
	}
	return persistHookEvent(m, dir, e, w.Source)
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
				previews := ask.OptionPreviews
				if len(ask.Items) > 0 {
					previews = nil
				}
				e.Message, e.Options, e.OptionNotes, e.OptionPreviews, e.Multi, e.Preview, e.Questions = model.Clip(model.OneLine(ask.Text), 300), ask.Options, ask.OptionNotes, previews, ask.Multi, ask.Preview, ask.Questions
				e.Items = ask.Items
			}
		}
	case "StopFailure":
		e.Error = model.Clip(model.OneLine(str(raw["error"])), 80)
		e.Message = model.Clip(model.OneLine(firstNonEmpty(str(raw["error_details"]), str(raw["last_assistant_message"]))), 300)
	case "SessionStart":
		src := str(raw["source"])
		if src == "compact" {
			if _, err := os.Stat(filepath.Join(dir, "events.jsonl")); err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			e.Event = "PostCompact"
			e.Transcript = "" // never create binding.json from a compact SessionStart
			break
		}
		if !sessionStartSources[src] {
			return nil // unknown sources do not start a session
		}
		e.Source = src
		if e.Source == "resume" {
			e.Recache = hookRecache(raw)
		}
	case "":
		return errors.New("hook_event_name is missing")
	case interruptedEvent:
		return errors.New("reserved hook event name")
	}
	return persistHookEvent(m, dir, e, str(raw["source"]))
}

func persistHookEvent(m model.Manifest, dir string, e HookEvent, source string) error {
	current := store.CurrentSession(m)
	if m.Profile.Engine == "claude" && e.SessionID != "" && e.AgentID == "" && e.SessionID != current {
		switch {
		case e.Event == "SessionStart" && (rootSwitchSources[source] || (m.InPlace && current == "" && sessionStartSources[source])) && claudeTranscriptOf(e.SessionID, e.Transcript):
			// The running CLI moved to another session (or an unbound in-place run
			// reported its initial SessionStart): it is the run's session from now
			// on. The write is under the run lock, so no hook of another session
			// binds after it.
			tx := claudeTranscript(m, Binding{SessionID: e.SessionID, Transcript: e.Transcript})
			if err := store.Write(m.ID, "binding.json", Binding{SessionID: e.SessionID, Transcript: tx}); err != nil {
				return err
			}
		case e.Event == "SessionEnd":
			return nil // the end of a session the run already left
		default:
			return errors.New("hook belongs to a different Claude session")
		}
	}
	if e.AgentID == "" && e.SessionID != "" && filepath.IsAbs(e.Transcript) {
		tx := e.Transcript
		if m.Profile.Engine == "claude" && claudeTranscriptOf(e.SessionID, tx) {
			tx = claudeTranscript(m, Binding{SessionID: e.SessionID, Transcript: tx})
		}
		binding := Binding{SessionID: e.SessionID, Transcript: tx}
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
	meta, ok := readCodexRoot(path)
	return ok && meta.ID == id
}

// hookActiveMarker is an in-memory compacted replay event representing a folded
// Active status transition (never persisted to events.jsonl).
const hookActiveMarker = "loom:_active_at"

type hookAgentFold struct {
	subagentStarted    bool
	subagentType       string
	earliestActive     time.Time
	latestHookSeen     time.Time
	latestToolSeen     time.Time
	latestCwd          string
	compactingSet      bool
	compacting         bool
	compactingAt       time.Time
	latestPlanCallSet  bool
	latestPlanCall     string
	latestSettleTools  time.Time
	closedCalls        map[string]struct{}
	latestAskToolClose time.Time
	failureEntries     []model.Entry
}

func (f *hookAgentFold) noteHook(at time.Time) {
	if at.After(f.latestHookSeen) {
		f.latestHookSeen = at
	}
}

func (f *hookAgentFold) noteActive(at time.Time) {
	if !at.IsZero() && (f.earliestActive.IsZero() || at.Before(f.earliestActive)) {
		f.earliestActive = at
	}
}

func (f *hookAgentFold) noteToolSeen(at time.Time) {
	if at.After(f.latestToolSeen) {
		f.latestToolSeen = at
	}
}

func (f *hookAgentFold) noteSettleTools(at time.Time) {
	if at.After(f.latestSettleTools) {
		f.latestSettleTools = at
	}
}

func (f *hookAgentFold) closeCall(id, tool string, at time.Time) {
	if id != "" {
		if f.closedCalls == nil {
			f.closedCalls = map[string]struct{}{}
		}
		f.closedCalls[id] = struct{}{}
	} else if tool == "AskUserQuestion" && at.After(f.latestAskToolClose) {
		f.latestAskToolClose = at
	}
}

func (f *hookAgentFold) addFailureEntry(e HookEvent) {
	text := firstNonEmpty(strings.TrimSpace(e.Message), e.Error, "Claude 回合出错")
	f.failureEntries = model.AddEntry(f.failureEntries, model.Entry{Time: e.Received, Role: "error", Text: text})
}

func cloneRecache(r *HookRecache, at time.Time) *model.Recache {
	if r == nil {
		return nil
	}
	return &model.Recache{At: at, Idle: r.Idle, Tokens: r.Tokens, Expired: r.Expired, USD: r.USD}
}

// hookSegment holds compacted fold state and uncompacted tail events between
// SessionEnd / loom:interrupted barriers so replay preserves strict chronology.
type hookSegment struct {
	fold         map[string]*hookAgentFold
	foldOrder    []string
	clearedAt    map[string]time.Time
	hasLeadStart bool
	leadRecache  *model.Recache
	tail         []HookEvent
}

// hookLog is the run's hook events read so far; each poll decodes only the
// events appended since the previous one.
type hookLog struct {
	file    jsonlFile
	events  []HookEvent
	rotated bool // the rotated files (events.jsonl.N … .1) were read

	// Incremental O(1) summaries updated as events append (reset on truncation).
	latestProgress    map[string]time.Time
	ownSessions       map[string]bool
	latestStop        HookEvent
	hasLatestStop     bool
	latestEnd         time.Time
	latestIdlePrompt  time.Time
	lastNonLoomHookAt time.Time

	// Compacted replay state: O(S + A + active_tail) per poll with exact equivalence
	// to replaying h.events. Each SessionEnd/interruptedEvent seals the current
	// segment into sealed so post-barrier folds never run before pre-barrier tails.
	// Falls back to h.events if out-of-order timestamps arrive.
	lastReceived    time.Time
	replayUnordered bool
	compactOnly     bool // omit raw h.events slice while timestamps remain ordered
	unorderedLoaded bool // full h.events history reloaded after first out-of-order timestamp
	sealed          []hookSegment
	sealedSubagents map[string]bool
	hookSegment
}

func (h *hookLog) reset(path string) {
	*h = hookLog{
		file:        jsonlFile{path: path},
		compactOnly: h.compactOnly,
	}
}

func (h *hookLog) agentFold(key string) *hookAgentFold {
	if h.fold == nil {
		h.fold = map[string]*hookAgentFold{}
	}
	f := h.fold[key]
	if f == nil {
		f = &hookAgentFold{}
		h.fold[key] = f
		h.foldOrder = append(h.foldOrder, key)
	}
	return f
}

func (h *hookLog) latestStopEvent() *HookEvent {
	if !h.hasLatestStop {
		return nil
	}
	cp := h.latestStop
	return &cp
}

func isHookNoOp(e HookEvent) bool {
	switch e.Event {
	case "UserPromptSubmit", "PreToolUse", "PreCompact", "PostCompact",
		"SessionStart", "CwdChanged", "SessionEnd",
		"PostToolUse", "PostToolUseFailure", "PermissionDenied",
		"Stop", "StopFailure", "Elicitation", interruptedEvent:
		return false
	case "Notification":
		return e.NotificationType != "idle_prompt" && !waitsForUser(e)
	case "PermissionRequest":
		return e.Tool == "AskUserQuestion"
	case "SubagentStart", "SubagentStop":
		return e.AgentID == ""
	default:
		return true
	}
}

func isHookAskProducer(e HookEvent) bool {
	switch e.Event {
	case "PermissionRequest", "Notification", "Elicitation":
		return true
	case "PreToolUse":
		return e.Tool == "AskUserQuestion"
	}
	return false
}

func isHookStatusBarrier(e HookEvent) bool {
	switch e.Event {
	case "Stop", "StopFailure", "SessionEnd", interruptedEvent, "SubagentStop", "UserPromptSubmit", "SessionStart":
		return true
	case "Notification":
		return e.NotificationType == "idle_prompt"
	}
	return false
}

func isHookActiveEvent(e HookEvent) bool {
	switch e.Event {
	case "UserPromptSubmit", "PreToolUse", hookActiveMarker, "SubagentStart":
		return true
	}
	return false
}

func clearsCompactingSessionStart(source string) bool {
	switch source {
	case "compact", "clear", "startup", "resume", "fork":
		return true
	}
	return false
}

func (h *hookLog) foldOneEvent(f *hookAgentFold, e HookEvent) {
	f.noteHook(e.Received)
	switch e.Event {
	case "UserPromptSubmit", "PreToolUse", hookActiveMarker, "SubagentStart":
		f.noteActive(e.Received)
		if e.Event == "UserPromptSubmit" {
			f.noteSettleTools(e.Received)
		}
		if e.Event == "PreToolUse" {
			f.compactingSet = true
			f.compacting = false
			f.compactingAt = time.Time{}
			if e.Tool == "ExitPlanMode" {
				f.latestPlanCallSet = true
				f.latestPlanCall = e.ToolUseID
			}
		}
	case "PostToolUse", "PostToolUseFailure", "PermissionDenied":
		f.noteToolSeen(e.Received)
		f.closeCall(e.ToolUseID, e.Tool, e.Received)
		f.compactingSet = true
		f.compacting = false
		f.compactingAt = time.Time{}
	case "PreCompact":
		f.compactingSet = true
		f.compacting = true
		f.compactingAt = e.Received
	case "PostCompact", "Stop", "SubagentStop":
		f.compactingSet = true
		f.compacting = false
		f.compactingAt = time.Time{}
	case "StopFailure":
		f.compactingSet = true
		f.compacting = false
		f.compactingAt = time.Time{}
		f.addFailureEntry(e)
	case "CwdChanged":
		if e.NewCwd != "" && filepath.IsAbs(e.NewCwd) {
			f.latestCwd = e.NewCwd
		}
	case "SessionStart":
		if clearsCompactingSessionStart(e.Source) {
			f.compactingSet = true
			f.compacting = false
			f.compactingAt = time.Time{}
		}
		if e.AgentID == "" {
			if e.Source == "clear" && e.SessionID != "" {
				if h.clearedAt == nil {
					h.clearedAt = map[string]time.Time{}
				}
				h.clearedAt[e.SessionID] = e.Received
			}
			h.hasLeadStart = true
			h.leadRecache = cloneRecache(e.Recache, e.Received)
		}
	}
}

func (h *hookLog) dropEarlierActiveMarkers(key string, end int) int {
	// Drop earlier hookActiveMarker events for key in h.tail[:end] if no
	// status barrier or ask producer for key occurred after them before end.
	for i := end - 1; i >= 0; i-- {
		ev := h.tail[i]
		if ev.AgentID != key {
			continue
		}
		if isHookStatusBarrier(ev) || isHookAskProducer(ev) {
			break
		}
		if ev.Event == hookActiveMarker {
			h.agentFold(key).noteActive(ev.Received)
			h.agentFold(key).noteHook(ev.Received)
			oldLen := len(h.tail)
			h.tail = append(h.tail[:i], h.tail[i+1:]...)
			clear(h.tail[oldLen-1 : oldLen])
			end--
		}
	}
	return end
}

func (h *hookLog) appendEvent(e HookEvent) {
	if !h.compactOnly || h.replayUnordered {
		h.events = append(h.events, e)
	}
	if !nonProgressHook(e) {
		if h.latestProgress == nil {
			h.latestProgress = map[string]time.Time{}
		}
		if e.Received.After(h.latestProgress[e.AgentID]) {
			h.latestProgress[e.AgentID] = e.Received
		}
	}
	if e.AgentID == "" && e.SessionID != "" {
		if h.ownSessions == nil {
			h.ownSessions = map[string]bool{}
		}
		h.ownSessions[e.SessionID] = true
	}
	if e.Event == "Stop" && e.AgentID == "" && e.Background != nil && (!h.hasLatestStop || !e.Received.Before(h.latestStop.Received)) {
		h.latestStop = e
		h.hasLatestStop = true
	}
	if (e.Event == "SessionEnd" || e.Event == interruptedEvent) && e.Received.After(h.latestEnd) {
		h.latestEnd = e.Received
	}
	if e.AgentID == "" && e.Event == "Notification" && e.NotificationType == "idle_prompt" && e.Received.After(h.latestIdlePrompt) {
		h.latestIdlePrompt = e.Received
	}
	if !strings.HasPrefix(e.Event, "loom:") {
		h.lastNonLoomHookAt = e.Received
	}
	if !h.lastReceived.IsZero() && e.Received.Before(h.lastReceived) {
		h.replayUnordered = true
		return
	}
	if e.Received.After(h.lastReceived) {
		h.lastReceived = e.Received
	}
	if h.replayUnordered {
		return
	}
	h.appendCompact(e)
}

func (h *hookLog) hasTailWorkerPerm() bool {
	for _, ev := range h.tail {
		if ev.Event == "Notification" && ev.NotificationType == "worker_permission_prompt" {
			return true
		}
	}
	return false
}

func (h *hookLog) appendCompact(e HookEvent) {
	k := e.AgentID
	ready := k == "" || h.sealedSubagents[k] || (h.fold[k] != nil && h.fold[k].subagentStarted)

	if isHookNoOp(e) {
		if ready {
			h.agentFold(k).noteHook(e.Received)
			return
		}
		h.tail = append(h.tail, e)
		return
	}

	switch e.Event {
	case "SessionEnd", interruptedEvent:
		h.tail = append(h.tail, e)
		for key, f := range h.fold {
			if key != "" && f.subagentStarted {
				if h.sealedSubagents == nil {
					h.sealedSubagents = map[string]bool{}
				}
				h.sealedSubagents[key] = true
			}
		}
		for _, ev := range h.tail {
			if ev.Event == "SubagentStart" && ev.AgentID != "" {
				if h.sealedSubagents == nil {
					h.sealedSubagents = map[string]bool{}
				}
				h.sealedSubagents[ev.AgentID] = true
			}
		}
		h.sealed = append(h.sealed, h.hookSegment)
		h.hookSegment = hookSegment{}
		return

	case "CwdChanged":
		if ready {
			f := h.agentFold(k)
			f.noteHook(e.Received)
			if e.NewCwd != "" && filepath.IsAbs(e.NewCwd) {
				f.latestCwd = e.NewCwd
			}
			return
		}

	case "SubagentStart":
		if k != "" && !ready {
			seenEarlier := false
			for _, ev := range h.tail {
				if ev.AgentID == k {
					seenEarlier = true
					break
				}
			}
			if !seenEarlier {
				f := h.agentFold(k)
				f.subagentStarted = true
				f.subagentType = e.AgentType
				f.noteHook(e.Received)
				f.noteActive(e.Received)
				h.tail = append(h.tail, HookEvent{Event: hookActiveMarker, AgentID: k, Received: e.Received})
				return
			}
		}

	case "UserPromptSubmit":
		if ready && (k == "" || !h.hasTailWorkerPerm()) {
			f := h.agentFold(k)
			out := h.tail[:0]
			for i := 0; i < len(h.tail); i++ {
				ev := h.tail[i]
				if ev.AgentID != k {
					out = append(out, ev)
					continue
				}
				h.foldOneEvent(f, ev)
			}
			oldLen := len(h.tail)
			h.tail = append(out, e)
			if len(h.tail) < oldLen {
				clear(h.tail[len(h.tail):oldLen])
			}
			if len(f.closedCalls) > 4096 {
				clear(f.closedCalls)
			}
			return
		}

	case "PreToolUse":
		if ready {
			if e.Tool != "AskUserQuestion" {
				h.dropEarlierActiveMarkers(k, len(h.tail))
			}
			h.tail = append(h.tail, e)
			return
		}

	case "PostToolUse", "PostToolUseFailure", "PermissionDenied":
		if ready && e.ToolUseID != "" {
			preIdx := -1
			openCount := 0
			hasAsk := false
			hasPreCompact := false
			hasBarrierAfter := false
			hasActiveAfter := false
			sawExitPlan := false
			hasEarlierExitPlan := false
			for i := 0; i < len(h.tail); i++ {
				ev := h.tail[i]
				if ev.AgentID != k {
					continue
				}
				if isHookAskProducer(ev) {
					hasAsk = true
				}
				if ev.Event == "PreCompact" {
					hasPreCompact = true
				}
				if ev.Event == "PreToolUse" {
					openCount++
					if ev.ToolUseID == e.ToolUseID {
						preIdx = i
						hasBarrierAfter = false
						hasActiveAfter = false
						hasEarlierExitPlan = sawExitPlan
					} else if preIdx >= 0 {
						hasActiveAfter = true
					}
					if ev.Tool == "ExitPlanMode" {
						sawExitPlan = true
					}
				} else if preIdx >= 0 {
					if isHookStatusBarrier(ev) {
						hasBarrierAfter = true
					}
					if isHookActiveEvent(ev) {
						hasActiveAfter = true
					}
				}
			}
			if preIdx >= 0 && openCount < 32 && !hasAsk && !hasPreCompact && !hasBarrierAfter && h.tail[preIdx].Tool != "AskUserQuestion" && (h.tail[preIdx].Tool != "ExitPlanMode" || !hasEarlierExitPlan) {
				pre := h.tail[preIdx]
				f := h.agentFold(k)
				f.noteActive(pre.Received)
				f.noteHook(e.Received)
				f.noteToolSeen(e.Received)
				f.closeCall(e.ToolUseID, pre.Tool, e.Received)
				f.compactingSet = true
				f.compacting = false
				f.compactingAt = time.Time{}
				if len(f.closedCalls) > 4096 {
					clear(f.closedCalls)
				}
				if pre.Tool == "ExitPlanMode" {
					f.latestPlanCallSet = true
					f.latestPlanCall = pre.ToolUseID
				}
				if hasActiveAfter {
					oldLen := len(h.tail)
					h.tail = append(h.tail[:preIdx], h.tail[preIdx+1:]...)
					clear(h.tail[oldLen-1 : oldLen])
				} else {
					h.tail[preIdx] = HookEvent{Event: hookActiveMarker, AgentID: k, Received: pre.Received}
					h.dropEarlierActiveMarkers(k, preIdx)
				}
				return
			}
		}

	case "Stop", "SubagentStop":
		if ready && (k == "" || !h.hasTailWorkerPerm()) {
			lastActIdx := -1
			hasFailureAfterAct := false
			for i := 0; i < len(h.tail); i++ {
				ev := h.tail[i]
				if ev.AgentID != k {
					continue
				}
				if isHookActiveEvent(ev) {
					lastActIdx = i
					hasFailureAfterAct = false
				} else if ev.Event == "StopFailure" {
					hasFailureAfterAct = true
				}
			}
			foldEnd := -1
			if lastActIdx >= 0 && !hasFailureAfterAct {
				foldEnd = lastActIdx
			} else if lastActIdx < 0 && !hasFailureAfterAct {
				foldEnd = len(h.tail)
			}
			if foldEnd > 0 {
				// Only fold when no unclosed PreToolUse for k sits in [:foldEnd).
				openPre := map[string]bool{}
				unclosed := false
				for i := 0; i < foldEnd; i++ {
					ev := h.tail[i]
					if ev.AgentID != k {
						continue
					}
					switch ev.Event {
					case "PreToolUse":
						if ev.ToolUseID == "" {
							unclosed = true
						} else {
							openPre[ev.ToolUseID] = true
						}
					case "PostToolUse", "PostToolUseFailure", "PermissionDenied":
						if ev.ToolUseID != "" {
							delete(openPre, ev.ToolUseID)
						}
					}
				}
				if !unclosed && len(openPre) == 0 {
					f := h.agentFold(k)
					oldLen := len(h.tail)
					out := h.tail[:0]
					for i := 0; i < foldEnd; i++ {
						ev := h.tail[i]
						if ev.AgentID != k {
							out = append(out, ev)
							continue
						}
						h.foldOneEvent(f, ev)
					}
					out = append(out, h.tail[foldEnd:]...)
					h.tail = append(out, e)
					if len(h.tail) < oldLen {
						clear(h.tail[len(h.tail):oldLen])
					}
					if len(f.closedCalls) > 4096 {
						clear(f.closedCalls)
					}
					return
				}
			}
		}

	case "StopFailure":
		if ready {
			openPre := map[string]bool{}
			unclosed := false
			for i := 0; i < len(h.tail); i++ {
				ev := h.tail[i]
				if ev.AgentID != k {
					continue
				}
				switch ev.Event {
				case "PreToolUse":
					if ev.ToolUseID == "" {
						unclosed = true
					} else {
						openPre[ev.ToolUseID] = true
					}
				case "PostToolUse", "PostToolUseFailure", "PermissionDenied":
					if ev.ToolUseID != "" {
						delete(openPre, ev.ToolUseID)
					}
				}
			}
			if !unclosed && len(openPre) == 0 {
				f := h.agentFold(k)
				oldLen := len(h.tail)
				out := h.tail[:0]
				for i := 0; i < len(h.tail); i++ {
					ev := h.tail[i]
					if ev.AgentID != k {
						out = append(out, ev)
						continue
					}
					h.foldOneEvent(f, ev)
				}
				h.tail = append(out, e)
				if len(h.tail) < oldLen {
					clear(h.tail[len(h.tail):oldLen])
				}
				return
			}
		}
	}

	h.tail = append(h.tail, e)
}

func (h *hookLog) read(path string) error {
	if h.file.path != path {
		h.reset(path)
	}
	visit := func(line []byte) error {
		var e HookEvent
		if err := json.Unmarshal(line, &e); err != nil {
			var te *json.UnmarshalTypeError
			if errors.As(err, &te) {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
					return nil
				}
			}
			return err
		}
		h.appendEvent(e)
		return nil
	}
	h.readRotated(path, visit)
	err := h.file.readRecords(nil, visit)
	if errors.Is(err, errTruncated) {
		// Rotated (or replaced): read the whole history again.
		h.reset(path)
		h.readRotated(path, visit)
		err = h.file.readRecords(nil, visit)
	}
	if h.compactOnly && h.replayUnordered && !h.unorderedLoaded {
		h.reset(path)
		h.replayUnordered = true
		h.unorderedLoaded = true
		h.readRotated(path, visit)
		err = h.file.readRecords(nil, visit)
	}
	return err
}

// readRotated reads the older files of the log once, oldest first, before
// the current one.
func (h *hookLog) readRotated(path string, visit func([]byte) error) {
	if h.rotated {
		return
	}
	h.rotated = true
	for _, name := range logrotate.Files(path, HookEventsLog) {
		if name != path {
			old := jsonlFile{path: name}
			_ = old.readRecords(nil, visit)
		}
	}
}

const (
	// workerPermPreToolWindow and workerPermMaxPreTools bound how long a
	// worker_permission_prompt (which carries no worker tool_use_id) stays exempt
	// from subsequent lead PreToolUse events so a dismissed worker prompt cannot
	// remain stuck across later tool/turn transitions.
	workerPermPreToolWindow = 30 * time.Second
	workerPermMaxPreTools   = 2
)

type hookAsk struct {
	ask             *model.Ask
	tool            string
	callID          string
	workerPerm      bool
	workerPermSkips int
}

// readHooks applies the run's hook events to s; log keeps them between polls
// and may be nil to read the file afresh.
func readHooks(m model.Manifest, s *model.Snapshot, log ...*hookLog) {
	var hl *hookLog
	if len(log) > 0 {
		hl = log[0]
	}
	readHooksWith(m, s, hl, nil)
}

func readHooksWith(m model.Manifest, s *model.Snapshot, hl *hookLog, openCalls map[string]map[string]bool) {
	if len(s.Agents) == 0 {
		return
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		return
	}
	h := &hookLog{}
	if hl != nil {
		h = hl
	}
	err = h.read(filepath.Join(dir, "events.jsonl"))
	if err == nil && h.file.offset == 0 && len(h.sealed) == 0 && len(h.fold) == 0 && len(h.tail) == 0 && len(h.events) == 0 && !h.hasLeadStart && len(h.clearedAt) == 0 {
		return
	}
	// The latest progress hook of each agent (maintained incrementally by hookLog):
	// non-progress hooks do not advance latest and cannot cancel a pending wait.
	latest := h.latestProgress
	if h.latestIdlePrompt.After(s.IdlePromptAt) {
		s.IdlePromptAt = h.latestIdlePrompt
	}
	// Snapshot pre-hook native Seen per agent key before replay mutates Seen via
	// PostToolUse/PostToolUseFailure hooks.
	nativeSeen := make(map[string]time.Time, len(s.Agents))
	agentIdx := make(map[string]int, len(s.Agents))
	nativeSeen[""] = s.Agents[0].Seen
	agentIdx[""] = 0
	for i := 1; i < len(s.Agents); i++ {
		id := s.Agents[i].ID
		nativeSeen[id] = s.Agents[i].Seen
		if _, dup := agentIdx[id]; !dup {
			agentIdx[id] = i
		}
	}
	lookupAgent := func(id string) *model.Agent {
		if id == "" {
			return &s.Agents[0]
		}
		if idx, ok := agentIdx[id]; ok {
			return &s.Agents[idx]
		}
		return nil
	}
	// Track hook-originated asks and side permissions chronologically per agent
	// key ("" for lead, AgentID for subagents) so parallel tool completions and
	// idle_prompt notifications cannot drop an active permission/plan/elicitation.
	asks := map[string][]hookAsk{}
	perms := map[string][]hookAsk{}
	// planCalls: each agent's latest ExitPlanMode call. Its PermissionRequest
	// carries no tool_use_id (Claude 2.1.289); the PreToolUse right before it
	// does.
	planCalls := map[string]string{}
	current := BindExplicit(m).SessionID

	applyFold := func(seg *hookSegment) {
		if current != "" {
			if at, ok := seg.clearedAt[current]; ok {
				s.Cleared = at
			}
		}
		if seg.hasLeadStart {
			if seg.leadRecache != nil {
				cp := *seg.leadRecache
				s.Agents[0].Usage.Recache = &cp
			} else {
				s.Agents[0].Usage.Recache = nil
			}
		}
		for _, key := range seg.foldOrder {
			f := seg.fold[key]
			target := lookupAgent(key)
			if target == nil && key != "" && f.subagentStarted {
				s.Agents = append(s.Agents, model.Agent{ID: key, ParentID: s.Agents[0].ID, Name: f.subagentType, Kind: f.subagentType})
				idx := len(s.Agents) - 1
				agentIdx[key] = idx
				target = &s.Agents[idx]
			}
			if target == nil {
				continue
			}
			if !f.latestHookSeen.IsZero() {
				target.NoteHook(f.latestHookSeen)
			}
			if !f.earliestActive.IsZero() && (target.Started.IsZero() || f.earliestActive.Before(target.Started)) {
				target.Started = f.earliestActive
			}
			if !f.latestToolSeen.IsZero() {
				target.Note(f.latestToolSeen)
			}
			if f.latestCwd != "" {
				target.Cwd = f.latestCwd
			}
			if f.compactingSet {
				target.Compacting = f.compacting
				if f.compacting {
					target.CompactingAt = f.compactingAt
				} else {
					target.CompactingAt = time.Time{}
				}
			}
			if f.latestPlanCallSet {
				planCalls[key] = f.latestPlanCall
			}
			if !f.latestSettleTools.IsZero() {
				target.SettleTools(f.latestSettleTools)
			}
			if len(f.closedCalls) > 0 && len(target.Open) > 0 {
				n := 0
				for _, tc := range target.Open {
					if tc.ID != "" {
						if _, closed := f.closedCalls[tc.ID]; closed {
							continue
						}
					}
					target.Open[n] = tc
					n++
				}
				clear(target.Open[n:])
				target.Open = target.Open[:n]
			}
			if len(f.closedCalls) > 0 || !f.latestAskToolClose.IsZero() {
				clearFoldedAsk := func(ask *model.Ask) bool {
					if ask == nil || ask.Async {
						return false
					}
					if ask.ID != "" {
						_, closed := f.closedCalls[ask.ID]
						return closed
					}
					return !f.latestAskToolClose.IsZero() && !ask.At.After(f.latestAskToolClose)
				}
				if clearFoldedAsk(target.Ask) {
					target.Ask = nil
				}
				if clearFoldedAsk(target.Permission) {
					target.Permission = nil
				}
			}
			for _, entry := range f.failureEntries {
				target.Entries = model.AddEntry(target.Entries, entry)
			}
		}
	}

	clearSubagentHookAsksBefore := func(m map[string][]hookAsk, at time.Time) {
		for k := range m {
			if k == "" {
				continue
			}
			if sub := lookupAgent(k); sub != nil && sub.OwnsRunner() {
				continue
			}
			clearHookAsksBefore(m, k, at)
		}
	}
	hasActiveNonRunnerSubagent := func() bool {
		for i := 1; i < len(s.Agents); i++ {
			a := &s.Agents[i]
			if !a.OwnsRunner() && a.Status == model.Active {
				return true
			}
		}
		return false
	}

	replayTail := func(events []HookEvent) {
		for _, e := range events {
			root := &s.Agents[0]
			target := lookupAgent(e.AgentID)
			if target != nil {
				target.NoteHook(e.Received)
			}
			switch e.Event {
			case hookActiveMarker:
				if target != nil {
					model.SetAgentStatus(target, model.Active, e.Received)
				}
			case "UserPromptSubmit":
				clearHookAsksBefore(asks, e.AgentID, e.Received)
				clearHookAsksBefore(perms, e.AgentID, e.Received)
				if e.AgentID == "" {
					clearSubagentHookAsksBefore(asks, e.Received)
					clearSubagentHookAsksBefore(perms, e.Received)
				}
				if target == nil {
					continue
				}
				clearSyncAsk(target, e.Received)
				model.SetAgentStatus(target, model.Active, e.Received)
				target.SettleTools(e.Received) // a new prompt: the previous turn's calls are over
			case "PreToolUse":
				// Clear older hook-originated asks/perms only; preserve active parallel
				// sibling calls confirmed still open in the transcript and bounded worker_permission_prompt.
				clearHookAsksForPreToolUse(asks, e.AgentID, e.ToolUseID, e.Received, openCalls[e.AgentID])
				clearHookAsksForPreToolUse(perms, e.AgentID, e.ToolUseID, e.Received, openCalls[e.AgentID])
				if target == nil {
					continue
				}
				target.Compacting = false
				target.CompactingAt = time.Time{}
				model.SetAgentStatus(target, model.Active, e.Received)
				if e.Tool != "" {
					if e.Tool == "ExitPlanMode" {
						planCalls[e.AgentID] = e.ToolUseID
					}
					target.OpenTool(model.ToolCall{ID: e.ToolUseID, Name: e.Tool, Activity: e.Activity, At: e.Received, Untimed: untimedTools[e.Tool],
						Expect: time.Duration(e.Expect) * time.Second, Sleep: time.Duration(e.Sleep) * time.Second})
				}
				if e.Tool == "AskUserQuestion" && e.Message != "" && target.Ask == nil {
					previews := e.OptionPreviews
					if len(previews) == 0 && len(e.Items) > 0 {
						previews = e.Items[0].OptionPreviews
					}
					upsertHookAsk(asks, e.AgentID, hookAsk{
						ask:    &model.Ask{ID: e.ToolUseID, Kind: "question", Text: e.Message, Options: e.Options, OptionNotes: e.OptionNotes, OptionPreviews: previews, Multi: e.Multi, Preview: e.Preview, Questions: e.Questions, Items: e.Items, At: e.Received},
						tool:   e.Tool,
						callID: e.ToolUseID,
					})
				}
			case "PreCompact":
				if target != nil {
					target.Compacting = true
					target.CompactingAt = e.Received
				}
			case "PostCompact":
				if target != nil {
					target.Compacting = false
					target.CompactingAt = time.Time{}
				}
			case "SessionStart":
				clearHookAsksBefore(asks, e.AgentID, e.Received)
				clearHookAsksBefore(perms, e.AgentID, e.Received)
				if e.AgentID == "" && sessionStartSources[e.Source] {
					clearSubagentHookAsksBefore(asks, e.Received)
					clearSubagentHookAsksBefore(perms, e.Received)
				}
				clearSyncAsk(target, e.Received)
				if target != nil && clearsCompactingSessionStart(e.Source) {
					target.Compacting = false
					target.CompactingAt = time.Time{}
				}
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
				for k := range asks {
					clearHookAsksBefore(asks, k, e.Received)
				}
				for k := range perms {
					clearHookAsksBefore(perms, k, e.Received)
				}
				// The native session ended: every unfinished member, the lead
				// included, is done. Unlike an interruption this is a clean end.
				for i := range s.Agents {
					a := &s.Agents[i]
					a.Compacting = false
					a.CompactingAt = time.Time{}
					if a.Permission != nil && !a.Permission.At.After(e.Received) {
						a.Permission = nil
					}
					if a.Status.Ended() || a.Status == model.Done || a.StatusAt.After(e.Received) {
						if a.Status == model.Done && !a.StatusAt.After(e.Received) {
							clearSyncAsk(a, e.Received)
						}
						continue
					}
					model.SetAgentStatus(a, model.Done, e.Received)
					if a.Ask != nil && !a.Ask.At.After(e.Received) {
						a.Ask = nil
					}
				}
			case "PostToolUse", "PostToolUseFailure", "PermissionDenied":
				if target != nil {
					target.Note(e.Received)
					target.CloseTool(e.ToolUseID, e.Tool)
					clearToolAsk(target, e.Tool, e.ToolUseID, e.Received)
					target.Compacting = false
					target.CompactingAt = time.Time{}
				}
				clearHookAsksForTool(asks, e.AgentID, e.Tool, e.ToolUseID, e.Received)
				clearHookAsksForTool(perms, e.AgentID, e.Tool, e.ToolUseID, e.Received)
				if e.AgentID == "" && (e.Tool == "Agent" || e.Tool == "Task") && !hasOpenSubagentTool(target) {
					clearWorkerPermBefore(asks, "", e.Received)
					clearWorkerPermBefore(perms, "", e.Received)
				}
			case "Stop":
				clearHookAsksBefore(asks, e.AgentID, e.Received)
				clearHookAsksBefore(perms, e.AgentID, e.Received)
				if e.AgentID == "" {
					clearSubagentHookAsksBefore(asks, e.Received)
					clearSubagentHookAsksBefore(perms, e.Received)
				}
				// A new turn passes through 运行中 (prompt or tool), so a failure
				// still current is this turn's: Stop must not hide it.
				if target != nil {
					target.Compacting = false
					target.CompactingAt = time.Time{}
					clearSyncAsk(target, e.Received)
					if target.Status != model.Failed {
						model.SetAgentStatus(target, model.Done, e.Received)
					}
				}
			case "StopFailure":
				clearHookAsksBefore(asks, e.AgentID, e.Received)
				clearHookAsksBefore(perms, e.AgentID, e.Received)
				if e.AgentID == "" {
					clearSubagentHookAsksBefore(asks, e.Received)
					clearSubagentHookAsksBefore(perms, e.Received)
				}
				// The turn ended on an API error. Only model-service kinds that
				// may clear up on their own are 「上游出错」 and eligible for
				// automatic continuation; authentication, billing and request
				// errors need the user, so they are a plain error with the reason.
				if target != nil {
					target.Compacting = false
					target.CompactingAt = time.Time{}
					clearSyncAsk(target, e.Received)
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
				// and no pending question/permission has no turn running: a prompt
				// cancelled before any reply, or a /compact. Its turn is over.
				if target == root && e.Event == "Notification" && e.NotificationType == "idle_prompt" {
					if e.Received.After(s.IdlePromptAt) {
						s.IdlePromptAt = e.Received
					}
					if target.Status == model.Active && len(target.Open) == 0 && target.Ask == nil && !hasLiveAsk(target, nativeSeen[""], openCalls[""], asks[""]) && !hasLiveAsk(target, nativeSeen[""], openCalls[""], perms[""]) && !nativeSeen[""].After(e.Received) && !latest[""].After(e.Received) {
						model.SetAgentStatus(target, model.Done, e.Received)
					}
					continue
				}
				// A permission prompt blocks the agent until the user answers.
				// Claude shows its own questions through the same dialog, so a
				// pending question keeps its text and options.
				if target == nil || e.Event == "Notification" && !waitsForUser(e) || e.Tool == "AskUserQuestion" {
					continue // Claude's own question dialog is the question
				}
				seen := nativeSeen[e.AgentID]
				open := openCalls[e.AgentID]
				questionOpen := hasPendingQuestion(target, seen, open, asks[e.AgentID])
				switch {
				case e.Event == "PermissionRequest":
					callID := e.ToolUseID
					if callID == "" && e.Tool == "ExitPlanMode" {
						callID = planCalls[e.AgentID]
					}
					if callID == "" {
						callID, _ = matchOpenCall(target, e.Tool)
					}
					ask := &model.Ask{ID: e.ToolUseID, Kind: "permission", Text: e.Message, Risk: e.Risk, At: e.Received}
					if e.Tool == "ExitPlanMode" {
						ask.Plan = planCalls[e.AgentID]
					}
					item := hookAsk{ask: ask, tool: e.Tool, callID: callID}
					if questionOpen && besideQuestion(e) {
						upsertHookAsk(perms, e.AgentID, item)
					} else {
						upsertHookAsk(asks, e.AgentID, item)
					}
				case e.Event == "Notification":
					workerPerm := e.NotificationType == "worker_permission_prompt"
					if questionOpen && besideQuestion(e) {
						if !hasLiveAsk(target, seen, open, perms[e.AgentID]) {
							perms[e.AgentID] = append(perms[e.AgentID], hookAsk{
								ask:        &model.Ask{ID: e.ToolUseID, Kind: "permission", Text: e.Message, Risk: e.Risk, At: e.Received},
								workerPerm: workerPerm,
							})
						}
					} else if target.Ask == nil && !hasLiveAsk(target, seen, open, asks[e.AgentID]) {
						// A permission notification follows its PermissionRequest
						// seconds later without saying what it is for; it only opens a
						// request no hook described (older Claude Code).
						// worker_permission_prompt belongs to a subagent tool call, not
						// the lead's own open Agent/Task call, so never bind it to the
						// lead's long-lived open call.
						callID, tool := "", ""
						if !workerPerm {
							callID, tool = matchOpenCall(target, "")
						}
						if e.ToolUseID != "" {
							callID = e.ToolUseID
						}
						asks[e.AgentID] = append(asks[e.AgentID], hookAsk{
							ask:        &model.Ask{ID: e.ToolUseID, Kind: "permission", Text: notificationText(target, e.Message), At: e.Received},
							tool:       tool,
							callID:     callID,
							workerPerm: workerPerm,
						})
					}
				}
			case "Elicitation":
				// An MCP server asks the user for input: waiting, like a question.
				if target == nil {
					continue
				}
				text := e.Message
				if text == "" {
					text = "MCP 请求输入"
				}
				callID, tool := matchOpenMCPCall(target, e.MCPServer)
				if e.ToolUseID != "" {
					callID = e.ToolUseID
				}
				upsertHookAsk(asks, e.AgentID, hookAsk{
					ask:    &model.Ask{ID: e.ToolUseID, Kind: "question", Text: text, At: e.Received},
					tool:   tool,
					callID: callID,
				})
			case interruptedEvent:
				for k := range asks {
					clearHookAsksBefore(asks, k, e.Received)
				}
				for k := range perms {
					clearHookAsksBefore(perms, k, e.Received)
				}
				// Evidence that nothing runs any more (the PTY exited or its
				// foreground went back to the shell): every unfinished member of
				// the run, the lead included, is done(interrupted).
				for i := range s.Agents {
					a := &s.Agents[i]
					a.Compacting = false
					a.CompactingAt = time.Time{}
					if a.Permission != nil && !a.Permission.At.After(e.Received) {
						a.Permission = nil
					}
					if a.Status.Ended() || a.Status == model.Done || a.StatusAt.After(e.Received) {
						if a.Status == model.Done && !a.StatusAt.After(e.Received) {
							clearSyncAsk(a, e.Received)
						}
						continue
					}
					model.SetAgentStatus(a, model.Done, e.Received)
					if a.Status == model.Done && a.StatusAt.Equal(e.Received) {
						a.Interrupted = true
						a.PTYInterrupted = true
					}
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
					clearHookAsksBefore(asks, e.AgentID, e.Received)
					clearHookAsksBefore(perms, e.AgentID, e.Received)
					continue
				}
				if a == nil {
					s.Agents = append(s.Agents, model.Agent{ID: e.AgentID, ParentID: s.Agents[0].ID, Name: e.AgentType, Kind: e.AgentType})
					idx := len(s.Agents) - 1
					agentIdx[e.AgentID] = idx
					a = &s.Agents[idx]
				}
				a.NoteHook(e.Received)
				if e.Event == "SubagentStart" {
					model.SetAgentStatus(a, model.Active, e.Received)
				} else {
					a.Compacting = false
					a.CompactingAt = time.Time{}
					clearHookAsksBefore(asks, e.AgentID, e.Received)
					clearHookAsksBefore(perms, e.AgentID, e.Received)
					clearSyncAsk(a, e.Received)
					// A member's turn stop; a parent's completed tool result
					// confirms completion of its assignment.
					model.SetAgentStatus(a, model.Done, e.Received)
					if !hasActiveNonRunnerSubagent() {
						clearWorkerPermBefore(asks, "", e.Received)
						clearWorkerPermBefore(perms, "", e.Received)
					}
				}
			}
		}
	}
	if h.replayUnordered {
		replayTail(h.events)
	} else {
		for i := range h.sealed {
			applyFold(&h.sealed[i])
			replayTail(h.sealed[i].tail)
		}
		applyFold(&h.hookSegment)
		replayTail(h.tail)
	}
	// Post-loop: settle pre-existing sync asks/permissions against settled
	// agent status, then apply surviving hook-originated asks/permissions.
	for i := range s.Agents {
		a := &s.Agents[i]
		key := ""
		if i > 0 {
			key = a.ID
		}
		if a.Status != model.Unknown && a.Status != model.Active && a.Status != model.Waiting && !a.StatusAt.IsZero() {
			clearSyncAsk(a, a.StatusAt)
		}
		seen := nativeSeen[key]
		open := openCalls[key]
		var survivingAsks []hookAsk
		for _, p := range asks[key] {
			if !nativeSuperseded(a, seen, open, p) {
				survivingAsks = append(survivingAsks, p)
			}
		}
		if len(survivingAsks) > 0 {
			last := survivingAsks[len(survivingAsks)-1]
			if a.Ask == nil || (a.Ask.Kind == "permission" && last.ask.Kind == "permission" && a.Ask.At.Before(last.ask.At)) {
				a.Ask = last.ask
			}
		}
		var survivingPerms []hookAsk
		for _, p := range perms[key] {
			if !nativeSuperseded(a, seen, open, p) {
				survivingPerms = append(survivingPerms, p)
			}
		}
		if len(survivingPerms) > 0 {
			last := survivingPerms[len(survivingPerms)-1]
			if a.Ask != nil && a.Ask.Kind == "question" {
				a.Permission = last.ask
			} else if a.Ask == nil {
				a.Ask = last.ask
			}
		}
		// A call that started before its turn ended is over, whether a hook or
		// the transcript ended the turn (Esc gives no Stop hook).
		if a.Status != model.Active {
			a.SettleTools(a.StatusAt)
		}
		if len(a.Open) == 0 {
			a.Open = nil
		}
	}
	if err != nil && !os.IsNotExist(err) {
		s.Warnings = append(s.Warnings, "观察事件："+err.Error())
	}
}

func clearSyncAsk(a *model.Agent, at time.Time) {
	if a == nil {
		return
	}
	if a.Ask != nil && !a.Ask.Async && !a.Ask.At.After(at) {
		a.Ask = nil
	}
	if a.Permission != nil && !a.Permission.Async && !a.Permission.At.After(at) {
		a.Permission = nil
	}
}

func clearToolAsk(a *model.Agent, tool, callID string, at time.Time) {
	if a == nil {
		return
	}
	matches := func(ask *model.Ask) bool {
		if ask == nil || ask.Async {
			return false
		}
		if callID != "" && ask.ID != "" {
			return ask.ID == callID
		}
		return tool == "AskUserQuestion" && !ask.At.After(at)
	}
	if matches(a.Ask) {
		a.Ask = nil
	}
	if matches(a.Permission) {
		a.Permission = nil
	}
}

func clearHookAsksBefore(m map[string][]hookAsk, key string, at time.Time) {
	list := m[key]
	if len(list) == 0 {
		return
	}
	out := list[:0]
	for _, p := range list {
		if p.ask.At.After(at) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		delete(m, key)
	} else {
		m[key] = out
	}
}

func clearHookAsksForPreToolUse(m map[string][]hookAsk, key, toolUseID string, at time.Time, open map[string]bool) {
	list := m[key]
	if len(list) == 0 {
		return
	}
	out := list[:0]
	for _, p := range list {
		if p.ask.At.After(at) || (p.callID != "" && p.callID != toolUseID && open[p.callID]) {
			out = append(out, p)
			continue
		}
		if p.workerPerm && p.workerPermSkips < workerPermMaxPreTools && at.Sub(p.ask.At) <= workerPermPreToolWindow {
			p.workerPermSkips++
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		delete(m, key)
	} else {
		m[key] = out
	}
}

func clearWorkerPermBefore(m map[string][]hookAsk, key string, at time.Time) {
	list := m[key]
	if len(list) == 0 {
		return
	}
	out := list[:0]
	for _, p := range list {
		if p.workerPerm && !p.ask.At.After(at) {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		delete(m, key)
	} else {
		m[key] = out
	}
}

func hasOpenSubagentTool(a *model.Agent) bool {
	if a == nil {
		return false
	}
	for _, tc := range a.Open {
		if tc.Name == "Agent" || tc.Name == "Task" {
			return true
		}
	}
	return false
}

func clearHookAsksForTool(m map[string][]hookAsk, key, tool, callID string, at time.Time) {
	list := m[key]
	if len(list) == 0 {
		return
	}
	out := list[:0]
	for _, p := range list {
		var matched bool
		if callID != "" && p.callID != "" {
			matched = p.callID == callID
		} else {
			matched = tool != "" && p.tool == tool && !p.ask.At.After(at)
		}
		if !matched {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		delete(m, key)
	} else {
		m[key] = out
	}
}

func upsertHookAsk(m map[string][]hookAsk, key string, item hookAsk) {
	list := m[key]
	for i := range list {
		if item.callID != "" && list[i].callID == item.callID {
			list[i] = item
			return
		}
		if item.callID == "" && list[i].callID == "" && list[i].ask.Kind == item.ask.Kind && list[i].tool == item.tool {
			list[i] = item
			return
		}
	}
	m[key] = append(list, item)
}

func hasLiveAsk(a *model.Agent, seen time.Time, open map[string]bool, list []hookAsk) bool {
	for _, p := range list {
		if !nativeSuperseded(a, seen, open, p) {
			return true
		}
	}
	return false
}

func hasPendingQuestion(a *model.Agent, seen time.Time, open map[string]bool, list []hookAsk) bool {
	if a != nil && a.Ask != nil && a.Ask.Kind == "question" {
		return true
	}
	for _, p := range list {
		if p.ask != nil && p.ask.Kind == "question" && !nativeSuperseded(a, seen, open, p) {
			return true
		}
	}
	return false
}

func matchOpenCall(a *model.Agent, tool string) (callID, name string) {
	if a == nil {
		return "", tool
	}
	for i := len(a.Open) - 1; i >= 0; i-- {
		tc := a.Open[i]
		if tool == "" || tc.Name == tool {
			return tc.ID, tc.Name
		}
	}
	return "", tool
}

func matchOpenMCPCall(a *model.Agent, server string) (callID, name string) {
	if a == nil {
		return "", ""
	}
	prefix := "mcp__"
	if server != "" {
		prefix = "mcp__" + server + "__"
	}
	for i := len(a.Open) - 1; i >= 0; i-- {
		tc := a.Open[i]
		if strings.HasPrefix(tc.Name, prefix) {
			return tc.ID, tc.Name
		}
	}
	return "", ""
}

func nativeSuperseded(a *model.Agent, seen time.Time, open map[string]bool, p hookAsk) bool {
	if p.ask == nil {
		return true
	}
	if a.Status != model.Unknown && a.Status != model.Active && a.Status != model.Waiting && !a.StatusAt.IsZero() && !p.ask.At.After(a.StatusAt) {
		return true
	}
	for i := len(a.UserTurns) - 1; i >= 0; i-- {
		if a.UserTurns[i].Time.After(p.ask.At) {
			return true
		}
	}
	if seen.After(p.ask.At) && !(p.callID != "" && open[p.callID]) {
		return true
	}
	return false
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

// nonProgressHook reports a hook that does not represent turn progress:
// notifications (idle_prompt, permission_prompt, elicitation_dialog, etc.),
// AskUserQuestion's own permission echo, task/teammate/cwd/compact notices,
// and empty-AgentID subagent hooks.
func nonProgressHook(e HookEvent) bool {
	switch e.Event {
	case "Notification", "TaskCreated", "TaskCompleted", "TeammateIdle", "CwdChanged", "PreCompact", "PostCompact":
		return true
	case "PermissionRequest":
		return e.Tool == "AskUserQuestion"
	case "SubagentStart", "SubagentStop":
		return e.AgentID == ""
	}
	return false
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

const maxBindingBytes = 1 << 20

type cachedBinding struct {
	stamp   string
	binding Binding
}

var explicitBindingCache = struct {
	sync.Mutex
	byPath map[string]cachedBinding
}{byPath: map[string]cachedBinding{}}

// ReadBinding reads the observed binding, reusing an unchanged record. Unlike
// BindExplicit it distinguishes a missing file from an unreadable one.
func ReadBinding(run string) (Binding, error) {
	dir, err := store.Dir(run)
	if err != nil {
		return Binding{}, err
	}
	path := filepath.Join(dir, "binding.json")
	info, statErr := os.Lstat(path)
	if statErr != nil || !info.Mode().IsRegular() {
		explicitBindingCache.Lock()
		delete(explicitBindingCache.byPath, path)
		explicitBindingCache.Unlock()
		if statErr != nil {
			return Binding{}, statErr
		}
		return Binding{}, paths.ErrNotRegular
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
	_, err = store.ReadLimited(run, "binding.json", &observed, maxBindingBytes)
	if err != nil {
		explicitBindingCache.Lock()
		delete(explicitBindingCache.byPath, path)
		explicitBindingCache.Unlock()
		return observed, err
	}
	if after, afterErr := os.Lstat(path); afterErr == nil && after.Mode().IsRegular() && taskFileStamp(after) == stamp {
		explicitBindingCache.Lock()
		if len(explicitBindingCache.byPath) >= 32768 {
			clear(explicitBindingCache.byPath)
		}
		explicitBindingCache.byPath[path] = cachedBinding{stamp: stamp, binding: observed}
		explicitBindingCache.Unlock()
	}
	return observed, nil
}

func bindingReadForTeam(id, name string, value any) error {
	if name == "binding.json" {
		if dst, ok := value.(*Binding); ok {
			b, err := ReadBinding(id)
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
	b, err := ReadBinding(m.ID)
	if err == nil && b.SessionID != "" {
		return b
	}
	// A path-only Codex binding can already be on another thread. Reusing
	// the launch ID here would fence the wrong session on /clear.
	if err == nil && m.Profile.Engine == "codex" && b.Transcript != "" {
		return CodexRootBinding(codexHome(m), "", b)
	}
	return Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
}

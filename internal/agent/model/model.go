package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/redact"
)

type Status string

const (
	Unknown Status = "unknown"
	Active  Status = "active"
	// Waiting means the agent blocks on the user (a question or permission
	// request); a finished turn is Done, never Waiting.
	Waiting Status = "waiting"
	// Done is a finished turn: the agent can take another prompt.
	Done     Status = "done"
	Complete Status = "complete"
	Failed   Status = "error"
	Stopped  Status = "stopped"
	Pending  Status = "pending"
)

// Ended reports whether an agent with this status can no longer act or be
// answered.
func (s Status) Ended() bool { return s == Complete || s == Failed || s == Stopped }

type Profile struct {
	Name    string   `json:"name"`
	Engine  string   `json:"engine"` // claude, codex or other
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	// Path is the executable the profile starts, when it was detected.
	Path string `json:"path,omitempty"`
	// Links are alternate command names of that file in this catalog only.
	Links []string `json:"-"`
	// NativeHome explicitly declares a wrapper's native session directory.
	// It contains no provider credentials and is never inferred from scripts.
	NativeHome string `json:"native_home,omitempty"`
	// Models are the model-name patterns (path.Match, e.g. "kiro/*") the
	// usage statistics attribute to this wrapper when a session was not
	// started through Argo. Declared only; never inferred from a script.
	Models []string `json:"models,omitempty"`
	// FallbackModels are the models a Claude-engine CLI switches to, in
	// order, when the primary is overloaded or not available
	// (--fallback-model, FT150-01). Only what the user typed; never chosen
	// from a model listing.
	FallbackModels []string `json:"fallback_models,omitempty"`
	// Hidden profiles are left out of the ＋ menu.
	Hidden bool `json:"hidden,omitempty"`
	// Alias requires a login-shell alias or function. A complete profile
	// without it names an executable, even if the shell shadows that file.
	Alias bool `json:"alias,omitempty"`
	// NamedAlias distinguishes an explicit name from a detector label.
	NamedAlias bool `json:"-"`
}

type Manifest struct {
	Version       int       `json:"version"`
	ID            string    `json:"id"`
	Created       time.Time `json:"created"`
	CWD           string    `json:"cwd"`
	Profile       Profile   `json:"profile"`
	RootSessionID string    `json:"root_session_id,omitempty"`
	Transcript    string    `json:"transcript,omitempty"`
	NativeHome    string    `json:"native_home,omitempty"`
	Demo          bool      `json:"demo,omitempty"`
	WorkspaceID   string    `json:"workspace_id,omitempty"`
	ForkSourceID  string    `json:"fork_source_id,omitempty"`
	ForkRunID     string    `json:"fork_run_id,omitempty"`
	// Leader turns on the team-orchestration prompt (the lead role table and
	// loomd task dispatch). Ordinary agents start without it; the user picks
	// the mode when launching, and resumes/forks keep the mode they recorded.
	Leader bool `json:"leader,omitempty"`
	// CodexContext belongs to this LD session, independently of its CLI profile.
	// A new process applies it; continuing an existing process does not.
	// statefile:discard-safe run-manifest: 旧版不支持此会话选项，丢弃后恢复 CLI/profile 默认；不改变原生会话内容或权限，升级后可重新设置。
	CodexContext *CodexContext `json:"codex_context,omitempty"`
	// LeadPromptHash identifies the recorded LD template, excluding live role
	// tables and tool addresses. Historical runs may have only this hash;
	// it cannot reconstruct their original prompt.
	LeadPromptHash string `json:"lead_prompt_hash,omitempty"`
	// LeadPrompt is the private template captured before a new LD session
	// starts. Only a trusted resume/native fork inherits it. nil means no
	// snapshot was recorded; an explicit off snapshot has empty Text.
	// Protected by run-manifest v2: dropping it would change resumed prompts.
	LeadPrompt *LeadPromptSnapshot `json:"lead_prompt,omitempty"`
	// Autonomy is a lower permission level the user picked for this launch
	// (FT8-03; the team role levels). Empty is the ordinary full-permission
	// default; resumes and forks keep the recorded level.
	Autonomy string `json:"autonomy,omitempty"`
	// LaunchID identifies one start of the native CLI; hooks carrying another
	// launch's id are late events and are dropped.
	LaunchID string `json:"launch_id,omitempty"`
	// Title is the user's manual rename (v1.22); empty falls back to the
	// native session title, the first prompt or the working directory.
	Title string `json:"title,omitempty"`
	// Resume continues RootSessionID/Transcript in place instead of starting
	// a new native session.
	Resume bool `json:"resume,omitempty"`
	// TeamID is the original run of a verified resume chain. Forks start a
	// separate team. Historical manifests are related from recorded identity.
	// statefile:discard-safe run-manifest: 丢失后仅按严格会话证据重建关联，证据不足时不继承团队，不扩大授权。
	TeamID string `json:"team_id,omitempty"`
	// Notify is the user's notification level for this Agent (FT18-01):
	// NotifyAll, NotifyNeeds, or empty to follow the workspace and the global
	// switches. Resumes and forks keep it.
	Notify string `json:"notify,omitempty"`
	// HandedTo marks a run whose work the user handed to a fork (FT34-04);
	// cleared when the user takes it back.
	HandedTo *HandOff `json:"handed_to,omitempty"`
	// Budget is the run's soft time/token/cost guardrail (BG-NEXT budget).
	// It lives in the manifest so a loomd restart keeps the thresholds and
	// the thresholds already announced.
	// statefile:discard-safe run-manifest: 旧版本丢弃此字段是安全的：只是提醒阈值和提醒记录，降级后提醒不再触发，用户可重新设置。
	Budget *Budget `json:"budget,omitempty"`
	// InPlace marks an Agent promoted in-place inside an existing interactive
	// shell terminal (`argo _auto` -> `argo _agent`): on exit `_agent` detaches
	// via ptyd `detach-agent` and returns straight to the waiting parent shell
	// instead of exec'ing a new login shell.
	// statefile:discard-safe run-manifest: 旧版不支持原位托管，丢弃后只影响已结束记录展示，不影响原生会话或权限。
	InPlace bool `json:"inPlace,omitempty"`
}

// LeadPromptSnapshot stores only Argo's LD template, never native instructions,
// credentials or environment. Placeholders are expanded for each launch so
// role availability, tool paths and workspace capabilities stay current.
type LeadPromptSnapshot struct {
	Text   string `json:"text"`
	Source string `json:"source"` // builtin, custom, off
}

// CodexContext overrides only the CLI's token budget and compaction threshold.
// These values cannot increase the model/server's supported context window.
type CodexContext struct {
	WindowTokens      *int64 `json:"windowTokens,omitempty"`
	AutoCompactTokens *int64 `json:"autoCompactTokens,omitempty"`
}

// MaxContextTokens is the largest integer the Web UI can transport losslessly.
// It is a representation limit, not a model capability or a suggested budget.
const MaxContextTokens int64 = 1<<53 - 1

func (c *CodexContext) Validate() error {
	if c == nil {
		return nil
	}
	for _, field := range []struct {
		name  string
		value *int64
	}{{"上下文预算", c.WindowTokens}, {"自动压缩阈值", c.AutoCompactTokens}} {
		if field.value != nil && (*field.value <= 0 || *field.value > MaxContextTokens) {
			return fmt.Errorf("%s须为 1–%d 的整数（tokens）", field.name, MaxContextTokens)
		}
	}
	return nil
}

// CodexContextUpdate preserves API presence through pending-launch persistence:
// omitted inherits, null clears, and an object replaces both optional values.
type CodexContextUpdate struct {
	Present bool
	Value   *CodexContext
}

func (u CodexContextUpdate) IsZero() bool { return !u.Present }

func (u CodexContextUpdate) MarshalJSON() ([]byte, error) { return json.Marshal(u.Value) }

func (u *CodexContextUpdate) UnmarshalJSON(data []byte) error {
	u.Present = true
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&u.Value); err != nil {
		return fmt.Errorf("Codex LD 上下文选项须为整数对象或 null：%w", err)
	}
	if err := u.Value.Validate(); err != nil {
		return err
	}
	if u.Value != nil && u.Value.WindowTokens == nil && u.Value.AutoCompactTokens == nil {
		u.Value = nil
	}
	return nil
}

func (u CodexContextUpdate) Apply(m *Manifest) error {
	if !u.Present {
		return nil
	}
	if !m.Leader || m.Profile.Engine != "codex" {
		return fmt.Errorf("上下文预算与自动压缩阈值仅适用于 Codex LD")
	}
	if err := u.Value.Validate(); err != nil {
		return err
	}
	m.CodexContext = u.Value
	return nil
}

// HandOff is the fork a run's work went to: its run and CLI name.
type HandOff struct {
	Run  string    `json:"run"`
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// Notification levels of an Agent or a workspace (FT18-01). The empty level
// follows the next one out: run → workspace → the global switches.
const (
	NotifyAll   = "all"   // 做完也通知我: needs-you and done
	NotifyNeeds = "needs" // 只在需要我时通知: needs-you only
)

// ValidNotify reports whether level is a level or the empty follow value.
func ValidNotify(level string) bool { return level == "" || level == NotifyAll || level == NotifyNeeds }

// Kit is what one launch of a managed Agent carries from Argo (FT68-02):
// which Argo tool servers were registered and where its permission level came
// from, written before the CLI starts, plus each tool server's first MCP
// initialize, written by that server. Stored per run as kit.json; a record
// of an earlier launch says nothing about the current one.
type Kit struct {
	LaunchID   string        `json:"launch_id"`
	Tools      []KitTool     `json:"tools"`
	Permission KitPermission `json:"permission"`
	// Connected is when each tool server (by MCP server name) answered its
	// client's initialize in this launch.
	Connected map[string]time.Time `json:"connected,omitempty"`
	// Lead is the Argo lead prompt a Leader launch carried (FT77-02); nil for
	// an ordinary agent.
	Lead *KitLead `json:"lead,omitempty"`
}

// KitLead: where the lead prompt came from (builtin, custom, off) and its
// length in characters as the CLI got it.
type KitLead struct {
	Source string `json:"source"`
	Chars  int    `json:"chars"`
}

// KitTool is one Argo tool server and whether the launch registered it
// (the setting was on when the CLI started).
type KitTool struct {
	Name       string `json:"name"`
	Registered bool   `json:"registered"`
}

// Permission sources of a launch.
const (
	PermissionArgo        = "argo"         // Argo's default full permission
	PermissionProfileLow  = "profile_low"  // the profile's own lower permission switch
	PermissionProfileFull = "profile_full" // the profile's own full permission switch
	PermissionPicked      = "picked"       // a lower level picked at launch (FT8-03)
)

type KitPermission struct {
	Source string `json:"source"`
	// Args is the profile switch that decided a profile_* source.
	Args string `json:"args,omitempty"`
	// Level is the level of a picked source (workspace-shell, workspace, readonly).
	Level string `json:"level,omitempty"`
}

// RuleFile is one instruction file a native Claude session put into its
// context (FT77-01): only where, which kind and when, never the text.
type RuleFile struct {
	Path  string    `json:"path"`
	Kind  string    `json:"kind"` // Claude's memory type: User, Project, Local, AutoMem, Managed…
	Bytes int       `json:"bytes"`
	Read  time.Time `json:"read"`
}

// CodexRules is the AGENTS.md block Codex sent as its first user message:
// the directory it was built for and when. Codex records no file list; the
// files are found again by Codex's own lookup rules.
type CodexRules struct {
	Dir   string    `json:"dir"`
	Bytes int       `json:"bytes"`
	Read  time.Time `json:"read"`
}

type Runtime struct {
	LaunchID     string `json:"launch_id,omitempty"`
	PID          int    `json:"pid"`
	ProcessStart string `json:"process_start_ticks,omitempty"`
	// TerminalID records the ptyd terminal hosting this wrapper so terminal
	// scope checks keep enforcing the run's autonomy cap and team identity
	// even after _agent exits or execs the fallback shell.
	TerminalID string     `json:"terminal_id,omitempty"`
	Started    time.Time  `json:"started"`
	Exited     *time.Time `json:"exited,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Error      string     `json:"error,omitempty"`
	// EndReason is why this launch ended (UD-02), one of the End* values.
	// The _agent wrapper writes what it can see itself (exit, signal:N, oom,
	// hangup, ptyd_restart); loomd serve refines a hangup it caused or
	// observed (user_close, ptyd_restart) once the wrapper is gone. Empty
	// while the launch runs, and when nothing was recorded (a wrapper killed
	// before it could write).
	EndReason string `json:"end_reason,omitempty"`
	// EndMemory is the host's memory when the wrapper saw its CLI killed by
	// SIGKILL (FT47-04): the evidence behind oom, and the reading a plain
	// signal:9 is shown with.
	EndMemory *EndMemory `json:"end_memory,omitempty"`
	// EndedAt is when serve recorded EndReason: a wrapper killed with its
	// terminal (a reboot) never writes Exited.
	EndedAt *time.Time `json:"ended_at,omitempty"`
}

// EndTime is when the launch's end was recorded: the wrapper's exit, else
// when serve recorded the reason (a wrapper killed with its terminal); zero
// while it runs.
func (rt Runtime) EndTime() time.Time {
	switch {
	case rt.Exited != nil:
		return *rt.Exited
	case rt.EndedAt != nil:
		return *rt.EndedAt
	}
	return time.Time{}
}

// End reasons of a launch (Runtime.EndReason, and EndPTYDLost from its
// EndNote). A signal is "signal:N".
const (
	EndExit        = "exit"         // the CLI exited by itself
	EndHangup      = "hangup"       // the terminal hung up; the cause was not recorded
	EndUserClose   = "user_close"   // the user closed the Agent's terminal
	EndPTYDRestart = "ptyd_restart" // ptyd went away with the terminal
	// EndPTYDLost: the wrapper still runs, but under a ptyd this loomd does
	// not talk to (another ptyd protocol after an upgrade). Argo cannot reach
	// it; it has not ended by itself.
	EndPTYDLost = "ptyd_lost"
	// EndOOM: killed by SIGKILL while the host was short of memory
	// (EndMemory.Pressured); most likely the kernel's OOM killer.
	EndOOM = "oom"
)

// EndUserRestart: the user restarted the Agent (FT13-02); the same run is
// launched again on its session, so 「全部续接」 does not offer it.
const EndUserRestart = "user_restart"

// EndMemory is one reading of the host's memory (FT47-04). Either part is
// absent when it could not be read (no PSI in the kernel).
type EndMemory struct {
	// FullAvg60 is /proc/pressure/memory "full avg60", in percent.
	FullAvg60 *float64 `json:"full_avg60,omitempty"`
	// AvailablePercent is MemAvailable of MemTotal, in percent.
	AvailablePercent *float64 `json:"available_percent,omitempty"`
}

// OOMFullAvg60 is the memory pressure that makes a SIGKILL an oom: an idle
// or merely busy host reads 0.00; at 1% every task stalled on memory for
// 0.6 of the last 60 seconds, which only a host out of memory does.
const OOMFullAvg60 = 1.0

// Pressured reports the reading as evidence of an OOM kill. Without a
// cgroup of its own (D75) the host's PSI is the only witness.
func (m *EndMemory) Pressured() bool {
	return m != nil && m.FullAvg60 != nil && *m.FullAvg60 >= OOMFullAvg60
}

// EndSignal is the reason of a CLI killed by signal n.
func EndSignal(n int) string { return fmt.Sprintf("signal:%d", n) }

// endRank orders how much a reason says about the cause. serve only replaces
// a reason with a more specific one: nothing recorded or a hangup becomes
// user_close or a ptyd restart. exit and signal:N mean the CLI ended before
// any hangup, so nothing replaces them.
func endRank(r string) int {
	switch r {
	case "":
		return 0
	case EndHangup:
		return 1
	case EndPTYDRestart:
		return 2
	case EndUserClose:
		return 3
	}
	return 4
}

// EndRefines reports whether next may replace the recorded reason cur.
func EndRefines(cur, next string) bool { return endRank(next) > endRank(cur) }

// EndNote is serve's own note on one launch of a run (end_note.json): what it
// knows that the wrapper's runtime.json cannot say. serve is its only writer.
type EndNote struct {
	LaunchID string `json:"launch_id"`
	// LostAt: when serve found the launch's wrapper alive under another ptyd.
	LostAt *time.Time `json:"lost_at,omitempty"`
	// Dismissed: the user dismissed it in the restore bar, so 「全部续接」
	// does not offer it.
	Dismissed bool `json:"dismissed,omitempty"`
}

// End is the launch's end reason and time, with serve's note on the same
// launch: a launch still running but lost reads ptyd_lost from LostAt.
func (rt Runtime) End(note EndNote) (string, time.Time) {
	if at := rt.EndTime(); !at.IsZero() || rt.EndReason != "" {
		return rt.EndReason, at
	}
	if note.LaunchID != "" && note.LaunchID == rt.LaunchID && note.LostAt != nil {
		return EndPTYDLost, *note.LostAt
	}
	return "", time.Time{}
}

type Layout struct {
	MainPane      string `json:"main_pane"`
	DashboardPane string `json:"dashboard_pane"`
	RecordPane    string `json:"record_pane,omitempty"`
	RecordVisible bool   `json:"record_visible"`
	ActiveRun     string `json:"active_run,omitempty"`
	Mains         []Main `json:"mains,omitempty"`
	OverviewPane  string `json:"overview_pane,omitempty"`
	// SidebarWidth is the width the user dragged the sidebar to, 0 for the
	// default; WindowWidth is the window width the layout was last applied at.
	SidebarWidth int `json:"sidebar_width,omitempty"`
	WindowWidth  int `json:"window_width,omitempty"`
}

type Main struct {
	RunID         string `json:"run_id"`
	Name          string `json:"name"`
	Pane          string `json:"pane"`
	RecordPane    string `json:"record_pane,omitempty"`
	RecordVisible bool   `json:"record_visible,omitempty"`
}

// EntryOrigin marks native controls that can also occur as ordinary roles
// or quoted text. The zero value is an ordinary entry.
type EntryOrigin uint8

const (
	EntryHarness EntryOrigin = iota + 1
	EntryPersonaStop
	EntryPersonaRelay
)

// PromptRef identifies one real input, including a steer within a native
// turn. Entries in a snapshot share this immutable reference. Two anonymous
// inputs have distinct references even when their text and time coincide.
type PromptRef struct {
	ID       string // native rail ID, empty for an unindexed input
	Detached bool   // a control branch or a missing parent
}

type Entry struct {
	Time time.Time
	Role string
	Text string
	// NativeID is the message's identity in its native transcript (Claude's
	// record uuid, Codex's message/item id); empty when the record carries
	// no identity.
	NativeID string
	Owner    *PromptRef `json:"-"`
	// NativeOrder orders messages and tool steps even on a coarse CLI clock.
	NativeOrder uint64 `json:"-"`
	// Shared across snapshots. Only replace the pointer, never edit the record.
	answerRecord *AnswerRecord
	Images       []Image `json:"images,omitempty"`
	// Auto is set on a user turn Argo typed itself (MarkAutoTurns).
	Auto *AutoInput `json:"auto,omitempty"`
	// Truncated records an actual text cut, independently of a natural ellipsis.
	Truncated bool `json:"truncated,omitempty"`
	// Commentary is an assistant progress update, kept in the turn's process.
	Commentary bool `json:"-"`
	// NativeFinalAnswer records an explicit final-answer phase from Codex.
	NativeFinalAnswer bool `json:"-"`
	// UnindexedPrompt starts a real turn that has no place on the user rail.
	UnindexedPrompt bool        `json:"-"`
	Origin          EntryOrigin `json:"-"`
	// Interrupted is retained on the prompt after the agent moves on.
	Interrupted bool `json:"-"`
	// Call identifies a single invocation across snapshots. Its native
	// ID, timestamp and display text can all be reused.
	Call *ToolCall `json:"-"`
	// Failed marks a step whose latest call returned an error (FT7-03).
	Failed bool `json:"failed,omitempty"`
	// Ended marks a step whose latest call has a recorded result, so a step
	// that is neither Failed nor Ended is still running or never reported
	// (FT17-01: 通过 needs a result).
	Ended bool `json:"ended,omitempty"`
}

// AnswerRecord identifies the original Codex answer across replay.
type AnswerRecord struct {
	Start, End int64 // complete JSONL record, including its newline
	TurnID     string
	TextHash   string // SHA-256 bytes only when display text differs from the original
}

// AnswerRecord returns a copy. Its zero value denotes an entry without a range.
func (e *Entry) AnswerRecord() AnswerRecord {
	if e.answerRecord == nil {
		return AnswerRecord{}
	}
	return *e.answerRecord
}

func (e *Entry) SetAnswerRecord(r AnswerRecord) { e.answerRecord = &r }

type Image struct {
	Type string `json:"type"`
	// Data is omitted when a compact process response keeps only image
	// metadata (type, count and order); the full response still includes it.
	Data string `json:"data,omitempty"`
}

// maxEntryText bounds one entry's text.
const maxEntryText = 12000

type Agent struct {
	ID       string
	ParentID string
	Name     string
	Kind     string
	Status   Status
	StatusAt time.Time
	Started  time.Time // first native activity, for the team timeline
	Seen     time.Time // latest native record
	Task     string
	Source   string
	Entries  []Entry
	// ParentUnrecorded distinguishes a historical task's presentation under
	// the Lead from an observed delegation. It must not imply a parent/depth.
	ParentUnrecorded bool
	// UserTurns are the user's actual prompts in native order. Provider
	// parsers exclude harness-injected user records (system reminders, task
	// notifications, tool results, compaction summaries); the rail indexes
	// these, never assistant output or synthetic transcript machinery.
	UserTurns []Entry
	// Unindexed holds the latest prompt only while it has no rail position.
	Unindexed *Entry `json:"-"`
	// EarlierRevision changes only when a record updates a previous input.
	EarlierRevision int64 `json:"-"`
	// Activity is the latest native action: a command, an edited file or a
	// delegation. It is what the agent is doing while it is active.
	Activity   string
	ActivityAt time.Time
	// Steps are the latest native actions, oldest first, so the record view
	// shows how the agent got where it is between its messages.
	Steps []Entry
	// Effects are the agent's commands that act outside the machine or
	// cannot be undone, oldest first (FT4-03).
	Effects []Effect
	// Results are how the latest tool calls ended, oldest first: what each
	// did and whether it failed. 卡住检测 reads them for 「原地打转」 (FT7-03).
	Results []ToolResult
	Ask     *Ask // a question or permission request waiting for the user
	// Permission is a permission dialog waiting beside a question Ask: the
	// terminal shows such dialogs one at a time, so a key meant for the
	// question may answer it (BG1-02). Nil when Ask is itself the permission.
	Permission *Ask
	Background map[string]BackgroundTask // live background shell commands
	// Plan is the step list the agent itself wrote last (nil without one). It
	// stays until the agent writes another and belongs to this agent only: a
	// subagent's plan never joins its parent's.
	Plan *Plan
	// Interrupted marks a Done or Stopped turn that ended without the agent
	// finishing it (aborted, PTY exited, foreground went back to the shell).
	Interrupted bool
	// AutoContinueHeld records an explicit user stop across turns. A reply
	// acknowledging it can finish or fail without lifting the hold.
	AutoContinueHeld bool `json:"-"`
	// PTYInterrupted marks an unfinished turn settled only by loom:interrupted
	// (PTY exit / shell handoff) so exit finalization keeps it Stopped rather
	// than promoting it to Complete.
	PTYInterrupted bool `json:"-"`
	// Upstream marks a Failed status caused by the model service (429/503,
	// a truncated response), shown as 「上游出错」.
	Upstream bool
	// Quota marks a Failed status caused by an exhausted usage quota. It is
	// also upstream, but automatic 「继续」 cannot help until the quota resets,
	// so the card shows 「额度用尽」 instead.
	Quota bool
	// QuotaResetsAt is when the exhausted quota (or the account the error
	// names) is back: the status line's exhausted window, the time Claude's
	// message names, or a gateway's 「available again at 05:03 UTC」 /
	// 「expected to be available at …」 (FT100-03); zero when unknown.
	// Automatic 「继续」 may try once after it.
	QuotaResetsAt time.Time
	// FailKind says why a non-upstream failure needs the user: "model" (the
	// selected model does not exist or is not allowed), "policy" (the
	// model's safety policy refused the message), "invalid" (a 400). Its
	// FailNote is the card's Chinese sentence for it.
	FailKind string
	FailNote string
	// Cwd is the working directory the agent last reported (CwdChanged), so
	// paths and links follow the agent after it changes directory.
	Cwd string
	// Compacting is true between PreCompact and PostCompact.
	// CompactingAt is when the active compaction began (zero when not compacting).
	Compacting   bool
	CompactingAt time.Time
	// Effort is the reasoning/effort level the CLI last reported (e.g. "low",
	// "medium", "high", "xhigh", "max", "auto").
	Effort  string
	Usage   Usage
	Changes []Change // one entry per file, latest first
	// HookAt is the latest hook event for this agent. Hooks arrive while the
	// native transcript is still being written, so it is evidence of life
	// even when Seen is old (v1.22 卡住检测).
	HookAt time.Time
	// Open are the tool calls the agent started and has not finished, oldest
	// first (v1.22 卡住检测).
	Open []ToolCall
	// SCMBuilds are the remote builds the agent's own commands submitted,
	// oldest first, at most maxSCMBuilds. SCMBuilds and Lanes are filled only
	// by an extension's registered command reader.
	SCMBuilds []SCMBuild
	// Lanes are the environment lanes the agent read logs in, newest last, at
	// most maxLanes: the log pane offers them back.
	Lanes []LaneUse
	// Commands are the latest shell commands, oldest first, the same for
	// every CLI (FT48-02): Claude's Bash calls, Codex's CommandExecution.
	// They carry no output.
	Commands Commands
	// LastCheck is the latest test, build or lint command that returned
	// (FT29-03, providers.CheckLabel over Commands); nil before the first.
	LastCheck *CheckRun
	// WebSearch is what the agent's WebSearch results said about whether a
	// search really ran (FT101-01).
	WebSearch SearchStats
	// Profile is the profile a task member runs on, when it is not the
	// run's own; empty otherwise.
	Profile string
	// Wakeup is set while the turn's last tool call is Claude Code's
	// ScheduleWakeup (FT99-02): the agent agreed to come back by itself.
	// Another tool call, a user prompt or a failed schedule clears it.
	Wakeup *Wakeup
	// EphemeralEnvs are the ephemeral test environments the agent's CLI calls
	// named; EphemeralDeployed is true when a deploy or renew call went through.
	EphemeralEnvs     []EphemeralEnv
	EphemeralDeployed bool
	// Fallback is the CLI's latest switch to a fallback model (FT150-01);
	// zero once the primary model answers again.
	Fallback ModelFallback
	// Reply is a subagent's latest assistant message with text, raw as the
	// native record has it (FT70-03: what it handed back once it ended).
	Reply   string
	ReplyAt time.Time
	// Workflow is the Workflow run (wf_…) a member belongs to and Phase its
	// phase title there (FT99-01); both empty for other members.
	Workflow string
	Phase    string
}

// AwaitsSCMResult tells whether call submitted a build whose result is not
// read yet, so a parser only reads the outputs that matter.
func (a *Agent) AwaitsSCMResult(call string) bool {
	return slices.ContainsFunc(a.SCMBuilds, func(b SCMBuild) bool { return b.Call == call && b.Result == "" })
}

// SetSCMResult records how the call that submitted builds returned; the
// first result counts. version is kept only when the call submitted one build.
func (a *Agent) SetSCMResult(call, result, version string) {
	n := 0
	for _, b := range a.SCMBuilds {
		if b.Call == call {
			n++
		}
	}
	for i := range a.SCMBuilds {
		if b := &a.SCMBuilds[i]; b.Call == call && b.Result == "" {
			b.Result = result
			if n == 1 && result == SCMSubmitted {
				b.Version = version
			}
		}
	}
}

// LaneUse is one environment lane an agent's command named, with its service when known.
type LaneUse struct{ PSM, Env string }

const maxLanes = 5

// appendBounded appends x to s and keeps at most the latest max elements,
// shifting in place when full and clearing evicted tail slots so steady-state
// appends allocate nothing and release evicted references immediately.
func appendBounded[T any](s []T, x T, max int) []T {
	if max <= 0 {
		clear(s)
		return s[:0]
	}
	if len(s) < max {
		return append(s, x)
	}
	drop := len(s) - max + 1
	copy(s, s[drop:])
	s[max-1] = x
	clear(s[max:])
	return s[:max]
}

// AddLanes records lanes; one used again moves to the end.
func (a *Agent) AddLanes(uses []LaneUse) {
	for _, u := range uses {
		a.Lanes = slices.DeleteFunc(a.Lanes, func(x LaneUse) bool { return x == u })
		a.Lanes = appendBounded(a.Lanes, u, maxLanes)
	}
	if len(a.Lanes) > maxLanes {
		drop := len(a.Lanes) - maxLanes
		copy(a.Lanes, a.Lanes[drop:])
		clear(a.Lanes[maxLanes:])
		a.Lanes = a.Lanes[:maxLanes]
	}
}

// SCMBuild is a remote build an agent submitted itself, as an extension's
// command reader read it from the command (the parsers name no tool; nothing
// is recorded without a reader). loomd never runs it: it only follows the
// version listed for it afterwards. Type is the CLI's default when the command
// named none; Branch is "" then too.
type SCMBuild struct {
	Call                     string // native tool call id
	Repo, Branch, Type, Site string
	At                       time.Time
	// Result is "" until the command returned, then SCMSubmitted or
	// SCMRejected (BG209-01). Version is the version its output named, when
	// it named exactly one.
	Result, Version string
}

const (
	SCMSubmitted = "submitted" // returned without an error (or still running)
	SCMRejected  = "rejected"  // returned an error: nothing of it is followed
)

func (b SCMBuild) sameCommand(o SCMBuild) bool {
	return b.Call == o.Call && b.Repo == o.Repo && b.Branch == o.Branch && b.Type == o.Type && b.Site == o.Site
}

const maxSCMBuilds = 16

// AddSCMBuilds records the builds one tool call submitted; a call read again
// (a re-parsed record) adds nothing.
func (a *Agent) AddSCMBuilds(call string, at time.Time, builds []SCMBuild) {
	for _, b := range builds {
		b.Call, b.At = call, at
		if slices.ContainsFunc(a.SCMBuilds, b.sameCommand) {
			continue
		}
		a.SCMBuilds = appendBounded(a.SCMBuilds, b, maxSCMBuilds)
	}
	if len(a.SCMBuilds) > maxSCMBuilds {
		drop := len(a.SCMBuilds) - maxSCMBuilds
		copy(a.SCMBuilds, a.SCMBuilds[drop:])
		clear(a.SCMBuilds[maxSCMBuilds:])
		a.SCMBuilds = a.SCMBuilds[:maxSCMBuilds]
	}
}

// Command is one shell command an agent ran. Done is set once its result
// is known; Failed is that result (Claude's tool_result.is_error, Codex's
// exit code or failed status). A background start's result only says it
// started, so it stays running (Done false). ExitCode is set when the CLI reports one (Codex).
type Command struct {
	ID         string    // native call or item id
	Call       *ToolCall `json:"-"`
	Command    string
	Cwd        string
	Started    time.Time
	At         time.Time // when it ended; Started while it runs
	Duration   time.Duration
	ExitCode   *int
	Failed     bool
	Done       bool
	Background bool
}

// Commands is a command list, oldest first. Start bounds it for the Agent
// snapshot; a task's crosscheck appends without a bound (BG92-01).
type Commands []Command

const maxCommands = 64

// Start records a command; the oldest beyond maxCommands are dropped.
func (l *Commands) Start(c Command) {
	if c.At.IsZero() {
		c.At = c.Started
	}
	*l = appendBounded(*l, c, maxCommands)
}

// End records the result of the started command with that id and returns
// it, or nil when it is not (or no longer) in the list.
func (l Commands) End(id string, failed bool, code *int, at time.Time) *Command {
	for i := len(l) - 1; i >= 0; i-- {
		c := &l[i]
		if c.ID != id {
			continue
		}
		c.Done, c.Failed, c.ExitCode, c.At = true, failed, code, at
		if !c.Started.IsZero() && at.After(c.Started) {
			c.Duration = at.Sub(c.Started)
		}
		return c
	}
	return nil
}

// CheckRun is one finished test/build/lint command of an agent.
type CheckRun struct {
	Command  string
	Label    string // "go test", "make lint"
	OK       bool
	ExitCode *int // when the native record has one (Codex)
	At       time.Time
}

// Wakeup is when an agent said it comes back, and what for.
type Wakeup struct {
	At     time.Time
	Prompt string
	CallID string // the ScheduleWakeup call, whose result names the time
}

// ModelFallback is one native model_fallback record: the CLI answered with
// To because From was overloaded or not available (Trigger as the CLI wrote
// it: overloaded, server_error, …).
type ModelFallback struct {
	From, To, Trigger string
	At                time.Time
}

// Workflow is one run of Claude Code's Workflow tool (FT99-01): its phases,
// the phase its latest agent works in and how many agents ended.
type Workflow struct {
	ID      string // the run id, wf_…
	Name    string // the script's meta.name
	Status  string // WorkflowRunning, WorkflowCompleted, WorkflowKilled or WorkflowStopped
	Phases  []string
	Phase   int // 1-based phase of the latest started agent, 0 before any
	Agents  int
	Done    int
	Failed  int
	Started time.Time
	Updated time.Time // latest observed activity (journal/agent mtimes or state transitions)
}

// Workflow statuses: the run summary's own words, and stopped for a run
// whose CLI exited before it wrote one.
const (
	WorkflowRunning   = "running"
	WorkflowCompleted = "completed"
	WorkflowKilled    = "killed"
	WorkflowStopped   = "stopped"
)

// HookFailure is a failed run of the run's own Argo observer hook (FT68-01).
type HookFailure struct {
	Event  string
	At     time.Time
	Stderr string // the first 200 characters
}

// SearchStats counts WebSearch calls whose result reported how many searches
// the tool ran. Empty ones ran none: their text is the model's own writing.
type SearchStats struct {
	Known  int
	Empty  int
	Recent []Search // the latest maxSearches, oldest first
}

// Search is one WebSearch call with a known outcome.
type Search struct {
	ID  string // native tool use id
	At  time.Time
	Ran bool
}

const maxSearches = 20

// Unsearched marks the step of a WebSearch call that ran no search.
const Unsearched = "（没有真正搜索）"

// NoteSearch receives each resolved WebSearch invocation once.
func (a *Agent) NoteSearch(call *ToolCall, at time.Time, ran bool) {
	a.WebSearch.Known++
	a.WebSearch.Recent = appendBounded(a.WebSearch.Recent, Search{ID: call.ID, At: at, Ran: ran}, maxSearches)
	if ran {
		return
	}
	a.WebSearch.Empty++
	marked := ClipMasked(call.Activity, 160-utf8.RuneCountInString(Unsearched)) + Unsearched
	for i := len(a.Steps) - 1; i >= 0; i-- {
		if a.Steps[i].Call == call {
			a.Steps[i].Text = marked
			if i == len(a.Steps)-1 && a.ActivityAt.Equal(call.At) && a.Activity == call.Activity {
				a.Activity = marked
			}
			break
		}
	}
}

type BackgroundTask struct {
	Description string
	Started     time.Time
	// Output is the file the CLI writes the command's output to (Claude's
	// background Bash, FT120-01); "" when unknown or not one Argo trusts.
	Output string
}

// ToolCall identifies one invocation of a tool.
type ToolCall struct {
	ID       string // native tool use / call id; "" when the record has none
	Name     string
	Activity string // what it does, as Act describes it
	At       time.Time
	// Untimed marks a call that legitimately lasts as long as the work it
	// hands off (a member's assignment, a question to the user). It is shown
	// with its elapsed time but never becomes 「疑似卡住」.
	Untimed bool
	// Expect is how long the call says it may take (a Bash timeout, a
	// sleep, a wait's --timeout); it is suspected stuck only past Expect plus
	// a grace (EX1-02). Sleep is the sleep it starts with, for a countdown.
	Expect, Sleep time.Duration
}

// OpenTool records a started tool call.
func (a *Agent) OpenTool(c ToolCall) {
	for _, o := range a.Open {
		if c.ID != "" && o.ID == c.ID || c.ID == "" && o.Name == c.Name && o.At.Equal(c.At) {
			return
		}
	}
	c.Activity = ClipMasked(OneLine(c.Activity), 160)
	a.Open = appendBounded(a.Open, c, maxOpen)
}

// CloseTool records that a tool call returned; without an id it closes the
// oldest open call of that name.
func (a *Agent) CloseTool(id, name string) {
	for i, o := range a.Open {
		if id != "" && o.ID == id || id == "" && o.Name == name {
			copy(a.Open[i:], a.Open[i+1:])
			a.Open[len(a.Open)-1] = ToolCall{}
			a.Open = a.Open[:len(a.Open)-1]
			return
		}
	}
}

// SettleTools drops the calls started up to at: the turn they belong to is
// over (it ended, or a new prompt started the next one).
func (a *Agent) SettleTools(at time.Time) {
	if len(a.Open) == 0 {
		return
	}
	n := 0
	for _, o := range a.Open {
		if o.At.After(at) {
			a.Open[n] = o
			n++
		}
	}
	clear(a.Open[n:])
	a.Open = a.Open[:n]
}

const maxOpen = 32

// Ask is a native question or permission request still waiting for the user.
type Ask struct {
	ID      string // native tool/call id; hook time identifies events without one
	Kind    string // "question" or "permission"
	Text    string
	Options []string
	// OptionNotes is the description written under each option, in option
	// order ("" where one has none); nil when no option has one.
	OptionNotes []string
	// OptionPreviews is the multi-line preview written for each option, in
	// option order ("" where one has none); nil when no option has one.
	OptionPreviews []string `json:"optionPreviews,omitempty"`
	// Multi: the first question takes several options (Claude multiSelect).
	// Preview: a single-select first question whose options carry a preview
	// (Claude renders another dialog for it). Questions: how many questions
	// the request asks; 0 means one.
	Multi     bool
	Preview   bool
	Questions int
	// Risk marks a permission request that would act outside the machine
	// ("external") or cannot be undone ("destructive", which includes writing
	// outside the project); "" otherwise. Text already names it.
	Risk string
	// Items holds every question of a request that asks several, in order
	// (Items[0] repeats the fields above); nil for one question (FT76-04).
	Items []AskItem
	// Async: the agent asked and kept working (Codex
	// request_user_input_async). Measured on Codex 0.163 (FT104-03): no
	// dialog opens; while the turn runs the TUI lists it under 「? 1
	// question · shift+← to answer」, and once the turn ends the entry is
	// gone and an answer is an ordinary new message.
	Async bool
	// Plan is the tool_use id of the ExitPlanMode call a plan approval
	// belongs to; its input.plan stays in the native transcript (FT76-01).
	Plan string
	At   time.Time
}

// AsyncItem returns the first unanswered question and the number still in
// Codex's follow-up panel. The native item IDs retain their original index.
func (a *Ask) AsyncItem() (item AskItem, index, remaining int) {
	if len(a.Items) == 0 {
		return AskItem{Text: a.Text, Options: a.Options, OptionNotes: a.OptionNotes}, 0, 1
	}
	for i, q := range a.Items {
		if !q.Answered {
			if remaining == 0 {
				item, index = q, i
			}
			remaining++
		}
	}
	return
}

// AskItem is one question of a request that asks several.
type AskItem struct {
	Answered       bool // native Codex async reply for this exact item
	Text           string
	Options        []string
	OptionNotes    []string
	OptionPreviews []string `json:"optionPreviews,omitempty"`
	Multi          bool
	Preview        bool
}

// Usage is an agent's latest native token accounting.
type Usage struct {
	Context     int // tokens in the context window at the latest model call: Claude counts its input side (input, cache read and write), as Claude Code does; Codex its total_tokens
	Window      int // the model's context window; 0 when the record omits it
	Compactions int
	// CompactionNote explains why Compactions is unknown (-1), e.g. the
	// bounded first scan of an over-large transcript; "" when the count is
	// known or the source does not scan for it.
	CompactionNote string
	At             time.Time
	Telemetry      *TelemetryUsage // session OTLP accounting, separate from context tokens
	// ByModel is the matching billing breakdown, private to the server.
	ByModel UsageByModel `json:"-"`
	// Cache is the session's prompt-cache health from Claude Code's
	// statusLine or Codex's token_count totals; nil without either.
	Cache *PromptCache
	// Limits are the account's usage limits (five_hour, seven_day, spend),
	// from the statusLine or Codex's rate_limits.
	Limits []Limit
	// Source is "statusline" when Context and Window came from the
	// statusLine rather than the native record, "codex" when from a Codex
	// token_count (Telemetry and Cache then come from its totals too).
	Source string
	// Model is the current model named by the CLI (statusLine model.id or a
	// native record). Codex picker changes apply before the next call; "" is unknown.
	Model string
	// Recache is what the latest resume of the session reported (FT149-03);
	// nil when the session was not resumed or the CLI did not say.
	Recache *Recache
}

// Recache is what Claude Code's SessionStart(resume) hook says about the
// resumed session (2.1.251+): how long it sat idle, the context it brings
// back and whether the prompt cache likely expired, i.e. the first message
// re-caches that context. A field the CLI did not send stays nil (Tokens 0).
// It is served as is in the Agent's usage and the 「全部续接」 list.
type Recache struct {
	At      time.Time `json:"at"`
	Idle    *int      `json:"idleSeconds,omitempty"` // seconds_since_last_response
	Tokens  int       `json:"tokens,omitempty"`      // context_tokens
	Expired *bool     `json:"expired,omitempty"`     // prompt_cache_likely_expired
	USD     *float64  `json:"usd,omitempty"`         // estimated_cache_write_usd
}

// PromptCache is Claude Code's statusLine prompt_cache.
type PromptCache struct {
	Warm      bool
	Observed  bool    // any response reported cache tokens
	HitRatio  float64 // session cache_read share of input, 0-1; -1 unknown
	Requests  int
	Misses    int
	MissCause string // the latest diagnosed miss cause
	ExpiresAt time.Time
}

// Limit is one usage limit window.
type Limit struct {
	Kind     string  // five_hour, seven_day, spend
	Percent  float64 // used, 0-100 (above 100 once a spend limit is exceeded)
	ResetsAt time.Time
	Minutes  int // the window length, 0 when not reported
}

// Change is one file an agent created, edited or deleted, summed over edits.
type Change struct {
	Path    string
	Kind    string // add, update, delete
	Added   int
	Removed int
	Edits   int
	At      time.Time
}

const maxChanges = 400

// AddChange merges an edit into the per-file list, keeping the latest first.
func AddChange(changes []Change, c Change) []Change {
	for i := range changes {
		if changes[i].Path != c.Path {
			continue
		}
		merged := changes[i]
		merged.Added += c.Added
		merged.Removed += c.Removed
		merged.Edits++
		if c.Kind == "delete" || merged.Kind == "delete" {
			merged.Kind = c.Kind
		}
		if c.At.After(merged.At) {
			merged.At = c.At
		}
		copy(changes[1:i+1], changes[:i])
		changes[0] = merged
		return changes
	}
	c.Edits = 1
	if len(changes) < maxChanges {
		changes = append(changes, Change{})
		copy(changes[1:], changes[:len(changes)-1])
		changes[0] = c
		return changes
	}
	copy(changes[1:maxChanges], changes[:maxChanges-1])
	changes[0] = c
	clear(changes[maxChanges:])
	return changes[:maxChanges]
}

// MoveChange records a file the agent renamed from one path to c.Path: its
// earlier changes follow the file, and a file the agent added stays added.
func MoveChange(changes []Change, from string, c Change) []Change {
	c.Kind = "move"
	var before *Change
	for i := range changes {
		if changes[i].Path == from {
			old := changes[i]
			before = &old
			copy(changes[i:], changes[i+1:])
			changes[len(changes)-1] = Change{}
			changes = changes[:len(changes)-1]
			break
		}
	}
	if before != nil {
		if before.Kind == "add" {
			c.Kind = "add"
		}
		c.Added += before.Added
		c.Removed += before.Removed
	}
	changes = AddChange(changes, c)
	if before != nil {
		changes[0].Edits += before.Edits
	}
	return changes
}

// Note records that the agent did something at a native record time.
func (a *Agent) Note(at time.Time) {
	if at.After(a.Seen) {
		a.Seen = at
	}
}

// NoteHook records a hook event as evidence that the agent is alive.
func (a *Agent) NoteHook(at time.Time) {
	if at.After(a.HookAt) {
		a.HookAt = at
	}
}

// Act records the agent's latest native action.
func (a *Agent) Act(text string, at time.Time) {
	a.ActTool(nil, text, at)
}

// ActTool keeps separate invocations even when their activity labels coincide.
func (a *Agent) ActTool(call *ToolCall, text string, at time.Time) {
	text = OneLine(text)
	if text == "" || call == nil && at.Before(a.ActivityAt) {
		return
	}
	text = ClipMasked(text, 160)
	if !at.Before(a.ActivityAt) {
		a.Activity, a.ActivityAt = text, at
	}
	if call != nil {
		call.Activity, call.At = text, at
	} else if n := len(a.Steps); n > 0 && a.Steps[n-1].Call == nil && a.Steps[n-1].Text == text {
		return // polling the same action again is not a new step
	}
	a.Steps = appendBounded(a.Steps, Entry{Time: at, Role: "step", Text: text, Call: call}, MaxSteps)
}

// MaxSteps bounds the actions each agent keeps; the snapshot holds every
// member of a team, so this stays small.
const MaxSteps = 60

// Effect is one command with an outside or irreversible effect.
type Effect struct {
	ID     string // stable command identity; replays of the same call update it
	At     time.Time
	Kind   string // "external" or "destructive"
	What   string // what it does, e.g. 强制推送
	Text   string // the command, secrets masked and clipped
	Failed bool   // the call returned an error
}

// maxEffects bounds the effects each agent keeps.
const maxEffects = 50

// AddEffect records an effect once per call id.
func (a *Agent) AddEffect(e Effect) {
	for i := range a.Effects {
		if e.ID != "" && a.Effects[i].ID == e.ID {
			a.Effects[i] = e
			return
		}
	}
	a.Effects = appendBounded(a.Effects, e, maxEffects)
}

// FailEffect marks the effect of call id as failed.
func (a *Agent) FailEffect(id string) {
	for i := range a.Effects {
		if id != "" && a.Effects[i].ID == id {
			a.Effects[i].Failed = true
		}
	}
}

// ToolResult is how one tool call ended.
type ToolResult struct {
	Call *ToolCall `json:"-"`
	Text string    // the call's activity, as Act describes it
	// Action tells apart calls that Text describes alike (「看 git diff」 for
	// every git diff): an opaque key of what the call was given, its
	// arguments and directory (ActionKey). 原地打转 counts the failures of one
	// action, not of one wording. Empty: the call is known by Text alone.
	Action string
	At     time.Time
	Failed bool
	// Wait marks a call that waits or polls (sleep N; grep -q …): its
	// failure means "not yet", not a broken attempt.
	Wait bool
	// Error is what a failed call said, in one line (FT129-01).
	Error string
	// Dispatch marks a call that hands out work (a subagent, a Workflow, a background
	// task started or sent a message): it ends a 巡视 (FT173-01).
	Dispatch bool
}

// ActionKey is the Action of a call made of parts (its arguments, its
// directory): equal parts give equal keys. It is a digest, so a command line
// with a secret in it is never kept.
func ActionKey(parts ...string) string {
	h := fnv.New64a()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return strconv.FormatUint(h.Sum64(), 36)
}

// Result records how a call ended and marks the corresponding step.
func (a *Agent) Result(r ToolResult) {
	r.Text = ClipMasked(OneLine(r.Text), 160)
	r.Error = ClipMasked(OneLine(r.Error), 200)
	if r.Text == "" {
		return
	}
	a.Results = appendBounded(a.Results, r, MaxResults)
	a.EndStep(r)
}

// Matches uses the activity label only for providers without invocation references.
func (r ToolResult) Matches(call *ToolCall, text string) bool {
	return r.Call == call && (call != nil || r.Text == text)
}

// EndStep also updates a historical copy after the live step was evicted.
func (a *Agent) EndStep(r ToolResult) {
	for i := len(a.Steps) - 1; i >= 0; i-- {
		if s := &a.Steps[i]; r.Matches(s.Call, s.Text) {
			s.Failed, s.Ended = r.Failed, true
			return
		}
	}
}

// MaxResults bounds the results each agent keeps: enough for a 30-minute
// loop between other calls.
const MaxResults = 64

// Clone copies an agent so later native records cannot change the copy.
func (a Agent) Clone() Agent {
	if len(a.Background) == 0 {
		a.Background = nil
	} else {
		background := make(map[string]BackgroundTask, len(a.Background))
		for id, task := range a.Background {
			background[id] = task
		}
		a.Background = background
	}
	a.Usage.ByModel = slices.Clone(a.Usage.ByModel)
	if a.Usage.Telemetry != nil {
		tel := *a.Usage.Telemetry
		if tel.LastError != nil {
			le := *tel.LastError
			tel.LastError = &le
		}
		a.Usage.Telemetry = &tel
	}
	a.Entries = slices.Clone(a.Entries)
	a.UserTurns = slices.Clone(a.UserTurns)
	if a.Unindexed != nil {
		p := *a.Unindexed
		a.Unindexed = &p
	}
	for i := range a.Entries {
		if len(a.Entries[i].Images) > 0 {
			a.Entries[i].Images = slices.Clone(a.Entries[i].Images)
		}
	}
	for i := range a.UserTurns {
		if len(a.UserTurns[i].Images) > 0 {
			a.UserTurns[i].Images = slices.Clone(a.UserTurns[i].Images)
		}
	}
	a.Steps = slices.Clone(a.Steps)
	a.Effects = slices.Clone(a.Effects)
	a.Results = slices.Clone(a.Results)
	a.Changes = slices.Clone(a.Changes)
	a.Open = slices.Clone(a.Open)
	a.SCMBuilds = slices.Clone(a.SCMBuilds)
	a.Lanes = slices.Clone(a.Lanes)
	a.WebSearch.Recent = slices.Clone(a.WebSearch.Recent)
	a.EphemeralEnvs = slices.Clone(a.EphemeralEnvs)
	a.Commands = slices.Clone(a.Commands)
	if a.Ask != nil {
		ask := *a.Ask
		ask.Options = slices.Clone(ask.Options)
		ask.OptionNotes = slices.Clone(ask.OptionNotes)
		ask.OptionPreviews = slices.Clone(ask.OptionPreviews)
		if ask.Items != nil {
			ask.Items = slices.Clone(ask.Items)
			for i := range ask.Items {
				ask.Items[i].Options = slices.Clone(ask.Items[i].Options)
				ask.Items[i].OptionNotes = slices.Clone(ask.Items[i].OptionNotes)
				ask.Items[i].OptionPreviews = slices.Clone(ask.Items[i].OptionPreviews)
			}
		}
		a.Ask = &ask
	}
	return a
}

type Task struct {
	ID          string
	DisplayID   string
	Title       string
	Description string
	Owner       string
	Status      Status
	StatusAt    time.Time
	BlockedBy   []string
	StateReason string
	ContentNote string
	Entries     []Entry
}

func SetAgentStatus(a *Agent, status Status, at time.Time) {
	if status == Active && !at.IsZero() && (a.Started.IsZero() || at.Before(a.Started)) {
		a.Started = at
	}
	if !at.Before(a.StatusAt) {
		a.Status = status
		a.StatusAt = at
		a.Interrupted, a.PTYInterrupted, a.Upstream, a.Quota = false, false, false, false
		a.QuotaResetsAt, a.FailKind, a.FailNote = time.Time{}, "", ""
		if status != Active {
			a.SettleTools(at) // the turn ended: nothing it started still runs
		}
	}
}

func SetTaskStatus(t *Task, status Status, at time.Time) {
	if !at.Before(t.StatusAt) {
		t.Status = status
		t.StatusAt = at
	}
}

// OwnsRunner identifies members that execute outside the lead's CLI process.
func (a Agent) OwnsRunner() bool {
	return strings.HasPrefix(a.Kind, ExternalKind) || strings.HasPrefix(a.Kind, "task:")
}

// ExternalKind prefixes the Kind of a member a `<cli>-task` runner keeps
// ("external:<cli>").
const ExternalKind = "external:"

// MemberRetention describes a projected roster, not a count of persistent
// tasks on disk. Total/Retained count latest task families and native members,
// excluding the lead; OmittedHistory counts omitted older task executions.
// Nil on Snapshot means no member was pruned in that load.
type MemberRetention struct {
	Total          int `json:"total"`
	Retained       int `json:"retained"`
	OmittedHistory int `json:"omittedHistory"`
}

type Snapshot struct {
	Agents   []Agent
	Tasks    []Task
	Warnings []string
	Source   string
	Observed bool
	// MemberRetention is the coverage of this load after history pruning.
	MemberRetention *MemberRetention
	// PrunedUsage retains non-overlapping token/model usage of ended members
	// pruned by pruneTombstones so whole-tree rollups stay exact past 128 items.
	PrunedUsage *Usage `json:"-"`
	// ProcessExited distinguishes wrapper-exit evidence from a native turn
	// error, so observers can attribute a PTY restart before forgetting it.
	ProcessExited bool `json:"-"`
	// ExitCode, EndReason and EndMemory are the exited launch's record
	// (UD-02, FT47-04); Launched and Ended its process times (Ended zero
	// while it runs).
	ExitCode  *int       `json:"-"`
	EndReason string     `json:"-"`
	EndMemory *EndMemory `json:"-"`
	Launched  time.Time  `json:"-"`
	Ended     time.Time  `json:"-"`
	// Cleared is when /clear started the run's current native session (Claude
	// SessionStart source=clear, FT118-04); zero for a session begun otherwise.
	Cleared time.Time
	// Title is the native session title (Claude custom/ai title, Codex thread
	// name); empty when the native records have none.
	Title string
	// TitleManual is true when Title is the user's own /rename in the CLI, which
	// is shown as typed instead of in the automatic form.
	TitleManual bool
	// Created is the native session's first recorded instant, for the title's
	// creation date. It stays the original creation day across resume; zero
	// means the records do not carry a trustworthy creation time.
	Created time.Time
	Updated time.Time
	// Rules are the instruction files the session read, last read per path
	// (Claude); CodexRules is Codex's AGENTS.md block (FT77-01).
	Rules      []RuleFile  `json:"-"`
	CodexRules *CodexRules `json:"-"`
	// AutoInputs are the prompts Argo typed into the run itself, oldest
	// first (FT50-01); the lead's matching UserTurns carry Auto.
	AutoInputs []AutoInput `json:"-"`
	// Revision changes whenever the native inputs behind the snapshot do, so
	// an unchanged snapshot is recognised without serializing it.
	Revision string `json:"-"`
	// HookFailure is the latest failure of this launch's Argo hook that no
	// later hook event answered: state, permission asks and completion
	// notices may be wrong while it is set (FT68-01).
	HookFailure *HookFailure `json:"-"`
	// UserHookFailures counts failures of the user's own hooks since launch.
	UserHookFailures int `json:"-"`
	// Workflows are the session's Workflow runs, oldest first (FT99-01).
	Workflows []Workflow `json:"-"`
	// IdlePromptAt is the latest root Notification(idle_prompt) timestamp, used
	// with live screen corroboration to clear stale waiting asks.
	IdlePromptAt time.Time `json:"-"`
}

func isCleanUTF8(s string) bool {
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b < 0x20 && b != '\n' && b != '\t' || b == 0x7f {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
		i += size
	}
	return true
}

// Clean removes terminal controls from native history before it reaches a TUI.
// CLI terminal output itself is rendered by tmux and never passed through this.
func Clean(s string) string {
	if isCleanUTF8(s) {
		return s // most history is already clean, and rebuilding it is costly
	}
	return strip(s)
}

// CleanWithSpans also tracks unchanged source spans in the cleaned text.
// Spans address the UTF-8-normalized input, are ordered and non-overlapping;
// a span touched by a deletion becomes {-1, -1}.
func CleanWithSpans(s string, spans [][2]int) (string, [][2]int) {
	if len(spans) == 0 {
		return Clean(s), spans
	}
	mapped := slices.Clone(spans)
	if isCleanUTF8(s) {
		return s, mapped
	}
	index, removed := 0, 0
	shift := func() {
		mapped[index][0] -= removed
		mapped[index][1] -= removed
		index++
	}
	text := stripObserved(s, func(at, n int) {
		start, end := at+removed, at+removed+n
		for index < len(spans) && spans[index][1] <= start {
			shift()
		}
		for index < len(spans) && spans[index][0] < end {
			mapped[index] = [2]int{-1, -1}
			index++
		}
		removed += n
	})
	for index < len(spans) {
		shift()
	}
	return text, mapped
}

// strip rebuilds s without terminal controls, whole escape sequences included.
func strip(s string) string {
	return stripObserved(s, nil)
}

// nextValidRune decodes the next rune in s matching strings.ToValidUTF8(s, "\uFFFD"):
// consecutive invalid UTF-8 bytes collapse into a single U+FFFD, while literal
// 3-byte U+FFFD stays distinct.
func nextValidRune(s string, i int) (rune, int) {
	if b := s[i]; b < utf8.RuneSelf {
		return rune(b), i + 1
	}
	r, size := utf8.DecodeRuneInString(s[i:])
	if r != utf8.RuneError || size != 1 {
		return r, i + size
	}
	j := i + 1
	for j < len(s) {
		if s[j] < utf8.RuneSelf {
			break
		}
		nr, nsize := utf8.DecodeRuneInString(s[j:])
		if nr != utf8.RuneError || nsize != 1 {
			break
		}
		j++
	}
	return utf8.RuneError, j
}

func stripObserved(s string, removed func(at, n int)) string {
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		c, next := nextValidRune(s, i)
		i = next
		if c == 0x1b {
			n := 1
			if i < len(s) {
				c2, next2 := nextValidRune(s, i)
				i = next2
				n += utf8.RuneLen(c2)
				if c2 == '[' {
					for i < len(s) {
						cr, nr := nextValidRune(s, i)
						i = nr
						n += utf8.RuneLen(cr)
						if cr >= 0x40 && cr <= 0x7e {
							break
						}
					}
				} else if c2 == ']' || c2 == 'P' || c2 == '_' || c2 == '^' {
					for i < len(s) {
						cr, nr := nextValidRune(s, i)
						i = nr
						n += utf8.RuneLen(cr)
						if cr == 7 {
							break
						}
						if cr == 0x1b && i < len(s) && s[i] == '\\' {
							i++
							n++
							break
						}
					}
				}
			}
			if removed != nil {
				removed(out.Len(), n)
			}
			continue
		}
		if c == '\n' || c == '\t' {
			out.WriteByte(byte(c))
			continue
		}
		if c < utf8.RuneSelf {
			if c < 0x20 || c == 0x7f {
				if removed != nil {
					removed(out.Len(), 1)
				}
				continue
			}
			out.WriteByte(byte(c))
			continue
		}
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			if removed != nil {
				removed(out.Len(), utf8.RuneLen(c))
			}
			continue
		}
		out.WriteRune(c)
	}
	return out.String()
}

// isOneLineClean reports whether s is already valid UTF-8, free of terminal
// controls/Cf characters and non-ASCII spaces, and has no leading, trailing,
// or consecutive spaces — so OneLine(s) == s with zero allocations.
func isOneLineClean(s string) bool {
	if s == "" {
		return true
	}
	if s[0] == ' ' || s[len(s)-1] == ' ' {
		return false
	}
	prevSpace := false
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b < 0x20 || b == 0x7f {
				return false
			}
			if b == ' ' {
				if prevSpace {
					return false
				}
				prevSpace = true
			} else {
				prevSpace = false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
		prevSpace = false
		i += size
	}
	return true
}

func OneLine(s string) string {
	if isOneLineClean(s) {
		return s
	}
	clean := Clean(s)
	trimmed := strings.TrimFunc(clean, unicode.IsSpace)
	if trimmed == "" {
		return ""
	}
	outLen := 0
	needBuild := false
	inSpace := false
	for i := 0; i < len(trimmed); {
		if b := trimmed[i]; b < utf8.RuneSelf {
			if b == ' ' {
				if inSpace {
					needBuild = true
				} else {
					inSpace = true
					outLen++
				}
				i++
				continue
			}
			if b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r' {
				needBuild = true
				if !inSpace {
					inSpace = true
					outLen++
				}
				i++
				continue
			}
			inSpace = false
			outLen++
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(trimmed[i:])
		if unicode.IsSpace(r) {
			needBuild = true
			if !inSpace {
				inSpace = true
				outLen++
			}
		} else {
			inSpace = false
			outLen += size
		}
		i += size
	}
	if !needBuild {
		if len(s)-len(trimmed) > 256 && len(trimmed)*2 < len(s) {
			return strings.Clone(trimmed)
		}
		return trimmed
	}
	var b strings.Builder
	b.Grow(outLen)
	start := -1
	for i := 0; i < len(trimmed); {
		if c := trimmed[i]; c < utf8.RuneSelf {
			if c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r' {
				if start >= 0 {
					if b.Len() > 0 {
						b.WriteByte(' ')
					}
					b.WriteString(trimmed[start:i])
					start = -1
				}
				i++
				continue
			}
			if start < 0 {
				start = i
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(trimmed[i:])
		if unicode.IsSpace(r) {
			if start >= 0 {
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(trimmed[start:i])
				start = -1
			}
		} else if start < 0 {
			start = i
		}
		i += size
	}
	if start >= 0 {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(trimmed[start:])
	}
	return b.String()
}

// nextCleanRune advances *pos through s, skipping terminal escape sequences,
// control characters (other than \n and \t), and Unicode Cf format characters
// identically to strip(), and returns the next kept rune.
func nextCleanRune(s string, pos *int) (rune, bool) {
	i := *pos
	for i < len(s) {
		c, next := nextValidRune(s, i)
		i = next
		if c == 0x1b {
			if i < len(s) {
				c2, next2 := nextValidRune(s, i)
				i = next2
				if c2 == '[' {
					for i < len(s) {
						cr, nr := nextValidRune(s, i)
						i = nr
						if cr >= 0x40 && cr <= 0x7e {
							break
						}
					}
				} else if c2 == ']' || c2 == 'P' || c2 == '_' || c2 == '^' {
					for i < len(s) {
						cr, nr := nextValidRune(s, i)
						i = nr
						if cr == 7 {
							break
						}
						if cr == 0x1b && i < len(s) && s[i] == '\\' {
							i++
							break
						}
					}
				}
			}
			continue
		}
		if c == '\n' || c == '\t' {
			*pos = i
			return c, true
		}
		if c < utf8.RuneSelf {
			if c < 0x20 || c == 0x7f {
				continue
			}
			*pos = i
			return c, true
		}
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			continue
		}
		*pos = i
		return c, true
	}
	*pos = i
	return 0, false
}

// OneLineBounded is OneLine(s) clipped to max runes, stopping scanning the
// input as soon as the cleaned, whitespace-collapsed prefix exceeds max runes.
// The result is byte-identical to Clip(OneLine(s), max); max < 1 returns "".
func OneLineBounded(s string, max int) string {
	if max < 1 {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(s), max*2+4))
	runes := 0
	cutBytes := 0
	inField := false
	pendSpace := false
	i := 0
	for {
		r, ok := nextCleanRune(s, &i)
		if !ok {
			break
		}
		if unicode.IsSpace(r) {
			if inField {
				inField = false
				pendSpace = true
			}
			continue
		}
		if pendSpace {
			if runes+2 > max {
				if runes == max-1 {
					return b.String() + "…"
				}
				return b.String()[:cutBytes] + "…"
			}
			b.WriteByte(' ')
			runes++
			if runes == max-1 {
				cutBytes = b.Len()
			}
			pendSpace = false
		}
		inField = true
		runes++
		if runes > max {
			return b.String()[:cutBytes] + "…"
		}
		b.WriteRune(r)
		if runes == max-1 {
			cutBytes = b.Len()
		}
	}
	return b.String()
}

// unclean reports a rune Clean drops: a terminal control other than a line
// break or tab, or an invisible format character.
func unclean(c rune) bool {
	if c < utf8.RuneSelf {
		return c < 0x20 && c != '\n' && c != '\t' || c == 0x7f
	}
	return unicode.IsControl(c) || unicode.Is(unicode.Cf, c)
}

func Clip(s string, max int) string {
	if max < 1 {
		if s == "" {
			return ""
		}
		return ""
	}
	if len(s) <= max {
		return s
	}
	end := 0
	cut := 0
	runes := 0
	for end < len(s) {
		if runes == max-1 {
			cut = end
		}
		if runes == max {
			// At least max+1 runes exist in s.
			return string([]rune(s[:cut])) + "…"
		}
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
		runes++
	}
	return s
}

// ClipMasked is Clip for record text that leaves Argo later: a cut that has
// to happen masks credentials first, since a token cut short is too short
// for redact.Text to recognise afterwards (BG450-01). Text that fits is kept
// as recorded; the outgoing paths mask it whole.
func ClipMasked(s string, max int) string {
	text, _ := ClipMaskedWithSpans(s, max, nil)
	return text
}

// ClipMaskedWithSpans preserves only source spans untouched by masking.
// The caller still confirms complete spans against the clipped output.
func ClipMaskedWithSpans(s string, max int, spans [][2]int) (string, [][2]int) {
	if max >= 0 && len(s) <= max {
		return s, spans
	}
	if max >= 0 {
		end, runes := 0, 0
		fits := true
		for end < len(s) {
			if runes == max {
				fits = false
				break
			}
			_, size := utf8.DecodeRuneInString(s[end:])
			end += size
			runes++
		}
		if fits {
			return s, spans
		}
	}
	s, spans = redact.TextWithSpans(s, spans)
	return Clip(s, max), spans
}

// LatestPrompt includes real inputs omitted from the numbered rail.
func (a *Agent) LatestPrompt() *Entry {
	if a.Unindexed != nil {
		return a.Unindexed
	}
	if n := len(a.UserTurns); n > 0 {
		return &a.UserTurns[n-1]
	}
	return nil
}

// BelongsTo uses the native parser's decision when available. Entries
// without ownership information (such as hook records) retain time order.
func (e *Entry) BelongsTo(prompt *Entry) bool {
	if e.Owner == nil {
		return prompt == nil || !e.Time.Before(prompt.Time)
	}
	if prompt == nil {
		return !e.Owner.Detached && e.Owner.ID == ""
	}
	return e.Owner == prompt.Owner
}

// LastTurnNote returns the latest non-blank assistant entry written since the
// agent's latest real user prompt without allocating a TurnNotes slice.
func LastTurnNote(a *Agent) (Entry, bool) {
	if a == nil {
		return Entry{}, false
	}
	prompt := a.LatestPrompt()
	for i := len(a.Entries) - 1; i >= 0; i-- {
		e := &a.Entries[i]
		if e.Role == "assistant" && e.BelongsTo(prompt) && strings.TrimSpace(e.Text) != "" {
			return *e, true
		}
	}
	return Entry{}, false
}

// TurnNotes are the assistant texts an agent wrote since its latest real
// user prompt, oldest first: what it says during the turn now running (a
// Codex commentary, a Claude text block between tool calls). FT97-01's 「说」
// line and the hand-off's 「做到哪了」 (FT98-01) both read it.
func TurnNotes(a Agent) []Entry {
	prompt := a.LatestPrompt()
	var out []Entry
	for i := range a.Entries {
		e := &a.Entries[i]
		if e.Role == "assistant" && e.BelongsTo(prompt) && strings.TrimSpace(e.Text) != "" {
			out = append(out, *e)
		}
	}
	return out
}

// AddUserTurn records one genuine user prompt. A native message id is
// required so repeated text keeps separate rail entries and snapshots stay
// idempotent; records without one are not indexed.
func AddUserTurn(turns []Entry, e Entry) []Entry {
	e.Role = "user"
	e = clipEntry(e)
	if e.NativeID == "" || (strings.TrimSpace(e.Text) == "" && len(e.Images) == 0) {
		return turns
	}
	for i := range turns {
		if turns[i].NativeID == e.NativeID {
			// A message with several text blocks is one user turn. Keep the
			// first non-empty text and merge any images seen later.
			if turns[i].Text == "" && e.Text != "" {
				turns[i].Text = e.Text
				turns[i].Truncated = e.Truncated
			}
			for _, img := range e.Images {
				if !slices.Contains(turns[i].Images, img) { // replay must be idempotent
					turns[i].Images = append(turns[i].Images, img)
				}
			}
			return turns
		}
	}
	e.Owner = &PromptRef{ID: e.NativeID}
	return appendBounded(turns, e, MaxUserTurns)
}

// MaxEntries bounds the assistant/user entry window each agent keeps; readers
// that need an exact answer must tell a complete window from a truncated one.
const MaxEntries = 100

// MaxUserTurns bounds the genuine prompt window each agent keeps.
const MaxUserTurns = 100

// RetainTurn collects already clipped entries for one requested historical
// prompt, with the same limits as the live parser.
func (a *Agent) RetainTurn(entries, steps []Entry) {
	for _, e := range entries {
		a.Entries = appendBounded(a.Entries, e, MaxEntries)
	}
	for _, s := range steps {
		a.Steps = appendBounded(a.Steps, s, MaxSteps)
	}
}

func AddEntry(entries []Entry, e Entry) []Entry {
	e.Role = OneLine(e.Role)
	e = clipEntry(e)
	if strings.TrimSpace(e.Text) == "" && len(e.Images) == 0 {
		return entries
	}
	return appendBounded(entries, e, MaxEntries)
}

func clipEntry(e Entry) Entry {
	text := Clean(e.Text)
	if utf8.RuneCountInString(text) > maxEntryText {
		// Mask before cutting, as ClipMasked does. A masked token can make
		// the text fit without a cut, so count the resulting text explicitly.
		text = redact.Text(text)
		e.Truncated = e.Truncated || utf8.RuneCountInString(text) > maxEntryText
		text = Clip(text, maxEntryText)
	}
	e.Text = text
	return e
}

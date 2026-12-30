// Adapted from agentdesk internal/web/view.go: the team views the Agents
// panel renders, built from providers.Load snapshots.

package server

import (
	"cmp"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/hostres"
)

type limitView struct {
	Kind     string    `json:"kind"`
	Percent  float64   `json:"percent"`
	ResetsAt time.Time `json:"resetsAt,omitzero"`
	Minutes  int       `json:"minutes,omitempty"`
}

type cacheView struct {
	Warm      bool      `json:"warm"`
	Observed  bool      `json:"observed"`
	HitRatio  float64   `json:"hitRatio"` // -1 unknown
	Requests  int       `json:"requests"`
	Misses    int       `json:"misses"`
	MissCause string    `json:"missCause,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

type usageView struct {
	Context     int `json:"context"`
	Window      int `json:"window"`
	Percent     int `json:"percent"` // -1 when the window is unknown
	Level       int `json:"level"`   // 0 calm, 1 over 80%, 2 near the limit
	Compactions int `json:"compactions"`
	// CompactionNote explains a negative Compactions (unknown) count to the
	// popover, e.g. the bounded first scan of an over-large transcript.
	CompactionNote string                `json:"compactionNote,omitempty"`
	Telemetry      *model.TelemetryUsage `json:"telemetry,omitempty"`
	Source         string                `json:"source,omitempty"` // "statusline" or "codex": where Context/Window came from
	Cache          *cacheView            `json:"cache,omitempty"`
	Limits         []limitView           `json:"limits,omitempty"`
	Model          string                `json:"model,omitempty"`   // the current native model; omitted when unknown
	Recache        *model.Recache        `json:"recache,omitempty"` // the latest resume's re-cache (FT149-03)

	byModel model.UsageByModel // used only for budget pricing
}

// busyView is the tool call an agent started and has not finished.
type busyView struct {
	Agent    string    `json:"agent,omitempty"` // member name; empty for the lead
	Tool     string    `json:"tool"`
	Activity string    `json:"activity"`
	Since    time.Time `json:"since"`
	Seconds  int       `json:"seconds"`
	Count    int       `json:"count"` // open calls in total
	// Untimed is a hand-off (a member, a question to the user): the client
	// shows its elapsed time but never turns it into 「疑似卡住」.
	Untimed bool `json:"untimed,omitempty"`
	// Expect is how long the call declared it may take, in seconds: the page
	// suspects it only after max(StuckAfter, expect + StuckGrace). Sleep is
	// the sleep it starts with; the page counts it down (EX1-02).
	Expect int `json:"expect,omitempty"`
	Sleep  int `json:"sleep,omitempty"`
}

func newBusyView(b *state.Busy, agent string) *busyView {
	if b == nil {
		return nil
	}
	return &busyView{Agent: agent, Tool: b.Tool, Activity: b.Activity, Since: b.Since, Seconds: b.Seconds, Count: b.Count, Untimed: b.Untimed,
		Expect: int(b.Expect / time.Second), Sleep: int(b.Sleep / time.Second)}
}

// stuckView is the v1.22 卡住检测 result.
type stuckView struct {
	Suspected bool      `json:"suspected"`
	Reason    string    `json:"reason,omitempty"` // "tool", "loop" or "silent"
	Agent     string    `json:"agent,omitempty"`
	Since     time.Time `json:"since"`
	Seconds   int       `json:"seconds"`
	// A loop (FT7-03): the action that keeps failing and how often, and
	// its last failures (FT129-01).
	Action   string        `json:"action,omitempty"`
	Failures int           `json:"failures,omitempty"`
	Recent   []loopFailure `json:"recent,omitempty"`
}

type loopFailure struct {
	At    time.Time `json:"at"`
	Error string    `json:"error,omitempty"`
}

func newStuckView(s state.Stuck, agent string) *stuckView {
	v := &stuckView{Suspected: true, Reason: s.Reason, Agent: agent, Since: s.Since, Seconds: s.Seconds, Action: s.Action, Failures: s.Failures}
	for _, f := range s.Recent {
		v.Recent = append(v.Recent, loopFailure{At: f.At, Error: f.Error})
	}
	return v
}

// patrolView is a 巡视 (FT173-01): the lead keeps waiting and looking at
// its workers. Shown only; never stuck, never an attention change.
type patrolView struct {
	Waits   int       `json:"waits"`
	Since   time.Time `json:"since"`
	Seconds int       `json:"seconds"`
	More    bool      `json:"more,omitempty"` // began before the kept results: at least Waits
}

func newPatrolView(a model.Agent, now time.Time) *patrolView {
	p, ok := state.Patrolling(a, now)
	if !ok {
		return nil
	}
	return &patrolView{Waits: p.Waits, Since: p.Since, Seconds: int(now.Sub(p.Since) / time.Second), More: p.More}
}

type askView struct {
	Unread     bool     `json:"unread"`
	QuestionID string   `json:"questionID"`
	Run        string   `json:"run"`
	Agent      string   `json:"agent"` // member id, "" for the main agent
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Text       string   `json:"text"`
	Options    []string `json:"options"`
	// OptionNotes follows Options: the description under each option.
	OptionNotes []string `json:"optionNotes,omitempty"`
	// OptionPreviews follows Options: the multi-line preview for each option.
	OptionPreviews []string `json:"optionPreviews,omitempty"`
	Multi       bool     `json:"multi,omitempty"` // multiSelect: answered in the terminal
	Risk        string   `json:"risk,omitempty"`  // "external" or "destructive" (FT4-01)
	Plan        string   `json:"plan,omitempty"`  // ExitPlanMode call id: GET /api/agents/{run}/plan?id= (FT76-01)
	// Index and Count place a request that asks several questions: the
	// entries show question Index (0-based) of Count (FT76-04).
	Index int             `json:"index,omitempty"`
	Count int             `json:"count,omitempty"`
	items []model.AskItem // every question when there are several
	async bool            // the native Ask.Async, including after the turn
	// state.Of excludes runners outside the lead's CLI from its waiting state.
	ownsRunner bool
	// Preview: options with previews (no free-text row); Questions: how
	// many questions the request asks. FT76-03 reads both.
	Preview   bool `json:"preview,omitempty"`
	Questions int  `json:"questions,omitempty"`
	// TerminalOnly is the reason /reply refuses this ask (permission,
	// multiSelect, Codex approvals, queued dialogs); empty when it answers.
	TerminalOnly string    `json:"terminalOnly,omitempty"`
	At           time.Time `json:"at"`
	// ChangedSince is how many files Agents of this workspace changed after
	// the question was asked (FT44-01). Only GET /api/agents fills it.
	ChangedSince int `json:"changedSince,omitempty"`
	// Tab is the browser tab of a kind "browser" question (B-01).
	Tab string `json:"tab,omitempty"`
	// Async: the Agent asked without stopping and its turn is still running
	// (Codex request_user_input_async, FT104-03). Once the turn ends it is an
	// ordinary wait, answered by a new message.
	Async    bool `json:"async,omitempty"`
	FollowUp bool `json:"followUp,omitempty"` // the panel expired; send a new Codex message
}

// effectView is one command of the run with an outside or irreversible
// effect (FT4-03), newest first; Agent is the member id, "" for the lead.
type effectView struct {
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"`
	What   string    `json:"what"`
	Text   string    `json:"text"`
	Failed bool      `json:"failed,omitempty"`
	Agent  string    `json:"agent,omitempty"`
	Name   string    `json:"name,omitempty"`
}

// teamEffectLimit bounds teamView.Effects.
const teamEffectLimit = 50

// runEffects is every agent's effects, newest first, at most limit.
func runEffects(snap model.Snapshot, limit int) []effectView {
	out := []effectView{}
	for _, a := range snap.Agents {
		for _, e := range a.Effects {
			v := effectView{At: e.At, Kind: e.Kind, What: e.What, Text: model.Clean(e.Text), Failed: e.Failed}
			if a.ParentID != "" {
				v.Agent, v.Name = a.ID, memberName(a)
			}
			out = append(out, v)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// hookFailureView is the run's own Argo hook failing (FT68-01): state,
// permission asks and completion notices may be wrong until it is restarted.
type hookFailureView struct {
	Event  string    `json:"event"`
	At     time.Time `json:"at"`
	Stderr string    `json:"stderr"`
}

func newHookFailureView(h *model.HookFailure) *hookFailureView {
	if h == nil {
		return nil
	}
	return &hookFailureView{Event: h.Event, At: h.At, Stderr: h.Stderr}
}

// resultView is what an ended subagent handed back (FT70-03, D77): its last
// assistant message, the only native reply the session pane shows. Partial
// is set when it ended without completing; Reason says how.
type resultView struct {
	Text    string    `json:"text"`
	At      time.Time `json:"at"`
	Partial bool      `json:"partial,omitempty"`
	Reason  string    `json:"reason,omitempty"`
}

// maxResultText bounds the handed-back text one member detail carries.
const maxResultText = 100_000

// memberResult is nil while the member runs or has no text reply.
func memberResult(a model.Agent) *resultView {
	if a.ParentID == "" || strings.TrimSpace(a.Reply) == "" || !a.Status.Ended() && !a.Interrupted {
		return nil
	}
	v := &resultView{Text: model.Clip(model.Clean(a.Reply), maxResultText), At: a.ReplyAt}
	switch {
	case a.Status == model.Complete:
	case a.Status == model.Failed:
		v.Partial, v.Reason = true, "出错结束"
	case a.Interrupted:
		v.Partial, v.Reason = true, "被中断"
	default:
		v.Partial, v.Reason = true, "已停止"
	}
	return v
}

// saidView is FT97-01's 「说：…」 (D78): the first line of what a working
// agent said last in this turn, the second place after D77 where a native
// reply is shown outside the terminal.
type saidView struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

const maxSaid = 80

func saidLine(a model.Agent) *saidView {
	if a.Status != model.Active {
		return nil
	}
	last, ok := model.LastTurnNote(&a)
	if !ok {
		return nil
	}
	text := gist(model.Clean(excerpt(last.Text)))
	for _, line := range strings.Split(text, "\n") {
		if line = prose(line); line != "" {
			return &saidView{Text: model.Clip(line, maxSaid), At: last.Time}
		}
	}
	return nil
}

// workflowView is one run of Claude Code's Workflow tool (FT99-01).
type workflowView struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Status  string    `json:"status"` // running, completed, killed, stopped
	Phases  []string  `json:"phases"`
	Phase   int       `json:"phase"` // 1-based, 0 before any agent started
	Agents  int       `json:"agents"`
	Done    int       `json:"done"`
	Failed  int       `json:"failed"`
	Started time.Time `json:"started,omitzero"`
}

func workflowViews(list []model.Workflow) []workflowView {
	var out []workflowView
	for _, w := range list {
		phases := w.Phases
		if phases == nil {
			phases = []string{}
		}
		out = append(out, workflowView{ID: w.ID, Name: w.Name, Status: w.Status, Phases: phases, Phase: w.Phase, Agents: w.Agents, Done: w.Done, Failed: w.Failed, Started: w.Started})
	}
	return out
}

type usageRollupView struct {
	Nodes               int               `json:"nodes"`
	Descendants         int               `json:"descendants"`
	Requests            int64             `json:"requests,omitempty"`
	InputTokens         int64             `json:"inputTokens,omitempty"`
	OutputTokens        int64             `json:"outputTokens,omitempty"`
	CacheReadTokens     int64             `json:"cacheReadTokens,omitempty"`
	CacheCreationTokens int64             `json:"cacheCreationTokens,omitempty"`
	TokensUsed          int64             `json:"tokensUsed"`
	TokensTotal         int64             `json:"tokensTotal"`
	TokensKnown         bool              `json:"tokensKnown"`
	Cost                *float64          `json:"cost,omitempty"`
	CostKnown           bool              `json:"costKnown"`
	CostUnknown         string            `json:"costUnknown,omitempty"`
	Currency            string            `json:"currency,omitempty"`
	Partial             bool              `json:"partial,omitempty"`
	byModel             model.UsageByModel
	fallbackModel       string
}

type memberView struct {
	ID           string           `json:"id"`
	Name         string           `json:"name"`
	ParentID     *string          `json:"parentId"` // team.id or another member.id; null when unrecorded/missing
	Depth        *int             `json:"depth"`    // Lead is 0; null when ancestry is unknown
	Status       model.Status     `json:"status"`
	CLI          string           `json:"cli,omitempty"`
	Now          string           `json:"now"`
	Tone         string           `json:"tone"`
	Started      time.Time        `json:"started"`
	Ended        time.Time        `json:"ended"` // zero while it still runs
	Usage        usageView        `json:"usage"`
	SubtreeUsage *usageRollupView `json:"subtreeUsage,omitempty"`
	Changes    int          `json:"changes"`
	Ask        bool         `json:"ask"`
	Task       *taskCard    `json:"task,omitempty"` // background tasks (v1.23)
	CWD          string       `json:"cwd,omitempty"`
	Compacting   bool         `json:"compacting,omitempty"`
	CompactingAt time.Time    `json:"compactingAt,omitzero"`
	Busy         *busyView    `json:"busy,omitempty"`
	Stuck      *stuckView   `json:"stuck,omitempty"`
	Plan       *model.Plan  `json:"plan,omitempty"`     // the member's own plan (v1.40)
	Said       *saidView    `json:"said,omitempty"`     // FT97-01, while it works
	Workflow   string       `json:"workflow,omitempty"` // FT99-01: its Workflow run
	Phase      string       `json:"phase,omitempty"`    // and phase title there
}

type conflictView struct {
	Label  string   `json:"label"`
	Path   string   `json:"path"`
	Owners []string `json:"owners"`
	// Members are the owners with their ids, so the page can open each one.
	Members []fileOwner `json:"members"`
}

type fileOwner struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	CLI  string `json:"cli"`
}

type fileView struct {
	Path    string      `json:"path"` // absolute when the agent reported it so
	Rel     string      `json:"rel"`  // relative to the agent's cwd when inside it
	Kind    string      `json:"kind"`
	Added   int         `json:"added"`
	Removed int         `json:"removed"`
	Owners  []fileOwner `json:"owners"`
	At      time.Time   `json:"at"` // the latest edit
	// SavedAt (FT50-02): the user's last save of the file in Argo's editor
	// after the run started, per detail request (withSaves).
	SavedAt   *time.Time `json:"savedAt,omitempty"`
	pathScope            // FT84-01, per detail request (withScopes)
}

type taskView struct {
	ID          string       `json:"id"`
	Title       string       `json:"title"`
	Owner       string       `json:"owner"`
	Status      model.Status `json:"status"`
	Description string       `json:"description"`
	BlockedBy   []string     `json:"blockedBy"`
	// Member is the member this task's delegation started (its owner is
	// that member's id), for 「查看成员」 (FT70-02); "" otherwise.
	Member string `json:"member,omitempty"`
}

// teamView is GET /api/agents/{run}: the lead and its members.
// userTurnView is one real user prompt from the native transcript, in native
// order. It carries the stable native message id; Loom has no provable
// terminal-position identity for it, so clients must not invent one.
type userTurnView struct {
	NativeID string    `json:"nativeId"`
	At       time.Time `json:"at,omitzero"`
	Text     string    `json:"text"`
	// By is "argo" for a prompt Argo typed itself (FT50-01); Reason and
	// Error are that automatic write's record.
	By     string `json:"by,omitempty"`
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
}

// autoInputsShown bounds the records a team view carries: the record keeps
// the run's whole history and the rail reads this view on every change.
const autoInputsShown = 50

func turnView(e model.Entry) userTurnView {
	v := userTurnView{NativeID: e.NativeID, At: e.Time, Text: e.Text}
	if e.Auto != nil {
		v.By, v.Reason, v.Error = "argo", e.Auto.Reason, e.Auto.Error
	}
	return v
}

type teamView struct {
	Process   []processItem  `json:"process"`
	UserTurns []userTurnView `json:"userTurns"`
	// AutoInputs is the newest autoInputsShown of the run's automatic
	// 「继续」 writes, oldest first; AutoInputCount counts all of them.
	AutoInputs     []model.AutoInput `json:"autoInputs,omitempty"`
	AutoInputCount int               `json:"autoInputCount,omitempty"`
	Run            string            `json:"run"`
	Terminal       string            `json:"terminal"`
	WS             string            `json:"ws"`
	CWD            string            `json:"cwd"`
	ID             string            `json:"id"`
	Title          string            `json:"title"`
	// LatestTitle: see latestTitle (FT67-03).
	LatestTitle string `json:"latestTitle,omitempty"`
	Engine      string `json:"engine"`
	Profile     string `json:"profile"`
	CLI         string `json:"cli"`

	// ModelSelection is the explicit launch choice; Usage.Model is observed.
	ModelSelection string `json:"modelSelection,omitempty"`
	// DefaultModel is the effective model a new session starts with when no
	// explicit selection was made (selection itself when present).
	DefaultModel string `json:"defaultModel,omitempty"`

	// Session is the run's current native conversation (it follows /clear and
	// /resume). The recently-closed terminal list resumes exactly this session
	// instead of guessing one from the title or cwd (docs/api.md v1.41).
	Session string `json:"session,omitempty"`
	// Leader is the explicit launch mode from the run manifest. Ordinary
	// agents (and old manifests without the field) are false; the UI must not
	// infer a lead role from anything else.
	Leader bool `json:"leader"`
	// Autonomy is the manifest's explicit launch level; empty means the
	// profile/default. Permission below remains the effective launch args.
	Autonomy string `json:"autonomy,omitempty"`
	// Notify is the run's own notification level (FT18-01); the workspace's
	// level applies when it is empty.
	Notify  string       `json:"notify,omitempty"`
	Budget  *budgetView  `json:"budget,omitempty"`
	Status    model.Status     `json:"status"`
	Started   time.Time        `json:"started"`
	Ended     time.Time        `json:"ended"`
	Seen      time.Time        `json:"seen"`
	Usage     usageView        `json:"usage"`
	TreeUsage *usageRollupView `json:"treeUsage,omitempty"`
	Now     string       `json:"now"`
	Tone    string       `json:"tone"`
	Reply   string       `json:"reply,omitempty"` // FT61-01: the finished turn's answer gist
	Busy    *busyView    `json:"busy,omitempty"`
	Stuck   *stuckView   `json:"stuck,omitempty"`
	Patrol  *patrolView  `json:"patrol,omitempty"`
	Steps   []stepGroup  `json:"steps"`
	Members []memberView `json:"members"`
	Tasks   []taskView   `json:"tasks"`
	Done    int          `json:"done"`
	Files   int          `json:"files"`
	Changes []fileView   `json:"changes"`
	// MemberRetention describes the window used for member counts and filters.
	MemberRetention *model.MemberRetention `json:"memberRetention,omitempty"`
	// HandedTo is the fork the user handed this run's work to (FT34-04).
	HandedTo  *model.HandOff `json:"handedTo,omitempty"`
	Conflicts []conflictView `json:"conflicts"`
	// Overlaps are this run's files another run changed too (agent_overlap.go).
	Overlaps []overlapView `json:"overlaps"`
	// Checkout: commits, branch switches, stashes and resets in this run's
	// checkout that concern it (checkout_watch.go); absent without any.
	Checkout []checkoutNotice `json:"checkout,omitempty"`
	// Commits are the run's commits in the lead's checkout (FT87-01), only
	// on GET /api/agents/{run}.
	Commits *commitsView `json:"commits,omitempty"`
	Asks    []askView    `json:"asks"`
	// WaitingIDs are the current questions still needing a reminder. Seen
	// questions remain in Asks; clients submit these exact ids to /seen.
	WaitingIDs []string     `json:"waitingIDs"`
	Effects    []effectView `json:"effects"` // FT4-03, at most 50
	// Permission is the launch's level (FT4-04): full, edits or readonly;
	// PermissionArgs are what decides it, PermissionFrom who passes them
	// (loom, profile, wrapper or launch: a level picked in the ＋ menu) and
	// PermissionAllowed the tools a limited or readonly launch allows.
	Permission        string   `json:"permission,omitempty"`
	PermissionArgs    []string `json:"permissionArgs,omitempty"`
	PermissionFrom    string   `json:"permissionFrom,omitempty"`
	PermissionAllowed []string `json:"permissionAllowed,omitempty"`
	Warnings          []string `json:"warnings"`
	// EnvNote says why this launch did not get the login shell's
	// environment (FT64-03); empty when it did.
	EnvNote string `json:"envNote,omitempty"`
	// Env is how this launch's environment differs from a fresh login
	// shell's (FT64-04); nil when it does not or either is unknown.
	Env      *envView  `json:"env,omitempty"`
	Revision string    `json:"revision"`
	Updated  time.Time `json:"updated"`
	Fork     *forkRef  `json:"fork,omitempty"` // forked from another agent (v1.20)
	// Created is the run manifest's creation time. It is the sidebar's stable
	// order key (OR-006): state timestamps and read markers change on every
	// refresh, and the terminal listing may arrive later.
	Created time.Time `json:"created"`
	// Ledger is the team run's requirement ledger (v1.33): the durable list of
	// the user's real messages, shown as待办 N on the team card.
	Ledger *ledgerView `json:"ledger,omitempty"`
	// LeadPrompt is set when this Leader's session started with an older lead
	// prompt than a new Leader would get (FT150-02).
	LeadPrompt *leadPromptView `json:"leadPrompt,omitempty"`
	// Conclusions are the answers marked 「记为结论」 (FT93-01), in
	// conversation order. ConclusionsNotice names a file that was set aside
	// (with its restore hint) or opened read-only (ConclusionsReadOnly: a
	// newer build wrote it, so nothing can be added or removed).
	Conclusions         []conclusion `json:"conclusions,omitempty"`
	ConclusionsNotice   string       `json:"conclusionsNotice,omitempty"`
	ConclusionsReadOnly bool         `json:"conclusionsReadOnly,omitempty"`
	// Error is the lead's latest native error text (v1.25 self-heal rules
	// match against it); Upstream says it came from the model service.
	Error    string `json:"error,omitempty"`
	Upstream bool   `json:"upstream,omitempty"`
	// ResetsClock is when the error says an account is back, in the user's
	// zone: "19:22" today, "12-01 08:02" another day (FT100-03).
	ResetsClock string `json:"resetsClock,omitempty"`
	// ResumeText is what 「续跑」 types for the current error (resumeText);
	// the self-heal card writes it as is.
	ResumeText   string    `json:"resumeText,omitempty"`
	Compacting   bool      `json:"compacting,omitempty"`
	CompactingAt time.Time `json:"compactingAt,omitzero"`
	Effort       string    `json:"effort,omitempty"`
	// Fallback is the lead's switch to a fallback model (FT150-01), absent
	// while the primary model answers.
	Fallback *fallbackView `json:"fallback,omitempty"`
	// Plan is the lead's own plan (v1.40); a member's plan is on the member.
	Plan *model.Plan `json:"plan,omitempty"`
	// Lanes are the environment lanes the run's Agents read logs in, newest last.
	Lanes []string `json:"lanes,omitempty"`
	// LastCheck is the lead's latest test/build/lint command (FT29-03).
	LastCheck *lastCheckView `json:"lastCheck,omitempty"`
	// EphemeralEnvs is the run's ephemeral test environments, lead and members merged.
	EphemeralEnvs *ephemeralEnvsView `json:"ephemeralEnvs,omitempty"`
	// Continue is this run's automatic continuation state (v1.45).
	Continue continueView `json:"continue"`
	// WebSearch counts the run's WebSearch calls with a known outcome, the
	// lead's and its members' (FT101-01); absent without one.
	WebSearch *searchView `json:"webSearch,omitempty"`
	// TrustNotice: Argo confirmed Claude's directory trust for this launch and
	// the directory brings project-level hooks/MCP/plugins/commands (FT50-03);
	// absent once the user opened it.
	TrustNotice *trustCounts `json:"trustNotice,omitempty"`
	// Cleared: /clear started the current native session at this time
	// (FT118-04); what the session was told before it is gone.
	Cleared *time.Time `json:"cleared,omitempty"`
	// ExitCode and EndReason are the ended launch's record (UD-02); absent
	// while it runs. EndMemory is the host's memory when it was killed by
	// SIGKILL (FT47-04); EarlyEnd marks a fork that never started (UD-09).
	ExitCode  *int                `json:"exitCode,omitempty"`
	EndReason string              `json:"endReason,omitempty"`
	EndMemory *hostres.MemoryView `json:"endMemory,omitempty"`
	EarlyEnd  *earlyEndView       `json:"earlyEnd,omitempty"`
	// Kit is set only on GET /api/agents/{run}?kit=1 (the session view).
	Kit *kitView `json:"kit,omitempty"`
	// HookFailure and UserHookFailures: see hookFailureView (FT68-01). The
	// user's own hooks are only counted.
	HookFailure      *hookFailureView `json:"hookFailure,omitempty"`
	UserHookFailures int              `json:"userHookFailures,omitempty"`
	Said             *saidView        `json:"said,omitempty"`      // the lead's, FT97-01
	Workflows        []workflowView   `json:"workflows,omitempty"` // FT99-01
	// EndsAsking is the question a done, unseen turn ended with (FT79-01,
	// asking.go); lastAsk is the same text for any state, kept with the
	// cached view.
	EndsAsking string `json:"endsAsking,omitempty"`
	lastAsk    string
	lastDone   string // the turn's last reply, for 「完成了」 (FT74-02)
	// Wakeup is the time a done turn agreed to continue (FT99-02,
	// wakeup.go); lastWake the lead's record of it, kept with the view.
	Wakeup   *wakeupView `json:"wakeup,omitempty"`
	lastWake *model.Wakeup
	// BackgroundNames are the first background commands' descriptions while
	// the card counts some (FT120-02, the close confirmation lists them).
	BackgroundNames []string `json:"backgroundNames,omitempty"`
	// UnreadReplies counts the lead's final replies completed after the user
	// last saw or reset this run, only while the card is done and unread. It
	// is omitted when read or when the bounded snapshot cannot confirm the count.
	UnreadReplies int `json:"unreadReplies,omitempty"`
	// endedAt is when the launch ended (zero while it runs); endUnseen says
	// the user has not looked at the run since (FT74-01).
	endedAt   time.Time
	endUnseen bool
	seenAt    time.Time // when the user last looked at the run
	resetAt   time.Time // the card's last 「重置状态」
	state.View
	autoContinueHeld bool // explicit user stop, independent of the displayed turn state
	// evidenceAt is when the undebounced state's evidence happened: a turn
	// shorter than a poll leaves the shown state and its start time unchanged.
	evidenceAt    time.Time
	observed      state.Result // before display debounce; used for PTY loss notices
	processExited bool
	// Only the immutable roster of this view can share its list projection.
	summaryMembers func() []memberSummary
}

type fallbackView struct {
	From    string    `json:"from"`
	To      string    `json:"to"`
	Trigger string    `json:"trigger,omitempty"`
	At      time.Time `json:"at"`
}

// agentCard is one entry of GET /api/agents. WS and Context let the overview
// (v1.22 #14) jump to any workspace's context and terminal.
type agentCard struct {
	// ID is the native snapshot that supplied Usage, as in teamView.ID.
	// It can lag the current binding while a replacement snapshot is loading.
	ID       string       `json:"id,omitempty"`
	Run      string       `json:"run"`
	WS       string       `json:"ws"`
	Context  string       `json:"context,omitempty"`
	Terminal string       `json:"terminal"`
	Profile  string       `json:"profile"`
	Engine   string       `json:"engine"`
	CLI      string       `json:"cli"`
	Leader   bool         `json:"leader"`
	Autonomy string       `json:"autonomy,omitempty"`
	Notify   string       `json:"notify,omitempty"` // the run's own level (FT18-01)
	Budget   *budgetView  `json:"budget,omitempty"` // the run's soft budget
	Status   model.Status `json:"status"`
	Title    string       `json:"title"`

	// ModelSelection is the explicit launch choice; Usage.Model is observed.
	ModelSelection string `json:"modelSelection,omitempty"`
	// DefaultModel is the effective model a new session starts with.
	DefaultModel string `json:"defaultModel,omitempty"`

	// LatestTitle: see latestTitle (FT67-03).
	LatestTitle string   `json:"latestTitle,omitempty"`
	Activity    string   `json:"activity"`
	Tone        string   `json:"tone"`
	Reply       string   `json:"reply,omitempty"` // see teamView; stateText stays the state's label
	Ask         *askView `json:"ask"`
	WaitingIDs  []string `json:"waitingIDs"`
	// Permission, PermissionArgs, PermissionFrom: see teamView (FT4-04).
	Permission        string   `json:"permission,omitempty"`
	PermissionArgs    []string `json:"permissionArgs,omitempty"`
	PermissionFrom    string   `json:"permissionFrom,omitempty"`
	PermissionAllowed []string `json:"permissionAllowed,omitempty"`
	// Risky are the run's latest destructive commands, at most 3 (FT4-03).
	Risky     []effectView     `json:"risky,omitempty"`
	Usage     usageView        `json:"usage"`
	TreeUsage *usageRollupView `json:"treeUsage,omitempty"`
	Busy    *busyView    `json:"busy,omitempty"`
	Stuck   *stuckView   `json:"stuck,omitempty"`
	Patrol  *patrolView  `json:"patrol,omitempty"`
	Members []memberView `json:"members"`
	Tasks   int          `json:"tasks"`
	Done    int          `json:"done"`
	// MemberRetention: see teamView.
	MemberRetention *model.MemberRetention `json:"memberRetention,omitempty"`
	// Edited: the run's record shows at least one file change (the page's
	// one-time 「开启自动检查点？」 prompt, D73).
	Edited bool `json:"edited,omitempty"`
	// Created is the run manifest's creation time, the sidebar's stable order
	// key (OR-006). Updated changes with state, read markers and terminal
	// metadata, so it must not order completed rows.
	Created            time.Time    `json:"created"`
	Updated            time.Time    `json:"updated"`
	NativeHistory      int          `json:"nativeHistory,omitempty"`
	NativeUnknown      int          `json:"nativeUnknown,omitempty"`
	NativeSourcesError string       `json:"nativeSourcesError,omitempty"`
	Queued             int          `json:"queued"` // v1.22 #6: messages waiting in the run's queue
	Scheduled          *wakeSummary `json:"scheduled,omitempty"`
	Fork               *forkRef     `json:"fork,omitempty"`
	// HandedTo: see teamView (FT34-04).
	HandedTo *model.HandOff `json:"handedTo,omitempty"`
	// v1.25: the error card's original text and upstream mark.
	Error       string `json:"error,omitempty"`
	Upstream    bool   `json:"upstream,omitempty"`
	ResetsClock string `json:"resetsClock,omitempty"` // see teamView
	ResumeText   string    `json:"resumeText,omitempty"` // see teamView
	Compacting   bool      `json:"compacting,omitempty"`
	CompactingAt time.Time `json:"compactingAt,omitzero"`
	Effort       string    `json:"effort,omitempty"`
	CWD         string `json:"cwd,omitempty"`
	// Plan is the lead's plan (api.md v1.40).
	Plan *model.Plan `json:"plan,omitempty"`
	// Lanes: see teamView (FT143-02).
	Lanes []string `json:"lanes,omitempty"`
	// LastCheck: see teamView (FT29-03).
	LastCheck     *lastCheckView     `json:"lastCheck,omitempty"`
	EphemeralEnvs *ephemeralEnvsView `json:"ephemeralEnvs,omitempty"` // see teamView
	// Continue is the run's automatic continuation state (api.md v1.45).
	Continue    continueView `json:"continue"`
	TrustNotice *trustCounts `json:"trustNotice,omitempty"` // see teamView
	Cleared     *time.Time   `json:"cleared,omitempty"`     // see teamView
	// ExitCode, EndReason, EndMemory and EarlyEnd: see teamView.
	ExitCode  *int                `json:"exitCode,omitempty"`
	EndReason string              `json:"endReason,omitempty"`
	Released  bool                `json:"released,omitempty"`
	EndMemory *hostres.MemoryView `json:"endMemory,omitempty"`
	EarlyEnd  *earlyEndView       `json:"earlyEnd,omitempty"`
	// HookFailure: see teamView (FT68-01).
	HookFailure     *hookFailureView `json:"hookFailure,omitempty"`
	Said            *saidView        `json:"said,omitempty"`      // FT97-01
	Workflows       []workflowView   `json:"workflows,omitempty"` // FT99-01
	EndsAsking      string           `json:"endsAsking,omitempty"`
	Wakeup          *wakeupView      `json:"wakeup,omitempty"`
	BackgroundNames []string         `json:"backgroundNames,omitempty"`
	// UnreadReplies: see teamView; only present on a done, unread card.
	UnreadReplies int `json:"unreadReplies,omitempty"`
	// Overlaps and Checkout: see teamView (FT10-03, FT33-03/04).
	Overlaps []overlapView    `json:"overlaps,omitempty"`
	Checkout []checkoutNotice `json:"checkout,omitempty"`
	state.View
	summaryMembers func() []memberSummary
}

// agentSummaryCard is the opt-in members=summary representation. Embedding
// keeps the top-level card identical; only Members has a different wire type.
// The default list and both detail endpoints continue to use full members.
type agentSummaryCard struct {
	agentCard
	Members []memberSummary `json:"members"`
}

type memberSummary struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	ParentID *string      `json:"parentId"`
	Depth    *int         `json:"depth"`
	Status   model.Status `json:"status"`
	CLI      string       `json:"cli,omitempty"`
	Model    string       `json:"model,omitempty"` // provider-observed model, unknown when absent
	Started  time.Time    `json:"started"`
	Ended    time.Time    `json:"ended"`
	Ask      bool         `json:"ask"`
	Task     *taskSummary `json:"task,omitempty"`
	Workflow string       `json:"workflow,omitempty"`
	Phase    string       `json:"phase,omitempty"`
	Activity string       `json:"activity,omitempty"`
}

// Keep the inputs to the existing tree, lifecycle, outcome badge and race
// models. Waiting remains a client calculation, with its original text.
type taskSummary struct {
	ID            string               `json:"id"`
	TaskID        string               `json:"taskID"`
	Run           string               `json:"run,omitempty"`
	Created       time.Time            `json:"created,omitzero"`
	Outcome       string               `json:"outcome"`
	State         string               `json:"state"`
	Role          string               `json:"role,omitempty"`
	CLI           string               `json:"cli"`
	Model         string               `json:"model,omitempty"` // explicit task model
	Question      *taskQuestionSummary `json:"question,omitempty"`
	Blockers      []string             `json:"blockers,omitempty"`
	Report        *taskReportSummary   `json:"report"`
	ProtocolError string               `json:"protocolError,omitempty"`
	ReportError   string               `json:"reportError,omitempty"`
	AutoPending   bool                 `json:"autoPending,omitempty"`
	AutoNext      string               `json:"autoNext,omitempty"`
	Round         int                  `json:"round"`
	Rounds        int                  `json:"rounds"`
	Latest        string               `json:"latest"`
	Race          *taskRaceSummary     `json:"race,omitempty"`
	Check         *taskCheckSummary    `json:"check,omitempty"`
}

type taskQuestionSummary struct {
	Question *taskQuestionText `json:"question,omitempty"`
}

type taskQuestionText struct {
	Text string `json:"text"`
}

type taskReportSummary struct {
	Status   string   `json:"status"`
	Summary  string   `json:"summary,omitempty"`
	Blockers []string `json:"blockers,omitempty"`
}

type taskRaceSummary struct {
	ID string `json:"id"`
}

// Only the existing check state is needed to discover pending review work.
// Its command, log and execution evidence remain in the selected detail.
type taskCheckSummary struct {
	State string `json:"state"`
}

const (
	maxMemberSummaryActivity = 120
	maxUnmanagedCompleted    = 20
)

func memberViewActivity(m *memberView) string {
	if m.Status != model.Active && m.Status != model.Waiting && !m.Ask {
		return ""
	}
	if m.Busy != nil && m.Busy.Activity != "" {
		return model.Clip(actionText(m.Busy.Activity), maxMemberSummaryActivity)
	}
	if m.Now != "" {
		return model.Clip(brief(m.Now), maxMemberSummaryActivity)
	}
	return ""
}

func memberAgentActivity(a model.Agent) string {
	if a.Status.Ended() {
		return ""
	}
	if a.Ask != nil {
		return model.Clip(brief(a.Ask.Text), maxMemberSummaryActivity)
	}
	if a.Compacting {
		return "压缩中"
	}
	if a.Status == model.Active && a.Activity != "" {
		return model.Clip(actionText(a.Activity), maxMemberSummaryActivity)
	}
	return ""
}

func memberRecency(a model.Agent) time.Time {
	t := ended(a)
	for _, ts := range []time.Time{a.StatusAt, a.Seen, a.ActivityAt, a.Started} {
		if ts.After(t) {
			t = ts
		}
	}
	return t
}

// unmanagedMembers builds the bounded native subagent summary list for an
// unmanaged terminal: all active/waiting members plus up to 20 most recent
// completed/ended members, preserving hierarchy order.
func unmanagedMembers(snap model.Snapshot) []memberSummary {
	return unmanagedMembersAt(snap, time.Time{})
}

func unmanagedMembersAt(snap model.Snapshot, now time.Time) []memberSummary {
	if len(snap.Agents) <= 1 {
		return nil
	}
	activeWfs := activeWorkflowSet(snap, time.Time{})
	agents := snap.Agents
	cloned := false
	for i := 1; i < len(agents); i++ {
		if reconciled, changed := reconcileMember(snap, agents[i], activeWfs, time.Time{}, now); changed {
			if !cloned {
				agents = slices.Clone(agents)
				cloned = true
			}
			agents[i] = reconciled
		}
	}
	if cloned {
		snap.Agents = agents
	}
	order, _ := memberOrder(snap)
	idxByID := make(map[string]int, len(snap.Agents))
	for i := range snap.Agents {
		idxByID[snap.Agents[i].ID] = i
	}
	type completedCandidate struct {
		idx int
		at  time.Time
		id  string
	}
	keep := make(map[int]bool, len(snap.Agents))
	var completed []completedCandidate
	for _, idx := range order {
		if idx == 0 {
			continue
		}
		a := snap.Agents[idx]
		if a.Status == model.Active || a.Status == model.Waiting || (!a.Status.Ended() && a.Ask != nil) {
			keep[idx] = true
			continue
		}
		completed = append(completed, completedCandidate{idx: idx, at: memberRecency(a), id: a.ID})
	}
	if len(completed) > maxUnmanagedCompleted {
		sort.SliceStable(completed, func(i, j int) bool {
			if !completed[i].at.Equal(completed[j].at) {
				return completed[i].at.After(completed[j].at)
			}
			return completed[i].id > completed[j].id
		})
		completed = completed[:maxUnmanagedCompleted]
	}
	for _, c := range completed {
		keep[c.idx] = true
	}
	if len(keep) == 0 {
		return nil
	}
	out := make([]memberSummary, 0, len(keep))
	leadID := snap.Agents[0].ID
	for _, idx := range order {
		if idx == 0 || !keep[idx] {
			continue
		}
		a := snap.Agents[idx]
		parentID, depth := memberHierarchyByIndex(leadID, snap.Agents, idxByID, a)
		out = append(out, memberSummary{
			ID:       a.ID,
			Name:     memberName(a),
			ParentID: parentID,
			Depth:    depth,
			Status:   a.Status,
			CLI:      externalCLI(a.Kind),
			Model:    a.Usage.Model,
			Started:  a.Started,
			Ended:    ended(a),
			Ask:      a.Ask != nil && !a.Status.Ended(),
			Workflow: a.Workflow,
			Phase:    a.Phase,
			Activity: memberAgentActivity(a),
		})
	}
	return out
}

func countBackgroundCommands(snap model.Snapshot) int {
	bg := map[string]bool{}
	for _, a := range snap.Agents {
		for id := range a.Background {
			bg[id] = true
		}
	}
	return len(bg)
}

func summarizeMembers(card agentCard) agentSummaryCard {
	if card.summaryMembers != nil {
		return agentSummaryCard{agentCard: card, Members: card.summaryMembers()}
	}
	return agentSummaryCard{agentCard: card, Members: summarizeMemberViews(card.Members)}
}

func summarizeMemberViews(members []memberView) []memberSummary {
	if members == nil {
		return nil
	}
	out := make([]memberSummary, len(members))
	for i := range members {
		m := &members[i]
		member := memberSummary{ID: m.ID, Name: m.Name, ParentID: m.ParentID, Depth: m.Depth,
			Status: m.Status, CLI: m.CLI, Model: m.Usage.Model, Started: m.Started, Ended: m.Ended, Ask: m.Ask,
			Workflow: m.Workflow, Phase: m.Phase, Activity: memberViewActivity(m)}
		if c := m.Task; c != nil {
			task := &taskSummary{ID: c.ID, TaskID: c.TaskID, Run: c.Run, Created: c.Created,
				Outcome: c.Outcome, State: c.State, Role: c.Role, CLI: c.CLI, Model: c.Model,
				Blockers: c.Blockers, ProtocolError: c.ProtocolError, ReportError: c.ReportError,
				AutoPending: c.AutoPending, AutoNext: c.AutoNext, Round: c.Round, Rounds: c.Rounds, Latest: c.Latest}
			if c.Question != nil {
				task.Question = &taskQuestionSummary{}
				if c.Question.Question != nil {
					task.Question.Question = &taskQuestionText{Text: c.Question.Question.Text}
				}
			}
			// Outline consumers prefer task blockers; the blocked report is a
			// fallback when the round has none. Full details keep both.
			if len(c.Blockers) == 0 && c.Report != nil && c.Report.Status == "blocked" {
				task.Report = &taskReportSummary{Status: c.Report.Status, Summary: c.Report.Summary, Blockers: c.Report.Blockers}
			}
			if c.Race != nil {
				task.Race = &taskRaceSummary{ID: c.Race.ID}
			}
			if c.Check.State != "" && c.Check.State != "none" {
				task.Check = &taskCheckSummary{State: c.Check.State}
			}
			member.Task = task
		}
		out[i] = member
	}
	return out
}

// lastCheckView is the pane head's 「最近一次测试 / 构建」 mark (FT29-03):
// the command, its result, and the files the agent edited after it.
type lastCheckView struct {
	Command    string    `json:"command"`
	Label      string    `json:"label"`
	OK         bool      `json:"ok"`
	ExitCode   *int      `json:"exitCode,omitempty"`
	At         time.Time `json:"at"`
	EditsAfter int       `json:"editsAfter"`
	// Edited names up to five of those files, latest first, for the hover.
	Edited []string `json:"edited,omitempty"`
}

func lastCheck(a model.Agent) *lastCheckView {
	c := a.LastCheck
	if c == nil {
		return nil
	}
	v := &lastCheckView{Command: model.Clean(c.Command), Label: c.Label, OK: c.OK, ExitCode: c.ExitCode, At: c.At}
	for _, ch := range a.Changes { // one entry per file, latest edit first
		if ch.At.After(c.At) {
			v.EditsAfter++
			if len(v.Edited) < 5 {
				v.Edited = append(v.Edited, ch.Path)
			}
		}
	}
	return v
}

// ephemeralEnvsView is what a run's agents reported about the ephemeral test
// environments they used. Deployed is true when one of them deployed or renewed
// an environment.
type ephemeralEnvsView struct {
	Envs     []model.EphemeralEnv `json:"envs"`
	Deployed bool                 `json:"deployed"`
}

func runEphemeralEnvs(agents []model.Agent) *ephemeralEnvsView {
	envs := model.RunEphemeralEnvs(agents)
	if len(envs) == 0 {
		return nil
	}
	v := &ephemeralEnvsView{Envs: envs}
	for _, a := range agents {
		v.Deployed = v.Deployed || a.EphemeralDeployed
	}
	return v
}

// codexContextBaselineTokens is BASELINE_TOKENS in openai/codex
// codex-rs/protocol/src/protocol.rs ("Includes prompts, tools and space to
// call compact"). Its TokenUsage::percent_of_context_window_remaining
// subtracts it from both the tokens in the window and the window itself, and
// the TUI footer ("N% context left") and status line ("Context N% used" =
// 100 - left, status_line_context_used_percent in
// codex-rs/tui/src/chatwidget/status_controls.rs) feed it the latest call's
// last_token_usage and the token_count's model_context_window, the same two
// numbers Usage.Context and Usage.Window hold. Checked against rust-v0.163.0-alpha.5.
const codexContextBaselineTokens = 12000

// codexContextUsedPercent is the share the Codex TUI shows as used: its
// remaining share is rounded first and the used share is the complement, so
// it can differ from rounding the used ratio itself at an exact half.
func codexContextUsedPercent(context, window int) int {
	if window <= codexContextBaselineTokens {
		return 100 // Codex's remaining share is 0 here
	}
	effective := window - codexContextBaselineTokens
	used := max(0, context-codexContextBaselineTokens)
	remaining := max(0, effective-used)
	left := math.Round(min(100, max(0, float64(remaining)/float64(effective)*100)))
	return 100 - int(left)
}

func usage(u model.Usage) usageView {
	v := usageView{Context: u.Context, Window: u.Window, Percent: -1, Compactions: u.Compactions, CompactionNote: u.CompactionNote, Source: u.Source, Telemetry: u.Telemetry, Model: u.Model, Recache: u.Recache, byModel: u.ByModel}
	if u.Cache != nil {
		v.Cache = &cacheView{Warm: u.Cache.Warm, Observed: u.Cache.Observed, HitRatio: u.Cache.HitRatio, Requests: u.Cache.Requests, Misses: u.Cache.Misses, MissCause: u.Cache.MissCause, ExpiresAt: u.Cache.ExpiresAt}
	}
	now := time.Now()
	for _, l := range u.Limits {
		if !l.ResetsAt.IsZero() && !l.ResetsAt.After(now) {
			continue // the window reset since: its percentage no longer holds
		}
		v.Limits = append(v.Limits, limitView{Kind: l.Kind, Percent: l.Percent, ResetsAt: l.ResetsAt, Minutes: l.Minutes})
	}
	if u.Window > 0 {
		context, window := u.Context, u.Window
		if u.Source == "codex" {
			v.Percent = codexContextUsedPercent(context, window)
			if window <= codexContextBaselineTokens {
				v.Level = 2
				return v
			}
			// Warning levels follow the same baseline-adjusted ratio.
			context = max(0, context-codexContextBaselineTokens)
			window -= codexContextBaselineTokens
		} else {
			v.Percent = min(100, (context*100+window/2)/window)
		}
		switch {
		case context*100 >= window*95:
			v.Level = 2
		case context*100 > window*80:
			v.Level = 1 // v1.22: over 80% is shown in yellow
		}
		return v
	}
	switch {
	case u.Context >= 500_000:
		v.Level = 2
	case u.Context >= 200_000:
		v.Level = 1
	}
	return v
}

// busyStuck finds the first open call and the first suspected stuck agent of
// a snapshot: the lead first, then its members.
func busyStuck(snap model.Snapshot, now time.Time) (*busyView, *stuckView) {
	var busy *busyView
	var stuck *stuckView
	leadID := ""
	if len(snap.Agents) > 0 {
		leadID = snap.Agents[0].ID
	}
	for i := range snap.Agents {
		a := snap.Agents[i]
		if i > 0 && a.OwnsRunner() && a.ParentID != "" && a.ParentID != leadID {
			continue
		}
		s := state.Stuckness(a, now)
		name := ""
		if a.ParentID != "" {
			name = memberName(a)
		}
		if busy == nil && s.Busy != nil {
			busy = newBusyView(s.Busy, name)
		}
		if stuck == nil && s.Suspected {
			stuck = newStuckView(s, name)
			if s.Busy != nil {
				busy = newBusyView(s.Busy, name) // the stuck call, not an earlier agent's hand-off
			}
		}
		if busy != nil && stuck != nil {
			break
		}
	}
	return busy, stuck
}

// agentBusyStuck is one agent's own open call and stuck state, for rows.
func agentBusyStuck(a model.Agent, now time.Time) (*busyView, *stuckView) {
	s := state.Stuckness(a, now)
	busy := newBusyView(s.Busy, "")
	var stuck *stuckView
	if s.Suspected {
		stuck = newStuckView(s, "")
	}
	return busy, stuck
}

// Only a finished turn or a terminal state has an end time.
func ended(a model.Agent) time.Time {
	if (!a.Status.Ended() && a.Status != model.Done) || a.StatusAt.Before(a.Started) {
		return time.Time{}
	}
	return a.StatusAt
}

func profileCLI(p model.Profile) string {
	if p.Command != "" {
		return filepath.Base(p.Command)
	}
	return p.Engine
}

// buildTeam turns a snapshot into the team view. project is the explicit
// project name (not a directory guess) used only to clean automatic titles.
func buildTeam(m model.Manifest, terminal string, snap model.Snapshot, now time.Time, project string) teamView {
	return buildTeamWithMetadata(m, terminal, snap, now, project, nil)
}

func buildTeamWithMetadata(m model.Manifest, terminal string, snap model.Snapshot, now time.Time, project string, metadata map[string]providers.TaskMeta) teamView {
	return buildTeamView(m, terminal, snap, now, project, metadata, true)
}

func buildTeamView(m model.Manifest, terminal string, snap model.Snapshot, now time.Time, project string, metadata map[string]providers.TaskMeta, includeProcess bool) teamView {
	engine := m.Profile.Engine
	// The lead's reported directory follows a CwdChanged hook, so links and
	// file paths resolve against where the agent actually works.
	cwd := m.CWD
	if len(snap.Agents) > 0 && snap.Agents[0].Cwd != "" {
		cwd = snap.Agents[0].Cwd
	}
	v := teamView{
		Run: m.ID, Terminal: terminal, WS: m.WorkspaceID, CWD: cwd, Engine: engine, Profile: m.Profile.Name, CLI: profileCLI(m.Profile), Leader: m.Leader,
		Notify: m.Notify, Autonomy: m.Autonomy, Session: providers.BindExplicit(m).SessionID,
		Status: model.Unknown, Steps: []stepGroup{}, Members: make([]memberView, 0, max(0, len(snap.Agents)-1)), Tasks: make([]taskView, 0, len(snap.Tasks)), Changes: []fileView{},
		Conflicts: []conflictView{}, Overlaps: []overlapView{}, Asks: []askView{}, Effects: []effectView{}, Warnings: []string{}, Revision: snap.Revision, Created: m.Created, Updated: m.Created,
		ExitCode: snap.ExitCode, EndReason: snap.EndReason, EndMemory: hostres.View(snap.EndMemory), EarlyEnd: earlyEnd(m, snap), endedAt: snap.Ended,
		HookFailure: newHookFailureView(snap.HookFailure), UserHookFailures: snap.UserHookFailures,
		Workflows:       workflowViews(snap.Workflows),
		MemberRetention: snap.MemberRetention,
	}
	v.ModelSelection = providers.ProfileModel(m.Profile)
	v.DefaultModel = managedChatModelInfo(m, cwd).DefaultModel
	v.Lanes = runLanes(snap)
	if m.ForkRunID != "" {
		v.Fork = &forkRef{Run: m.ForkRunID}
	}
	v.HandedTo = m.HandedTo
	idxByID := make(map[string]int, len(snap.Agents))
	for i := range snap.Agents {
		idxByID[snap.Agents[i].ID] = i
	}
	assignIdx := newTaskAssignIndex(snap)
	for _, t := range snap.Tasks {
		if t.Status == model.Complete {
			v.Done++
		}
		blocked := t.BlockedBy
		if blocked == nil {
			blocked = []string{}
		}
		id := t.DisplayID
		if id == "" {
			id = t.ID
		}
		member := ""
		if idx, ok := idxByID[t.Owner]; ok && snap.Agents[idx].ParentID != "" {
			member = snap.Agents[idx].ID
		}
		v.Tasks = append(v.Tasks, taskView{ID: id, Title: model.OneLine(t.Title), Owner: t.Owner, Status: t.Status, Description: model.Clean(t.Description), BlockedBy: blocked, Member: member})
	}
	for _, w := range snap.Warnings {
		v.Warnings = append(v.Warnings, model.OneLine(w))
	}
	for _, a := range snap.Agents {
		if a.Seen.After(v.Updated) {
			v.Updated = a.Seen
		}
	}
	if !snap.Cleared.IsZero() {
		c := snap.Cleared
		v.Cleared = &c
	}
	v.AutoInputCount = len(snap.AutoInputs)
	v.AutoInputs = snap.AutoInputs[max(0, len(snap.AutoInputs)-autoInputsShown):]
	if len(snap.Agents) > 0 {
		lead := snap.Agents[0]
		if includeProcess {
			v.Process = process(lead, "")
		}
		v.ID = lead.ID
		v.Status, v.Started, v.Ended, v.Seen = lead.Status, lead.Started, ended(lead), lead.Seen
		v.Title = agentTitle(m, snap, lead, project)
		v.LatestTitle = latestTitle(m, snap, lead, project)
		v.Compacting = lead.Compacting
		v.CompactingAt = compactingTime(lead.Compacting, lead.CompactingAt)
		v.Effort = lead.Effort
		if f := lead.Fallback; f.To != "" {
			v.Fallback = &fallbackView{From: f.From, To: f.To, Trigger: f.Trigger, At: f.At}
		}
		v.Plan = lead.Plan
		v.autoContinueHeld = lead.AutoContinueHeld
		v.LastCheck = lastCheck(lead)
		v.EphemeralEnvs = runEphemeralEnvs(snap.Agents)
		v.Usage = usage(lead.Usage)
		v.Now, v.Tone = memberNowWith(snap, lead, engine, now, &assignIdx)
		if lead.Status == model.Done || lead.Status == model.Complete {
			v.Reply = finishedReply(lead)
		}
		v.Error, v.Upstream = leadError(lead)
		v.Patrol = newPatrolView(lead, now)
		if v.Tone == toneQuiet {
			v.Now = "" // the lead's assignment is already the card's title
		}
		v.Steps = recentSteps(lead.Steps, 8)
		v.lastAsk = endsAsking(lead)
		v.lastDone = doneReply(lead)
		v.lastWake = lead.Wakeup
		v.Said = saidLine(lead)
		for _, e := range lead.UserTurns {
			v.UserTurns = append(v.UserTurns, turnView(e))
		}
	}
	if v.Title == "" {
		v.Title = m.Profile.Name
	}
	cards := taskCardsWithMetadata(snap, metadata)
	v.Busy, v.Stuck = busyStuck(snap, now)
	order, _ := memberOrder(snap)
	for _, index := range order {
		if index == 0 {
			continue
		}
		a := snap.Agents[index]
		text, tone := memberNowWith(snap, a, engine, now, &assignIdx)
		card := taskCardOf(cards, a)
		if card != nil && card.Report != nil && card.Report.Summary != "" && a.Status.Ended() {
			text = model.OneLine(card.Report.Summary) // not the reply's trailing JSON block
		}
		busy, stuck := agentBusyStuck(a, now)
		parentID, depth := memberHierarchyByIndex(snap.Agents[0].ID, snap.Agents, idxByID, a)
		v.Members = append(v.Members, memberView{
			ID: a.ID, Name: memberName(a), ParentID: parentID, Depth: depth, Status: a.Status, CLI: externalCLI(a.Kind),
			CWD: a.Cwd, Compacting: a.Compacting, CompactingAt: compactingTime(a.Compacting, a.CompactingAt),
			Now: text, Tone: tone, Started: a.Started, Ended: ended(a), Usage: usage(a.Usage),
			Changes: len(a.Changes), Ask: a.Ask != nil, Task: card, Busy: busy, Stuck: stuck, Plan: a.Plan,
			Said: saidLine(a), Workflow: a.Workflow, Phase: a.Phase,
		})
	}
	populateTeamUsageRollups(m, snap, idxByID, &v)
	v.WebSearch = runSearches(snap)
	files := teamFiles(snap)
	v.Files = len(files)
	roots := projectRoots(cwd)
	for _, f := range files {
		v.Changes = append(v.Changes, fileView{Path: absolute(f.Path, cwd), Rel: projectPath(f.Path, roots), Kind: f.Kind, Added: f.Added, Removed: f.Removed, Owners: f.Members, At: f.At})
		if len(f.Owners) > 1 {
			v.Conflicts = append(v.Conflicts, conflictView{Label: f.Label, Path: absolute(f.Path, cwd), Owners: f.Owners, Members: f.Members})
		}
	}
	for i, a := range snap.Agents {
		if a.Ask == nil {
			continue
		}
		if i > 0 && a.OwnsRunner() && a.ParentID != "" && a.ParentID != snap.Agents[0].ID {
			continue
		}
		ask := askView{QuestionID: questionIdentity(m, a), Run: m.ID, Name: memberName(a), Kind: a.Ask.Kind, Text: model.Clean(a.Ask.Text), Options: a.Ask.Options, OptionNotes: a.Ask.OptionNotes, OptionPreviews: a.Ask.OptionPreviews, Multi: a.Ask.Multi, Risk: a.Ask.Risk, Plan: a.Ask.Plan, Preview: a.Ask.Preview, Questions: a.Ask.Questions, At: a.Ask.At, items: a.Ask.Items, async: a.Ask.Async, Async: a.Ask.Async && a.Status == model.Active}
		if a.Ask.Async {
			q, index, _ := a.Ask.AsyncItem()
			ask.Text, ask.Options, ask.OptionNotes = q.Text, q.Options, q.OptionNotes
			ask.Index, ask.Count, ask.items = index, len(a.Ask.Items), nil // no modal tab bar to probe
			ask.FollowUp = a.Status == model.Done
		}
		ask.ownsRunner = a.OwnsRunner()
		if a.ParentID != "" {
			ask.Agent = a.ID
		}
		if ask.Options == nil {
			ask.Options = []string{}
		}
		v.Asks = append(v.Asks, ask)
	}
	v.Effects = runEffects(snap, teamEffectLimit)
	perm := providers.LaunchPermission(m)
	v.Permission, v.PermissionArgs, v.PermissionFrom, v.PermissionAllowed = perm.Level, perm.Args, perm.From, perm.Allowed
	return v
}

func memberHierarchyByIndex(lead string, agents []model.Agent, idxByID map[string]int, a model.Agent) (*string, *int) {
	if a.ID == lead {
		depth := 0
		return nil, &depth
	}
	if _, exists := idxByID[a.ParentID]; a.ParentUnrecorded || !exists {
		return nil, nil
	}
	parent := a.ParentID
	seen := make(map[string]bool, 4)
	depth := 0
	cur := &a
	for cur.ID != lead {
		if seen[cur.ID] {
			return nil, nil
		}
		seen[cur.ID] = true
		if cur.ParentUnrecorded {
			return &parent, nil
		}
		pidx, exists := idxByID[cur.ParentID]
		if !exists {
			return &parent, nil
		}
		cur = &agents[pidx]
		depth++
	}
	return &parent, &depth
}

// memberHierarchy exposes only recorded links to members in this response.
// Presentation grouping under the Lead is not delegation evidence. A known
// parent can have unknown ancestry, so parentId may be set with depth null.
func memberHierarchy(lead string, byID map[string]model.Agent, a model.Agent) (*string, *int) {
	if a.ID == lead {
		depth := 0
		return nil, &depth
	}
	if _, exists := byID[a.ParentID]; a.ParentUnrecorded || !exists {
		return nil, nil
	}
	parent := a.ParentID
	seen, depth := map[string]bool{}, 0
	for a.ID != lead {
		if seen[a.ID] {
			return nil, nil
		}
		seen[a.ID] = true
		if a.ParentUnrecorded {
			return &parent, nil
		}
		var exists bool
		if a, exists = byID[a.ParentID]; !exists {
			return &parent, nil
		}
		depth++
	}
	return &parent, &depth
}

// agentTitle uses Argo's manual override, then the native session title,
// then the first prompt. Native names keep the CLI's full string regardless
// of whether the CLI generated them; only prompt fallbacks are formatted.
func agentTitle(m model.Manifest, snap model.Snapshot, lead model.Agent, project string) string {
	if title := model.OneLine(m.Title); title != "" {
		return title
	}
	if title := model.TitleLine(snap.Title); title != "" {
		return title
	}
	return model.FormatAutoTitle(lead.Task, titleCreated(m, snap), project, time.Local)
}

func titleCreated(m model.Manifest, snap model.Snapshot) time.Time {
	if m.Resume {
		// A resumed run's manifest created time is the resume time; only the
		// native record may date the original conversation. Zero stays
		// explicitly undated rather than pretending the resume day is creation.
		return snap.Created
	}
	return m.Created
}

// latestTitle is the automatic title the lead's most recent instruction would
// give (FT67-03, providers.LatestPromptTitle): the rename box offers it when a
// reused session has moved on to another task. Turns a CLI injects (no title
// of their own) and the 「继续」 Argo typed itself (FT50-01) are skipped; ""
// when no turn has one. It is only offered, never applied.
func latestTitle(m model.Manifest, snap model.Snapshot, lead model.Agent, project string) string {
	texts := make([]string, len(lead.UserTurns))
	for i, t := range lead.UserTurns {
		texts[i] = t.Text
	}
	for i := len(texts) - 1; i >= 0; i-- {
		if lead.UserTurns[i].Auto != nil {
			continue
		}
		if raw := providers.LatestPromptTitle(texts[i], texts[:i]); raw != "" {
			return model.FormatAutoTitle(raw, titleCreated(m, snap), project, time.Local)
		}
	}
	return ""
}

// leadError is the latest native error text of the lead, for the v1.25
// self-heal card. Only the newest one matters: earlier failures are history.
func leadError(a model.Agent) (string, bool) {
	for i := len(a.Entries) - 1; i >= 0; i-- {
		if a.Entries[i].Role == "error" && strings.TrimSpace(a.Entries[i].Text) != "" {
			return model.Clip(model.Clean(a.Entries[i].Text), 8000), a.Upstream
		}
	}
	return "", a.Upstream
}

// absolute makes a change path absolute against the agent's cwd, so the
// editor can open it.
func absolute(path, cwd string) string {
	if filepath.IsAbs(path) || cwd == "" {
		return path
	}
	return filepath.Join(cwd, path)
}

type symlinkDir struct {
	path string
	ok   bool
}

// symlinkResolver caches symlink resolution for one request so changedSince
// avoids repeated EvalSymlinks walks across cards and files in the same dir.
type symlinkResolver struct {
	paths map[string]string
	dirs  map[string]symlinkDir
}

func (r *symlinkResolver) resolve(raw string) string {
	clean := filepath.Clean(raw)
	if r.paths != nil {
		if resolved, ok := r.paths[clean]; ok {
			return resolved
		}
	} else {
		r.paths = make(map[string]string)
	}
	resolved := clean
	if runtime.GOOS == "windows" {
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			resolved = real
		}
		r.paths[clean] = resolved
		return resolved
	}
	base := filepath.Base(clean)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			resolved = real
		}
		r.paths[clean] = resolved
		return resolved
	}
	fi, err := os.Lstat(clean)
	if err != nil {
		r.paths[clean] = resolved
		return resolved
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			resolved = real
		}
		r.paths[clean] = resolved
		return resolved
	}
	dir := filepath.Dir(clean)
	if r.dirs == nil {
		r.dirs = make(map[string]symlinkDir)
	}
	rd, cached := r.dirs[dir]
	if !cached {
		if realDir, err := filepath.EvalSymlinks(dir); err == nil {
			rd = symlinkDir{path: realDir, ok: true}
		}
		r.dirs[dir] = rd
	}
	if rd.ok {
		resolved = filepath.Join(rd.path, base)
	}
	r.paths[clean] = resolved
	return resolved
}

// resolveThroughDir follows symlinks like resolve, and for a deleted file or
// dangling symlink resolves filepath.Dir via the directory cache and joins
// filepath.Base, matching resolvePath semantics with O(unique dirs) syscalls.
func (r *symlinkResolver) resolveThroughDir(raw string) string {
	clean := filepath.Clean(raw)
	if r.paths != nil {
		if resolved, ok := r.paths[clean]; ok {
			return resolved
		}
	} else {
		r.paths = make(map[string]string)
	}
	resolveDir := func() string {
		dir := filepath.Dir(clean)
		base := filepath.Base(clean)
		if r.dirs == nil {
			r.dirs = make(map[string]symlinkDir)
		}
		rd, cached := r.dirs[dir]
		if !cached {
			if realDir, err := filepath.EvalSymlinks(dir); err == nil {
				rd = symlinkDir{path: realDir, ok: true}
			}
			r.dirs[dir] = rd
		}
		if rd.ok {
			return filepath.Join(rd.path, base)
		}
		return clean
	}
	if runtime.GOOS == "windows" {
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			r.paths[clean] = real
			return real
		}
		resolved := resolveDir()
		r.paths[clean] = resolved
		return resolved
	}
	base := filepath.Base(clean)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		resolved := clean
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			resolved = real
		}
		r.paths[clean] = resolved
		return resolved
	}
	fi, err := os.Lstat(clean)
	if err != nil {
		resolved := resolveDir()
		r.paths[clean] = resolved
		return resolved
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			r.paths[clean] = real
			return real
		}
		resolved := resolveDir()
		r.paths[clean] = resolved
		return resolved
	}
	resolved := resolveDir()
	r.paths[clean] = resolved
	return resolved
}

// changedSince counts the files edited after at. Agents of one workspace may
// name a file through different symlinks (macOS /tmp is /private/tmp), so a
// path counts once by its resolved form; a deleted file keeps its own.
func changedSince(at time.Time, files []fileView) int {
	var resolver symlinkResolver
	return changedSinceWith(at, files, &resolver)
}

func changedSinceWith(at time.Time, files []fileView, r *symlinkResolver) int {
	if at.IsZero() {
		return 0
	}
	if r == nil {
		var local symlinkResolver
		r = &local
	}
	seen := map[string]bool{}
	for _, f := range files {
		if !f.At.After(at) {
			continue
		}
		seen[r.resolve(f.Path)] = true
	}
	return len(seen)
}

func changedSinceSlices(at time.Time, groups [][]fileView, r *symlinkResolver) int {
	if at.IsZero() || len(groups) == 0 {
		return 0
	}
	if r == nil {
		var local symlinkResolver
		r = &local
	}
	seen := map[string]bool{}
	for _, files := range groups {
		for _, f := range files {
			if !f.At.After(at) {
				continue
			}
			seen[r.resolve(f.Path)] = true
		}
	}
	return len(seen)
}

func summarize(v teamView) agentCard {
	s := agentCard{Run: v.Run, WS: v.WS, Terminal: v.Terminal, Profile: v.Profile, Engine: v.Engine, CLI: v.CLI, Leader: v.Leader, Autonomy: v.Autonomy, Notify: v.Notify, Budget: v.Budget, Status: v.Status, Title: v.Title, LatestTitle: v.LatestTitle, Activity: v.Now, Tone: v.Tone, Reply: v.Reply, CWD: v.CWD, Members: v.Members, Tasks: len(v.Tasks), Done: v.Done, Created: v.Created, Updated: v.Updated, Fork: v.Fork, HandedTo: v.HandedTo, Error: v.Error, Upstream: v.Upstream, ResetsClock: v.ResetsClock, ResumeText: v.ResumeText, Plan: v.Plan, LastCheck: v.LastCheck, Lanes: v.Lanes, EphemeralEnvs: v.EphemeralEnvs, Continue: v.Continue, TrustNotice: v.TrustNotice, Cleared: v.Cleared, ExitCode: v.ExitCode, EndReason: v.EndReason, EndMemory: v.EndMemory, EarlyEnd: v.EarlyEnd, HookFailure: v.HookFailure, Said: v.Said, Workflows: v.Workflows, Overlaps: v.Overlaps, Checkout: v.Checkout, EndsAsking: v.EndsAsking, Wakeup: v.Wakeup, BackgroundNames: v.BackgroundNames, UnreadReplies: v.UnreadReplies, View: v.View}
	s.Usage = v.Usage
	s.TreeUsage = v.TreeUsage
	s.summaryMembers = v.summaryMembers
	s.ID = v.ID
	s.ModelSelection = v.ModelSelection
	s.DefaultModel = v.DefaultModel
	s.Compacting = v.Compacting
	s.CompactingAt = compactingTime(v.Compacting, v.CompactingAt)
	s.Effort = v.Effort
	s.WaitingIDs = v.WaitingIDs
	s.Busy, s.Stuck, s.Patrol = v.Busy, v.Stuck, v.Patrol
	s.Permission, s.PermissionArgs, s.PermissionFrom, s.PermissionAllowed = v.Permission, v.PermissionArgs, v.PermissionFrom, v.PermissionAllowed
	s.Edited = v.Files > 0
	s.MemberRetention = v.MemberRetention
	if len(v.Asks) > 0 {
		ask := v.Asks[0]
		s.Ask = &ask
	}
	for _, e := range v.Effects {
		if e.Kind == "destructive" && len(s.Risky) < 3 {
			s.Risky = append(s.Risky, e)
		}
	}
	return s
}

// processItem is a message, a read-only event, or a block of actions.
type processItem struct {
	Type   string        `json:"type"` // "message", "event" or "steps"
	Name   string        `json:"name,omitempty"`
	ID     string        `json:"id,omitempty"`
	At     time.Time     `json:"at,omitempty"`
	Role   string        `json:"role,omitempty"`
	Label  string        `json:"label,omitempty"`
	Text   string        `json:"text,omitempty"`
	Steps  []model.Entry `json:"steps,omitempty"`
	Images []model.Image `json:"images,omitempty"`
}

type changeView struct {
	Path      string     `json:"path"`
	Rel       string     `json:"rel"`
	Kind      string     `json:"kind"`
	Added     int        `json:"added"`
	Removed   int        `json:"removed"`
	Edits     int        `json:"edits"`
	At        time.Time  `json:"at"`
	SavedAt   *time.Time `json:"savedAt,omitempty"` // FT50-02 (withSaves)
	pathScope            // FT84-01 (memberWithScopes)
}

type memberDetail struct {
	Run        string        `json:"run"`
	ID           string           `json:"id"`
	Name         string           `json:"name"`
	ParentID     *string          `json:"parentId"`
	Depth        *int             `json:"depth"`
	Lead         bool             `json:"lead"`
	Kind         string           `json:"kind"`
	CLI          string           `json:"cli,omitempty"`
	Engine       string           `json:"engine"`
	MainCLI      string           `json:"mainCLI"`
	Status       model.Status     `json:"status"`
	Started      time.Time        `json:"started"`
	Ended        time.Time        `json:"ended"`
	Seen         time.Time        `json:"seen"`
	CWD          string           `json:"cwd,omitempty"`
	Compacting   bool             `json:"compacting,omitempty"`
	CompactingAt time.Time        `json:"compactingAt,omitzero"`
	Activity     string           `json:"activity"`
	Usage        usageView        `json:"usage"`
	SubtreeUsage *usageRollupView `json:"subtreeUsage,omitempty"`
	Ask        *model.Ask    `json:"ask"`
	Busy       *busyView     `json:"busy,omitempty"`
	Stuck      *stuckView    `json:"stuck,omitempty"`
	Dispatch   string        `json:"dispatch"`
	Note       string        `json:"note"`
	NoRecord   bool          `json:"noRecord"` // native record not found yet
	Process    []processItem `json:"process"`
	Changes    []changeView  `json:"changes"`
	TaskStatus model.Status  `json:"taskStatus,omitempty"`
	// Assigned is the description of the task whose delegation started this
	// member (owner = its id), 「交代的任务」 (FT70-02); AssignedTask is that
	// task's shown id.
	Assigned     string      `json:"assigned,omitempty"`
	AssignedTask string      `json:"assignedTask,omitempty"`
	Task         *taskCard   `json:"task,omitempty"` // background tasks (v1.23)
	Result       *resultView `json:"result,omitempty"`
	Said         *saidView   `json:"said,omitempty"`     // FT97-01
	Workflow     string      `json:"workflow,omitempty"` // FT99-01
	Phase        string      `json:"phase,omitempty"`
	checkout     string      // the directory changes are scoped against
}

func compactingTime(compacting bool, at time.Time) time.Time {
	if !compacting {
		return time.Time{}
	}
	return at
}

// buildMember is a member's record: the dispatch once, then messages and
// the actions between them in order.
func buildMember(m model.Manifest, snap model.Snapshot, id string) (memberDetail, bool) {
	return buildMemberWithMetadata(m, snap, id, nil)
}

func buildMemberWithMetadata(m model.Manifest, snap model.Snapshot, id string, metadata map[string]providers.TaskMeta, resetAt ...time.Time) (memberDetail, bool) {
	idxByID := make(map[string]int, len(snap.Agents))
	for j := range snap.Agents {
		idxByID[snap.Agents[j].ID] = j
	}
	leadID := ""
	if len(snap.Agents) > 0 {
		leadID = snap.Agents[0].ID
	}
	for i, a := range snap.Agents {
		if a.ID != id {
			continue
		}
		parentID, depth := memberHierarchyByIndex(leadID, snap.Agents, idxByID, a)
		v := memberDetail{
			Run: m.ID, ID: a.ID, Name: memberName(a), ParentID: parentID, Depth: depth, Lead: a.ParentID == "", Kind: a.Kind, CLI: externalCLI(a.Kind),
			Engine: m.Profile.Engine, MainCLI: profileCLI(m.Profile), Status: a.Status, Started: a.Started, Ended: ended(a), Seen: a.Seen,
			CWD: a.Cwd, Compacting: a.Compacting, CompactingAt: compactingTime(a.Compacting, a.CompactingAt),
			Activity: model.Clean(a.Activity), Usage: usage(a.Usage), SubtreeUsage: computeMemberSubtreeUsage(m, snap, idxByID, i), Ask: a.Ask,
			NoRecord: a.Source == "" && !m.Demo, Process: []processItem{}, Changes: []changeView{},
		}
		v.Dispatch = a.Task
		if task := assignedTask(snap, a); task != nil {
			v.TaskStatus = task.Status
			if strings.TrimSpace(task.Description) != "" {
				v.Dispatch = task.Description
			}
			v.Note = task.ContentNote
		}
		v.Dispatch = model.Clean(v.Dispatch)
		for _, t := range snap.Tasks {
			if t.Owner == a.ID && a.ParentID != "" && strings.TrimSpace(t.Description) != "" {
				v.Assigned, v.AssignedTask = model.Clean(t.Description), cmp.Or(t.DisplayID, t.ID)
			}
		}
		cwd := a.Cwd
		if cwd == "" {
			cwd = m.CWD
		}
		roots := projectRoots(cwd)
		v.checkout = cwd
		v.Busy, v.Stuck = agentBusyStuck(a, time.Now())
		if len(resetAt) > 0 && stuckBeforeReset(v.Stuck, resetAt[0]) {
			v.Stuck = nil
		}
		for _, c := range a.Changes {
			v.Changes = append(v.Changes, changeView{Path: absolute(c.Path, cwd), Rel: projectPath(c.Path, roots), Kind: c.Kind, Added: c.Added, Removed: c.Removed, Edits: c.Edits, At: c.At})
		}
		v.Process = process(a, v.Dispatch)
		if taskID, ok := strings.CutPrefix(id, "task:"); ok {
			// Paired metadata supplies the family links. Only the requested
			// execution needs its check and worktree projected.
			if metadata != nil {
				snap.Agents = snap.Agents[i : i+1]
			}
			v.Task = taskCardsWithMetadata(snap, metadata)[taskID]
		}
		v.Result = memberResult(a)
		v.Said = saidLine(a)
		v.Workflow, v.Phase = a.Workflow, a.Phase
		return v, true
	}
	return memberDetail{}, false
}

func process(a model.Agent, dispatch string) []processItem {
	items := make([]processItem, 0, len(a.Entries)+1)
	var dispatchLine string
	if dispatch != "" && len(a.Entries) > 0 {
		dispatchLine = model.OneLine(dispatch)
	}
	steps := a.Steps
	flush := func(until *time.Time) {
		n := 0
		if until == nil {
			n = len(steps)
		} else {
			for n < len(steps) && !steps[n].Time.After(*until) {
				n++
			}
		}
		if n > 0 {
			block := steps[:n:n]
			steps = steps[n:]
			items = append(items, processItem{Type: "steps", At: block[0].Time, Steps: block})
		}
	}
	for _, e := range a.Entries {
		flush(&e.Time)
		if e.Origin == model.EntryPersonaRelay {
			items = append(items, processItem{Type: "event", Name: e.Role, ID: e.NativeID, At: e.Time, Role: "system", Text: e.Text})
			continue
		}
		if dispatch != "" {
			entryLine := model.OneLine(e.Text)
			if entryLine == dispatchLine || e.Role == "user" && strings.Contains(entryLine, dispatchLine) {
				continue
			}
		}
		items = append(items, processItem{Type: "message", At: e.Time, Role: e.Role, Label: roleLabel(e.Role), Text: model.Clean(e.Text), Images: e.Images})
	}
	flush(nil)
	return items
}

// leadPromptView names the lead prompt a Leader started with and the current
// one (providers.LeadPromptHash values).
type leadPromptView struct {
	Started string `json:"started"`
	Current string `json:"current"`
}

// leadPromptNotice is m's leadPrompt: nil unless m is a Leader whose recorded
// lead prompt differs from the current one (unknown counts as no notice).
func leadPromptNotice(m model.Manifest) *leadPromptView {
	if !m.Leader || m.LeadPromptHash == "" {
		return nil
	}
	cur, err := providers.LeadPromptHash()
	if err != nil || cur == "" || cur == m.LeadPromptHash {
		return nil
	}
	return &leadPromptView{Started: m.LeadPromptHash, Current: cur}
}

// runLanes merges the lanes of every Agent of the run, newest last, each once.
func runLanes(snap model.Snapshot) []string {
	var out []string
	for _, a := range snap.Agents {
		for _, l := range a.Lanes {
			out = append(slices.DeleteFunc(out, func(x string) bool { return x == l.Env }), l.Env)
		}
	}
	return out
}

// userClock writes t for people in the user's zone: the clock alone on
// now's day there, the date too on another; "" for no time.
func (s *Server) userClock(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	loc := time.Local
	if s.UserZone != nil {
		loc = s.UserZone()
	}
	lt, ln := t.In(loc), now.In(loc)
	if lt.Year() == ln.Year() && lt.YearDay() == ln.YearDay() {
		return lt.Format("15:04")
	}
	return lt.Format("01-02 15:04")
}

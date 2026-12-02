// Package digest builds the read-only daily review (docs/api.md v1.46): what
// ran, what finished, what is waiting for the user, background tasks, races,
// scheduled rounds and usage for a local time window. It reads Argo's existing
// records only; it never calls a model and never includes prompt or output
// text. The same projection renders JSON, Markdown, the web overlay and the
// scheduled off-machine message.
package digest

import "time"

// Agent states used by the report. They are deliberately coarser than the
// internal state model: the digest is a review, not a live status page.
const (
	StateWaiting = "waiting" // blocked on the user
	// StateIdle is an Agent whose turn finished while its CLI still runs: it
	// waits for the user to read the result and give the next step (US-05).
	StateIdle = "idle"
	// StateOpen (FT148-01) is a finished turn whose result the user already
	// read while the CLI stays open: 空闲, folded into one line, not content.
	StateOpen      = "open"
	StateError     = "error"     // failed or upstream error
	StateStuck     = "stuck"     // suspected stuck
	StateRunning   = "running"   // still working
	StateDone      = "done"      // finished (successfully, for a task)
	StateCancelled = "cancelled" // cancelled by the user; omitted by Build
)

const (
	KindAgent = "agent"
	KindTask  = "task"
)

// Workspace is one grouping key. Unassigned entries use an empty ID and the
// display name "其他".
type Workspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Agent is one managed Agent or background task. Only identity, status and
// counts are kept; prompts, questions and answers never enter this type.
type Agent struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	CLI         string    `json:"cli,omitempty"`
	Kind        string    `json:"kind"` // agent | task
	WorkspaceID string    `json:"workspaceId,omitempty"`
	State       string    `json:"state"`
	StatusText  string    `json:"statusText"`
	Reason      string    `json:"reason,omitempty"`
	Leader      bool      `json:"leader,omitempty"`
	Started     time.Time `json:"started,omitzero"`
	Ended       time.Time `json:"ended,omitzero"`
	DurationSec int64     `json:"durationSec"`
	HasPlan     bool      `json:"hasPlan,omitempty"`
	PlanDone    int       `json:"planDone,omitempty"`
	PlanTotal   int       `json:"planTotal,omitempty"`
	Files       *int      `json:"files,omitempty"`
	Commits     *int      `json:"commits,omitempty"`
	// Engine and Session name an Agent's native conversation, so a review
	// row can resume it after its terminal is gone (WF-19).
	Engine  string `json:"engine,omitempty"`
	Session string `json:"session,omitempty"`
	// Place is the worktree the Agent runs in (nametags.Place); NameTag is
	// the suffix that tells same-titled Agents of a workspace apart
	// (FT143-03), shown after the title and never stored in it.
	// Profile is the launch profile's name, the CLI the sidebar's suffix
	// names (CLI is what ran, which two profiles can share).
	Place   string `json:"-"`
	Profile string `json:"-"`
	NameTag string `json:"nameTag,omitempty"`
	// Dirs are where it ran (an Agent's cwd, a task's workdir and worktree,
	// removed or not). Never rendered: they scope a workspace's usage
	// (BG61-03).
	Dirs []string `json:"-"`
	// Effects (FT4-05) are the run's commands inside the window that act
	// outside the machine or cannot be undone, oldest first (FT4-03).
	// EffectsCapped: the run keeps only its latest 50, so earlier ones of
	// the window may be missing.
	Effects       []Effect `json:"effects,omitempty"`
	EffectsCapped bool     `json:"effectsCapped,omitempty"`
	// Closed: the user closed its terminal (end reason user_close), the
	// 「被关」 of the usage section's top Agents (FT24-03).
	Closed bool `json:"closed,omitempty"`
	// OutputTokens and Cost are the run's usage inside the window (FT24-03);
	// nil when none of its sessions was counted.
	OutputTokens *int64   `json:"outputTokens,omitempty"`
	Cost         *float64 `json:"cost,omitempty"`
	CostPartial  bool     `json:"costPartial,omitempty"`
}

// Effect is one external or destructive command of an Agent's run (FT4-03
// classification). Command is the command with secrets masked and clipped;
// like the ledger wording it is shown on this machine only: the outbound
// copy keeps What and the counts. Member names the team member that ran it,
// "" for the Agent itself.
type Effect struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"` // external | destructive
	What    string    `json:"what"`
	Command string    `json:"command"`
	Failed  bool      `json:"failed,omitempty"`
	Member  string    `json:"member,omitempty"`
}

// RaceMember is one row of a same-task comparison.
type RaceMember struct {
	Name        string `json:"name"`
	CLI         string `json:"cli,omitempty"`
	State       string `json:"state"`
	Check       string `json:"check,omitempty"` // none|waiting|running|passed|failed|timeout|error|skipped
	DurationSec int64  `json:"durationSec"`
	Commits     int    `json:"commits"`
	Files       int    `json:"files"`
	Winner      bool   `json:"winner,omitempty"`
}

// Race is one same-task comparison's result.
type Race struct {
	ID          string       `json:"id"`
	WorkspaceID string       `json:"workspaceId,omitempty"`
	Repo        string       `json:"repo,omitempty"`
	Base        string       `json:"base,omitempty"`
	Created     time.Time    `json:"created,omitzero"`
	Winner      string       `json:"winner,omitempty"`
	Check       string       `json:"check,omitempty"`
	CheckState  string       `json:"checkState,omitempty"`
	Settled     bool         `json:"settled"`
	Members     []RaceMember `json:"members"`
	Reason      string       `json:"reason,omitempty"`
	// Dirs are the members' workdirs and worktrees (see Agent.Dirs).
	Dirs []string `json:"-"`
}

// ScheduleRun is one scheduled-task round. Summary and error text are
// intentionally not carried: the digest only says whether the round ran.
type ScheduleRun struct {
	ID          string     `json:"id"`
	ItemID      string     `json:"itemId"`
	WorkspaceID string     `json:"workspaceId,omitempty"`
	Name        string     `json:"name"`
	Mode        string     `json:"mode,omitempty"`
	Status      string     `json:"status"`            // running|done|failed|skipped|missed
	Trigger     string     `json:"trigger,omitempty"` // schedule|manual|catchup
	Reason      string     `json:"reason,omitempty"`
	Plan        time.Time  `json:"plan"`
	Started     time.Time  `json:"started,omitzero"`
	Finished    *time.Time `json:"finished,omitempty"`
}

// Requirement statuses, the v1.33 ledger's own values.
const (
	ReqOpen       = "open"
	ReqDoing      = "doing"
	ReqDone       = "done"
	ReqDeclined   = "declined"
	ReqSuperseded = "superseded"
	ReqDismissed  = "dismissed" // UD-12: not a requirement; left out of 需求
)

// Requirement is one team-run ledger item (docs/api.md v1.33) created or
// changed inside the window. Summary is the user's own one-line wording and
// Evidence/Reason the Lead's record, both clipped; they are shown on this
// machine only and never leave it (OutboundMarkdown). Task is set only when
// the completing background task's record exists, so the row can open it.
type Requirement struct {
	Run          string    `json:"run"`
	Lead         string    `json:"lead,omitempty"`
	ID           string    `json:"id"`
	WorkspaceID  string    `json:"workspaceId,omitempty"`
	Status       string    `json:"status"`
	Summary      string    `json:"summary"`
	Evidence     string    `json:"evidence,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	Task         string    `json:"task,omitempty"`
	SupersededBy string    `json:"supersededBy,omitempty"`
	Created      time.Time `json:"created"`
	Updated      time.Time `json:"updated"`
}

// LocalRepo (FT148-03) is one repository an Agent of the workspace works in
// that still has uncommitted files or commits on no remote. nil counts are
// unknown (git failed or timed out); a repository without any remote has no
// unpushed count.
type LocalRepo struct {
	WorkspaceID string `json:"workspaceId,omitempty"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	Uncommitted *int   `json:"uncommitted,omitempty"`
	Unpushed    *int   `json:"unpushed,omitempty"`
}

// UsageRow is one CLI or model line. Cost is nil when no matching price is
// configured; the renderer shows "—" rather than inventing an amount.
type UsageRow struct {
	Name        string   `json:"name"`
	Input       int64    `json:"input"`
	Output      int64    `json:"output"`
	CacheRead   int64    `json:"cacheRead"`
	CacheWrite  int64    `json:"cacheWrite"`
	Requests    int64    `json:"requests"`
	Total       int64    `json:"total"`
	Cost        *float64 `json:"cost,omitempty"`
	CostPartial bool     `json:"costPartial,omitempty"`
}

// Usage scopes.
const (
	UsageMachine   = "machine"
	UsageWorkspace = "workspace"
)

// Usage is the window's token accounting, reusing the v1.34 data and pricing
// rules. CacheHitRatio is cacheRead / (input + cacheRead + cacheWrite), the
// share of the whole prompt served from cache; nil when there was no prompt.
type Usage struct {
	// Scope is UsageMachine, or UsageWorkspace when the review is filtered
	// to one workspace and only usage inside its roots is counted (US-09).
	Scope         string     `json:"scope"`
	HasData       bool       `json:"hasData"`
	Input         int64      `json:"input"`
	Output        int64      `json:"output"`
	CacheRead     int64      `json:"cacheRead"`
	CacheWrite    int64      `json:"cacheWrite"`
	Requests      int64      `json:"requests"`
	Total         int64      `json:"total"`
	CacheHitRatio *float64   `json:"cacheHitRatio,omitempty"`
	Cost          *float64   `json:"cost,omitempty"`
	CostPartial   bool       `json:"costPartial,omitempty"`
	Currency      string     `json:"currency,omitempty"`
	ByCLI         []UsageRow `json:"byCli"`
	ByModel       []UsageRow `json:"byModel"`
	// ByAgent (FT24-03) is the 5 Argo runs with the most tokens, each with
	// its final state and duration from the review's own rows; Other sums
	// the sessions no run maps to, per cwd.
	ByAgent []AgentUsage `json:"byAgent"`
	Other   *OtherUsage  `json:"other,omitempty"`
	// runs is every run's usage, largest first: Build annotates the Agent
	// rows with it and picks ByAgent.
	runs []AgentUsage
}

// AgentUsage is one row of 「最多的 5 个 Agent」. Name is the run's title;
// State, Closed and DurationSec come from the review's row for the run
// (State is empty when the run has no row in the window).
type AgentUsage struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspaceId,omitempty"`
	CLI         string `json:"cli,omitempty"`
	Engine      string `json:"engine,omitempty"`
	Session     string `json:"session,omitempty"`
	NameTag     string `json:"nameTag,omitempty"`
	State       string `json:"state,omitempty"`
	Closed      bool   `json:"closed,omitempty"`
	DurationSec int64  `json:"durationSec,omitempty"`
	UsageRow
}

// OtherUsage is 「其他」: sessions Argo did not start, Dirs naming their cwds
// (largest first, at most 5).
type OtherUsage struct {
	UsageRow
	Dirs     []UsageRow `json:"dirs"`
	unpriced bool
}

// WorkspaceReport groups one workspace's content. Empty slices are omitted by
// the renderer's section headings.
type WorkspaceReport struct {
	ID        string        `json:"id,omitempty"`
	Name      string        `json:"name"`
	Agents    []Agent       `json:"agents"`
	Tasks     []Agent       `json:"tasks"`
	Races     []Race        `json:"races"`
	Schedules []ScheduleRun `json:"schedules"`
	// Requirements are ordered 完成, 进行中, 待办, 不做, 被取代.
	Requirements []Requirement `json:"requirements"`
	// Local is 「本地还有」 (FT148-03). It is state, not a change: it never
	// makes a report non-empty.
	Local []LocalRepo `json:"local"`
}

// Todo is the next day's carry-over: an Agent whose own plan still has open
// steps. It contains no step text, only progress.
type Todo struct {
	Kind        string `json:"kind"`
	ID          string `json:"id"`
	Title       string `json:"title"`
	CLI         string `json:"cli,omitempty"`
	WorkspaceID string `json:"workspaceId,omitempty"`
	Workspace   string `json:"workspace"`
	HasPlan     bool   `json:"hasPlan"`
	PlanDone    int    `json:"planDone"`
	PlanTotal   int    `json:"planTotal"`
	Reason      string `json:"reason,omitempty"`
	Engine      string `json:"engine,omitempty"`
	Session     string `json:"session,omitempty"`
	NameTag     string `json:"nameTag,omitempty"`
}

// Report is one window's review. From is inclusive and To exclusive, in the
// daemon's local timezone; both carry their offset.
type Report struct {
	From        time.Time         `json:"from"`
	To          time.Time         `json:"to"`
	Timezone    string            `json:"timezone"`
	GeneratedAt time.Time         `json:"generatedAt"`
	Notes       []string          `json:"notes,omitempty"`
	Warnings    []string          `json:"warnings,omitempty"`
	Workspaces  []WorkspaceReport `json:"workspaces"`
	// Merged (FT24-02) is filled only for windows of two or more local days.
	Merged []Merged `json:"merged"`
	Usage  Usage    `json:"usage"`
	Todos  []Todo   `json:"todos"`
}

// Empty reports whether nothing changed in the window (FT148-04): no run
// ended, failed, asked or left an unread result, none started, and there is
// no race, schedule round, requirement change, merged commit or external or
// destructive command (FT4-05). Usage, read open Agents and runs going on
// since before the window are not content; neither are notes and warnings.
func (r Report) Empty() bool {
	for _, m := range r.Merged {
		if m.Total > 0 {
			return false
		}
	}
	hasChange := func(list []Agent) bool {
		for i := range list {
			a := &list[i]
			switch {
			case len(a.Effects) > 0: // a push or a delete is a change (FT4-05)
				return true
			case a.State == StateOpen:
			case a.State == StateRunning && a.Started.Before(r.From):
			default:
				return true
			}
		}
		return false
	}
	for i := range r.Workspaces {
		w := &r.Workspaces[i]
		if len(w.Races) > 0 || len(w.Schedules) > 0 || len(w.Requirements) > 0 {
			return false
		}
		if hasChange(w.Agents) || hasChange(w.Tasks) {
			return false
		}
	}
	return true
}

// Counts summarizes a workspace for compact headings.
func (w WorkspaceReport) Counts() (waiting, idle, problems, running, done int) {
	count := func(list []Agent) {
		for i := range list {
			switch list[i].State {
			case StateWaiting:
				waiting++
			case StateIdle:
				idle++
			case StateError, StateStuck:
				problems++
			case StateRunning:
				running++
			case StateDone:
				done++
			}
		}
	}
	count(w.Agents)
	count(w.Tasks)
	return
}

// Package schedule implements opt-in scheduled tasks in the loomd serve
// process. The platform adapter owns task dispatch, terminals and workspace
// validation; this package owns cron parsing, the durable run ledger,
// concurrency policy and notices.
package schedule

import (
	"errors"
	"time"

	"loom/internal/agent/model"
)

type Mode string

const (
	ModeAgent Mode = "agent"
	ModeShell Mode = "shell"
)

// Autonomy is the task launcher's level list (model.AutonomyLevels);
// scheduled agent tasks default to readonly and only an explicit save can
// widen them.
const (
	AutonomyReadonly  = model.AutonomyReadonly
	AutonomyWorkspace = model.AutonomyWorkspace
	AutonomyShell     = model.AutonomyShell
	AutonomyFull      = model.AutonomyFull
)

type RunStatus string

const (
	RunRunning RunStatus = "running"
	RunDone    RunStatus = "done"
	RunFailed  RunStatus = "failed"
	RunUnknown RunStatus = "unknown"
	RunSkipped RunStatus = "skipped"
	RunMissed  RunStatus = "missed"
)

// Trigger values. A catch-up round (FT55-01) re-runs the latest slot missed
// while loomd was down; its Plan is that slot, so a restart cannot repeat it.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
	TriggerCatchUp  = "catchup"
)

// Notify levels (FT55-02) decide in loomd whether a finished scheduled round
// becomes a notice; every round is recorded either way. New items default to
// NotifyFailure; state version 1 items are upgraded to NotifyAlways, the
// behaviour they had (storage.go upgrades).
const (
	NotifyAlways  = "always"
	NotifyFailure = "failure"
	NotifyOff     = "off"
)

// Item is one scheduled task. New items are always saved disabled; only an
// explicit update may enable them.
type Item struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Cron        string `json:"cron"`
	ProjectID   string `json:"projectId"`
	WorkspaceID string `json:"workspaceId"`
	Dir         string `json:"dir"`
	Mode        Mode   `json:"mode"`
	// agent mode
	Role     string `json:"role,omitempty"`
	CLI      string `json:"cli,omitempty"`
	Autonomy string `json:"autonomy,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	// shell mode
	Command string `json:"command,omitempty"`

	// CatchUp runs the latest missed slot once after loomd comes back (FT55-01).
	CatchUp bool   `json:"catchUp,omitempty"`
	Notify  string `json:"notify,omitempty"`

	Enabled bool      `json:"enabled"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// ItemView adds computed scheduling state for the settings page. Invalid is
// set for an item the state file contains but the daemon refuses to run; the
// state file is never rewritten, so the user can fix or delete it in place.
type ItemView struct {
	Item
	NextRun       *time.Time `json:"nextRun,omitempty"`
	LastRun       *Run       `json:"lastRun,omitempty"`
	Invalid       bool       `json:"invalid,omitempty"`
	InvalidReason string     `json:"invalidReason,omitempty"`
	// Precheck is the latest process-local environment check for this item.
	// Stale means its directory or CLI changed since that check.
	Precheck *PrecheckResult `json:"precheck,omitempty"`
}

// Run is one round. Plan is the scheduled minute and the idempotency key for
// scheduled rounds. A manual round has Trigger and a unique Plan.
type Run struct {
	ID         string    `json:"id"`
	ItemID     string    `json:"itemId"`
	Plan       time.Time `json:"plan"`
	Trigger    string    `json:"trigger"` // schedule | manual | catchup
	Status     RunStatus `json:"status"`
	TaskID     string    `json:"taskId,omitempty"`
	TerminalID string    `json:"terminalId,omitempty"`
	Summary    string    `json:"summary,omitempty"`
	Error      string    `json:"error,omitempty"` // Chinese summary (apierr)
	// ErrorDetail is the original text behind Error, ErrorCode its code.
	ErrorDetail string     `json:"errorDetail,omitempty"`
	ErrorCode   string     `json:"errorCode,omitempty"`
	Started     time.Time  `json:"started"`
	Finished    *time.Time `json:"finished,omitempty"`
}

// Notice is delivered on the same authenticated WebSocket pattern as
// automation notices; the extra target fields let the page open the task or
// terminal.
type Notice struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	At         time.Time `json:"at"`
	ItemID     string    `json:"itemId,omitempty"`
	RunID      string    `json:"runId,omitempty"`
	WS         string    `json:"ws,omitempty"`
	TaskID     string    `json:"taskId,omitempty"`
	TerminalID string    `json:"terminalId,omitempty"`
}

var (
	ErrNotFound = errors.New("定时任务不存在")
	ErrInvalid  = errors.New("定时任务参数无效")
	ErrBusy     = errors.New("上一轮仍在运行")
)

// AgentSpec is one background task dispatch. The adapter must use the same
// implementation as `loomd task start`.
type AgentSpec struct {
	Name     string
	Prompt   string
	Workdir  string
	Role     string
	CLI      string
	Autonomy string
}

type AgentState struct {
	Ended   bool
	Failed  bool
	Outcome string
	Summary string
	Error   string
	// ErrorSummary and ErrorCode are the task's Error for people
	// (providers.TaskMeta); "" summary when Error already is one.
	ErrorSummary string
	ErrorCode    string
}

// AgentRunner starts and observes provider tasks. Start must validate role,
// CLI and autonomy with the task launcher.
type AgentRunner interface {
	Start(AgentSpec) (string, error)
	Status(taskID string) (AgentState, error)
}

// ShellSpec runs a command in a new background terminal without an Agent.
type ShellSpec struct {
	WS      string
	CWD     string
	Command string
	Title   string
}

type ShellState struct {
	Alive    bool
	ExitCode *int
}

type ShellRunner interface {
	Start(ShellSpec) (terminalID string, err error)
	Status(terminalID string) (ShellState, error)
	// Kill removes an exited terminal so a long-lived schedule keeps at most
	// one background terminal per item. A terminal that is still alive is
	// never killed by the scheduler.
	Kill(terminalID string) error
}

// Validator resolves the target directory through the workspace scope check
// and rejects a workspace that does not belong to the project.
type Validator interface {
	Resolve(projectID, workspaceID, dir string) (string, error)
}

// Package notify pushes off-machine notifications to a Feishu/Lark custom bot
// or a generic webhook. It owns the target configuration, the event fan-out,
// the persisted per-target outbox, rate limiting and retries. The outbox
// survives a loomd restart (docs/api.md v1.39 and feat/notify-outbox).
package notify

import (
	"encoding/json"
	"reflect"
	"strings"
	"time"
)

// Events are the only names a target may subscribe to.
const (
	EventAgentQuestion = "agent.question"
	EventAgentError    = "agent.error"
	EventAgentContinue = "agent.continue"
	// EventAgentDone is a turn that ended (working → done, EX1-09); new
	// targets leave it off. EventAgentStuck is the first time a run is
	// suspected stuck or looping, once per run.
	EventAgentDone  = "agent.done"
	EventAgentStuck = "agent.stuck"
	// EventAgentBudget is a run crossing a user-set time/token/cost budget
	// (the budget guard). Only the crossing notifies; nothing is stopped.
	EventAgentBudget = "agent.budget"
	EventTaskDone    = "task.done"
	EventTaskFailed  = "task.failed"
	// EventTaskQuestion is a background task without a leader run that ended
	// its round with a question or a blocker (FT20-05); one with a leader
	// keeps task.done, its lead answers.
	EventTaskQuestion   = "task.question"
	EventScheduleResult = "schedule.result"
	// EventSCMResult is a clicked SCM build that failed or timed out;
	// EventSCMPassed one that passed (FT139-02). loomd follows the build, so
	// both arrive with every page closed.
	EventSCMResult = "scm.result"
	EventSCMPassed = "scm.passed"
	// EventDigest is the scheduled daily review (v1.46). It is addressed to
	// explicitly chosen targets, never to an event subscription, so it is not
	// in AllEvents.
	EventDigest = "notify.digest"

	// EventTest is the synchronous test message; it never depends on state.
	EventTest = "notify.test"
)

// AllEvents lists the selectable event names in UI order.
var AllEvents = []string{EventAgentQuestion, EventAgentError, EventAgentStuck, EventAgentBudget, EventAgentContinue, EventAgentDone, EventTaskDone, EventTaskFailed, EventTaskQuestion, EventScheduleResult, EventSCMResult, EventSCMPassed}

const (
	KindLark = "lark"
	KindJSON = "json"

	MaxTargets = 5
	// MaxBodyRunes is the includeBody summary cap.
	MaxBodyRunes = 300

	maxName   = 100
	maxURL    = 2048
	maxSecret = 512
)

// Target is one persisted notification destination. Secret is stored only in
// the 0600 config file; no API response carries it.
type Target struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
	// statefile:discard-safe notify: Older writers retain kind=apns targets verbatim as foreign targets, including this member.
	Push         *PushDevice `json:"push,omitempty"`
	Events       []string    `json:"events"`
	IncludeBody  bool        `json:"includeBody"`
	OnlyWhenAway bool        `json:"onlyWhenAway"`
	Enabled      bool        `json:"enabled"`
	// extra are the members a newer build added: written back as they
	// were, never interpreted (BG54-02).
	extra map[string]json.RawMessage
}

// targetMembers are the JSON names of Target's own fields.
var targetMembers = func() map[string]bool {
	out := map[string]bool{}
	typ := reflect.TypeOf(Target{})
	for i := 0; i < typ.NumField(); i++ {
		if name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ","); name != "" {
			out[name] = true
		}
	}
	return out
}()

// UnmarshalJSON keeps the members this build does not know.
func (t *Target) UnmarshalJSON(b []byte) error {
	type plain Target
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return err
	}
	*t = Target(p)
	for k, v := range all {
		if !targetMembers[k] {
			if t.extra == nil {
				t.extra = map[string]json.RawMessage{}
			}
			t.extra[k] = v
		}
	}
	return nil
}

// MarshalJSON writes the newer build's members back next to this build's.
func (t Target) MarshalJSON() ([]byte, error) {
	type plain Target
	b, err := json.Marshal(plain(t))
	if err != nil || len(t.extra) == 0 {
		return b, err
	}
	return withMembers(b, t.extra)
}

// withMembers adds extra's members that the object b does not have.
func withMembers(b []byte, extra map[string]json.RawMessage) ([]byte, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if _, ok := all[k]; !ok {
			all[k] = v
		}
	}
	return json.Marshal(all)
}

// knownEvent reports whether this build sends event.
func knownEvent(event string) bool {
	for _, e := range AllEvents {
		if e == event {
			return true
		}
	}
	return false
}

// HasEvent reports whether the target subscribed to event.
// task.question is also delivered to a target that chose task.done: such a
// question was a task.done before the event existed (BG63-01), and a target
// configured then must not go silent after the upgrade.
func (t Target) HasEvent(event string) bool {
	for _, e := range t.Events {
		if e == event || event == EventTaskQuestion && e == EventTaskDone {
			return true
		}
	}
	return false
}

// AgentInfo is what the notification needs from the Agent state stream. WS and
// WSName may be empty when the run's workspace is gone.
type AgentInfo struct {
	WS       string
	WSName   string
	Run      string
	Title    string
	Terminal string
	Question string
	Text     string
	Error    string
	// Notify is the run's effective level (its own, else its workspace's):
	// model.NotifyAll, model.NotifyNeeds or "" to follow the global choice.
	Notify string
	// Browser: the question is a browser ask-user, done on the Mac only (FT132-01).
	Browser bool
	// Async: the Agent asked without stopping and is still working (Codex
	// request_user_input_async, FT104-03).
	Async bool
	// Reply is the finished turn's answer gist (FT61-01), agent.done's body;
	// Stuck says why the run looks stuck, agent.stuck's body (EX1-09).
	Reply string
	Stuck string
	// Interrupted: the run's done is a turn the user broke off (Esc, the
	// phone's 「打断」); Reset: it is the card's 「重置状态」. Neither is a
	// finished turn, so neither is agent.done (BG376-01).
	Interrupted bool
	Reset       bool
}

// AgentQuestion keeps a member's question and its own evidence time together.
type AgentQuestion struct {
	ID      string
	At      time.Time
	Text    string
	Browser bool
	Async   bool
}

// AgentStateEvidence carries the questions, completion or failure from the view that
// published the state event. The run may have moved on by delivery time.
type AgentStateEvidence struct {
	Questions    []AgentQuestion // read-only, shared by hub subscribers
	NativeAt     time.Time       // completion or failure before display debounce
	Reply        string
	Error        string
	Text         string
	SuppressDone bool // the observed turn was interrupted or the card was reset
}

// Message is one notification before it is rendered for a target.
type Message struct {
	// ID is the logical event identity (deterministic from the event and
	// its evidence), used by the outbox to deduplicate a re-observed event.
	// EventID is the host-namespaced identity written into the generic
	// webhook payload; the outbox fills it in.
	ID      string
	EventID string
	Event   string
	Title   string
	// Short is Title without the workspace and Agent names, sent to a target
	// that does not include the summary; empty means Title is already bare.
	Short    string
	Body     string
	Markdown string // digest only: the review in Markdown
	WS       string
	Run      string
	TaskID   string
	Terminal string
	URL      string
	// Level is the Agent's notification level (FT18-01), "" to follow.
	Level string
	At    time.Time
	// AwayOnly: sent only while the user is away, whatever the target's
	// onlyWhenAway (FT104-03: an async question does not stop the Agent).
	AwayOnly bool
}

// DigestMessage is the daily review handed to SendDigest. Plain is the short
// one-line summary used as the generic webhook body.
type DigestMessage struct {
	Title    string
	Markdown string
	Plain    string
	At       time.Time
}

// DigestDelivery is one target's synchronous result.
type DigestDelivery struct {
	Target string    `json:"target"`
	Name   string    `json:"name,omitempty"`
	OK     bool      `json:"ok"`
	Status int       `json:"status,omitempty"`
	Code   int       `json:"code,omitempty"`
	Error  string    `json:"error,omitempty"`
	At     time.Time `json:"at"`
}

// TargetStatus is the last delivery result of one target and its current
// outbox counts.
type TargetStatus struct {
	ID         string     `json:"id"`
	LastAt     *time.Time `json:"lastAt,omitempty"`
	LastOK     bool       `json:"lastOk"`
	LastStatus int        `json:"lastStatus,omitempty"`
	LastError  string     `json:"lastError,omitempty"`
	Queued     int        `json:"queued"`
	Failed     int        `json:"failed"`
	Attempts   int        `json:"attempts,omitempty"`
}

// Status is GET /api/notify/status.
type Status struct {
	Present     bool           `json:"present"`
	Away        bool           `json:"away"`
	LastPresent *time.Time     `json:"lastPresent,omitempty"`
	Targets     []TargetStatus `json:"targets"`
}

// TestResult is the synchronous result of a test message.
type TestResult struct {
	OK     bool
	Status int
	Code   int
	Reason string
}

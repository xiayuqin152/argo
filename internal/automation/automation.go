// Package automation implements the opt-in v1.25 cross-review and failure
// feedback loops. Platform adapters own observation, roles, task execution and
// message delivery; this package never runs a CLI or writes to a remote service.
package automation

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"loom/internal/statefile"
)

const (
	MaxReviewRounds = 2
	MaxFeedback     = 3
)

// AgentEvent describes one member's native lifecycle state, not the aggregate
// team state. A normal Stop maps to "done"; process exits and resets must not
// be reported as a normal Stop. At identifies the native turn completion.
type AgentEvent struct {
	Run, Member, WS, CWD, CLI string
	Status                    string
	At, Started               time.Time
	Interrupted, Initial      bool
	Paths                     []string // only files changed by this member
	// Chain is the review budget's identity: tasks continued with `task
	// send` or re-dispatched with --again share their first task's two
	// rounds. Empty means Member.
	Chain string
	Error error // source observation failed; never a lifecycle Stop
}

type AgentSource interface {
	SubscribeAgents(context.Context) (<-chan AgentEvent, error)
}

// Role CLI names must be canonical commands, not display names. ReadOnly must
// describe permissions enforced by the task launcher, not just its prompt.
type Role struct {
	Name, CLI string
	ReadOnly  bool
}

type RoleTable interface {
	ForAgent(ctx context.Context, run, member string) (Role, error)
	Reviewer(ctx context.Context) (Role, error)
}

type ChangeSet struct {
	Repo, Branch, Base, Revision, Patch string
	Paths                               []string // repo-relative, including deleted files
	Truncated                           bool
}

type ChangeReader interface {
	Changes(context.Context, AgentEvent) (ChangeSet, error)
}

type ReviewRequest struct {
	Agent   AgentEvent
	Role    Role
	Changes ChangeSet
	Round   int
	Prompt  string
}

type Finding struct {
	Path      string `json:"path"`
	Side      string `json:"side"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Severity  string `json:"severity"` // P0, P1, P2, P3
	Body      string `json:"body"`
}

type ReviewResult struct {
	TaskID   string    `json:"taskId"`
	Findings []Finding `json:"findings"`
}

// Review must dispatch with request.Role's enforced read-only permissions and
// wait for a terminal task result. Cancellation stops waiting; it must never
// terminate the coder. TaskID is the reviewer identity used for local notes.
type Reviewer interface {
	Review(context.Context, ReviewRequest) (ReviewResult, error)
}

type FindingNote struct {
	WS, Repo, Base, TaskID, CLI string
	Finding                     Finding
}

type NoteWriter interface {
	CreateFinding(context.Context, FindingNote) (string, error) // → the note ID
}

type FailureKind string

const (
	MRCheck FailureKind = "mr_check"
	Command FailureKind = "command"
	SCM     FailureKind = "scm"
)

// Branch refers to an exact local checkout and branch, never a remote repo
// name. WS and Repo must already have passed the producing feature's scope
// checks. An adapter resolves an MR to its source worktree before emitting it.
type Branch struct {
	WS   string `json:"ws"`
	Repo string `json:"repo"`
	Name string `json:"branch"`
}

// ID identifies one execution (check-run ID, terminal ID + block seq, build
// ID). Signature identifies the recurring failure within that source, without
// execution IDs/timestamps. Re-observing ID never sends it again; a new ID with
// the same signature consumes another of the three feedback attempts.
type Failure struct {
	Branch
	Kind                          FailureKind
	ID, Signature, Title, Snippet string
	// Ref is where the user finds the failure (FT126-04): "term:<id>:<seq>"
	// for a command block, "mr:<repo>!<number>" for an MR check, "" else.
	Ref   string
	Error error // observation/query error, never a business failure
	// Command failures (D80): the terminal and block they came from, and Run
	// when that terminal is an Agent's own (the failure goes to that Agent).
	Terminal string
	Seq      int64
	Run      string
}

type FailureSource interface {
	Kind() FailureKind
	SubscribeFailures(context.Context) (<-chan Failure, error)
}

type OwnerResolver interface {
	Owner(context.Context, Branch) (string, error) // one live run, error if missing/ambiguous
}

// Delivery must use the shared Agent queue, with When:"queue", Submit:true
// and Source:"automation". It must never fall back to raw PTY input.
type Delivery interface {
	Deliver(ctx context.Context, run, text string, o Origin) error
}

// Origin says which switch sent a queued message and why (FT126-04): the
// queue shows it instead of a bare "automation".
type Origin struct {
	Switch string `json:"switch"`        // the setting that sent it: failureFeedback
	Label  string `json:"label"`         // 「失败回传 2/3」
	Why    string `json:"why"`           // the failure's title
	Kind   string `json:"kind"`          // mr_check | command | scm
	Ref    string `json:"ref,omitempty"` // Failure.Ref
}

type Options struct {
	Agents     AgentSource
	Roles      RoleTable
	Changes    ChangeReader
	Reviewer   Reviewer
	Notes      NoteWriter
	Failures   []FailureSource
	Owners     OwnerResolver
	Delivery   Delivery
	ConfigFile string // empty: $XDG_CONFIG_HOME/loom/automation.json
	StateFile  string // empty: $XDG_STATE_HOME/loom/automation.json
}

type Service struct {
	opts Options
	mu   sync.Mutex
	cfg  Settings
	doc  savedState
	// handing: notices whose findings are being handed to the coder.
	handing map[string]bool
	// untext unregisters reloadText.
	untext func()

	ctx, crossCtx, feedbackCtx      context.Context
	cancel, stopCross, stopFeedback context.CancelFunc
	started, closed                 bool
	activeReviews                   map[string]*activeReview
	activeFailures                  map[string]bool
	dropped                         droppedFailures // BG184-01, memory only
	subs                            map[chan Notice]struct{}
	wg                              sync.WaitGroup
}

func New(o Options) (*Service, error) {
	if err := o.paths(); err != nil {
		return nil, err
	}
	s := &Service{opts: o, activeReviews: map[string]*activeReview{}, activeFailures: map[string]bool{}, subs: map[chan Notice]struct{}{}}
	var cfg settingsFile
	if _, _, err := readJSON(configKind, o.ConfigFile, &cfg); err != nil {
		return nil, err
	}
	s.cfg = cfg.Settings
	found, lost, err := readJSON(stateKind, o.StateFile, &s.doc)
	if err != nil {
		return nil, err
	}
	if found && (s.doc.Reviews == nil || s.doc.Failures == nil) {
		if _, err := stateKind.Quarantine(o.StateFile, errors.New("缺少 reviews 或 failures")); err != nil {
			return nil, err
		}
		found, lost = false, true
	}
	if !found {
		s.doc = savedState{Version: stateKind.Current, Reviews: map[string]reviewRecord{}, Failures: map[string]failureRecord{}, Notices: []Notice{}}
	}
	if lost && (s.cfg.CrossReview || s.cfg.FailureFeedback) {
		// The review rounds and feedback budgets are gone; restarting them
		// from zero could send an Agent the same review or failure again.
		// Turn both off until the user turns them back on.
		s.cfg = Settings{}
		if err := configKind.Write(o.ConfigFile, settingsFile{Version: configKind.Current}); err != nil {
			return nil, err
		}
		statefile.Report(statefile.Warning{Component: stateKind.Name, Reason: "budgets-lost",
			Message: "自动化记录不可用，交叉审阅与失败反馈的轮次无从核对，已把两项都关闭；确认后可在设置里重新打开"})
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	unreload, unlock := statefile.OnTextRewritten(s.reloadText), statefile.LockText(stateKind.Name, s.lockText)
	s.untext = func() { unreload(); unlock() }
	return s, nil
}

// Start subscribes only to enabled features, independently of any open page.
// Persisted switches with unavailable adapters remain visibly inactive in Status.
func (s *Service) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.closed {
		return
	}
	s.started = true
	s.configureLocked()
}

func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	s.mu.Unlock()
	if s.untext != nil {
		s.untext()
	}
	s.wg.Wait()
}

// reloadText takes the state file back after the purge of internal data
// rewrote the notices in it (BG123-01), so the next save does not undo it.
func (s *Service) reloadText() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadTextLocked()
}

// lockText is the service's LockText: the purge rewrites the file while no
// save of the service can run, and the service takes it back before one can.
func (s *Service) lockText(path string, fn func() error) error {
	if path != s.opts.StateFile {
		return fn()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := fn(); err != nil {
		return err
	}
	s.reloadTextLocked()
	return nil
}

func (s *Service) reloadTextLocked() {
	var doc savedState
	if found, _, err := readJSON(stateKind, s.opts.StateFile, &doc); err != nil || !found || doc.Reviews == nil || doc.Failures == nil {
		return
	}
	s.doc = doc
}

func (s *Service) configureLocked() {
	// Preserve a running feature when only the other switch changes.
	if (!s.cfg.CrossReview || s.crossMissing() != "") && s.stopCross != nil {
		s.stopCross()
		s.stopCross, s.crossCtx = nil, nil
	}
	if (!s.cfg.FailureFeedback || s.feedbackMissing() != "") && s.stopFeedback != nil {
		s.stopFeedback()
		s.stopFeedback, s.feedbackCtx = nil, nil
	}
	if s.cfg.CrossReview && s.crossMissing() == "" && s.stopCross == nil {
		s.crossCtx, s.stopCross = context.WithCancel(s.ctx)
		s.wg.Add(1)
		go s.watchAgents(s.crossCtx)
	}
	if s.cfg.FailureFeedback && s.feedbackMissing() == "" && s.stopFeedback == nil {
		s.feedbackCtx, s.stopFeedback = context.WithCancel(s.ctx)
		for _, src := range s.opts.Failures {
			s.wg.Add(1)
			go s.watchFailures(s.feedbackCtx, src)
		}
	}
}

func (s *Service) watchAgents(ctx context.Context) {
	defer s.wg.Done()
	ch, err := s.opts.Agents.SubscribeAgents(ctx)
	if err != nil {
		s.reportError(ctx, "订阅 Agent 状态失败", err)
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				if ctx.Err() == nil {
					s.reportError(ctx, "Agent 状态订阅中断", errors.New("事件源已关闭"))
				}
				return
			}
			if ev.Error != nil {
				s.reportError(ctx, "读取 Agent 状态失败", ev.Error)
				continue
			}
			if ev.Status != "done" || ev.Initial || ev.Interrupted {
				continue
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.reportError(ctx, "自动交叉审阅失败", s.HandleAgent(ctx, ev))
			}()
		}
	}
}

func (s *Service) watchFailures(ctx context.Context, src FailureSource) {
	defer s.wg.Done()
	ch, err := src.SubscribeFailures(ctx)
	if err != nil {
		s.reportError(ctx, "订阅失败事件失败", err)
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				if ctx.Err() == nil {
					s.reportError(ctx, "失败事件订阅中断", errors.New(string(src.Kind())+" 事件源已关闭"))
				}
				return
			}
			if ev.Kind != src.Kind() {
				s.reportError(ctx, "失败事件来源不匹配", fmt.Errorf("%s 发出了 %s", src.Kind(), ev.Kind))
				continue
			}
			// A command block's own error goes to HandleFailure, which decides
			// quietly (D80: the user's shell is not the automation's business
			// unless handed off; BG208-01: a late handoff reports it).
			if ev.Error != nil && ev.Kind != Command {
				s.reportError(ctx, "读取失败片段失败", ev.Error)
				continue
			}
			s.reportError(ctx, "失败自动回传失败", s.HandleFailure(ctx, ev))
		}
	}
}

// featureContext links direct in-process event submissions to the same switch
// cancellation as subscriptions, so disabling also stops in-flight work.
func featureContext(parent, feature context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(feature, cancel)
	if feature.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

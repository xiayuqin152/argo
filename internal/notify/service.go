package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/auth"
	"loom/internal/paths"
	"loom/internal/redact"
	"loom/internal/schedule"
	"loom/internal/statefile"
)

const (
	defaultRateLimit   = 20
	defaultRateWindow  = time.Minute
	defaultDedupWindow = 30 * time.Second
	defaultAwayAfter   = 2 * time.Minute
	defaultTimeout     = 10 * time.Second
	// maxDigestMarkdown bounds the Lark card and generic webhook payload. The
	// digest renderer is already compact; this is a transport guard.
	maxDigestMarkdown = 28000
)

// Options configures a Service. Every field has a production default; tests
// override the clock, HTTP client, task source and backoff.
type Options struct {
	ConfigFile string
	// OutboxFile is the durable delivery history (notify-outbox.json). When
	// empty it follows ConfigFile's directory if that was given explicitly
	// (tests and embedders), else $XDG_STATE_HOME/loom.
	OutboxFile string
	// InstallationKey is the daemon's existing private access token. It is
	// never stored in the outbox; its domain-separated hash namespaces this
	// installation's records. Embedders default to the token next to OutboxFile.
	InstallationKey string
	Client          *http.Client
	Now             func() time.Time
	Timeout         time.Duration
	APNS            *APNSClient
	// VerifyDevice authenticates the gateway credential for self-registration.
	VerifyDevice func(id, token string) (bool, error)
	// DeviceActive rereads pairing state before each APNs delivery.
	DeviceActive func(id string) (bool, error)

	// RateLimit messages per RateWindow per target. A message over the
	// budget waits in the outbox instead of being dropped.
	RateLimit  int
	RateWindow time.Duration
	// DedupWindow merges an Agent flapping back into the same state.
	DedupWindow time.Duration
	// AwayAfter is how long without a presence report counts as away.
	AwayAfter time.Duration
	// RetryDelays are the waits after the first failed attempts; later
	// attempts double the last one up to MaxRetryDelay. A record is retried
	// until its OutboxTTL expires.
	RetryDelays []time.Duration
	// MaxRetryDelay caps the exponential backoff.
	MaxRetryDelay time.Duration
	// OutboxTTL bounds how long a decided message may wait for delivery;
	// OutboxPerTarget and OutboxTotal bound the file and the history.
	OutboxTTL       time.Duration
	OutboxPerTarget int
	OutboxTotal     int
	// OutboxPoll is the target worker's idle wake-up.
	OutboxPoll time.Duration

	// AgentInfo resolves a run's display identity. nil keeps the run's id.
	AgentInfo func(run string) (AgentInfo, bool)
	// Tasks lists background task records. nil uses providers.ListTasks.
	Tasks func() ([]providers.TaskMeta, error)
	// Builds streams tracked remote builds from extensions; nil sends no build events.
	Builds BuildSource
	// SCM is an alias for Builds kept for existing unit tests.
	SCM BuildSource
	// External lists the sessions running outside Argo (UD-01). nil sends no
	// external-session events; every poll is one incremental observation.
	External func(ctx context.Context) ([]ExternalSession, error)
	// ExternalInterval is how often External is polled.
	ExternalInterval time.Duration
	// WorkspaceName resolves an explicit dispatch. WorkspaceOf locates
	// races that recorded only a repository.
	WorkspaceName func(id string) string
	WorkspaceOf   func(path string) (id, name string)

	Logf func(format string, args ...any)

	// HealthChanged is called (on its own goroutine) when a target reaches
	// or stays above FailWarnAfter failures in a row, or recovers from it.
	HealthChanged func()
}

// FailWarnAfter failed messages in a row put a target into the status bar's
// health warnings (FT16-01).
const FailWarnAfter = 3

type agentRuntime struct {
	lastState string
	lastAt    time.Time // the last state's evidence time
	sent      map[string]time.Time
	questions map[string]struct{} // structured questions already observed on this run
	turns     agentTurns
}

// A restored run can replay native history or the same PTY bytes with a
// newer display time. Keep just the last evidence, never the reply text.
type agentTurns struct {
	run, terminal string
	offset        int64
	done, failed  time.Time
}

func (t *agentTurns) advance(run, state string, ev *AgentStateEvidence) bool {
	switch {
	case state == "error":
		if !ev.NativeAt.After(t.failed) {
			return false
		}
		t.failed = ev.NativeAt // remember failures merged by the flap window too
	case ev.DoneOffset != 0:
		if ev.Terminal == t.terminal && ev.DoneOffset <= t.offset {
			return false
		}
		t.terminal, t.offset = ev.Terminal, ev.DoneOffset
	default:
		if !ev.NativeAt.After(t.done) {
			return false
		}
		t.done = ev.NativeAt
	}
	t.run = run
	return true
}

type targetRuntime struct {
	mu         sync.Mutex
	sent       []time.Time
	lastAt     *time.Time
	lastOK     bool
	lastStatus int
	lastError  string
	attempts   int
	// fails counts the messages that failed in a row (each after its own
	// retries) with the delivery settings failKey.
	fails   int
	failKey string
	// stop ends this target's one long-lived delivery worker; wake asks it
	// to re-read the outbox (a new record, a manual retry, a config change);
	// done closes when that worker goroutine exits.
	// They are guarded by Service.mu, not mu.
	stop chan struct{}
	wake chan struct{}
	done chan struct{}
}

// AgentSource reports states and their notification evidence from the Agent
// event hub. A startup snapshot carries a state time before the daemon started.
type AgentSource interface {
	OnAgentNotification(fn func(ws, run, state string, at time.Time, evidence AgentStateEvidence)) func()
}

// StuckSource is an AgentSource that also reports a run turning suspected
// stuck (EX1-09): since is when it started looking stuck.
type StuckSource interface {
	OnAgentStuck(fn func(ws, run string, since time.Time)) func()
}

// ScheduleSource is the existing scheduled-task notice stream.
type ScheduleSource interface {
	Subscribe(ctx context.Context) (<-chan schedule.Notice, func())
}

// Service owns the target configuration and all in-memory delivery state.
type Service struct {
	opts Options

	mu      sync.RWMutex
	cfg     config
	runtime map[string]*targetRuntime
	// removed holds the targets a PUT dropped less than schedule.UndoWindow
	// ago, with the secret the page never has, so 撤销 can put one back
	// (FT141-01). Memory only: a restart forgets them.
	removed map[string]removedTarget

	agentMu      sync.Mutex
	agents       map[string]*agentRuntime
	removedTurns []agentTurns // only removed runs count against the history bound
	// stuck: runs whose agent.stuck was decided (sent or baseline), EX1-09.
	stuck map[string]bool

	taskMu     sync.Mutex
	taskSeen   map[string]string
	taskGen    uint64
	taskGenSet bool
	taskSrc    *taskSource

	// raceSeen dedupes the one summary a settled same-task race sends. A race
	// member's own task.done/task.failed is never sent separately.
	raceMu   sync.Mutex
	raceSeen map[string]bool

	noticeMu   sync.Mutex
	noticeSeen map[string]bool
	scmStates  map[string]string // build id → state of the last SCM snapshot; nil before the first (FT139-02)
	scmSince   time.Time         // when the first SCM snapshot arrived (BG225-01)

	// outbox is the durable delivery record (notify-outbox.json), guarded by
	// outboxMu. hostID inside it namespaces every eventID.
	outboxMu sync.Mutex
	outbox   outboxFile
	// A failed write leaves bounded in-memory decisions/results to flush on
	// the next worker poll. No further attempt starts until that write succeeds.
	outboxDirty bool
	// outboxReadOnly is set when notify-outbox.json belongs to another version
	// and must not be overwritten; target workers park instead of polling.
	outboxReadOnly bool

	externalMu   sync.Mutex
	externalSeen map[string]externalSeen

	lastPresent atomic.Int64 // UnixNano; 0 means never reported
	forceAway   atomic.Bool  // test hook only

	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	stops  []func()
	// workers waits for the delivery workers and source loops, so Close
	// returns only after no goroutine can still write the outbox file.
	workers sync.WaitGroup
	// untext unregisters the purge reload and text lock.
	untext func()
	// started separates what happened after notifications began from what was
	// already there on the first look: tasks that finished, Agent states that
	// began. It is the time the event sources were subscribed — the first
	// target's configuration for a daemon that has run without one — so the
	// first target does not receive days of existing state.
	started time.Time

	// The event sources are attached at Start but only subscribed when at
	// least one target exists, so an unused feature adds no scanning.
	sourceMu       sync.Mutex
	agentSource    AgentSource
	scheduleSource ScheduleSource
	sourcesOn      bool
}

// New loads the configuration and the delivery outbox (an absent file is
// empty) and starts one delivery worker per configured target. Start
// subscribes to the live event sources.
func New(o Options) (*Service, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if o.Client == nil {
		o.Client = &http.Client{Timeout: o.Timeout, CheckRedirect: noRedirect}
	} else if o.Client.CheckRedirect == nil {
		c := *o.Client
		c.CheckRedirect = noRedirect
		o.Client = &c
	}
	if o.RateLimit <= 0 {
		o.RateLimit = defaultRateLimit
	}
	if o.RateWindow <= 0 {
		o.RateWindow = defaultRateWindow
	}
	if o.DedupWindow <= 0 {
		o.DedupWindow = defaultDedupWindow
	}
	if o.AwayAfter <= 0 {
		o.AwayAfter = defaultAwayAfter
	}
	if o.RetryDelays == nil {
		o.RetryDelays = []time.Duration{time.Second, 2 * time.Second}
	}
	if o.MaxRetryDelay <= 0 {
		o.MaxRetryDelay = defaultMaxRetryDelay
	}
	if o.OutboxTTL <= 0 {
		o.OutboxTTL = defaultOutboxTTL
	}
	if o.OutboxPerTarget <= 0 {
		o.OutboxPerTarget = defaultOutboxPerTarget
	}
	if o.OutboxTotal <= 0 {
		o.OutboxTotal = defaultOutboxTotal
	}
	if o.OutboxPoll <= 0 {
		o.OutboxPoll = defaultOutboxPoll
	}
	if o.ExternalInterval <= 0 {
		o.ExternalInterval = 5 * time.Second
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	explicitConfig := o.ConfigFile != ""
	if o.ConfigFile == "" {
		dir, err := paths.ConfigDir()
		if err != nil {
			return nil, err
		}
		o.ConfigFile = filepath.Join(dir, "notify.json")
	}
	if o.OutboxFile == "" {
		if explicitConfig {
			o.OutboxFile = filepath.Join(filepath.Dir(o.ConfigFile), "notify-outbox.json")
		} else {
			dir, err := paths.StateDir()
			if err != nil {
				return nil, err
			}
			o.OutboxFile = filepath.Join(dir, "notify-outbox.json")
		}
	}
	if o.InstallationKey == "" {
		var err error
		o.InstallationKey, err = auth.LoadToken(filepath.Join(filepath.Dir(o.OutboxFile), "token"))
		if err != nil {
			return nil, fmt.Errorf("读取通知所属安装的身份失败：%w", err)
		}
	}
	cfg, err := readConfig(o.ConfigFile)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: o, cfg: cfg, runtime: map[string]*targetRuntime{}, removed: map[string]removedTarget{},
		agents: map[string]*agentRuntime{}, stuck: map[string]bool{}, taskSeen: map[string]string{},
		taskSrc:      &taskSource{},
		externalSeen: map[string]externalSeen{},
		noticeSeen:   map[string]bool{}, raceSeen: map[string]bool{}, ctx: ctx, cancel: cancel, started: o.Now(),
	}
	if err := s.loadOutbox(); err != nil {
		cancel()
		return nil, err
	}
	s.mu.Lock()
	for _, t := range cfg.Targets {
		rt := &targetRuntime{}
		if saved, ok := s.outbox.Targets[t.ID]; ok {
			rt.lastAt, rt.lastOK, rt.lastStatus, rt.lastError, rt.attempts =
				saved.LastAt, saved.LastOK, saved.LastStatus, saved.LastError, saved.Attempts
			if t.Enabled && saved.FailKey == deliveryKey(t) {
				rt.fails, rt.failKey = saved.Fails, saved.FailKey
			}
		}
		s.runtime[t.ID] = rt
		s.startWorkerLocked(t.ID)
	}
	s.mu.Unlock()
	unreload := statefile.OnTextRewritten(func() {
		s.reloadOutbox()
		s.taskSrc.invalidate()
	})
	unlock := statefile.LockText(outboxKind.Name, s.lockOutboxText)
	s.untext = func() { unreload(); unlock() }
	return s, nil
}

// Close stops all subscriptions and background workers. The outbox file is
// left as it is: the next start resumes its unexpired pending records and
// keeps its history.
func (s *Service) Close() {
	s.once.Do(func() {
		s.cancel()
		s.mu.Lock()
		dones := make([]<-chan struct{}, 0, len(s.runtime))
		for id := range s.runtime {
			if done := s.stopWorkerLocked(id); done != nil {
				dones = append(dones, done)
			}
		}
		s.mu.Unlock()
		s.sourceMu.Lock()
		stops := s.stops
		s.stops = nil
		s.sourceMu.Unlock()
		for _, stop := range stops {
			if stop != nil {
				stop()
			}
		}
		waitWorkers(dones)
		s.workers.Wait()
		if s.opts.APNS != nil {
			s.opts.APNS.http.CloseIdleConnections()
		}
		if s.untext != nil {
			s.untext()
			s.untext = nil
		}
	})
}

// Start attaches the Agent and scheduled-task streams. Subscriptions begin
// only when a target exists (now or after the first PUT), so a daemon that
// never configures notifications does not keep the Agent poller alive.
func (s *Service) Start(agents AgentSource, schedules ScheduleSource) {
	s.sourceMu.Lock()
	s.agentSource, s.scheduleSource = agents, schedules
	s.sourceMu.Unlock()
	s.ensureSources()
}

func (s *Service) ensureSources() {
	s.sourceMu.Lock()
	defer s.sourceMu.Unlock()
	if s.sourcesOn || s.ctx.Err() != nil {
		return
	}
	s.mu.RLock()
	active := len(s.cfg.Targets) > 0
	s.mu.RUnlock()
	if !active {
		return
	}
	buildSrc := s.opts.Builds
	if buildSrc == nil {
		buildSrc = s.opts.SCM
	}
	if s.agentSource == nil && s.scheduleSource == nil && s.opts.External == nil && buildSrc == nil {
		return // unit tests drive the handlers directly
	}
	s.sourcesOn = true
	s.started = s.now() // set before any source can deliver
	if s.agentSource != nil {
		s.stops = append(s.stops, s.agentSource.OnAgentNotification(func(ws, run, state string, at time.Time, evidence AgentStateEvidence) {
			s.handleAgentState(ws, run, state, at, &evidence)
		}))
		if stuck, ok := s.agentSource.(StuckSource); ok {
			s.stops = append(s.stops, stuck.OnAgentStuck(s.HandleAgentStuck))
		}
	}
	if s.scheduleSource != nil {
		ch, stop := s.scheduleSource.Subscribe(s.ctx)
		s.stops = append(s.stops, stop)
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			for {
				select {
				case <-s.ctx.Done():
					return
				case n, ok := <-ch:
					if !ok {
						return
					}
					s.onScheduleNotice(n)
				}
			}
		}()
	}
	if buildSrc != nil {
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			s.followSCM(buildSrc(s.ctx))
		}()
	}
	if s.opts.External != nil {
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			s.externalLoop()
		}()
	}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		s.taskLoop()
	}()
}

// Present records a page presence report. Test mode forceAway ignores it.
func (s *Service) Present() {
	if s.forceAway.Load() {
		return
	}
	s.lastPresent.Store(s.now().UnixNano())
}

// Leave is the user's 「我先走了」 (FT23-01): away from now on, without
// waiting AwayAfter; the next Present (the user is back) ends it.
func (s *Service) Leave() { s.lastPresent.Store(0) }

// ForceAway and ForcePresent are test hooks (LOOM_NOTIFY_TEST_HOOK=1). They
// are not reachable in a normal daemon.
func (s *Service) ForceAway() { s.forceAway.Store(true) }
func (s *Service) ForcePresent() {
	s.forceAway.Store(false)
	s.lastPresent.Store(s.now().UnixNano())
}

func (s *Service) now() time.Time {
	return s.opts.Now()
}

// Away reports whether no fresh presence report exists. A page that never
// reported is away, so a fresh daemon still notifies.
func (s *Service) Away(at time.Time) bool {
	if s.forceAway.Load() {
		return true
	}
	ns := s.lastPresent.Load()
	if ns == 0 {
		return true
	}
	return at.Sub(time.Unix(0, ns)) > s.opts.AwayAfter
}

// noQuestionBody is the waiting notice's body when the Agent asked nothing
// structured; the same words the Mac panel and the page show.
const noQuestionBody = "问题内容见终端"

// HandleAgentState handles a state reported without a snapshot, using the
// configured AgentInfo resolver. The live hub provides evidence with its events.
func (s *Service) HandleAgentState(ws, run, state string, at time.Time) {
	s.handleAgentState(ws, run, state, at, nil)
}

func (s *Service) handleAgentState(ws, run, state string, at time.Time, evidence *AgentStateEvidence) {
	if state == "waiting" && evidence != nil && len(evidence.Questions) > 0 {
		var info AgentInfo
		for _, q := range evidence.Questions {
			if !s.noteAgentState(run, state, q.At, q.ID, nil) {
				continue
			}
			if info.Run == "" {
				info = s.agentInfo(ws, run)
			}
			info.Question, info.Browser, info.Async = q.Text, q.Browser, q.Async
			s.sendAgentState(info, state, q.At, q.ID, nil)
		}
		return
	}
	if evidence != nil && !evidence.NativeAt.IsZero() {
		at = evidence.NativeAt
	}
	var turn *AgentStateEvidence
	if evidence != nil && (state == "done" && !evidence.SuppressDone && (evidence.DoneOffset != 0 || !evidence.NativeAt.IsZero()) ||
		state == "error" && !evidence.NativeAt.IsZero()) {
		turn = evidence
	}
	if !s.noteAgentState(run, state, at, "", turn) {
		return
	}
	if state == "done" && evidence != nil && evidence.SuppressDone {
		return
	}
	info := s.agentInfo(ws, run)
	if evidence != nil {
		info.Question, info.Browser, info.Async = "", false, false
		info.Reply, info.Error, info.Text = evidence.Reply, evidence.Error, evidence.Text
	} else if state == "done" && (info.Interrupted || info.Reset) {
		return
	}
	s.sendAgentState(info, state, at, "", turn)
}

func (s *Service) sendAgentState(info AgentInfo, state string, at time.Time, questionID string, turn *AgentStateEvidence) {
	if questionID == "" && turn == nil && !s.claimAgentSent(info.Run, state, at) {
		return
	}
	event := ""
	switch state {
	case "waiting":
		event = EventAgentQuestion
	case "error", "ptyd-restarted":
		event = EventAgentError
	case "done":
		event = EventAgentDone
	}
	body := strings.TrimSpace(info.Question)
	if event == EventAgentError {
		body = strings.TrimSpace(info.Error)
		if body == "" {
			body = strings.TrimSpace(info.Text)
		}
		if state == "ptyd-restarted" {
			body = "ptyd 已重启，Agent 被中断，可在页面恢复"
		}
	} else if event == EventAgentDone {
		body = strings.TrimSpace(info.Reply)
	} else if body == "" {
		// Without a question the state label would only repeat the title
		// (「X 等你回答」 / 「等你回答」, review L2).
		body = noQuestionBody
	}
	suffix := "等你回答"
	if event == EventAgentDone {
		suffix = "做完了"
	} else if event == EventAgentError {
		suffix = "出错"
	} else if info.Browser {
		// FT132-01: nothing here can complete it; only the Agent's own request
		// is quoted, never the page.
		suffix = "在浏览器里等你"
		body += "\n请回到 Mac 上的 Argo 完成，这里不能代为完成"
	} else if info.Async {
		suffix = "问了一个问题，但没停下，还在继续做"
	}
	msg := s.agentMessage(event, info, suffix, body, at)
	if questionID != "" {
		msg.ID = eventIdentity(event, info.Run, questionID)
	} else if turn != nil && turn.DoneOffset != 0 {
		msg.ID = eventIdentity(event, info.Run, turn.Terminal, strconv.FormatInt(turn.DoneOffset, 10))
	}
	// FT104-03: an async question goes out only while the user is away.
	msg.AwayOnly = event == EventAgentQuestion && info.Async
	s.dispatch(msg)
}

// AgentBudget reports a run crossing one of the user's budget thresholds.
// loomd already announced the crossing once (the manifest records it), so
// every call is one notice; the event never stops or switches anything.
func (s *Service) AgentBudget(ws, run, body string) {
	info := s.agentInfo(ws, run)
	msg := s.agentMessage(EventAgentBudget, info, "超出预算", strings.TrimSpace(body), s.now())
	s.dispatch(msg)
}

// agentInfo resolves a run's display identity; an unknown run keeps its id.
func (s *Service) agentInfo(ws, run string) AgentInfo {
	info := AgentInfo{WS: ws, Run: run}
	if s.opts.AgentInfo != nil {
		if ai, ok := s.opts.AgentInfo(run); ok {
			if ai.WS == "" {
				ai.WS = ws
			}
			ai.Run = run
			info = ai
		}
	}
	return info
}

// agentMessage is one Agent event as every target sees it. Title names the
// workspace and the Agent; Short is the same event without them, for targets
// that do not include the summary (FT14-01). The event identity is the
// event, the run and the evidence time, so a re-observed state keeps the
// same ID across restarts and a receiver can deduplicate.
func (s *Service) agentMessage(event string, info AgentInfo, suffix, body string, at time.Time) Message {
	if at.IsZero() {
		at = s.now()
	}
	name := strings.TrimSpace(info.Title)
	if name == "" {
		name = "Agent"
	}
	return Message{
		ID:    eventIdentity(event, info.Run, strconv.FormatInt(at.UnixNano(), 10)),
		Event: event, Title: composeTitle(info.WSName, name, suffix), Short: composeTitle("", "Agent", suffix),
		Body: summary(body), WS: info.WS, Run: info.Run, Terminal: info.Terminal, Level: info.Notify,
		URL: s.agentURL(info.WS, info.Terminal), At: at.UTC(),
	}
}

// eventIdentity hashes the stable parts of one event into a short id. It is
// deterministic and independent of the target, so every target of the same
// event carries the same identity; the outbox prefixes it with the host id.
func eventIdentity(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])[:32]
}

// HandleAgentStuck is a run turning suspected stuck (EX1-09, the EX1-02
// threshold the sidebar uses). Each run is sent once, however often the flag
// comes and goes. The source decides what is new: it reports only a run it
// saw turn stuck after it started watching (BG368-01). since is when the run
// started looking stuck (a tool's start, the last activity, the first
// failure), often long before that, so it is no baseline.
func (s *Service) HandleAgentStuck(ws, run string, since time.Time) {
	s.agentMu.Lock()
	seen := s.stuck[run]
	s.stuck[run] = true
	s.agentMu.Unlock()
	if seen {
		return
	}
	info := s.agentInfo(ws, run)
	s.dispatch(s.agentMessage(EventAgentStuck, info, "疑似卡住", strings.TrimSpace(info.Stuck), since))
}

// stuckSeen reports whether run's agent.stuck was already decided.
func (s *Service) stuckSeen(run string) bool {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	return s.stuck[run]
}

// AutoContinue sends one v1.45 message when automatic continuation stops or
// fails. status is "stopped" or "failed"; the caller already enforces once.
func (s *Service) AutoContinue(ws, run, status, body string) {
	suffix := "自动续跑已停止"
	if status == "failed" {
		suffix = "自动续跑失败"
	}
	s.dispatch(s.agentMessage(EventAgentContinue, s.agentInfo(ws, run), suffix, body, s.now()))
}

// Compare completions on the turn clock even if several callbacks drain at
// once. Other states retain their observation-time flap window.
func (s *Service) agentDedupTime(state string, at time.Time) time.Time {
	if state == "done" && !at.IsZero() {
		return at
	}
	return s.now()
}

// Claim questions and identified turns before resolving the current card.
func (s *Service) noteAgentState(run, state string, at time.Time, questionID string, turn *AgentStateEvidence) bool {
	now := s.agentDedupTime(state, at)
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	rt := s.agents[run]
	if state == "" {
		if rt != nil && rt.turns.run != "" {
			if len(s.removedTurns) == s.opts.OutboxTotal {
				s.removedTurns = s.removedTurns[1:]
			}
			s.removedTurns = append(s.removedTurns, rt.turns)
		}
		delete(s.agents, run)
		delete(s.stuck, run)
		return false
	}
	if rt == nil {
		rt = &agentRuntime{sent: map[string]time.Time{}}
		for i, turns := range s.removedTurns {
			if turns.run == run {
				rt.turns = turns
				s.removedTurns = slices.Delete(s.removedTurns, i, i+1)
				break
			}
		}
		s.agents[run] = rt
	}
	if turn != nil && !rt.turns.advance(run, state, turn) {
		return false // replays must not change the current state
	}
	var seen bool
	if questionID != "" {
		if rt.questions == nil {
			rt.questions = map[string]struct{}{}
		}
		_, seen = rt.questions[questionID]
		rt.questions[questionID] = struct{}{}
	}
	// History can arrive in several snapshots, including after a live
	// observation. Remember old question IDs without rearming a live state.
	if at.IsZero() || at.Before(s.started) {
		if rt.lastAt.Before(s.started) {
			rt.lastState, rt.lastAt = state, at
		}
		return false
	}
	if turn != nil && state == "done" {
		// Real turns can be much shorter than the fallback flap window.
		rt.sent[state] = at
		rt.lastState, rt.lastAt = state, at
		return true
	}
	if questionID != "" {
		rt.lastState, rt.lastAt = state, at
		return !seen
	}
	// A turn shorter than the Agent poll arrives as done → done with a later
	// state time: its working phase fell between two polls (EX1-09).
	newTurn := state == "done" && rt.lastState == "done" && at.After(rt.lastAt)
	if rt.lastState == state && !newTurn {
		if at.After(rt.lastAt) {
			rt.lastAt = at
		}
		return false
	}
	rt.lastState, rt.lastAt = state, at
	switch state {
	case "waiting", "error", "ptyd-restarted", "done":
	default:
		return false
	}
	if at, ok := rt.sent[state]; ok && now.Sub(at) < s.opts.DedupWindow {
		return false
	}
	if turn != nil {
		rt.sent[state] = now
	}
	return true
}

// claimAgentSent stamps the dedup window once HandleAgentState has confirmed
// the event will actually be dispatched, so suppressed Interrupted/Reset done
// transitions do not poison rt.sent["done"].
func (s *Service) claimAgentSent(run, state string, at time.Time) bool {
	now := s.agentDedupTime(state, at)
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	rt := s.agents[run]
	if rt == nil {
		return false
	}
	if at, ok := rt.sent[state]; ok && now.Sub(at) < s.opts.DedupWindow {
		return false
	}
	rt.sent[state] = now
	return true
}

func (s *Service) onScheduleNotice(n schedule.Notice) {
	s.noticeMu.Lock()
	if s.noticeSeen[n.ID] {
		s.noticeMu.Unlock()
		return
	}
	s.noticeSeen[n.ID] = true
	if len(s.noticeSeen) > 2000 {
		// Reconnect replays nothing, so the ids only need to cover a run.
		s.noticeSeen = map[string]bool{n.ID: true}
	}
	s.noticeMu.Unlock()
	at := n.At
	if at.IsZero() {
		at = s.now()
	}
	s.dispatch(Message{
		ID:    eventIdentity(EventScheduleResult, n.ID),
		Event: EventScheduleResult, Title: n.Title, Short: "Argo · 定时任务结果", Body: summary(n.Body),
		WS: n.WS, TaskID: n.TaskID, Terminal: n.TerminalID, At: at.UTC(),
	})
}

const (
	// taskDirMtimeGuard requires the tasks directory's mtime to be older than
	// filesystem coarse mtime granularity before trusting the 1-stat fast path.
	taskDirMtimeGuard = 2 * time.Second
	// taskFullScanInterval caps how long the fast path can skip a full ReadDir
	// reconciliation of the tasks directory.
	taskFullScanInterval = 30 * time.Second
)

func validTaskID(id string) bool {
	return id != "" && !strings.ContainsAny(id, `/\`) && id != "." && id != ".."
}

func taskNeedsPoll(meta providers.TaskMeta) bool {
	return !meta.Ended() || (meta.Race != nil && !providers.CheckSettled(meta))
}

func equalTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// taskSource is the production task source. While the user is away the
// notifier may be the only reader of the task records; without the same
// reconciliation `task list`/`wait` perform, a runner that died before writing
// a terminal state stays "running" here and task.failed never fires.
//
// It reads incrementally: when the tasks directory has not changed (guarded by
// wall-clock mtime age and a periodic full scan), idle polls take a single
// os.Stat(dir) with zero allocations, and active polls refresh only unfinished,
// unsettled-race, pending or broken task IDs. A broken record is logged once
// per version of the file instead of once per second.
type taskSource struct {
	mu           sync.Mutex
	dir          string
	dirExisted   bool
	dirStamp     fileStamp
	lastFullScan time.Time
	forceFull    bool
	gen          uint64
	entries      map[string]taskSourceEntry
	active       map[string]struct{}
	pending      map[string]struct{}
	broken       map[string]fileStamp
	cachedTasks  []providers.TaskMeta
}

type taskSourceEntry struct {
	meta  providers.TaskMeta
	stamp fileStamp
}

// fileStamp identifies one version of a record. meta.json is replaced
// atomically, so a changed size or nanosecond mtime means new content.
type fileStamp struct {
	mod  time.Time
	size int64
}

func (p *taskSource) invalidate() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.forceFull = true
	p.mu.Unlock()
}

func (p *taskSource) rebuildLocked() {
	tasks := make([]providers.TaskMeta, 0, len(p.entries))
	for _, entry := range p.entries {
		tasks = append(tasks, entry.meta)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Created.After(tasks[j].Created) })
	p.cachedTasks = tasks
	p.gen++
}

func (p *taskSource) setActiveLocked(id string, meta providers.TaskMeta) {
	if taskNeedsPoll(meta) {
		if p.active == nil {
			p.active = make(map[string]struct{})
		}
		p.active[id] = struct{}{}
	} else {
		delete(p.active, id)
	}
}

func (p *taskSource) refreshOne(logf func(string, ...any), dir, id string) bool {
	path := filepath.Join(dir, id, "meta.json")
	info, statErr := os.Stat(path)
	if errors.Is(statErr, os.ErrNotExist) {
		if _, dirErr := os.Stat(filepath.Join(dir, id)); errors.Is(dirErr, os.ErrNotExist) {
			delete(p.active, id)
			delete(p.pending, id)
			delete(p.broken, id)
			if _, had := p.entries[id]; had {
				delete(p.entries, id)
				return true
			}
			return false
		}
		if p.pending == nil {
			p.pending = make(map[string]struct{})
		}
		p.pending[id] = struct{}{}
		delete(p.broken, id)
		if _, had := p.entries[id]; had {
			delete(p.entries, id)
			delete(p.active, id)
			return true
		}
		return false
	}
	if statErr != nil {
		delete(p.pending, id)
		p.logBroken(logf, id, path, fileStamp{}, statErr)
		return false
	}
	delete(p.pending, id)
	stamp := fileStamp{mod: info.ModTime(), size: info.Size()}
	cached, cachedOK := p.entries[id]
	if cachedOK && cached.stamp == stamp && cached.meta.Ended() {
		if _, isActive := p.active[id]; !isActive {
			delete(p.broken, id)
			return false
		}
		// Ended race task waiting for its check runner to settle: a runner that
		// died without updating meta.json flips CheckSettled(cached.meta) true.
		if !providers.CheckSettled(cached.meta) {
			delete(p.broken, id)
			return false
		}
		t, err := providers.ReadTask(id)
		if err != nil {
			p.logBroken(logf, id, path, stamp, err)
			return false
		}
		delete(p.broken, id)
		if after, err := os.Stat(path); err == nil {
			stamp = fileStamp{mod: after.ModTime(), size: after.Size()}
		}
		p.entries[id] = taskSourceEntry{meta: t, stamp: stamp}
		p.setActiveLocked(id, t)
		return true
	}
	var (
		t   providers.TaskMeta
		err error
	)
	if !cachedOK || !cached.meta.Ended() {
		// Unfinished: read and converge a runner that vanished.
		t, err = providers.RefreshTask(id)
	} else {
		t, err = providers.ReadTask(id)
	}
	if err != nil {
		p.logBroken(logf, id, path, stamp, err)
		return false
	}
	delete(p.broken, id)
	if after, err := os.Stat(path); err == nil {
		stamp = fileStamp{mod: after.ModTime(), size: after.Size()}
	}
	if p.entries == nil {
		p.entries = make(map[string]taskSourceEntry)
	}
	p.entries[id] = taskSourceEntry{meta: t, stamp: stamp}
	p.setActiveLocked(id, t)
	if !cachedOK || cached.stamp != stamp || cached.meta.Status != t.Status ||
		cached.meta.Outcome != t.Outcome || !equalTimePtr(cached.meta.Finished, t.Finished) {
		return true
	}
	return false
}

func (p *taskSource) listGen(logf func(string, ...any)) ([]providers.TaskMeta, uint64, error) {
	dir, err := providers.TasksDir()
	if err != nil {
		return nil, 0, err
	}
	now := time.Now()
	dirInfo, statErr := os.Stat(dir)
	if errors.Is(statErr, os.ErrNotExist) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.entries) > 0 || p.dirExisted || p.dir != dir || p.forceFull {
			p.entries = nil
			p.active = nil
			p.pending = nil
			p.broken = nil
			p.cachedTasks = nil
			p.dir = dir
			p.dirExisted = false
			p.dirStamp = fileStamp{}
			p.lastFullScan = now
			p.forceFull = false
			p.gen++
		}
		return p.cachedTasks, p.gen, nil
	}
	if statErr != nil {
		return nil, 0, statErr
	}
	dirStamp := fileStamp{mod: dirInfo.ModTime(), size: dirInfo.Size()}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.dirExisted && dir == p.dir && !p.forceFull && dirStamp == p.dirStamp &&
		now.Sub(dirStamp.mod) >= taskDirMtimeGuard && now.Sub(p.lastFullScan) < taskFullScanInterval {
		if len(p.active) == 0 && len(p.broken) == 0 && len(p.pending) == 0 {
			return p.cachedTasks, p.gen, nil
		}
		ids := make([]string, 0, len(p.active)+len(p.broken)+len(p.pending))
		for id := range p.active {
			ids = append(ids, id)
		}
		for id := range p.broken {
			if _, ok := p.active[id]; !ok {
				ids = append(ids, id)
			}
		}
		for id := range p.pending {
			if _, ok := p.active[id]; !ok {
				if _, ok := p.broken[id]; !ok {
					ids = append(ids, id)
				}
			}
		}
		changed := false
		for _, id := range ids {
			if p.refreshOne(logf, dir, id) {
				changed = true
			}
		}
		if changed {
			p.rebuildLocked()
		}
		return p.cachedTasks, p.gen, nil
	}

	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		if len(p.entries) > 0 || p.dirExisted || p.dir != dir || p.forceFull {
			p.entries = nil
			p.active = nil
			p.pending = nil
			p.broken = nil
			p.cachedTasks = nil
			p.dir = dir
			p.dirExisted = false
			p.dirStamp = fileStamp{}
			p.lastFullScan = now
			p.forceFull = false
			p.gen++
		}
		return p.cachedTasks, p.gen, nil
	}
	if err != nil {
		return nil, 0, err
	}

	changed := false
	if p.dir != dir {
		p.entries = nil
		p.active = nil
		p.pending = nil
		p.broken = nil
		p.cachedTasks = nil
		changed = true
	}
	if p.entries == nil {
		p.entries = make(map[string]taskSourceEntry, len(entries))
	}
	if p.broken == nil {
		p.broken = make(map[string]fileStamp)
	}
	present := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		if !validTaskID(id) {
			continue
		}
		present[id] = struct{}{}
		if p.refreshOne(logf, dir, id) {
			changed = true
		}
	}
	for id := range p.entries {
		if _, ok := present[id]; !ok {
			delete(p.entries, id)
			delete(p.active, id)
			delete(p.pending, id)
			delete(p.broken, id)
			changed = true
		}
	}
	for id := range p.active {
		if _, ok := present[id]; !ok {
			delete(p.active, id)
		}
	}
	for id := range p.pending {
		if _, ok := present[id]; !ok {
			delete(p.pending, id)
		}
	}
	for id := range p.broken {
		if _, ok := present[id]; !ok {
			delete(p.broken, id)
		}
	}
	p.dir = dir
	p.dirExisted = true
	p.dirStamp = dirStamp
	p.lastFullScan = now
	p.forceFull = false
	if changed {
		p.rebuildLocked()
	}
	return p.cachedTasks, p.gen, nil
}

// logBroken writes one record's error only when that file version has not
// been reported yet. A file that stays broken does not fill the log every
// second; fixing or changing it makes the next problem visible again.
func (p *taskSource) logBroken(logf func(string, ...any), id, path string, stamp fileStamp, err error) {
	if p.broken == nil {
		p.broken = make(map[string]fileStamp)
	}
	if last, ok := p.broken[id]; ok && last == stamp {
		return
	}
	p.broken[id] = stamp
	logf("notify: 任务记录损坏（跳过）：任务 %s（%s）：%v", id, path, err)
}

// taskLoop polls the existing background task records. A task present at the
// first scan is only seeded; later transitions into done/failed are events.
func (s *Service) taskLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.PollTasksOnce()
		}
	}
}

// PollTasksOnce is one scan of the background task records.
func (s *Service) PollTasksOnce() {
	var (
		tasks   []providers.TaskMeta
		err     error
		gen     uint64
		fromSrc bool
	)
	if s.opts.Tasks != nil {
		tasks, err = s.opts.Tasks()
	} else {
		fromSrc = true
		tasks, gen, err = s.taskSrc.listGen(s.opts.Logf)
	}
	if err != nil {
		s.opts.Logf("notify: 读取后台任务失败：%v", err)
		return
	}
	// taskSeen is rebuilt from every scan: it only holds tasks that still
	// exist, so its size is bounded by the number of records instead of
	// falling back to "forget everything" and re-announcing old completions.
	s.taskMu.Lock()
	if fromSrc && s.taskGenSet && gen == s.taskGen {
		s.taskMu.Unlock()
		return
	}
	prevSeen := s.taskSeen
	s.taskMu.Unlock()
	nextSeen := make(map[string]string, len(tasks))
	var races []providers.TaskMeta
	var latest map[string]*providers.TaskMeta
	for _, task := range tasks {
		prev, seen := prevSeen[task.ID]
		nextSeen[task.ID] = task.Status
		// A scheduled round already has its persistent schedule.result
		// notice; a race member's completion is merged into the race's one
		// summary (below). A member that fails still notifies on its own
		// (FT56-03).
		if task.Origin == providers.TaskOriginSchedule {
			continue
		}
		// Sub-leader delegated descendants (L2/L3, non-empty ParentTaskID) report
		// to their parent task rather than firing top-level user notifications.
		if task.ParentTaskID != nil && *task.ParentTaskID != "" {
			continue
		}
		if task.Race != nil {
			races = append(races, task)
			if task.Status != providers.TaskFailed && task.Status != providers.TaskCrashed {
				continue
			}
		}
		if seen {
			if prev == task.Status {
				continue
			}
		} else if task.Finished == nil || !task.Finished.After(s.started) {
			// A task first seen already terminal is old history.
			continue
		}
		event := ""
		switch task.Status {
		case providers.TaskDone:
			event = EventTaskDone
			if providers.TaskWaitsOnUser(task) {
				// A reply or restart may already have arrived between polls.
				if latest == nil {
					latest = providers.LatestTaskRounds(tasks)
				}
				if latest[providers.FamilyID(task)].ID != task.ID {
					continue
				}
				event = EventTaskQuestion
			}
		case providers.TaskFailed, providers.TaskCrashed:
			event = EventTaskFailed
		default:
			continue
		}
		s.onTask(task, event)
	}
	s.taskMu.Lock()
	s.taskSeen = nextSeen
	if fromSrc {
		s.taskGen = gen
		s.taskGenSet = true
	}
	s.taskMu.Unlock()
	s.pollRaces(races)
}

// pollRaces sends one summary when every member of a same-task race has ended
// and no check is still running (providers.TallyRaces decides). Individual
// member completions are not sent: N racers would otherwise produce N
// notifications for one decision. Like taskSeen, raceSeen is rebuilt from the
// races still in the records.
func (s *Service) pollRaces(tasks []providers.TaskMeta) {
	s.raceMu.Lock()
	prev := s.raceSeen
	s.raceMu.Unlock()
	if len(tasks) == 0 {
		if len(prev) > 0 {
			s.raceMu.Lock()
			s.raceSeen = map[string]bool{}
			s.raceMu.Unlock()
		}
		return
	}
	next := make(map[string]bool, len(prev))
	var pending []providers.TaskMeta
	for _, t := range tasks {
		if t.Race == nil {
			continue
		}
		if prev[t.Race.ID] {
			next[t.Race.ID] = true
			continue
		}
		pending = append(pending, t)
	}
	if len(pending) > 0 {
		tallies := providers.TallyRaces(pending)
		for _, r := range tallies {
			if !r.Settled {
				continue
			}
			// A race that finished before this process started is history, like a
			// task first seen terminal.
			next[r.ID] = true
			if r.Finished == nil || !r.Finished.After(s.started) {
				continue
			}
			summary, ok := s.raceMessage(r)
			if !ok {
				continue
			}
			s.dispatch(summary)
		}
	}
	s.raceMu.Lock()
	s.raceSeen = next
	s.raceMu.Unlock()
}

// raceMessage builds the one aggregate notification: 「同题对比 <id>：3 个都做完
// 了，2 个检查通过」, linking to the comparison. A race where nobody reported
// done is a failure event, and an all-cancelled race (the user stopped every
// member) sends nothing.
func (s *Service) raceMessage(r providers.RaceTally) (Message, bool) {
	if r.Success == 0 && r.Failed == 0 {
		return Message{}, false // all cancelled by the user
	}
	event := EventTaskDone
	if r.Success == 0 {
		event = EventTaskFailed
	}
	info := s.taskInfo(r.Run, r.WorkspaceID)
	if info.WS == "" && r.Repo != "" && s.opts.WorkspaceOf != nil {
		info.WS, info.WSName = s.opts.WorkspaceOf(r.Repo)
	}
	body := fmt.Sprintf("%d 个成员：%d 完成，%d 失败", r.Members, r.Success, r.Failed)
	if r.Cancelled > 0 {
		body += fmt.Sprintf("，%d 取消", r.Cancelled)
	}
	if c := r.CheckText(); c != "" {
		body += "；检查：" + c
	}
	if rec, err := providers.LoadRace(r.ID); err == nil && rec.Winner != "" {
		body += "；胜者：" + rec.Winner
	}
	link := s.agentURL(info.WS, "")
	if link != "" {
		link += "&race=" + url.QueryEscape(r.ID)
	}
	return Message{
		ID:    eventIdentity(event, r.ID),
		Event: event, Title: composeTitle(info.WSName, "同题对比 "+r.ID+"："+r.Headline(), ""),
		Short: composeTitle("", "同题对比 "+r.ID+"："+r.Headline(), ""), Body: summary(body),
		WS: info.WS, Run: r.Run, URL: link, Level: info.Notify, At: s.now().UTC(),
	}, true
}

func (s *Service) taskInfo(run, ws string) AgentInfo {
	if run != "" && s.opts.AgentInfo != nil {
		if ai, ok := s.opts.AgentInfo(run); ok && (ws == "" || ai.WS == ws) {
			return ai
		}
	}
	info := AgentInfo{WS: ws}
	if ws != "" && s.opts.WorkspaceName != nil {
		info.WSName = s.opts.WorkspaceName(ws)
	}
	return info
}

func (s *Service) onTask(t providers.TaskMeta, event string) {
	name := strings.TrimSpace(t.Name)
	if name == "" {
		name = t.ID
	}
	info := s.taskInfo(t.Run, t.WorkspaceID)
	body := ""
	if t.Report != nil {
		body = t.Report.Summary
	}
	if body == "" {
		body = t.Error
	}
	suffix := "完成了"
	switch event {
	case EventTaskFailed:
		suffix = "失败"
	case EventTaskQuestion:
		suffix, body = "受阻", ""
	}
	at := s.now().UTC()
	if t.Finished != nil {
		at = t.Finished.UTC()
	}
	s.dispatch(taskMessage(event, name, suffix, body, info, t.ID, at))
}

// taskMessage is one background task result; Short leaves out the workspace
// and task names like agentMessage does.
func taskMessage(event, name, suffix, body string, info AgentInfo, taskID string, at time.Time) Message {
	return Message{
		ID:    eventIdentity(event, taskID, strconv.FormatInt(at.UnixNano(), 10)),
		Event: event, Title: composeTitle(info.WSName, name, suffix), Short: composeTitle("", "后台任务", suffix),
		Body: summary(body), WS: info.WS, TaskID: taskID, Level: info.Notify, At: at,
	}
}

// dispatch fans one message out to every target that selected the event and
// is allowed to send right now. Matched targets are appended and persisted in
// one outbox batch before their workers are woken.
func (s *Service) dispatch(m Message) error {
	if !SharedAllows(m.Level, m.Event) {
		return nil
	}
	now := s.now()
	away := s.Away(now)
	s.mu.RLock()
	var matched []Target
	for _, t := range s.cfg.Targets {
		if !t.Enabled || !t.HasEvent(m.Event) {
			continue
		}
		if (t.OnlyWhenAway || m.AwayOnly) && !away {
			continue
		}
		if isPush(t) && (m.WS == "" || m.Run == "" || strings.HasPrefix(m.Run, "external:")) {
			continue
		}
		matched = append(matched, t)
	}
	if len(matched) == 0 {
		s.mu.RUnlock()
		return nil
	}
	err := s.enqueueTargets(matched, m, now)
	s.mu.RUnlock()
	if err != nil {
		s.wakeAllTargets()
		return err
	}
	for _, t := range matched {
		s.wakeTarget(t.ID)
	}
	return nil
}

func (s *Service) runtimeIfPresent(id string) *targetRuntime {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runtime[id]
}

func (rt *targetRuntime) prune(now time.Time, window time.Duration) {
	cut := now.Add(-window)
	i := 0
	for i < len(rt.sent) && !rt.sent[i].After(cut) {
		i++
	}
	if i > 0 {
		rt.sent = append(rt.sent[:0], rt.sent[i:]...)
	}
}

// record keeps one message's result. A failure counts against the target's
// delivery settings at the time (failKey), so editing the URL or secret ends
// the warning without a new send.
func (rt *targetRuntime) record(tg Target, at time.Time, status, code, attempts int, err error) (healthChanged bool) {
	t := at
	rt.lastAt = &t
	rt.lastStatus = status
	rt.attempts = attempts
	warned := rt.fails >= FailWarnAfter
	if err == nil {
		rt.lastOK = true
		rt.lastError = ""
		rt.fails, rt.failKey = 0, ""
		return warned
	}
	rt.lastOK = false
	rt.lastError = clipClean(err.Error(), MaxBodyRunes)
	if key := deliveryKey(tg); rt.fails == 0 || rt.failKey != key {
		rt.fails, rt.failKey = 0, key
	}
	rt.fails++
	_ = code
	return rt.fails >= FailWarnAfter
}

// healthChanged tells the health board to look again. It runs on its own
// goroutine because record is called under the target mutex that
// HealthWarnings takes.
func (s *Service) healthChanged(changed bool) {
	if changed && s.opts.HealthChanged != nil {
		go s.opts.HealthChanged()
	}
}

func (s *Service) sendWithRetry(t Target, m Message) (status, code, attempts int, err error) {
	delays := s.opts.RetryDelays
	attempts = len(delays) + 1
	var last error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			if !sleepCtx(s.ctx, delays[i-1]) {
				return status, code, i, last
			}
		}
		status, code, err = s.post(t, m)
		if err == nil {
			return status, code, i + 1, nil
		}
		last = err
		var terminal *terminalDeliveryError
		if errors.As(err, &terminal) {
			return status, code, i + 1, err
		}
	}
	return status, code, attempts, last
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type jsonPayload struct {
	Event string `json:"event"`
	// EventID is the deterministic, host-namespaced identity of this event.
	// A generic webhook can use it to deduplicate the at-least-once retry
	// (a Feishu bot has no such field; docs/api.md records the risk).
	EventID  string    `json:"eventID,omitempty"`
	Title    string    `json:"title"`
	Body     string    `json:"body"`
	Markdown string    `json:"markdown,omitempty"`
	WS       string    `json:"ws"`
	Run      string    `json:"run,omitempty"`
	TaskID   string    `json:"taskId,omitempty"`
	At       time.Time `json:"at"`
	URL      string    `json:"url,omitempty"`
}

// payload is exactly what target t receives for m, minus the Lark signature
// that post adds. The editor's preview renders the same value (FT14-01).
//
// Without includeBody a target gets only the kind of event: no summary, a
// title without the workspace and Agent names, and for the daily review the
// counts instead of the per-Agent Markdown. Rate-limit summaries and test
// messages are meta text and keep their body. Every text is masked before it
// is shortened (redact).
func payload(t Target, m Message) any {
	title := m.Title
	if !t.IncludeBody && m.Short != "" {
		title = m.Short
	}
	title = redact.Text(title)
	body := ""
	meta := m.Event == EventTest || m.Event == EventDigest
	if t.IncludeBody || meta {
		body = clipClean(redact.Text(m.Body), MaxBodyRunes)
	}
	markdown := ""
	if m.Event == EventDigest && t.IncludeBody {
		markdown = clipMarkdown(redact.Text(m.Markdown), maxDigestMarkdown)
	}
	if t.Kind != KindLark {
		return jsonPayload{
			Event: m.Event, EventID: m.EventID, Title: title, Body: body, Markdown: markdown, WS: m.WS, Run: m.Run,
			TaskID: m.TaskID, At: m.At.UTC(), URL: m.URL,
		}
	}
	if markdown != "" {
		return map[string]any{
			"msg_type": "interactive",
			"card": map[string]any{
				"config": map[string]any{"wide_screen_mode": true},
				"header": map[string]any{"title": map[string]string{"tag": "plain_text", "content": title}},
				"elements": []any{
					map[string]any{"tag": "div", "text": map[string]string{"tag": "lark_md", "content": larkMarkdown(markdown)}},
				},
			},
		}
	}
	text := title
	if body != "" {
		text += "\n" + body
	}
	if m.URL != "" {
		text += "\n" + m.URL
	}
	return map[string]any{"msg_type": "text", "content": map[string]string{"text": text}}
}

func (s *Service) post(t Target, m Message) (int, int, error) {
	if isPush(t) {
		return s.postPush(t, m)
	}
	p := payload(t, m)
	if lark, ok := p.(map[string]any); ok && t.Secret != "" {
		ts := larkTimestamp(s.now().Unix())
		lark["timestamp"] = ts
		lark["sign"] = larkSign(ts, t.Secret)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return 0, 0, err
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.opts.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.URL, strings.NewReader(string(raw)))
	if err != nil {
		return 0, 0, fmt.Errorf("构造请求失败：%s", sanitizeErr(err, t))
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := s.opts.Client.Do(req)
	if err != nil {
		return 0, 0, fmt.Errorf("请求失败：%s", sanitizeErr(err, t))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if t.Kind == KindLark {
		var r struct {
			Code *int   `json:"code"`
			Msg  string `json:"msg"`
		}
		if len(b) > 0 {
			if err := json.Unmarshal(b, &r); err != nil {
				return resp.StatusCode, 0, fmt.Errorf("飞书响应不是 JSON（HTTP %d）", resp.StatusCode)
			}
		}
		if r.Code != nil && *r.Code != 0 {
			return resp.StatusCode, *r.Code, fmt.Errorf("飞书返回错误 %d：%s", *r.Code, clipClean(scrubTargetText(r.Msg, t), 200))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return resp.StatusCode, 0, fmt.Errorf("HTTP %d：%s", resp.StatusCode, clipClean(scrubTargetText(string(b), t), 200))
		}
		return resp.StatusCode, 0, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, 0, fmt.Errorf("HTTP %d：%s", resp.StatusCode, clipClean(scrubTargetText(string(b), t), 200))
	}
	return resp.StatusCode, 0, nil
}

type scrubRule struct {
	old  string
	repl string
}

// scrubTargetText removes target secrets, URL path/query components, and
// general credentials from outbound error text before it is clipped, persisted,
// or logged.
func scrubTargetText(s string, t Target) string {
	s = strings.ToValidUTF8(model.Clean(s), "")
	if s == "" {
		return ""
	}
	var rules []scrubRule
	add := func(old, repl string) {
		if old == "" {
			return
		}
		for _, r := range rules {
			if r.old == old {
				return
			}
		}
		rules = append(rules, scrubRule{old: old, repl: repl})
	}
	if t.URL != "" {
		add(t.URL, redactedURL(t.URL))
		if u, err := url.Parse(t.URL); err == nil {
			if reqURI := u.RequestURI(); reqURI != "" && reqURI != "/" {
				add(reqURI, "/…")
			}
			if u.RawQuery != "" && u.Path != "" && u.Path != "/" {
				add(u.Path+"?"+u.RawQuery, "/…")
			}
			if ep := u.EscapedPath(); ep != "" && ep != "/" {
				add(ep, "/…")
			}
			if u.Path != "" && u.Path != "/" {
				add(u.Path, "/…")
				if escaped := strings.ReplaceAll(u.Path, "/", `\/`); escaped != u.Path {
					add(escaped, "/…")
				}
			}
			if u.RawQuery != "" {
				add(u.RawQuery, redact.Mask)
				if strings.Contains(u.RawQuery, "&") {
					add(strings.ReplaceAll(u.RawQuery, "&", "&amp;"), redact.Mask)
					add(strings.ReplaceAll(u.RawQuery, "&", "\\u0026"), redact.Mask)
				}
			}
			if u.User != nil {
				if pass, ok := u.User.Password(); ok && pass != "" {
					add(pass, redact.Mask)
				}
			}
		}
	}
	if t.Secret != "" {
		add(t.Secret, redact.Mask)
	}
	if len(rules) > 0 {
		// Longer patterns first so a shorter component (e.g. a path or secret
		// contained inside the full URL) cannot split a longer match starting
		// at the same offset.
		sort.SliceStable(rules, func(i, j int) bool {
			return len(rules[i].old) > len(rules[j].old)
		})
		pairs := make([]string, 0, len(rules)*2)
		for _, r := range rules {
			pairs = append(pairs, r.old, r.repl)
		}
		s = strings.NewReplacer(pairs...).Replace(s)
	}
	if t.Secret != "" {
		s = strings.ReplaceAll(s, t.Secret, redact.Mask)
	}
	return redact.Text(s)
}

// sanitizeErr removes the URL (and therefore its query and secret), target
// credentials, and general secret patterns from the transport error. Feishu
// bot tokens are part of the path, so only the host is kept.
func sanitizeErr(err error, t Target) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		inner := ""
		if ue.Err != nil {
			inner = sanitizeErr(ue.Err, t)
		}
		if ue.URL != "" && ue.URL != t.URL {
			inner = scrubTargetText(inner, Target{URL: ue.URL})
		}
		out := fmt.Sprintf("%s %s：%s", ue.Op, redactedURL(ue.URL), inner)
		if t.Secret != "" {
			out = strings.ReplaceAll(out, t.Secret, redact.Mask)
		}
		return out
	}
	return scrubTargetText(err.Error(), t)
}

func clipClean(s string, max int) string {
	s = strings.ToValidUTF8(model.Clean(s), "�")
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > max {
		if max <= 1 {
			return string(r[:max])
		}
		return string(r[:max-1]) + "…"
	}
	return s
}

// summary masks before it shortens: a cut token would slip past the rules.
func summary(s string) string { return Summary(s, MaxBodyRunes) }

// Summary is the one outbound summary: masked, then whitespace-collapsed and
// cut to max characters with an ellipsis. The Mac shell's notification texts
// that quote an Agent's reply use it too (FT79-01).
func Summary(s string, max int) string { return clipClean(redact.Text(s), max) }

// clipMarkdown truncates by rune without collapsing the document's line
// structure, so a large review still arrives as readable Markdown.
func clipMarkdown(s string, max int) string {
	s = strings.ToValidUTF8(model.Clean(s), "�")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "\n…"
}

// larkMarkdown adapts the Markdown headings to Lark's lark_md, which has no
// heading syntax: a "# Section" line becomes a bold line.
func larkMarkdown(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, "#")
		if len(trimmed) != len(line) && strings.HasPrefix(trimmed, " ") {
			title := strings.TrimSpace(trimmed)
			if title != "" {
				lines[i] = "**" + title + "**"
			}
			continue
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

func composeTitle(wsName, name, suffix string) string {
	title := "Argo"
	if wsName != "" {
		title += " · " + wsName
	}
	if name != "" {
		title += " · " + name
	}
	if suffix != "" {
		title += " " + suffix
	}
	return title
}

// agentURL builds the deep link back to the Agent's terminal when the user
// configured an externally reachable address.
func (s *Service) agentURL(ws, terminal string) string {
	s.mu.RLock()
	base := strings.TrimSpace(s.cfg.PublicURL)
	s.mu.RUnlock()
	if base == "" || ws == "" {
		return ""
	}
	base = strings.TrimRight(base, "/")
	link := base + "/?ws=" + url.QueryEscape(ws)
	if terminal != "" {
		link += "&terminal=" + url.QueryEscape(terminal)
	}
	return link
}

// Status returns the presence state and every target's last result plus its
// current outbox counts. The last result survives a restart; the counts are
// derived from the same persisted records the history shows.
func (s *Service) Status() Status {
	now := s.now()
	s.mu.RLock()
	targets := make([]Target, len(s.cfg.Targets))
	copy(targets, s.cfg.Targets)
	s.mu.RUnlock()
	out := Status{Away: s.Away(now), Present: !s.Away(now), Targets: make([]TargetStatus, 0, len(targets))}
	if ns := s.lastPresent.Load(); ns != 0 && !s.forceAway.Load() {
		t := time.Unix(0, ns).UTC()
		out.LastPresent = &t
	}
	for _, t := range targets {
		rt := s.runtimeIfPresent(t.ID)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		// Counted under rt.mu (rt.mu → outboxMu, the delivery lock order),
		// so the last result and the queue it describes are one snapshot.
		queued, failed := s.targetCounts(t.ID)
		ts := TargetStatus{
			ID: t.ID, LastOK: rt.lastOK, LastStatus: rt.lastStatus,
			LastError: rt.lastError, Attempts: rt.attempts,
			Queued: queued, Failed: failed,
		}
		if rt.lastAt != nil {
			v := *rt.lastAt
			v = v.UTC()
			ts.LastAt = &v
		}
		rt.mu.Unlock()
		out.Targets = append(out.Targets, ts)
	}
	return out
}

// targetCounts is the number of pending and failed records of one target.
// The caller locks in the delivery order (rt.mu → outboxMu).
func (s *Service) targetCounts(id string) (queued, failed int) {
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	for _, r := range s.outbox.Records {
		if r.Target != id {
			continue
		}
		switch r.Status {
		case outboxPending:
			queued++
		case outboxFailed:
			failed++
		}
	}
	return queued, failed
}

// Test sends one synchronous message. It bypasses the away condition and the
// rate limit because the user explicitly asked for it, and it does not retry
// (the HTTP response is the answer).
func (s *Service) Test(id string) (TestResult, error) {
	s.mu.RLock()
	var target Target
	found := false
	for _, t := range s.cfg.Targets {
		if t.ID == id && !isPush(t) {
			target, found = t, true
			break
		}
	}
	if !found {
		s.mu.RUnlock()
		return TestResult{}, errTargetNotFound
	}
	rt := s.runtime[id]
	rt.mu.Lock()
	s.mu.RUnlock()
	now := s.now()
	msg := Message{
		Event: EventTest, Title: "Argo · 测试消息",
		Body: "这是一条来自 Argo 的测试通知。", At: now.UTC(),
	}
	status, code, err := s.post(target, msg)
	changed := rt.record(target, now, status, code, 1, err)
	persistErr := s.persistTarget(target, rt, 1)
	rt.mu.Unlock()
	if persistErr != nil {
		s.wakeAllTargets()
	}
	s.healthChanged(changed)
	err = errors.Join(err, persistErr)
	if err != nil {
		return TestResult{OK: false, Status: status, Code: code, Reason: err.Error()}, err
	}
	return TestResult{OK: true, Status: status}, nil
}

var errTargetNotFound = errors.New("没有这个通知目标")

// errTargetRestored: the id is in the list again (撤销 twice, or saved back).
var errTargetRestored = errors.New("这个通知目标已经在列表里了")

// TargetExists reports whether a saved target has this id. It lets the daily
// digest reject a stale target selection before saving.
func (s *Service) TargetExists(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, t := range s.cfg.Targets {
		if t.ID == id && !isPush(t) {
			return true
		}
	}
	return false
}

// SendDigest delivers one daily review to the selected targets, in order,
// reusing this package's retries, per-target rate limit and last-result
// recording. A disabled target is reported explicitly instead of silently
// dropped. Unlike event notifications it ignores onlyWhenAway: the review is
// addressed to the targets the user picked.
func (s *Service) SendDigest(ids []string, m DigestMessage) []DigestDelivery {
	now := s.now().UTC()
	byID := map[string]Target{}
	s.mu.RLock()
	for _, t := range s.cfg.Targets {
		if isPush(t) {
			continue
		}
		byID[t.ID] = t
	}
	s.mu.RUnlock()
	msg := digestMessage(m, now)
	out := make([]DigestDelivery, 0, len(ids))
	for _, id := range ids {
		result := DigestDelivery{Target: id, At: now}
		t, ok := byID[id]
		if !ok {
			result.Error = "目标不存在"
			out = append(out, result)
			continue
		}
		result.Name = t.Name
		if !t.Enabled {
			result.Error = "目标已停用，未发送"
			out = append(out, result)
			continue
		}
		status, code, err := s.deliverSync(t, msg)
		result.Status, result.Code = status, code
		if err != nil {
			result.Error = clipClean(err.Error(), MaxBodyRunes)
			s.opts.Logf("notify: 每日回顾发送到 %s（%s）失败：%v", t.Name, redactedURL(t.URL), err)
		} else {
			result.OK = true
		}
		out = append(out, result)
	}
	return out
}

// digestMessage is the review as a Message: the Markdown goes only to targets
// that include the summary, the others get Plain (the counts).
func digestMessage(m DigestMessage, at time.Time) Message {
	return Message{Event: EventDigest, Title: m.Title, Body: m.Plain, Markdown: m.Markdown, At: at}
}

// deliverSync is the synchronous counterpart of the outbox worker for a
// user-triggered delivery (the daily review): it applies the same per-target
// budget and records the last result, but returns the outcome so the caller
// (the digest CLI/API) can show it. It does not queue: the caller is waiting
// for the answer.
func (s *Service) deliverSync(t Target, m Message) (status, code int, err error) {
	s.mu.RLock()
	current := false
	for _, configured := range s.cfg.Targets {
		if configured.ID == t.ID {
			t, current = configured, true
			break
		}
	}
	if !current || !t.Enabled {
		s.mu.RUnlock()
		return 0, 0, fmt.Errorf("目标已删除或停用，未发送")
	}
	rt := s.runtime[t.ID]
	var persistErr error
	defer func() {
		if persistErr != nil {
			s.wakeAllTargets()
		}
	}()
	rt.mu.Lock()
	s.mu.RUnlock()
	defer rt.mu.Unlock()
	now := s.now()
	rt.prune(now, s.opts.RateWindow)
	if len(rt.sent) >= s.opts.RateLimit {
		err = fmt.Errorf("超过限流（每个目标每 %s 最多 %d 条）", s.opts.RateWindow, s.opts.RateLimit)
		// Argo's own budget, not a failing channel: the run of failures
		// is neither extended nor reset.
		fails, key := rt.fails, rt.failKey
		rt.record(t, now, 0, 0, 0, err)
		rt.fails, rt.failKey = fails, key
		return 0, 0, err
	}
	var attempts int
	status, code, attempts, err = s.sendWithRetry(t, m)
	changed := rt.record(t, now, status, code, attempts, err)
	persistErr = s.persistTarget(t, rt, attempts)
	s.healthChanged(changed)
	if err == nil {
		rt.sent = append(rt.sent, now)
	}
	return status, code, errors.Join(err, persistErr)
}

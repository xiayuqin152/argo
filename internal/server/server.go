// Package server is loomd's HTTP and WebSocket API (docs/api.md).
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"loom/internal/apiproto"
	"net/http"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/auth"
	"loom/internal/browser"
	"loom/internal/control"
	"loom/internal/desktop"
	"loom/internal/discover"
	"loom/internal/events"
	"loom/internal/gitx"
	"loom/internal/health"
	"loom/internal/index"
	"loom/internal/notify"
	"loom/internal/phone"
	"loom/internal/ports"
	"loom/internal/ptyd"
	"loom/internal/quickcommands"
	"loom/internal/rgdist"
	"loom/internal/schedule"
	"loom/internal/sessions"
	"loom/internal/simulator"
	"loom/internal/skills"
	"loom/internal/statefile"
	"loom/internal/tpsmeter"
	"loom/internal/uimcp"
	"loom/internal/usagestats"
	"loom/internal/vscode"
	"loom/internal/watch"
	"loom/internal/workspace"
	"loom/internal/worktrees"
	"loom/internal/worktreesetup"
	"loom/internal/wsdata"
)

// Version and Commit identify the build; make injects them with
// -ldflags "-X loom/internal/server.Version=… -X loom/internal/server.Commit=…".
// Build is the monotonically increasing number mac/build.sh gives the Mac app
// and its bundled loomd; -X can only set strings, so the linker writes
// buildText and Build is parsed from it. A binary without the injection (all
// development builds and tests) reports build 0.
var (
	Version   = "dev"
	Commit    = "dev"
	buildText = "0"
	Build     = parseBuild(buildText)
)

func parseBuild(text string) int {
	n := 0
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// Registrar is a feature package that adds its routes to the API mux. Its
// handlers sit behind the same auth guard as every other route (token,
// Host, Origin, and Origin on every WebSocket upgrade).
type Registrar interface {
	Register(mux *http.ServeMux)
}

// EventFeeder is a Registrar that also feeds the window socket (GET
// /api/events): it adds its feeds to the mux.
type EventFeeder interface {
	Feed(m *events.Mux)
}

// Embedded is the path prefix of the embedded VS Code: loomd adds no CSP to
// its responses, leaves their caching headers alone and lets the page frame
// them (X-Frame-Options SAMEORIGIN). It is the same prefix the desktop guard
// marks, so both guards treat the workbench's editor key alike.
const Embedded = desktop.Embedded

// Server holds the daemon's state.
type Server struct {
	ledgerDispatchMu sync.Mutex                                                   // one selection's start + association, not a task queue
	startLedgerTask  func(providers.TaskSpec, string) (providers.TaskMeta, error) // nil: native task engine
	wsDeleteMu       sync.Mutex                                                   // one workspace deletion or restore at a time
	tasks            taskIndex                                                    // GET /api/tasks record cache
	races            raceWatch                                                    // FT56-03: race settle state for /api/attention
	taskAgents       providers.TaskAgents                                         // task.stuck transcripts (FT129-02)
	quickFiles       quickListCache                                               // mode=quick file lists, per workspace root
	StartupWarnings  []statefile.Warning
	// RaceUsage reads a race member's session usage (FT56-04); nil leaves
	// the comparison without it.
	RaceUsage func(t providers.TaskMeta) (*providers.RaceUsage, error)
	// UsageProfilesChanged refreshes model attribution after action=models;
	// nil leaves it to the usage service's next background scan.
	UsageProfilesChanged func()
	// UpstreamAttention returns the current multi-session upstream burst from
	// cached native transcripts; nil omits it from the attention snapshot.
	UpstreamAttention func() *usagestats.UpstreamBurst
	untext            func() // unregisters agents.reloadManifests
	// LiveWarnings are read on every /api/health (nil: none).
	LiveWarnings func() []statefile.Warning
	// Components (UD-03) lists the running components and their builds for
	// /api/health; nil leaves the field out.
	Components func() any
	// Health adds the runtime warnings (FT16-01) after these and pushes
	// changes to the pages; nil lists only the server's own.
	Health *health.Board
	Token  string
	// BrowserSessions are the sessions behind the page cookie. New keeps
	// them in memory; serve replaces them with the file beside the token
	// before the handler is built.
	BrowserSessions     *auth.Sessions
	WS                  *workspace.Store
	Simulator           *simulator.Service // iOS runtime always lives on the paired Mac
	PTY                 *ptyd.Client
	closePTYObservation func() // owned at construction, even if a test replaces PTY
	Web                 fs.FS  // the web/ directory
	Exe                 string // this binary, for agent launches and the lead prompt
	Started             time.Time
	// RG locates ripgrep; it is looked up per request so installing rg
	// needs no restart.
	RG func() string
	// TerminalEnv adds KEY=VALUE entries to every new terminal and agent
	// (v1.13: ADB_SERVER_SOCKET while the adb channel is open). Set before
	// the handler serves; nil adds nothing.
	TerminalEnv func() []string
	// TerminalSplit dispatches the shell-creating UI split after the shared
	// creation route applied caller scope and any required user approval.
	TerminalSplit func(context.Context, control.Caller, string, string) (any, error)
	// TerminalNew dispatches an admitted UI new request, preserving focus/title.
	TerminalNew func(context.Context, control.Caller, string, string, string, bool) (any, error)
	// PathPrefix is the directory TerminalEnv puts in front of PATH (the adb
	// tools); "" or nil: none.
	PathPrefix func() string
	// LoginEnv is what a fresh login shell of the user exports (FT64-03,
	// internal/loginenv): the base of a new Agent's environment, so rc
	// changes apply without a ptyd restart. nil or an error keeps ptyd's.
	LoginEnv func() ([]string, error)
	// LoginEnvLast is LoginEnv's latest result without running the shell
	// (the session info's environment line, FT64-04); nil: none.
	LoginEnvLast func() ([]string, bool)
	// LoginEnvPeek reads the existing snapshot only, including a stale one.
	// Unlike LoginEnvLast, it must never schedule a shell or update PATH.
	LoginEnvPeek func() ([]string, bool)
	// AgentIDE prepares IDE integration (v1.22 Claude Code IDE protocol)
	// before a Claude-family agent starts and returns its session
	// environment. Errors are logged and the agent runs without it; nil
	// disables IDE integration.
	AgentIDE func(run string, engine string, ws, context, cwd string) ([]string, error)
	// AgentEnv adds launch-scoped overrides (v1.26: local OTLP exporter).
	AgentEnv func(model.Manifest) ([]string, error)
	// UserZone is the user's timezone (usertz): times loomd writes for
	// people, such as when a quota is back, are in it. nil: the host's.
	UserZone func() *time.Location
	// OnAgentLaunch runs in the background when a managed Agent is about to
	// start in cwd (the review's start snapshot, RV-07); nil does nothing.
	OnAgentLaunch func(run, cwd string)
	// WorkspaceData is the feature state kept per workspace that deleting
	// one backs up and restoring puts back (FT15-01: checkpoints, Agent
	// downloads, browser demos), in this order.
	WorkspaceData []wsdata.Owner
	// AgentStartedAt is when a run's start snapshot was taken (RV-07); the
	// same-file hints (FT10-03) start a run there. nil, or no snapshot,
	// falls back to the launch time.
	AgentStartedAt func(run string) (time.Time, bool)
	// CheckpointKeep and SweepDownloads feed /api/storage (FT14-02): the
	// checkpoint retention setting and the Agent downloads' expiry sweep.
	// nil leaves the rule unstated / the cleanup unavailable.
	CheckpointKeep func() int
	SweepDownloads func() error
	// OnAgentTerminalClosed reports an Agent run whose terminal was closed or
	// whose CLI exited and returned the terminal to a shell (OR-025: the browser
	// hub closes the tabs it owned, keeping the ones the user took over). The
	// cleanup is idempotent; nil disables it.
	OnAgentTerminalClosed func(ws, run string)
	OnTerminalClosed      func(ws, terminal string)
	// ReopenAgent starts a run again in a new terminal on its native session
	// (restore.Service.Reopen) and AgentResumable says whether it has one;
	// 「重启」 (FT13-02, agent_restart.go) needs both, nil disables it.
	ReopenAgent func(ws, run, context, title string, cols, rows int, to *model.Profile) (ptyd.Info, bool, error)
	// ReopenAgentWithContext additionally commits explicit Codex LD options
	// with the new launch, and restores them when launching fails.
	ReopenAgentWithContext func(ws, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, viewer ...bool) (ptyd.Info, bool, error)
	// ReopenAgentModel also pins the native session confirmed by Chat through
	// the old process exit and the restore transaction's manifest commit.
	ReopenAgentModel func(ws, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, expectedSession string, viewer ...bool) (ptyd.Info, bool, error)
	AgentResumable   func(model.Manifest) bool
	// BrowserAsks lists a run's pending browser ask-user requests (B-01).
	// While one is pending the run is shown as waiting with that question.
	// nil: no browser hub.
	BrowserAsks func(run string) []browser.AgentAsk
	// BrowserAudit reads the bounded native-browser audit, including ended runs.
	BrowserAudit func(from, to time.Time) ([]browser.AuditEvent, error)
	// UpstreamAudit reads in-memory passive gate transitions. It is nil only in
	// tests or before the usage service is wired.
	UpstreamAudit func(from, to time.Time) ([]usagestats.UpstreamGateEvent, error)
	// NotifyHistory reads the persisted off-machine notification deliveries
	// (feat/notify-outbox) for the activity timeline. nil: no notify events.
	NotifyHistory func(from, to time.Time) notify.HistoryWindow
	// PhoneWaits lists a managed run's pending phone hand-back waits. They use
	// the same waiting/attention projection as browser asks; nil disables them.
	PhoneWaits func(run string) []phone.AgentWait
	// Sched is the scheduled-task service, used by the daily review (v1.46) to
	// read the window's rounds. nil leaves the digest's schedule section empty.
	Sched *schedule.Service
	// TPS attributes recent model calls to the CLIs of the ＋ menu
	// (FT21-01); nil leaves models and speeds out of the launch hints.
	TPS *tpsmeter.Service
	// ContinueNotice fires once when automatic continuation stops or fails
	// (v1.45). The daemon wiring forwards it to the notification service.
	ContinueNotice func(ws, run, status, body string)
	// BudgetCost prices a run's live telemetry with the user's price table
	// (budget guard). nil, an empty model or an unpriced model leaves the
	// cost threshold inert; the panel then shows tokens only.
	BudgetCost func(model string, input, output, cacheRead, cacheWrite int64) (amount float64, currency string, ok bool)
	// OnAgentBudget reports a threshold crossing to the off-machine notifier
	// (Feishu/Webhook). nil disables that channel; the page and the Mac shell
	// read the same notice from the Agent card / /api/attention.
	OnAgentBudget func(ws, run, text string)
	// ConfigSwitches and ConfigNotify are the feature-owned settings the
	// configuration export and import carry (FT28-01); empty leaves their
	// section out.
	ConfigSwitches []ConfigSwitch
	ExtConfigKeys  []ExtConfigKey
	ConfigNotify   ConfigNotify
	extBootEntries []ExtBootEntry
	// SessionUsage totals the native transcripts of one session (the usage
	// statistics); the adversarial review's token budget reads it. nil: the
	// budget cannot be measured and never stops a debate.
	SessionUsage func(engine string, paths []string) (usagestats.SessionUsage, error)

	continues  *continueEngine
	debates    *debateHub    // 对抗审阅 (debate.go)
	trust      *trustNotices // FT50-03 directory-trust notices
	ends       *endRecorder  // UD-02 end reasons (end_reason.go)
	index      *index.Manager
	watches    *watch.Hub
	events     *events.Mux      // the window socket; every feed of a window is multiplexed on it
	linked     *linkedWorktrees // D65 linked worktrees of the Projects' repositories (linked.go)
	gitCache   *gitStatusCache
	agents     *agentHub
	bgWatch    *backgroundWatch // FT149-02 host-wide Claude --bg jobs (background.go)
	queue      *queueHub        // v1.22 #6 message queue (queue.go)
	conditions *conditionHub
	wakes      *terminalWakes // host-local deferred messages to hand-started CLIs
	// worktreeOccupants remembers process activity between worktree listings,
	// so a row can say how long a process outside Argo has been idle. It is
	// created on first use (tests may build a Server literal).
	worktreeOccupants     func(context.Context, []string, []int) (map[string][]worktrees.Occupant, error)
	worktreeOccupantsOnce sync.Once
	attempts              *attemptCache        // FT37-01 client-numbered writes (attempts.go)
	approvals             *agentApprovals      // Agent global/destructive calls awaiting the user
	launches              *launchHub           // FT72-02 Agent launches waiting for worktree initialisation (launches.go)
	quick                 *quickcommands.Store // v1.29 user quick commands
	static                *staticFiles
	desktop               *desktop.Router // non-nil only for serve --local
	extras                []Registrar
	sessions              *sessions.Index
	// sessionCleanupPlans are short-lived, host-local destructive review snapshots.
	sessionCleanupMu    sync.Mutex
	sessionCleanupPlans map[string]*sessionCleanupPlan
	// vault decorates the history list: the revision-pinned cwd→workspace
	// attribution index and the body-search cache (session_vault_index.go).
	vault     *vaultDecorator
	vaultOnce sync.Once
	external  *externalWatch // UD-01: observed only while a page group is expanded
	// sessionSearchSlots bounds concurrent ripgrep children (v1.38).
	sessionSearchSlots chan struct{}
	sessionHomesOnce   sync.Once
	// portScanner discovers listening TCP ports of this workspace's terminals.
	portScanner *ports.Scanner
	// signalWatch holds the program-status readers (program_status.go).
	signalMu    sync.Mutex
	signalWatch map[string]*signalWatch
	// remotes remembers each plain terminal's last ssh/mosh/… session (remote.go).
	remotes remoteMemo
	// submitLocks: one submit lock per terminal (lockSubmit); adopting: the
	// terminals whose CLI is being taken over (adopt.go). A lock's waiters is
	// the number of submits holding or waiting for it and closed marks a
	// deleted terminal: the entry is dropped on close when idle, otherwise by
	// the last release, so closed terminals leave no mutex behind (a terminal
	// id is never reused).
	// submitLifeMu orders terminal-existence checks in lockSubmit against the
	// common PTY removal callback, so a close cannot slip between check and add.
	submitLifeMu sync.Mutex
	submitMu     sync.Mutex
	submitLocks  map[string]*submitLock
	adopting     map[string]bool
	// manualTails reads the bound transcripts of hand-started CLIs
	// (cli_more 缺口 3, generic_state.go manualTerminalState).
	manualTails providers.ManualTails
	// terminalObservations reuses unchanged display evidence, not write guards.
	terminalObservations terminalObservations

	// Native is the pluggable native delivery path of the Agent message
	// queue (v1.26 #11); nil always pastes into the terminal.
	Native NativeDeliverer

	handlerOnce    sync.Once
	handler        http.Handler
	apiMux         *http.ServeMux // exact API patterns, shared with the CLI transport
	dependencyMu   sync.Mutex
	dependencyOnce sync.Once
	dependencies   map[string]DependencyInstallation

	// timing is fixed at construction: tests shorten it through newServer,
	// nothing writes it afterwards, so background loops read it race-free.
	// layoutMu orders the read-modify-write of <state>/layouts/*.json.
	layoutMu sync.Mutex
	timing   Timing
	// loadEvery starts at timing.LoadEvery; tests may change it mid-run
	// (setLoadEvery) to pin a cached view, hence atomic.
	loadEvery atomic.Int64
	// ctx ends when Close starts; bg joins every goroutine the Server starts
	// on its own (agent poll, delivery of a first message, subscriptions,
	// session warm-up). bgMu orders goBG against Close.
	ctx    context.Context
	cancel context.CancelFunc
	bgMu   sync.Mutex
	closed bool
	bg     sync.WaitGroup

	// restarting holds the runs a 「重启」 is working on (agent_restart.go).
	restarting sync.Map
}

// Timing holds the intervals of the Server's background loops. A zero field
// takes its default.
type Timing struct {
	ExternalEvery time.Duration // external-session observation while subscribed
	DebateEvery   time.Duration // the adversarial review's relay looks at its debates
	// DebateGrace is how long a debate's side may be missing (its CLI between
	// two foreground jobs) before the debate is marked interrupted.
	DebateGrace time.Duration
	// DebateTokens bounds how often a running debate's token use is measured
	// from the transcripts (the budget and the status bar read it).
	DebateTokens time.Duration
	LoadEvery    time.Duration // an Agent view is rebuilt from disk at most this often
	PollEvery    time.Duration // agent hub poll while someone listens
	QueueEvery   time.Duration // delivery loop of the message queue
	EnterDelay   time.Duration // between a paste and its Enter (enterDelay)
	// KnownEnterDelay replaces EnterDelay for Claude Code and Codex.
	KnownEnterDelay time.Duration
	// IndexSettle is how long loomd index def/symbols wait for a root's
	// first index before answering 「索引还在建」 (FT161-01).
	IndexSettle time.Duration
}

// DefaultTiming is what loomd runs with.
func DefaultTiming() Timing {
	return Timing{ExternalEvery: 5 * time.Second, DebateEvery: 1500 * time.Millisecond, DebateGrace: 15 * time.Second, DebateTokens: 5 * time.Second, LoadEvery: time.Second, PollEvery: time.Second, QueueEvery: time.Second, EnterDelay: 400 * time.Millisecond, KnownEnterDelay: 10 * time.Millisecond, IndexSettle: 2 * time.Second}
}

// enterDelay is the wait between a paste into a CLI of engine and the Enter
// that submits it. Claude Code keeps a Return that arrives while it still
// takes a paste and replays it once the paste is in; Codex takes a bracketed
// paste as one event and clears its Enter-as-newline window. Both submitted
// every message whole with the Enter right behind the paste, so they get
// KnownEnterDelay (the 10 ms Claude Code itself waits when it types into a
// child Claude). Every other CLI keeps EnterDelay: Gemini CLI, for one, turns
// an Enter within 30-40 ms of handling a paste into a newline, and a large
// paste delays that handling.
func (t Timing) enterDelay(engine string) time.Duration {
	if engine == "claude" || engine == "codex" {
		return t.KnownEnterDelay
	}
	return t.EnterDelay
}

func (t Timing) withDefaults() Timing {
	d := DefaultTiming()
	if t.ExternalEvery == 0 {
		t.ExternalEvery = d.ExternalEvery
	}
	if t.DebateEvery == 0 {
		t.DebateEvery = d.DebateEvery
	}
	if t.DebateGrace == 0 {
		t.DebateGrace = d.DebateGrace
	}
	if t.DebateTokens == 0 {
		t.DebateTokens = d.DebateTokens
	}
	if t.LoadEvery == 0 {
		t.LoadEvery = d.LoadEvery
	}
	if t.PollEvery == 0 {
		t.PollEvery = d.PollEvery
	}
	if t.QueueEvery == 0 {
		t.QueueEvery = d.QueueEvery
	}
	if t.EnterDelay == 0 {
		t.EnterDelay = d.EnterDelay
	}
	if t.KnownEnterDelay == 0 {
		t.KnownEnterDelay = d.KnownEnterDelay
	}
	if t.IndexSettle == 0 {
		t.IndexSettle = d.IndexSettle
	}
	return t
}

// goBG runs fn as a Server goroutine that Close waits for. It reports false
// (fn not started) once Close has begun.
func (s *Server) goBG(fn func()) bool {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.closed {
		return false
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		fn()
	}()
	return true
}

// sleep waits d, or less when the Server closes; it reports whether the full
// time passed.
func (s *Server) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// New returns a server. extras add their routes to the same mux, behind the
// same guard, when Handler is first called. The code index keeps its cache
// in $XDG_CACHE_HOME/loom/index.
func New(token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
	return newServer(DefaultTiming(), token, ws, pty, web, exe, extras...)
}

// NewLocal adds the native-owned desktop router and isolated editor origins.
// Ordinary New keeps the desktop namespace absent, including its subpaths.
func NewLocal(token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
	s, err := New(token, ws, pty, web, exe, extras...)
	if err != nil {
		return nil, err
	}
	opts := desktop.Options{Token: token, Capabilities: CurrentCapabilities}
	// Test entry: an e2e can shorten the editor credential lifetime to observe
	// one renewal without waiting five minutes. Invalid or non-positive values
	// keep the production default.
	if raw := os.Getenv("LOOM_EDITOR_TTL_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			opts.EditorTTL = time.Duration(ms) * time.Millisecond
		}
	}
	s.desktop = desktop.New(opts)
	s.static.desktop = true
	return s, nil
}

func newServer(timing Timing, token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
	static, err := loadStatic(web)
	if err != nil {
		return nil, err
	}
	// WF-12: ignored generated-code directories to index anyway. A broken
	// entry indexes none of them and says so; it does not stop loomd.
	include, includeErr := index.LoadInclude()
	idx, err := index.NewManager(index.Options{Include: include})
	if err != nil {
		return nil, err
	}
	quick, err := quickcommands.Open()
	if err != nil {
		return nil, err
	}
	if err := quick.ReadOnly(); err != nil {
		log.Printf("quick commands: %v", err)
	}
	var closePTYObservation func()
	if pty != nil {
		closePTYObservation, err = pty.Observe()
		if err != nil {
			idx.Close()
			return nil, err
		}
	}
	timing = timing.withDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{timing: timing, ctx: ctx, cancel: cancel, Token: token, BrowserSessions: auth.MemorySessions(token), WS: ws, PTY: pty, Web: web, Exe: exe, Started: time.Now(), RG: FindRG, index: idx, static: static, extras: extras, Native: NewCodexDeliverer(), quick: quick}
	if pty != nil {
		pty.OnRemoved = s.dropSubmitLock
	}
	s.closePTYObservation = closePTYObservation
	if includeErr != nil {
		log.Printf("index: %v", includeErr)
		s.StartupWarnings = append(s.StartupWarnings, statefile.Warning{Component: "index", Reason: "config",
			Message: "生成代码目录没有纳入索引：" + includeErr.Error()})
	}
	s.dependencies = make(map[string]DependencyInstallation)
	static.boot = s.pageBoot
	// The page refreshes on demand; a two-second cache keeps the status bar's
	// 4 s/10 s ticks from turning into continuous /proc scanning.
	s.loadEvery.Store(int64(timing.LoadEvery))
	s.portScanner = ports.NewScanner(2 * time.Second)
	s.sessions = sessions.New(sessions.Options{})
	s.external = newExternalWatch(s)
	s.sessionSearchSlots = make(chan struct{}, 2)
	s.agents = newAgentHub(s)
	s.bgWatch = newBackgroundWatch(s)
	unreload, unlock := statefile.OnTextRewritten(s.agents.reloadManifests), statefile.LockText("run-manifest", s.agents.lockManifest)
	s.untext = func() { unreload(); unlock() }
	s.continues = newContinueEngine(s)
	s.trust = newTrustNotices()
	s.ends = newEndRecorder(s)
	s.queue = newQueueHub(s)
	s.attempts = newAttemptCache()
	s.launches = newLaunchHub(s)
	s.launches.start()
	s.watches = watch.NewHub()
	s.events = events.New()
	s.events.Add("watch", watchFeed{s}, events.Options{Queue: watchQueue})
	s.events.Add("background", backgroundFeed{s}, events.Options{Queue: backgroundQueue})
	s.events.Add("external", externalFeed{s}, events.Options{Queue: backgroundQueue})
	s.events.Add("agents", agentsFeed{s}, events.Options{Queue: agentsQueue, Window: true})
	s.wakes, err = openTerminalWakes(s)
	if err != nil {
		s.Close()
		return nil, err
	}
	s.queue.start()
	approvals, err := openAgentApprovals(s)
	if err != nil {
		s.Close()
		return nil, err
	}
	s.approvals = approvals
	s.events.Add("agent-approvals", approvalFeed{approvals}, events.Options{Window: true})
	if s.debates, err = newDebateHub(s); err != nil {
		s.Close()
		return nil, err
	}
	s.events.Add("review-debates", debateFeed{s.debates}, events.Options{Window: true})
	s.gitCache = newGitStatusCache()
	s.watches.OnGit = func(root string) { idx.Invalidate(root); s.gitCache.invalidate(root); s.linked.touch(root) }
	s.watches.OnFiles = func(root string, paths []string) { s.gitCache.invalidate(root); s.linked.filesChanged(root) }
	s.linked = newLinkedWorktrees(ws, s.watches)
	s.watches.OnWorktrees = s.linked.refresh
	s.goBG(func() {
		for {
			if err := s.sessions.PurgeExpiredTrash(); err != nil {
				log.Printf("session trash: %v", err)
			}
			if !s.sleep(time.Hour) {
				return
			}
		}
	})
	s.conditions = newConditionHub(s)
	s.goBG(s.conditions.loop)
	return s, nil
}

// Close stops the background goroutines and waits for them, then stops the
// file watcher and saves and closes the code index. Nothing the Server
// started runs after it returns.
func (s *Server) Close() error {
	s.bgMu.Lock()
	if s.closed {
		s.bgMu.Unlock()
		return nil
	}
	s.closed = true
	s.bgMu.Unlock()
	s.cancel()
	s.manualTails.Close()
	if s.external != nil && s.external.close != nil {
		s.external.close()
	}
	if s.closePTYObservation != nil {
		s.closePTYObservation()
	}
	s.events.Close()
	if s.approvals != nil {
		s.approvals.close()
	}
	if s.debates != nil {
		s.debates.close()
	}
	if s.wakes != nil && s.wakes.untext != nil {
		s.wakes.untext()
	}
	if s.desktop != nil {
		s.desktop.Close()
	}
	s.untext()
	s.continues.Close()
	s.agents.close()
	s.queue.close()
	s.bg.Wait()
	return errors.Join(s.watches.Close(), s.index.Close())
}

// StartAutoContinue starts the v1.45 automatic continuation engine. It is
// wired after the server exists, like the other feature services, so plain
// HTTP unit tests do not poll terminals in the background.
func (s *Server) StartAutoContinue() { s.continues.Start() }

// Index is the code index shared by the API and the feature packages. The
// caller checks that every root and path it passes belongs to the workspace
// (WorkspaceRoots, discover.ParseRoots).
func (s *Server) Index() *index.Manager { return s.index }

// RootInfo is one root of a workspace, for the feature packages.
type RootInfo struct {
	Path     string
	Name     string
	Repo     string
	Kind     string // main | worktree | repo | folder
	Worktree string // worktree (task) name of kind "worktree"
}

// WorkspaceRoots lists the roots of workspace ws in order; the error wraps
// workspace.ErrNotFound for an unknown id.
func (s *Server) WorkspaceRoots(ws string) ([]RootInfo, error) {
	w, err := s.workspaceOf(ws)
	if err != nil {
		return nil, err
	}
	out := make([]RootInfo, len(w.Roots))
	for i, r := range w.Roots {
		out[i] = RootInfo{Path: r.Path, Name: r.Name, Repo: r.Repo, Kind: r.Kind, Worktree: r.Worktree}
	}
	return out, nil
}

// FindRG locates ripgrep: on PATH, then ~/.local/bin/rg. "" when missing.
func FindRG() string { return rgdist.Find() }

// Handler is the full API behind the auth guard; it is built once.
func (s *Server) Handler() http.Handler {
	s.handlerOnce.Do(func() { s.handler = s.build() })
	return s.handler
}

func (s *Server) build() http.Handler {
	mux := http.NewServeMux()
	s.apiMux = mux
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("POST /api/dependencies/{name}/retry", s.retryDependency)

	// Managed device-bridge tools (R9): status + in-settings self-update.
	mux.HandleFunc("GET /api/device-tools", s.handleDeviceTools)
	mux.HandleFunc("POST /api/device-tools/update", s.handleDeviceToolsUpdate)
	mux.HandleFunc("PUT /api/device-tools/config", s.handleDeviceToolsConfig)
	mux.HandleFunc("GET /api/runtime/herdr-core", s.handleRuntimeHerdrCore)
	mux.HandleFunc("POST /api/runtime/herdr-core/update", s.handleRuntimeHerdrCoreUpdate)

	mux.HandleFunc("GET /api/workspaces", s.listWorkspaces)
	mux.HandleFunc("GET /api/projects", s.listProjects)
	mux.HandleFunc("GET /api/project-layout", s.projectLayout)
	mux.HandleFunc("POST /api/project-groups", s.createProjectGroup)
	mux.HandleFunc("PUT /api/project-groups/order", s.reorderProjectGroups)
	mux.HandleFunc("PUT /api/project-groups/{id}", s.updateProjectGroup)
	mux.HandleFunc("DELETE /api/project-groups/{id}", s.deleteProjectGroup)
	mux.HandleFunc("PUT /api/projects/{id}/group", s.setProjectGroup)
	mux.HandleFunc("PUT /api/workspaces/{id}/pin", s.setWorkspacePinned)
	mux.HandleFunc("POST /api/projects", s.createProject)
	mux.HandleFunc("POST /api/projects/import", s.importRepositories)
	mux.HandleFunc("POST /api/repositories/clone", s.cloneRepository)
	mux.HandleFunc("GET /api/repositories/scan", s.scanRepositories)
	mux.HandleFunc("POST /api/projects/{id}/roots", s.addProjectRoot)
	mux.HandleFunc("GET /api/projects/{id}/roots/remove-plan", s.projectRootRemovalPlan)
	mux.HandleFunc("POST /api/projects/{id}/roots/remove", s.removeProjectRoot)
	mux.HandleFunc("PUT /api/projects/{id}", s.updateProject)
	mux.HandleFunc("DELETE /api/projects/{id}", s.deleteProject)
	mux.HandleFunc("POST /api/workspaces", s.createWorkspace)
	mux.HandleFunc("PUT /api/workspaces/{id}", s.updateWorkspace)
	mux.HandleFunc("PUT /api/workspaces/{id}/parent", s.setWorkspaceParent)
	mux.HandleFunc("DELETE /api/workspaces/{id}", s.deleteWorkspace)
	mux.HandleFunc("GET /api/workspaces/{id}/delete-plan", s.deletePlanHandler)
	mux.HandleFunc("GET /api/workspaces/deleted", s.listDeletedHandler)
	mux.HandleFunc("POST /api/workspaces/deleted/{name}/restore", s.restoreDeleted)
	mux.HandleFunc("PUT /api/workspaces/{id}/notify", s.setWorkspaceNotify)
	mux.HandleFunc("PUT /api/workspaces/{id}/status", s.setWorkspaceStatus)
	mux.HandleFunc("GET /api/workspaces/{id}/notes", s.workspaceNote) // WN-01
	s.simulatorRoutes(mux)
	mux.HandleFunc("PUT /api/workspaces/{id}/notes", s.setWorkspaceNote)                // WN-01
	mux.HandleFunc("GET /api/workspaces/{id}/links", s.workspaceLinks)                  // WN-02
	mux.HandleFunc("POST /api/workspaces/{id}/links", s.addWorkspaceLink)               // WN-02
	mux.HandleFunc("DELETE /api/workspaces/{id}/links/{linkId}", s.removeWorkspaceLink) // WN-02
	s.registerDebates(mux)
	mux.HandleFunc("GET /api/workspaces/{id}/consults", s.listConsults)
	mux.HandleFunc("POST /api/workspaces/{id}/consults", s.createConsult)
	mux.HandleFunc("POST /api/workspaces/{id}/consults/{consult}/targets/{run}/replies", s.addConsultReply)
	mux.HandleFunc("PATCH /api/workspaces/{id}/consults/{consult}/targets/{run}/replies/{reply}", s.updateConsultReply)
	mux.HandleFunc("POST /api/workspaces/{id}/tasks", s.createTask)
	mux.HandleFunc("POST /api/workspaces/{id}/tasks/{name}/repos", s.addTaskRepo)
	mux.HandleFunc("PUT /api/workspaces/{id}/tasks/{name}/requirement", s.setTaskRequirement)
	mux.HandleFunc("PUT /api/workspaces/{id}/task-of", s.setTaskOf)
	mux.HandleFunc("POST /api/workspaces/{id}/tasks/{name}/restore", s.restoreTask)
	mux.HandleFunc("POST /api/workspaces/{id}/task-base", s.taskBase)
	mux.HandleFunc("POST /api/workspaces/{id}/review-fetch", s.reviewFetch)
	mux.HandleFunc("GET /api/workspaces/{id}/tasks/{name}/changes", s.taskChanges)
	mux.HandleFunc("DELETE /api/workspaces/{id}/tasks/{name}", s.deleteTask)
	mux.HandleFunc("GET /api/workspaces/{id}/ports", s.workspacePorts)
	mux.HandleFunc("GET /api/workspaces/{id}/layouts", s.workspaceLayouts)             // FT28-03
	mux.HandleFunc("PUT /api/workspaces/{id}/layouts/{device}", s.saveWorkspaceLayout) // FT28-03
	mux.HandleFunc("GET /api/worktree-setup", s.worktreeSetupGet)
	mux.HandleFunc("PUT /api/worktree-setup", s.worktreeSetupPut)
	mux.HandleFunc("GET /api/worktree-setup/status", s.worktreeSetupStatus)
	mux.HandleFunc("POST /api/worktree-setup/run", s.worktreeSetupRun)
	mux.HandleFunc("GET /api/worktree-setup/hint", s.worktreeSetupHint)
	mux.HandleFunc("POST /api/worktree-setup/hint/off", s.worktreeSetupHintOff)
	mux.HandleFunc("GET /api/browse", s.browse)
	s.registerNetwork(mux) // U132: dev-machine proxy settings
	s.registerRedact(mux)  // FT119-01: page text for an Agent, masked like outbound text
	// 性能诊断: the page's own 20 s sample, stored under <state>/diag.
	s.registerPerfDiag(mux)

	mux.HandleFunc("GET /api/stat", s.stat)
	mux.HandleFunc("GET /api/stats", s.stats)
	mux.HandleFunc("POST /api/redact/spans", s.redactSpans)
	mux.HandleFunc("GET /api/files/writer", s.FileWriter) // FT85-01
	mux.HandleFunc("GET /api/files/tree", s.fileTree)
	mux.HandleFunc("GET /api/files/content", s.markdownContent)
	mux.HandleFunc("PUT /api/files/content", s.saveMarkdownContent)
	mux.HandleFunc("GET /api/files/mermaid.js", s.markdownMermaid)
	mux.HandleFunc("GET /api/files/search", s.fileSearch)
	mux.HandleFunc("GET /api/git/status", s.gitStatus)
	mux.HandleFunc("GET /api/git/settings", s.gitSettings)       // WF-FF
	mux.HandleFunc("PUT /api/git/settings", s.updateGitSettings) // WF-FF
	mux.HandleFunc("GET /api/git/abort", s.gitAbortPlan)
	mux.HandleFunc("POST /api/git/abort", s.gitAbort)
	mux.HandleFunc("POST /api/git/abort/restore", s.gitAbortRestore)
	// FT80-01: which hex words are commits (commit links)
	mux.HandleFunc("POST /api/git/objects", s.gitObjects)
	s.registerWorktrees(mux) // v1.44: list/remove/prune Git worktrees of a Project

	mux.HandleFunc("GET /api/index/status", s.indexStatus)

	mux.HandleFunc("GET /api/terminals", s.listTerminals)
	mux.HandleFunc("POST /api/terminals", s.createTerminal)
	mux.HandleFunc("GET /api/terminals/search", s.searchTerminals)
	mux.HandleFunc("GET /api/terminals/{id}", s.getTerminal)
	mux.HandleFunc("POST /api/terminals/{id}/seen", s.terminalSeen)
	mux.HandleFunc("GET /api/terminals/{id}/chat", s.terminalChat)
	mux.HandleFunc("GET /api/terminals/{id}/chat/navigation", s.terminalChatNavigation)
	mux.HandleFunc("POST /api/terminals/{id}/interrupt", s.interruptTerminal)
	mux.HandleFunc("PUT /api/terminals/{id}", s.renameTerminal)
	mux.HandleFunc("DELETE /api/terminals/{id}", s.deleteTerminal)
	mux.HandleFunc("POST /api/terminals/{id}/input", s.idempotent(s.inputTerminal))
	mux.HandleFunc("GET /api/terminals/{id}/io", s.terminalIO)
	mux.HandleFunc("GET /api/terminals/new/io", s.createTerminalIO) // N8: create + attach in one upgrade
	mux.HandleFunc("POST /api/upload", s.upload)
	mux.HandleFunc("GET /api/download", s.download)
	mux.HandleFunc("GET /api/download/dir/plan", s.downloadDirPlan)
	mux.HandleFunc("GET /api/download/dir", s.downloadDir)
	mux.HandleFunc("POST /api/paste-image", s.pasteImage)          // v1.17: alias of /api/upload
	mux.HandleFunc("GET /api/storage", s.storage)                  // FT14-02: stat only
	mux.HandleFunc("POST /api/storage/{id}/clean", s.cleanStorage) // the module's own expiry sweep
	mux.HandleFunc("GET /api/app/latest", s.appLatest)
	mux.HandleFunc("GET /api/app/download", s.appDownload)
	mux.HandleFunc("POST /api/app/publish", s.appPublish)

	s.registerQuickCommands(mux)  // v1.29
	s.registerConfigTransfer(mux) // FT28-01 导出配置 / 导入配置
	mux.HandleFunc("GET /api/agents/profiles", s.agentProfiles)
	mux.HandleFunc("POST /api/agents/profiles", s.editAgentProfile) // v1.21: hide/show/add
	s.registerBackground(mux)                                       // v1.26: Claude --bg sessions and terminal attach
	mux.HandleFunc("POST /api/agents", s.createAgent)
	mux.HandleFunc("GET /api/agents", s.listAgents)
	mux.HandleFunc("GET /api/agents/launch-hints", s.launchHints) // FT33-01/FT21-01: ＋ menu hints
	mux.HandleFunc("GET /api/attention", s.attention)
	mux.HandleFunc("GET /api/activity", s.activityTimeline) // feat/activity-timeline: 跨 Agent 全局活动时间线（read 级）
	mux.HandleFunc("POST /api/agents/{run}/reply", s.idempotent(s.replyToQuestion))
	mux.HandleFunc("GET /api/agents/events", s.agentEvents)
	mux.HandleFunc("GET /api/agents/{run}/report-search", s.searchTeamReports)
	mux.HandleFunc("GET /api/ui/settings", uimcp.GetSettings) // FT169-01 「为 Agent 自动注册界面工具」
	mux.HandleFunc("PUT /api/ui/settings", uimcp.PutSettings)
	mux.HandleFunc("GET /api/agents/codex-rules", s.codexRules) // FT77-03
	mux.HandleFunc("GET /api/agents/lead-prompt", s.getLeadPrompt)
	mux.HandleFunc("GET /api/agents/tool-drift", s.agentToolDrift) // FT52-02
	mux.HandleFunc("PUT /api/agents/lead-prompt", s.putLeadPrompt)
	mux.HandleFunc("DELETE /api/agents/lead-prompt", s.resetLeadPrompt)
	mux.HandleFunc("GET /api/launches", s.listLaunches)
	mux.HandleFunc("POST /api/launches/{id}/cancel", s.cancelLaunch)
	mux.HandleFunc("POST /api/launches/{id}/skip", s.skipLaunch)
	mux.HandleFunc("POST /api/launches/{id}/retry", s.retryLaunch)
	mux.HandleFunc("GET /api/agents/{run}", s.agentTeam)
	mux.HandleFunc("GET /api/agents/{run}/members/{id}", s.agentMember)
	mux.HandleFunc("GET /api/agents/{run}/task-reports/{execution}/previous", s.agentPreviousTaskReports)
	mux.HandleFunc("GET /api/agents/{run}/rules/file", s.agentRuleFile)
	mux.HandleFunc("GET /api/agents/{run}/answer", s.agentAnswer)
	mux.HandleFunc("POST /api/agents/{run}/conclusions", s.addConclusion)
	mux.HandleFunc("DELETE /api/agents/{run}/conclusions/{id}", s.removeConclusion)
	mux.HandleFunc("GET /api/agents/{run}/plan", s.agentPlan)
	mux.HandleFunc("GET /api/agents/{run}/commands", s.agentCommands)
	mux.HandleFunc("GET /api/agents/{run}/background", s.agentBackground)
	mux.HandleFunc("GET /api/agents/{run}/background/{id}/output", s.agentBackgroundOutput)
	mux.HandleFunc("GET /api/agents/job-commands", s.agentJobCommands)
	mux.HandleFunc("GET /api/agents/{run}/ledger", s.getAgentLedger)
	mux.HandleFunc("PATCH /api/agents/{run}/ledger/{item}", s.setAgentLedger)
	mux.HandleFunc("GET /api/agents/{run}/lead-prompt", s.getRunLeadPrompt)          // FT150-02
	mux.HandleFunc("POST /api/agents/{run}/ledger/{item}/split", s.splitAgentLedger) // FT159-02
	s.registerLedgerDispatch(mux)
	mux.HandleFunc("POST /api/agents/{run}/reset", s.agentReset)
	mux.HandleFunc("POST /api/agents/{run}/interrupt", s.agentInterrupt) // FT13-01
	mux.HandleFunc("POST /api/agents/{run}/restart", s.agentRestart)     // FT13-02
	mux.HandleFunc("GET /api/agents/profile-switch", s.agentProfileSwitch)
	mux.HandleFunc("POST /api/agents/{run}/seen", s.agentSeen)
	mux.HandleFunc("GET /api/agents/{run}/trust-notice", s.getTrustNotice)
	mux.HandleFunc("POST /api/agents/{run}/trust-notice/seen", s.trustNoticeSeen)
	s.registerQueue(mux)
	mux.HandleFunc("GET /api/terminals/{id}/wakes", s.getTerminalWakes)
	mux.HandleFunc("POST /api/terminals/{id}/wakes", s.postTerminalWake)
	mux.HandleFunc("DELETE /api/terminals/{id}/wakes/{wake}", s.cancelTerminalWake)
	mux.HandleFunc("GET /api/terminals/{id}/continue", s.terminalContinue)
	mux.HandleFunc("POST /api/terminals/{id}/wakes/{wake}/continue", s.continueTerminalNow)
	mux.HandleFunc("POST /api/terminals/{id}/compact", s.idempotent(s.compactTerminal))
	mux.HandleFunc("POST /api/agents/{run}/fork", s.forkAgent)
	mux.HandleFunc("GET /api/agents/{run}/handoff", s.agentHandoff)
	mux.HandleFunc("PUT /api/agents/{run}/handed", s.markHandOff)
	mux.HandleFunc("DELETE /api/agents/{run}/handed", s.clearHandOff)
	mux.HandleFunc("POST /api/agents/{run}/model", s.agentModel)
	mux.HandleFunc("POST /api/agents/ping", s.pingCLI)
	mux.HandleFunc("GET /api/roles", s.getRoles)
	mux.HandleFunc("PUT /api/roles", s.putRoles)
	mux.HandleFunc("DELETE /api/roles", s.resetRoles)
	mux.HandleFunc("GET /api/model-tiers", s.getModelTiers)
	mux.HandleFunc("PUT /api/model-tiers", s.putModelTiers)
	mux.HandleFunc("DELETE /api/model-tiers", s.resetModelTiers)
	mux.HandleFunc("GET /api/tasks/capacity", s.getTaskCapacity) // FT89-01
	mux.HandleFunc("PUT /api/tasks/capacity", s.setTaskCapacity)
	mux.HandleFunc("PUT /api/tasks/limits", s.setTaskLimits)      // FT176-01
	mux.HandleFunc("GET /api/tasks", s.listTasks)                 // UT-01: read-only, ?ws=
	mux.HandleFunc("GET /api/tasks/{first}/{second}", s.tasksGet) // {id}/transcript and race/{id}
	mux.HandleFunc("POST /api/tasks/race", s.startRace)
	mux.HandleFunc("POST /api/tasks/{id}/continue", s.continueTask)        // FT55-03: 在新 Agent 里接着问
	mux.HandleFunc("POST /api/tasks/{id}/stop", s.stopTask)                // U166: verified resource action
	mux.HandleFunc("POST /api/tasks/{id}/check", s.confirmTaskCheck)       // D76: the user runs an unconfirmed default check
	mux.HandleFunc("POST /api/tasks/{id}/check/cancel", s.cancelTaskCheck) // BG192-01: give up a queued check
	mux.HandleFunc("GET /api/tasks/{id}/mutation", s.offerTaskMutation)    // FT29-05: what the confirmation shows
	mux.HandleFunc("POST /api/tasks/{id}/mutation", s.startTaskMutation)   // FT29-05: run it, on the user's click
	mux.HandleFunc("POST /api/tasks/race/{id}/pick", s.pickRace)
	mux.HandleFunc("GET /api/tasks/board", s.taskBoard)
	mux.HandleFunc("GET /api/tasks/preflight", s.taskPreflight)
	mux.HandleFunc("POST /api/tasks/merge", s.mergeTask)
	mux.HandleFunc("POST /api/tasks/{id}/handoff", s.handoffTask)
	mux.HandleFunc("GET /api/tasks/{id}/check-fix", s.taskCheckFix) // FT115-02
	mux.HandleFunc("POST /api/tasks/{id}/send", s.sendTask)
	mux.HandleFunc("POST /api/tasks/race/{id}/share", s.shareRace) // FT56-05: a member's diff as a reference
	mux.HandleFunc("PUT /api/agents/{run}/follow", s.agentFollow)
	mux.HandleFunc("PUT /api/agents/{run}", s.renameAgent)
	mux.HandleFunc("PUT /api/agents/{run}/notify", s.setAgentNotify)
	mux.HandleFunc("PUT /api/agents/{run}/budget", s.setAgentBudget)

	mux.HandleFunc("GET /api/sessions", s.listSessions)
	mux.HandleFunc("GET /api/sessions/external", s.externalSessions)
	mux.HandleFunc("GET /api/skills", s.listSkills)
	mux.HandleFunc("GET /api/agent-approvals", s.listAgentApprovals)
	mux.HandleFunc("GET /api/agent-approvals/{id}", s.readAgentApproval)
	mux.HandleFunc("POST /api/agent-approvals/{id}/approve", s.approveAgentApproval)
	mux.HandleFunc("POST /api/agent-approvals/{id}/reject", s.rejectAgentApproval)
	mux.HandleFunc("GET /api/skills/show", s.showSkill)
	mux.HandleFunc("GET /api/skills/argo-cli/missing", s.listMissingArgoCLI)
	mux.HandleFunc("POST /api/skills/argo-cli/preview", s.previewArgoCLI)
	mux.HandleFunc("POST /api/skills/preview", s.previewSkill)
	mux.HandleFunc("POST /api/skills/rollback", s.rollbackSkill)
	mux.HandleFunc("GET /api/skills/reviews/{review}", s.readSkillReview)
	mux.HandleFunc("POST /api/skills/install", s.installSkill)
	mux.HandleFunc("POST /api/skills/uninstall", s.uninstallSkill)
	mux.HandleFunc("GET /api/sessions/vault", s.listSessionVault)
	mux.HandleFunc("PUT /api/sessions/{id}/favorite", s.setSessionFavorite)
	mux.HandleFunc("GET /api/sessions/{id}/details", s.sessionDetails)
	mux.HandleFunc("GET /api/sessions/{id}/log", s.sessionLog)
	mux.HandleFunc("GET /api/sessions/{id}/location", s.sessionLocation)
	mux.HandleFunc("DELETE /api/sessions/{id}", s.deleteSession)
	mux.HandleFunc("GET /api/sessions/trash", s.listSessionTrash)
	mux.HandleFunc("POST /api/sessions/cleanup-plans", s.createSessionCleanupPlan)
	mux.HandleFunc("POST /api/sessions/cleanup-plans/{plan}/execute", s.executeSessionCleanupPlan)
	mux.HandleFunc("POST /api/sessions/trash/{token}/restore", s.restoreSessionTrash)
	mux.HandleFunc("GET /api/sessions/search", s.searchSessions)
	mux.HandleFunc("GET /api/sessions/{id}/export", s.sessionExport)
	mux.HandleFunc("GET /api/agents/{run}/export", s.agentExport)
	mux.HandleFunc("POST /api/exports", s.writeExportFile)
	mux.HandleFunc("DELETE /api/exports", s.deleteExportFile)
	mux.HandleFunc("GET /api/sessions/sources", s.sessionSources)      // FT32-02: where the library looked
	mux.HandleFunc("GET /api/sessions/{id}/transcript", s.sessionPage) // sessions_ux S1: read-only page
	mux.HandleFunc("GET /api/sessions/{id}/answer", s.sessionAnswer)
	mux.HandleFunc("GET /api/sessions/{id}/resume-command", s.sessionResumeCommand)
	mux.HandleFunc("POST /api/sessions/{id}/send", s.sendHostedSession)
	mux.HandleFunc("GET /api/sessions/{id}/wakes", s.hostedWakes)
	mux.HandleFunc("POST /api/sessions/{id}/wakes", s.postHostedWake)
	mux.HandleFunc("DELETE /api/sessions/{id}/wakes/{wake}", s.cancelHostedWake)
	mux.HandleFunc("POST /api/sessions/{id}/resume", s.resumeSession)
	mux.HandleFunc("GET /api/sessions/{id}/resume-check", s.checkSessionResume)
	mux.HandleFunc("POST /api/terminals/{id}/adopt", s.adoptTerminal) // FT81-01
	mux.HandleFunc("POST /api/sessions/{id}/fork", s.forkSession)
	mux.HandleFunc("GET /api/sessions/{id}/handoff", s.sessionHandoffPreview)
	mux.HandleFunc("POST /api/agents/{run}/resume", s.agentResume)
	// v1.45 automatic continuation: the global switch and per-run overrides.
	mux.HandleFunc("GET /api/agents/continue/settings", s.continueSettings)
	mux.HandleFunc("PUT /api/agents/continue/settings", s.updateContinueSettings)
	mux.HandleFunc("GET /api/agents/{run}/continue", s.agentContinue)
	mux.HandleFunc("PUT /api/agents/{run}/continue", s.setAgentContinue)
	mux.HandleFunc("POST /api/agents/{run}/continue/cancel", s.cancelAgentContinue)

	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, errors.New("没有这个接口"))
	})
	mux.Handle("/", s.static)
	s.events.Register(mux)
	for _, x := range s.extras {
		x.Register(mux)
		if f, ok := x.(EventFeeder); ok {
			f.Feed(s.events)
		}
	}
	leaf := auth.New(s.Token, s.BrowserSessions).Embed(Embedded).Wrap(mux)
	if s.desktop != nil {
		return s.desktop.Handler(s.BrowserSessions, leaf)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if desktop.IsPath(r.URL.Path) {
			writeError(w, http.StatusNotFound, errors.New("没有这个接口"))
			return
		}
		leaf.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write response: %v", err)
	}
}

// writeError is the one error body of the server package: {error, detail,
// code} (apierr).
func writeError(w http.ResponseWriter, status int, err error) {
	apierr.Write(w, status, err)
}

// errInvalid marks a client mistake (400).
var errInvalid = errors.New("请求无效")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w：%s", errInvalid, fmt.Sprintf(format, args...))
}

// fail answers with the status of err and its Chinese summary; the original
// error stays in the response's detail and in loomd.log (statusOf).
func fail(w http.ResponseWriter, err error) {
	var ambiguous *sessions.AmbiguousError
	if errors.As(err, &ambiguous) {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: err.Error(), Code: "session_ambiguous"}, map[string]any{"sources": ambiguous.Choices})
		return
	}
	status, err := statusOf(err)
	writeError(w, status, err)
}

// feedError refuses a window-socket subscription with the answer an HTTP
// request would have got: the same status mapping and text, as an events code.
func feedError(err error) error {
	status, err := statusOf(err)
	code := events.CodeInternal
	switch status {
	case http.StatusBadRequest:
		code = events.CodeInvalid
	case http.StatusForbidden:
		code = events.CodeForbidden
	case http.StatusNotFound:
		code = events.CodeNotFound
	}
	return &events.Error{Code: code, Msg: err.Error()}
}

// statusOf maps an error to its HTTP status. Internal transport and ownership
// errors are localized before they reach the page or the Mac; the original
// error stays in loomd.log.
func statusOf(err error) (int, error) {
	status := http.StatusInternalServerError
	logged := false
	var remote *ptyd.RemoteError
	var git *gitx.Error
	var corrupt *store.CorruptError
	switch {
	case errors.Is(err, errNativeSessionAmbiguous):
		status = http.StatusConflict
		err = apierr.Wrap(err, "session_native_ambiguous", err.Error())
	case errors.As(err, new(*sessions.AmbiguousError)):
		status = http.StatusConflict
	case errors.Is(err, sessions.ErrSourceChanged):
		status = http.StatusConflict
		err = apierr.Wrap(err, "session_source_changed", err.Error())
	case errors.Is(err, workspace.ErrForbidden):
		status = http.StatusForbidden
		err = apierr.Wrap(err, "forbidden", "拒绝访问：路径不在工作区内")
	case errors.Is(err, discover.ErrNotAllowed):
		status = http.StatusForbidden
		err = apierr.Wrap(err, "forbidden", "拒绝访问：roots 里有不属于该工作区的根目录")
	case errors.Is(err, workspace.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, workspace.ErrLinkNotFound), errors.Is(err, workspace.ErrConsultNotFound):
		status = http.StatusNotFound
	case errors.Is(err, os.ErrNotExist):
		// The caller's prefix says what is missing; apierr names the path.
		status = http.StatusNotFound
	case errors.Is(err, workspace.ErrConflict), errors.Is(err, os.ErrExist), errors.Is(err, sessions.ErrTrashDestinationExists), errors.Is(err, quickcommands.ErrConflict), errors.Is(err, providers.ErrModelConflict):
		status = http.StatusConflict
	case errors.Is(err, errInvalid), errors.Is(err, workspace.ErrInvalid), errors.Is(err, quickcommands.ErrInvalid), errors.Is(err, worktreesetup.ErrInvalid), errors.Is(err, providers.ErrInvalidFallback), errors.Is(err, providers.ErrInvalidModels), errors.Is(err, providers.ErrInvalidProfile):
		status = http.StatusBadRequest
	case errors.Is(err, worktreesetup.ErrConflict), errors.As(err, new(*statefile.ReadOnlyError)):
		status = http.StatusConflict
	case errors.Is(err, quickcommands.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, skills.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, skills.ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, skills.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, ptyd.ErrUnavailable):
		status = http.StatusServiceUnavailable
		log.Printf("error: %v", err)
		logged = true
		err = apierr.Wrap(err, "ptyd_unavailable", "终端守护进程未运行，请重新打开终端或重启 Argo")
	case errors.Is(err, ptyd.ErrNoAnswer):
		status = http.StatusServiceUnavailable
		log.Printf("error: %v", err)
		logged = true
		err = apierr.Wrap(err, "ptyd_no_answer", "终端服务没响应（可能正在重启），请稍后重试")
	case ptyd.NotFound(err):
		status = http.StatusNotFound
	case errors.As(err, &remote):
		switch remote.Code() {
		case "cwd_missing", "exec_not_found", "exec_permission", "ptyd_rejected":
			// The request named a directory or command the daemon cannot use.
			status = http.StatusBadRequest
		default:
			log.Printf("error: %v", err)
			logged = true
		}
	case errors.As(err, &git) && (git.Code() == "git_worktree_dirty" || git.Code() == "git_branch_in_use"):
		status = http.StatusConflict
	case errors.Is(err, providers.ErrTaskSessionBusy):
		status = http.StatusConflict
		log.Printf("error: %v", err)
		logged = true
		err = apierr.Wrap(err, "session_busy", providers.SessionBusyMessage(err))
	case errors.As(err, &corrupt):
		log.Printf("error: %s: %v", corrupt.Path, corrupt.Err)
		logged = true
	}
	if status == http.StatusInternalServerError && !logged {
		log.Printf("error: %v", err)
	}
	return status, err
}

// readLimited reads a request body of at most limit bytes.
func readLimited(r *http.Request, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, invalid("读取请求失败")
	}
	if int64(len(b)) > limit {
		return nil, invalid("请求体过大")
	}
	return b, nil
}

// decode reads a JSON body of at most limit bytes.
func decode(r *http.Request, limit int64, v any) error {
	b, err := readLimited(r, limit)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return invalid("JSON 格式错误：%v", err)
	}
	return nil
}

// decodeStrict is decode that rejects any field v does not declare, naming it,
// so a client sending a retired parameter fails instead of being ignored.
func decodeStrict(r *http.Request, limit int64, v any) error {
	b, err := readLimited(r, limit)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	err = dec.Decode(v)
	if err == nil && dec.More() {
		err = errors.New("JSON 后有多余内容")
	}
	if err != nil {
		if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			return invalid("不支持的字段 %s", strings.Trim(field, `"`))
		}
		return invalid("JSON 格式错误：%v", err)
	}
	return nil
}

// healthPTYDWait bounds what GET /api/health spends on asking the terminal
// daemon for a hello (connect and answer each). The Mac decides loomd is open
// when health answers within 3 s, and a ptyd that is stopped or swamped only
// has to make it say "ptyd: false", not hold every readiness probe: before
// this bound a stalled ptyd made health take 5 s, so the Mac's 20 s wait for
// loomd failed while the gateway and the HTTP server were fine.
const healthPTYDWait = 750 * time.Millisecond

// SetExtensionWeb installs extension importmap entries, stylesheets, and boot
// entries into the served index.html.
func (s *Server) SetExtensionWeb(imports map[string]string, styles []ExtWebStyle, bootEntries []ExtBootEntry) error {
	s.extBootEntries = bootEntries
	if s.static != nil {
		return s.static.setExtensions(imports, styles)
	}
	return nil
}

// pageBoot is the part of GET /api/health the page needs before its first
// paint; loomd writes it into index.html (static.go pageFile). Every value is
// local and cheap: no ptyd ping, no network.
func (s *Server) pageBoot() map[string]any {
	host, _ := os.Hostname()
	vs, vsErr := vscode.DefaultLayout()
	boot := map[string]any{
		"version":       Version,
		"commit":        Commit,
		"build":         Build,
		"host":          host,
		"vscode":        vsErr == nil && vs.Ready(),
		"installations": s.dependencyStatuses(),
		// v1.10: clients switch features on capabilities, never on versions.
		"capabilities": s.healthCapabilities(),
		"warnings":     s.warnings(),
	}
	if len(s.extBootEntries) > 0 {
		boot["extensions"] = s.extBootEntries
	}
	return boot
}

// DesktopHosts reuses the native registration directory; remote daemons have none.
func (s *Server) DesktopHosts() []desktop.Host {
	if s.desktop == nil {
		return nil
	}
	return s.desktop.Hosts()
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	_, pingErr := s.PTY.PingWithin(healthPTYDWait, healthPTYDWait)
	out := s.pageBoot()
	out["api"] = apiproto.Version
	out["uptime"] = int64(time.Since(s.Started).Seconds())
	out["rg"] = s.RG() != ""
	out["ptyd"] = pingErr == nil
	out["user"] = name
	out["components"] = s.components()
	writeJSON(w, http.StatusOK, out)
}

// warnings is GET /api/health warnings[]: the board's list when there is one
// (it reads BaseWarnings first), else the server's own.
func (s *Server) warnings() []health.Warning {
	if s.Health == nil {
		return s.BaseWarnings()
	}
	return s.Health.List()
}

// BaseWarnings are the warnings the server owns: startup and state-file
// recoveries, unreadable runs and the live ones, in the board's shape.
func (s *Server) BaseWarnings() []health.Warning {
	list := append(append(s.healthWarnings(), runWarnings()...), s.liveWarnings()...)
	out := make([]health.Warning, len(list))
	for i, w := range list {
		out[i] = health.Warning{Component: w.Component, Reason: w.Reason, Backup: w.Backup, Message: w.Message}
	}
	return out
}

func (s *Server) components() any {
	if s.Components == nil {
		return nil
	}
	return s.Components()
}

func (s *Server) liveWarnings() []statefile.Warning {
	if s.LiveWarnings == nil {
		return nil
	}
	return s.LiveWarnings()
}

// healthWarnings are the startup recoveries plus every state-file recovery
// (quarantine, read-only, upgrade problem) reported since loomd started.
func (s *Server) healthWarnings() []statefile.Warning {
	out := append([]statefile.Warning{}, s.StartupWarnings...)
	for _, w := range statefile.Warnings() {
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// runWarnings are the Agent runs left out of every listing because their
// manifest cannot be read (D68). The file stays as it is; the warning goes
// away once it reads again.
func runWarnings() []statefile.Warning {
	var out []statefile.Warning
	for _, c := range store.Unreadable() {
		out = append(out, statefile.Warning{Component: "run-manifest", Reason: c.Err.Error(), Message: c.Error()})
	}
	return out
}

// healthCapabilities is the process-wide list plus what only this server is.
func (s *Server) healthCapabilities() []string {
	caps := CurrentCapabilities()
	if s.desktop != nil {
		caps = append(caps, CapDesktopRouter)
	}
	return caps
}

// workspaceOf loads the workspace named by the ws query parameter.
func (s *Server) workspaceOf(id string) (workspace.Workspace, error) {
	if id == "" {
		return workspace.Workspace{}, invalid("缺少 ws 参数")
	}
	return s.WS.Get(id)
}

// scope parses the roots= parameter against ws: every listed root must be
// one of its roots (403 otherwise); none means all of them.
func scope(ws workspace.Workspace, param []string) ([]string, error) {
	return discover.ParseRoots(param, ws.Paths())
}

func (s *Server) terminalEnv() []string {
	if s.TerminalEnv == nil {
		return nil
	}
	return s.TerminalEnv()
}

// terminalEnvFor adds the Argo worktree segment variables for cwd on top of
// the daemon-wide terminal environment (v1.43).
func (s *Server) terminalEnvFor(cwd string) []string {
	env := append([]string(nil), s.terminalEnv()...)
	return append(env, worktreesetup.EnvForDir(cwd)...)
}

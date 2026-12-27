package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/apierr"
	"loom/internal/control"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/redact"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

// agentMeta is what ptyd keeps for an agent terminal.
type agentMeta struct {
	Run string `json:"run"`
	// statefile:discard-safe ptyd-terminals: ptyd preserves this opaque metadata; older servers ignore the launch guard.
	Launch  string `json:"launch,omitempty"`
	Profile string `json:"profile"`
	Engine  string `json:"engine"`
	Fork    string `json:"fork,omitempty"`   // the run this agent was forked from (v1.20)
	Leader  bool   `json:"leader,omitempty"` // explicit team mode at launch
}

type terminalAgent struct {
	Run     string `json:"run"`
	Profile string `json:"profile"`
	Engine  string `json:"engine"`
	Session string `json:"session,omitempty"` // current native conversation, for reopening the closed terminal
	Source  string `json:"source,omitempty"`
	Fork    string `json:"fork,omitempty"`
	Leader  bool   `json:"leader"`
	// ModelSelection is the explicit launch choice; DefaultModel is the
	// statically resolved model a new session starts with.
	ModelSelection string `json:"modelSelection,omitempty"`
	DefaultModel   string `json:"defaultModel,omitempty"`
	// Created is the run manifest's creation time (OR-006): the sidebar's
	// stable order key while the summary socket is still connecting.
	Created    time.Time    `json:"created"`
	Status     model.Status `json:"status"`
	Ask        *askView     `json:"ask"`
	WaitingIDs []string     `json:"waitingIDs"`
	state.View
}

type terminalCreator struct {
	Execution string `json:"execution"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Outcome   string `json:"outcome,omitempty"`
	Error     string `json:"error,omitempty"`
}

type terminalView struct {
	Scheduled      *wakeSummary     `json:"scheduled,omitempty"`
	ID             string           `json:"id"`
	WS             string           `json:"ws"`
	Title          string           `json:"title"`
	CWD            string           `json:"cwd"`
	CwdNow         string           `json:"cwdNow"`
	Context        string           `json:"context"`
	External       bool             `json:"external,omitempty"`
	Command        []string         `json:"command"`
	Cols           int              `json:"cols"`
	Rows           int              `json:"rows"`
	Alive          bool             `json:"alive"`
	AwaitingViewer bool             `json:"awaitingViewer,omitempty"`
	ExitCode       *int             `json:"exitCode"`
	Created        time.Time        `json:"created"`
	Creator        *terminalCreator `json:"creator,omitempty"`
	Agent          *terminalAgent   `json:"agent,omitempty"`
	// Pinned is true when Title is the user's own (create/rename) title. It is
	// the authoritative signal for label priority; the text itself is never
	// compared against program names.
	Pinned bool `json:"pinned,omitempty"`
	// Unmanaged is an agent CLI typed by hand in an ordinary terminal
	// (v1.10 「未托管 Agent」, web/docs/misc.md); only when recognised.
	Unmanaged *terminalUnmanaged `json:"unmanaged,omitempty"`
	// Setup is the v1.43 initialisation summary of the Argo worktree that
	// contains this terminal's cwd. It lets every pane render its banner from
	// the terminal response instead of issuing one status request per pane.
	Setup *worktreeSetupSummary `json:"setup,omitempty"`
	// Remote is set while a plain terminal's foreground job is a session on
	// another machine (FT66-01, remote.go).
	Remote *terminalRemote `json:"remote,omitempty"`
	// RemoteEnded is the last session once its process has gone (FT66-02).
	RemoteEnded *terminalRemoteEnded `json:"remoteEnded,omitempty"`
	// Launch is the pending launch (FT72-02) this Agent terminal replaced,
	// for a few minutes after it started: the page puts the terminal into
	// that placeholder's tab slot.
	Launch string `json:"launch,omitempty"`
}

// worktreeSetupSummary is the small subset of worktreesetup.Status a terminal
// pane needs. Full logs stay available from the status endpoint.
type worktreeSetupSummary struct {
	Worktree  string `json:"worktree,omitempty"`
	State     string `json:"state"`
	Port      int    `json:"port,omitempty"`
	PortRange string `json:"portRange,omitempty"`
	Command   string `json:"command,omitempty"`
	Error     string `json:"error,omitempty"`
}

func setupSummaryFor(st worktreesetup.Status) *worktreeSetupSummary {
	if st.State == worktreesetup.StateNone {
		return nil
	}
	return &worktreeSetupSummary{
		Worktree: st.Worktree, State: st.State, Port: st.Port,
		PortRange: st.PortRange, Command: st.Command, Error: st.Error,
	}
}

type terminalUnmanaged struct {
	identity       terminalAgentIdentity
	ownerPID       int
	ownerStart     string
	waitingCurrent []string
	waitingAsks    []askView
	userTurns      int
	lastUserTurnID string
	messageOrder   uint64
	hasNative      bool
	Engine         string `json:"engine"`
	// Name is the public display name of the recognised CLI (OpenCode,
	// Gemini CLI, …); empty for a custom wrapper.
	Name string `json:"name,omitempty"`
	// Process is the foreground process that identified the engine (the CLI
	// itself, not necessarily the job's leader).
	Process string `json:"process,omitempty"`
	// CWD is the CLI process's actual directory when readable.
	CWD string `json:"cwd,omitempty"`
	// Title is the CLI's own native title, when a native session is proven.
	Title   string            `json:"title,omitempty"`
	Session *unmanagedSession `json:"session,omitempty"`
	Usage   *usageView        `json:"usage,omitempty"`
	// Generic state (v1.21): waiting / working / done from terminal signals.
	// Empty means no signal yet, not "idle".
	State      string    `json:"state,omitempty"`
	StateText  string    `json:"stateText,omitempty"`
	StateAt    time.Time `json:"stateAt,omitzero"`
	Attention  int       `json:"attention,omitempty"`
	Unread     bool      `json:"unread"`
	WaitingIDs []string  `json:"waitingIDs"`
	// Ask is the bound session's pending question or permission request from
	// its native records (cli_more 缺口 3); nil without one.
	Ask *unmanagedAsk `json:"ask,omitempty"`
	// Stuck is the bound session's 「疑似原地打转」 (the same action failing
	// again and again) and Patrol its 「巡视」, read from the same native tool
	// results as a managed Agent's; nil without one. Only a loop is reported
	// here: a hand-started CLI has no hook, so a silent or long-open call says
	// nothing about it.
	Stuck              *stuckView            `json:"stuck,omitempty"`
	Patrol             *patrolView           `json:"patrol,omitempty"`
	Continue           *terminalContinueView `json:"continue,omitempty"`
	BackgroundCommands int                   `json:"backgroundCommands,omitempty"`
	BackgroundNames    []string              `json:"backgroundNames,omitempty"`
	Workflows          []workflowView        `json:"workflows,omitempty"`
	Members            []memberSummary       `json:"members,omitempty"`
	Compacting         bool                  `json:"compacting,omitempty"`
	CompactingAt       time.Time             `json:"compactingAt,omitzero"`
	Effort             string                `json:"effort,omitempty"`
}

// unmanagedAsk is a hand-started CLI's open question, read-only: Loom does not
// answer for a CLI it did not launch; the user answers in the terminal.
type unmanagedAsk struct {
	QuestionID     string   `json:"questionID,omitempty"`
	Kind           string   `json:"kind"` // question or permission
	Text           string   `json:"text"`
	Options        []string `json:"options,omitempty"`
	OptionPreviews []string `json:"optionPreviews,omitempty"`
	// PlainText is true when the ask comes from a finished turn's plain-text
	// trailing question (endsAsking), rather than an interactive tool/permission dialog.
	PlainText bool `json:"plainText,omitempty"`
}

// unmanagedSession is the provable native conversation behind a manually
// started CLI. Binding says which read-only evidence established it.
type unmanagedSession struct {
	Engine   string                 `json:"engine"`
	ID       string                 `json:"id,omitempty"`
	Binding  string                 `json:"binding,omitempty"`
	Source   string                 `json:"source,omitempty"`
	Identity *terminalAgentIdentity `json:"identity,omitempty"`
}

// Source includes the engine, native ID, home and transcript when bound.
func (m *unmanagedSession) key() string {
	if m == nil {
		return ""
	}
	return firstNonEmpty(m.Source, m.ID)
}

// unmanagedOf recognises an agent CLI in the foreground of a plain terminal
// and reports only what its process chain can prove. Without native evidence
// the engine is still an unmanaged Agent; title/session/usage stay unknown
// rather than being guessed from the directory.
func (s *Server) unmanagedOf(info ptyd.Info) *terminalUnmanaged {
	u, _ := s.readUnmanagedTerminal(context.Background(), info)
	return u
}

func (s *Server) readUnmanagedTerminal(ctx context.Context, info ptyd.Info) (*terminalUnmanaged, *unmanagedNative) {
	if !info.Alive || info.PID <= 0 {
		return nil, nil
	}
	return s.unmanagedReadWithCache(ctx, info, providers.ForegroundProcesses(info.PID), unmanagedReadOpts{wantUsage: true}, nil)
}

// unmanagedFrom is unmanagedOf on an already-read process list: the terminal
// view reads it once for this and for terminal.remote.
func (s *Server) unmanagedFrom(info ptyd.Info, procs []providers.ForegroundProcess) *terminalUnmanaged {
	u, _ := s.unmanagedRead(info, procs)
	return u
}

func unmanagedDisplayName(process string) string {
	if name := providers.AgentDisplayName(process); name != "" {
		return name
	}
	return strings.TrimSpace(process)
}

type manualRunTitles struct {
	loaded          bool
	byKey           map[string]model.Manifest
	treeTaken       bool
	tree            procid.TreeSnapshot
	classifierReady bool
	classifier      providers.ProcessClassifier
}

// All foreground jobs in one listing use the same CLI catalog. The first
// matching process also supplies the owner, so no second scan is needed.
func (c *manualRunTitles) foregroundAgent(procs []providers.ForegroundProcess) (string, string, providers.ForegroundProcess) {
	if !c.classifierReady && len(procs) > 0 {
		c.classifier = providers.NewProcessClassifier()
		c.classifierReady = true
	}
	for _, p := range procs {
		if engine, process := c.classifier.Engine(p); engine != "" {
			return engine, process, p
		}
	}
	return "", "", providers.ForegroundProcess{}
}

func (c *manualRunTitles) foregroundReader() func(int) []providers.ForegroundProcess {
	if c == nil {
		return providers.ForegroundProcesses
	}
	return func(pid int) []providers.ForegroundProcess {
		if !c.treeTaken {
			c.tree = procid.TakeTreeSnapshot()
			c.treeTaken = true
		}
		return providers.ForegroundProcessesInTree(pid, c.tree)
	}
}

func (c *manualRunTitles) titleFor(ms providers.ManualSession) string {
	if c == nil || ms.Engine == "" || ms.ID == "" {
		return ""
	}
	if !c.loaded {
		c.loaded = true
		if runs, err := newestRunsBySessionCached(); err == nil {
			c.byKey = runs
		}
	}
	if len(c.byKey) == 0 {
		return ""
	}
	home := providers.RunSessionHomeFor(
		model.Manifest{Profile: model.Profile{Engine: ms.Engine}},
		providers.Binding{SessionID: ms.ID, Transcript: ms.Transcript},
	)
	if m, ok := c.byKey[sessionHomeKey(ms.Engine, ms.ID, home)]; ok && m.Title != "" {
		return m.Title
	}
	return ""
}

func unmanagedFallbackTitle(native *model.Snapshot) string {
	if native == nil || len(native.Agents) == 0 || native.Agents[0].Task == "" {
		return ""
	}
	title := model.FormatAutoTitle(native.Agents[0].Task, time.Time{}, "", time.Local)
	if title == "" || title == "新会话" {
		return ""
	}
	return title
}

var (
	unmanagedBindManualSession   = (*Server).probeManualSession
	unmanagedEnrichManualSession = providers.EnrichManualSession
)

func (s *Server) probeManualSession(ctx context.Context, engine string, procs []providers.ForegroundProcess, terminal string) (providers.ManualSession, bool, bool) {
	var owners []providers.ArgoSession
	if engine == "claude" {
		// The CLI's actual project can differ from the outer shell's cwd.
		owners = s.otherClaudeSessions(ctx, terminal, procs)
		if ctx.Err() != nil {
			return providers.ManualSession{}, false, false
		}
	}
	return providers.BindManualSessionProbe(engine, procs, owners...)
}

// bindUnmanagedSession resolves the foreground CLI engine, display name, and
// live native session binding directly from process/FD inspection (bypassing
// manualSessionProbe's 5-second cache) without parsing the transcript, settling
// workflows, or replaying the VT screen.
func (s *Server) bindUnmanagedSession(info ptyd.Info, allowDegradedFallback bool) (engine, process, name string, ms providers.ManualSession, ok bool) {
	return s.bindUnmanagedSessionContext(context.Background(), info, allowDegradedFallback)
}
func (s *Server) bindUnmanagedSessionContext(ctx context.Context, info ptyd.Info, allowDegradedFallback bool) (engine, process, name string, ms providers.ManualSession, ok bool) {
	if !info.Alive || info.PID <= 0 {
		return "", "", "", providers.ManualSession{}, false
	}
	procs := chatForegroundProcesses(info.PID)
	engine, process = providers.UnmanagedProcessEngine(procs)
	if engine == "" {
		return "", "", "", providers.ManualSession{}, false
	}
	name = unmanagedDisplayName(process)
	ownerPID, ownerStart := 0, ""
	for _, p := range procs {
		if e, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); e == engine {
			ownerPID, ownerStart = p.PID, p.Start
			break
		}
	}
	detectStart := time.Now()
	var degraded bool
	ms, ok, degraded = unmanagedBindManualSession(s, ctx, engine, procs, info.ID)
	if ctx.Err() != nil {
		return "", "", "", providers.ManualSession{}, false
	}
	if ok {
		if info.ID != "" {
			s.terminalObservations.noteManualSessionAt(info, engine, ownerPID, ownerStart, ms, detectStart)
		}
	} else if degraded {
		if allowDegradedFallback {
			ms, ok = s.peekManualSession(ctx, info.ID, engine, ownerPID, ownerStart)
		}
	} else if info.ID != "" {
		s.terminalObservations.clearManualSession(info.ID, detectStart)
	}
	return engine, process, name, ms, ok
}

// unmanagedIdentity resolves only the foreground CLI engine, display name,
// proven native session identity, and transcript path without parsing the
// transcript, settling workflows, or replaying the VT screen.
func (s *Server) unmanagedIdentity(info ptyd.Info) (engine, process, name string, identity terminalAgentIdentity, transcript string) {
	engine, process, name, ms, ok := s.bindUnmanagedSession(info, true)
	if ok {
		transcript = ms.Transcript
		if ms.ProcessStart != "" && providers.ProcessStart(ms.PID) == ms.ProcessStart {
			identity = ms.Identity()
		}
	}
	return engine, process, name, identity, transcript
}

// unmanagedNative is what unmanagedRead read of the bound native session: the
// session itself and its transcript's snapshot (nil until the first read of a
// large transcript finished).
type unmanagedNative struct {
	Session providers.ManualSession
	Snap    *model.Snapshot
}

type unmanagedReadOpts struct {
	pollOnly           bool
	useBindingCache    bool
	requireLiveBinding bool // a takeover must stop even on a transient probe failure
	wantUsage          bool
}

// unmanagedRead is unmanagedFrom that also returns the native evidence, for
// callers that read the conversation itself (the adversarial review). The
// second result is nil without a proven session.
func (s *Server) unmanagedRead(info ptyd.Info, procs []providers.ForegroundProcess) (*terminalUnmanaged, *unmanagedNative) {
	return s.unmanagedReadWithCache(context.Background(), info, procs, unmanagedReadOpts{wantUsage: true}, nil)
}

// unmanagedPollRead is the read-only observation used by agentHub.poll(): it
// reuses terminalObservations' cached manual session binding and never blocks
// on initial OSC replay or triggers side effects such as compact observation.
func (s *Server) unmanagedPollRead(ctx context.Context, info ptyd.Info, procs []providers.ForegroundProcess) (*terminalUnmanaged, *unmanagedNative) {
	return s.unmanagedReadWithCache(ctx, info, procs, unmanagedReadOpts{pollOnly: true, useBindingCache: true}, nil)
}

func (s *Server) unmanagedReadWithCache(ctx context.Context, info ptyd.Info, procs []providers.ForegroundProcess, opts unmanagedReadOpts, runTitles *manualRunTitles) (*terminalUnmanaged, *unmanagedNative) {
	if runTitles == nil {
		runTitles = &manualRunTitles{}
	}
	engine, process, p := runTitles.foregroundAgent(procs)
	if engine == "" {
		return nil, nil
	}
	u := &terminalUnmanaged{Engine: engine, Process: process, Name: unmanagedDisplayName(process), CWD: procs[0].CWD}
	// The job leader, which may wrap the recognised CLI, must confirm the
	// command reported by the shell's OSC 133;E line.
	if !opts.pollOnly {
		if err := providers.LearnStartupCommand(engine, info.LastCommand, procs[0]); err != nil {
			log.Printf("agent CLI usage: %v", err)
		}
	}
	// A Darwin foreground process has no cwd until it is a confirmed
	// candidate; read it lazily after binding only if binding did not supply it.
	ownerPID, ownerStart := p.PID, p.Start
	owner := signalOwner(ownerPID, ownerStart)
	ownerAlive := ownerStart == "" || providers.ProcessStart(ownerPID) == ownerStart
	if ownerAlive && u.CWD == "" {
		u.CWD = p.CWD
	}
	u.ownerPID, u.ownerStart = ownerPID, ownerStart
	var native *model.Snapshot
	var proven *unmanagedNative
	var session providers.ManualSession
	now := time.Now()
	seen := s.terminalSignalsContext(ctx, info.ID, owner, !opts.pollOnly)
	if ctx.Err() != nil {
		return nil, nil
	}
	var ms providers.ManualSession
	var ok bool
	bind := func() (providers.ManualSession, bool, bool) {
		return unmanagedBindManualSession(s, ctx, engine, procs, info.ID)
	}
	if opts.useBindingCache {
		ms, ok = s.manualSessionProbeContext(ctx, info, engine, ownerPID, ownerStart, bind)
	} else {
		detectStart := time.Now()
		var degraded bool
		ms, ok, degraded = bind()
		if ctx.Err() != nil {
			return nil, nil
		}
		if ok {
			s.terminalObservations.noteManualSessionAt(info, engine, ownerPID, ownerStart, ms, detectStart)
		} else if !degraded {
			s.terminalObservations.clearManualSession(info.ID, detectStart)
		} else if !opts.requireLiveBinding {
			ms, ok = s.peekManualSession(ctx, info.ID, engine, ownerPID, ownerStart)
		}
	}
	if ok && ms.CWD != "" {
		u.CWD = ms.CWD
	}
	if u.CWD == "" && !opts.pollOnly && ownerAlive && ownerPID > 0 {
		u.CWD = providers.ProcessCWDForStart(ownerPID, ownerStart)
	}
	if ok {
		if ms.ProcessStart != "" && providers.ProcessStart(ms.PID) == ms.ProcessStart {
			u.identity = ms.Identity()
		}
		u.Session = &unmanagedSession{Engine: ms.Engine, ID: ms.ID, Binding: ms.Binding, Source: manualSessionSource(ms)}
		// Expose the same proven process that supplied this observation. A
		// native ID alone can also belong to another process or native home.
		if u.identity.Valid() {
			u.Session.Identity = &u.identity
		}
		// The bound transcript is read by the managed parsers; until its first
		// read finished the terminal signals stand alone.
		if snap, snapOK := s.manualTails.SnapshotContext(ctx, ms); snapOK {
			settled := s.settleManualWorkflows(ctx, snap, ms, info, seen, now)
			native = &settled
			if len(native.Agents) > 0 {
				lead := native.Agents[0]
				turns := lead.UserTurns
				u.userTurns = len(turns)
				if n := len(turns); n > 0 {
					u.lastUserTurnID = turns[n-1].NativeID
				}
				// Replies and prompts without IDs can leave both state and
				// UserTurns unchanged. Ignore unrelated native activity.
				if opts.pollOnly {
					for i := len(lead.Entries) - 1; i >= 0; i-- {
						e := &lead.Entries[i]
						if e.Role == "assistant" || e.Role == "user" && e.Origin != model.EntryHarness {
							u.messageOrder = e.NativeOrder
							break
						}
					}
				}
				u.Compacting = lead.Compacting
				u.CompactingAt = compactingTime(lead.Compacting, lead.CompactingAt)
				if lead.Effort != "" {
					u.Effort = lead.Effort
				}
			}
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		if !opts.pollOnly {
			ms = unmanagedEnrichManualSession(ms, opts.wantUsage)
		}
		session = ms
		proven = &unmanagedNative{Session: ms, Snap: native}
		if u.Effort == "" && ms.Effort != "" {
			u.Effort = ms.Effort
		}
		// Model metadata does not depend on token accounting. Without either,
		// usage stays nil; zero token and window fields continue to mean unknown.
		if !opts.pollOnly && opts.wantUsage {
			usageData := ms.Usage
			if usageData.Model == "" && native != nil && len(native.Agents) > 0 && native.Agents[0].Usage.Model != "" {
				usageData.Model = native.Agents[0].Usage.Model
			}
			if ms.HasUsage || usageData.Model != "" {
				v := usage(usageData)
				u.Usage = &v
			}
		} else if opts.pollOnly && native != nil && len(native.Agents) > 0 && native.Agents[0].Usage.Model != "" {
			v := usageView{Percent: -1, Model: native.Agents[0].Usage.Model}
			u.Usage = &v
		}
		if opts.pollOnly {
			// pollOnly must never read ms.Title (which alternates between
			// enriched and binding-only sessions). Resolve solely from
			// native.Title and first-prompt fallback so cache hit == cache miss.
			if native != nil {
				if native.Title != "" {
					if native.TitleManual {
						u.Title = native.Title
					} else {
						u.Title = model.WithoutAutoTitleDate(native.Title)
					}
				} else {
					u.Title = unmanagedFallbackTitle(native)
				}
			}
		} else {
			// Precedence: (1) live /rename (ms.TitleManual or native.TitleManual),
			// (2) prior Argo manifest.Title via newestRunsBySession, (3) automatic
			// native title, (4) first-prompt fallback.
			if ms.TitleManual && ms.Title != "" {
				u.Title = ms.Title
			} else if native != nil && native.TitleManual && native.Title != "" {
				u.Title = native.Title
			} else if title := runTitles.titleFor(ms); title != "" {
				u.Title = title
			} else if ms.Title != "" {
				u.Title = model.WithoutAutoTitleDate(ms.Title)
			} else if native != nil && native.Title != "" {
				if native.TitleManual {
					u.Title = native.Title
				} else {
					u.Title = model.WithoutAutoTitleDate(native.Title)
				}
			} else {
				u.Title = unmanagedFallbackTitle(native)
			}
		}
	}
	gs := genericTerminalState(info, seen, now)
	if native != nil {
		gs, u.Ask = manualTerminalState(*native, session, info, seen, gs, now)
		u.BackgroundCommands = countBackgroundCommands(*native)
		if u.BackgroundCommands > 0 {
			u.BackgroundNames = bgCommandNames(native.Agents)
		}
		u.Members = unmanagedMembersAt(*native, now)
		u.Workflows = boundUnmanagedWorkflows(currentWorkflows(workflowViews(native.Workflows), *native, time.Time{}), u.Members, maxUnmanagedCompleted)
	}
	recorded := native != nil && len(native.Agents) > 0 && !native.Agents[0].StatusAt.IsZero()
	u.hasNative = recorded
	gs, u.Ask = s.manualInputState(ctx, engine, info, gs, u.Ask, recorded)
	if opts.pollOnly {
		u.State, u.StateText, u.StateAt, u.Attention = string(gs.State), gs.StateText, gs.StateAt, gs.Attention
		done := s.terminalObservations.doneUnread(info.ID, u, now)
		if gs.State == state.Done {
			u.Unread = done
			if done {
				u.Attention = state.Attention(state.Done, true, gs.StateAt, now)
			}
		}
		return u, proven
	}
	if recorded {
		u.Stuck, u.Patrol = manualLoop(native.Agents[0], now)
		if u.Stuck != nil && gs.State == state.Working {
			gs.Attention = state.AttentionStuck // as a managed card: after error, before done-unread and working
		}
	}
	u.State, u.StateText, u.StateAt, u.Attention = string(gs.State), gs.StateText, gs.StateAt, gs.Attention
	if !s.observeManualWaiting(ctx, info, u, native, now) {
		return nil, nil
	}
	if gs.State == state.Waiting {
		u.Attention = state.Attention(state.Waiting, u.Unread, gs.StateAt, now)
	} else if gs.State == state.Done && u.Unread {
		u.Attention = state.Attention(state.Done, true, gs.StateAt, now)
	}
	if s.wakes.hasHistory(info.ID) {
		u.Continue = s.wakes.continueView(info.ID, u.identity, localRetryDestination(u, proven))
	}
	s.observeCompact(info.ID, u, now)
	return u, proven
}

func boundUnmanagedWorkflows(all []workflowView, members []memberSummary, maxCompleted int) []workflowView {
	if len(all) <= maxCompleted {
		return all
	}
	referenced := map[string]bool{}
	for _, m := range members {
		if m.Workflow != "" {
			referenced[m.Workflow] = true
		}
	}
	keepIdx := make([]bool, len(all))
	completedKept := 0
	for i := len(all) - 1; i >= 0; i-- {
		w := all[i]
		if w.Status == string(model.WorkflowRunning) || referenced[w.ID] {
			keepIdx[i] = true
			continue
		}
		if completedKept < maxCompleted {
			keepIdx[i] = true
			completedKept++
		}
	}
	out := make([]workflowView, 0, maxCompleted+len(referenced)+4)
	for i, w := range all {
		if keepIdx[i] {
			out = append(out, w)
		}
	}
	return out
}

// A second managed CLI in this directory owns its own native session; its
// new transcript must never be mistaken for a hand-started CLI's /clear.
func (s *Server) managedNativeSessionsContext(ctx context.Context) []providers.ArgoSession {
	if s.agents == nil {
		return nil
	}
	s.agents.mu.Lock()
	entries := make([]*agentRun, 0, len(s.agents.runs))
	for _, entry := range s.agents.runs {
		if !entry.closed.Load() {
			entries = append(entries, entry)
		}
	}
	s.agents.mu.Unlock()
	var managed []providers.ArgoSession
	for _, entry := range entries {
		if entry.mu.LockContext(ctx) != nil {
			return nil
		}
		m := entry.manifest
		entry.mu.Unlock()
		if m.Profile.Engine != "claude" {
			continue
		}
		for _, b := range providers.RunSessionBindings(m) {
			managed = append(managed, providers.ArgoSession{
				Engine: m.Profile.Engine, ID: b.SessionID, Home: providers.RunSessionHomeFor(m, b),
				CWD: m.CWD, Transcript: b.Transcript,
			})
		}
	}
	return managed
}

func parseAgentMeta(raw json.RawMessage) *agentMeta {
	if len(raw) == 0 {
		return nil
	}
	var m agentMeta
	if json.Unmarshal(raw, &m) != nil || m.Run == "" {
		return nil
	}
	return &m
}

func agentOf(info ptyd.Info) *agentMeta {
	return parseAgentMeta(info.Agent)
}

// endedAgentOf is the read-only run history of a terminal whose CLI exited
// and which is now an ordinary shell. It is never an Agent delivery target.
func endedAgentOf(info ptyd.Info) *agentMeta {
	return parseAgentMeta(info.EndedAgent)
}

// AgentRunOf is the managed Agent run whose own terminal info is, or "".
func AgentRunOf(info ptyd.Info) string {
	if m := agentOf(info); m != nil {
		return m.Run
	}
	return ""
}

func (s *Server) terminalView(info ptyd.Info) terminalView {
	return s.terminalViewContext(context.Background(), info)
}

func (s *Server) terminalViewContext(ctx context.Context, info ptyd.Info) terminalView {
	return s.terminalViewCachedWithPID(ctx, info, 0, nil, time.Now().Add(listLoadWait))
}

type externalWorkspaceEntry struct {
	id    string
	scope sessionScope
}

type externalWorkspaceMatcher struct {
	entries []externalWorkspaceEntry
}

// Only unbound external terminals need a view of every workspace.
func (s *Server) terminalListMatcher(list []ptyd.Info) externalWorkspaceMatcher {
	for i := range list {
		if list[i].External && list[i].WS == "" {
			return s.newExternalWorkspaceMatcher()
		}
	}
	return externalWorkspaceMatcher{}
}

func (s *Server) newExternalWorkspaceMatcher() externalWorkspaceMatcher {
	if s == nil || s.WS == nil {
		return externalWorkspaceMatcher{}
	}
	list, err := s.WS.List()
	if err != nil {
		return externalWorkspaceMatcher{}
	}
	return newExternalWorkspaceMatcherFromList(list)
}

func (s *Server) newExternalWorkspaceMatcherReadOnly() externalWorkspaceMatcher {
	if s == nil || s.WS == nil {
		return externalWorkspaceMatcher{}
	}
	list, _, err := s.WS.ListReadOnlyWithRevision()
	if err != nil {
		return externalWorkspaceMatcher{}
	}
	return newExternalWorkspaceMatcherFromList(list)
}

func newExternalWorkspaceMatcherFromList(list []workspace.Workspace) externalWorkspaceMatcher {
	if len(list) == 0 {
		return externalWorkspaceMatcher{}
	}
	entries := make([]externalWorkspaceEntry, len(list))
	for i, ws := range list {
		entries[i] = externalWorkspaceEntry{id: ws.ID, scope: newSessionScope(ws)}
	}
	return externalWorkspaceMatcher{entries: entries}
}

func (m externalWorkspaceMatcher) matchDir(dir, preferredWS string) (wsID, ctxKey string) {
	dir = providers.SessionDir(dir)
	if dir == "" {
		return "", ""
	}
	bestDepth := -1
	for _, entry := range m.entries {
		for _, r := range entry.scope.roots {
			if !workspace.Within(dir, r.spelling) {
				continue
			}
			depth := len(r.spelling)
			if depth > bestDepth || depth == bestDepth && entry.id == preferredWS {
				bestDepth = depth
				wsID = entry.id
				ctxKey = "root:" + r.path
			}
		}
	}
	return wsID, ctxKey
}

func (m externalWorkspaceMatcher) resolve(info ptyd.Info, preferredWS string) ptyd.Info {
	if !info.External || info.WS != "" {
		return info
	}
	wsID, ctxKey := m.matchDir(info.CwdNow, preferredWS)
	if wsID == "" && info.CWD != info.CwdNow {
		wsID, ctxKey = m.matchDir(info.CWD, preferredWS)
	}
	if wsID != "" {
		info.WS = wsID
		if info.Context == "" {
			info.Context = ctxKey
		}
	}
	return info
}

func (m externalWorkspaceMatcher) matchDirWorkspaces(dir string) []string {
	dir = providers.SessionDir(dir)
	if dir == "" {
		return nil
	}
	bestDepth := -1
	var wsIDs []string
	for _, entry := range m.entries {
		entryBest := -1
		for _, r := range entry.scope.roots {
			if !workspace.Within(dir, r.spelling) {
				continue
			}
			if depth := len(r.spelling); depth > entryBest {
				entryBest = depth
			}
		}
		if entryBest < 0 || entryBest < bestDepth {
			continue
		}
		if entryBest > bestDepth {
			bestDepth = entryBest
			wsIDs = wsIDs[:0]
		}
		if !slices.Contains(wsIDs, entry.id) {
			wsIDs = append(wsIDs, entry.id)
		}
	}
	return wsIDs
}

func (m externalWorkspaceMatcher) resolveWorkspaces(info ptyd.Info) []string {
	if !info.External || info.WS != "" {
		if info.WS != "" {
			return []string{info.WS}
		}
		return nil
	}
	wsIDs := m.matchDirWorkspaces(info.CwdNow)
	if len(wsIDs) == 0 && info.CWD != info.CwdNow {
		wsIDs = m.matchDirWorkspaces(info.CWD)
	}
	return wsIDs
}

func (s *Server) terminalWorkspaces(info ptyd.Info) []string {
	if !info.External || info.WS != "" {
		if info.WS != "" {
			return []string{info.WS}
		}
		return nil
	}
	return s.newExternalWorkspaceMatcher().resolveWorkspaces(info)
}

func (s *Server) resolveExternalTerminal(info ptyd.Info, preferredWS string) ptyd.Info {
	if !info.External || info.WS != "" {
		return info
	}
	return s.newExternalWorkspaceMatcher().resolve(info, preferredWS)
}

func (s *Server) resolveExternalTerminalReadOnly(info ptyd.Info, preferredWS string) ptyd.Info {
	if !info.External || info.WS != "" {
		return info
	}
	return s.newExternalWorkspaceMatcherReadOnly().resolve(info, preferredWS)
}

// ResolveExternalTerminal resolves an adopted external terminal's workspace,
// breaking equal-depth root ties in favor of preferredWS. Bound or non-external
// terminals are returned unchanged.
func (s *Server) ResolveExternalTerminal(info ptyd.Info, preferredWS string) ptyd.Info {
	if s == nil {
		return info
	}
	return s.resolveExternalTerminal(info, preferredWS)
}

// TerminalWorkspaces returns the candidate workspace IDs for info, resolving
// adopted external terminals by deepest matching root.
func (s *Server) TerminalWorkspaces(info ptyd.Info) []string {
	if s == nil {
		if info.WS != "" {
			return []string{info.WS}
		}
		return nil
	}
	return s.terminalWorkspaces(info)
}

// TerminalWorkspace returns the workspace bound to terminal id, resolving
// adopted external terminals without triggering workspace migrations or
// statefile warnings.
func (s *Server) TerminalWorkspace(id string) (string, error) {
	return s.TerminalWorkspaceFor(id, "")
}

// TerminalWorkspaceFor returns the workspace bound to terminal id, breaking
// equal-depth external terminal ties in favor of preferredWS when set, without
// triggering workspace migrations or statefile warnings.
func (s *Server) TerminalWorkspaceFor(id, preferredWS string) (string, error) {
	if s == nil || s.PTY == nil {
		return "", errors.New("Argo 正在启动，终端信息尚不可用")
	}
	t, err := s.PTY.Get(id)
	if err != nil {
		return "", err
	}
	return s.resolveExternalTerminalReadOnly(t, preferredWS).WS, nil
}

// setupSummaryCache shares setup and process metadata within one listing.
type setupSummaryCache struct {
	reader    worktreesetup.SummaryReader
	byDir     map[string]*worktreeSetupSummary
	creators  map[string]*terminalCreator
	runTitles manualRunTitles
}

func newSetupSummaryCache() *setupSummaryCache {
	return &setupSummaryCache{byDir: map[string]*worktreeSetupSummary{}, creators: map[string]*terminalCreator{}}
}

func (c *setupSummaryCache) forCwd(cwd string) *worktreeSetupSummary {
	if strings.TrimSpace(cwd) == "" {
		return nil
	}
	// Use Resolve's absolute path semantics: Dir("..") is ".", but the
	// current checkout can never be an ancestor of its parent.
	key, err := filepath.Abs(cwd)
	if err != nil {
		return nil
	}
	if c.byDir != nil {
		if v, ok := c.cachedSetup(key); ok {
			c.byDir[key] = v
			return v
		}
	}
	co, err := worktreesetup.Resolve(key)
	var v *worktreeSetupSummary
	if err == nil && co.Worktree {
		v = setupSummaryFor(c.reader.ForCheckout(co))
	}
	if c.byDir != nil {
		c.byDir[key] = v
		if err == nil {
			c.byDir[co.Path] = v
		}
	}
	return v
}

// A known ancestor covers a new cwd only across real subdirectories with
// no nearer checkout. A symlink or nested .git requires full resolution.
func (c *setupSummaryCache) cachedSetup(dir string) (*worktreeSetupSummary, bool) {
	for root := dir; ; {
		if v, ok := c.byDir[root]; ok {
			for dir != root {
				if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
					return nil, false
				}
				if _, err := os.Lstat(filepath.Join(dir, ".git")); !errors.Is(err, os.ErrNotExist) {
					return nil, false
				}
				dir = filepath.Dir(dir)
			}
			return v, true
		}
		parent := filepath.Dir(root)
		if parent == root {
			return nil, false
		}
		root = parent
	}
}

var readTerminalTask = providers.ReadTaskReadOnly

// terminalCreatorView resolves each execution at most once per terminal list.
// The PTY stores only the creation-time identity; current state comes from the
// task record. A read failure is explicit unknown, never an invented status.
func terminalCreatorView(stored *ptyd.TerminalCreator, cache *setupSummaryCache) *terminalCreator {
	if stored == nil || stored.Execution == "" {
		return nil
	}
	if cache != nil {
		if v, ok := cache.creators[stored.Execution]; ok {
			return v
		}
	}
	v := &terminalCreator{Execution: stored.Execution, Name: model.OneLine(redact.Text(stored.Name)), State: "unknown"}
	t, err := readTerminalTask(stored.Execution)
	if err != nil {
		v.Error = model.Clip(model.OneLine(redact.Text(err.Error())), 300)
	} else {
		if t.Status != "" {
			v.State = t.Status
		}
		v.Outcome = t.Outcome
		if name := model.OneLine(redact.Text(t.Name)); name != "" {
			v.Name = name
		}
	}
	if v.Name == "" {
		v.Name = v.Execution
	}
	if cache != nil {
		cache.creators[stored.Execution] = v
	}
	return v
}

// agentLoadingText is the state text of an Agent terminal whose native
// transcript is still being read for the first time: a status the page already
// shows for an Agent it knows nothing about yet (unknown, no state), plus this
// text. The hub's event follows the read, and the page refreshes from it.
const agentLoadingText = "正在读取"

// terminalViewCached builds one view. A non-nil cache makes one listing call
// resolve each Argo worktree only once instead of once per terminal. An Agent
// whose first transcript read has not finished by wait is returned as 「正在读取」
// instead of making the listing wait for it.
func (s *Server) terminalViewCached(info ptyd.Info, cache *setupSummaryCache, wait time.Time) terminalView {
	return s.terminalViewCachedWithPID(context.Background(), info, 0, cache, wait)
}

func (s *Server) terminalViewCachedWithPID(ctx context.Context, info ptyd.Info, pid int, cache *setupSummaryCache, wait time.Time) terminalView {
	v := s.terminalViewBase(ctx, info, pid, cache, wait)
	if ctx.Err() != nil {
		return terminalView{}
	}
	if cache == nil {
		cache = &setupSummaryCache{}
	}
	v.Setup = cache.forCwd(v.CwdNow)
	return v
}

// terminal.list uses the same foreground state and titles as the HTTP view
// without resolving worktree setup, which isn't part of its response.
func (s *Server) terminalViewBase(ctx context.Context, info ptyd.Info, pid int, cache *setupSummaryCache, wait time.Time) terminalView {
	if info.External && info.WS == "" {
		info = s.resolveExternalTerminal(info, "")
	}
	v := terminalView{Scheduled: s.wakes.summary(info.ID), ID: info.ID, WS: info.WS, Title: info.Title, Pinned: info.Pinned, CWD: info.CWD, CwdNow: info.CwdNow, Context: info.Context, External: info.External, Command: info.Command, Cols: info.Cols, Rows: info.Rows, Alive: info.Alive, AwaitingViewer: info.AwaitingViewer, ExitCode: info.ExitCode, Created: info.Created, Creator: terminalCreatorView(info.Creator, cache)}
	if v.Command == nil {
		v.Command = []string{}
	}
	if v.CwdNow == "" { // a ptyd from before cwdNow
		v.CwdNow = v.CWD
	}
	if s.launches != nil {
		v.Launch = s.launches.launchOf(info.ID)
	}
	if m := agentOf(info); m != nil {
		a := &terminalAgent{Run: m.Run, Profile: m.Profile, Engine: m.Engine, Fork: m.Fork, Leader: m.Leader, Created: info.Created, Status: model.Unknown}
		// What the manifest decides is filled before the transcript wait: a
		// terminal still 「正在读取」 must already name its native session, or
		// the web's recently-closed list cannot reopen it, and its created time
		// is the sidebar's stable order key (OR-006). The manifest is
		// authoritative (old launch metadata has no Leader); the launch-time
		// metadata and the terminal's own creation time are the fallback when
		// the run is unreadable.
		var man model.Manifest
		hasMan := false
		if manifest, err := s.agents.manifestContext(ctx, m.Run); err == nil {
			man, hasMan = manifest, true
			binding := providers.BindExplicit(man)
			a.Session = binding.SessionID
			a.Source = sessionSourceOf(man.Profile.Engine, binding)
			a.Leader, a.Fork, a.Created = man.Leader, man.ForkRunID, man.Created
			// Managed manual titles belong to the manifest, not the PTY pin,
			// and must survive reads before the transcript has loaded.
			v.Pinned = man.Title != ""
			if v.Pinned {
				v.Title = man.Title
			}
		}
		modelCWD := v.CwdNow
		if !s.agents.ensureLoadedByContext(ctx, m.Run, wait) {
			a.View = state.View{Text: agentLoadingText}
		} else if team, _, err := s.agents.teamWithEvent(ctx, m.Run, info.ID, &info, pid, false, nil); err == nil {
			if !v.Pinned {
				v.Title = team.Title
			}
			a.Status, a.View = team.Status, team.View
			a.WaitingIDs = team.WaitingIDs
			if len(team.Asks) > 0 {
				ask := team.Asks[0]
				a.Ask = &ask
			}
			modelCWD = team.CWD
		}
		if hasMan {
			mi := managedChatModelInfo(man, modelCWD)
			a.ModelSelection, a.DefaultModel = mi.ModelSelection, mi.DefaultModel
		}
		v.Agent = a
	} else if info.Alive && info.PID > 0 {
		// One process-table read serves both: a recognised CLI owns the
		// keyboard locally, so only a terminal without one can be remote.
		var runTitles *manualRunTitles
		opts := unmanagedReadOpts{wantUsage: true}
		if cache != nil {
			runTitles = &cache.runTitles
			opts.useBindingCache = true
		}
		procs := s.terminalObservations.foreground(info, runTitles.foregroundReader())
		u, _ := s.unmanagedReadWithCache(ctx, info, procs, opts, runTitles)
		if ctx.Err() != nil {
			return terminalView{}
		}
		if u != nil {
			v.Unmanaged = u
		} else {
			r, proc := remoteOf(procs)
			if r != nil {
				r.Line = shellLine(reopenArgv(proc.Argv), typingShell(procs[0], info.Command) == "fish")
			}
			v.Remote = r
			v.RemoteEnded = s.remotes.observe(info.ID, r, proc, time.Now())
		}
	}
	return v
}

// listTerminals lists the terminals, optionally of one workspace (ws=) and
// one UI context (context=).
func (s *Server) listTerminals(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, ctxName := q.Get("ws"), q.Get("context")
	list, pid, unclaimed, err := s.PTY.ListWithPIDAndUnclaimedContext(r.Context())
	if err == nil && unclaimed > 0 {
		err = ptyd.ErrUnavailable
	}
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, err)
		}
		return
	}
	out := []terminalView{}
	if ws == "" && !q.Has("context") {
		out = make([]terminalView, 0, len(list))
	}
	setupCache := newSetupSummaryCache()
	wait := time.Now().Add(listLoadWait) // one wait for the whole listing
	matcher := s.terminalListMatcher(list)
	alive := make(map[string]bool, len(list))
	for _, info := range list {
		if r.Context().Err() != nil {
			return
		}
		alive[info.ID] = info.Alive
		if info.External && info.WS == "" {
			info = matcher.resolve(info, ws)
			if info.WS == "" {
				continue
			}
		}
		if (ws == "" || info.WS == ws) && (!q.Has("context") || info.Context == ctxName) {
			out = append(out, s.terminalViewCachedWithPID(r.Context(), info, pid, setupCache, wait))
		}
	}
	if r.Context().Err() != nil {
		return
	}
	if unclaimed == 0 {
		s.remotes.keep(alive)
		s.terminalObservations.keep(alive)
		s.keepSubmitLocks(alive)
	}
	writeConditionalJSON(w, r, out)
}

func (s *Server) getTerminal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	info, pid, err := s.PTY.GetWithPIDContext(ctx, r.PathValue("id"))
	if err != nil {
		if ctx.Err() == nil {
			fail(w, err)
		}
		return
	}
	if ws := r.URL.Query().Get("ws"); ws != "" && info.External && info.WS == "" {
		info = s.resolveExternalTerminal(info, ws)
	}
	v := s.terminalViewCachedWithPID(ctx, info, pid, nil, time.Now().Add(listLoadWait))
	if ctx.Err() == nil {
		writeJSON(w, http.StatusOK, v)
	}
}

// searchTerminals searches the replay buffers of every terminal of one
// workspace, or (scope=all) of every workspace with ws's first. The daemon
// does the matching; the page never downloads the buffers. q is a literal or
// (regex=1) RE2 pattern; limit defaults to 100, is capped at 500 and is shared
// by all searched workspaces. The request's context reaches ptyd: a page that
// aborts (newer search, closed box) stops the scan.
func (s *Server) searchTerminals(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	query := q.Get("q")
	if query == "" {
		fail(w, invalid("搜索词不能为空"))
		return
	}
	if len(query) > ptyd.SearchMaxQuery {
		fail(w, invalid("搜索词过长（最多 %d 字节）", ptyd.SearchMaxQuery))
		return
	}
	if !utf8.ValidString(query) {
		fail(w, invalid("搜索词不是有效的 UTF-8"))
		return
	}
	isTrue := func(v string) bool { return v == "1" || v == "true" }
	regex := isTrue(q.Get("regex"))
	if regex {
		if _, err := regexp.Compile(query); err != nil {
			fail(w, invalid("正则表达式无效：%v", err))
			return
		}
	}
	limit := ptyd.SearchDefaultLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			fail(w, invalid("limit 必须是非负整数"))
			return
		}
		limit = n
	}
	ids := []string{ws.ID}
	switch q.Get("scope") {
	case "", "ws":
	case "all":
		list, err := s.WS.List()
		if err != nil {
			fail(w, err)
			return
		}
		for _, other := range list {
			if other.ID != ws.ID {
				ids = append(ids, other.ID)
			}
		}
	default:
		fail(w, invalid("scope 只能是 ws 或 all"))
		return
	}
	opts := ptyd.SearchOptions{ID: q.Get("id"), Query: query, Regex: regex, CaseSensitive: isTrue(q.Get("caseSensitive")), Limit: limit}
	res, err := s.searchWorkspaces(r.Context(), ids, opts)
	if err != nil {
		if r.Context().Err() != nil {
			return // the page gave up on this search; nobody reads an answer
		}
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// searchWorkspaces asks ptyd one workspace at a time, in order, each with
// the whole limit, then shares the limit out across all of them coverage
// first (ptyd.FairShare, FT168-01); the terminals stay grouped by workspace.
// terminalsMatched is only reported when every ptyd answer carried it: an
// older ptyd stops at the limit and cannot say how many terminals matched.
// An older ptyd also ignores id, so the answer is filtered here too.
func (s *Server) searchWorkspaces(ctx context.Context, ids []string, opts ptyd.SearchOptions) (ptyd.SearchResult, error) {
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return ptyd.SearchResult{}, err
	}
	if opts.Limit <= 0 {
		opts.Limit = ptyd.SearchDefaultLimit
	}
	opts.Limit = min(opts.Limit, ptyd.SearchMaxLimit)

	var extByWS map[string][]string
	if opts.ID == "" || strings.HasPrefix(opts.ID, "hc-") {
		if list, err := s.PTY.List(); err == nil {
			var matcher externalWorkspaceMatcher
			matcherReady := false
			preferredWS := ""
			var idSet map[string]bool
			if len(ids) > 0 {
				preferredWS = ids[0]
			}
			if len(ids) > 1 {
				idSet = make(map[string]bool, len(ids))
				for _, id := range ids {
					idSet[id] = true
				}
			}
			for _, info := range list {
				if !info.External || info.WS != "" {
					continue
				}
				if !matcherReady {
					matcher = s.newExternalWorkspaceMatcher()
					matcherReady = true
				}
				resolved := matcher.resolve(info, preferredWS)
				if len(ids) > 1 && resolved.WS != "" && !idSet[resolved.WS] {
					for _, cand := range ids[1:] {
						if alt := matcher.resolve(info, cand); alt.WS == cand {
							resolved = alt
							break
						}
					}
				}
				if resolved.WS == "" {
					continue
				}
				if extByWS == nil {
					extByWS = map[string][]string{}
				}
				extByWS[resolved.WS] = append(extByWS[resolved.WS], info.ID)
			}
		}
	}

	var all []ptyd.SearchTerminal
	truncated, matched, known := false, 0, true
	for _, id := range ids {
		wsOpts := opts
		wsOpts.WS = id
		wsOpts.IncludeIDs = extByWS[id]
		res, err := s.PTY.Search(ctx, wsOpts)
		if err != nil {
			return ptyd.SearchResult{}, err
		}
		for _, t := range res.Terminals {
			if opts.ID == "" || t.ID == opts.ID {
				if t.WS == "" {
					t.WS = id
				}
				all = append(all, t)
			}
		}
		truncated = truncated || res.Truncated
		matched += res.TerminalsMatched
		known = known && (res.TerminalsMatched > 0 || len(res.Terminals) == 0)
	}
	out, cut := ptyd.FairShare(all, opts.Limit)
	if out == nil {
		out = []ptyd.SearchTerminal{}
	}
	res := ptyd.SearchResult{Terminals: out, Truncated: truncated || cut, Ms: time.Since(started).Milliseconds()}
	if known && opts.ID == "" {
		res.TerminalsMatched = matched
	}
	return res, nil
}

type terminalRequest struct {
	WS             string        `json:"ws"`
	CWD            string        `json:"cwd"`
	SourceTerminal string        `json:"sourceTerminal,omitempty"`
	SplitDirection string        `json:"splitDirection,omitempty"`
	UI             bool          `json:"ui,omitempty"`
	Focus          bool          `json:"focus,omitempty"`
	Command        []string      `json:"command"`
	Cols           int           `json:"cols"`
	Rows           int           `json:"rows"`
	Title          string        `json:"title"`
	Context        string        `json:"context"`
	Display        *ptyd.Display `json:"display,omitempty"`
}

// maxContext bounds a terminal's UI context string.
const maxContext = 4096

// checkContext validates the opaque context the UI attaches to a terminal.
func checkContext(c string) error {
	if len(c) > maxContext || !utf8.ValidString(c) || strings.ContainsFunc(c, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return invalid("context 过长或包含控制字符")
	}
	return nil
}

// terminalCWD checks that cwd is a directory inside the workspace.
func (s *Server) terminalCWD(wsID, cwd string) (string, error) {
	return s.terminalLaunchCWD(wsID, cwd, "")
}

// An omitted launch cwd starts at the context's saved root when one exists.
func (s *Server) terminalLaunchCWD(wsID, cwd, contextKey string) (string, error) {
	ws, err := s.workspaceOf(wsID)
	if err != nil {
		return "", err
	}
	if cwd == "" && (strings.HasPrefix(contextKey, "task:") || strings.HasPrefix(contextKey, "root:")) {
		return sessionContextCWD(ws, contextKey, "")
	}
	return workspaceCWD(ws, cwd)
}

func workspaceCWD(ws workspace.Workspace, cwd string) (string, error) {
	if cwd == "" && len(ws.Roots) > 0 {
		cwd = ws.Path
	}
	res, err := ws.Resolve(cwd)
	if err != nil {
		return "", err
	}
	if !isDir(res.Real) {
		return "", invalid("cwd 不是目录")
	}
	return res.Path, nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func (s *Server) createTerminal(w http.ResponseWriter, r *http.Request) {
	var body terminalRequest
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	result, err := s.createTerminalForCaller(r.Context(), body)
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) createTerminalForCaller(ctx context.Context, body terminalRequest) (any, error) {
	caller := cliCallerFrom(ctx)
	if body.SplitDirection == "" && !body.UI {
		info, err := s.startTerminal(ctx, body, caller.Creator)
		if err != nil {
			return nil, err
		}
		return s.terminalView(info), nil
	}
	if err := s.prepareTerminalAction(ctx, &body); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	from := control.Caller{Run: caller.Run, Terminal: caller.Terminal}
	if body.SplitDirection != "" {
		if s.TerminalSplit == nil {
			return nil, invalid("终端拆分 UI 不可用")
		}
		return s.TerminalSplit(ctx, from, body.WS, body.SourceTerminal, body.SplitDirection)
	}
	if s.TerminalNew == nil {
		return nil, invalid("新建终端 UI 不可用")
	}
	return s.TerminalNew(ctx, from, body.WS, body.CWD, body.Title, body.Focus)
}

// Validate new/split both when requesting approval and at dispatch. Only
// the local copy gets a resolved cwd; the stored request stays unchanged.
func (s *Server) prepareTerminalAction(ctx context.Context, body *terminalRequest) error {
	if body.SplitDirection == "" {
		if body.UI {
			cwd, err := s.terminalCWD(body.WS, body.CWD)
			if err != nil {
				return err
			}
			body.CWD = cwd
		}
		return nil
	}
	if body.SplitDirection != "right" && body.SplitDirection != "down" {
		return invalid("splitDirection 必须是 right 或 down")
	}
	if body.SourceTerminal == "" {
		return invalid("拆分需要 sourceTerminal")
	}
	info, err := s.PTY.GetContext(ctx, body.SourceTerminal)
	if err != nil {
		return err
	}
	info = s.resolveExternalTerminal(info, body.WS)
	if info.WS != body.WS {
		return invalid("目标终端不在创建请求的工作区")
	}
	return nil
}

// startTerminal creates the terminal a POST or the create socket (N8) asks
// for; its errors are the page's text (fail/statusOf).
func (s *Server) startTerminal(ctx context.Context, body terminalRequest, creator *ptyd.TerminalCreator) (ptyd.Info, error) {
	if err := ctx.Err(); err != nil {
		return ptyd.Info{}, err
	}
	if err := checkContext(body.Context); err != nil {
		return ptyd.Info{}, err
	}
	// The browser's last cwd can lag behind a recent cd or a foreground job.
	// Resolve the source within this request instead of adding a network round
	// trip. As with the old split GET, an unavailable/out-of-workspace current
	// directory falls back to the supplied starting directory.
	if body.SourceTerminal != "" {
		source, err := s.PTY.GetContext(ctx, body.SourceTerminal)
		if err := ctx.Err(); err != nil {
			return ptyd.Info{}, err
		}
		if err == nil {
			source = s.resolveExternalTerminal(source, body.WS)
		}
		if err == nil && source.WS == body.WS {
			body.CWD = source.CWD
			if source.CwdNow != "" {
				if current, err := s.terminalCWD(body.WS, source.CwdNow); err == nil {
					body.CWD = current
				}
			}
		}
	}
	cwd, err := s.terminalLaunchCWD(body.WS, body.CWD, body.Context)
	if err != nil {
		return ptyd.Info{}, err
	}
	if len(body.Command) > 0 && body.Command[0] == "" {
		return ptyd.Info{}, invalid("command 不能为空")
	}
	return s.PTY.CreateContext(ctx, ptyd.CreateSpec{
		WS: body.WS, WSName: s.workspaceName(body.WS), CWD: cwd, Command: body.Command, Env: s.terminalEnvFor(cwd),
		Cols: body.Cols, Rows: body.Rows, Display: body.Display, Title: body.Title, Context: body.Context, Creator: creator,
	})
}

// withServerContext derives a cancellable context bound to both parent and s.ctx.
func (s *Server) withServerContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if s == nil || s.ctx == nil {
		return ctx, cancel
	}
	if s.ctx.Err() != nil {
		cancel()
		return ctx, cancel
	}
	stop := context.AfterFunc(s.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// createTerminalIO is POST /api/terminals and the new terminal's first io
// socket in one upgrade (N8): a new or split terminal no longer waits for the
// POST reply before it can open its stream. The query carries the POST
// fields the page sends (ws, cwd, sourceTerminal, context, title, cols, rows)
// and io's flow=1. The first text frame is {type:"created", terminal}; what
// follows is terminalIO's stream from offset 0. A refusal is
// {type:"error", status, error, detail?, code?} with POST's status and
// body, then close code 4000+status with the text cut to fit the reason.
//
// The terminal belongs to the page only once the page acknowledges the
// created frame ({type:"created"}). A socket that ends before that (the
// page went away while the PTY was starting) closes the terminal, so none is
// left that no page knows about. POST stays for the CLI and for a page from
// an older loomd that is still open across an upgrade.
func (s *Server) createTerminalIO(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.withServerContext(r.Context())
	defer cancel()
	q := r.URL.Query()
	conn, err := accept(w, r)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	stopConn := context.AfterFunc(ctx, func() { conn.CloseNow() })
	defer stopConn()
	body := terminalRequest{WS: q.Get("ws"), CWD: q.Get("cwd"), SourceTerminal: q.Get("sourceTerminal"), Context: q.Get("context"), Title: q.Get("title")}
	var info ptyd.Info
	var stream *ptyd.Stream
	err = func() error {
		opts, err := terminalAttachOptions(q)
		if err != nil {
			return err
		}
		for _, f := range []struct {
			name string
			dst  *int
		}{{"cols", &body.Cols}, {"rows", &body.Rows}} {
			if v := q.Get(f.name); v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || n < 0 {
					return invalid("%s 无效", f.name)
				}
				*f.dst = n
			}
		}
		if q.Has("display") {
			var display ptyd.Display
			if err := json.Unmarshal([]byte(q.Get("display")), &display); err != nil {
				return invalid("display 无效")
			}
			body.Display = &display
		}
		info, err = s.startTerminal(ctx, body, nil)
		if err != nil {
			return err
		}
		stream, _, err = s.PTY.AttachWithContext(ctx, info.ID, opts)
		return err
	}()
	if err != nil {
		if info.ID != "" {
			s.PTY.Kill(info.ID)
		}
		if ctx.Err() != nil {
			return
		}
		// POST's answer: fail's status and apierr body (507 for a refused
		// disk write, as apierr.WriteBody does), plus type and status.
		status, err := statusOf(err)
		b := apierr.BodyOf(err)
		if apierr.IsDisk(b.Code) {
			status = http.StatusInsufficientStorage
		}
		frame := apierr.Fields(b)
		frame["type"], frame["status"] = "error", status
		if sendJSON(ctx, conn, frame) == nil {
			stopConn()
			conn.Close(websocket.StatusCode(4000+status), closeReason(b.Error))
		}
		return
	}
	var acked atomic.Bool
	defer func() {
		if !acked.Load() {
			s.PTY.Kill(info.ID)
		}
	}()
	defer stream.Close()
	if ctx.Err() != nil {
		return
	}
	if sendJSON(ctx, conn, map[string]any{"type": "created", "terminal": s.terminalView(info)}) != nil {
		return
	}
	stopConn()
	s.pipeTerminal(ctx, conn, stream, info.ID, func() { acked.Store(true) })
}

// closeReason is text cut to the 123 bytes a WebSocket close reason holds,
// at a rune boundary.
func closeReason(text string) string {
	const max = 123
	if len(text) <= max {
		return text
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func (s *Server) renameTerminal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title *string `json:"title"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Title == nil {
		fail(w, invalid("缺少 title"))
		return
	}
	id := r.PathValue("id")
	unlock := s.terminalRenameLocks.lock(id)
	defer unlock()
	info, err := s.PTY.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	if meta := agentOf(info); meta != nil {
		// Managed tabs and history use the Agent's manual override, not the
		// PTY pin. Follow the same validation, storage and events as renameAgent.
		title := strings.TrimSpace(*body.Title)
		if title != "" && (model.OneLine(title) != title || len([]rune(title)) > 200) {
			fail(w, invalid("标题不能包含换行或控制字符，且不超过 200 字"))
			return
		}
		m, oldTitle, gen, err := s.agents.renameFrom(meta.Run, title, true, &info)
		if err != nil {
			agentFail(w, err)
			return
		}
		s.syncManagedNativeTitle(m, oldTitle, title, gen)
		s.agents.renamedSource(m.ID)
		view := s.terminalView(info)
		// Project the Agent's accepted title without creating a second PTY
		// override. Clearing resolves the current native/prompt fallback.
		view.Title, view.Pinned = m.Title, m.Title != ""
		if !view.Pinned {
			team, err := s.agents.team(m.ID, info.ID)
			if err != nil {
				agentFail(w, err)
				return
			}
			view.Title = team.Title
		}
		_ = s.PTY.SyncTitle(info.ID, view.Title)
		writeJSON(w, http.StatusOK, view)
		return
	}
	title := model.TitleLine(strings.TrimSpace(*body.Title))
	if runes := []rune(title); len(runes) > 200 {
		title = strings.TrimSpace(string(runes[:200]))
	}
	beforeInfo := info
	oldTitle := ""
	if beforeInfo.Pinned {
		oldTitle = strings.TrimSpace(beforeInfo.Title)
	}
	if err := s.PTY.Rename(id, title); err != nil {
		fail(w, err)
		return
	}
	info, err = s.PTY.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	effectiveTitle := ""
	if info.Pinned {
		effectiveTitle = strings.TrimSpace(info.Title)
	}
	s.syncUnmanagedNativeTitle(info, oldTitle, effectiveTitle)
	// A hand-started CLI has no Agent run, so the client cannot learn about
	// this rename from the Agent revision stream alone. The events socket is
	// workspace-scoped and already open in every window; send the resolved
	// title there so sidebars and tabs in other clients change immediately.
	pinned := info.Pinned
	if workspaces := s.terminalWorkspaces(info); len(workspaces) > 0 {
		for _, ws := range workspaces {
			s.agents.publish(agentEvent{Terminal: info.ID, WS: ws, Title: info.Title, Pinned: &pinned})
		}
	} else {
		s.agents.publish(agentEvent{Terminal: info.ID, WS: "", Title: info.Title, Pinned: &pinned})
	}
	writeJSON(w, http.StatusOK, s.terminalView(info))
}

// applyHerdrAppTitleEvent mirrors a tab rename originating in Herdr App / Persona
// iOS into Argo without echoing back to herdr-core's doc.set.
func (s *Server) applyHerdrAppTitleEvent(ev ptyd.Event) {
	if s.PTY == nil || ev.ID == "" {
		return
	}
	info, err := s.PTY.Get(ev.ID)
	if err != nil {
		return
	}
	title := strings.TrimSpace(ev.Title)
	if title != "" && (model.OneLine(title) != title || len([]rune(title)) > 200) {
		return
	}
	meta := agentOf(info)
	if len(ev.Agent) != 0 {
		from := parseAgentMeta(ev.Agent)
		if from == nil {
			if meta != nil {
				return
			}
		} else if meta == nil || from.Run != meta.Run || from.Launch != meta.Launch {
			return
		}
	}
	if meta != nil {
		info = s.resolveExternalTerminal(info, "")
		m, _, _, err := s.agents.renameFrom(meta.Run, title, false, &info)
		if err != nil {
			return
		}
		s.agents.renamedSource(m.ID)
		return
	}
	pinned := info.Pinned
	if workspaces := s.terminalWorkspaces(info); len(workspaces) > 0 {
		for _, ws := range workspaces {
			s.agents.publish(agentEvent{Terminal: info.ID, WS: ws, Title: info.Title, Pinned: &pinned})
		}
	} else {
		s.agents.publish(agentEvent{Terminal: info.ID, WS: "", Title: info.Title, Pinned: &pinned})
	}
}

func (s *Server) deleteTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	expected, err := terminalResourceIdentity(r)
	if err != nil {
		fail(w, err)
		return
	}
	// Read the run before the terminal is gone: closing the terminal ends the
	// run and the browser hub then closes the tabs it owned (OR-025).
	info, infoErr := s.PTY.Get(id)
	if ptyd.NotFound(infoErr) {
		// DELETE is idempotent: a terminal another path already removed has
		// reached the requested state. An approved Agent replay that races the
		// terminal's own exit/close must therefore succeed, not record a 404
		// failure. Run the local cleanup the live path would have run.
		s.onTerminalRemoved(id)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if infoErr != nil {
		fail(w, infoErr)
		return
	}
	if expected.present {
		if err := s.verifyTerminalResource(info, expected); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
	}
	if expected.present {
		err = s.PTY.KillVerified(info.ID, expected.pid, expected.start, expected.orphan)
	} else {
		err = s.PTY.Kill(info.ID)
	}
	if err != nil {
		if ptyd.IdentityChanged(err) {
			writeError(w, http.StatusConflict, errors.New("终端身份已变化，请刷新后重试"))
			return
		}
		if ptyd.NotFound(err) {
			// A concurrent delete won the race between Get and Kill. The
			// requested end state already holds; finish local cleanup.
			s.onTerminalRemoved(id)
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		fail(w, err)
		return
	}
	s.onTerminalRemoved(id)
	unboundExternal := info.External && info.WS == ""
	info = s.resolveExternalTerminal(info, "")
	s.agentTerminalEnded(info, true)
	if s.OnTerminalClosed != nil {
		ws := info.WS
		if unboundExternal {
			ws = ""
		}
		s.OnTerminalClosed(ws, info.ID)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// inputTerminal types data into a terminal. submit presses Enter after it
// as a second write, after the wait the CLI in the foreground needs between
// a paste and its Enter (Timing.enterDelay; ED-1: one write turns Gemini
// CLI's Enter into a newline). guard (implied by submit) is a quick command:
// none of its writes may answer an Agent CLI's dialog (D69, BG12-01,
// BG20-03), quickWrite checks before each. program marks text the page
// writes on its own (writeTo: a dropped path, a command into a terminal it
// just created), not keys the user types: it is refused for a terminal whose
// foreground is an Agent CLI, whose messages go through the queue (deliver)
// or a quick command, both checked against dialogs (D69, BG196-03).
type submitBoxState struct {
	preEmpty   bool
	keyboard   ptyd.KeyboardState
	retryEnter bool
}

var errSubmitRetrySkip = errors.New("submit retry no longer needed")

type terminalInput struct {
	Target      *terminalAgentIdentity `json:"target,omitempty"`
	Source      string                 `json:"source,omitempty"`
	Data        *string                `json:"data"`
	Images      []string               `json:"images,omitempty"`
	User        *bool                  `json:"user"`
	Submit      bool                   `json:"submit"`
	Guard       bool                   `json:"guard"`
	Program     bool                   `json:"program"`
	keyboard    ptyd.KeyboardState     // first prompt check, shared by all parts of this submit
	submitBox   *submitBoxState        // bordered Claude/Codex pre-paste empty-box & retry state
	automatic   bool
	origin      terminalAgentIdentity
	waitAfter   time.Time
	errorAt     time.Time // automatic upstream retry; zero for ordinary wakes
	destination *deliveryDestination
	compact     bool               // 「现在压缩」 of a hand-started CLI (terminal_compact.go)
	modelSwitch *modelSwitchTarget // in-place /model switch of a hand-started Claude (agent_model.go)
}

func (in terminalInput) text() string {
	if in.Data == nil {
		return ""
	}
	return *in.Data
}

func (s *Server) inputTerminal(w http.ResponseWriter, r *http.Request) {
	var body terminalInput
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, markNotSent(err))
		return
	}
	if body.Data == nil && len(body.Images) == 0 {
		fail(w, markNotSent(invalid("缺少 data")))
		return
	}
	if err := s.writeTerminalInputContext(r.Context(), r.PathValue("id"), body); err != nil {
		writeTerminalInputErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func uncertainInput(err error) bool {
	var maybe errMaybeSent
	return errors.As(err, &maybe) || errors.Is(err, errAgentInputUnknown)
}

// /input and manual /model share the same guarded paste and Enter. A
// refusal before any paste permits another attempt, a partial write does not.
func writeTerminalInputErr(w http.ResponseWriter, r *http.Request, err error) {
	var postPaste postPasteErr
	pasted := errors.As(err, &postPaste)
	if uncertainInput(err) {
		keepAttempt(w)
		writeError(w, http.StatusConflict, withCode(errors.New("终端写入结果未确认，请先在终端核对并手动处理，不要重复发送"), "guard"))
		return
	}
	if pasted {
		keepAttempt(w)
		if errors.Is(err, r.Context().Err()) {
			err = guardRefusal(errAgentWaitingEnter, "请求已取消，请勿重复粘贴")
		}
	} else if errors.Is(err, r.Context().Err()) {
		return
	}
	var refused refusal
	if errors.As(err, &refused) {
		code := refused.code
		if code == "" {
			code = "guard"
		}
		if refused.dialog {
			code = "dialog"
			if refused.stage == errAgentWaitingEnter {
				code = "dialog_enter"
			}
		}
		resp := map[string]any{"error": refused.Error(), "code": code}
		if !pasted && refused.stage == errAgentWaiting {
			resp["notSent"] = true
		}
		writeJSON(w, http.StatusConflict, resp)
		return
	}
	var held errHeld
	var remote *ptyd.RemoteError
	switch {
	case errors.Is(err, errWakeOrigin):
		err = withCode(err, "session_changed")
	case errors.Is(err, errWakeClosed):
		err = withCode(err, "terminal_exited")
	case errors.Is(err, errProgramInput):
		err = withCode(err, "program_input")
	case errors.As(err, &held), errors.As(err, &remote) && remote.Code() == "terminal_exited":
	default:
		if !pasted {
			fail(w, markNotSent(err))
			return
		}
	}
	if !pasted {
		err = markNotSent(err)
	}
	writeError(w, http.StatusConflict, err)
}

// Tests can supply the live CLI identity without inspecting host processes.
var terminalInputUnmanaged = (*Server).readUnmanagedTerminal

func (s *Server) checkManualModelPaste(ctx context.Context, id string, u *terminalUnmanaged) error {
	if screen, err := s.screenContext(ctx, id); err == nil && (providers.DialogShown(u.Engine, screen.Lines) || providers.ClaudePermissionShown(screen.Lines)) {
		return dialogRefusal(errAgentWaiting)
	}
	if u.State == string(state.Waiting) || u.Ask != nil {
		return errHeld{"Agent 正在等你回答，回答后再切换模型"}
	}
	idle := s.composerIdleContext(ctx, id, model.Profile{Engine: u.Engine, Command: u.Process})
	if u.State == string(state.Working) && (u.hasNative || !idle) {
		return errHeld{"Agent 正在运行，等这一轮结束后再切换模型"}
	}
	if !idle {
		return errHeld{"终端输入框里有你还没发出的内容或正显示对话框，请先处理后再切换模型"}
	}
	return nil
}

// Deferred origin messages have no HTTP request lifetime.
func (s *Server) writeTerminalInput(id string, body terminalInput) error {
	return s.writeTerminalInputContext(context.Background(), id, body)
}

// rewriteChatRefusal adapts shared quick-command refusal wording ("常用命令没有发送")
// when /api/terminals/{id}/input is carrying an ordinary Chat message rather than
// a quick command.
func rewriteChatRefusal(err error) error {
	if err == nil {
		return nil
	}
	var post postPasteErr
	if errors.As(err, &post) {
		if inner := rewriteChatRefusal(post.err); inner != post.err {
			return postPasteErr{err: inner}
		}
		return err
	}
	var refused refusal
	if errors.As(err, &refused) && strings.Contains(refused.msg, "常用命令没有发送") {
		refused.msg = strings.ReplaceAll(refused.msg, "常用命令没有发送", "消息没有发送")
		return refused
	}
	return err
}

// The submit lock covers both the state check and the existing read-before-write guards.
func (s *Server) writeTerminalInputContext(ctx context.Context, id string, body terminalInput) (retErr error) {
	if body.Target != nil || (body.Source != "" && body.Source != "quick-command") {
		defer func() {
			retErr = rewriteChatRefusal(retErr)
		}()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if body.Submit {
		body.submitBox = &submitBoxState{}
	}
	if len(body.Images) > 0 {
		images, err := checkQueueImages(body.Images)
		if err != nil {
			return markNotSent(err)
		}
		body.Images = images
	}
	user := body.User == nil || *body.User
	var managed *ptyd.Info
	var checkTarget func() error
	var pastedAt time.Time
	// The identity, dialog and draft checks can themselves take time. Check
	// again after those checks, immediately before starting the PTY mutation.
	send := func(data []byte, check func() error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if checkTarget != nil {
			screen := check
			check = func() error {
				if screen != nil {
					if err := screen(); err != nil {
						return err
					}
				}
				return checkTarget()
			}
		}
		writeCtx := ctx
		if !pastedAt.IsZero() && (body.keyboard.ID == "" || len(data) == 1 && data[0] == '\r') {
			writeCtx = ptyd.WithKeyboard(ctx, body.keyboard, pastedAt)
		}
		var err error
		switch {
		case managed != nil:
			err = s.writeAgentChecked(writeCtx, *managed, data, user, check)
		case body.Submit && user:
			started, inputErr := s.PTY.InputSubmitContext(writeCtx, id, data, check)
			err = originInputResult(data, started, inputErr)
		case body.automatic && !user:
			started, inputErr := s.PTY.InputDeliveryContext(writeCtx, id, data, check)
			err = originInputResult(data, started, inputErr)
		default:
			err = s.writeOriginChecked(writeCtx, id, data, user, check)
		}
		if err == nil && body.Submit {
			pastedAt = time.Now()
		}
		return err
	}
	write := func(data []byte, _ error) error { return send(data, nil) }
	engine := ""
	var pending *compactPending
	if body.Submit || body.Guard || body.Program || body.automatic || body.Target != nil || len(body.Images) > 0 {
		// One submit at a time per terminal, from the paste to its Enter
		// (BG57-02), and none while its CLI is taken over (BG138-01).
		unlock, err := s.lockSubmitContext(ctx, id)
		if err != nil {
			return err
		}
		defer unlock()
		if s.isAdopting(id) {
			return errHeld{"这个终端里的 CLI 正在转为托管，没有发送"}
		}
		// Capture this semantic input's target once under the submit lock.
		// Plain HTTP data is the keyboard fallback and stays raw, like WS.
		info, err := s.PTY.GetContext(ctx, id)
		if err != nil {
			return err
		}
		if agentOf(info) != nil {
			managed = &info
		}
		var cli *noHookCLI
		if body.automatic && !info.Alive {
			return errWakeClosed
		}
		if !body.automatic && !body.compact {
			profile, check, err := s.chatInputCheck(ctx, info, body.Target, "", false)
			if err != nil {
				return chatTargetRefusal(errAgentWaiting, err)
			}
			checkTarget, engine = check, profile.Engine
			if engine != "" && noHooks(engine) {
				cli = &noHookCLI{kind: providers.ComposerKind(profile), name: profileName(profile), engine: engine, byHand: managed == nil}
			}
		} else if m := agentOf(info); m != nil {
			if body.automatic {
				man, err := s.agents.manifestContext(ctx, m.Run)
				if err != nil {
					return err
				}
				if !m.matchesLaunch(info.WS, man) || !body.origin.Matches(managedOrigin(man)) {
					return errWakeOrigin
				}
				v, _, err := s.agents.teamWithEvent(ctx, m.Run, id, &info, 0, false, nil)
				if err != nil {
					return err
				}
				if v.State != state.Done || len(v.Asks) > 0 || !s.composerIdleContext(ctx, id, man.Profile) {
					return errHeld{"源 Agent 正忙、有草稿或在等你，条件结果继续等待"}
				}
			}
			engine = m.Engine
			if noHooks(m.Engine) {
				man, err := s.agents.manifestContext(ctx, m.Run)
				if err != nil {
					return err
				}
				cli = &noHookCLI{kind: providers.ComposerKind(man.Profile), name: profileName(man.Profile), engine: m.Engine}
			}
		} else if u, native := terminalInputUnmanaged(s, ctx, info); u != nil {
			engine = u.Engine
			if body.automatic && !body.matchesUnmanaged(u, native) {
				return errWakeOrigin
			}
			if body.compact {
				if why := compactHold(u); why != "" {
					return errHeld{why}
				}
			}
			if body.modelSwitch != nil {
				if u.Engine != "claude" {
					return invalid("这个 CLI 的 /model 不带模型名，请用「打开 /model」在终端里选")
				}
				if err := s.checkManualModelPaste(ctx, id, u); err != nil {
					return err
				}
			}
			if body.automatic && !body.waitAfter.IsZero() && !u.StateAt.After(body.waitAfter) {
				return errHeld{"上一条消息还在等待 Agent 接收，下一轮结束后送达"}
			}
			if body.automatic && body.modelSwitch == nil && body.errorAt.IsZero() && (u.State != string(state.Done) || u.Ask != nil) {
				return errHeld{"Agent 正忙或在等你回答，定时消息继续等待"}
			}
			if body.automatic && !body.errorAt.IsZero() {
				if !terminalContinueCurrent(u, native, body.errorAt) {
					return errHeld{"Agent 已继续或在等你，已停止自动续跑"}
				}
			}
			if body.automatic && body.modelSwitch == nil {
				if why := s.pageDraftHold(id); why != "" {
					if !body.errorAt.IsZero() {
						why = automaticInputUnavailable
					}
					return errHeld{why}
				}
			}
			if body.automatic && body.modelSwitch == nil && !s.composerIdleContext(ctx, id, model.Profile{Engine: u.Engine, Command: u.Process}) {
				if body.compact {
					return errHeld{compactDraftHeld}
				}
				return errHeld{automaticInputUnavailable}
			}
			if noHooks(u.Engine) {
				// Typed by hand it is the same CLI with the same dialogs: the
				// same checks; an unreadable one gets the paste only (BG57-02).
				p := model.Profile{Name: u.Name, Engine: u.Engine, Command: u.Process}
				cli = &noHookCLI{kind: providers.ComposerKind(p), name: profileName(p), engine: u.Engine, byHand: true}
			}
		}
		if body.automatic && engine == "" {
			return errWakeClosed
		}
		if engine != "" && body.Program {
			return errProgramInput
		}
		if cli != nil {
			// A CLI without hooks: its recognised input box (BG32-01).
			draft := strings.TrimSuffix(strings.TrimPrefix(body.text(), pasteStart), pasteEnd)
			if draft == "" && len(body.Images) > 0 {
				draft = body.Images[len(body.Images)-1]
			}
			allowDraft := !body.Submit && !body.automatic
			write = func(data []byte, stage error) error {
				return send(data, func() error {
					if stage == errAgentWaitingEnter && !(len(data) == 1 && data[0] == '\r') {
						return s.checkNoHookFollowup(ctx, *cli, id)
					}
					return s.checkNoHook(ctx, *cli, id, stage, draft, allowDraft, &body.keyboard)
				})
			}
		} else if engine != "" {
			managedRun := ""
			if m := agentOf(info); m != nil {
				managedRun = m.Run
			}
			write = func(data []byte, waiting error) error {
				if waiting == errAgentWaitingEnter && body.Target == nil && !body.automatic {
					fresh, gerr := s.PTY.GetContext(ctx, info.ID)
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if gerr != nil || !fresh.Alive {
						return guardRefusal(waiting, "终端已退出")
					}
					if managedRun != "" {
						if fm := agentOf(fresh); fm == nil || fm.Run != managedRun {
							return guardRefusal(waiting, "原 Agent 已退出或启动身份已变化")
						}
					} else {
						if agentOf(fresh) != nil {
							return guardRefusal(waiting, "终端里的 Agent 状态已变化")
						}
						fEngine, _ := providers.UnmanagedProcessEngine(providers.ForegroundProcesses(fresh.PID))
						if fEngine != engine {
							return guardRefusal(waiting, "Agent 已退出到 shell")
						}
					}
				}
				return s.quickWrite(ctx, info, engine, waiting, &body, func(check func() error) error {
					return send(data, check)
				})
			}
		} else if body.Submit {
			// A plain terminal has no CLI prompt to check. It still shares
			// the PTY with attached keyboards during the submit delay.
			body.keyboard = info.Keyboard
		}
	}
	if body.automatic {
		guarded := write
		check := func(stage error) error {
			// Recheck before both paste and Enter while still holding the
			// submit lock: the CLI may exit or /resume during enterDelay.
			info, err := s.PTY.GetContext(ctx, id)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return guardRefusal(stage, "无法核对原 Agent 身份（"+err.Error()+"）")
			}
			var u *terminalUnmanaged
			var native *unmanagedNative
			if m := agentOf(info); m != nil {
				if body.compact {
					return guardRefusal(stage, compactMovedWhy)
				}
				if body.modelSwitch != nil {
					return errWakeOrigin
				}
				man, err := s.agents.manifestContext(ctx, m.Run)
				if err != nil {
					return err
				}
				if !m.matchesLaunch(info.WS, man) || !body.origin.Matches(managedOrigin(man)) {
					return errWakeOrigin
				}
			} else {
				u, native = terminalInputUnmanaged(s, ctx, info)
				if !body.matchesUnmanaged(u, native) {
					if body.compact {
						return guardRefusal(stage, compactMovedWhy)
					}
					return errWakeOrigin
				}
			}
			if command := body.modelSwitch; command != nil {
				if stage == errAgentWaiting {
					if err := s.checkManualModelPaste(ctx, id, u); err != nil {
						return err
					}
				}
				checkScreen := func() error {
					return s.screenTakesInputContext(ctx, id, engine, stage, false, true, &body.keyboard, body.submitBox)
				}
				if err := s.verifyModelSource(ctx, info, *command, checkScreen); err != nil {
					return err
				}
				if stage == errAgentWaitingEnter && command.submittedAt.IsZero() {
					command.submittedAt = time.Now()
				}
				return nil
			}
			if why := s.pageDraftHold(id); why != "" {
				if !body.errorAt.IsZero() {
					why = automaticInputUnavailable
				}
				return guardRefusal(stage, why)
			}
			if body.compact && stage == errAgentWaiting {
				// The first lock-time checks may have gone stale while the user
				// typed directly into the terminal. Recheck the fresh native state
				// and empty composer now, before the paste, not before its Enter.
				if why := compactHold(u); why != "" {
					return errHeld{why}
				}
				if !s.composerIdleContext(ctx, id, model.Profile{Engine: u.Engine, Command: u.Process}) {
					return errHeld{compactDraftHeld}
				}
				p, why := s.beginCompact(id, u, time.Now())
				if why != "" {
					return errHeld{why}
				}
				pending = p
			}
			if !body.errorAt.IsZero() {
				if !terminalContinueCurrent(u, native, body.errorAt) {
					return guardRefusal(stage, "原上游错误已不再等待续跑")
				}
				if stage == errAgentWaiting && !s.composerIdleContext(ctx, id, model.Profile{Engine: u.Engine, Command: u.Process}) {
					return guardRefusal(stage, "Agent 输入框有内容或有对话框，已停止自动续跑")
				}
			}
			return nil
		}
		write = func(data []byte, stage error) error {
			if body.modelSwitch != nil {
				return send(data, func() error { return check(stage) })
			}
			if err := check(stage); err != nil {
				return err
			}
			err := guarded(data, stage)
			if pending != nil {
				s.noteCompactWrite(id, pending, stage, err)
			}
			return err
		}
	}
	if body.Target != nil && body.Submit {
		if err := s.waitChatDraftContext(ctx, id, *body.Target); err != nil {
			return err
		}
	}
	return s.writeTerminalParts(ctx, id, engine, body, write)
}

// The caller holds the submit lock across all parts of a submission.
func (s *Server) writeTerminalParts(ctx context.Context, id, engine string, body terminalInput, guarded func([]byte, error) error) error {
	write := func(data []byte, stage error) error {
		// Cancellation can race the timer or arrive while waiting for a previous part.
		if err := ctx.Err(); err != nil {
			return err
		}
		return guarded(data, stage)
	}
	wroteAny := false
	chipCount := 0
	if len(body.Images) > 0 && (engine == "claude" || engine == "codex") {
		if screen, serr := s.screenContext(ctx, id); serr == nil {
			chipCount = providers.CountComposerImageChips(engine, screen.Lines)
		}
	}
	stage := func() error {
		if wroteAny {
			return errAgentWaitingEnter
		}
		return errAgentWaiting
	}
	wrapErr := func(err error) error {
		if err != nil && wroteAny {
			return postPasteErr{err}
		}
		return err
	}
	raw := body.text()
	writeText := len(body.Images) == 0 || (raw != "" && raw != pasteStart+pasteEnd)
	var preTextLines []string
	for i, img := range body.Images {
		if err := write(bracketedPaste(img+" "), stage()); err != nil {
			return wrapErr(err)
		}
		wroteAny = true
		var screen ptyd.Screen
		var err error
		chipCount, screen, err = s.waitImagePaste(ctx, id, engine, chipCount)
		if err != nil {
			if i == len(body.Images)-1 && !writeText && !body.Submit {
				return nil // the copy completed before the settling wait
			}
			return wrapErr(err)
		}
		preTextLines = screen.Lines
	}
	unwrappedText := strings.TrimSuffix(strings.TrimPrefix(raw, pasteStart), pasteEnd)
	hasText := writeText && strings.TrimSpace(unwrappedText) != ""
	if len(body.Images) > 0 && hasText && len(preTextLines) == 0 && (engine == "claude" || engine == "codex") {
		if snap, serr := s.screenContext(ctx, id); serr == nil {
			preTextLines = snap.Lines
		}
	}
	if writeText {
		if err := write([]byte(raw), stage()); err != nil {
			return wrapErr(err)
		}
		wroteAny = wroteAny || raw != ""
	}
	if !hasText {
		preTextLines = nil
	}
	hasContent := len(body.Images) > 0 || hasText
	if body.Submit {
		if err := s.sleepContext(ctx, s.timing.enterDelay(engine)); err != nil {
			return wrapErr(err)
		}
		sawEchoedDraft := false
		if body.submitBox != nil && body.submitBox.preEmpty && hasContent && (engine == "claude" || engine == "codex") {
			var err error
			sawEchoedDraft, err = s.waitPasteRendered(ctx, id, engine, body.submitBox.keyboard, preTextLines)
			if err != nil {
				return wrapErr(err)
			}
		}
		if err := write([]byte("\r"), errAgentWaitingEnter); err != nil {
			return wrapErr(err)
		}
		if sawEchoedDraft && s.shouldRetrySubmitEnter(ctx, id, engine, body.submitBox.keyboard) {
			body.submitBox.retryEnter = true
			_ = write([]byte("\r"), errAgentWaitingEnter)
			body.submitBox.retryEnter = false
		}
	}
	return nil
}

const (
	pasteRenderPoll   = 15 * time.Millisecond
	pasteRenderWait   = 200 * time.Millisecond
	pasteRenderSettle = 35 * time.Millisecond
)

var submitClearCheckpoints = [...]time.Duration{
	40 * time.Millisecond,
	50 * time.Millisecond, // cumulative 90ms
	70 * time.Millisecond, // cumulative 160ms (past Claude Code's 150ms post-paste submit debounce)
}

func inputBoxEmpty(engine string, sc ptyd.Screen) bool {
	switch engine {
	case "claude":
		return providers.ClaudeInputBoxEmptyWithDim(sc.Lines, sc.DimRows)
	case "codex":
		return providers.CodexInputBoxEmptyWithDim(sc.Lines, sc.DimRows)
	default:
		return false
	}
}

func screenShowsDialog(engine string, sc ptyd.Screen) bool {
	return providers.DialogShown(engine, sc.Lines) || (engine == "claude" && providers.ClaudePermissionShown(sc.Lines))
}

// waitPasteRendered polls a live bordered Claude/Codex TUI after pasting into
// an empty box until the pasted draft renders on screen, then sleeps one settle
// beat so Ink/React commits its submit handler closure before the first Enter.
// Returns sawDraft=true only when the echoed draft was actually observed.
func (s *Server) waitPasteRendered(ctx context.Context, id, engine string, preKeyboard ptyd.KeyboardState, priorLines []string) (bool, error) {
	deadline := time.Now().Add(pasteRenderWait)
	for {
		sc, err := s.screenContext(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, nil
		}
		if screenShowsDialog(engine, sc) || sc.Keyboard != preKeyboard {
			return false, nil
		}
		hasDraft := screenHasDraft(engine, sc)
		if hasDraft && (len(priorLines) == 0 || !slices.Equal(sc.Lines, priorLines)) {
			if err := s.sleepContext(ctx, pasteRenderSettle); err != nil {
				return true, err
			}
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return hasDraft, nil
		}
		wait := pasteRenderPoll
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if err := s.sleepContext(ctx, wait); err != nil {
			return false, err
		}
	}
}

// shouldRetrySubmitEnter verifies whether our freshly-pasted draft cleared
// after the first Enter. It returns true only if after ~160ms no dialog
// appeared, no external keyboard input occurred, and the draft is still sitting
// unsent inside the input box.
func (s *Server) shouldRetrySubmitEnter(ctx context.Context, id, engine string, expectedKeyboard ptyd.KeyboardState) bool {
	for _, wait := range submitClearCheckpoints {
		if err := s.sleepContext(ctx, wait); err != nil {
			return false
		}
		sc, err := s.screenContext(ctx, id)
		if err != nil {
			return false
		}
		if screenShowsDialog(engine, sc) || sc.Keyboard != expectedKeyboard {
			return false
		}
		if !screenHasDraft(engine, sc) {
			return false
		}
	}
	return true
}

// postPasteErr marks a failure after paste bytes were already sent,
// so HTTP callers omit notSent while non-HTTP callers unwrapping
// errHeld or refusal stay unaffected.
type postPasteErr struct{ err error }

func (e postPasteErr) Error() string { return e.err.Error() }
func (e postPasteErr) Unwrap() error { return e.err }

const automaticInputUnavailable = "Agent 输入框有内容、对话框或尚未空闲，没有自动写入"

// quickWrite writes one part of a quick command into a terminal whose
// foreground is an Agent CLI of engine, unless that write could answer a
// dialog; then it returns a refusal for stage (errAgentWaiting before
// the paste, errAgentWaitingEnter before the Enter). The screen decides for
// every CLI: no dialog on it, and for Claude Code / Codex the cursor in their
// input box (Codex approvals and CLIs typed by hand leave no native record).
// A managed run keeps the hook lock through the write. Check the screen
// after the PTY handshake, when a new dialog may have appeared.
func (s *Server) quickWrite(ctx context.Context, info ptyd.Info, engine string, stage error, body *terminalInput, write func(check func() error) error) error {
	var keys *ptyd.KeyboardState
	if body.Submit {
		keys = &body.keyboard
	}
	atInput := func() error {
		if err := s.screenTakesInputContext(ctx, info.ID, engine, stage, !body.Submit && !body.automatic, body.Submit, keys, body.submitBox); err != nil {
			return err
		}
		if body.destination != nil && body.origin.Run == "" {
			// Rebind after each PTY hello and screen read, including Enter.
			fresh, err := s.PTY.GetContext(ctx, info.ID)
			if err != nil {
				return err
			}
			if fresh.WS != info.WS {
				return errWakeOrigin
			}
			ms, err := s.manualInputSession(ctx, fresh, body.origin)
			if err != nil {
				return err
			}
			if !body.bindWakeSource(ms, localInputDestination(manualSessionSource(ms), ms.Transcript)) {
				return errWakeOrigin
			}
			if body.errorAt.IsZero() {
				return nil
			}
			// A Stop or a new turn may have landed during the screen read.
			snap, ok := s.manualTails.SnapshotContext(ctx, ms)
			if !ok || !sameRetryError(&snap, body.errorAt) {
				return guardRefusal(stage, "原上游错误已不再等待续跑")
			}
		}
		return nil
	}
	if m := agentOf(info); m != nil {
		// The input time before this send: the paste is not an answer.
		return s.writeUnlessWaiting(ctx, m.Run, info.ID, info.InputAt, dialogRefusal(stage), func() error {
			return write(atInput)
		})
	}
	return write(atInput)
}

// screenTakesInput reads terminal id's screen before a quick command types
// into the Agent CLI of engine at stage: a dialog on it is a dialog refusal
// (text or an Enter typed now could answer it, D69); for Claude Code / Codex
// the cursor off their input box, or a screen ptyd cannot give, is a guard
// refusal in loomd's words (BG205-01).
func (s *Server) screenTakesInput(id, engine string, stage error) error {
	return s.screenTakesInputFor(id, engine, stage, false, false)
}

func (s *Server) screenTakesInputFor(id, engine string, stage error, allowMultiLineDraft, allowParkedEmptyBox bool) error {
	return s.screenTakesInputContext(context.Background(), id, engine, stage, allowMultiLineDraft, allowParkedEmptyBox, nil, nil)
}

func (s *Server) screenTakesInputContext(ctx context.Context, id, engine string, stage error, allowMultiLineDraft, allowParkedEmptyBox bool, keys *ptyd.KeyboardState, box *submitBoxState) error {
	screen, err := s.screenContext(ctx, id)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return guardRefusal(stage, "读不到终端画面（"+err.Error()+"）")
	}
	eval := func(sc ptyd.Screen) (dialog, atInput bool) {
		if providers.DialogShown(engine, sc.Lines) || (engine == "claude" && providers.ClaudePermissionShown(sc.Lines)) {
			return true, false
		}
		if engine != "claude" && engine != "codex" {
			return false, true
		}
		atInput = providers.ComposerAtPrompt(engine, sc.Lines, sc.CursorY)
		if !atInput {
			switch {
			case stage == errAgentWaitingEnter:
				atInput = providers.ComposerInBox(engine, sc.Lines, sc.CursorX, sc.CursorY) ||
					(engine == "claude" && providers.ClaudeInputBoxOpen(sc.Lines)) ||
					(engine == "codex" && providers.CodexInputBoxOpen(sc.Lines))
			case stage == errAgentWaiting && allowMultiLineDraft:
				atInput = providers.ComposerInBox(engine, sc.Lines, sc.CursorX, sc.CursorY) ||
					(engine == "claude" && providers.ClaudeInputBoxOpen(sc.Lines)) ||
					(engine == "codex" && providers.CodexInputBoxOpen(sc.Lines))
			case stage == errAgentWaiting && allowParkedEmptyBox:
				atInput = (engine == "claude" && providers.ClaudeInputBoxEmptyWithDim(sc.Lines, sc.DimRows)) ||
					(engine == "codex" && providers.CodexInputBoxEmptyWithDim(sc.Lines, sc.DimRows))
			}
		}
		return false, atInput
	}
	dialog, atInput := eval(screen)
	if stage == errAgentWaiting && (engine == "claude" || engine == "codex") {
		if (dialog && screenNeedsRepaint(engine, screen)) || (!dialog && !atInput) {
			if fresh, ok := s.repaintAndRescreenContext(ctx, id, screen); ok {
				screen = fresh
				dialog, atInput = eval(fresh)
			}
		}
	}
	if dialog {
		return dialogRefusal(stage)
	}
	if !atInput {
		return guardRefusal(stage, "Agent 没有停在输入框上")
	}
	if keys != nil {
		if stage == errAgentWaiting {
			*keys = screen.Keyboard
		} else if *keys != screen.Keyboard {
			return guardRefusal(stage, "终端输入已变化")
		}
	}
	if box != nil {
		if stage == errAgentWaiting {
			box.preEmpty = inputBoxEmpty(engine, screen)
			box.keyboard = screen.Keyboard
		} else if stage == errAgentWaitingEnter && box.retryEnter && !screenHasDraft(engine, screen) {
			return errSubmitRetrySkip
		}
	}
	return nil
}

// dialogOnScreen reports a dialog of engine's CLI on terminal id's screen,
// for writers that already follow the run's state (the message queue, 「续跑」)
// and only need the dialogs native records do not show (Codex approvals).
// A screen ptyd cannot give (a ptyd from before the screen op) is no dialog
// seen: those writers keep their state rules alone, as before.
func (s *Server) dialogOnScreen(id, engine string) bool {
	return s.dialogOnScreenContext(context.Background(), id, engine)
}

func (s *Server) dialogOnScreenContext(ctx context.Context, id, engine string) bool {
	screen, err := s.screenContext(ctx, id)
	return err == nil && providers.DialogShown(engine, screen.Lines)
}

// errProgramInput refuses a raw page write into an Agent CLI (BG196-03).
var errProgramInput = errors.New("Agent 终端不接受页面直接写入；请用「发给 Agent」发送")

// closeTerminalGone is the WebSocket close code for a terminal that does not
// exist (the page's LiveSocket treats 4004 as final).
const closeTerminalGone websocket.StatusCode = 4004

func terminalAttachOptions(q url.Values) (ptyd.AttachOptions, error) {
	opts := ptyd.AttachOptions{Flow: q.Get("flow") == "1", FocusGroup: q.Get("focusGroup")}
	if len(opts.FocusGroup) > ptyd.MaxFocusGroupLen {
		return opts, invalid("focusGroup 过长")
	}
	return opts, nil
}

// terminalIO bridges a WebSocket to the terminal: binary frames are output
// (server → page) and input (page → server); text frames carry control
// JSON. ?flow=1 turns on acknowledgement flow control ({type:"ack", n} from
// the page); ?since=N resumes a view that already shows the stream up to
// offset N. With ?focusGroup=G, windows sharing a focus counter send its
// focusSeq on both resize and display. The page gets {type:"snapshot"} (with "blocks"), {type:"gap"},
// {type:"title"}, {type:"block"} (command blocks, ptyd/blocks.go) and
// {type:"exit"}. It sends {type:"resize"}, {type:"display"} and {type:"ack"}.
func (s *Server) terminalIO(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.withServerContext(r.Context())
	defer cancel()
	q := r.URL.Query()
	opts, err := terminalAttachOptions(q)
	if err != nil {
		fail(w, err)
		return
	}
	if v := q.Get("since"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			fail(w, invalid("since 无效"))
			return
		}
		opts.Since = &n
		opts.SinceEpoch = q.Get("epoch")
	}
	id := r.PathValue("id")
	if s.PTY != nil {
		s.PTY.WaitHandoff(ctx, 2*time.Second)
	}
	isTransientAttachErr := func(err error) bool {
		return errors.Is(err, ptyd.ErrUnavailable) || errors.Is(err, ptyd.ErrNoAnswer)
	}
	stream, _, err := s.PTY.AttachWithContext(ctx, id, opts)
	if err != nil && s.PTY != nil && isTransientAttachErr(err) {
		if s.PTY.WaitHandoff(ctx, 1500*time.Millisecond) && ctx.Err() == nil {
			stream, _, err = s.PTY.AttachWithContext(ctx, id, opts)
		}
		for _, delay := range []time.Duration{250 * time.Millisecond, 350 * time.Millisecond} {
			if err == nil || !isTransientAttachErr(err) || s.sleepContext(ctx, delay) != nil {
				break
			}
			stream, _, err = s.PTY.AttachWithContext(ctx, id, opts)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if ptyd.NotFound(err) {
			// Upgrade first so the page sees a close code (4004: gone, no
			// reconnect) instead of a bare HTTP 404 it counts as a failed link.
			if conn, aerr := accept(w, r); aerr == nil {
				conn.Close(closeTerminalGone, "terminal not found")
			}
			return
		}
		fail(w, err)
		return
	}
	defer stream.Close()
	if ctx.Err() != nil {
		return
	}
	conn, err := accept(w, r)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	s.pipeTerminal(ctx, conn, stream, id, nil)
}

// pipeTerminal runs an attached stream over the page's socket until either
// side ends. created, when set, is called on the page's {type:"created"}
// (createTerminalIO's acknowledgement).
func (s *Server) pipeTerminal(parent context.Context, conn *websocket.Conn, stream *ptyd.Stream, id string, created func()) {
	ctx, cancel := s.withServerContext(parent)
	stopConn := context.AfterFunc(ctx, func() { conn.CloseNow() })
	var wg sync.WaitGroup
	defer func() {
		cancel()
		stopConn()
		conn.CloseNow()
		stream.Close()
		wg.Wait()
	}()
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer cancel()
		inputUser := true
		for {
			kind, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if kind == websocket.MessageBinary {
				// ptyd defaults nextUser=true and resets it after every FrameData;
				// only send the JSON input-origin frame for non-user writes.
				if !inputUser && stream.SetInputOrigin(false) != nil {
					return
				}
				if stream.Write(data) != nil {
					return
				}
				inputUser = true
				continue
			}
			var msg struct {
				Type     string            `json:"type"`
				User     *bool             `json:"user"`
				Cols     int               `json:"cols"`
				Rows     int               `json:"rows"`
				N        int               `json:"n"`
				Viewer   *ptyd.ViewerReady `json:"viewer"`
				Display  *ptyd.Display     `json:"display"`
				FocusSeq uint64            `json:"focusSeq"`
			}
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			switch {
			case msg.Type == "input-origin":
				inputUser = msg.User == nil || *msg.User
			case msg.Type == "resize":
				err = stream.Resize(msg.Cols, msg.Rows, msg.FocusSeq)
			case msg.Type == "display":
				err = stream.SetDisplay(msg.Display, msg.FocusSeq)
			case msg.Type == "viewer-ready":
				err = stream.ViewerReady(msg.Viewer)
			case msg.Type == "ack" && msg.N > 0 && msg.N <= 1<<30:
				err = stream.Ack(msg.N)
			case msg.Type == "created" && created != nil:
				created()
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		<-ctx.Done()
		stream.Close() // unblocks Next
	}()
	var writeTimer *time.Timer
	defer func() {
		if writeTimer != nil {
			writeTimer.Stop()
		}
	}()
	frameBuf := make([]byte, 0, 64<<10)
	for {
		data, ev, err := stream.NextInto(frameBuf)
		if err != nil {
			stopConn()
			if ctx.Err() == nil {
				// A terminal that was closed on the SAME ptyd incarnation is gone
				// for good (4004); anything else (ptyd detaching/restarting or
				// unclaimed readoption) is a link the page may retry without
				// auto-spawning a competing ptyd from EOF teardown.
				sameDaemonGone := false
				if s != nil {
					if noSpawn := s.ptydNoSpawnClient(); noSpawn != nil {
						_, gotPID, gerr := noSpawn.GetWithPIDContext(ctx, id)
						sameDaemonGone = ptyd.NotFound(gerr) && (stream.PID() <= 0 || gotPID <= 0 || gotPID == stream.PID())
						// Note: GetWithPIDContext returns gotPID==0 on RemoteError("terminal not found");
						// verify via PingWithin that the answering daemon is still stream.PID().
						if ptyd.NotFound(gerr) && stream.PID() > 0 {
							pingPID, perr := noSpawn.PingWithinContext(ctx, 500*time.Millisecond, time.Second)
							sameDaemonGone = perr == nil && pingPID == stream.PID()
						}
					}
				}
				if ctx.Err() == nil {
					var stopServer func() bool
					if s != nil && s.ctx != nil {
						stopServer = context.AfterFunc(s.ctx, func() { conn.CloseNow() })
					}
					if sameDaemonGone {
						conn.Close(closeTerminalGone, "terminal not found")
					} else {
						conn.Close(websocket.StatusGoingAway, "terminal closed")
					}
					if stopServer != nil {
						stopServer()
					}
				}
			}
			return
		}
		var msgType websocket.MessageType
		var payload []byte
		if ev != nil {
			msg := pageEvent(ev)
			if msg == nil {
				continue
			}
			payload, _ = json.Marshal(msg)
			msgType = websocket.MessageText
		} else {
			msgType = websocket.MessageBinary
			payload = data
		}
		if ctx.Err() != nil {
			return
		}
		if writeTimer == nil {
			writeTimer = time.AfterFunc(30*time.Second, func() { conn.CloseNow() })
		} else {
			writeTimer.Reset(30 * time.Second)
		}
		err = conn.Write(context.Background(), msgType, payload)
		if !writeTimer.Stop() || err != nil {
			return
		}
	}
}

type pageExitEvent struct {
	Type string `json:"type"`
	Code int    `json:"code"`
}

type pageOutputEndEvent struct {
	Type string `json:"type"`
	End  *int64 `json:"end"`
}

type pageOutputErrorEvent struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

type pageTitleEvent struct {
	Type  string `json:"type"`
	Title string `json:"title"`
}

type pageSnapshotEvent struct {
	Type               string            `json:"type"`
	StreamEpoch        string            `json:"streamEpoch,omitempty"`
	Modes              map[string]bool   `json:"modes"`
	Cols               int               `json:"cols"`
	Rows               int               `json:"rows"`
	Sizes              []ptyd.Geometry   `json:"sizes"`
	Offset             int64             `json:"offset"`
	End                *int64            `json:"end"`
	Prefix             int               `json:"prefix"`
	Resume             bool              `json:"resume"`
	Blocks             []ptyd.Block      `json:"blocks"`
	Viewer             *ptyd.ViewerReady `json:"viewer"`
	OutputEndSupported bool              `json:"outputEndSupported"`
	DisplaySupported   bool              `json:"displaySupported,omitempty"`
}

type pageResizeEvent struct {
	Type string `json:"type"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

type pageViewerStartedEvent struct {
	Type string    `json:"type"`
	At   time.Time `json:"at"`
}

type pageViewerRequestEvent struct {
	Type   string            `json:"type"`
	Viewer *ptyd.ViewerReady `json:"viewer"`
}

type pageGapEvent struct {
	Type    string `json:"type"`
	Dropped int64  `json:"dropped"`
}

type pageBlockEvent struct {
	Type  string      `json:"type"`
	Block *ptyd.Block `json:"block"`
}

type pageAgentReleasedEvent struct {
	Type    string   `json:"type"`
	Run     string   `json:"run,omitempty"`
	Title   string   `json:"title,omitempty"`
	Pinned  bool     `json:"pinned"`
	Command []string `json:"command,omitempty"`
}

type pageAgentAttachedEvent struct {
	Type   string          `json:"type"`
	Run    string          `json:"run,omitempty"`
	Agent  json.RawMessage `json:"agent,omitempty"`
	Title  string          `json:"title,omitempty"`
	Pinned bool            `json:"pinned"`
}

// pageEvent is the page's form of a ptyd stream event; nil for events the
// page does not get.
func pageEvent(ev *ptyd.Event) any {
	switch ev.Type {
	case "agent-attached":
		pinned := ev.Pinned != nil && *ev.Pinned
		return pageAgentAttachedEvent{Type: "agent-attached", Run: ev.Run, Agent: ev.Agent, Title: ev.Title, Pinned: pinned}
	case "agent-released":
		pinned := ev.Pinned != nil && *ev.Pinned
		return pageAgentReleasedEvent{Type: "agent-released", Run: ev.Run, Title: ev.Title, Pinned: pinned, Command: ev.Command}
	case "exit":
		code := 0
		if ev.Code != nil {
			code = *ev.Code
		}
		return pageExitEvent{Type: "exit", Code: code}
	case "output-end":
		return pageOutputEndEvent{Type: "output-end", End: ev.End}
	case "output-error":
		return pageOutputErrorEvent{Type: "output-error", Reason: ev.Reason}
	case "title":
		return pageTitleEvent{Type: "title", Title: ev.Title}
	case "snapshot":
		blocks := ev.Blocks
		if blocks == nil {
			blocks = []ptyd.Block{}
		}
		return pageSnapshotEvent{
			Type:               "snapshot",
			StreamEpoch:        ev.StreamEpoch,
			Modes:              ev.Modes,
			Cols:               ev.Cols,
			Rows:               ev.Rows,
			Sizes:              ev.Sizes,
			Offset:             ev.Offset,
			End:                ev.End,
			Prefix:             ev.Prefix,
			Resume:             ev.Resume,
			Blocks:             blocks,
			Viewer:             ev.Viewer,
			OutputEndSupported: ev.OutputEndSupported,
			DisplaySupported:   ev.DisplaySupported,
		}
	case "resize":
		return pageResizeEvent{Type: "resize", Cols: ev.Cols, Rows: ev.Rows}
	case "viewer-started":
		return pageViewerStartedEvent{Type: "viewer-started", At: ev.At}
	case "viewer-request":
		return pageViewerRequestEvent{Type: "viewer-request", Viewer: ev.Viewer}
	case "gap":
		return pageGapEvent{Type: "gap", Dropped: ev.Dropped}
	case "block": // v1.22 command blocks
		if ev.Block == nil {
			return nil
		}
		return pageBlockEvent{Type: "block", Block: ev.Block}
	}
	return nil
}

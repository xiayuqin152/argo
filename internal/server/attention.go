package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/usagestats"
	"loom/internal/workspace"
)

// agentLabel is the page's cliLabel name of a profile or engine; the table
// is the provider catalog (providers.AgentLabel, checked against
// web/js/util.js).
func agentLabel(name string) string { return providers.AgentLabel(name) }

// attentionQuestion carries the original question, rather than the abbreviated
// activity on an agent card. One run can have several members asking questions.
type attentionQuestion struct {
	Unread     bool     `json:"unread"`
	QuestionID string   `json:"questionID"`
	Run        string   `json:"run"`
	Terminal   string   `json:"terminal"`
	WS         string   `json:"ws"`
	Workspace  string   `json:"workspace"`
	Title      string   `json:"title"`
	Agent      string   `json:"agent"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Question   string   `json:"question"`
	Options    []string `json:"options"`
	// At is when it was asked (FT44-01: the panel says how long it waited).
	At time.Time `json:"at,omitzero"`
	// OptionNotes follows Options: the description under each option.
	OptionNotes []string `json:"optionNotes,omitempty"`
	// OptionPreviews follows Options: the multi-line preview for each option.
	OptionPreviews []string `json:"optionPreviews,omitempty"`
	// TerminalOnly is /reply's refusal for this question, when it has one:
	// the shell then offers no remote reply (BG1-21).
	TerminalOnly string `json:"terminalOnly,omitempty"`
	FollowUp     bool   `json:"followUp,omitempty"`
	// Tab is set for a browser ask-user (Kind "browser"): the shell opens
	// that tab instead of offering a reply (B-01).
	Tab string `json:"tab,omitempty"`
}

// truncateRunes caps a user-visible string at n characters.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// attentionAgent is one run's display state in the native snapshot. The Mac
// shell diffs these snapshots itself, so notifications do not depend on an
// open window. It carries the same state fields as an Agent card;
// BackgroundCommands is reserved for OR-029 and stays 0 until loomd records
// the count.
type attentionAgent struct {
	Run            string      `json:"run"`
	Terminal       string      `json:"terminal"`
	WS             string      `json:"ws"`
	Workspace      string      `json:"workspace"`
	Title          string      `json:"title"`
	Label          string      `json:"label"`
	Profile        string      `json:"profile"`
	State          state.State `json:"state"`
	Interrupted    bool        `json:"interrupted"`
	StateText      string      `json:"stateText"`
	StateStartedAt time.Time   `json:"stateStartedAt"`
	// A newly created decision record can first appear already waiting. The
	// notifier may announce it after its initial snapshot, using QuestionID.
	NotifyNewWaiting bool      `json:"notifyNewWaiting,omitempty"`
	ErrorAt          time.Time `json:"errorAt,omitzero"`
	Error            string    `json:"error,omitempty"`
	// BackgroundCommands is the number of background shell commands still
	// running when the run stopped (OR-029). Only done snapshots carry it.
	BackgroundCommands int `json:"backgroundCommands"`
	// Unread lets the shell rank 「做完未看」 like the page (D81: one
	// 「下一个等你处理的 Agent」 queue across hosts); 「卡住」 is StuckSince.
	Unread bool `json:"unread"`
	// Notify is the run's effective notification level (FT18-01): its own,
	// else its workspace's. The shell applies it to the two switches; absent
	// follows them.
	Notify string `json:"notify,omitempty"`
	// EndReason and EndText say why the launch ended (UD-02; the sentence the
	// page shows, FT74-01), absent while it runs. EndUnseen: it ended after
	// the user last looked at the run. The shell tells an unexpected end
	// (exit, signal:N, oom, ptyd_lost) from the user's own Esc or close.
	EndReason string `json:"endReason,omitempty"`
	ExitCode  *int   `json:"exitCode,omitempty"` // with endReason exit: 0 is a normal end (BG105-01)
	EndText   string `json:"endText,omitempty"`
	EndUnseen bool   `json:"endUnseen,omitempty"`
	// Asking is the question a done turn ended with, until the user looks
	// at the run or it works again (FT79-01).
	Asking string `json:"asking,omitempty"`
	// WakeAt is when a done turn agreed to continue by itself (FT99-02):
	// the shell sends no 「完成了」 for it. Absent once that time is 5 minutes
	// past (the card shows it as suspected stuck then).
	WakeAt time.Time `json:"wakeAt,omitzero"`
	// LastReply is what a completed turn's last reply says (FT74-02): the
	// second line of 「完成了」. Absent when the turn asks or agreed to wake.
	LastReply string `json:"lastReply,omitempty"`
	// Context and Created tell same-titled Agents of one workspace apart in
	// the shell's panel and notifications (FT67-02): the terminal's UI
	// context (its worktree) and the run manifest's creation time.
	// StuckSince is when a suspected stuck or looping run (疑似卡住 /
	// 原地打转) started; zero otherwise. The Mac's 「等 Agent 都空闲时提醒我」
	// does not wait for such a run (FT146-02).
	StuckSince time.Time `json:"stuckSince,omitzero"`
	Context    string    `json:"context,omitempty"`
	Created    time.Time `json:"created,omitzero"`
	// CacheExpiresAt is the prompt cache's expiry (statusLine
	// prompt_cache.expires_at, FT7-01), or the external Claude transcript
	// estimate. The panel orders same-priority waits by it (FT129-03).
	CacheExpiresAt time.Time `json:"cacheExpiresAt,omitzero"`
	// Only external Claude rows carry the input estimate and inferred TTL.
	CacheTokens     int `json:"cacheTokens,omitempty"`
	CacheTTLSeconds int `json:"cacheTTLSeconds,omitempty"`
	// BudgetAt is the identity (its announcement time) of the run's latest
	// budget notice; BudgetKind and BudgetText describe it. Present only
	// while the run works: the Mac posts one notice per identity, with
	// 继续观察 / 打开会话 / 打断 actions.
	BudgetAt   string `json:"budgetAt,omitempty"`
	BudgetKind string `json:"budgetKind,omitempty"`
	BudgetText string `json:"budgetText,omitempty"`
}

func (s *Server) attentionWSLookup(wsMap map[string]workspace.Workspace, wsID, ownNotify string) (name, notify string) {
	name, notify = wsID, ownNotify
	if wsID == "" {
		return name, notify
	}
	if wsMap != nil {
		if ws, ok := wsMap[wsID]; ok {
			name = ws.Name
			if notify == "" {
				notify = ws.Notify
			}
		}
		return name, notify
	}
	if s.WS != nil {
		if ws, err := s.WS.Get(wsID); err == nil {
			name = ws.Name
			if notify == "" {
				notify = ws.Notify
			}
		}
	}
	return name, notify
}

// Hand-started CLIs have a terminal identity, not a persisted Argo run.
// The presentation key matches the web overview. Every action must resolve
// this key back to its terminal; managed run APIs never receive it.
func (s *Server) manualAttention(info ptyd.Info) (attentionAgent, []attentionQuestion, bool) {
	return s.manualAttentionWithTitles(context.Background(), info, nil, nil)
}

func (s *Server) manualAttentionWith(info ptyd.Info, wsMap map[string]workspace.Workspace) (attentionAgent, []attentionQuestion, bool) {
	return s.manualAttentionWithTitles(context.Background(), info, wsMap, nil)
}

func (s *Server) manualAttentionWithTitles(ctx context.Context, info ptyd.Info, wsMap map[string]workspace.Workspace, runTitles *manualRunTitles) (attentionAgent, []attentionQuestion, bool) {
	u, native := s.unmanagedReadWithCache(ctx, info, s.terminalObservations.foreground(info, runTitles.foregroundReader()), unmanagedReadOpts{useBindingCache: true}, runTitles)
	if u == nil {
		return attentionAgent{}, nil, false
	}
	workspace, notify := s.attentionWSLookup(wsMap, info.WS, "")
	title := u.Title
	if info.Pinned || title == "" {
		title = info.Title
	}
	profile := u.Name
	if profile == "" {
		profile = u.Process
	}
	if profile == "" {
		profile = u.Engine
	}
	a := attentionAgent{Run: "unmanaged:" + info.ID, Terminal: info.ID, WS: info.WS, Workspace: workspace,
		Title: title, Label: agentLabel(profile), Profile: profile, State: state.State(u.State),
		StateText: u.StateText, StateStartedAt: u.StateAt, BackgroundCommands: u.BackgroundCommands,
		StuckSince: stuckSince(u.Stuck), Context: info.Context, Created: info.Created,
		Notify: notify, Unread: u.Unread}
	if u.Continue != nil {
		a.WakeAt = u.Continue.WakeAt
	}
	if a.State == "" {
		a.State = "unknown"
	}
	if a.State == state.Done && native != nil && native.Snap != nil && len(native.Snap.Agents) > 0 {
		lead := native.Snap.Agents[0]
		st := state.Of(*native.Snap, time.Time{}, time.Now())
		if st.State == state.Done && !st.Interrupted && endsAsking(lead) == "" && lead.Wakeup == nil {
			a.LastReply = doneReply(lead)
		}
	}
	if a.State != state.Waiting {
		return a, nil, true
	}
	q := attentionQuestion{Run: a.Run, Terminal: a.Terminal, WS: a.WS, Workspace: workspace, Title: title,
		At:   u.StateAt,
		Kind: "question", Question: "问题内容见终端", Options: []string{},
		TerminalOnly: "手动启动的 Agent，请在终端里回答"}
	questions := []attentionQuestion{}
	for i, id := range u.waitingCurrent {
		item := q
		item.QuestionID, item.Unread = id, slices.Contains(u.WaitingIDs, id)
		if i < len(u.waitingAsks) {
			ask := u.waitingAsks[i]
			item.Agent, item.Name = ask.Agent, ask.Name
			item.Kind, item.Question, item.Options, item.OptionNotes, item.OptionPreviews, item.At = ask.Kind, ask.Text, ask.Options, ask.OptionNotes, ask.OptionPreviews, ask.At
		} else if u.Ask != nil {
			item.Kind, item.Question, item.Options, item.OptionPreviews = u.Ask.Kind, u.Ask.Text, u.Ask.Options, u.Ask.OptionPreviews
		}
		questions = append(questions, item)
	}
	return a, questions, true
}

// A native call id stays stable as its PreToolUse hook gains the full native
// record. Events without a call id (notably permission notifications) use the
// exact persisted hook time. Text/options are not identity: two questions can
// be identical. Scope by launch and member so ids cannot cross sessions.
func questionIdentity(m model.Manifest, a model.Agent) string {
	if a.Ask == nil || a.Ask.ID == "" && a.Ask.At.IsZero() {
		return ""
	}
	at := ""
	if a.Ask.ID == "" {
		at = a.Ask.At.UTC().Format(time.RFC3339Nano)
	}
	parts := []string{m.ID, m.LaunchID, m.RootSessionID, a.ID, a.Ask.Kind, a.Ask.ID, at}
	if a.Ask.Async && len(a.Ask.Items) > 1 {
		// Keep reminders stable through task_complete; only a different
		// native question gets a new identity.
		_, index, _ := a.Ask.AsyncItem()
		parts = append(parts, fmt.Sprintf("async:%d", index))
	}
	identity, _ := json.Marshal(parts)
	sum := sha256.Sum256(identity)
	return hex.EncodeToString(sum[:])
}

// waitingAsks is what a waiting run offers the shell to answer. Without a
// structured question the one entry has no text: the state label is not a
// question, and the shell shows its own 「问题内容见终端」 instead of repeating
// 「等你回答」 under a 「等你回答」 title (review L2).
func waitingAsks(asks []askView) []askView {
	if len(asks) == 0 {
		return []askView{{Text: "", Options: []string{}}}
	}
	return asks
}

func stuckSince(s *stuckView) time.Time {
	if s == nil || !s.Suspected {
		return time.Time{}
	}
	return s.Since
}

// currentAskMember gives the member ID used by both the question list and
// /reply. Like state.Of, only consider questions in the lead's CLI.
func currentAskMember(a *model.Agent, reset time.Time) (string, bool) {
	if a.Ask == nil || a.OwnsRunner() || a.Status.Ended() || !a.Ask.At.After(reset) {
		return "", false
	}
	if a.ParentID == "" {
		return "", true
	}
	return a.ID, true
}

func currentAsks(asks []askView, snap model.Snapshot, reset time.Time) []askView {
	if len(asks) == 0 {
		return []askView{}
	}
	current := map[string]bool{}
	for i := range snap.Agents {
		if id, ok := currentAskMember(&snap.Agents[i], reset); ok {
			current[id] = true
		}
	}
	out := make([]askView, 0, len(asks))
	for _, ask := range asks {
		if current[ask.Agent] {
			out = append(out, ask)
		}
	}
	return out
}

func workflowStillRunning(w model.Workflow, leadStopped bool, reset time.Time) bool {
	if w.Status != model.WorkflowRunning || leadStopped {
		return false
	}
	if !reset.IsZero() {
		last := w.Started
		if w.Updated.After(last) {
			last = w.Updated
		}
		if !last.After(reset) {
			return false
		}
	}
	return true
}

func activeWorkflowSet(snap model.Snapshot, reset time.Time) map[string]bool {
	leadStopped := len(snap.Agents) > 0 && snap.Agents[0].Status == model.Stopped
	var active map[string]bool
	for _, w := range snap.Workflows {
		if workflowStillRunning(w, leadStopped, reset) {
			if active == nil {
				active = map[string]bool{}
			}
			active[w.ID] = true
		}
	}
	return active
}

func currentWorkflows(workflows []workflowView, snap model.Snapshot, reset time.Time) []workflowView {
	if len(workflows) == 0 {
		return workflows
	}
	hasRunning := false
	for i := range workflows {
		if workflows[i].Status == model.WorkflowRunning {
			hasRunning = true
			break
		}
	}
	if !hasRunning {
		return workflows
	}
	active := activeWorkflowSet(snap, reset)
	var out []workflowView
	for i := range workflows {
		if workflows[i].Status != model.WorkflowRunning || active[workflows[i].ID] {
			continue
		}
		if out == nil {
			out = slices.Clone(workflows)
		}
		out[i].Status = model.WorkflowStopped
	}
	if out != nil {
		return out
	}
	return workflows
}

func memberLastActivity(a model.Agent) time.Time {
	var last time.Time
	for _, ts := range []time.Time{a.StatusAt, a.Seen, a.ActivityAt, a.HookAt, a.Started} {
		if ts.After(last) {
			last = ts
		}
	}
	if a.Ask != nil && a.Ask.At.After(last) {
		last = a.Ask.At
	}
	return last
}

func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// reconcileMember aligns a native non-runner member's status with state.Of:
// Active/Waiting members settle to model.Stopped when the lead stopped, when
// they precede a user reset, or when an Active non-workflow member exceeded
// state.ChildTTL. Ended timestamps are deterministic so cached JSON responses
// stay stable.
func reconcileMember(snap model.Snapshot, a model.Agent, activeWfs map[string]bool, reset, now time.Time) (model.Agent, bool) {
	if a.ParentID == "" || a.OwnsRunner() || a.Status.Ended() {
		return a, false
	}
	leadStopped := len(snap.Agents) > 0 && snap.Agents[0].Status == model.Stopped
	askLive := a.Ask != nil && a.Ask.At.After(reset)
	last := memberLastActivity(a)
	preReset := !reset.IsZero() && !last.After(reset)
	inActiveWf := a.Workflow != "" && activeWfs[a.Workflow]
	expired := !now.IsZero() && a.Status == model.Active && !inActiveWf && !last.IsZero() && now.Sub(last) >= state.ChildTTL
	if (a.Status == model.Active || a.Status == model.Waiting) && (leadStopped || preReset || expired) {
		var endAt time.Time
		switch {
		case preReset:
			endAt = laterTime(reset, last)
		case leadStopped:
			leadAt := time.Time{}
			if len(snap.Agents) > 0 {
				leadAt = snap.Agents[0].StatusAt
			}
			endAt = laterTime(leadAt, last)
			if endAt.IsZero() {
				endAt = now
			}
		default:
			endAt = last.Add(state.ChildTTL)
		}
		a.Status = model.Stopped
		a.StatusAt = endAt
		a.Ask = nil
		a.Permission = nil
		a.Compacting = false
		a.CompactingAt = time.Time{}
		a.Open = nil
		return a, true
	}
	changed := false
	if a.Ask != nil && !askLive {
		a.Ask = nil
		changed = true
	}
	if a.Permission != nil && !a.Permission.At.After(reset) {
		a.Permission = nil
		changed = true
	}
	return a, changed
}

// currentMembers reconciles cached memberView Ask/Active/Waiting flags against
// the permission-cleared / reset-filtered / ChildTTL-settled snapshot without
// mutating cached slices.
func currentMembers(members []memberView, snap model.Snapshot, engine string, reset, now time.Time) []memberView {
	hasLive := false
	staleStuck := false
	for i := range members {
		if members[i].Ask || members[i].Status == model.Active || members[i].Status == model.Waiting {
			hasLive = true
		}
		if stuckBeforeReset(members[i].Stuck, reset) {
			staleStuck = true
		}
	}
	if !hasLive {
		if !staleStuck {
			return members
		}
		out := slices.Clone(members)
		for i := range out {
			if stuckBeforeReset(out[i].Stuck, reset) {
				out[i].Stuck = nil
			}
		}
		return out
	}
	idxByID := make(map[string]int, len(snap.Agents))
	for i := range snap.Agents {
		idxByID[snap.Agents[i].ID] = i
	}
	activeWfs := activeWorkflowSet(snap, reset)
	var assignIdx taskAssignIndex
	assignIdxReady := false
	var out []memberView
	for i := range members {
		if !members[i].Ask && members[i].Status != model.Active && members[i].Status != model.Waiting {
			continue
		}
		idx, ok := idxByID[members[i].ID]
		if !ok {
			if !members[i].Ask {
				continue
			}
			if out == nil {
				out = slices.Clone(members)
			}
			out[i].Ask = false
			continue
		}
		reconciled, changed := reconcileMember(snap, snap.Agents[idx], activeWfs, reset, now)
		wantAsk := reconciled.Ask != nil && !reconciled.Status.Ended()
		if !changed && members[i].Ask == wantAsk && members[i].Status == reconciled.Status {
			continue
		}
		if out == nil {
			out = slices.Clone(members)
		}
		if !assignIdxReady {
			assignIdx = newTaskAssignIndex(snap)
			assignIdxReady = true
		}
		m := &out[i]
		m.Ask = wantAsk
		m.Status, m.Started, m.Ended = reconciled.Status, reconciled.Started, ended(reconciled)
		m.Compacting = reconciled.Compacting
		m.CompactingAt = compactingTime(reconciled.Compacting, reconciled.CompactingAt)
		text, tone := memberNowWith(snap, reconciled, engine, now, &assignIdx)
		if m.Task != nil && m.Task.Report != nil && m.Task.Report.Summary != "" && reconciled.Status.Ended() {
			text = model.OneLine(m.Task.Report.Summary)
		}
		m.Now, m.Tone = text, tone
		m.Busy, m.Stuck = agentBusyStuck(reconciled, now)
		m.Said = saidLine(reconciled)
	}
	if out != nil {
		members = out
	}
	if !reset.IsZero() {
		for i := range members {
			if !stuckBeforeReset(members[i].Stuck, reset) {
				continue
			}
			if out == nil {
				out = slices.Clone(members)
				members = out
			}
			members[i].Stuck = nil
		}
	}
	if out != nil {
		return out
	}
	return members
}

// GET /api/attention is the native menu bar's snapshot. The existing unscoped
// /api/agents/events socket invalidates it, including changes outside the page's
// current workspace. A run whose first transcript read is still going is
// counted in loading instead of making the snapshot wait for a multi-gigabyte
// file. One unreadable run is reported in the error count and
// does not fail the snapshot: an Agent terminal may outlive its workspace
// (deleting a workspace leaves Agent terminals running), and a 404 here would
// stop the Mac notification channel. A whole-snapshot read failure still
// errors rather than reporting a false zero.
func (s *Server) attention(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, pid, unclaimed, err := s.PTY.ListWithPIDAndUnclaimedContext(ctx)
	if ctx.Err() != nil {
		return
	}
	if err == nil && unclaimed > 0 {
		err = ptyd.ErrUnavailable
	}
	if err != nil {
		fail(w, err)
		return
	}
	allTerms := latestAgentTerminals(list)
	alive := make(map[string]bool, len(list))
	for _, info := range list {
		alive[info.ID] = info.Alive
	}
	if unclaimed == 0 {
		s.remotes.keep(alive)
		s.terminalObservations.keep(alive)
		s.keepSubmitLocks(alive)
	}
	var upstream *usagestats.UpstreamBurst
	if s.UpstreamAttention != nil {
		upstream = s.UpstreamAttention()
	}
	var wsList []workspace.Workspace
	var haveWSList bool
	var wsMap map[string]workspace.Workspace
	var matcher externalWorkspaceMatcher
	if s.WS != nil {
		if list, err := s.WS.List(); err == nil {
			wsList = list
			haveWSList = true
			wsMap = make(map[string]workspace.Workspace, len(wsList))
			for _, ws := range wsList {
				wsMap[ws.ID] = ws
			}
			matcher = newExternalWorkspaceMatcherFromList(wsList)
		}
	}
	out := struct {
		Waiting []attentionQuestion `json:"waiting"`
		Errors  int                 `json:"errors"`
		Agents  []attentionAgent    `json:"agents"`
		// Unreadable lists the runs whose record could not be read. They are
		// missing from Agents, so the shell must not treat that absence as a
		// deleted terminal (R2-1).
		Unreadable []string `json:"unreadable"`
		// Loading counts the runs whose first transcript read is still going:
		// they are in neither number yet, and the event stream the menu bar
		// already listens to delivers them when the read finishes.
		Loading int `json:"loading,omitempty"`
		// Scanning: serve has not yet looked for runs lost on another ptyd
		// (FT74-01). Like Loading, a missing run may not be deleted.
		Scanning bool `json:"scanning,omitempty"`
		// Races are same-task races still running or settled recently
		// (FT56-03); the shell posts one notice when one settles. Omitted
		// until the task records have been read once (BG137-01).
		Races *[]attentionRace `json:"races,omitempty"`
		// Upstream is one recent multi-session error burst, shared by web and
		// the native attention panel; it contains no native error text.
		Upstream *usagestats.UpstreamBurst `json:"upstream,omitempty"`
		// Working is what keeps a Mac with a local loomd awake (FT5-03,
		// BG34-01): working runs, done runs with background commands still
		// running, and busy background tasks, which have no PTY and so are
		// never in Agents. A task of a run changes that run's revision, so
		// the event stream already announces it.
		Working int `json:"working"`
		// Plain live terminals can enter or leave a CLI without an Argo run
		// event. The shell observes those transitions on its existing heartbeat.
		ObservingTerminals bool `json:"observingTerminals,omitempty"`
	}{Waiting: []attentionQuestion{}, Agents: []attentionAgent{}, Unreadable: []string{}, Races: s.attentionRacesWith(time.Now(), allTerms, wsList, wsMap), Upstream: upstream}
	unmanagedTerms := map[string]bool{}
	var runTitles manualRunTitles
	for _, info := range list {
		if !info.Alive || info.PID <= 0 || agentOf(info) != nil {
			continue
		}
		if info.External && info.WS == "" {
			info = matcher.resolve(info, "")
			if info.WS == "" {
				continue
			}
		}
		out.ObservingTerminals = true
		a, questions, ok := s.manualAttentionWithTitles(ctx, info, wsMap, &runTitles)
		if ctx.Err() != nil {
			return
		}
		if !ok {
			continue
		}
		unmanagedTerms[info.ID] = true
		out.Agents = append(out.Agents, a)
		if a.State == state.Working || a.BackgroundCommands > 0 {
			out.Working++
		}
		if a.State == state.Error {
			out.Errors++
		}
		out.Waiting = append(out.Waiting, questions...)
	}
	terms := make(map[string]ptyd.Info, len(allTerms))
	for run, info := range allTerms {
		if agentOf(info) == nil && endedAgentOf(info) != nil && (unmanagedTerms[info.ID] || s.releasedShellHasUnmanagedCLIWith(info, runTitles.foregroundReader())) {
			continue
		}
		if s.agents.ptyExitedContext(ctx, run, info) == errNoAgent {
			continue
		}
		terms[run] = info
	}
	wait := time.Now().Add(listLoadWait)
	for run, info := range terms {
		if !s.agents.ensureLoadedByContext(ctx, run, wait) {
			if ctx.Err() != nil {
				return
			}
			out.Loading++
			continue
		}
		v, _, err := s.agents.teamWithEvent(ctx, run, info.ID, &info, pid, false, nil)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errNoAgent) {
				continue
			}
			log.Printf("attention: run %s: %v", run, err)
			out.Errors++
			out.Unreadable = append(out.Unreadable, run)
			continue
		}
		if v.State == state.Error {
			out.Errors++
		}
		if v.State == state.Working || v.Background > 0 {
			out.Working++
		}
		wsID := info.WS
		if wsID == "" {
			wsID = v.WS
		}
		name, notify := s.attentionWSLookup(wsMap, wsID, v.Notify)
		// N-5: only a current error is worth sending; a recovered run can keep
		// its last 8 KB error otherwise. The shell only uses the first 300
		// characters of its first line.
		errorText := ""
		if v.State == state.Error {
			errorText = truncateRunes(v.Error, 300)
		}
		agent := attentionAgent{
			Run: run, Terminal: info.ID, WS: wsID, Workspace: name,
			Title: v.Title, Label: agentLabel(v.Profile), Profile: v.Profile,
			State: v.State, Interrupted: v.Interrupted, StateText: v.Text,
			StateStartedAt: v.StateStartedAt, ErrorAt: v.ErrorAt,
			Error:              errorText,
			BackgroundCommands: v.Background,
			Notify:             notify,
			EndReason:          v.EndReason, ExitCode: v.ExitCode, EndText: endText(v.EndReason, v.ExitCode, v.EndMemory), EndUnseen: v.endUnseen,
			Asking: v.EndsAsking, WakeAt: wakeAt(v), LastReply: completedReply(v),
			Context: info.Context, Created: v.Created,
			Unread:     v.Unread,
			StuckSince: stuckSince(v.Stuck),
		}
		if v.Usage.Cache != nil {
			agent.CacheExpiresAt = v.Usage.Cache.ExpiresAt
		}
		// A budget notice is actionable only while the Agent still works;
		// once the turn ends the Mac has nothing to interrupt and the card
		// keeps the history for the page.
		if v.State == state.Working && v.Budget != nil && v.Budget.Notice != nil {
			agent.BudgetAt = v.Budget.Notice.At.UTC().Format(time.RFC3339Nano)
			agent.BudgetKind = v.Budget.Notice.Kind
			agent.BudgetText = v.Budget.Notice.Text
		}
		out.Agents = append(out.Agents, agent)
		if v.State != state.Waiting {
			continue
		}
		for _, ask := range waitingAsks(v.Asks) {
			if ask.QuestionID == "" {
				ask.QuestionID = waitingQuestionIDs(v)[0]
				ask.Unread = v.Unread
			}
			if ask.Count > 1 {
				ask.Text = fmt.Sprintf("第 %d/%d 题：%s", ask.Index+1, ask.Count, ask.Text)
			}
			out.Waiting = append(out.Waiting, attentionQuestion{
				Unread:     ask.Unread,
				QuestionID: ask.QuestionID,
				Run:        run, Terminal: info.ID, WS: wsID, Workspace: name,
				Title: v.Title, Agent: ask.Agent, Name: ask.Name, Kind: ask.Kind,
				Question: ask.Text, Options: ask.Options, OptionNotes: ask.OptionNotes, OptionPreviews: ask.OptionPreviews, TerminalOnly: ask.TerminalOnly, FollowUp: ask.FollowUp, At: ask.At, Tab: ask.Tab,
			})
		}
	}
	// A run lost on another ptyd has no terminal here; it stays in the
	// snapshot while it is lost, so the shell sees how it ended (FT74-01).
	// Until this ptyd was scanned for them the snapshot is incomplete: a run
	// that went missing may be one of them, not a deleted one.
	out.Scanning = s.agents.polling() && !s.ends.scanned(pid)
	for run, ws := range s.ends.lostRuns() {
		if _, here := allTerms[run]; here {
			continue
		}
		if !s.agents.ensureLoadedByContext(ctx, run, wait) {
			if ctx.Err() != nil {
				return
			}
			out.Loading++
			continue
		}
		a, ok, err := s.lostAttentionWith(ctx, run, ws, wsMap)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// Not knowing is not deletion (BG105-03).
			log.Printf("attention: lost run %s: %v", run, err)
			out.Errors++
			out.Unreadable = append(out.Unreadable, run)
			continue
		}
		if ok {
			out.Agents = append(out.Agents, a)
		}
	}
	// FT149-02: Claude background jobs of every workspace (see backgroundWatch).
	for _, b := range s.bgWatch.snapshot() {
		a, q := backgroundAttention(b)
		out.Agents = append(out.Agents, a)
		if a.State == state.Error {
			out.Errors++
		}
		// A working job is local work too (FT5-03 Working, see above).
		if a.State == state.Working {
			out.Working++
		}
		if q != nil {
			out.Waiting = append(out.Waiting, *q)
		}
	}
	// External questions use the unmanaged notification path. Observation
	// belongs to page subscribers; reading attention does not scan /proc.
	externalAgents, externalQuestions, err := s.externalAttentionWith(wsList, haveWSList)
	if err != nil {
		fail(w, err)
		return
	}
	out.Agents = append(out.Agents, externalAgents...)
	out.Waiting = append(out.Waiting, externalQuestions...)
	debateAgents, debateQuestions := s.debateAttentionWith(wsMap)
	out.Agents = append(out.Agents, debateAgents...)
	out.Waiting = append(out.Waiting, debateQuestions...)
	// An unreadable task record is the task list's business; the count
	// keeps whatever could be read.
	tasks, _, err := s.tasks.list()
	if err != nil {
		log.Printf("attention: tasks: %v", err)
	}
	now := time.Now()
	for _, t := range tasks {
		if t.Busy(now) {
			out.Working++
		}
	}
	sort.Slice(out.Waiting, func(i, j int) bool {
		a, b := out.Waiting[i], out.Waiting[j]
		if a.WS != b.WS {
			return a.WS < b.WS
		}
		if a.Run != b.Run {
			return a.Run < b.Run
		}
		return a.Agent < b.Agent
	})
	sort.Strings(out.Unreadable)
	sort.Slice(out.Agents, func(i, j int) bool {
		a, b := out.Agents[i], out.Agents[j]
		if a.WS != b.WS {
			return a.WS < b.WS
		}
		return a.Run < b.Run
	})
	if ctx.Err() == nil {
		writeConditionalJSON(w, r, out)
	}
}

// lostAttention is a lost run's entry while it is still lost (its wrapper
// has not written an end of its own) and not dismissed in the restore bar;
// false otherwise. A record that cannot be read is an error, never a skip
// (BG105-03). It stays unseen until the user looks at it (POST …/seen,
// which the session library sends for the lost Agents it lists, BG105-02).
func (s *Server) lostAttention(run, wsID string) (attentionAgent, bool, error) {
	return s.lostAttentionWith(context.Background(), run, wsID, nil)
}

func (s *Server) lostAttentionWith(ctx context.Context, run, wsID string, wsMap map[string]workspace.Workspace) (attentionAgent, bool, error) {
	m, err := store.Manifest(run)
	if err != nil {
		return attentionAgent{}, false, err
	}
	rt, err := store.ReadLaunchRuntime(m)
	if err != nil {
		return attentionAgent{}, false, err
	}
	note, err := store.ReadEndNote(m)
	if err != nil {
		return attentionAgent{}, false, err
	}
	if reason, _ := rt.End(note); reason != model.EndPTYDLost || note.Dismissed {
		return attentionAgent{}, false, nil
	}
	v, _, err := s.agents.teamWithEvent(ctx, run, "", nil, 0, false, nil)
	if err != nil {
		return attentionAgent{}, false, err
	}
	name, notify := s.attentionWSLookup(wsMap, wsID, v.Notify)
	return attentionAgent{
		Run: run, WS: wsID, Workspace: name, Title: v.Title, Label: agentLabel(v.Profile), Profile: v.Profile,
		State: v.State, Interrupted: v.Interrupted, StateText: v.Text, StateStartedAt: v.StateStartedAt,
		Notify:    notify,
		EndReason: model.EndPTYDLost, EndText: endText(model.EndPTYDLost, nil, nil),
		EndUnseen: note.LostAt != nil && note.LostAt.After(v.seenAt),
	}, true, nil
}

// wakeAt is the card's agreed wakeup while it is still ahead (FT99-02).
func wakeAt(v teamView) time.Time {
	if v.Wakeup == nil || v.Wakeup.Overdue {
		return time.Time{}
	}
	return v.Wakeup.At
}

// completedReply is the reply 「完成了」 quotes (FT74-02).
func completedReply(v teamView) string {
	if v.State != state.Done || v.Interrupted || v.EndsAsking != "" || v.Wakeup != nil {
		return ""
	}
	return v.lastDone
}

// backgroundAttention projects one background job. Its run is a
// "background:" handle (["profile","id"]) and so is its terminal, which no
// visible pane has, so the shell's watching rule never hides it. A blocked
// job asks under kind "background": it is answered by attaching, never by a
// reply. Only blocked and failed notify (FT149-02); a finished or stopped job
// is an interrupted done, which notifies nothing.
func backgroundAttention(b backgroundSeen) (attentionAgent, *attentionQuestion) {
	handle, _ := json.Marshal([]string{b.Profile, b.Session.ID})
	run := "background:" + string(handle)
	title := b.Session.Name
	if title == "" {
		title = "后台会话 " + b.Session.ID
	}
	a := attentionAgent{
		Run: run, Terminal: run, WS: b.WS, Workspace: b.Workspace,
		Title: title, Label: b.Profile, Profile: b.Profile,
		StateStartedAt: b.At, Context: b.Context,
	}
	if b.Session.StartedAt > 0 {
		a.Created = time.UnixMilli(b.Session.StartedAt)
	}
	switch b.Session.State {
	case "working":
		a.State, a.StateText = state.Working, "后台运行中"
	case "blocked":
		a.State, a.StateText = state.Waiting, "后台会话等你回答"
		a.Unread = true
	case "failed":
		a.State, a.StateText, a.ErrorAt = state.Error, "后台会话出错", b.At
		a.Error = "后台会话已失败，接入或查看最近输出了解原因"
	default:
		a.State, a.Interrupted, a.StateText = state.Done, true, "后台会话已结束"
	}
	if a.State != state.Waiting {
		return a, nil
	}
	identity, _ := json.Marshal([]string{b.Profile, b.Session.ID, b.At.UTC().Format(time.RFC3339Nano)})
	sum := sha256.Sum256(identity)
	question := "等你回答，接入后台会话后回答"
	if b.Session.WaitingFor != "" {
		question = "等你回答（" + truncateRunes(b.Session.WaitingFor, 200) + "），接入后台会话后回答"
	}
	return a, &attentionQuestion{Unread: true,
		QuestionID: hex.EncodeToString(sum[:]), Run: run, Terminal: run, WS: b.WS, Workspace: b.Workspace,
		Title: title, Kind: "background", Question: question, Options: []string{},
	}
}

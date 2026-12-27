package server

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/install"
)

// Team orchestration borrowed from herdr-hybrid (docs/api.md v1.23): the
// role table, the CLI connectivity check, task cards in the team view and
// the read-only transcript of a background task.

type roleView struct {
	providers.Role
	Engine    string           `json:"engine"`  // configured or public-registry engine, else ""
	Command   string           `json:"command"` // "" when the CLI is unknown
	Available bool             `json:"available"`
	Profile   string           `json:"profile,omitempty"` // resolved local profile; cli stays as saved
	Problem   string           `json:"problem,omitempty"` // availability or wrapper/autonomy conflict
	Suggest   []roleSuggestion `json:"suggest"`           // installed candidates; never persisted
}

type roleSuggestion struct {
	CLI     string `json:"cli"`
	Engine  string `json:"engine"`
	Problem string `json:"problem,omitempty"` // must be resolved before adoption
}

type rolesView struct {
	Custom     bool       `json:"custom"` // false while the built-in defaults apply
	Roles      []roleView `json:"roles"`
	Autonomies []string   `json:"autonomies"`
	Backup     string     `json:"backup,omitempty"` // DELETE: where the replaced table went (BG106-01)
	// Isolation is "" when this host runs each task in its own systemd
	// scope (D75), else why it cannot: restricted tasks are then told apart
	// from the user only while they stay in their process tree.
	Isolation string `json:"isolation"`
}

func rolesResponse(roles []providers.Role, custom bool) (rolesView, error) {
	v := rolesView{Custom: custom, Roles: make([]roleView, 0, len(roles)), Autonomies: []string{providers.AutonomyFull, providers.AutonomyShell, providers.AutonomyWorkspace, providers.AutonomyReadonly}, Isolation: providers.ScopeUnavailable()}
	catalog, err := providers.Catalog()
	if err != nil {
		return v, err
	}
	for _, r := range roles {
		rv := roleView{Role: r, Engine: providers.AgentEngine(r.CLI), Suggest: []roleSuggestion{}}
		// A GET must not wait for CLI detection: an unknown role CLI used to
		// trigger a full PATH/login-shell probe per role, turning this read
		// into a multi-second request. LookupProfile uses the same detected
		// catalog the profiles endpoint serves, and a newly installed CLI
		// appears on the next background refresh.
		if p, ok := providers.LookupProfile(r.CLI); ok {
			rv.Engine, rv.Command, rv.Available = p.Engine, p.Command, providers.Available(p)
			rv.Profile = p.Name
			if rv.Available {
				if err := providers.ValidateWrapperAutonomy(p, "", r.Autonomy, nil); err != nil {
					rv.Problem = err.Error()
				}
			} else {
				rv.Problem = "CLI 未安装：" + p.Name
			}
		} else {
			rv.Problem = "CLI 配置不存在或已移除：" + r.CLI
		}
		if !rv.Available {
			var same, other []roleSuggestion
			for _, p := range catalog {
				if !p.Available || p.Hidden || (p.Engine != "claude" && p.Engine != "codex") {
					continue
				}
				suggestion := roleSuggestion{CLI: p.Name, Engine: p.Engine}
				if err := providers.CheckTaskProfile(p.Profile, "", r.Autonomy); err != nil {
					suggestion.Problem = err.Error()
				}
				if p.Engine == rv.Engine {
					same = append(same, suggestion)
				} else {
					other = append(other, suggestion)
				}
			}
			rv.Suggest = append(rv.Suggest, same...)
			rv.Suggest = append(rv.Suggest, other...)
		}
		v.Roles = append(v.Roles, rv)
	}
	return v, nil
}

func writeRolesResponse(w http.ResponseWriter, roles []providers.Role, custom bool) {
	v, err := rolesResponse(roles, custom)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) getRoles(w http.ResponseWriter, r *http.Request) {
	// ?default=1 is the built-in table for a read-only preview (FT46-03);
	// nothing is changed.
	if r.URL.Query().Get("default") == "1" {
		writeRolesResponse(w, providers.DefaultRoles(), false)
		return
	}
	roles, custom, err := providers.LoadRoles()
	if err != nil {
		fail(w, err)
		return
	}
	writeRolesResponse(w, roles, custom)
}

// putRoles replaces the role table. Every role's CLI must be a known profile.
func (s *Server) putRoles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Roles []providers.Role `json:"roles"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Roles == nil {
		fail(w, invalid("缺少 roles"))
		return
	}
	if err := providers.ValidateRoles(body.Roles); err != nil {
		fail(w, invalid("%s", err.Error()))
		return
	}
	for _, role := range body.Roles {
		p, err := providers.TaskProfile(role.CLI)
		if err != nil {
			fail(w, invalid("角色 %s 的 CLI %q 不在 CLI 列表里", role.Name, role.CLI))
			return
		}
		if p.Engine != "claude" && p.Engine != "codex" {
			fail(w, invalid("角色 %s 的 CLI %s 不能运行后台任务（只支持 Claude 系与 Codex 系）", role.Name, p.Name))
			return
		}
		if err := providers.ValidateWrapperAutonomy(p, "", role.Autonomy, nil); err != nil {
			fail(w, invalid("角色 %s：%s", role.Name, err))
			return
		}
	}
	if err := providers.SaveRoles(body.Roles); err != nil {
		fail(w, err)
		return
	}
	writeRolesResponse(w, body.Roles, true)
}

// resetRoles goes back to the built-in role table; the replaced roles.json
// is kept as a backup beside it.
func (s *Server) resetRoles(w http.ResponseWriter, r *http.Request) {
	bak, err := providers.ResetRoles()
	if err != nil {
		fail(w, err)
		return
	}
	roles, custom, err := providers.LoadRoles()
	if err != nil {
		fail(w, err)
		return
	}
	v, err := rolesResponse(roles, custom)
	if err != nil {
		fail(w, err)
		return
	}
	v.Backup = bak
	writeJSON(w, http.StatusOK, v)
}

// pings allows one connectivity check per CLI at a time.
var pings sync.Map // profile name -> struct{}

// pingTimeout bounds one connectivity check. A CLI that is refused says so
// within seconds (PingCLI stops it at the second retry); what is left for the
// limit is a CLI or service that hangs.
var pingTimeout = 30 * time.Second

// pingCLI sends one "pong" prompt to a CLI. It spends quota, so only the
// user's click calls it; an Agent's call is write-global (argocli.JSONRoutes)
// and runs only after the user approves it.
func (s *Server) pingCLI(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CLI string `json:"cli"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	p, err := providers.TaskProfile(body.CLI)
	if err != nil {
		fail(w, invalid("没有名为 %q 的 CLI", body.CLI))
		return
	}
	if _, busy := pings.LoadOrStore(p.Name, struct{}{}); busy {
		writeError(w, http.StatusConflict, errors.New("这个 CLI 正在测连通"))
		return
	}
	defer pings.Delete(p.Name)
	ctx, cancel := context.WithTimeout(r.Context(), pingTimeout)
	defer cancel()
	res, err := providers.PingCLI(ctx, p.Name)
	if err != nil {
		fail(w, invalid("%s", model.OneLine(err.Error())))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type transcriptView struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Ended      bool   `json:"ended"`
	Text       string `json:"text"`
	Next       int64  `json:"next"`
	Generation int    `json:"generation"`
	// FT55-03: 「在新 Agent 里接着问」 is offered (Continue), or the task ended
	// without a session to continue from (NoContinue says so).
	Continue   bool   `json:"continue,omitempty"`
	NoContinue string `json:"noContinue,omitempty"`
}

// taskTranscript serves a background task's transcript from byte offset
// ?since= on, for the read-only transcript pane.
func (s *Server) taskTranscript(w http.ResponseWriter, r *http.Request) {
	var since int64
	generation := -1
	if v := r.URL.Query().Get("generation"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			fail(w, invalid("generation 无效"))
			return
		}
		generation = n
	}
	if v := r.URL.Query().Get("since"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			fail(w, invalid("since 无效"))
			return
		}
		since = n
	}
	ctx := r.Context()
	t, err := providers.RefreshTaskContext(ctx, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			fail(w, err)
			return
		}
		if strings.Contains(err.Error(), "invalid task id") {
			fail(w, invalid("任务 id 不合法"))
			return
		}
		writeError(w, http.StatusNotFound, errors.New("没有这个后台任务"))
		return
	}
	t, text, next, err := providers.TaskTranscriptSnapshotContext(ctx, t.ID, since, generation)
	if err != nil {
		fail(w, err)
		return
	}
	v := transcriptView{ID: t.ID, Status: t.Status, Ended: t.Ended(), Text: text, Next: next, Generation: t.Attempts}
	v.Continue, v.NoContinue = taskContinuable(t)
	if err := ctx.Err(); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// taskCard is a background task member's task: process state, role, the
// worker's report and the send/again chain (docs/api.md v1.23).
type taskCard struct {
	ID            string                   `json:"id"`
	TaskID        string                   `json:"taskID"`
	Run           string                   `json:"run,omitempty"` // the member's Agent run (terminal.agent.run)
	Created       time.Time                `json:"created,omitzero"`
	Outcome       string                   `json:"outcome"`
	Progress      string                   `json:"progress,omitempty"`
	Question      *providers.TaskMessage   `json:"question,omitempty"`
	Blockers      []string                 `json:"blockers,omitempty"`
	BlockedReason string                   `json:"blockedReason,omitempty"` // v1.33 dependency block
	After         []string                 `json:"after,omitempty"`         // registered prerequisite executions, in recorded order
	Unacked       int                      `json:"unacked"`
	ProtocolError string                   `json:"protocolError,omitempty"`
	Artifacts     []providers.TaskArtifact `json:"artifacts,omitempty"`
	State         string                   `json:"state"` // starting|running|done|failed|cancelled|crashed
	Role          string                   `json:"role,omitempty"`
	CLI           string                   `json:"cli"`
	SessionID     string                   `json:"sessionID,omitempty"` // native session, not the execution ID
	Profile       string                   `json:"profile,omitempty"`   // recorded profile name/id only
	Engine        string                   `json:"engine,omitempty"`
	Model         string                   `json:"model,omitempty"`
	Autonomy      string                   `json:"autonomy"`
	Workdir       string                   `json:"workdir"`
	Worktree      *taskWorktreeView        `json:"worktree,omitempty"`
	Race          *taskRaceView            `json:"race,omitempty"` // v1.36 same-task race member
	Error         string                   `json:"error,omitempty"`
	ErrorSummary  string                   `json:"errorSummary,omitempty"` // Error for people (apierr); "" when Error is one
	ErrorCode     string                   `json:"errorCode,omitempty"`
	Gateway       bool                     `json:"gateway"`
	Report        *providers.TaskReport    `json:"report"`
	// ChangedScopes answers report.changed one to one (FT84-01), only on
	// detail requests.
	ChangedScopes []pathScope `json:"changedScopes,omitempty"`
	ReportError   string      `json:"reportError,omitempty"`
	Prev          string      `json:"prev,omitempty"`  // continues this task (send)
	Again         string      `json:"again,omitempty"` // dispatched again from this task
	Next          []string    `json:"next"`            // tasks continuing this one
	Retries       []string    `json:"retries"`         // tasks dispatching this one again
	ExitCode      *int        `json:"exitCode,omitempty"`
	ReportFile    string      `json:"reportFile,omitempty"` // UT-08, absolute
	// task_admission: why a queued task waits, and its automatic continuation.
	QueueMessage string `json:"queueMessage,omitempty"`
	AutoLimit    int    `json:"autoLimit,omitempty"`
	AutoRound    int    `json:"autoRound,omitempty"`
	AutoPending  bool   `json:"autoPending,omitempty"`
	AutoNext     string `json:"autoNext,omitempty"`
	AutoError    string `json:"autoError,omitempty"`
	// Round is this execution's place in its family (1 = the first start)
	// among the team's members, Rounds how many the family has, and Latest
	// the family's newest execution (UT-03: the team shows one line per
	// family).
	Round  int    `json:"round"`
	Rounds int    `json:"rounds"`
	Latest string `json:"latest"`
	// D75: why the task's CLI runs without its own systemd scope.
	ScopeError string `json:"scopeError,omitempty"`
	// FT29-01: Argo's own check (state none when the task has none) and
	// where its command came from (task, repo or role).
	Check       providers.RaceCheckView `json:"check"`
	CheckSource string                  `json:"checkSource,omitempty"`
	// FT29-02: per report.verified entry, what this execution's process
	// says (ok, failed, missing, unknown), and how many ✓ it contradicts.
	Crosscheck     []crosscheckView `json:"crosscheck,omitempty"`
	VerifyMismatch int              `json:"verifyMismatch,omitempty"`
	// FT29-04: guard regressions in the task's changes (skipped tests, lint
	// suppressions, removed tests); Summary is "" when there are none.
	Guard *guardView `json:"guard,omitempty"`
	// Mutation is the latest check with the fix taken out (FT29-05);
	// MutationOff is why 「变异验证」 cannot run now ("" when it can).
	Mutation    *providers.TaskMutation `json:"mutation,omitempty"`
	MutationOff string                  `json:"mutationOff,omitempty"`
}

type guardView struct {
	Summary string               `json:"summary"`
	Hits    []providers.GuardHit `json:"hits"`
	More    int                  `json:"more,omitempty"`
	Error   string               `json:"error,omitempty"`
}

type crosscheckView struct {
	Found    string `json:"found"`
	ExitCode *int   `json:"exitCode,omitempty"`
}

// taskRaceView groups a member card under its same-task race (v1.36).
type taskRaceView struct {
	ID     string `json:"id"`
	Member string `json:"member"`
}

// taskWorktreeView tells the member card which repo/base/branch to compare
// (v1.33). The review itself is the existing VS Code branch comparison.
type taskWorktreeView struct {
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	Base       string `json:"base"`
	BaseCommit string `json:"baseCommit"`
	Path       string `json:"path"`
	// Source is read on demand for member detail, never for the team roster.
	Source *providers.TaskDiffSource `json:"source,omitempty"`
	// Adopted worktrees (--adopt-worktree) leave BaseCommit empty: their
	// changes are compared from the merge-base of Base and Branch.
	Adopted bool `json:"adopted,omitempty"`
	// Distance from the base's current local tip (FT30-03); omitted when the
	// task works on its base itself or its worktree was removed.
	Distance *taskDistance `json:"distance,omitempty"`
}

// taskDistance is gitx.Distance, or why it could not be read.
type taskDistance struct {
	gitx.Distance
	Error string `json:"error,omitempty"`
}

// taskWorktreeOf is the view of a task's worktree, nil without one.
func taskWorktreeOf(ctx context.Context, distances *gitx.BaseDistances, w *providers.TaskWorktree) *taskWorktreeView {
	if w == nil {
		return nil
	}
	v := &taskWorktreeView{Repo: w.Repo, Branch: w.Branch, Base: w.Base, BaseCommit: w.BaseCommit, Path: w.Path, Adopted: w.Adopted}
	if w.Adopted {
		v.BaseCommit = "" // compared from the live merge-base (UT-04)
	}
	if w.Base != "" && w.Base != w.Branch && w.RemovedAt == nil {
		d, err := distances.Compare(ctx, w.Repo, w.Base, w.Branch)
		v.Distance = &taskDistance{Distance: d}
		if err != nil {
			v.Distance = &taskDistance{Error: err.Error()}
		}
	}
	return v
}

// taskCards reads the task of every background task member of a snapshot.
func taskCards(snap model.Snapshot) map[string]*taskCard {
	return taskCardsWithMetadata(snap, nil)
}

// taskCardsWithMetadata reuses only the matching Loader snapshot's locked
// reads. An absent record stays absent for that snapshot; nil metadata is
// reserved for unpaired snapshots that need the ordinary disk read.
func taskCardsWithMetadata(snap model.Snapshot, metadata map[string]providers.TaskMeta) map[string]*taskCard {
	cards := map[string]*taskCard{}
	var distances gitx.BaseDistances
	var auto providers.AutoStateLookup
	// Paired metadata covers the full roster, including pruned executions.
	// Round numbers/latest must keep that identity when only a window is shown.
	familyMetadata := metadata
	if familyMetadata == nil {
		familyMetadata = map[string]providers.TaskMeta{}
	} else {
		auto.Snapshot = maps.Values(metadata)
	}
	for _, a := range snap.Agents {
		id, ok := strings.CutPrefix(a.ID, "task:")
		if !ok {
			continue
		}
		t, ok := metadata[id]
		if !ok {
			if metadata != nil {
				continue
			}
			var err error
			t, err = providers.ReadTaskReadOnly(id)
			if err != nil {
				continue
			}
			familyMetadata[id] = t
		}
		cards[id] = &taskCard{
			ID: t.ID, TaskID: providers.FamilyID(t), Run: t.Run, Created: t.Created, Outcome: t.Outcome, State: t.Status, Role: t.Role, CLI: t.CLI, SessionID: t.SessionID, Profile: t.Profile, Engine: t.Engine, Model: t.Model, Autonomy: t.Autonomy, Workdir: t.Workdir,
			Error: model.Clean(t.Error), ErrorSummary: t.ErrorSummary, ErrorCode: t.ErrorCode, Gateway: t.Gateway, Report: t.Report, ReportError: t.ReportError, BlockedReason: model.Clean(t.BlockedReason), After: t.After,
			Prev: t.Prev, Again: t.Again, Next: []string{}, Retries: []string{}, ExitCode: t.ExitCode, ReportFile: providers.ReportPath(t),
			AutoLimit: t.AutoLimit, AutoRound: t.AutoRound, AutoNext: t.AutoNext, ScopeError: model.Clean(t.ScopeError),
		}
		pending, autoErr := auto.State(t)
		cards[id].AutoPending, cards[id].AutoError = pending, model.Clean(autoErr)
		if t.Status == providers.TaskQueued {
			cards[id].QueueMessage = model.Clean(t.QueueMessage)
		}
		cards[id].Worktree = taskWorktreeOf(context.Background(), &distances, t.Worktree)
		if t.Race != nil {
			cards[id].Race = &taskRaceView{ID: t.Race.ID, Member: t.Race.Member}
		}
		card := cards[id]
		card.Check = providers.TaskCheckView(t)
		if t.CheckSpec != nil && t.Race == nil {
			card.CheckSource = t.CheckSpec.Source
		}
		for _, x := range t.Crosscheck {
			card.Crosscheck = append(card.Crosscheck, crosscheckView{Found: x.Found, ExitCode: x.ExitCode})
		}
		card.VerifyMismatch = providers.CrosscheckMismatches(t.Report, t.Crosscheck)
		if g := t.Guard; g != nil && (len(g.Hits) > 0 || g.Error != "" || g.UnscannedTotal > 0) {
			card.Guard = &guardView{Summary: providers.GuardSummary(g), Hits: g.Hits, More: g.Total - len(g.Hits), Error: model.Clean(g.Error)}
		}
		card.Mutation, card.MutationOff = providers.MutationView(t), providers.MutationUnavailable(t)
		if c := t.Coordination; c != nil {
			card.ProtocolError = model.Clean(c.Error)
			if c.Progress != nil {
				card.Progress = model.Clean(c.Progress.Summary)
			}
			for i := range c.Messages {
				m := &c.Messages[i]
				if m.Seq > c.AckedThrough {
					card.Unacked++
				}
				if m.Source.Retry != t.Attempts {
					continue
				}
				if m.Kind == "question" && card.Question == nil {
					card.Question = m
				}
				if m.Kind == "blocked" {
					card.Blockers = append(card.Blockers, m.Blockers...)
				}
				card.Artifacts = append(card.Artifacts, m.Artifacts...)
			}
		}
	}
	if len(cards) == 0 {
		return cards
	}
	// Keep links through omitted rounds, but only sort IDs in visible families.
	families := make(map[string][]string, len(cards))
	for _, c := range cards {
		families[c.TaskID] = nil
	}
	for id, t := range familyMetadata {
		if p := cards[t.Prev]; p != nil {
			p.Next = append(p.Next, id)
		}
		if p := cards[t.Again]; p != nil {
			p.Retries = append(p.Retries, id)
		}
		family := providers.FamilyID(t)
		if rounds, ok := families[family]; ok {
			families[family] = append(rounds, id)
		}
	}
	for _, c := range cards {
		slices.Sort(c.Next)
		slices.Sort(c.Retries)
	}
	for _, rounds := range families {
		slices.SortFunc(rounds, func(a, b string) int {
			return providers.CompareTaskRounds(familyMetadata[a].Created, a, familyMetadata[b].Created, b)
		})
		for i, id := range rounds {
			if c := cards[id]; c != nil {
				c.Round, c.Rounds, c.Latest = i+1, len(rounds), rounds[len(rounds)-1]
			}
		}
	}
	return cards
}

// taskCardOf is the task card of member a, nil for other members.
func taskCardOf(cards map[string]*taskCard, a model.Agent) *taskCard {
	if id, ok := strings.CutPrefix(a.ID, "task:"); ok {
		return cards[id]
	}
	return nil
}

// getRunLeadPrompt is GET /api/agents/{run}/lead-prompt (FT150-02): the lead
// prompt a Leader started now would get (「发一份新版说明」) and the role
// table as it lists it (sent after a role change). Asked for on a click
// only: listing the table resolves each role's CLI, which GET /api/roles
// must not wait for.
func (s *Server) getRunLeadPrompt(w http.ResponseWriter, r *http.Request) {
	m, err := store.Manifest(r.PathValue("run"))
	if err != nil || !m.Leader {
		writeError(w, http.StatusNotFound, errors.New("没有这个主 Agent"))
		return
	}
	text, err := providers.LeadPromptFor(install.StablePath(s.Exe))
	if err != nil {
		fail(w, err)
		return
	}
	hash, _ := providers.LeadPromptHash()
	writeJSON(w, http.StatusOK, map[string]string{"text": text, "hash": hash, "roles": providers.LeadRolesText()})
}

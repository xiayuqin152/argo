package server

import (
	"loom/internal/nametags"

	"context"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	agentstate "loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/digest"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/schedule"
	"loom/internal/workspace"
)

// DigestInput collects one review window from the records Argo already has.
// It never calls a model, never reads prompt/output text for display and does
// not mutate any state. usage is filled by the caller that owns the usage
// service (cmd/loomd/wire.go).
func (s *Server) DigestInput(w digest.Window, filter string, now time.Time) (digest.Input, error) {
	in := digest.Input{Window: w, FilterWorkspace: filter, Agents: []digest.Agent{}, Tasks: []digest.Agent{}, Races: []digest.Race{}, Schedules: []digest.ScheduleRun{}}

	workspaces, err := s.WS.List()
	if err != nil {
		return in, err
	}
	projects, err := s.WS.Projects()
	if err != nil {
		return in, err
	}
	projectName := map[string]string{}
	for _, p := range projects {
		projectName[p.ID] = p.Name
	}
	seenRepo := map[string]bool{}
	for _, ws := range workspaces {
		name := ws.Name
		if p := projectName[ws.ProjectID]; p != "" {
			name = p + " / " + ws.Name
		}
		in.Workspaces = append(in.Workspaces, digest.Workspace{ID: ws.ID, Name: name})
		for _, r := range ws.Roots {
			if r.Kind == workspace.KindFolder || (filter != "" && ws.ID != filter) || seenRepo[r.Path] {
				continue
			}
			seenRepo[r.Path] = true
			// Repo is the repository's name, or its full path for a
			// repository outside a workspace layout.
			name := r.Repo
			if filepath.IsAbs(name) {
				name = filepath.Base(name)
			}
			if name == "" {
				name = r.Name
			}
			in.Repos = append(in.Repos, digest.RepoRoot{Path: r.Path, Name: name})
		}
	}
	workspaceOf := digestWorkspaceOf(workspaces)

	agents, warnings := s.digestAgents(w, now)
	in.Agents = append(in.Agents, agents...)
	in.Warnings = append(in.Warnings, warnings...)

	tasks, warnings := s.digestTasks(w, now, workspaceOf)
	in.Tasks = append(in.Tasks, tasks...)
	in.Warnings = append(in.Warnings, warnings...)

	races, warnings := s.digestRaces(w, workspaceOf)
	in.Races = append(in.Races, races...)
	in.Warnings = append(in.Warnings, warnings...)

	in.Local = digestLocal(in.Agents)

	reqs, warnings := digestRequirements()
	in.Requirements = reqs
	in.Warnings = append(in.Warnings, warnings...)

	if s.Sched != nil {
		in.Schedules = s.digestSchedules(w)
	}
	return in, nil
}

// digestWorkspaceOf maps a task or race path to the workspace whose root
// contains it, or "" when none does.
func digestWorkspaceOf(workspaces []workspace.Workspace) func(string) string {
	type root struct{ id, path string }
	roots := []root{}
	for _, ws := range workspaces {
		for _, r := range ws.Roots {
			// Agent and task cwds are resolved paths; a root saved through a
			// symlink matches in both spellings (US-02).
			for _, path := range paths.Spellings(r.Path) {
				roots = append(roots, root{id: ws.ID, path: path})
			}
		}
	}
	return func(path string) string {
		if path == "" {
			return ""
		}
		path = filepath.Clean(path)
		for _, r := range roots {
			rel, err := filepath.Rel(r.path, path)
			if err != nil {
				continue
			}
			if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
				return r.id
			}
		}
		return ""
	}
}

func (s *Server) digestAgents(w digest.Window, now time.Time) ([]digest.Agent, []string) {
	out := []digest.Agent{}
	warnings := []string{}
	manifests, broken, err := store.ListChecked()
	if err != nil {
		return out, []string{"读取 Agent 记录失败：" + err.Error()}
	}
	cwds := []string{}         // the working directory of each Agent in out
	for _, c := range broken { // the other runs still count
		warnings = append(warnings, c.Error())
	}
	for _, m := range manifests {
		if m.Demo {
			continue
		}
		var rt model.Runtime
		_ = store.Read(m.ID, "runtime.json", &rt)
		started := rt.Started
		if started.IsZero() {
			started = m.Created
		}
		var ended time.Time
		if rt.Exited != nil {
			ended = *rt.Exited
		}
		// Cheap pre-filter before parsing a transcript.
		if !ended.IsZero() && ended.Before(w.From) {
			continue
		}
		if !started.IsZero() && !started.Before(w.To) && ended.IsZero() {
			continue
		}
		v, err := s.agents.teamForDigest(m, now)
		if err != nil {
			continue
		}
		a := digest.Agent{
			ID: m.ID, Title: v.Title, CLI: v.CLI, Kind: digest.KindAgent,
			WorkspaceID: m.WorkspaceID, Leader: v.Leader,
			Started: v.Started, Ended: v.Ended,
			Engine: m.Profile.Engine, Session: m.RootSessionID,
			Place: s.digestPlace(m.WorkspaceID, m.CWD), Profile: m.Profile.Name,
			Dirs:   []string{m.CWD},
			Closed: rt.EndReason == model.EndUserClose,
		}
		if a.Started.IsZero() {
			a.Started = started
		}
		if a.Ended.IsZero() {
			a.Ended = ended
		}
		alive := v.State == agentstate.Done && providers.RunProcessAlive(m.ID)
		a.State = digestAgentState(v.State, v.Stuck != nil && v.Stuck.Suspected, alive, v.Unread)
		if v.Plan != nil {
			a.HasPlan, a.PlanDone, a.PlanTotal = true, v.Plan.Done, v.Plan.Total
		}
		if v.Revision != "" {
			files := len(v.Changes)
			a.Files = &files
		}
		a.Effects, a.EffectsCapped = digestEffects(v.Effects, w)
		out = append(out, a)
		cwds = append(cwds, m.CWD)
	}
	countAgentCommits(out, cwds, w, now)
	return out, warnings
}

// digestEffects is a run's FT4-03 effects for the review (FT4-05); Build
// keeps those inside the window. The run keeps only its latest
// teamEffectLimit, so a full list whose oldest one is inside the window may
// have dropped earlier ones of the window.
func digestEffects(list []effectView, w digest.Window) ([]digest.Effect, bool) {
	out := make([]digest.Effect, 0, len(list))
	for _, e := range list {
		out = append(out, digest.Effect{At: e.At, Kind: e.Kind, What: e.What, Command: e.Text, Failed: e.Failed, Member: e.Name})
	}
	capped := len(list) >= teamEffectLimit && !list[len(list)-1].At.Before(w.From)
	return out, capped
}

// digestRequirements reads every run's requirement ledger (v1.33) without
// syncing or changing it; Build keeps the items created or changed in the
// window. A completing task id becomes a link only when its record exists.
func digestRequirements() ([]digest.Requirement, []string) {
	out := []digest.Requirement{}
	manifests, err := store.List()
	if err != nil {
		return out, []string{"读取需求台账失败：" + err.Error()}
	}
	warnings := []string{}
	// WF-21: a resumed Lead session carries its ledger into the new run, so
	// one conversation (engine + native root session) is read from its
	// newest run only.
	newest := map[string]model.Manifest{}
	for _, m := range manifests {
		if m.RootSessionID == "" {
			continue
		}
		k := m.Profile.Engine + "\x00" + m.RootSessionID
		if cur, ok := newest[k]; !ok || m.Created.After(cur.Created) {
			newest[k] = m
		}
	}
	for _, m := range manifests {
		if m.Demo {
			continue
		}
		if m.RootSessionID != "" && newest[m.Profile.Engine+"\x00"+m.RootSessionID].ID != m.ID {
			continue
		}
		l, err := ledger.Load(m.ID)
		if err != nil {
			warnings = append(warnings, "需求台账 "+m.ID+" 读取失败："+err.Error())
			continue
		}
		for _, it := range l.Items {
			q := digest.Requirement{
				Run: m.ID, Lead: m.Title, ID: it.ID, WorkspaceID: m.WorkspaceID, Status: it.Status,
				Summary: it.Summary, Evidence: it.Evidence, Reason: it.Reason, SupersededBy: it.SupersededBy,
				Created: it.Created, Updated: it.Updated,
			}
			if it.Task != "" {
				if _, err := providers.ReadTask(it.Task); err == nil {
					q.Task = it.Task
				} else if q.Evidence == "" {
					q.Evidence = "任务 " + it.Task + "（记录已不存在）"
				}
			}
			out = append(out, q)
		}
	}
	return out, warnings
}

// Limits of the WF-22 commit count: one git call per Agent, a few at a time.
const (
	digestCommitTimeout  = 2 * time.Second
	digestCommitParallel = 8
)

// countAgentCommits fills Commits for each managed Agent (WF-22): the
// commits on HEAD of its working directory whose author is that
// repository's user.email and whose commit time falls in the part of the
// window the Agent was running. Only the number is read, never a message.
// A directory outside git, without user.email, or a git that fails or
// takes longer than digestCommitTimeout leaves Commits unknown ("—").
func countAgentCommits(agents []digest.Agent, cwds []string, w digest.Window, now time.Time) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, digestCommitParallel)
	for i := range agents {
		a := &agents[i]
		from, to := w.From, w.To
		if a.Started.After(from) {
			from = a.Started
		}
		end := a.Ended
		if end.IsZero() {
			end = now
		}
		if end.Before(to) {
			to = end
		}
		if cwds[i] == "" || !to.After(from) {
			continue
		}
		wg.Add(1)
		go func(dir string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if n, ok := commitsBetween(dir, from, to); ok {
				a.Commits = &n
			}
		}(cwds[i])
	}
	wg.Wait()
}

func commitsBetween(dir string, from, to time.Time) (int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), digestCommitTimeout)
	defer cancel()
	out, err := gitx.Run(ctx, dir, nil, "config", "--get", "user.email")
	email := strings.TrimSpace(string(out))
	if err != nil || email == "" {
		return 0, false
	}
	out, err = gitx.Run(ctx, dir, nil, "rev-list", "--count", "--fixed-strings", "--author=<"+email+">",
		"--since="+from.Format(time.RFC3339), "--until="+to.Format(time.RFC3339), "HEAD")
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	return n, err == nil
}

// digestLocal (FT148-03) is what the workspaces' Agent checkouts still hold
// locally: uncommitted files (untracked ones included) and commits on no
// remote, once per repository top level and workspace. Clean checkouts and
// directories outside git are left out; a git that fails or takes longer
// than digestCommitTimeout leaves that number unknown ("—").
func digestLocal(agents []digest.Agent) []digest.LocalRepo {
	type key struct{ ws, top string }
	var keys []key
	seen := map[key]bool{}
	for _, a := range agents {
		for _, dir := range a.Dirs[:min(1, len(a.Dirs))] { // an Agent's cwd
			ctx, cancel := context.WithTimeout(context.Background(), digestCommitTimeout)
			top, err := gitx.TopLevel(ctx, dir)
			cancel()
			if err != nil {
				continue
			}
			if k := (key{a.WorkspaceID, top}); !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	out := make([]*digest.LocalRepo, len(keys))
	var wg sync.WaitGroup
	sem := make(chan struct{}, digestCommitParallel)
	for i, k := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), digestCommitTimeout)
			defer cancel()
			r := digest.LocalRepo{WorkspaceID: k.ws, Path: k.top, Name: filepath.Base(k.top)}
			if st, err := gitx.Run(ctx, k.top, nil, "status", "--porcelain", "--untracked-files=all"); err == nil {
				n := 0
				for _, line := range strings.Split(string(st), "\n") {
					if strings.TrimSpace(line) != "" {
						n++
					}
				}
				r.Uncommitted = &n
			}
			if n, ok := gitx.Unpushed(ctx, k.top); ok {
				r.Unpushed = &n
			}
			clean := r.Uncommitted != nil && *r.Uncommitted == 0 && (r.Unpushed == nil || *r.Unpushed == 0)
			if !clean {
				out[i] = &r
			}
		}()
	}
	wg.Wait()
	list := []digest.LocalRepo{}
	for _, r := range out {
		if r != nil {
			list = append(list, *r)
		}
	}
	return list
}

// AgentTitle is a run's title as its card shows it; "" when the run cannot be
// read. The usage statistics name their per-Agent rows with it without
// inserting closed historical runs into s.agents.runs.
func (s *Server) AgentTitle(run string) string {
	if run == "" {
		return ""
	}
	if _, err := store.Manifest(run); err != nil {
		return ""
	}
	ref := forkRef{Run: run}
	s.agents.forkTitleFor(&ref, "")
	return ref.Title
}

// digestAgentState maps the live state. alive says the Agent's CLI still
// runs: a finished turn is then waiting for the user to read the result and
// give the next step (idle), not a finished Agent. unread (FT148-01) is the
// run's own 做完未读 mark: a live finished turn the user already read is 空闲
// (open), not 「等你看结果」.
func digestAgentState(v agentstate.State, stuck, alive, unread bool) string {
	switch v {
	case agentstate.Waiting:
		return digest.StateWaiting
	case agentstate.Error:
		return digest.StateError
	case agentstate.Working:
		if stuck {
			return digest.StateStuck
		}
		return digest.StateRunning
	case agentstate.Done:
		switch {
		case alive && unread:
			return digest.StateIdle
		case alive:
			return digest.StateOpen
		}
	}
	return digest.StateDone
}

func (s *Server) digestTasks(w digest.Window, now time.Time, workspaceOf func(string) string) ([]digest.Agent, []string) {
	out := []digest.Agent{}
	warnings := []string{}
	all, listErr := providers.ListTasksLenient()
	if listErr != nil {
		// One broken record must not hide every readable task from the
		// daily review; the warning carries the id and file path.
		warnings = append(warnings, "读取部分后台任务失败，已跳过损坏记录："+listErr.Error())
	}
	for _, t := range all {
		if t.Race != nil {
			continue // listed in the comparison
		}
		started := t.Created
		if t.Started != nil {
			started = *t.Started
		}
		var finished time.Time
		if t.Finished != nil {
			finished = *t.Finished
		}
		// Cheap window check before a possibly expensive reconcile.
		if !finished.IsZero() && finished.Before(w.From) {
			continue
		}
		if !started.Before(w.To) && finished.IsZero() {
			continue
		}
		if !t.Ended() {
			if fresh, err := providers.RefreshTask(t.ID); err == nil {
				t = fresh
				started = t.Created
				if t.Started != nil {
					started = *t.Started
				}
				finished = time.Time{}
				if t.Finished != nil {
					finished = *t.Finished
				}
				if !finished.IsZero() && finished.Before(w.From) {
					continue
				}
				if !started.Before(w.To) && finished.IsZero() {
					continue
				}
			} else {
				warnings = append(warnings, "后台任务 "+t.ID+" 状态读取失败："+err.Error())
			}
		}
		a := digest.Agent{
			ID: t.ID, Title: t.Name, CLI: t.CLI, Kind: digest.KindTask,
			Started: started, Ended: finished,
			WorkspaceID: workspaceOf(taskWorkspacePath(t)),
			State:       digestTaskState(t, now),
			Dirs:        taskDirs(t),
		}
		a.Place = s.digestPlace(a.WorkspaceID, t.Workdir)
		if a.Place == "" && t.Worktree != nil && t.Worktree.Path != "" {
			a.Place = filepath.Base(t.Worktree.Path) // a task worktree outside the workspace roots
		}
		if a.Title == "" {
			a.Title = t.ID
		}
		if t.Report != nil {
			files, commits := len(t.Report.Changed), len(t.Report.Commits)
			a.Files, a.Commits = &files, &commits
		}
		out = append(out, a)
	}
	return out, warnings
}

// digestPlace is the worktree dir runs in, named as the sidebar names it
// (the workspace root holding it; FT143-03 same-title suffixes).
func (s *Server) digestPlace(wsID, dir string) string {
	if s.WS == nil || wsID == "" || dir == "" {
		return ""
	}
	ws, err := s.WS.Get(wsID)
	if err != nil {
		return ""
	}
	return nametags.Place(ws.Paths(), dir)
}

// taskDirs is where a task ran: its workdir and its worktree, which may
// have been removed since (BG61-03).
func taskDirs(t providers.TaskMeta) []string {
	dirs := []string{t.Workdir}
	if t.Worktree != nil {
		dirs = append(dirs, t.Worktree.Path)
	}
	return dirs
}

func taskWorkspacePath(t providers.TaskMeta) string {
	if t.Worktree != nil && t.Worktree.Repo != "" {
		return t.Worktree.Repo
	}
	return t.Workdir
}

func digestTaskState(t providers.TaskMeta, now time.Time) string {
	switch t.Status {
	case providers.TaskFailed, providers.TaskCrashed:
		return digest.StateError
	case providers.TaskCancelled:
		return digest.StateCancelled
	}
	if t.Ended() {
		if t.Outcome == providers.OutcomeReportedDone && t.Error == "" {
			return digest.StateDone
		}
		return digest.StateError
	}
	if t.BlockedReason != "" {
		return digest.StateError
	}
	if lastTaskQuestion(t) {
		return digest.StateWaiting
	}
	if last := taskEvidenceAt(t); !last.IsZero() && now.Sub(last) > 30*time.Minute {
		return digest.StateStuck
	}
	return digest.StateRunning
}

func lastTaskQuestion(t providers.TaskMeta) bool {
	if t.Coordination == nil {
		return false
	}
	var kind string
	var at time.Time
	for _, m := range t.Coordination.Messages {
		if m.At.After(at) {
			kind, at = m.Kind, m.At
		}
	}
	if t.Coordination.Progress != nil && t.Coordination.Progress.At.After(at) {
		kind = t.Coordination.Progress.Kind
	}
	return kind == "question"
}

func taskEvidenceAt(t providers.TaskMeta) time.Time {
	last := t.Created
	if t.Started != nil {
		last = *t.Started
	}
	if t.Coordination != nil {
		if t.Coordination.Progress != nil && t.Coordination.Progress.At.After(last) {
			last = t.Coordination.Progress.At
		}
		for _, m := range t.Coordination.Messages {
			if m.At.After(last) {
				last = m.At
			}
		}
	}
	return last
}

func (s *Server) digestRaces(w digest.Window, workspaceOf func(string) string) ([]digest.Race, []string) {
	out := []digest.Race{}
	warnings := []string{}
	recs, err := providers.ListRaces()
	if err != nil {
		warnings = append(warnings, err.Error())
	}
	for _, rec := range recs {
		if !raceInWindow(rec, w) {
			continue
		}
		v, err := providers.RaceStatus(rec.ID)
		if err != nil {
			warnings = append(warnings, "同题比较 "+rec.ID+" 读取失败："+err.Error())
			continue
		}
		race := digest.Race{
			ID: rec.ID, WorkspaceID: workspaceOf(rec.Repo), Repo: rec.Repo, Base: rec.Base,
			Created: rec.Created, Winner: rec.Winner, Check: rec.Check, Settled: v.Settled,
			Members: []digest.RaceMember{},
		}
		check := map[string]bool{}
		for _, m := range v.Members {
			race.Members = append(race.Members, digest.RaceMember{
				Name: m.Name, CLI: m.CLI, State: m.State, Check: m.Check.State,
				DurationSec: m.DurationSec, Commits: m.Commits, Files: m.Total.Files, Winner: m.Winner,
			})
			if m.Check.State != "" {
				check[m.Check.State] = true
			}
		}
		for _, m := range rec.Members {
			if t, err := providers.ReadTask(m.Task); err == nil {
				race.Dirs = append(race.Dirs, taskDirs(t)...)
			}
		}
		race.CheckState = overallCheck(rec.Check, check)
		race.Reason = digestRaceReason(race)
		out = append(out, race)
	}
	return out, warnings
}

func raceInWindow(rec providers.RaceRecord, w digest.Window) bool {
	if !rec.Created.IsZero() && !rec.Created.Before(w.From) && rec.Created.Before(w.To) {
		return true
	}
	if rec.PickedAt != nil && !rec.PickedAt.Before(w.From) && rec.PickedAt.Before(w.To) {
		return true
	}
	for _, m := range rec.Members {
		t, err := providers.ReadTask(m.Task)
		if err != nil {
			continue
		}
		if t.Finished != nil && !t.Finished.Before(w.From) && t.Finished.Before(w.To) {
			return true
		}
		if t.Started != nil && !t.Started.Before(w.From) && t.Started.Before(w.To) {
			return true
		}
	}
	return false
}

func overallCheck(configured string, states map[string]bool) string {
	if configured == "" {
		return "none"
	}
	for _, s := range []string{"failed", "timeout", "error", "checking", "running", "waiting"} {
		if states[s] {
			if s == "checking" || s == "running" || s == "waiting" {
				return "running"
			}
			return s
		}
	}
	pass, skip := states["passed"], states["skipped"]
	switch {
	case pass && skip:
		return "partial"
	case pass:
		return "passed"
	case skip:
		return "skipped"
	}
	return "running"
}

func digestRaceReason(r digest.Race) string {
	check := ""
	switch r.CheckState {
	case "passed":
		check = "检查通过"
	case "failed":
		check = "检查失败"
	case "timeout":
		check = "检查超时"
	case "error":
		check = "检查出错"
	case "running":
		check = "检查中"
	case "skipped":
		check = "检查未运行"
	case "partial":
		check = "部分成员未运行检查"
	}
	if r.Winner != "" {
		if check != "" {
			return "胜者 " + r.Winner + "，" + check
		}
		return "胜者 " + r.Winner
	}
	if check != "" {
		return "尚未选定胜者，" + check
	}
	return "尚未选定胜者"
}

func (s *Server) digestSchedules(w digest.Window) []digest.ScheduleRun {
	if s.Sched == nil {
		return nil
	}
	snap := s.Sched.Snapshot()
	items := map[string]schedule.Item{}
	for _, item := range snap.Items {
		items[item.ID] = item.Item
	}
	out := []digest.ScheduleRun{}
	for _, run := range s.Sched.RunsBetween(w.From, w.To) {
		item := items[run.ItemID]
		name := item.Name
		if name == "" {
			name = "定时任务"
		}
		out = append(out, digest.ScheduleRun{
			ID: run.ID, ItemID: run.ItemID, WorkspaceID: item.WorkspaceID, Name: name,
			Mode: string(item.Mode), Status: string(run.Status), Trigger: run.Trigger, Plan: run.Plan,
			Started: run.Started, Finished: run.Finished,
		})
	}
	return out
}

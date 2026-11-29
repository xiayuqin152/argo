package providers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/paths"
)

// A team is a Lead's resume chain: the runs whose background tasks it shows
// and may answer. New resumes keep the team their trusted launcher recorded
// (TeamID); older resumes join one only when the session their launch
// resumed completely matches the one an earlier run was recorded on. A
// non-resume (including every fork) always begins a separate team, and no
// team crosses a workspace, engine or native home.

type teamScope struct{ workspace, engine, home string }
type teamSession struct {
	teamScope
	session, transcript string
}

// teamScoped checks the scope fields that must come from the manifest.
// Native home can also be established by its recorded transcript layout.
func teamScoped(m model.Manifest) bool {
	return m.WorkspaceID != "" && m.Profile.Engine != ""
}

// teamTranscriptHome recovers only a recorded native layout. It never
// consults the current user's HOME or CLI environment for historical runs.
func teamTranscriptHome(ctx context.Context, engine, transcript string) string {
	if !filepath.IsAbs(transcript) || !strings.HasSuffix(transcript, ".jsonl") || strings.HasPrefix(filepath.Base(transcript), ".") {
		return ""
	}
	path := filepath.Clean(transcript)
	if ctx.Err() != nil || paths.ValidatePath(path) != nil {
		return ""
	}
	if engine == "claude" {
		projects := filepath.Dir(filepath.Dir(path))
		if filepath.Base(projects) == "projects" {
			home, _ := paths.CanonicalContext(ctx, filepath.Dir(projects))
			return home
		}
	}
	if engine == "codex" {
		for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if ctx.Err() != nil {
				return ""
			}
			if filepath.Base(dir) == "sessions" {
				home, _ := paths.CanonicalContext(ctx, filepath.Dir(dir))
				return home
			}
			if strings.HasPrefix(filepath.Base(dir), ".") {
				break
			}
		}
	}
	return ""
}

// teamBindingReads counts the binding records team readings opened, so a
// test can tell one reading per refresh period from one per load.
var teamBindingReads atomic.Int64

// recordedTeamSession is the native session a scoped run was last recorded
// on: its binding, else its launch. ok is false when the binding cannot be
// read: unreadable evidence must not grant access. readErr retains that
// failure for display, along with any scope established by the manifest.
func recordedTeamSession(m model.Manifest) (teamSession, bool, error) {
	return recordedTeamSessionWithRead(context.Background(), m, store.Read)
}

func recordedTeamSessionWithRead(ctx context.Context, m model.Manifest, read func(string, string, any) error) (teamSession, bool, error) {
	var readErr error
	for _, path := range []string{m.NativeHome, m.Profile.NativeHome, m.Transcript, m.CWD} {
		if ctx.Err() != nil || paths.ValidatePath(filepath.Clean(path)) != nil {
			return teamSession{}, false, nil
		}
	}
	b := Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
	var observed Binding
	teamBindingReads.Add(1)
	err := read(m.ID, "binding.json", &observed)
	if err == nil {
		b = observed
	} else if !errors.Is(err, os.ErrNotExist) {
		readErr = err
	}
	home := firstNonEmpty(m.NativeHome, m.Profile.NativeHome)
	if home == "" {
		home = teamTranscriptHome(ctx, m.Profile.Engine, m.Transcript)
		if home == "" {
			home = teamTranscriptHome(ctx, m.Profile.Engine, b.Transcript)
		}
	}
	if !filepath.IsAbs(home) {
		return teamSession{}, false, readErr
	}
	home, err = paths.CanonicalContext(ctx, home)
	if err != nil {
		return teamSession{}, false, readErr
	}
	transcript, err := paths.CanonicalContext(ctx, b.Transcript)
	if err != nil {
		return teamSession{}, false, readErr
	}
	scope := teamScope{m.WorkspaceID, m.Profile.Engine, home}
	return teamSession{scope, b.SessionID, transcript}, readErr == nil, readErr
}

// resumedTeamSession is the session a historical resume (one without a
// TeamID) continued: the one its launcher recorded in the manifest. A /clear
// or Codex /new later moves the run's binding to another session, not the
// run to another team. Without a complete launch record, the recorded
// session stands in.
func resumedTeamSession(ctx context.Context, m model.Manifest, scope teamScope, recorded teamSession, known bool) (teamSession, bool) {
	if m.RootSessionID != "" && m.Transcript != "" {
		transcript, err := paths.CanonicalContext(ctx, m.Transcript)
		return teamSession{scope, m.RootSessionID, transcript}, err == nil
	}
	return recorded, known
}

// launchedTeamSession preserves a scoped run's original session after its
// binding moves. Only recorded paths establish this alias; the current
// process's native home and environment say nothing about an old launch.
func launchedTeamSession(ctx context.Context, m model.Manifest, scope teamScope) (teamSession, bool) {
	if m.RootSessionID == "" || strings.ContainsAny(m.RootSessionID, `/\*?[]`) {
		return teamSession{}, false
	}
	transcript := m.Transcript
	if transcript == "" && scope.engine == "claude" && filepath.IsAbs(m.CWD) {
		transcript = ClaudeTranscriptPath(scope.home, m.CWD, m.RootSessionID)
		// A same-ID file under another project is not evidence for this
		// launch. Without an explicit transcript, only its CWD fixes the layout.
		project := filepath.Join(scope.home, "projects", ClaudeProjectPath(m.CWD))
		parent, err := paths.CanonicalContext(ctx, filepath.Dir(transcript))
		canonicalProject, projectErr := paths.CanonicalContext(ctx, project)
		if err != nil || projectErr != nil || parent != canonicalProject {
			return teamSession{}, false
		}
	}
	if !filepath.IsAbs(transcript) {
		return teamSession{}, false
	}
	transcript, err := paths.CanonicalContext(ctx, transcript)
	if err != nil || teamTranscriptHome(ctx, scope.engine, transcript) != scope.home ||
		scope.engine == "claude" && filepath.Base(transcript) != m.RootSessionID+".jsonl" {
		return teamSession{}, false
	}
	return teamSession{scope, m.RootSessionID, transcript}, true
}

// Teams is one reading of every recorded run's team. Its maps are read-only.
type Teams struct {
	roots map[string]string          // run → its team's first run
	runs  map[string]map[string]bool // first run → the team's runs
	// The newest trusted predecessor of the manifest passed to readTeams,
	// matched before that manifest registers its own session identities.
	resumeSource model.Manifest
	// The queried run's own binding failed to read, or it explicitly names
	// a root with an unreadable binding in the same native scope.
	bindingUnreadable bool
}

// readTeams reads the team of every recorded run, and of m, which a caller
// may be about to record.
func readTeams(m model.Manifest) (*Teams, error) {
	listed, err := store.List()
	if err != nil {
		return nil, err
	}
	return teamsFrom(context.Background(), m, listed, recordedTeamSession)
}

// Both ordinary team reads and report search use this exact trust algorithm.
// The latter supplies its bounded reader and keeps missing evidence visible.
func teamsFrom(ctx context.Context, m model.Manifest, listed []model.Manifest, sessionOf func(model.Manifest) (teamSession, bool, error)) (*Teams, error) {
	byID := make(map[string]model.Manifest, len(listed)+1)
	for _, run := range listed {
		byID[run.ID] = run
	}
	byID[m.ID] = m
	runs := make([]model.Manifest, 0, len(byID))
	for _, run := range byID {
		runs = append(runs, run)
	}
	sort.Slice(runs, func(i, j int) bool {
		if runs[i].Created.Equal(runs[j].Created) {
			return runs[i].ID < runs[j].ID
		}
		return runs[i].Created.Before(runs[j].Created)
	})
	t := &Teams{roots: make(map[string]string, len(runs)), runs: map[string]map[string]bool{}}
	scopes := map[string]teamScope{}
	badBindings := map[string]teamScope{}
	previous := map[teamSession]string{}
	for _, run := range runs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root := run.ID
		if teamScoped(run) {
			identity, ok, readErr := sessionOf(run)
			scope := identity.teamScope
			if readErr != nil && scope.home != "" {
				badBindings[run.ID] = scope
				if run.ID == m.ID {
					t.bindingUnreadable = true
				}
			}
			if run.ID == m.ID && ok && run.Resume && run.TeamID != "" && run.TeamID != run.ID {
				if failed, exists := badBindings[run.TeamID]; exists && failed == scope {
					t.bindingUnreadable = true
				}
			}
			if ok {
				scopes[run.ID] = scope
			}
			known := ok && identity.session != "" && identity.transcript != ""
			if ok && run.Resume {
				resumed, complete := resumedTeamSession(ctx, run, scope, identity, known)
				prior := previous[resumed]
				if run.TeamID != "" {
					if t.roots[run.TeamID] == run.TeamID && scopes[run.TeamID] == scope {
						root = run.TeamID
					}
				} else if complete && prior != "" {
					root = t.roots[prior]
				}
				if run.ID == m.ID && complete && prior != "" && t.roots[prior] == root {
					t.resumeSource = byID[prior]
				}
			}
			if known {
				previous[identity] = run.ID
			}
			// A rejected claim to another team cannot grant a launch alias.
			if ok && (!run.Resume || run.TeamID == "" || root == run.TeamID) {
				if launched, complete := launchedTeamSession(ctx, run, scope); complete {
					previous[launched] = run.ID
				}
			}
		}
		t.roots[run.ID] = root
		if t.runs[root] == nil {
			t.runs[root] = map[string]bool{}
		}
		t.runs[root][run.ID] = true
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return t, nil
}

// of is the team of run; false when the reading predates it.
func (t *Teams) of(run string) (map[string]bool, bool) {
	root, ok := t.roots[run]
	return t.runs[root], ok
}

// teamRuns is m's team from the current records. Message authorization uses
// it, never a shared reading that may predate a change.
func teamRuns(m model.Manifest) (map[string]bool, error) {
	if !teamScoped(m) {
		return map[string]bool{m.ID: true}, nil
	}
	t, err := readTeams(m)
	if err != nil {
		return nil, err
	}
	runs, _ := t.of(m.ID)
	return runs, nil
}

// TeamRuns resolves a run filter from current trusted records. Old tasks
// whose run manifest no longer exists retain their exact-run scope. This
// authorization path never migrates manifests or publishes health state.
func TeamRuns(run string) (map[string]bool, error) {
	runs, _, err := TeamRunsWithDiagnostics(run)
	return runs, err
}

// TeamRunsWithDiagnostics also reports an unreadable scoped binding of the
// queried run, or manifest/binding of its explicitly recorded team root.
// This is display only:
// broken records never grant membership or access, and unrelated broken
// manifests are not reported.
func TeamRunsWithDiagnostics(run string) (map[string]bool, bool, error) {
	if run == "" {
		return map[string]bool{"": true}, false, nil
	}
	m, err := store.ManifestReadOnly(run)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{run: true}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !teamScoped(m) {
		return map[string]bool{m.ID: true}, false, nil
	}
	listed, broken, err := store.ListReadOnly()
	if err != nil {
		return nil, false, err
	}
	team, err := teamsFrom(context.Background(), m, listed, recordedTeamSession)
	if err != nil {
		return nil, false, err
	}
	runs, _ := team.of(m.ID)
	unreadable := team.bindingUnreadable
	if m.Resume && m.TeamID != "" && m.TeamID != m.ID {
		for _, record := range broken {
			if record.Run == m.TeamID {
				unreadable = true
			}
		}
	}
	return runs, unreadable, nil
}

// ResumeTeamID is persisted only by a trusted resume launcher.
func ResumeTeamID(m model.Manifest) (string, error) {
	team, _, err := ResolveResume(m)
	return team, err
}

// ResolveResume returns the team and newest run recorded on the launch
// session, using the same scoped binding and trusted launch aliases. An
// empty source ID means no predecessor was established; an empty title on
// an established source is an explicit clear, not a missing name.
// A fork may query its source session this way, but must not persist the
// returned team or inherit the source's role, title or ledger.
func ResolveResume(m model.Manifest) (string, model.Manifest, error) {
	if !teamScoped(m) {
		return m.ID, model.Manifest{}, nil
	}
	t, err := readTeams(m)
	if err != nil {
		return "", model.Manifest{}, err
	}
	return t.roots[m.ID], t.resumeSource, nil
}

// ResolveResumeFrom uses the same trust rules with an already-read manifest
// snapshot. Read-only callers supply store.ListReadOnly without migrations.
func ResolveResumeFrom(m model.Manifest, listed []model.Manifest) (string, model.Manifest, error) {
	if !teamScoped(m) {
		return m.ID, model.Manifest{}, nil
	}
	t, err := teamsFrom(context.Background(), m, listed, recordedTeamSession)
	if err != nil {
		return "", model.Manifest{}, err
	}
	return t.roots[m.ID], t.resumeSource, nil
}

// SharedTeams lets the loads of many runs share one reading of their teams
// instead of each load listing every run. A reading serves the loads of one
// refresh period (every, the period at which the owner reloads a run) and is
// read again once older, or when a run it predates is loaded. It is for
// display only: authorization reads the current records (teamRuns).
type SharedTeams struct {
	every func() time.Duration
	now   func() time.Time
	build func(model.Manifest) (*Teams, error)
	mu    sync.Mutex
	teams *Teams
	read  time.Time
}

func NewSharedTeams(every func() time.Duration) *SharedTeams {
	return &SharedTeams{every: every, now: time.Now, build: readTeams}
}

// Loader is a new Loader whose loads take their teams from s.
func (s *SharedTeams) Loader() *Loader {
	loader := &Loader{}
	loader.state.tasks.teams = s.runs
	return loader
}

func (s *SharedTeams) runs(m model.Manifest) (map[string]bool, error) {
	if !teamScoped(m) {
		return map[string]bool{m.ID: true}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.teams != nil && s.now().Sub(s.read) < s.every() {
		if runs, ok := s.teams.of(m.ID); ok {
			return runs, nil
		}
	}
	t, err := s.build(m)
	if err != nil {
		return nil, err
	}
	s.teams, s.read = t, s.now()
	runs, _ := t.of(m.ID)
	return runs, nil
}

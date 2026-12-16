package providers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

// RecordedTranscriptHome resolves a historical native layout using the
// caller's canonical path cache, never today's HOME or CLI environment.
func RecordedTranscriptHome(ctx context.Context, engine, transcript string, canonical func(string) (string, error)) string {
	if !filepath.IsAbs(transcript) || !strings.HasSuffix(transcript, ".jsonl") || strings.HasPrefix(filepath.Base(transcript), ".") {
		return ""
	}
	path, err := paths.CleanParentPath(ctx, transcript)
	if err != nil || paths.ValidatePath(path) != nil {
		return ""
	}
	if engine == "claude" {
		projects := filepath.Dir(filepath.Dir(path))
		if filepath.Base(projects) == "projects" {
			home, _ := canonical(filepath.Dir(projects))
			return home
		}
	}
	if engine == "codex" {
		for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if ctx.Err() != nil {
				return ""
			}
			if filepath.Base(dir) == "sessions" {
				home, _ := canonical(filepath.Dir(dir))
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
	return recordedTeamSessionWithRead(context.Background(), m, bindingReadForTeam)
}

func recordedTeamSessionWithRead(ctx context.Context, m model.Manifest, read func(string, string, any) error) (teamSession, bool, error) {
	return teamRecordedSession(ctx, m, read, func(path string) (string, error) {
		clean, err := paths.CleanParentPath(ctx, path)
		if err != nil {
			return "", err
		}
		return paths.CanonicalContext(ctx, clean)
	})
}

func teamRecordedSession(ctx context.Context, m model.Manifest, read func(string, string, any) error, canonical func(string) (string, error)) (teamSession, bool, error) {
	var readErr error
	for _, path := range []string{m.NativeHome, m.Profile.NativeHome, m.Transcript, m.CWD} {
		if ctx.Err() != nil || paths.ValidatePath(path) != nil {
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
		home = RecordedTranscriptHome(ctx, m.Profile.Engine, m.Transcript, canonical)
		if home == "" {
			home = RecordedTranscriptHome(ctx, m.Profile.Engine, b.Transcript, canonical)
		}
	}
	if !filepath.IsAbs(home) {
		return teamSession{}, false, readErr
	}
	home, err = canonical(home)
	if err != nil {
		return teamSession{}, false, readErr
	}
	transcript, err := canonical(b.Transcript)
	if err != nil {
		return teamSession{}, false, readErr
	}
	scope := teamScope{m.WorkspaceID, m.Profile.Engine, home}
	return teamSession{scope, b.SessionID, transcript}, readErr == nil, readErr
}

// teamResumedSession is the session a historical resume (one without a
// TeamID) continued: the one its launcher recorded in the manifest. A /clear
// or Codex /new later moves the run's binding to another session, not the
// run to another team. Without a complete launch record, the recorded
// session stands in.
func teamResumedSession(ctx context.Context, m model.Manifest, scope teamScope, recorded teamSession, known bool, canonical func(string) (string, error)) (teamSession, bool) {
	if m.RootSessionID != "" && m.Transcript != "" {
		transcript, err := canonical(m.Transcript)
		return teamSession{scope, m.RootSessionID, transcript}, err == nil
	}
	return recorded, known
}

// ClaudeLaunchTranscripts limits an ID-only launch to its own project.
// Claude can encode the saved cwd or the directory returned by getcwd.
func ClaudeLaunchTranscripts(ctx context.Context, home, cwd, id string) []string {
	if !filepath.IsAbs(cwd) {
		return nil
	}
	cwd, err := paths.CleanParentPath(ctx, cwd)
	if err != nil {
		return nil
	}
	files := paths.Spellings(cwd)
	for i, dir := range files {
		files[i] = filepath.Join(home, "projects", ClaudeProjectPath(dir), id+".jsonl")
	}
	return files
}

// teamLaunchedSession preserves a scoped run's original session after its
// binding moves. Only recorded paths establish this alias; the current
// process's native home and environment say nothing about an old launch.
func teamLaunchedSession(ctx context.Context, m model.Manifest, scope teamScope, canonical func(string) (string, error)) (teamSession, bool) {
	if m.RootSessionID == "" || strings.ContainsAny(m.RootSessionID, `/\*?[]`) {
		return teamSession{}, false
	}
	transcript := m.Transcript
	if transcript == "" && scope.engine == "claude" {
		for _, file := range ClaudeLaunchTranscripts(ctx, scope.home, m.CWD, m.RootSessionID) {
			transcript = file
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				break
			}
		}
	}
	if !filepath.IsAbs(transcript) {
		return teamSession{}, false
	}
	transcript, err := canonical(transcript)
	if err != nil || RecordedTranscriptHome(ctx, scope.engine, transcript, canonical) != scope.home ||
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
	// Per-run binding/root-binding unreadability across all runs in teamsFrom.
	bindingUnreadableRuns map[string]bool
}

var sharedCanonicalParentCache struct {
	mu      sync.Mutex
	resetAt time.Time
	entries map[string]string
}

func cachedCanonicalParent(ctx context.Context, parent string) (string, bool, error) {
	now := time.Now()
	sharedCanonicalParentCache.mu.Lock()
	if sharedCanonicalParentCache.entries != nil && now.Sub(sharedCanonicalParentCache.resetAt) < 5*time.Second {
		if real, ok := sharedCanonicalParentCache.entries[parent]; ok {
			sharedCanonicalParentCache.mu.Unlock()
			return real, true, nil
		}
	}
	sharedCanonicalParentCache.mu.Unlock()

	realParent, err := paths.CanonicalContext(ctx, parent)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, err
		}
		return "", false, nil
	}
	sharedCanonicalParentCache.mu.Lock()
	if sharedCanonicalParentCache.entries == nil || now.Sub(sharedCanonicalParentCache.resetAt) >= 5*time.Second || len(sharedCanonicalParentCache.entries) >= 4096 {
		sharedCanonicalParentCache.entries = map[string]string{}
		sharedCanonicalParentCache.resetAt = now
	}
	sharedCanonicalParentCache.entries[parent] = realParent
	sharedCanonicalParentCache.mu.Unlock()
	return realParent, true, nil
}

// readTeams reads the team of every recorded run, and of m, which a caller
// may be about to record.
func readTeams(m model.Manifest) (*Teams, error) {
	listed, err := store.List()
	if err != nil {
		return nil, err
	}
	return teamsFrom(context.Background(), m, listed, nil)
}

// Both ordinary team reads and report search use this exact trust algorithm.
// The latter supplies its bounded reader and keeps missing evidence visible.
func teamsFrom(ctx context.Context, m model.Manifest, listed []model.Manifest, sessionOf func(model.Manifest) (teamSession, bool, error)) (*Teams, error) {
	byID := make(map[string]model.Manifest, len(listed)+1)
	for _, run := range listed {
		byID[run.ID] = run
	}
	if m.ID != "" {
		byID[m.ID] = m
	}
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
	canonical := map[string]string{}
	canonicalize := func(path string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if path == "" {
			return paths.CanonicalContext(ctx, path)
		}
		if c, ok := canonical[path]; ok {
			return c, nil
		}
		clean, err := paths.CleanParentPath(ctx, path)
		if err != nil {
			return "", err
		}
		if c, ok := canonical[clean]; ok {
			canonical[path] = c
			return c, nil
		}
		if filepath.IsAbs(clean) && paths.ValidatePath(clean) == nil {
			parent := filepath.Dir(clean)
			base := filepath.Base(clean)
			if parent != clean && base != "" && base != "." && base != ".." {
				realParent, ok := canonical[parent]
				if !ok {
					var err error
					realParent, ok, err = cachedCanonicalParent(ctx, parent)
					if err != nil {
						return "", err
					}
					if ok {
						canonical[parent] = realParent
					}
				}
				if ok && realParent != "" {
					leaf := filepath.Join(realParent, base)
					info, lerr := os.Lstat(leaf)
					if (lerr == nil && info.Mode()&os.ModeSymlink == 0) || errors.Is(lerr, os.ErrNotExist) {
						canonical[path] = leaf
						canonical[clean] = leaf
						return leaf, nil
					}
				}
			}
		}
		c, err := paths.CanonicalContext(ctx, clean)
		if err != nil {
			return "", err
		}
		canonical[path] = c
		canonical[clean] = c
		return c, nil
	}
	if sessionOf == nil {
		sessionOf = func(run model.Manifest) (teamSession, bool, error) {
			return teamRecordedSession(ctx, run, bindingReadForTeam, canonicalize)
		}
	}
	t := &Teams{
		roots:                 make(map[string]string, len(runs)),
		runs:                  map[string]map[string]bool{},
		bindingUnreadableRuns: map[string]bool{},
	}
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
				t.bindingUnreadableRuns[run.ID] = true
				if run.ID == m.ID {
					t.bindingUnreadable = true
				}
			}
			if ok && run.Resume && run.TeamID != "" && run.TeamID != run.ID {
				if failed, exists := badBindings[run.TeamID]; exists && failed == scope {
					t.bindingUnreadableRuns[run.ID] = true
					if run.ID == m.ID {
						t.bindingUnreadable = true
					}
				}
			}
			if ok {
				scopes[run.ID] = scope
			}
			known := ok && identity.session != "" && identity.transcript != ""
			if ok && run.Resume {
				resumed, complete := teamResumedSession(ctx, run, scope, identity, known, canonicalize)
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
				if launched, complete := teamLaunchedSession(ctx, run, scope, canonicalize); complete {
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
	// Other workspaces and engines cannot provide a team root or a session
	// predecessor. Resolve bindings and native homes for the entire matching scope.
	listed = filterTeamManifests(listed, m.WorkspaceID, m.Profile.Engine)
	team, err := teamsFrom(context.Background(), m, listed, nil)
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

// ReadOnlyTeams is one per-request read-only snapshot of all recorded runs and
// their team relations, sharing store.ListReadOnly() and teamsFrom() across
// multiple runs in a single request.
type ReadOnlyTeams struct {
	teams  *Teams
	byID   map[string]model.Manifest
	broken map[string]bool
}

// LoadReadOnlyTeams reads all recorded manifests read-only and computes their
// team relations once.
func LoadReadOnlyTeams(ctx context.Context) (*ReadOnlyTeams, error) {
	return LoadReadOnlyTeamsFor(ctx, "", "")
}

func filterTeamManifests(listed []model.Manifest, workspace, engine string) []model.Manifest {
	return slices.DeleteFunc(listed, func(m model.Manifest) bool {
		return (workspace != "" && m.WorkspaceID != workspace) || (engine != "" && m.Profile.Engine != engine)
	})
}

// LoadReadOnlyTeamsFor reads recorded manifests read-only and computes team
// relations for runs matching the non-empty workspace and engine filters.
func LoadReadOnlyTeamsFor(ctx context.Context, workspace, engine string) (*ReadOnlyTeams, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	listed, brokenList, err := store.ListReadOnly()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if workspace != "" || engine != "" {
		listed = filterTeamManifests(listed, workspace, engine)
	}
	teams, err := teamsFrom(ctx, model.Manifest{}, listed, nil)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]model.Manifest, len(listed))
	for _, m := range listed {
		byID[m.ID] = m
	}
	var broken map[string]bool
	if len(brokenList) > 0 {
		broken = make(map[string]bool, len(brokenList))
		for _, c := range brokenList {
			broken[c.Run] = true
		}
	}
	return &ReadOnlyTeams{teams: teams, byID: byID, broken: broken}, nil
}

// RunsFor returns the team runs and binding/root unreadability flag for m from
// this read-only snapshot. ok is false when m is absent or differs in
// team-relevant fields from the snapshot.
func (r *ReadOnlyTeams) RunsFor(m model.Manifest) (runs map[string]bool, unreadable, ok bool) {
	if r == nil || r.teams == nil {
		return nil, false, false
	}
	if m.ID == "" {
		return map[string]bool{"": true}, false, true
	}
	if !teamScoped(m) {
		return map[string]bool{m.ID: true}, false, true
	}
	snap, exists := r.byID[m.ID]
	if !exists ||
		snap.WorkspaceID != m.WorkspaceID ||
		snap.Profile.Engine != m.Profile.Engine ||
		snap.NativeHome != m.NativeHome ||
		snap.Profile.NativeHome != m.Profile.NativeHome ||
		snap.RootSessionID != m.RootSessionID ||
		snap.Transcript != m.Transcript ||
		snap.Resume != m.Resume ||
		snap.TeamID != m.TeamID {
		return nil, false, false
	}
	runs, inTeams := r.teams.of(m.ID)
	if !inTeams {
		return nil, false, false
	}
	unreadable = r.teams.bindingUnreadableRuns[m.ID]
	if m.Resume && m.TeamID != "" && m.TeamID != m.ID && r.broken[m.TeamID] {
		unreadable = true
	}
	return runs, unreadable, true
}

// Manifest returns the manifest for id from this read-only snapshot.
func (r *ReadOnlyTeams) Manifest(id string) (model.Manifest, bool) {
	if r == nil {
		return model.Manifest{}, false
	}
	m, ok := r.byID[id]
	return m, ok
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
	t, err := teamsFrom(context.Background(), m, listed, nil)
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

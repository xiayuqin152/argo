package server

import (
	"path/filepath"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// Same-file hints between Agent runs (FT10-03, docs/api.md「同改文件」). The
// members of one team already share a view (teamView.Conflicts); this
// compares the edit records of different runs that have a terminal (the
// hub's runs). Two runs overlap on a file when each changed it after the
// other started: neither had the other's edit in the working tree it started
// from (the review's start snapshot, RV-07), so the later write may have
// replaced the earlier one. A run that started after another's last edit of
// the file worked on top of it and is not reported. Paths are compared
// resolved (symlinks followed), so one checkout reached through two names is
// one file, and two worktrees of a repository are different files.

// overlapAgent is the other run of an overlap.
type overlapAgent struct {
	Run   string `json:"run"`
	WS    string `json:"ws"`
	Title string `json:"title"`
}

type overlapView struct {
	Path   string         `json:"path"` // absolute, as this run reported it
	Rel    string         `json:"rel"`
	Agents []overlapAgent `json:"agents"`
}

// runFiles is what the other runs need of one run: who it is, when it
// started and the latest edit time of each file it changed.
type runFiles struct {
	agent overlapAgent
	start time.Time
	at    map[string]time.Time // resolved absolute path → latest edit
	shown map[string]string    // resolved → absolute as reported
	rel   map[string]string    // resolved → relative to the run's project
}

// resolvePath follows symlinks of an absolute path; a deleted file resolves
// through its directory.
func resolvePath(p string) string {
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(dir, filepath.Base(p))
	}
	return p
}

// runStart is when run began working on the tree: its start snapshot, else
// the launch time, else the manifest's creation.
func (s *Server) runStart(m model.Manifest) time.Time {
	if s.AgentStartedAt != nil {
		if t, ok := s.AgentStartedAt(m.ID); ok {
			return t
		}
	}
	var rt model.Runtime
	if store.Read(m.ID, "runtime.json", &rt) == nil && !rt.Started.IsZero() {
		return rt.Started
	}
	return m.Created
}

func newRunFiles(m model.Manifest, title string, snap model.Snapshot, start time.Time) *runFiles {
	f := &runFiles{agent: overlapAgent{Run: m.ID, WS: m.WorkspaceID, Title: title}, start: start,
		at: map[string]time.Time{}, shown: map[string]string{}, rel: map[string]string{}}
	roots := projectRoots(m.CWD)
	var resolver symlinkResolver
	for _, a := range snap.Agents {
		cwd := a.Cwd
		if cwd == "" {
			cwd = m.CWD
		}
		for _, c := range a.Changes {
			abs := absolute(c.Path, cwd)
			if !filepath.IsAbs(abs) {
				continue
			}
			f.addWith(abs, c.At, projectPath(abs, roots), &resolver)
		}
	}
	return f
}

func sameRunFiles(a, b *runFiles) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.agent != b.agent || !a.start.Equal(b.start) || len(a.at) != len(b.at) {
		return false
	}
	for k, at := range a.at {
		bt, ok := b.at[k]
		if !ok || !at.Equal(bt) || a.shown[k] != b.shown[k] || a.rel[k] != b.rel[k] {
			return false
		}
	}
	return true
}

func (f *runFiles) add(abs string, at time.Time, rel string) {
	f.addWith(abs, at, rel, nil)
}

func (f *runFiles) addWith(abs string, at time.Time, rel string, resolver *symlinkResolver) {
	var key string
	if resolver != nil {
		key = resolver.resolveThroughDir(abs)
	} else {
		key = resolvePath(abs)
	}
	if old, ok := f.at[key]; ok && !at.After(old) {
		return
	}
	f.at[key], f.shown[key], f.rel[key] = at, abs, rel
}

// fileOverlaps lists the files of me that another run changed in a way
// neither saw at its start, by path; the other runs sorted by run id.
func fileOverlaps(me *runFiles, others []*runFiles) []overlapView {
	out := []overlapView{}
	if me == nil {
		return out
	}
	for key, mine := range me.at {
		var agents []overlapAgent
		for _, o := range others {
			if o == nil || o.agent.Run == me.agent.Run {
				continue
			}
			if theirs, ok := o.at[key]; ok && theirs.After(me.start) && mine.After(o.start) {
				agents = append(agents, o.agent)
			}
		}
		if len(agents) == 0 {
			continue
		}
		sort.Slice(agents, func(i, j int) bool { return agents[i].Run < agents[j].Run })
		out = append(out, overlapView{Path: me.shown[key], Rel: me.rel[key], Agents: agents})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// otherFiles are the change sets of the hub's runs other than run.
func (h *agentHub) otherFiles(run string) []*runFiles {
	h.mu.Lock()
	entries := make([]*agentRun, 0, len(h.runs))
	for id, e := range h.runs {
		if id != run && !e.closed.Load() {
			entries = append(entries, e)
		}
	}
	h.mu.Unlock()
	out := make([]*runFiles, 0, len(entries))
	for _, e := range entries {
		if f := e.files.Load(); f != nil {
			out = append(out, f)
		}
	}
	return out
}

// overlapKey is the part of an event that changes with a run's overlaps, so
// a run whose files another run just touched gets an event of its own.
func overlapKey(list []overlapView) string {
	var b strings.Builder
	for _, o := range list {
		b.WriteString(o.Path)
		for _, a := range o.Agents {
			b.WriteByte(0)
			b.WriteString(a.Run)
			b.WriteByte(0)
			b.WriteString(a.Title)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// OverlapAgent is another run of FileOverlaps.
type OverlapAgent struct {
	Run, WS, Title string
}

// FileOverlaps is fileOverlaps for files of run the caller found itself (the
// review's Agent comparison also has its command changes): changed maps
// absolute paths to when run last changed them. The result is keyed by the
// same paths; a run the hub does not know has none.
func (s *Server) FileOverlaps(run string, changed map[string]time.Time) map[string][]OverlapAgent {
	out := map[string][]OverlapAgent{}
	m, err := store.Manifest(run)
	if err != nil || len(changed) == 0 {
		return out
	}
	me := &runFiles{agent: overlapAgent{Run: run}, start: s.runStart(m), at: map[string]time.Time{}, shown: map[string]string{}, rel: map[string]string{}}
	var resolver symlinkResolver
	for p, at := range changed {
		if filepath.IsAbs(p) {
			me.addWith(p, at, p, &resolver)
		}
	}
	for _, o := range fileOverlaps(me, s.agents.otherFiles(run)) {
		for _, a := range o.Agents {
			out[o.Path] = append(out[o.Path], OverlapAgent(a))
		}
	}
	return out
}

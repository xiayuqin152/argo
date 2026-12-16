package review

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
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/gitx"
)

// Command changes of an Agent (WF-06, docs/api.md「Agent 改动的来源」).
//
// The transcript records the files an Agent's edit tools wrote (Changes);
// files it changed through a shell command (Bash, sed, a code generator) are
// not there. They come from git instead. A file is a command change of the
// Agent when all of these hold:
//
//   - it differs between the Agent's base commit and the working tree (or is
//     untracked) and no edit record of this Agent names it;
//   - its last modification time lies in one of the Agent's busy spans: a
//     user turn up to the last native record before the next turn, the
//     current turn up to now while the Agent still works; a run without user
//     turns (a task) from its first to its latest record (busySpans);
//   - no commit that came in after the start (a pull, a checkout, a rebase,
//     a commit: HEAD then → HEAD now) changed it;
//   - no other Agent's edit records name it, and it lies in no busy span of
//     another Agent run whose directory overlaps the repository or whose
//     edit records name a file of it (an Agent started elsewhere that
//     edited this repository by absolute path);
//   - it was not last written by a save in Loom's VS Code (the user).
//
// What is left out is counted, not listed: Compare.ViaCommits (commits),
// Compare.Unlisted (other Agents), Compare.Unknown (a run whose record cannot
// be read may have written it, BG21-01), Compare.Truncated (over the list
// limit). A deleted file has no modification time and is never attributed
// this way.

// busySlack widens every span: timestamps are rounded and the record that
// ends a command is written just after the command's last write.
const busySlack = 2 * time.Second

// maxShellPaths bounds the command changes listed (they become pathspecs).
var maxShellPaths = 2000

// othersWait bounds the time spent waiting for other runs' snapshots; a run
// not ready by then counts as busy for its whole run.
const othersWait = 100 * time.Millisecond

// SnapshotFunc returns a run's current snapshot. wait 0 waits for it; with a
// positive wait ok is false when it is not ready by then.
type SnapshotFunc func(m model.Manifest, wait time.Duration) (snap model.Snapshot, ok bool)

var snapshots atomic.Pointer[SnapshotFunc]

// SetSnapshots installs loomd's agent-hub cache (it reads only what was
// appended since the last read). Unset, transcripts are read whole.
func SetSnapshots(f SnapshotFunc) { snapshots.Store(&f) }

func snapshotOf(m model.Manifest, wait time.Duration) (model.Snapshot, bool) {
	if p := snapshots.Load(); p != nil && *p != nil {
		return (*p)(m, wait)
	}
	return providers.Load(m), true
}

// Saves in Loom's VS Code, by path (both as saved and resolved).
var saves = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

const maxSaves = 4096

// EditorSaved records that the user saved path in Loom's VS Code now.
func EditorSaved(path string) {
	if !filepath.IsAbs(path) {
		return
	}
	now := time.Now()
	paths := []string{filepath.Clean(path)}
	if real, err := filepath.EvalSymlinks(path); err == nil && real != paths[0] {
		paths = append(paths, real)
	}
	saves.Lock()
	defer saves.Unlock()
	if len(saves.at) >= maxSaves {
		for p, t := range saves.at {
			if now.Sub(t) > time.Hour {
				delete(saves.at, p)
			}
		}
		if len(saves.at) >= maxSaves {
			saves.at = map[string]time.Time{}
		}
	}
	for _, p := range paths {
		saves.at[p] = now
	}
}

// SavedSince is when the user last saved path in Loom's VS Code, when that
// was at or after t (as far as this loomd has seen: saves are kept in
// memory, by path as saved and resolved; a restart forgets them). FT50-02:
// the review and the Agent's change list mark such files 「你也改过」.
func SavedSince(path string, t time.Time) (time.Time, bool) {
	saves.Lock()
	at, ok := saves.at[path]
	saves.Unlock()
	return at, ok && !at.Before(t)
}

type span struct{ from, to time.Time }

func covers(spans []span, t time.Time) bool {
	for _, s := range spans {
		if !t.Before(s.from) && !t.After(s.to) {
			return true
		}
	}
	return false
}

func mergeSpans(spans []span) []span {
	valid := spans[:0]
	for _, s := range spans {
		if !s.from.After(s.to) {
			valid = append(valid, s)
		}
	}
	if len(valid) <= 1 {
		clear(spans[len(valid):])
		return valid
	}
	sort.Slice(valid, func(i, j int) bool {
		if !valid[i].from.Equal(valid[j].from) {
			return valid[i].from.Before(valid[j].from)
		}
		return valid[i].to.Before(valid[j].to)
	})
	merged := valid[:1]
	for _, s := range valid[1:] {
		last := &merged[len(merged)-1]
		if !s.from.After(last.to) {
			if s.to.After(last.to) {
				last.to = s.to
			}
		} else {
			merged = append(merged, s)
		}
	}
	clear(spans[len(merged):])
	return merged
}

func coversMerged(spans []span, t time.Time) bool {
	i := sort.Search(len(spans), func(i int) bool {
		return spans[i].from.After(t)
	})
	return i > 0 && !t.After(spans[i-1].to)
}

// busySpans are the periods an Agent worked, from its native records. A turn
// starts at a user prompt of the main agent and lasts until the last record
// before the next prompt; the last turn lasts until now while any member
// works, waits on a question or has a background command. Members other than
// the main agent are busy from their first to their latest record.
func busySpans(s model.Snapshot, now time.Time) []span {
	if len(s.Agents) == 0 {
		return nil
	}
	var starts, marks []time.Time
	for _, t := range s.Agents[0].UserTurns {
		if !t.Time.IsZero() {
			starts = append(starts, t.Time)
		}
	}
	working := false
	var out []span
	for i, a := range s.Agents {
		for _, list := range [][]model.Entry{a.Entries, a.Steps} {
			for _, e := range list {
				marks = append(marks, e.Time)
			}
		}
		for _, c := range a.Changes {
			marks = append(marks, c.At)
		}
		marks = append(marks, a.Seen, a.StatusAt, a.ActivityAt)
		live := a.Status == model.Active || a.Status == model.Waiting || len(a.Open) > 0 || len(a.Background) > 0
		working = working || live
		if i > 0 && !a.Started.IsZero() {
			to := a.Seen
			if live {
				to = now
			}
			if to.After(a.Started) {
				out = append(out, span{a.Started.Add(-busySlack), to.Add(busySlack)})
			}
		}
	}
	if len(starts) == 0 && !s.Agents[0].Started.IsZero() {
		// RF-3: a run without user prompts (a task, a headless run) is busy
		// from its first to its latest record, to now while it works.
		a := s.Agents[0]
		to := a.Seen
		if working {
			to = now
		}
		if !to.Before(a.Started) {
			out = append(out, span{a.Started.Add(-busySlack), to.Add(busySlack)})
		}
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].Before(starts[j]) })
	sort.Slice(marks, func(i, j int) bool { return marks[i].Before(marks[j]) })
	mi := 0
	for i, from := range starts {
		to := from
		last := i == len(starts)-1
		for mi < len(marks) && marks[mi].Before(from) {
			mi++
		}
		for mi < len(marks) && (last || marks[mi].Before(starts[i+1])) {
			to = marks[mi]
			mi++
		}
		if last && working {
			to = now
		}
		out = append(out, span{from.Add(-busySlack), to.Add(busySlack)})
	}
	return mergeSpans(out)
}

// nativeRecords tells whether Loom reads the run's native records, the only
// evidence of when it worked. A CLI of another engine has none (cli_more
// 缺口 6).
func nativeRecords(m model.Manifest) bool {
	return m.Profile.Engine != "other"
}

// runSpans are a run's busy spans, ended at its exit when it exited. ok
// false (the snapshot was not ready) makes the whole run busy, and so does an
// engine without native records: its own comparison takes every file changed
// while it ran, minus the other Agents' work.
func runSpans(m model.Manifest, snap model.Snapshot, ok bool, now time.Time) []span {
	rt, rtErr := store.ReadWrapperProcess(m.ID)
	return runSpansWithRuntime(m, rt, rtErr == nil, snap, ok, now)
}

func runSpansWithRuntime(m model.Manifest, rt model.Runtime, hasRT bool, snap model.Snapshot, ok bool, now time.Time) []span {
	start, end := m.Created, now
	if hasRT {
		if !rt.Started.IsZero() && rt.Started.Before(start) {
			start = rt.Started
		}
		if rt.Exited != nil && rt.Exited.Before(now) {
			end = *rt.Exited
		}
	}
	limit := end.Add(busySlack)
	if !ok || !nativeRecords(m) {
		from := start.Add(-busySlack)
		if from.After(limit) {
			return nil
		}
		return []span{{from, limit}}
	}
	spans := busySpans(snap, end)
	kept := spans[:0]
	for _, s := range spans {
		if s.from.After(limit) {
			break
		}
		if s.to.After(limit) {
			s.to = limit
		}
		kept = append(kept, s)
	}
	clear(spans[len(kept):])
	return kept
}

// BusyAt reports whether run m was working at t by the same busy spans that
// attribute command changes (loomd's checkout notices name who moved HEAD).
func BusyAt(m model.Manifest, snap model.Snapshot, t time.Time) bool {
	return coversMerged(runSpans(m, snap, true, time.Now()), t)
}

// overlaps reports whether directory a contains b or b contains a.
func overlaps(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = gitx.RealPath(a), gitx.RealPath(b)
	return withinRoot(a, b) || withinRoot(b, a)
}

// changedFiles lists the files that differ between c's base and the working
// tree, untracked ones included (repo-relative). A snapshot base is read
// through the private index that holds the untracked files too.
func (c Compare) changedFiles(ctx context.Context, only []string, renames string) ([]string, error) {
	done, err := c.prepareIndex(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	diff, err := c.listDiff(ctx, only, renames, "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	var others []byte
	if c.separateUntracked() {
		others, err = c.untrackedNames(ctx, only)
		if err != nil {
			return nil, err
		}
	}
	var out []string
	for _, b := range [][]byte{diff, others} {
		for p := range strings.SplitSeq(string(b), "\x00") {
			if p != "" && !strings.HasSuffix(p, "/") {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// startHead is the commit HEAD was at when the comparison's Agent started:
// the parent of its start snapshot, or the start commit; "" when unknown.
func (c *Compare) startHead(ctx context.Context) string {
	switch {
	case c.snapshotBase:
		sha, err := gitLine(ctx, c.Repo, "rev-parse", "--verify", "--quiet", c.Base+"^")
		if err != nil {
			return "" // the start was on an unborn branch
		}
		return sha
	case c.Inferred == "start":
		return c.Base
	}
	return ""
}

// commandChanges keeps the Agent's edits with a current diff, adds command
// changes to c.Paths/c.Shell and counts what it leaves out.
func commandChanges(ctx context.Context, c *Compare, m model.Manifest, rt model.Runtime, hasRT bool, snap model.Snapshot) error {
	changed, err := c.changedFiles(ctx, nil, "--no-renames")
	if err != nil {
		return err
	}
	now := time.Now()
	// A parent can track files inside another checkout. Match TouchedRepos
	// by the nearest worktree, including linked worktrees with a gitfile.
	root := gitx.RealPath(c.Repo)
	dirs := map[string]bool{root: true}
	inRepo := func(rel string) (bool, error) {
		dir := filepath.Join(root, filepath.Dir(rel))
		if own, ok := dirs[dir]; ok {
			return own, nil
		}
		hint := checkoutHint(dir, root)
		if _, ok := dirs[hint]; !ok {
			top, err := gitx.TopLevel(ctx, existingDir(hint))
			if err != nil && !errors.Is(err, gitx.ErrNotWorkTree) {
				return false, err
			}
			dirs[hint] = err == nil && gitx.RealPath(top) == root
		}
		dirs[dir] = dirs[hint]
		return dirs[dir], nil
	}
	mine := runSpansWithRuntime(m, rt, hasRT, snap, true, now)
	type cand struct {
		rel   string
		abs   string
		mtime time.Time
	}
	var cands []cand
	seen := map[string]bool{}
	validDir := gitx.NewWorktreeDirCheck(root)
	for _, rel := range changed {
		if seen[rel] {
			continue // D and ? can share a path, but attribution is per path
		}
		_, recorded := c.changedAt[rel]
		if !recorded && (len(mine) == 0 || !validDir(filepath.Dir(rel))) {
			continue // Lstat follows a replacement symlink in a parent directory
		}
		own, err := inRepo(rel)
		if err != nil {
			return err
		}
		if !own {
			continue
		}
		seen[rel] = true
		if recorded {
			continue
		}
		abs := filepath.Join(root, rel)
		info, err := os.Lstat(abs)
		if err != nil || info.IsDir() {
			continue // a replacement directory has no timestamp for the deleted file
		}
		t := info.ModTime()
		if !coversMerged(mine, t) {
			continue
		}
		cands = append(cands, cand{rel, abs, t})
	}
	// A move or revert can leave an edit record with no corresponding diff.
	c.Paths = slices.DeleteFunc(c.Paths, func(p string) bool { return !seen[p] })
	if len(cands) == 0 {
		return nil
	}
	saves.Lock()
	if len(saves.at) > 0 {
		kept := cands[:0]
		for _, f := range cands {
			if st, ok := saves.at[f.abs]; ok && !st.Before(f.mtime.Add(-busySlack)) {
				continue
			}
			kept = append(kept, f)
		}
		cands = kept
	}
	saves.Unlock()
	if len(cands) == 0 {
		return nil
	}
	// RF-2: files that came in with commits after the start (a pull, a
	// checkout, a rebase, a commit) are not the Agent's command changes.
	if start := c.startHead(ctx); start != "" {
		out, err := git(ctx, c.Repo, "diff", "--no-renames", "--name-only", "-z", start, "HEAD", "--")
		if err != nil {
			return err
		}
		viaCommits := map[string]bool{}
		for p := range strings.SplitSeq(string(out), "\x00") {
			if p != "" {
				viaCommits[p] = true
			}
		}
		// Commit attribution takes precedence over other runs' activity.
		n := len(cands)
		cands = slices.DeleteFunc(cands, func(f cand) bool { return viaCommits[f.rel] })
		c.ViaCommits = n - len(cands)
		if len(cands) == 0 {
			return nil
		}
	}
	var others, unknown []span
	edited := map[string]bool{} // files other Agents' edit records name
	runs, broken, err := store.ListChecked()
	if err != nil {
		return err
	}
	for _, b := range broken {
		if s, ok := unreadableSpan(b.Run, now); ok {
			unknown = append(unknown, s)
		}
	}
	deadline := now.Add(othersWait)
	for _, o := range runs {
		if o.ID == m.ID || o.Demo || o.Created.After(now) {
			continue
		}
		if !nativeRecords(o) {
			// No evidence of when it worked: it does not hide another Agent's
			// files for its whole run (its own review lists them instead).
			continue
		}
		ort, ortErr := store.ReadWrapperProcess(o.ID)
		hasORT := ortErr == nil
		// An exit ends the busy span, but a later touch can leave that
		// run's edit intact. Only a snapshot covers edits before this run.
		if c.snapshotBase && hasORT && ort.Exited != nil && ort.Exited.Add(busySlack).Before(c.started) {
			continue
		}
		snap, ok := snapshotOf(o, max(time.Until(deadline), time.Millisecond))
		// RF-1: an Agent working elsewhere counts once its edit records
		// name this repository (it may have used Bash on it as well); one
		// whose record is not read yet is taken into account on a later
		// refresh.
		touched, _ := agentPaths(c.Repo, o.CWD, snap)
		touchedRepo := false
		for _, p := range touched {
			own, err := inRepo(p)
			if err != nil {
				return err
			}
			if own {
				edited[p] = true
				touchedRepo = true
			}
		}
		if touchedRepo || overlaps(o.CWD, root) {
			others = append(others, runSpansWithRuntime(o, ort, hasORT, snap, ok, now)...)
		}
	}
	others = mergeSpans(others)
	unknown = mergeSpans(unknown)
	sort.Slice(cands, func(i, j int) bool { return cands[i].rel < cands[j].rel })
	for _, f := range cands {
		switch {
		case edited[f.rel] || coversMerged(others, f.mtime):
			c.Unlisted++
		case coversMerged(unknown, f.mtime):
			c.Unknown++
		case len(c.Shell) >= maxShellPaths:
			c.Truncated++
		default:
			c.Shell = append(c.Shell, f.rel)
			if c.changedAt != nil {
				c.changedAt[f.rel] = f.mtime
			}
		}
	}
	c.Paths = append(c.Paths, c.Shell...)
	sort.Strings(c.Paths)
	return nil
}

// unreadableSpan is when a run whose manifest cannot be read may have
// written files: its wrapper's lifetime, or all time when that record is
// unreadable too. A run that never launched wrote nothing.
func unreadableSpan(run string, now time.Time) (span, bool) {
	rt, err := store.ReadWrapperProcess(run)
	if errors.Is(err, os.ErrNotExist) {
		return span{}, false
	}
	end := now
	if err == nil && rt.Exited != nil && rt.Exited.Before(now) {
		end = *rt.Exited
	}
	var start time.Time
	if err == nil && !rt.Started.IsZero() {
		start = rt.Started.Add(-busySlack)
	}
	return span{start, end.Add(busySlack)}, true
}

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/gitx"
	"loom/internal/review"
)

// Checkout notices (FT33-03, FT33-04, docs/api.md「共享检出里的提交与切分支」).
// Several Agents can work in one checkout; a commit, a branch switch, a stash
// or a reset by one of them changes what the others stand on. The hub's poll
// follows the HEAD reflog of every checkout that has a live Agent (an
// os.Stat per tick; new lines are read from the file, no git process) and
// the repository's stash reflog. Who moved HEAD comes from the review's busy
// spans (review.BusyAt): the one Agent working at that second, or, when
// several were, the one whose recent steps were git commands; otherwise
// 「执行者未知」. Notices only inform: nothing is undone, nothing is written.
//
//   - commit by Agent A: files of the commit that another live Agent B of the
//     checkout changed (its edit records) after it started and after the
//     last earlier commit that touched the file (else B's edit was already
//     committed, by B or anyone). A and B each get one notice. A commit whose
//     author is unknown is not reported (it may be B's own).
//   - a discard step of Agent A (git checkout -- f, git checkout ., git
//     restore: no reflog line, so A's own step is the event): B's edited
//     files that HEAD has, that are clean now and were not committed since
//     B changed them. A and B each get one notice.
//   - pull, merge, cherry-pick, a finished rebase ("update"), checkout/switch
//     to another branch, reset, stash: every live Agent of
//     the checkout except the one that did it gets a notice. git stash also
//     logs "reset: moving to HEAD" in the worktree's HEAD log; a stash entry
//     within 2 s turns that reset into the stash notice.

// checkoutNotice is one notice of a run (teamView.checkout).
type checkoutNotice struct {
	ID   string    `json:"id"`
	Kind string    `json:"kind"` // commit, discard, branch, reset, stash, update
	At   time.Time `json:"at"`
	Repo string    `json:"repo"`
	// By did it; nil when it is not known. Self: this run did it (a commit
	// notice for the author, naming Owner's files).
	By     *overlapAgent `json:"by,omitempty"`
	Self   bool          `json:"self,omitempty"`
	Owner  *overlapAgent `json:"owner,omitempty"`
	Commit string        `json:"commit,omitempty"`
	Files  []string      `json:"files,omitempty"` // repo-relative
	// Unchecked are files of a commit notice whose earlier commits could
	// not be read (a git timeout): maybe taken, maybe committed before.
	Unchecked []string `json:"unchecked,omitempty"`
	// Op is an update's git command: pull, merge, rebase or cherry-pick.
	Op   string `json:"op,omitempty"`
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

const (
	noticeKeep    = 8
	noticeMaxAge  = time.Hour
	reflogReadMax = 1 << 20
	commitTries   = 3
	stashPairing  = 2 * time.Second
	gitStepWindow = 10 * time.Minute
)

// commitFiles lists a commit's files against its first parent. Tests
// replace it.
var commitFiles = func(ctx context.Context, top, sha string) ([]string, error) {
	out, err := gitx.Run(ctx, top, nil, "diff-tree", "-r", "-z", "--name-only", "--no-commit-id", "--root", "-m", "--first-parent", sha)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, p := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if p != "" {
			files = append(files, p)
		}
	}
	return files, nil
}

// committedSince is, for each of files, the newest commit reachable from
// sha (a full sha itself excluded; "HEAD" included) that touched it and was
// made at or after since: one
// `git log` over all of them, bounded by since so a deep history is not
// walked. A file without such a commit is absent. Tests replace it.
var committedSince = func(ctx context.Context, top, sha string, since time.Time, files []string) (map[string]time.Time, error) {
	args := []string{"log", "-z", "--name-only", "--format=%x00%x01%H %ct", fmt.Sprintf("--since=@%d", since.Unix()), sha, "--"}
	for _, f := range files {
		args = append(args, ":(literal)"+f)
	}
	out, err := gitx.Run(ctx, top, nil, args...)
	if err != nil {
		return nil, err
	}
	got := map[string]time.Time{}
	var at time.Time
	skip := false
	for _, tok := range strings.Split(string(out), "\x00") {
		if head, ok := strings.CutPrefix(tok, "\x01"); ok {
			hash, ct, _ := strings.Cut(head, " ")
			n, _ := strconv.ParseInt(ct, 10, 64)
			at, skip = time.Unix(n, 0), hash == sha
			continue
		}
		f := strings.TrimPrefix(tok, "\n")
		if f == "" || skip {
			continue
		}
		if _, seen := got[f]; !seen { // newest first
			got[f] = at
		}
	}
	return got, nil
}

// commitQueryTime bounds the commit's file list and the check of earlier
// commits, each on its own (BG67-01: they shared 2 s, and a lookup that ran
// out read as "no earlier commit"). A failed check is logged and its files
// are reported as unchecked.
const commitQueryTime = 10 * time.Second

type checkoutDirs struct{ top, gitDir, common string }

type reflogEntry struct {
	old, new string
	at       time.Time
	msg      string
}

// pendingEvent is a reflog entry not handled yet: too recent (noticeSettle)
// or a commit whose files could not be read.
type pendingEvent struct {
	top   string
	entry reflogEntry
	kind  string
	tries int
	run   string // discard: the run whose step it is
}

// noticeSettle is how old a reflog entry must be before its executor is
// named: the Agent's transcript record of the git command may land after
// git finished, and the hub reads transcripts at most once a second.
var noticeSettle = 3 * time.Second

type checkoutWatch struct {
	mu      sync.Mutex
	dirs    map[string]checkoutDirs // cwd → its checkout; "" top: not one
	tails   map[string]int64        // reflog path → bytes read
	pending []pendingEvent
	notices map[string][]checkoutNotice // run → oldest first
	// steps: the newest discard step seen per run (BG67-02); a run seen
	// for the first time starts at its newest step, older ones are history.
	steps   map[string]time.Time
	stepRev map[string]string
}

func (w *checkoutWatch) init() {
	if w.dirs == nil {
		w.dirs, w.tails, w.notices, w.steps, w.stepRev = map[string]checkoutDirs{}, map[string]int64{}, map[string][]checkoutNotice{}, map[string]time.Time{}, map[string]string{}
	}
}

// list is the run's current notices.
func (w *checkoutWatch) list(run string) []checkoutNotice {
	w.mu.Lock()
	defer w.mu.Unlock()
	cut := time.Now().Add(-noticeMaxAge)
	var out []checkoutNotice
	for _, n := range w.notices[run] {
		if n.At.After(cut) {
			out = append(out, n)
		}
	}
	return out
}

func (w *checkoutWatch) add(run string, n checkoutNotice) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.init()
	for _, o := range w.notices[run] {
		if o.ID == n.ID {
			return
		}
	}
	list := w.notices[run]
	if len(list) >= noticeKeep {
		drop := len(list) - noticeKeep + 1
		kept := copy(list, list[drop:])
		clear(list[kept:])
		list = list[:kept]
	}
	w.notices[run] = append(list, n)
}

func (w *checkoutWatch) forget(keep map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for run := range w.notices {
		if !keep[run] {
			delete(w.notices, run)
		}
	}
	for run := range w.steps {
		if !keep[run] {
			delete(w.steps, run)
		}
	}
	for run := range w.stepRev {
		if !keep[run] {
			delete(w.stepRev, run)
		}
	}
}

// newDiscards are the run's discard steps after the last call (git checkout
// -- f, git checkout ., git restore f: no reflog line). e is locked.
func (w *checkoutWatch) newDiscards(run string, agents []model.Agent) []model.Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.init()
	delete(w.stepRev, run)
	return w.newDiscardsLocked(run, agents)
}

// newDiscardsRev skips scanning when rev matches the last scanned snapshot
// revision for run. An empty rev always scans and clears any cached revision.
func (w *checkoutWatch) newDiscardsRev(run, rev string, agents []model.Agent) []model.Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.init()
	if rev != "" && w.stepRev[run] == rev {
		return nil
	}
	out := w.newDiscardsLocked(run, agents)
	if rev != "" {
		w.stepRev[run] = rev
	} else {
		delete(w.stepRev, run)
	}
	return out
}

func (w *checkoutWatch) newDiscardsLocked(run string, agents []model.Agent) []model.Entry {
	mark, seen := w.steps[run]
	newest := mark
	var out []model.Entry
	for i := range agents {
		steps := agents[i].Steps
		for j := range steps {
			st := &steps[j]
			if st.Time.After(newest) {
				newest = st.Time
			}
			if seen && st.Time.After(mark) && strings.HasPrefix(st.Text, providers.DiscardStep) {
				out = append(out, *st)
			}
		}
	}
	w.steps[run] = newest
	return out
}

// dirsOf finds cwd's checkout once; a failure other than "not a work tree"
// is not remembered.
func (w *checkoutWatch) dirsOf(cwd string) (checkoutDirs, bool) {
	w.mu.Lock()
	d, ok := w.dirs[cwd]
	w.mu.Unlock()
	if ok {
		return d, d.top != ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	top, err := gitx.TopLevel(ctx, cwd)
	switch {
	case errors.Is(err, gitx.ErrNotWorkTree):
	case err != nil:
		return checkoutDirs{}, false // a timeout or a vanished directory: ask again next time
	default:
		gitDir, common, ok := gitx.Dirs(top)
		if !ok {
			return checkoutDirs{}, false
		}
		d = checkoutDirs{top: resolvePath(top), gitDir: gitDir, common: common}
	}
	w.mu.Lock()
	w.init()
	if len(w.dirs) > 512 {
		w.dirs = map[string]checkoutDirs{}
	}
	w.dirs[cwd] = d
	w.mu.Unlock()
	return d, d.top != ""
}

// readNew returns the complete reflog lines appended to path since the last
// call. The first call, a shrunk file (expired, a stash pop) or a burst over
// reflogReadMax only remember the size.
func (w *checkoutWatch) readNew(path string) []reflogEntry {
	info, err := os.Stat(path)
	w.mu.Lock()
	w.init()
	off, seen := w.tails[path]
	if err != nil {
		w.tails[path] = 0 // created later: everything in it is new
		w.mu.Unlock()
		return nil
	}
	size := info.Size()
	if !seen || size < off || size-off > reflogReadMax {
		w.tails[path] = size
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()
	if size == off {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, size-off)
	n, err := f.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return nil
	}
	buf = buf[:n]
	end := bytes.LastIndexByte(buf, '\n') + 1 // a line still being written waits
	w.mu.Lock()
	w.tails[path] = off + int64(end)
	w.mu.Unlock()
	return parseReflog(buf[:end])
}

// parseReflog reads "<old> <new> <name> <email> <unix> <tz>\t<message>" lines.
func parseReflog(b []byte) []reflogEntry {
	var out []reflogEntry
	for _, line := range strings.Split(string(b), "\n") {
		head, msg, ok := strings.Cut(line, "\t")
		f := strings.Fields(head)
		if !ok || len(f) < 4 {
			continue
		}
		sec, err := strconv.ParseInt(f[len(f)-2], 10, 64)
		if err != nil {
			continue
		}
		out = append(out, reflogEntry{old: f[0], new: f[1], at: time.Unix(sec, 0), msg: msg})
	}
	return out
}

// checkoutRun is a live run as the watch needs it.
type checkoutRun struct {
	m     model.Manifest
	snap  model.Snapshot
	agent overlapAgent
	files *runFiles
}

func isGitStep(text string) bool {
	for _, p := range []string{"git ", "看 git ", "切分支", providers.DiscardStep, "取消暂存", "暂存改动", "取回暂存", "重置"} {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

// executor is the run that moved HEAD at t, or nil.
func executor(runs []checkoutRun, t time.Time) *checkoutRun {
	var busy []*checkoutRun
	for i := range runs {
		if review.BusyAt(runs[i].m, runs[i].snap, t) {
			busy = append(busy, &runs[i])
		}
	}
	if len(busy) == 1 {
		return busy[0]
	}
	var git []*checkoutRun
	for _, r := range busy {
		found := false
		for _, a := range r.snap.Agents {
			for _, s := range a.Steps {
				if isGitStep(s.Text) && !s.Time.Before(t.Add(-gitStepWindow)) && !s.Time.After(t.Add(busySlackGit)) {
					found = true
				}
			}
		}
		if found {
			git = append(git, r)
		}
	}
	if len(git) == 1 {
		return git[0]
	}
	return nil
}

// busySlackGit: a step is written when the command starts, the reflog line
// when git finishes; seconds are rounded.
const busySlackGit = 5 * time.Second

// watchCheckouts runs in the poll after the runs were read: keep are the
// runs with a terminal.
func (h *agentHub) watchCheckouts(keep map[string]bool) {
	w := &h.checkout
	w.forget(keep)
	groups := map[string][]string{} // top → runs
	dirs := map[string]checkoutDirs{}
	var stepEvents []pendingEvent
	h.mu.Lock()
	entries := map[string]*agentRun{}
	for run := range keep {
		if e := h.runs[run]; e != nil {
			entries[run] = e
		}
	}
	h.mu.Unlock()
	for run, e := range entries {
		if !e.loaded() {
			continue
		}
		e.mu.Lock()
		cwd := e.manifest.CWD
		if len(e.snap.Agents) > 0 && e.snap.Agents[0].Cwd != "" {
			cwd = e.snap.Agents[0].Cwd
		}
		discards := w.newDiscardsRev(run, e.snap.Revision, e.snap.Agents)
		e.mu.Unlock()
		d, ok := w.dirsOf(cwd)
		if !ok {
			continue
		}
		groups[d.top] = append(groups[d.top], run)
		dirs[d.top] = d
		for _, st := range discards {
			stepEvents = append(stepEvents, pendingEvent{top: d.top, entry: reflogEntry{at: st.Time, msg: st.Text}, kind: "discard", run: run})
		}
	}
	// Tails of checkouts without an Agent are dropped, so an Agent arriving
	// later starts from that moment, not from old history.
	live := map[string]bool{}
	for _, d := range dirs {
		live[filepath.Join(d.gitDir, "logs", "HEAD")] = true
		live[filepath.Join(d.common, "logs", "refs", "stash")] = true
	}
	w.mu.Lock()
	for p := range w.tails {
		if !live[p] {
			delete(w.tails, p)
		}
	}
	var retry []pendingEvent
	retry, w.pending = w.pending, nil
	w.mu.Unlock()

	stashes := map[string][]reflogEntry{} // common dir → new stash entries
	for _, d := range dirs {
		if _, done := stashes[d.common]; !done {
			stashes[d.common] = w.readNew(filepath.Join(d.common, "logs", "refs", "stash"))
		}
	}
	type event = pendingEvent
	events := append(retry, stepEvents...)
	for top, d := range dirs {
		for _, e := range w.readNew(filepath.Join(d.gitDir, "logs", "HEAD")) {
			kind := ""
			switch {
			case strings.HasPrefix(e.msg, "commit"):
				kind = "commit"
			case strings.HasPrefix(e.msg, "checkout: moving from "):
				kind = "branch"
			case updateOp(e.msg) != "":
				kind = "update"
			case strings.HasPrefix(e.msg, "reset: moving to "):
				kind = "reset"
				for _, s := range stashes[d.common] {
					if strings.HasSuffix(e.msg, " HEAD") && s.at.Sub(e.at).Abs() <= stashPairing {
						kind = "stash"
					}
				}
			}
			if kind != "" {
				events = append(events, event{top: top, entry: e, kind: kind})
			}
		}
	}
	var ready []event
	for _, ev := range events {
		if time.Since(ev.entry.at) < noticeSettle {
			w.mu.Lock()
			w.pending = append(w.pending, ev)
			w.mu.Unlock()
			continue
		}
		ready = append(ready, ev)
	}
	events = ready
	if len(events) == 0 {
		return
	}
	runsByTop := map[string][]checkoutRun{}
	runsOf := func(top string) []checkoutRun {
		if cached, ok := runsByTop[top]; ok {
			return cached
		}
		var out []checkoutRun
		for _, run := range groups[top] {
			v, err := h.s.agentSnapshot(run)
			if err != nil {
				continue
			}
			title := v.Manifest.ID
			e := entries[run]
			f := e.files.Load()
			if f != nil && f.agent.Title != "" {
				title = f.agent.Title
			}
			out = append(out, checkoutRun{m: v.Manifest, snap: v.Snapshot, agent: overlapAgent{Run: run, WS: v.Manifest.WorkspaceID, Title: title}, files: f})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].m.ID < out[j].m.ID })
		runsByTop[top] = out
		return out
	}
	type bgEvent struct {
		ev   event
		runs []checkoutRun
		by   *checkoutRun
	}
	commits := []bgEvent{} // and discards: both read git
	for _, ev := range events {
		if ev.kind == "discard" {
			commits = append(commits, bgEvent{ev: ev})
			continue
		}
		runs := runsOf(ev.top)
		by := executor(runs, ev.entry.at)
		var byAgent *overlapAgent
		if by != nil {
			a := by.agent
			byAgent = &a
		}
		switch ev.kind {
		case "commit":
			if by != nil {
				commits = append(commits, bgEvent{ev: ev, runs: runs, by: by})
			}
		default:
			n := checkoutNotice{ID: fmt.Sprintf("%s-%d-%s", ev.kind, ev.entry.at.Unix(), shortSHA(ev.entry.new)), Kind: ev.kind, At: ev.entry.at, Repo: ev.top, By: byAgent}
			switch ev.kind {
			case "branch":
				from, to, _ := strings.Cut(strings.TrimPrefix(ev.entry.msg, "checkout: moving from "), " to ")
				if from == to {
					continue
				}
				n.From, n.To = from, to
			case "reset":
				n.To = strings.TrimPrefix(ev.entry.msg, "reset: moving to ")
			case "update":
				n.Op = updateOp(ev.entry.msg)
			}
			for _, r := range runs {
				if by == nil || r.m.ID != by.m.ID {
					w.add(r.m.ID, n)
				}
			}
		}
	}
	if len(commits) == 0 {
		h.wakeSoon()
		return
	}
	// Reading a commit's files runs git: off the poll.
	h.s.goBG(func() {
		for _, item := range commits {
			ev := item.ev
			runs := item.runs
			if runs == nil {
				runs = runsOf(ev.top)
			}
			if ev.kind == "discard" {
				for i := range runs {
					if runs[i].m.ID == ev.run {
						h.discardNotices(ev.top, ev.entry, &runs[i], runs)
					}
				}
				continue
			}
			by := item.by
			if by == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), commitQueryTime)
			files, err := commitFiles(ctx, ev.top, ev.entry.new)
			cancel()
			if err == nil {
				h.commitNotices(ev.top, ev.entry, files, by, runs)
			}
			if err != nil {
				if ev.tries+1 < commitTries {
					w.mu.Lock()
					ev.tries++
					w.pending = append(w.pending, ev)
					w.mu.Unlock()
				}
			}
		}
		h.wakeSoon()
	})
}

// commitNotices tells the author and each Agent whose files went into the
// commit. A file counts when the Agent changed it after it started and no
// earlier commit touched it since that change (else the change was
// committed already). When that check fails (a timeout in a deep
// repository) the files are reported as unchecked, never dropped.
func (h *agentHub) commitNotices(top string, e reflogEntry, files []string, by *checkoutRun, runs []checkoutRun) {
	type cand struct {
		r     *checkoutRun
		files []string
	}
	var cands []cand
	need := map[string]bool{}
	var since time.Time
	for i := range runs {
		r := &runs[i]
		if r.m.ID == by.m.ID || r.files == nil || !r.files.start.Before(e.at) {
			continue
		}
		c := cand{r: r}
		for _, f := range files {
			// top is resolved already; a committed symlink is the link, not its target.
			at, ok := r.files.at[filepath.Join(top, f)]
			if !ok || !at.After(r.files.start) {
				continue
			}
			c.files = append(c.files, f)
			need[f] = true
			if since.IsZero() || at.Before(since) {
				since = at
			}
		}
		if len(c.files) > 0 {
			cands = append(cands, c)
		}
	}
	if len(cands) == 0 {
		return
	}
	list := make([]string, 0, len(need))
	for f := range need {
		list = append(list, f)
	}
	sort.Strings(list)
	ctx, cancel := context.WithTimeout(context.Background(), commitQueryTime)
	committed, err := committedSince(ctx, top, e.new, since.Add(-time.Second), list)
	cancel()
	if err != nil {
		log.Printf("checkout: commit %s in %s: earlier commits of %d files not checked: %v", shortSHA(e.new), top, len(list), err)
	}
	for _, c := range cands {
		var taken, unchecked []string
		for _, f := range c.files {
			switch at := c.r.files.at[filepath.Join(top, f)]; {
			case err != nil:
				unchecked = append(unchecked, f)
			case committed[f].IsZero() || committed[f].Before(at.Truncate(time.Second)):
				taken = append(taken, f) // no commit since the change
			}
		}
		if len(taken)+len(unchecked) == 0 {
			continue
		}
		id := fmt.Sprintf("commit-%s-%s", shortSHA(e.new), c.r.m.ID)
		owner, author := c.r.agent, by.agent
		h.checkout.add(by.m.ID, checkoutNotice{ID: id, Kind: "commit", At: e.at, Repo: top, Self: true, By: &author, Owner: &owner, Commit: e.new, Files: taken, Unchecked: unchecked})
		h.checkout.add(c.r.m.ID, checkoutNotice{ID: id, Kind: "commit", At: e.at, Repo: top, By: &author, Commit: e.new, Files: taken, Unchecked: unchecked})
	}
}

// updateOp names a reflog line that brought other commits into the working
// tree: pull, merge, cherry-pick, a finished rebase. "" otherwise.
func updateOp(msg string) string {
	head, _, _ := strings.Cut(msg, ":")
	op, _, _ := strings.Cut(head, " ")
	switch op {
	case "pull", "rebase":
		if op == "pull" && !strings.Contains(head, "(") || strings.HasSuffix(head, "(finish)") {
			return op
		}
	case "merge", "cherry-pick":
		return op
	}
	return ""
}

// discardNotices tells the Agents whose edited files a discard step of by put
// back to HEAD, and by itself. A file counts when it is in HEAD, clean now,
// and no commit touched it since the Agent changed it; a failed git check
// lists the files as unchecked.
func (h *agentHub) discardNotices(top string, e reflogEntry, by *checkoutRun, runs []checkoutRun) {
	type cand struct {
		r     *checkoutRun
		files []string
	}
	var cands []cand
	need := map[string]bool{}
	var since time.Time
	for i := range runs {
		r := &runs[i]
		if r.m.ID == by.m.ID || r.files == nil {
			continue
		}
		c := cand{r: r}
		for key, at := range r.files.at {
			rel, err := filepath.Rel(top, key)
			if err != nil || rel == "." || strings.HasPrefix(rel, "..") || !at.After(r.files.start) || at.After(e.at.Add(busySlackGit)) {
				continue
			}
			c.files = append(c.files, rel)
			need[rel] = true
			if since.IsZero() || at.Before(since) {
				since = at
			}
		}
		if len(c.files) > 0 {
			sort.Strings(c.files)
			cands = append(cands, c)
		}
	}
	if len(cands) == 0 {
		return
	}
	list := make([]string, 0, len(need))
	for f := range need {
		list = append(list, f)
	}
	sort.Strings(list)
	ctx, cancel := context.WithTimeout(context.Background(), commitQueryTime)
	defer cancel()
	dirty, tracked, committed, err := discardState(ctx, top, since.Add(-time.Second), list)
	if err != nil {
		log.Printf("checkout: discard by %s in %s: %d files not checked: %v", by.m.ID, top, len(list), err)
	}
	for _, c := range cands {
		var gone, unchecked []string
		for _, f := range c.files {
			at := c.r.files.at[filepath.Join(top, f)]
			switch {
			case err != nil:
				unchecked = append(unchecked, f)
			case tracked[f] && !dirty[f] && (committed[f].IsZero() || committed[f].Before(at.Truncate(time.Second))):
				gone = append(gone, f)
			}
		}
		if len(gone)+len(unchecked) == 0 {
			continue
		}
		id := fmt.Sprintf("discard-%d-%s", e.at.UnixNano(), c.r.m.ID)
		owner, author := c.r.agent, by.agent
		h.checkout.add(by.m.ID, checkoutNotice{ID: id, Kind: "discard", At: e.at, Repo: top, Self: true, By: &author, Owner: &owner, Files: gone, Unchecked: unchecked})
		h.checkout.add(c.r.m.ID, checkoutNotice{ID: id, Kind: "discard", At: e.at, Repo: top, By: &author, Files: gone, Unchecked: unchecked})
	}
}

// discardState reads, for files, which differ from HEAD or are untracked
// (status), which HEAD has, and their newest commit since since.
func discardState(ctx context.Context, top string, since time.Time, files []string) (dirty, tracked map[string]bool, committed map[string]time.Time, err error) {
	specs := make([]string, len(files))
	for i, f := range files {
		specs[i] = ":(literal)" + f
	}
	qctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	fail := func(e error) {
		errOnce.Do(func() {
			firstErr = e
			cancel()
		})
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		args := make([]string, 0, 5+len(specs))
		args = append(args, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--")
		args = append(args, specs...)
		out, e := gitx.Run(qctx, top, nil, args...)
		if e != nil {
			fail(e)
			return
		}
		m := map[string]bool{}
		toks := strings.Split(string(out), "\x00")
		for i := 0; i < len(toks); i++ {
			t := toks[i]
			if len(t) < 4 {
				continue
			}
			m[t[3:]] = true
			if t[0] == 'R' || t[0] == 'C' {
				i++ // the source path follows
			}
		}
		dirty = m
	}()
	go func() {
		defer wg.Done()
		args := make([]string, 0, 6+len(specs))
		args = append(args, "ls-tree", "-r", "-z", "--name-only", "HEAD", "--")
		args = append(args, specs...)
		out, e := gitx.Run(qctx, top, nil, args...)
		if e != nil {
			fail(e)
			return
		}
		m := map[string]bool{}
		for _, f := range strings.Split(string(out), "\x00") {
			if f != "" {
				m[f] = true
			}
		}
		tracked = m
	}()
	go func() {
		defer wg.Done()
		c, e := committedSince(qctx, top, "HEAD", since, files)
		if e != nil {
			fail(e)
			return
		}
		committed = c
	}()
	wg.Wait()
	if firstErr != nil {
		return nil, nil, nil, firstErr
	}
	return dirty, tracked, committed, nil
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// wakeSoon asks the poll for another pass, so new notices reach the pages.
func (h *agentHub) wakeSoon() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// noticeKey is the part of an event that changes with a run's notices.
func noticeKey(list []checkoutNotice) string {
	ids := make([]string, len(list))
	for i, n := range list {
		ids[i] = n.ID
	}
	return strings.Join(ids, "\n")
}

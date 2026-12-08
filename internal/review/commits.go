package review

import (
	"bufio"
	"container/list"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/perfmode"
)

// The commits a run made (FT87-01, docs/api.md「本趟提交」).
//
// Transcripts cannot tell: most commits run with -q and print nothing. The
// checkout's HEAD reflog can: every commit, amend, merge commit, cherry-pick
// and revert moves HEAD and leaves an entry with its time (a fast-forward
// moves it to commits made elsewhere and is not one). A run's commits
// are the entries of those kinds inside its busy spans (busySpans, the same
// time rule as command changes). When another run working in the same
// checkout was busy at that time too, the entry names it instead of
// deciding.

// maxReflog bounds the reflog entries read (newest first); one more is
// read to know whether older ones exist and when the first of them was.
var maxReflog = 200

// Commit is one reflog entry of the run's checkout.
type Commit struct {
	SHA     string    `json:"sha"`
	Subject string    `json:"subject"`
	At      time.Time `json:"at"`
	// Action is commit, amend, merge, cherry-pick, revert or initial.
	Action string `json:"action"`
	// Replaced is the commit an amend replaced (HEAD before it), when the
	// read entries reach back that far.
	Replaced string `json:"replaced,omitempty"`
	// Root: the commit has no parent (its review base is the empty tree).
	Root bool `json:"root,omitempty"`
	// Others are the other runs (ids) busy in this checkout at that time.
	Others []string `json:"others,omitempty"`
}

// Busy is a run's busy spans, taken while its snapshot is held.
type Busy struct{ spans []span }

// BusyOf reads m's busy spans from its snapshot; the snapshot is not kept.
func BusyOf(m model.Manifest, snap model.Snapshot, now time.Time) Busy {
	return Busy{runSpans(m, snap, true, now)}
}

// BusyFunc is another run's busy time; ok false when its snapshot is not
// ready within wait (the run then counts as busy for its whole life).
type BusyFunc func(m model.Manifest, wait time.Duration) (b Busy, ok bool)

type reflogEntry struct {
	sha, action, subject string
	at                   time.Time
	root                 bool
	old                  string // HEAD before this entry ("" for the oldest read)
}

// reflogs caches each git directory's parsed reflog by its file's stamp in a
// bounded LRU so hitting the cap evicts only the oldest entries instead of
// flushing hot repositories simultaneously.
var reflogs = struct {
	sync.Mutex
	by    map[string]*reflogCached
	order list.List // MRU at Front, LRU at Back
}{by: map[string]*reflogCached{}}

type reflogCached struct {
	key       string
	elem      *list.Element
	mod, size int64
	log       reflogRead
}

// reflogRead is the commit entries among the newest maxReflog, and, when the
// reflog has more, the time of the first entry not read.
type reflogRead struct {
	entries []reflogEntry
	more    bool
	next    time.Time
}

const (
	defaultReflogCache = 1024
	ecoReflogCache     = 128
)

var maxReflogCache = defaultReflogCache

func effectiveReflogCache() int {
	if maxReflogCache == defaultReflogCache {
		return perfmode.Pick(defaultReflogCache, ecoReflogCache)
	}
	return maxReflogCache
}

// reflogAction maps a reflog subject ("commit (amend): msg") to the kinds a
// run's commits are; ok false for checkouts, resets, rebases, fast-forwards…
// A clean `git merge` (or pull) that made a merge commit reads
// "merge <name>: Merge made by the 'ort' strategy." (64 of the 200 entries
// of the integration checkout); a conflicted one ends as "commit (merge)".
func reflogAction(gs string) (string, bool) {
	head, rest, _ := strings.Cut(gs, ": ")
	if (strings.HasPrefix(head, "merge ") || head == "pull") && strings.HasPrefix(rest, "Merge made by") {
		return "merge", true
	}
	switch head {
	case "commit":
		return "commit", true
	case "commit (amend)":
		return "amend", true
	case "commit (merge)":
		return "merge", true
	case "commit (initial)":
		return "initial", true
	case "cherry-pick":
		return "cherry-pick", true
	case "revert":
		return "revert", true
	}
	return "", false
}

// Most workspace checkouts have only their creation/reset in HEAD's reflog.
// Asking git for each of those evicts useful entries from the bounded reflog
// cache on every refresh. Only rule out a small log with no commit actions;
// candidates, longer logs and read errors still use readReflog's Git parser.
// A log of at most maxReflog records has no Earlier tail. Keep no negative
// cache: a newly appended commit is visible on the very next read.
func reflogMayContainCommit(gitDir string) bool {
	path := filepath.Join(gitDir, "logs", "HEAD")
	info, err := os.Stat(path)
	if err != nil {
		return !os.IsNotExist(err)
	}
	if !info.Mode().IsRegular() {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for n := 0; scanner.Scan(); n++ {
		if n >= maxReflog {
			return true
		}
		_, message, ok := strings.Cut(scanner.Text(), "\t")
		if !ok { // Git also writes entries with no reflog message.
			continue
		}
		if strings.Contains(message, "\t") {
			return true // an ambiguous separator: leave parsing to Git
		}
		if _, ok := reflogAction(message); ok {
			return true
		}
	}
	return scanner.Err() != nil
}

// readReflog is the newest maxReflog HEAD reflog entries of the work tree at
// repo whose git directory is gitDir, read-only (gitx: --no-optional-locks).
// An unchanged logs/HEAD answers from the cache without git.
func readReflog(ctx context.Context, repo, gitDir string) (reflogRead, error) {
	logFile := filepath.Join(gitDir, "logs", "HEAD")
	info, statErr := os.Stat(logFile)
	if statErr == nil {
		reflogs.Lock()
		c, ok := reflogs.by[logFile]
		if ok && c.mod == info.ModTime().UnixNano() && c.size == info.Size() {
			reflogs.order.MoveToFront(c.elem)
			log := c.log
			reflogs.Unlock()
			return log, nil
		}
		reflogs.Unlock()
	} else if os.IsNotExist(statErr) {
		return reflogRead{}, nil // no reflog (core.logAllRefUpdates off, or no commit yet)
	}
	if !reflogMayContainCommit(gitDir) {
		return reflogRead{}, nil
	}
	raw, err := git(ctx, repo, "log", "-g", "-n", strconv.Itoa(maxReflog+1), "-z", "--date=unix", "--format=%H%x1f%gd%x1f%gs%x1f%P%x1f%s", "HEAD", "--")
	if err != nil {
		return reflogRead{}, err
	}
	var all []reflogEntry
	for _, rec := range strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00") {
		f := strings.SplitN(rec, "\x1f", 5)
		if len(f) != 5 {
			continue
		}
		// %gd with --date=unix is HEAD@{<seconds>}.
		sel := strings.TrimSuffix(f[1], "}")
		secs, err := strconv.ParseInt(sel[strings.LastIndex(sel, "{")+1:], 10, 64)
		if err != nil {
			continue
		}
		all = append(all, reflogEntry{sha: f[0], subject: f[4], at: time.Unix(secs, 0), action: f[2], root: f[3] == ""})
	}
	var read reflogRead
	if len(all) > maxReflog {
		read.more, read.next = true, all[maxReflog].at
	}
	for i, e := range all[:min(len(all), maxReflog)] {
		action, ok := reflogAction(e.action)
		if !ok {
			continue
		}
		e.action = action
		if i+1 < len(all) {
			e.old = all[i+1].sha
		}
		read.entries = append(read.entries, e)
	}
	if statErr == nil {
		reflogs.Lock()
		if existing, ok := reflogs.by[logFile]; ok {
			existing.mod = info.ModTime().UnixNano()
			existing.size = info.Size()
			existing.log = read
			reflogs.order.MoveToFront(existing.elem)
		} else {
			limit := effectiveReflogCache()
			if limit < 1 {
				limit = 1
			}
			for len(reflogs.by) >= limit {
				back := reflogs.order.Back()
				if back == nil {
					break
				}
				ev := back.Value.(*reflogCached)
				reflogs.order.Remove(back)
				delete(reflogs.by, ev.key)
			}
			ent := &reflogCached{
				key:  logFile,
				mod:  info.ModTime().UnixNano(),
				size: info.Size(),
				log:  read,
			}
			ent.elem = reflogs.order.PushFront(ent)
			reflogs.by[logFile] = ent
		}
		reflogs.Unlock()
	}
	return read, nil
}

// RunCommits lists run m's commits in its checkout (the work tree at repo,
// git directory gitDir), newest first. mine is m's busy time (BusyOf).
// busyOf answers for the other runs working in the same work tree. earlier
// is true when the reflog goes back further than was read and its first
// unread entry still lies in m's busy time: older commits may be missing.
func RunCommits(ctx context.Context, m model.Manifest, mine Busy, repo, gitDir string, busyOf BusyFunc) (list []Commit, earlier bool, err error) {
	read, err := readReflog(ctx, repo, gitDir)
	if err != nil {
		return nil, false, err
	}
	earlier = read.more && mine.reaches(read.next)
	var hits []reflogEntry
	var earliest time.Time
	for _, e := range read.entries {
		if !coversMerged(mine.spans, e.at) {
			continue
		}
		hits = append(hits, e)
		if earliest.IsZero() || e.at.Before(earliest) {
			earliest = e.at
		}
	}
	if len(hits) == 0 {
		return nil, earlier, nil
	}
	others, err := otherBusy(m, repo, earliest, busyOf)
	if err != nil {
		return nil, false, err
	}
	list = make([]Commit, 0, len(hits))
	seen := map[string]bool{}
	for _, e := range hits {
		if seen[e.sha] {
			continue // the same commit again (a cherry-pick that fast-forwarded to it)
		}
		seen[e.sha] = true
		c := Commit{SHA: e.sha, Subject: e.subject, At: e.at, Action: e.action, Root: e.root}
		if e.action == "amend" {
			c.Replaced = e.old
		}
		for _, o := range others {
			if coversMerged(o.spans, e.at) {
				c.Others = append(c.Others, o.run)
			}
		}
		list = append(list, c)
	}
	return list, earlier, nil
}

// reaches reports whether the busy time includes t or anything before it:
// an entry older than t may then be the run's too.
func (b Busy) reaches(t time.Time) bool {
	for _, s := range b.spans {
		if !s.from.After(t) {
			return true
		}
	}
	return false
}

type runBusy struct {
	run   string
	spans []span
}

// otherBusy is the busy time of the other runs working in the work tree at
// repo (a resolved work tree root) that had not ended before since.
func otherBusy(m model.Manifest, repo string, since time.Time, busyOf BusyFunc) ([]runBusy, error) {
	runs, err := store.List()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	deadline := now.Add(othersWait)
	var out []runBusy
	for _, o := range runs {
		// Only a run working in this very work tree can have moved its HEAD:
		// not one whose directory contains it (a workspace root) or lies in
		// a work tree nested inside it (BG135-01).
		if o.ID == m.ID || o.Demo || o.CWD == "" || gitx.WorkTreeOf(gitx.RealPath(o.CWD)) != repo || o.Created.After(now) {
			continue
		}
		rt, rtErr := store.ReadWrapperProcess(o.ID)
		hasRT := rtErr == nil
		if hasRT && rt.Exited != nil && rt.Exited.Add(busySlack).Before(since) {
			continue
		}
		b, ok := busyOf(o, max(time.Until(deadline), time.Millisecond))
		if !ok {
			b = Busy{runSpansWithRuntime(o, rt, hasRT, model.Snapshot{}, false, now)}
		}
		out = append(out, runBusy{o.ID, b.spans})
	}
	return out, nil
}

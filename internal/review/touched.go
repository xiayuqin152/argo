package review

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"loom/internal/gitx"
)

// Whether a thread's code changed after it was sent with 让 Agent 改
// (FT71-03, Note.Touched). Only line ranges are compared: the lines the
// anchor covered in the send's snapshot against the working tree now. An
// edit inside them, lines inserted right before or after them, a rewrite
// that loses the anchor and a deleted file are changes; edits elsewhere and
// lines that only moved are not. Whether the change is right is not judged.
const (
	TouchedYes = "changed"
	TouchedNo  = "unchanged"
)

// fixPoint takes the snapshots of a 让 Agent 改 send: the working tree as
// it is (the threads' SentBase, located in it), and the repository's review
// point (RV-01: 已看 files keep the content the user saw). A failed snapshot
// does not stop the send; the threads then get no mark and the previous
// review point stays. Nothing is recorded until delivery is confirmed.
func (s *Service) fixPoint(ctx context.Context, repo string, notes []Note) *sentFix {
	unlock := s.lockReviewPoint(repo)
	at := s.Notes.now().UTC() // order by snapshot, even if confirmation comes later
	marks, marksErr := s.Notes.Viewed(repo)
	var sent, point string
	var err, overErr error
	if marksErr != nil {
		sent, err = snapshotCommit(ctx, repo, nil)
		overErr = marksErr
	} else if len(marks) > 0 {
		sent, point, err, overErr = snapshotCommitPair(ctx, repo, marks)
	} else {
		sent, err = snapshotCommit(ctx, repo, nil)
		point = sent
	}
	unlock()
	if err != nil {
		log.Printf("review: send snapshot of %s: %v", repo, err)
		return &sentFix{} // clear the previous fix's lines; only an ask keeps them
	}
	if overErr != nil {
		log.Printf("review: review point of %s: %v", repo, overErr)
		point = ""
	}
	fix := &sentFix{base: sent, lines: map[string]*Lines{}}
	if point != "" {
		fix.point = SincePoint{Commit: point, At: at, Why: SinceFix}
	}
	files := map[string][]string{}
	for _, n := range notes {
		lines, ok := files[n.Path]
		if !ok {
			// Only what the snapshot holds: an ignored or oversized file
			// is not in it and its threads get no mark.
			if b, err := gitLimited(ctx, repo, maxFileBytes, "cat-file", "blob", sent+":"+n.Path); err == nil && len(b) <= maxFileBytes {
				lines = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
			}
			files[n.Path] = lines
		}
		if lines == nil {
			continue
		}
		if start, end, found := Relocate(lines, n); found {
			fix.lines[n.ID] = &Lines{StartLine: start, EndLine: end}
		}
	}
	return fix
}

// sentOpen reports whether n is an open thread sent with 让 Agent 改 whose
// anchor was found in the send's snapshot.
func sentOpen(n Note) bool {
	return n.SentToAgent && n.SentBase != "" && n.SentLines != nil && n.Status != StatusResolved
}

// hunk is the old side of a diff hunk: count lines from start; count 0 is
// an insertion after line start.
type hunk struct{ start, count int }

func (h hunk) touches(l Lines) bool {
	if h.count == 0 {
		return h.start >= l.StartLine-1 && h.start <= l.EndLine
	}
	return h.start <= l.EndLine && h.start+h.count-1 >= l.StartLine
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// changedHunks are the hunks of path between commit and the working tree,
// read through env's private index. A binary change is one hunk over the
// whole file. (streamGitEnv already passes --literal-pathspecs globally.)
func changedHunks(ctx context.Context, repo string, env []string, commit, path string) ([]hunk, error) {
	var hs []hunk
	sawOutput := false
	err := streamGitEnv(ctx, repo, env, '\n', func(line []byte) bool {
		sawOutput = true
		if bytes.HasPrefix(line, []byte("@@ -")) {
			if h, ok := parseHunkLine(string(line)); ok {
				hs = append(hs, h)
			}
		}
		return true
	}, "-c", "core.quotepath=off", "diff", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "-U0", commit, "--", path)
	if err != nil {
		return nil, err
	}
	if len(hs) == 0 && sawOutput {
		hs = []hunk{{start: 1, count: int(^uint(0) >> 1)}}
	}
	return hs, nil
}

func parseHunkLine(line string) (hunk, bool) {
	m := hunkHeader.FindStringSubmatch(line)
	if m == nil {
		return hunk{}, false
	}
	h := hunk{count: 1}
	h.start, _ = strconv.Atoi(m[1])
	if m[2] != "" {
		h.count, _ = strconv.Atoi(m[2])
	}
	return h, true
}

// parseDiffHeaderPath extracts the repo-relative path from a `--no-renames`
// `diff --git a/<p> b/<p>` or C-quoted `diff --git "a/<p>" "b/<p>"` header.
func parseDiffHeaderPath(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "diff --git ")
	if !ok || len(rest) < 5 || len(rest)%2 == 0 {
		return "", false
	}
	half := len(rest) / 2
	if rest[half] != ' ' {
		return "", false
	}
	left, right := rest[:half], rest[half+1:]
	if strings.HasPrefix(left, "a/") && strings.HasPrefix(right, "b/") && left[2:] == right[2:] {
		return left[2:], true
	}
	if strings.HasPrefix(left, `"a/`) && strings.HasSuffix(left, `"`) &&
		strings.HasPrefix(right, `"b/`) && strings.HasSuffix(right, `"`) &&
		left[3:] == right[3:] {
		unquoted, err := strconv.Unquote(left)
		if err != nil {
			return "", false
		}
		if p, ok := strings.CutPrefix(unquoted, "a/"); ok {
			return p, true
		}
	}
	return "", false
}

// changedHunksBatch runs one batched `git diff` per chunk of paths (instead of
// one subprocess per path) and parses per-file hunks identically to
// changedHunks, falling back to per-path diffs only if a batch fails.
func changedHunksBatch(ctx context.Context, repo string, env []string, commit string, paths []string) map[string][]hunk {
	result := make(map[string][]hunk, len(paths))
	if len(paths) == 0 {
		return result
	}
	if len(paths) == 1 {
		if hs, err := changedHunks(ctx, repo, env, commit, paths[0]); err == nil {
			result[paths[0]] = hs
		}
		return result
	}
	const (
		maxBatchPaths = 500
		maxBatchBytes = 64 << 10
	)
	for start := 0; start < len(paths); {
		end := start
		argBytes := 0
		for end < len(paths) && end-start < maxBatchPaths {
			specLen := len(paths[end]) + 1
			if end > start && argBytes+specLen > maxBatchBytes {
				break
			}
			argBytes += specLen
			end++
		}
		chunk := paths[start:end]
		start = end

		args := make([]string, 0, 17+len(chunk))
		args = append(args,
			"-c", "core.quotepath=off",
			"-c", "diff.noprefix=false",
			"-c", "diff.mnemonicPrefix=false",
			"diff",
			"--src-prefix=a/", "--dst-prefix=b/",
			"--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "-U0", commit, "--",
		)
		args = append(args, chunk...)
		chunkSet := make(map[string]bool, len(chunk))
		for _, p := range chunk {
			chunkSet[p] = true
		}
		chunkHunks := make(map[string][]hunk, len(chunk))
		hadSection := make(map[string]bool, len(chunk))
		var curPath string
		err := streamGitEnv(ctx, repo, env, '\n', func(line []byte) bool {
			if bytes.HasPrefix(line, []byte("diff --git ")) {
				if p, ok := parseDiffHeaderPath(string(line)); ok && chunkSet[p] {
					curPath = p
					hadSection[p] = true
				} else {
					curPath = ""
				}
				return true
			}
			if curPath == "" || !bytes.HasPrefix(line, []byte("@@ -")) {
				return true
			}
			if h, ok := parseHunkLine(string(line)); ok {
				chunkHunks[curPath] = append(chunkHunks[curPath], h)
			}
			return true
		}, args...)
		if err != nil {
			for _, p := range chunk {
				if hs, perr := changedHunks(ctx, repo, env, commit, p); perr == nil {
					result[p] = hs
				}
			}
			continue
		}
		for _, p := range chunk {
			result[p] = chunkHunks[p]
		}
		for p := range hadSection {
			if len(result[p]) == 0 {
				result[p] = []hunk{{start: 1, count: int(^uint(0) >> 1)}}
			}
		}
	}
	return result
}

// sentIndex is a private index holding only paths, as commit has them: the
// diff against commit then reads just those files of the working tree,
// untracked ones included, without copying the user's index or scanning
// the untracked files (BG142-02). done removes it.
func sentIndex(ctx context.Context, repo, commit string, paths []string) (env []string, done func(), err error) {
	dir, err := os.MkdirTemp("", "loom-review-touched-")
	if err != nil {
		return nil, nil, err
	}
	done = func() { os.RemoveAll(dir) }
	env = []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	entries, err := git(ctx, repo, append([]string{"ls-tree", "-r", "-z", "--full-tree", commit, "--"}, paths...)...)
	if err == nil {
		_, err = gitx.RunEnv(ctx, repo, env, entries, "-c", "core.splitIndex=false", "update-index", "-z", "--index-info")
	}
	if err != nil {
		done()
		return nil, nil, err
	}
	return env, done, nil
}

// markTouched sets Touched on repo's open threads sent with 让 Agent 改:
// one private index per send snapshot, batched diff per snapshot. A snapshot
// git has pruned leaves the mark unknown ("").
func markTouched(ctx context.Context, repo string, notes []Note) {
	byBase := map[string][]int{}
	for i, n := range notes {
		if n.Repo == repo && sentOpen(n) {
			byBase[n.SentBase] = append(byBase[n.SentBase], i)
		}
	}
	for base, idx := range byBase {
		paths := []string{}
		seen := map[string]bool{}
		for _, i := range idx {
			if p := notes[i].Path; !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
		env, done, err := sentIndex(ctx, repo, base, paths)
		if err != nil {
			continue // pruned
		}
		hunks := changedHunksBatch(ctx, repo, env, base, paths)
		done()
		for _, i := range idx {
			n := &notes[i]
			hs, ok := hunks[n.Path]
			if !ok {
				continue
			}
			n.Touched = TouchedNo
			for _, h := range hs {
				if h.touches(*n.SentLines) {
					n.Touched = TouchedYes
					break
				}
			}
		}
	}
}

// SentSummary is GET /api/review/sent: the open threads last sent to an
// Agent with 让 Agent 改, by whether their code changed since (the
// session pane's line). Total - Changed - Unchanged could not be compared.
type SentSummary struct {
	Total     int        `json:"total"`
	Changed   int        `json:"changed"`
	Unchanged int        `json:"unchanged"`
	Untouched []SentNote `json:"untouched"`
}

// SentNote names an unchanged thread for opening the review on it.
type SentNote struct {
	ID        string `json:"id"`
	Repo      string `json:"repo"`
	Path      string `json:"path"`
	StartLine int    `json:"startLine"`
}

// sentSummary counts run's threads that in reports as the caller's.
func (s *Service) sentSummary(ctx context.Context, in func(Note) bool, run string) (SentSummary, error) {
	sum := SentSummary{Untouched: []SentNote{}}
	all, err := s.Notes.FixedBy(run)
	if err != nil {
		return sum, err
	}
	byRepo := map[string][]Note{}
	for _, n := range all {
		if sentOpen(n) && in(n) {
			byRepo[n.Repo] = append(byRepo[n.Repo], n)
		}
	}
	for repo, list := range byRepo {
		markTouched(ctx, repo, list)
		for _, n := range list {
			sum.Total++
			switch n.Touched {
			case TouchedYes:
				sum.Changed++
			case TouchedNo:
				sum.Unchanged++
				sum.Untouched = append(sum.Untouched, SentNote{ID: n.ID, Repo: n.Repo, Path: n.Path, StartLine: n.StartLine})
			}
		}
	}
	sort.Slice(sum.Untouched, func(i, j int) bool {
		a, b := sum.Untouched[i], sum.Untouched[j]
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.StartLine < b.StartLine
	})
	return sum, nil
}

func (s *Service) httpSent(w http.ResponseWriter, r *http.Request) {
	ws, err := s.ws(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	run := r.URL.Query().Get("run")
	if !sentToID.MatchString(run) {
		fail(w, invalid("run 不合法"))
		return
	}
	inRepo := map[string]bool{}
	inWS := func(n Note) bool {
		if ok, cached := inRepo[n.Repo]; cached {
			return ok
		}
		ok := noteInWS(ws, n) == nil
		inRepo[n.Repo] = ok
		return ok
	}
	sum, err := s.sentSummary(r.Context(), inWS, run)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

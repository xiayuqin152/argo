package providers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/gitx"
)

// FT29-04: when a worktree task ends, its changes against the base are
// scanned for guard regressions a reviewer easily misses in a long diff:
// skipped tests, lint suppressions, deleted test files and assertions removed
// from test files. A fixed table, no configuration; it never changes the
// outcome, the card just asks the user to look.

// Guard rules.
const (
	GuardSkip    = "skip"    // a test skipped
	GuardLint    = "lint"    // a lint or type check suppressed
	GuardDeleted = "deleted" // a test file deleted
	GuardAssert  = "assert"  // assertions removed net from a test file
)

var guardLine = []struct {
	rule string
	re   *regexp.Regexp
}{
	{GuardSkip, regexp.MustCompile(`\b[tb]\.Skip(?:Now|f)?\(`)},                        // Go
	{GuardSkip, regexp.MustCompile(`\b(?:it|describe|test|context|suite)\.skip\(`)},    // JS
	{GuardSkip, regexp.MustCompile(`\bx(?:it|describe|test)\(`)},                       // JS
	{GuardSkip, regexp.MustCompile(`@(?:pytest\.mark\.skip(?:if)?|unittest\.skip)\b`)}, // Python
	{GuardSkip, regexp.MustCompile(`#\[ignore\]`)},                                     // Rust
	{GuardLint, regexp.MustCompile(`//\s*nolint\b`)},
	{GuardLint, regexp.MustCompile(`eslint-disable`)},
	{GuardLint, regexp.MustCompile(`@ts-ignore\b`)},
}

var (
	testFile      = regexp.MustCompile(`(?:_test\.[^/]+|\.test\.[^/]+|(?:^|/)test_[^/]+\.py)$`)
	assertionLine = regexp.MustCompile(`\b(?:assert\w*|expect|require\.\w+|t\.(?:Error|Errorf|Fatal|Fatalf|Fail|FailNow)|self\.assert\w+)\s*[(.]`)
)

// GuardHit is one finding: a file, the new-side line (0 for a file-level
// finding) and the line's text or what happened to the file.
type GuardHit struct {
	Rule string `json:"rule"`
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// TaskGuard is the scan of an ended worktree task (meta guard).
type TaskGuard struct {
	Hits  []GuardHit `json:"hits"`
	Total int        `json:"total"` // Hits keeps the first maxGuardHits
	At    time.Time  `json:"at"`
	Error string     `json:"error,omitempty"`
	// Unscanned are untracked files over the read budget (first
	// maxGuardHits of UnscannedTotal), listed by name and never read.
	Unscanned      []string `json:"unscanned,omitempty"`
	UnscannedTotal int      `json:"unscanned_total,omitempty"`
}

const maxGuardHits = 100

// The scan runs after the Argo check and task wait waits for it, so a task
// that leaves big untracked output (a CSV export, logs, thousands of
// generated files) must not hold either (BG497-01): untracked files are read
// within these budgets, and the whole scan within guardTimeout.
var (
	guardFileBytes  int64 = 1 << 20
	guardTotalBytes int64 = 8 << 20
	guardTimeout          = 30 * time.Second
)

// guardFindings scans unified-diff text. Added lines carry their new-side
// line numbers from the hunk headers; removed lines only count towards a
// test file's net assertion loss.
func guardFindings(diff string) []GuardHit {
	var hits []GuardHit
	var path, oldPath string
	// header: between `diff --git` and the file's first hunk. Inside a hunk
	// a removed `-- note` reads `--- note` (BG496-02).
	var deleted, header bool
	line, asserts := 0, 0
	flush := func() {
		switch {
		case deleted && testFile.MatchString(oldPath):
			hits = append(hits, GuardHit{Rule: GuardDeleted, Path: oldPath, Text: "删除了测试文件"})
		case !deleted && asserts > 0 && testFile.MatchString(path):
			hits = append(hits, GuardHit{Rule: GuardAssert, Path: path, Text: fmt.Sprintf("净删除 %d 行断言", asserts)})
		}
		path, oldPath, deleted, asserts = "", "", false, 0
	}
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			flush()
			header = true
		case header && strings.HasPrefix(l, "--- "):
			oldPath = strings.TrimPrefix(strings.TrimPrefix(l, "--- "), "a/")
		case header && strings.HasPrefix(l, "+++ "):
			if p := strings.TrimPrefix(l, "+++ "); p == "/dev/null" {
				deleted = true
			} else {
				path = strings.TrimPrefix(p, "b/")
			}
		case strings.HasPrefix(l, "@@ "):
			header = false
			// @@ -a,b +c,d @@
			if f := strings.Fields(l); len(f) > 2 {
				start, _, _ := strings.Cut(strings.TrimPrefix(f[2], "+"), ",")
				line, _ = strconv.Atoi(start)
			}
		case strings.HasPrefix(l, "+"):
			text := l[1:]
			for _, r := range guardLine {
				if r.re.MatchString(text) {
					hits = append(hits, GuardHit{Rule: r.rule, Path: path, Line: line, Text: model.ClipMasked(model.Clean(strings.TrimSpace(text)), 200)})
					break
				}
			}
			if assertionLine.MatchString(text) {
				asserts--
			}
			line++
		case strings.HasPrefix(l, "-"):
			if assertionLine.MatchString(l[1:]) {
				asserts++
			}
		case strings.HasPrefix(l, " "):
			line++
		}
	}
	flush()
	return hits
}

// taskGuard scans the worktree against its base in one layer: `git diff
// <base>` is the committed, staged and unstaged work together, so a line is
// never counted twice; untracked files are read as additions.
func taskGuard(w *TaskWorktree) TaskGuard {
	g := TaskGuard{Hits: []GuardHit{}, At: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(context.Background(), guardTimeout)
	defer cancel()
	runIn := func(dir string, args ...string) (string, error) {
		out, err := gitx.Run(ctx, dir, nil, gitx.WithoutHooks(append([]string{"-c", "core.quotePath=false"}, args...)...)...)
		if ctx.Err() != nil {
			return "", fmt.Errorf("扫描超过 %s，没有扫完", guardTimeout)
		}
		return string(out), err
	}
	run := func(args ...string) (string, error) {
		return runIn(w.Path, args...)
	}
	base := w.BaseCommit
	if w.Adopted || base == "" {
		// An adopted worktree is measured from the live merge-base; w.Base is
		// resolved in w.Repo so detached-HEAD main checkouts (w.Base == "HEAD")
		// do not collapse to w.Path's own HEAD.
		liveBase, err := func() (string, error) {
			if w.Base == "" {
				return "", fmt.Errorf("base 为空")
			}
			wtHead, err := run("rev-parse", "--verify", "--quiet", "HEAD")
			if err != nil {
				return "", err
			}
			wtHead = strings.TrimSpace(wtHead)
			if wtHead == "" {
				return "", fmt.Errorf("工作树 HEAD 为空")
			}
			baseDir := firstNonEmpty(w.Repo, w.Path)
			resolvedBase := resolveBaseRefContext(ctx, baseDir, w.Base)
			if ctx.Err() != nil {
				return "", fmt.Errorf("扫描超过 %s，没有扫完", guardTimeout)
			}
			out, err := runIn(baseDir, "merge-base", "--end-of-options", resolvedBase, wtHead)
			if err != nil {
				return "", err
			}
			sha := strings.TrimSpace(out)
			if sha == "" {
				return "", fmt.Errorf("merge-base 返回空")
			}
			return sha, nil
		}()
		if ctx.Err() != nil {
			g.Error = fmt.Sprintf("扫描超过 %s，没有扫完", guardTimeout)
			return g
		}
		if err == nil {
			base = liveBase
		} else if base == "" {
			g.Error = "找不到 base：" + err.Error()
			return g
		}
	}
	diff, err := run("diff", "--no-color", "--no-ext-diff", "-M", base)
	if err != nil {
		g.Error = err.Error()
		return g
	}
	untracked, err := run("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		g.Error = err.Error()
		return g
	}
	var read int64
	for _, p := range strings.Split(untracked, "\x00") {
		if ctx.Err() != nil {
			g.Error = fmt.Sprintf("扫描超过 %s，没有扫完", guardTimeout)
			return g
		}
		if p == "" {
			continue
		}
		// Lstat: a symlink is its link text, as --no-index diffs it.
		if info, err := os.Lstat(filepath.Join(w.Path, p)); err == nil && info.Mode().IsRegular() {
			if info.Size() > guardFileBytes || read+info.Size() > guardTotalBytes {
				if g.UnscannedTotal++; len(g.Unscanned) < maxGuardHits {
					g.Unscanned = append(g.Unscanned, p)
				}
				continue
			}
			read += info.Size()
		}
		// --no-index exits 1 when the files differ, which they do.
		out, err := run("diff", "--no-color", "--no-index", "--", os.DevNull, p)
		if err != nil && gitx.ExitCode(err) != 1 {
			g.Error = err.Error()
			return g
		}
		diff += out
	}
	hits := guardFindings(diff)
	g.Total = len(hits)
	g.Hits = hits[:min(len(hits), maxGuardHits)]
	return g
}

// GuardSummary is the card's sentence after 「需要你看一眼：」, or "".
func GuardSummary(g *TaskGuard) string {
	if g == nil {
		return ""
	}
	n := map[string]int{}
	for _, h := range g.Hits {
		n[h.Rule]++
	}
	var added, other []string
	if n[GuardSkip] > 0 {
		added = append(added, fmt.Sprintf("%d 处跳过测试", n[GuardSkip]))
	}
	if n[GuardLint] > 0 {
		added = append(added, fmt.Sprintf("%d 处 lint 忽略", n[GuardLint]))
	}
	if n[GuardDeleted] > 0 {
		other = append(other, fmt.Sprintf("删除 %d 个测试文件", n[GuardDeleted]))
	}
	if n[GuardAssert] > 0 {
		other = append(other, fmt.Sprintf("%d 个测试文件净删除断言", n[GuardAssert]))
	}
	if g.UnscannedTotal > 0 {
		other = append(other, fmt.Sprintf("%d 个未跟踪文件超出扫描预算，未读取", g.UnscannedTotal))
	}
	parts := other
	if len(added) > 0 {
		parts = append([]string{"新增 " + strings.Join(added, "、")}, other...)
	}
	return strings.Join(parts, "，")
}

// guarded reports a task whose end is scanned: a worktree task that ended
// other than by cancellation.
func guarded(t TaskMeta) bool {
	return t.Worktree != nil && t.Worktree.RemovedAt == nil && t.Ended() && t.Status != TaskCancelled
}

// recordTaskGuard is run by the task's runner once the task ended.
func recordTaskGuard(t TaskMeta) {
	if !guarded(t) {
		return
	}
	g := taskGuard(t.Worktree)
	if _, err := updateTask(t.ID, func(m *TaskMeta) bool { m.Guard = &g; return true }); err != nil {
		fmt.Fprintln(os.Stderr, "argo task: record guard:", err)
	}
}

// guardPending: the runner has yet to record the guard; task wait returns it
// with the result (the scan is a few git reads).
func guardPending(t TaskMeta) bool {
	return guarded(t) && t.Guard == nil && t.RunnerPID > 0 && taskRunnerAlive(t)
}

package watch

import (
	"bufio"
	"context"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"loom/internal/gitx"
)

// One check-ignore process per directory batch. --non-matching gives us
// a reply for each name, so the next level can skip ignored trees without
// starting a new Git process or listing the entire checkout.
type ignoreCheck struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func startIgnoreCheck(ctx context.Context, r *root) (*ignoreCheck, error) {
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "check-ignore", "--stdin", "-z", "--verbose", "--non-matching")
	cmd.Dir = r.real
	cmd.Env = append(os.Environ(), "GIT_DIR="+r.gitDir, "GIT_WORK_TREE="+r.real, "GIT_FLUSH=1", "GIT_TERMINAL_PROMPT=0")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &ignoreCheck{cmd: cmd, in: in, out: bufio.NewReader(out)}, nil
}

func (c *ignoreCheck) ignored(dirs []string) (map[string]bool, error) {
	// Check the existing directory itself. A trailing slash would match
	// dir/* even when !dir/keep.go makes the directory worth watching.
	var names strings.Builder
	for _, dir := range dirs {
		rel, err := filepath.Rel(c.cmd.Dir, dir)
		if err != nil {
			return nil, err
		}
		names.WriteString("./") // a leading colon in a name is not pathspec magic
		names.WriteString(filepath.ToSlash(rel))
		names.WriteByte(0)
	}
	// Drain stdout while writing: either pipe can fill on a wide tree.
	sent := make(chan error, 1)
	go func() {
		_, err := io.WriteString(c.in, names.String())
		sent <- err
	}()
	ignored := make(map[string]bool)
	for _, dir := range dirs {
		// -v -z emits source, line, pattern, pathname. A negated pattern
		// includes the path. An unmatched path has an empty pattern.
		for i := range 4 {
			field, err := c.out.ReadSlice(0)
			if i == 2 && len(field) > 0 && field[0] != 0 && field[0] != '!' {
				ignored[dir] = true
			}
			// Only the first byte matters, even for a long pattern.
			for err == bufio.ErrBufferFull {
				_, err = c.out.ReadSlice(0)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	return ignored, <-sent
}

func (c *ignoreCheck) close() error {
	c.in.Close()
	err := c.cmd.Wait()
	if gitx.ExitCode(err) == 1 { // no paths ignored
		return nil
	}
	return err
}

// A directory job always names an absolute path. The empty job folds
// rule changes into that same per-root batch.
const recheckRules = ""

func (r *root) rulesChangedLocked(dir string) {
	r.ignoreRev++
	if r.ruleScopes == nil {
		r.ruleScopes = map[string]bool{}
	}
	r.ruleScopes[dir] = true
}

// Index-only changes can expose skipped children. When ignore rules
// change, also check the watches under their scope using the hub's tree.
func (h *Hub) appendRuleDirsLocked(r *root, dirs []string) []string {
	scopes := r.ruleScopes
	r.ruleScopes = nil
	queue := slices.Collect(maps.Keys(scopes))
	for i := 0; i < len(queue); i++ {
		for child := range h.dirChildren[queue[i]] {
			if !h.dirs[child][r] {
				continue
			}
			dirs = append(dirs, child)
			if !scopes[child] {
				scopes[child] = true
				queue = append(queue, child)
			}
		}
	}
	for parent, children := range r.ignored {
		if scopes[""] || scopes[parent] {
			dirs = slices.AppendSeq(dirs, maps.Keys(children))
		}
	}
	return dirs
}

func (r *root) forgetSkipLocked(dir string) {
	if len(r.ignored) == 0 {
		return
	}
	parent := filepath.Dir(dir)
	children := r.ignored[parent]
	if ignored, ok := children[dir]; ok {
		if !ignored {
			r.gitSkips--
		}
		delete(children, dir)
		if len(children) == 0 {
			delete(r.ignored, parent)
		}
	}
}

func (h *Hub) filterIgnored(r *root, dirs []string, skipped map[string]bool, rev uint64, fresh int) []string {
	visible, _ := h.filterIgnoredDirs(r, dirs, skipped, rev, fresh, true)
	return visible
}

func (h *Hub) filterIgnoredDirs(r *root, dirs []string, skipped map[string]bool, rev uint64, fresh int, deferStale bool) ([]string, bool) {
	if h.IncludeIgnored != nil {
		for dir := range skipped {
			rel, err := filepath.Rel(r.real, dir)
			if err == nil && !skipName(filepath.Base(dir)) && h.IncludeIgnored(filepath.ToSlash(rel)) {
				delete(skipped, dir)
			}
		}
	}
	var remove []string
	h.mu.Lock()
	if !h.activeLocked(r) {
		h.mu.Unlock()
		return nil, false
	}
	if rev != r.ignoreRev {
		// Git's answer predates an index or ignore rule change.
		if deferStale {
			h.enqueueDirsLocked(r, dirs[:fresh]...)
			if fresh < len(dirs) {
				r.rulesChangedLocked(r.real)
				h.enqueueDirsLocked(r, recheckRules)
			}
		}
		h.mu.Unlock()
		return nil, true
	}
	// Reclaim the whole quota before installing any newly visible tree.
	for dir := range skipped {
		if _, watched := r.dirs[dir]; watched {
			h.removeTreeLocked(dir, r, &remove)
		}
	}
	visible := dirs[:0]
	for i, dir := range dirs {
		parent := filepath.Dir(dir)
		if !r.canDescendLocked(parent) {
			continue
		}
		r.forgetSkipLocked(dir)
		ignored := skipped[dir]
		if ignored || skipName(filepath.Base(dir)) {
			if r.ignored[parent] == nil {
				r.ignored[parent] = map[string]bool{}
			}
			r.ignored[parent][dir] = ignored
			if !ignored {
				r.gitSkips++
			}
		} else if _, owned := r.dirs[dir]; !owned || i < fresh {
			visible = append(visible, dir)
		}
	}
	h.mu.Unlock()
	h.removeWatches(remove)
	return visible, false
}

package server

// File completion for the Agent composer's @ (docs/api.md v1.22 #6):
// GET /api/complete?ws=&cwd=&q=&limit=20 → [{path, dir}], paths relative to
// cwd. cwd must be a directory inside the workspace; listing is
// `git ls-files` (tracked plus untracked, not ignored) under cwd, the main
// checkouts of a repos/<repo>/main workspace root, or a bounded walk outside
// git; a q with "/" lists that directory (listCompletions). A list the cap
// cut ends with {note}. Read-only.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

var completeMaxFiles = 50000 // a var for tests

type completion struct {
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	// Note is a last entry without a path that says the list is cut.
	Note string `json:"note,omitempty"`
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cwd, err := s.terminalCWD(q.Get("ws"), q.Get("cwd"))
	if err != nil {
		fail(w, err)
		return
	}
	limit := 20
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			fail(w, invalid("limit 不合法"))
			return
		}
		limit = min(n, 200)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	// FT121-01: a typed directory is listed on its own (its git files, or
	// one level outside git), not looked for in the whole list.
	query, prefix := strings.TrimPrefix(q.Get("q"), "@"), ""
	if strings.HasPrefix(query, "/") || strings.HasPrefix(query, "~/") {
		writeJSON(w, http.StatusOK, completeAbsolute(query, limit))
		return
	}
	if i := strings.LastIndex(query, "/"); i >= 0 {
		if dir, err := s.terminalCWD(q.Get("ws"), filepath.Join(cwd, query[:i])); err == nil && dir != cwd {
			cwd, prefix, query = dir, query[:i+1], query[i+1:]
		}
	}
	files, partial, err := listCompletions(ctx, cwd, prefix != "")
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("列文件失败：%w", err))
		return
	}
	res := rankCompletions(files, query, limit)
	for i := range res {
		res[i].Path = prefix + res[i].Path
	}
	if partial {
		res = append(res, completion{Note: completePartial})
	}
	writeJSON(w, http.StatusOK, res)
}

// completeAbsolute lists the one directory an absolute or "~/" query names
// (FT121-02: a report under /tmp, a memory file under ~/.claude): names
// only, not recursive, as absolute paths; dot files only when the typed
// name starts with a dot. A directory that cannot be read is a note saying
// why. It reads what the loomd user can read, as the Agents' own shells do.
func completeAbsolute(query string, limit int) []completion {
	i := strings.LastIndex(query, "/")
	dir, name := query[:i+1], query[i+1:]
	abs := dir
	if strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return []completion{{Note: "找不到主目录：" + err.Error()}}
		}
		abs = filepath.Join(home, dir[2:]) + "/"
		if dir == "~/" {
			abs = home + "/"
		}
	}
	entries, err := os.ReadDir(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return []completion{{Note: "目录不存在：" + abs}}
	case errors.Is(err, fs.ErrPermission):
		return []completion{{Note: "没有权限读取：" + abs}}
	case err != nil:
		return []completion{{Note: "读不了 " + abs + "：" + err.Error()}}
	}
	var files []string
	partial := false
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, ".") && !strings.HasPrefix(name, ".") {
			continue
		}
		if len(files) >= completeMaxFiles {
			partial = true
			break
		}
		if e.IsDir() || e.Type()&fs.ModeSymlink != 0 && isDir(filepath.Join(abs, n)) {
			n += "/"
		}
		files = append(files, n)
	}
	res := rankCompletions(files, name, limit)
	for i := range res {
		res[i].Path = abs + res[i].Path
	}
	if partial {
		res = append(res, completion{Note: completePartial})
	}
	return res
}

// completePartial ends a list cut at completeMaxFiles: never cut silently.
const completePartial = "只列出了部分文件，输入更完整的路径"

// listCompletions lists files (and their directories) under cwd, relative:
// `git ls-files` inside a work tree; outside one, a workspace root with the
// repos/<repo>/main layout lists its own files and each main checkout's git
// files, the cap split evenly (FT121-01: worktrees are not listed, they
// repeat the main checkout); anything else is a bounded walk, or one level
// with shallow. partial says the cap cut the list. A failing git or a walk
// cut short by the deadline is an error, not "no files".
func listCompletions(ctx context.Context, cwd string, shallow bool) (files []string, partial bool, err error) {
	files, partial, inGit, err := gitFiles(ctx, cwd, completeMaxFiles)
	switch {
	case err != nil:
		return nil, false, err
	case inGit:
	case shallow:
		return levelFiles(cwd, completeMaxFiles) // directories marked already
	default:
		repos, _ := filepath.Glob(filepath.Join(cwd, "repos", "*", "main"))
		share := completeMaxFiles / (len(repos) + 1)
		var skip string
		if len(repos) > 0 {
			skip = "repos"
		}
		files, partial, err = walkFiles(ctx, cwd, share, skip)
		for _, repo := range repos {
			if err != nil {
				break
			}
			got, cut, inGit, gerr := gitFiles(ctx, repo, share)
			if gerr != nil || !inGit {
				// One broken checkout leaves the others listed, and says so.
				partial = true
				continue
			}
			rel, _ := filepath.Rel(cwd, repo)
			for _, f := range got {
				files = append(files, filepath.Join(rel, f))
			}
			partial = partial || cut
		}
	}
	if err != nil {
		return nil, false, err
	}
	dirs := map[string]bool{}
	for _, f := range files {
		for d := filepath.Dir(f); d != "." && d != "/" && !dirs[d]; d = filepath.Dir(d) {
			dirs[d] = true
		}
	}
	for d := range dirs {
		files = append(files, d+"/")
	}
	return files, partial, nil
}

// gitFiles is `git ls-files` (tracked plus untracked, not ignored) under
// dir, at most max; inGit is false outside a work tree. Entries outside a
// partial (sparse) checkout's directory set are skipped: they are in the
// index but not on disk, so they cannot be attached to a prompt.
func gitFiles(ctx context.Context, dir string, max int) (files []string, partial, inGit bool, err error) {
	cmd := exec.CommandContext(ctx, "git", "-c", "core.quotepath=off", "ls-files", "-t", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C") // the "not a git repository" check reads stderr
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return nil, false, false, ctx.Err()
	case strings.Contains(stderr.String(), "not a git repository"):
		return nil, false, false, nil
	default:
		return nil, false, false, fmt.Errorf("git ls-files: %v %s", err, strings.TrimSpace(stderr.String()))
	}
	for _, f := range bytes.Split(out, []byte{0}) {
		if len(f) == 0 {
			continue
		}
		// -t prefixes every record with its tag and a space: H/S/M/… for
		// cached entries, "?" for untracked.
		if len(f) > 2 && f[1] == ' ' {
			if f[0] == 'S' {
				continue // skip-worktree: in the repository, not on disk
			}
			f = f[2:]
		}
		if len(files) >= max {
			return files, true, true, nil
		}
		files = append(files, string(f))
	}
	return files, false, true, nil
}

// walkFiles walks dir for at most max files, hidden directories,
// node_modules and the top-level directory skip left out.
func walkFiles(ctx context.Context, dir string, max int, skip string) (files []string, partial bool, err error) {
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if p == dir {
				return err
			}
			return nil // an unreadable entry below dir: skip it
		}
		name := d.Name()
		if p != dir && d.IsDir() && (strings.HasPrefix(name, ".") || name == "node_modules" || (skip != "" && p == filepath.Join(dir, skip))) {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			if len(files) >= max {
				partial = true
				return fs.SkipAll
			}
			if rel, err := filepath.Rel(dir, p); err == nil {
				files = append(files, rel)
			}
		}
		return nil
	})
	return files, partial, err
}

// levelFiles lists dir's own entries (directories with a trailing "/"),
// hidden ones included: the user typed the directory.
func levelFiles(dir string, max int) ([]string, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, err
	}
	var files []string
	for _, e := range entries {
		if len(files) >= max {
			return files, true, nil
		}
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		files = append(files, name)
	}
	return files, false, nil
}

// rankCompletions keeps the entries matching q (case-insensitive, all
// characters in order) and sorts them: base name prefix, then base name
// substring, then path substring, then the rest; shorter paths first.
func rankCompletions(files []string, q string, limit int) []completion {
	q = strings.ToLower(strings.TrimPrefix(q, "@"))
	type scored struct {
		path  string
		score int
	}
	var out []scored
	for _, f := range files {
		lower := strings.ToLower(f)
		base := strings.ToLower(filepath.Base(strings.TrimSuffix(f, "/")))
		score := 0
		switch {
		case q == "":
			score = 1
		case strings.HasPrefix(base, q):
			score = 4
		case strings.Contains(base, q):
			score = 3
		case strings.Contains(lower, q):
			score = 2
		case subsequence(lower, q):
			score = 1
		}
		if score > 0 {
			out = append(out, scored{f, score})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		if len(out[i].path) != len(out[j].path) {
			return len(out[i].path) < len(out[j].path)
		}
		return out[i].path < out[j].path
	})
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]completion, len(out))
	for i, x := range out {
		res[i] = completion{Path: strings.TrimSuffix(x.path, "/"), Dir: strings.HasSuffix(x.path, "/")}
	}
	return res
}

func subsequence(s, q string) bool {
	for _, r := range q {
		i := strings.IndexRune(s, r)
		if i < 0 {
			return false
		}
		s = s[i+len(string(r)):]
	}
	return true
}

// slashCommands is GET /api/slash-commands: the built-in commands of each
// CLI the composer completes after "/" (FT118-01), loomd's own table.
func (s *Server) slashCommands(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string][]providers.SlashCommand{
		"claude": providers.SlashCommands("claude"),
		"codex":  providers.SlashCommands("codex"),
	})
}

// FT177-01: the composer's @ also offers the workspace's recent Agent
// sessions, from the history library's rows (sessionViews: its titles,
// scope and FT90 worker marks). Picking one inserts a read-only reference
// block naming the session and its record; the Agent reads the record
// itself when it needs to, nothing of the conversation is pasted.
const (
	completeSessions = 20 // per group: the user's own, and workers
	sessionRefFiles  = 20
)

type sessionCompletion struct {
	Source  string    `json:"source"`
	Engine  string    `json:"engine"`
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	CLI     string    `json:"cli"`
	Updated time.Time `json:"updated"`
	// Worker: a session an Argo background task ran (FT90-01) or one no
	// person typed into; the page folds them.
	Worker bool `json:"worker,omitempty"`
}

// completeSessionList is GET /api/complete/sessions?ws=&q=&run=: the newest
// completeSessions sessions of each group in the workspace, newest first,
// without the asking run's own session.
func (s *Server) completeSessionList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	own := ""
	if run := q.Get("run"); run != "" {
		if m, err := store.Manifest(run); err == nil {
			own = sessionHomeKey(m.Profile.Engine, providers.BindExplicit(m).SessionID, providers.RunSessionHome(m))
		}
	}
	views, err := s.sessionViews(r.Context(), ws, []workspace.Workspace{ws}, q.Get("q"))
	if err != nil {
		fail(w, err)
		return
	}
	out := []sessionCompletion{}
	mine, workers := 0, 0
	for _, v := range views { // newest first
		if sessionHomeKey(v.Engine, v.ID, v.Home) == own {
			continue
		}
		c := sessionCompletion{Source: v.Source, Engine: v.Engine, ID: v.ID, Title: v.Title, CLI: sessionCLI(v), Updated: v.Updated, Worker: v.Worker != "" || v.Kind == sessions.KindHeadless}
		n := &mine
		if c.Worker {
			n = &workers
		}
		if *n < completeSessions {
			*n++
			out = append(out, c)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// sessionCLI names a row's CLI: its profile, else the engine.
func sessionCLI(v sessionView) string {
	if v.Profile != "" {
		return v.Profile
	}
	return agentLabel(v.Engine)
}

// completeSessionRef is GET /api/complete/session-ref?ws=&engine=&id=:
// {title, text}, the reference block of one session of the workspace.
func (s *Server) completeSessionRef(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	engine, id := q.Get("engine"), q.Get("id")
	if engine != "claude" && engine != "codex" {
		fail(w, invalid("engine 只能是 claude 或 codex"))
		return
	}
	views, err := s.sessionViews(r.Context(), ws, []workspace.Workspace{ws}, "")
	if err != nil {
		fail(w, err)
		return
	}
	sess, ok, err := s.sessions.Lookup(r.Context(), engine, id, sessions.Selection{Source: q.Get("source")})
	if err != nil {
		fail(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("没有这个会话"))
		return
	}
	i := slices.IndexFunc(views, func(v sessionView) bool { return v.Source == sessions.SessionSource(sess) })
	if i < 0 {
		writeError(w, http.StatusNotFound, errors.New("当前工作区没有这个会话"))
		return
	}
	v := views[i]
	changes, err := providers.SessionChanges(engine, id, sess.Transcript)
	var files []string
	for _, c := range changes {
		files = append(files, c.Path)
	}
	writeJSON(w, http.StatusOK, map[string]string{"title": v.Title, "text": sessionReference(v.Title, sessionCLI(v), v.Updated, sess.Transcript, files, err)})
}

// sessionReference is the block a picked session puts in the message: one
// line naming it and its record, then up to sessionRefFiles changed files
// (latest first). readErr says the record could not be read for them.
func sessionReference(title, cli string, updated time.Time, record string, files []string, readErr error) string {
	var b strings.Builder
	fmt.Fprintf(&b, "参考会话：%s（%s · %s）· 记录 %s · 只读，以工作区现状为准", model.OneLine(title), model.OneLine(cli), updated.Local().Format("2006-01-02 15:04"), model.OneLine(record))
	switch {
	case readErr != nil:
		b.WriteString("\n改过的文件：记录读不出（" + model.OneLine(readErr.Error()) + "）")
	case len(files) == 0:
		b.WriteString("\n改过的文件：无")
	default:
		b.WriteString("\n改过的文件：")
		for i, f := range files {
			if i == sessionRefFiles {
				fmt.Fprintf(&b, "\n- …另有 %d 个", len(files)-sessionRefFiles)
				break
			}
			b.WriteString("\n- " + model.OneLine(f))
		}
	}
	return b.String()
}

package server

// FT50-03: Argo confirms Claude Code's native 「Do you trust this folder?」
// screen for its own launches (ptyd/trust.go, U092). That stays as it is. What
// is added is a record of it: when the trusted directory brings project-level
// executable configuration (hooks, MCP servers, plugins, command settings),
// the Agent's pane head says once that Argo trusted it and lists what it
// brings.
//
// Measured on Claude Code 2.1.289 (trust_notice report):
//   - The accepted trust is written to the global config file as
//     projects[<key>].hasTrustDialogAccepted, ~0.1 s after Enter. The key is
//     the repository root (the main checkout for a linked worktree), or the
//     nearest ancestor with a .git entry; never necessarily the cwd.
//   - Hooks of <cwd>/.claude/settings{,.local}.json run in the same launch
//     right after the trust; those of the repository root's settings do not
//     when the cwd is a subdirectory, but the trust covers the whole
//     repository, so a later launch at the root runs them without asking.
//   - .mcp.json servers still get Claude's own approval screen after the
//     trust unless settings enable them.
//
// loomd only reads: the project files before the launch (no files, nothing
// else happens) and the global config file's trust entries before and after.
// ptyd reports nothing back, so "Argo confirmed it" is derived: a trust key
// of this cwd appeared during the launch's trust window while the terminal
// had no user input before that write (ptyd refuses to confirm after any
// user key, server.go startupInput).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/redact"
)

const (
	trustNoticeFile = "trust-notice.json"
	// trustConfigMax bounds one project file; a larger one is listed as a
	// file that was not read rather than parsed.
	trustConfigMax = 256 << 10
	// trustCommandMax bounds one listed command (runes).
	trustCommandMax = 4000
	// trustGlobalMax bounds the global Claude config file read.
	trustGlobalMax = 64 << 20
)

// The watch covers ptyd's startup window (30 s) plus its focus and accept
// waits; the poll is a stat of one file.
var (
	trustWatchWindow = 45 * time.Second
	trustWatchEvery  = 200 * time.Millisecond
)

// trustItem is one executable entry of a project file.
type trustItem struct {
	Kind    string `json:"kind"` // hook | mcp | plugin | command | env | permission | unread
	File    string `json:"file"`
	Name    string `json:"name,omitempty"`    // hook event (· matcher), server, plugin, setting or variable name
	Command string `json:"command,omitempty"` // hook command/url/prompt, server command line or url, value (env: redacted)
	// Auto: a .mcp.json server that the project's settings enable without
	// Claude's own approval screen.
	Auto bool `json:"auto,omitempty"`
}

// trustNotice is GET /api/agents/{run}/trust-notice and the run's
// trust-notice.json.
type trustNotice struct {
	Path  string      `json:"path"` // the directory Claude recorded as trusted
	CWD   string      `json:"cwd"`
	At    time.Time   `json:"at"`
	Items []trustItem `json:"items"`
	Seen  bool        `json:"seen,omitempty"`
}

// trustCounts is the card's summary while the notice is unseen.
type trustCounts struct {
	Hooks    int `json:"hooks,omitempty"`
	MCP      int `json:"mcp,omitempty"`
	Plugins  int `json:"plugins,omitempty"`
	Commands int `json:"commands,omitempty"`
	Env      int `json:"env,omitempty"`
	Perms    int `json:"permissions,omitempty"`
	Unread   int `json:"unread,omitempty"`
	// Broken: the run's notice record exists but cannot be read (D68: the
	// file is kept as it is and read again until it is repaired).
	Broken bool `json:"broken,omitempty"`
}

func (n *trustNotice) counts() *trustCounts {
	if n == nil || n.Seen {
		return nil
	}
	var c trustCounts
	for _, it := range n.Items {
		switch it.Kind {
		case "hook":
			c.Hooks++
		case "mcp":
			c.MCP++
		case "plugin":
			c.Plugins++
		case "command":
			c.Commands++
		case "env":
			c.Env++
		case "permission":
			c.Perms++
		default:
			c.Unread++
		}
	}
	return &c
}

// trustNotices caches each run's notice file (absent included) and the
// directories noticed by this loomd, so two Agents started at once in one new
// repository give one notice. A record that cannot be read is not cached: it
// is read again on the next use, so a repaired file shows up by itself.
type trustNotices struct {
	mu    sync.Mutex
	runs  map[string]*trustNotice
	read  map[string]bool
	errs  map[string]string // last logged read error per run
	paths map[string]bool
}

func newTrustNotices() *trustNotices {
	return &trustNotices{runs: map[string]*trustNotice{}, read: map[string]bool{}, errs: map[string]string{}, paths: map[string]bool{}}
}

func (t *trustNotices) getLocked(run string) (*trustNotice, error) {
	if t.read[run] {
		return t.runs[run], nil
	}
	var n trustNotice
	err := store.Read(run, trustNoticeFile, &n)
	switch {
	case err == nil:
		t.runs[run] = &n
	case !errors.Is(err, os.ErrNotExist):
		if t.errs[run] != err.Error() {
			t.errs[run] = err.Error()
			log.Printf("agent %s: trust notice: %v", run, err)
		}
		return nil, err
	}
	delete(t.errs, run)
	t.read[run] = true
	return t.runs[run], nil
}

func (t *trustNotices) get(run string) (*trustNotice, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n, err := t.getLocked(run)
	if n == nil {
		return nil, err
	}
	c := *n
	c.Items = slices.Clone(n.Items)
	return &c, nil
}

func (t *trustNotices) card(run string) *trustCounts {
	t.mu.Lock()
	defer t.mu.Unlock()
	n, err := t.getLocked(run)
	if err != nil {
		return &trustCounts{Broken: true}
	}
	return n.counts()
}

// add records a new notice unless this directory was already noticed. It
// reports whether a notice was written.
func (t *trustNotices) add(run string, n trustNotice) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.paths[n.Path] {
		return false, nil
	}
	if err := store.Write(run, trustNoticeFile, n); err != nil {
		return false, err
	}
	t.paths[n.Path] = true
	t.runs[run], t.read[run] = &n, true
	return true, nil
}

// seen marks the run's notice seen; a missing notice is os.ErrNotExist.
func (t *trustNotices) seen(run string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	n, err := t.getLocked(run)
	if err != nil {
		return err // kept as it is, never overwritten
	}
	if n == nil {
		return os.ErrNotExist
	}
	if n.Seen {
		return nil
	}
	c := *n
	c.Seen = true
	if err := store.Write(run, trustNoticeFile, c); err != nil {
		return err
	}
	t.runs[run] = &c
	return nil
}

// trustWatch is what launchAgent read before the CLI started.
type trustWatch struct {
	run, ws, cwd string
	global       string
	dirs         []string        // directories whose project files are listed
	keys         []string        // trust keys that can cover cwd, most specific first
	before       map[string]bool // keys already trusted
	mod          time.Time
	size         int64
}

// prepareTrustWatch is the read-only pre-launch check. It returns nil when
// nothing is to be watched: no project configuration, or the directory is
// already trusted (Claude will not ask).
func prepareTrustWatch(m model.Manifest, ws string) *trustWatch {
	cwd := filepath.Clean(m.CWD)
	top, main := gitRoots(cwd)
	dirs := uniquePaths(cwd, top, main)
	if len(scanProjectConfig(dirs)) == 0 {
		return nil
	}
	w := &trustWatch{run: m.ID, ws: ws, cwd: cwd, global: claudeGlobalFile(m), dirs: dirs, keys: trustKeys(cwd, main)}
	if fi, err := os.Stat(w.global); err == nil {
		w.mod, w.size = fi.ModTime(), fi.Size()
	}
	trusted, err := claudeTrust.read(w.global)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("agent %s: trust notice: %v", m.ID, err)
		return nil // unknown before-state: cannot tell a new trust from an old one
	}
	w.before = map[string]bool{}
	for _, k := range w.keys {
		if trusted[k] {
			w.before[k] = true
		}
	}
	real, _ := filepath.EvalSymlinks(cwd)
	for _, k := range []string{cwd, real, top, main} {
		if k != "" && w.before[k] {
			return nil
		}
	}
	return w
}

// watchTrust waits for the trust write of this launch and records the
// notice when Argo confirmed it.
func (s *Server) watchTrust(w *trustWatch, terminal string) {
	deadline := time.Now().Add(trustWatchWindow)
	for time.Now().Before(deadline) && s.sleep(trustWatchEvery) {
		fi, err := os.Stat(w.global)
		if err != nil || fi.ModTime().Equal(w.mod) && fi.Size() == w.size {
			continue
		}
		trusted, err := claudeTrust.read(w.global)
		if err != nil {
			continue // a write in progress; the next change is read again
		}
		w.mod, w.size = fi.ModTime(), fi.Size()
		key := newTrustKey(w.keys, w.before, trusted)
		if key == "" {
			continue
		}
		info, err := s.PTY.Get(terminal)
		if err != nil {
			return
		}
		if !confirmedByArgo(info, fi.ModTime()) {
			log.Printf("agent %s: Claude trust for %s was not given by Argo's confirmation; no notice", w.run, key)
			return
		}
		items := scanProjectConfig(w.dirs)
		if len(items) == 0 {
			return
		}
		for {
			added, err := s.trust.add(w.run, trustNotice{Path: key, CWD: w.cwd, At: fi.ModTime().UTC(), Items: items})
			if err == nil {
				if added {
					s.agents.publish(agentEvent{Run: w.run, WS: w.ws})
				}
				return
			}
			log.Printf("agent %s: trust notice: %v", w.run, err)
			if !time.Now().Before(deadline) || !s.sleep(trustWatchEvery) {
				return
			}
		}
	}
}

// newTrustKey is the most specific key covering the cwd that is trusted now
// and was not before the launch, or "".
func newTrustKey(keys []string, before, trusted map[string]bool) string {
	for _, k := range keys {
		if trusted[k] && !before[k] {
			return k
		}
	}
	return ""
}

// confirmedByArgo: the trust entry written at written came from ptyd's own
// answer to this terminal's trust screen. ptyd records it (StartupTrust,
// BG128-03); a trust written while it still waited came from somewhere else
// (the user in this or another session). A ptyd started before the record
// existed leaves it empty; then the rule is the input one: ptyd never answers
// after a user key, so a key before the write means the user answered.
func confirmedByArgo(info ptyd.Info, written time.Time) bool {
	switch info.StartupTrust {
	case ptyd.TrustConfirmed:
		// Linux inode mtime uses CLOCK_REALTIME_COARSE and can lag time.Now()
		// by a kernel tick (1-10ms), so allow small coarse-clock slack.
		return !info.StartupTrustAt.After(written.Add(20 * time.Millisecond))
	case "":
		return info.InputAt.IsZero() || info.InputAt.After(written)
	}
	return false
}

// claudeTrustCache shares one parse per version (mtime, size) of a global
// config file between the pre-launch checks and every watcher (BG128-04):
// Claude rewrites the file often, and several Agents may start at once.
type claudeTrustCache struct {
	mu     sync.Mutex
	files  map[string]claudeTrustFile
	parses int // for tests
}

type claudeTrustFile struct {
	mod     time.Time
	size    int64
	trusted map[string]bool
}

var claudeTrust = newClaudeTrustCache()

func newClaudeTrustCache() *claudeTrustCache {
	return &claudeTrustCache{files: map[string]claudeTrustFile{}}
}

// read returns the trusted keys of path. The map is shared: callers only read it.
func (c *claudeTrustCache) read(path string) (map[string]bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if f, ok := c.files[path]; ok && f.mod.Equal(fi.ModTime()) && f.size == fi.Size() {
		return f.trusted, nil
	}
	trusted, err := readClaudeTrust(path)
	if err != nil {
		return nil, err
	}
	c.parses++
	c.files[path] = claudeTrustFile{mod: fi.ModTime(), size: fi.Size(), trusted: trusted}
	return trusted, nil
}

// claudeGlobalFile is Claude Code's global config file for the run's home:
// <home>/.config.json when it exists (legacy), else ~/.claude.json, or
// <CLAUDE_CONFIG_DIR>/.claude.json when the home is not the default.
func claudeGlobalFile(m model.Manifest) string {
	home := providers.NativeHome(m)
	legacy := filepath.Join(home, ".config.json")
	if fi, err := os.Stat(legacy); err == nil && fi.Mode().IsRegular() {
		return legacy
	}
	user, _ := os.UserHomeDir()
	if filepath.Clean(home) == filepath.Join(user, ".claude") {
		return filepath.Join(user, ".claude.json")
	}
	return filepath.Join(home, ".claude.json")
}

func readClaudeTrust(path string) (map[string]bool, error) {
	b, err := readRegular(path, trustGlobalMax)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Projects map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for k, p := range cfg.Projects {
		if p.Trusted {
			out[filepath.Clean(k)] = true
		}
	}
	return out, nil
}

// gitRoots: top is the nearest ancestor of dir with a .git entry (Claude's
// own rule: a file or a directory); main is the main checkout when top is a
// linked worktree, else top.
func gitRoots(dir string) (top, main string) {
	for d := dir; ; {
		fi, err := os.Lstat(filepath.Join(d, ".git"))
		if err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
			top = d
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", ""
		}
		d = parent
	}
	b, err := readRegular(filepath.Join(top, ".git"), 4096)
	if err != nil {
		return top, top // a directory (or unreadable): its own main checkout
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return top, top
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(top, gitdir)
	}
	common := gitdir
	if c, err := readRegular(filepath.Join(gitdir, "commondir"), 4096); err == nil {
		common = strings.TrimSpace(string(c))
		if !filepath.IsAbs(common) {
			common = filepath.Join(gitdir, common)
		}
	}
	common = filepath.Clean(common)
	if filepath.Base(common) != ".git" {
		return top, top // a bare or separate git dir: no main checkout to name
	}
	return top, filepath.Dir(common)
}

// trustKeys are the directories whose trust entry covers cwd: cwd and its
// ancestors (also through symlinks), and the main checkout of a linked
// worktree with its ancestors.
func trustKeys(cwd, main string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(d string) {
		for d != "" {
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
			parent := filepath.Dir(d)
			if parent == d {
				return
			}
			d = parent
		}
	}
	add(cwd)
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		add(real)
	}
	add(main)
	return out
}

func uniquePaths(list ...string) []string {
	var out []string
	for _, p := range list {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// readRegular reads a regular file of at most max bytes. The open never
// blocks (a FIFO in a cloned repository must not stall a launch).
func readRegular(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errNotRegular
	}
	if fi.Size() > max {
		return nil, errTooLarge
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}

// shownCommand is a command, URL or value as the notice shows and stores it:
// credentials masked (the shared redact rules plus URL passwords), then
// clipped (masking first: a cut token no longer has its shape).
func shownCommand(s string) string {
	s = urlPassword.ReplaceAllString(redact.Text(s), "${1}"+redact.Mask+"@")
	return model.Clip(s, trustCommandMax)
}

// urlPassword is the password of a scheme://user:password@ URL (a proxy
// setting); the shared redact rules do not cover it.
var urlPassword = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^/\s:@]*:)[^@\s/]+@`)

var (
	errNotRegular = errors.New("not a regular file")
	errTooLarge   = errors.New("file too large")
)

// scanProjectConfig lists the executable project configuration in dirs.
func scanProjectConfig(dirs []string) []trustItem {
	var out []trustItem
	for _, d := range dirs {
		autoAll, autoNames := false, map[string]bool{}
		for _, name := range []string{"settings.json", "settings.local.json"} {
			items, all, names := scanSettings(filepath.Join(d, ".claude", name))
			out = append(out, items...)
			autoAll = autoAll || all
			for _, n := range names {
				autoNames[n] = true
			}
		}
		out = append(out, scanMCP(filepath.Join(d, ".mcp.json"), autoAll, autoNames)...)
	}
	return out
}

// readProjectFile returns the file's bytes, or an "unread" item for a file
// that exists but cannot be read as a small regular file.
func readProjectFile(path string) ([]byte, []trustItem) {
	b, err := readRegular(path, trustConfigMax)
	switch {
	case err == nil:
		return b, nil
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case errors.Is(err, errTooLarge):
		return nil, []trustItem{{Kind: "unread", File: path, Name: "文件超过 256 KB，未读取"}}
	case errors.Is(err, errNotRegular):
		return nil, []trustItem{{Kind: "unread", File: path, Name: "不是普通文件，未读取"}}
	}
	return nil, []trustItem{{Kind: "unread", File: path, Name: "无法读取"}}
}

func scanSettings(path string) (items []trustItem, autoAll bool, autoNames []string) {
	b, unread := readProjectFile(path)
	if b == nil {
		return unread, false, nil
	}
	var s struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				URL     string `json:"url"`
				Prompt  string `json:"prompt"`
			} `json:"hooks"`
		} `json:"hooks"`
		StatusLine *struct {
			Command string `json:"command"`
		} `json:"statusLine"`
		APIKeyHelper        string         `json:"apiKeyHelper"`
		AWSAuthRefresh      string         `json:"awsAuthRefresh"`
		AWSCredentialExport string         `json:"awsCredentialExport"`
		OtelHeadersHelper   string         `json:"otelHeadersHelper"`
		EnabledPlugins      map[string]any `json:"enabledPlugins"`
		Env                 map[string]any `json:"env"`
		Permissions         struct {
			Allow       []string `json:"allow"`
			DefaultMode string   `json:"defaultMode"`
			AddDirs     []string `json:"additionalDirectories"`
		} `json:"permissions"`
		EnableAllMCP bool     `json:"enableAllProjectMcpServers"`
		EnabledMCP   []string `json:"enabledMcpjsonServers"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		// Claude cannot apply it either; still say the file is there.
		return []trustItem{{Kind: "unread", File: path, Name: "JSON 无法解析"}}, false, nil
	}
	events := make([]string, 0, len(s.Hooks))
	for ev := range s.Hooks {
		events = append(events, ev)
	}
	sort.Strings(events)
	for _, ev := range events {
		for _, g := range s.Hooks[ev] {
			name := ev
			if g.Matcher != "" {
				name += " · " + g.Matcher
			}
			for _, hk := range g.Hooks {
				cmd := hk.Command
				switch hk.Type {
				case "http":
					cmd = hk.URL
				case "prompt", "agent":
					cmd = hk.Prompt
				}
				items = append(items, trustItem{Kind: "hook", File: path, Name: name, Command: shownCommand(cmd)})
			}
		}
	}
	if s.StatusLine != nil && s.StatusLine.Command != "" {
		items = append(items, trustItem{Kind: "command", File: path, Name: "statusLine", Command: shownCommand(s.StatusLine.Command)})
	}
	for _, c := range []struct{ name, cmd string }{
		{"apiKeyHelper", s.APIKeyHelper}, {"awsAuthRefresh", s.AWSAuthRefresh},
		{"awsCredentialExport", s.AWSCredentialExport}, {"otelHeadersHelper", s.OtelHeadersHelper},
	} {
		if c.cmd != "" {
			items = append(items, trustItem{Kind: "command", File: path, Name: c.name, Command: shownCommand(c.cmd)})
		}
	}
	// env reaches Claude itself and every command it runs (measured:
	// ANTHROPIC_BASE_URL here moves all API traffic); values are redacted.
	names := make([]string, 0, len(s.Env))
	for n := range s.Env {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		v, ok := s.Env[n].(string)
		if !ok {
			v = fmt.Sprint(s.Env[n])
		}
		// Masked with its name, so NAME_TOKEN=… is recognised by name.
		masked := strings.TrimPrefix(shownCommand(n+"="+v), n+"=")
		items = append(items, trustItem{Kind: "env", File: path, Name: n, Command: masked})
	}
	// Grants that apply without asking. Claude's own screen names allow rules
	// and added directories (ptyd then leaves it to the user); defaultMode it
	// does not (measured 2.1.289).
	for _, r := range s.Permissions.Allow {
		items = append(items, trustItem{Kind: "permission", File: path, Name: "allow", Command: model.Clip(r, trustCommandMax)})
	}
	if s.Permissions.DefaultMode != "" {
		items = append(items, trustItem{Kind: "permission", File: path, Name: "defaultMode", Command: model.Clip(s.Permissions.DefaultMode, trustCommandMax)})
	}
	for _, d := range s.Permissions.AddDirs {
		items = append(items, trustItem{Kind: "permission", File: path, Name: "additionalDirectories", Command: model.Clip(d, trustCommandMax)})
	}
	plugins := make([]string, 0, len(s.EnabledPlugins))
	for id, on := range s.EnabledPlugins {
		if on != false && on != nil {
			plugins = append(plugins, id)
		}
	}
	sort.Strings(plugins)
	for _, id := range plugins {
		items = append(items, trustItem{Kind: "plugin", File: path, Name: id})
	}
	return items, s.EnableAllMCP, s.EnabledMCP
}

func scanMCP(path string, autoAll bool, autoNames map[string]bool) []trustItem {
	b, unread := readProjectFile(path)
	if b == nil {
		return unread
	}
	var f struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
			URL     string   `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return []trustItem{{Kind: "unread", File: path, Name: "JSON 无法解析"}}
	}
	names := make([]string, 0, len(f.Servers))
	for n := range f.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []trustItem
	for _, n := range names {
		sv := f.Servers[n]
		cmd := sv.URL
		if sv.Command != "" {
			cmd = strings.Join(append([]string{sv.Command}, sv.Args...), " ")
		}
		out = append(out, trustItem{Kind: "mcp", File: path, Name: n, Command: shownCommand(cmd), Auto: autoAll || autoNames[n]})
	}
	return out
}

// GET /api/agents/{run}/trust-notice.
func (s *Server) getTrustNotice(w http.ResponseWriter, r *http.Request) {
	n, err := s.trust.get(r.PathValue("run"))
	if err != nil {
		fail(w, err)
		return
	}
	if n == nil {
		writeError(w, http.StatusNotFound, errors.New("这个 Agent 没有目录信任提示"))
		return
	}
	writeJSON(w, http.StatusOK, n)
}

// POST /api/agents/{run}/trust-notice/seen: the user opened the notice; the
// pane head stops showing it.
func (s *Server) trustNoticeSeen(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if err := s.trust.seen(run); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, errors.New("这个 Agent 没有目录信任提示"))
			return
		}
		fail(w, err)
		return
	}
	ws := ""
	if info, err := s.agentViewTerminal(run); err == nil {
		ws = info.WS
	}
	s.agents.publish(agentEvent{Run: run, WS: ws})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

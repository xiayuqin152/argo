// Package restore reopens the terminals and agents a dead ptyd left open
// (docs/api.md v1.22 #8: the dev machine restarted). ptyd records them
// (internal/ptyd/manifest.go); this package offers them and, when the user
// clicks, reopens them one by one:
//
//	GET  /api/restore?ws=  → {count, agents, shells, terminals: [Entry]}
//	POST /api/restore {ws, ids?, cols?, rows?}
//	                       → {restored: [{from, id, kind, resumed}], skipped: [{from, reason}], failed: [{from, error}]}
//	POST /api/restore {ws, ids, dismiss: true} → {dismissed: N, gone: [id]}
//
// Agents are resumed in their own run (same run id, observer plugin and
// session: Claude `--resume <session>`, Codex `resume <session>`); a run
// whose native session never got a first message starts fresh in place.
// Shells get a new login shell in the directory they were last in (else
// the start directory). Recorded command lines are never executed again:
// agents are rebuilt from their run manifest, shells always get the login
// shell. Launches are spaced by Gap (100 ms); agents with the same cwd and
// session are reopened once, and not at all when the run is running
// already. Restored and skipped entries leave the list; failed ones stay
// so the user can retry or dismiss them.
package restore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/hostres"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

// Options wires the service to loomd.
type Options struct {
	PTY func() *ptyd.Client // the terminal daemon
	WS  *workspace.Store
	// Launch starts an agent terminal: the one launch path of create, resume,
	// fork and restore (trust, IDE and OTel environment included).
	Launch func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error)
	// WithManifest runs fn, a rewrite of a run's manifest, under the lock
	// every manifest rewrite in loomd holds (the purge, a rename): the new
	// launch id is not overwritten with the old one (BG226-01).
	WithManifest func(run string, fn func() error) error
	Env          func() []string // extra KEY=VALUE for every new terminal; may be nil
	Paths        ptyd.RestorePaths
	Gap          time.Duration // between launches; 0 means 100 ms
	// Memory reads the host's memory for 「全部续接」 (FT47-04); nil means
	// hostres.ReadEndMemory.
	Memory func() *model.EndMemory
	// Usage is loomd's snapshot of a run's usage for 「全部续接」's cost
	// (FT149-03), waiting for a first read until by at most; false when it is
	// not read yet. nil lists no cost.
	Usage func(run string, by time.Time) (model.Usage, bool)
}

type Service struct {
	o  Options
	mu sync.Mutex // one restore at a time
}

func New(o Options) *Service {
	if o.Gap == 0 {
		o.Gap = 100 * time.Millisecond
	}
	if o.Memory == nil {
		o.Memory = hostres.ReadEndMemory
	}
	return &Service{o: o}
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/restore", s.list)
	mux.HandleFunc("POST /api/restore", s.restore)
	mux.HandleFunc("GET /api/restore/ended", s.listEnded)
	mux.HandleFunc("POST /api/restore/ended", s.reopenEnded)
}

// agentMeta is the agent metadata loomd gives ptyd (server.agentMeta).
type agentMeta struct {
	Run     string `json:"run"`
	Launch  string `json:"launch,omitempty"`
	Profile string `json:"profile"`
	Engine  string `json:"engine"`
	Leader  bool   `json:"leader,omitempty"`
}

func agentOf(e ptyd.ManifestEntry) *agentMeta {
	if len(e.Agent) == 0 {
		return nil
	}
	var m agentMeta
	if json.Unmarshal(e.Agent, &m) != nil || m.Run == "" {
		return nil
	}
	return &m
}

// Entry is one terminal offered for restore.
type Entry struct {
	ID      string `json:"id"`
	WS      string `json:"ws"`
	Context string `json:"context"`
	CWD     string `json:"cwd"`
	Title   string `json:"title"`
	Kind    string `json:"kind"` // agent | shell
	Profile string `json:"profile,omitempty"`
	Engine  string `json:"engine,omitempty"`
	Run     string `json:"run,omitempty"`
	Session string `json:"session,omitempty"` // native session to resume; "" = starts fresh
	// Running: the run's _agent wrapper and CLI outlived the dead ptyd
	// (ptyd got SIGTERM, the shell died, the agent did not). Not reopened:
	// a second agent on the same native session would fork it.
	Running bool      `json:"running,omitempty"`
	Created time.Time `json:"created"`
}

func lastDir(e ptyd.ManifestEntry) string {
	if e.CwdNow != "" {
		return e.CwdNow
	}
	return e.CWD
}

func describe(e ptyd.ManifestEntry) Entry {
	out := Entry{ID: e.ID, WS: e.WS, Context: e.Context, CWD: lastDir(e), Title: e.Title, Kind: "shell", Created: e.Created}
	if a := agentOf(e); a != nil {
		out.Kind, out.Profile, out.Engine, out.Run = "agent", a.Profile, a.Engine, a.Run
		out.Running = providers.RunProcessAlive(a.Run)
		out.CWD = e.CWD
		if m, err := store.Manifest(a.Run); err == nil {
			out.CWD = m.CWD
			out.Session, _ = session(m)
		}
	}
	return out
}

type listView struct {
	Count     int     `json:"count"`
	Agents    int     `json:"agents"`
	Shells    int     `json:"shells"`
	Terminals []Entry `json:"terminals"`
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	pending, err := ptyd.Restorable(s.o.Paths)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("读取待恢复列表失败：%w", err))
		return
	}
	v := listView{Terminals: []Entry{}}
	for _, e := range pending {
		if ws != "" && e.WS != ws {
			continue
		}
		d := describe(e)
		v.Terminals = append(v.Terminals, d)
		if d.Kind == "agent" {
			v.Agents++
		} else {
			v.Shells++
		}
	}
	v.Count = len(v.Terminals)
	writeJSON(w, http.StatusOK, v)
}

type request struct {
	AwaitViewer bool     `json:"awaitViewer,omitempty"`
	WS          string   `json:"ws"`
	IDs         []string `json:"ids"`
	Dismiss     bool     `json:"dismiss"`
	Cols        int      `json:"cols"`
	Rows        int      `json:"rows"`
}

// Restored is one reopened terminal.
type Restored struct {
	From    string `json:"from"` // old terminal, or "run:<id>" for ended
	ID      string `json:"id"`   // the new terminal
	Kind    string `json:"kind"`
	Resumed bool   `json:"resumed"` // an agent continued its native session
	// TerminalFrom is the verified old terminal for an ended run. From stays
	// "run:<id>" for the ended offer's bookkeeping; absent means session only.
	TerminalFrom string `json:"terminalFrom,omitempty"`
}

type Skipped struct {
	From   string `json:"from"`
	Reason string `json:"reason"` // duplicate | running
	Of     string `json:"of,omitempty"`
}

// Failed is one terminal that did not come back. Error, Detail and Code are
// the error response fields (apierr): a launch's fork/exec text is the detail.
type Failed struct {
	From   string `json:"from"`
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
	Code   string `json:"code,omitempty"`
	// Terminal is set when the session is already open in that Argo
	// terminal: the page jumps there.
	Terminal string `json:"terminal,omitempty"`
}

func failedItem(from string, err error) Failed {
	b := apierr.BodyOf(err)
	f := Failed{From: from, Error: b.Error, Detail: b.Detail, Code: b.Code}
	var held heldIn
	if errors.As(err, &held) {
		f.Terminal = held.terminal
	}
	return f
}

// heldIn is a reopen refused because the session runs in an Argo terminal.
type heldIn struct {
	msg, terminal string
}

func (e heldIn) Error() string { return e.msg }

type result struct {
	Restored []Restored `json:"restored"`
	Skipped  []Skipped  `json:"skipped"`
	Failed   []Failed   `json:"failed"`
	// Gone: runs a 「全部续接」 named that are no longer offered (ended.go).
	Gone []string `json:"gone,omitempty"`
}

func (s *Service) restore(w http.ResponseWriter, r *http.Request) {
	var body request
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<16+1))
	if err != nil || len(b) > 1<<16 {
		writeError(w, http.StatusBadRequest, errors.New("请求无效：请求体过大或读取失败"))
		return
	}
	if err := json.Unmarshal(b, &body); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("请求无效：JSON 格式错误：%v", err))
		return
	}
	if body.WS == "" {
		writeError(w, http.StatusBadRequest, errors.New("请求无效：缺少 ws"))
		return
	}
	// 「忽略」 names what the bar showed (BG231-01): a terminal filed after
	// the bar was drawn is not dismissed unseen.
	if body.Dismiss && len(body.IDs) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("请求无效：忽略需要列出终端 ids"))
		return
	}
	wsp, err := s.o.WS.Get(body.WS)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, workspace.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeError(w, status, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, err := ptyd.Restorable(s.o.Paths)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("读取待恢复列表失败：%w", err))
		return
	}
	want := map[string]bool{}
	for _, id := range body.IDs {
		want[id] = true
	}
	all := len(want) == 0 // decided before the loop below empties want
	var chosen []ptyd.ManifestEntry
	for _, e := range pending {
		if e.WS == body.WS && (all || want[e.ID]) {
			chosen = append(chosen, e)
			delete(want, e.ID)
		}
	}
	if len(want) > 0 && !body.Dismiss {
		writeError(w, http.StatusNotFound, errors.New("待恢复列表里没有这些终端"))
		return
	}
	done := map[string]bool{}
	if body.Dismiss {
		// BG263-02: what another window restored or dismissed after the bar
		// was drawn is gone, not a reason to keep the rest offered.
		for _, e := range chosen {
			done[e.ID] = true
			// The user does not want these Agents back: 「全部续接」 must not
			// offer them either (D69).
			if a := agentOf(e); a != nil {
				if err := dismissRun(a.Run); err != nil {
					writeError(w, http.StatusInternalServerError, fmt.Errorf("记录忽略失败：%w", err))
					return
				}
			}
		}
		if err := s.drop(done); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, dismissed{Dismissed: len(done), Gone: gone(want)})
		return
	}
	res := s.reopen(r.Context(), wsp, chosen, body.Cols, body.Rows, body.AwaitViewer)
	for _, x := range res.Restored {
		done[x.From] = true
	}
	for _, x := range res.Skipped {
		done[x.From] = true
	}
	if err := s.drop(done); err != nil {
		log.Printf("restore: update the list: %v", err)
	}
	writeJSON(w, http.StatusOK, res)
}

// dismissed answers 「忽略」: how many were dismissed and which of the named
// ones had already left the offer.
type dismissed struct {
	Dismissed int      `json:"dismissed"`
	Gone      []string `json:"gone"`
}

// gone lists the names left in want, sorted.
func gone(want map[string]bool) []string {
	out := []string{}
	for k := range want {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// dismissRun notes the run's current launch as dismissed. A run without a
// readable manifest has nothing to offer anyway.
func dismissRun(run string) error {
	m, err := store.Manifest(run)
	if err != nil {
		return nil
	}
	return store.UpdateEndNote(run, m.LaunchID, func(n *model.EndNote) { n.Dismissed = true })
}

func (s *Service) drop(ids map[string]bool) error {
	if len(ids) == 0 {
		return nil
	}
	return ptyd.UpdateRestorable(s.o.Paths, func(list []ptyd.ManifestEntry) []ptyd.ManifestEntry {
		out := list[:0]
		for _, e := range list {
			if !ids[e.ID] {
				out = append(out, e)
			}
		}
		return out
	})
}

// Repeated disconnects can leave several PTYs for a run, oldest first.
// Give the current launch the run's first slot before session deduplication.
// The launch is still checked under the manifest lock when reopening.
func preferCurrentLaunch(chosen []ptyd.ManifestEntry) {
	first := map[string]int{}
	for i, e := range chosen {
		a := agentOf(e)
		if a == nil {
			continue
		}
		j, ok := first[a.Run]
		if !ok {
			first[a.Run] = i
			continue
		}
		if a.Launch == "" || a.Launch == agentOf(chosen[j]).Launch {
			continue
		}
		if m, err := store.ManifestReadOnly(a.Run); err == nil && m.LaunchID == a.Launch {
			chosen[j], chosen[i] = e, chosen[j]
		}
	}
}

// reopen restores the chosen entries in order, Gap apart.
func (s *Service) reopen(ctx context.Context, ws workspace.Workspace, chosen []ptyd.ManifestEntry, cols, rows int, viewer ...bool) result {
	res := result{Restored: []Restored{}, Skipped: []Skipped{}, Failed: []Failed{}}
	running := map[string]bool{}
	if live, err := s.o.PTY().List(); err == nil {
		for _, info := range live {
			if a := agentOf(ptyd.ManifestEntry{Agent: info.Agent}); a != nil && info.Alive {
				running[a.Run] = true
			}
		}
	}
	preferCurrentLaunch(chosen)
	// Within one native session keep the newest run: resuming an older run
	// would hold the session so the newer one cannot continue it. Only the
	// first entry of each run (its current launch after preferCurrentLaunch)
	// competes; older launches of the same run never replace it.
	keys := make([]string, len(chosen))
	type dedupWinner struct {
		index   int
		run     string
		created time.Time
	}
	winners := map[string]dedupWinner{}
	seenRun := map[string]bool{}
	for i, e := range chosen {
		a := agentOf(e)
		if a == nil {
			continue
		}
		firstOfRun := !seenRun[a.Run]
		seenRun[a.Run] = true
		key := dedupKey(e, a)
		if key == "" {
			continue
		}
		keys[i] = key
		if !firstOfRun {
			continue
		}
		created := runCreated(a.Run, e.Created)
		cur, ok := winners[key]
		if !ok {
			winners[key] = dedupWinner{index: i, run: a.Run, created: created}
			continue
		}
		if a.Run != cur.run && created.After(cur.created) {
			winners[key] = dedupWinner{index: i, run: a.Run, created: created}
		}
	}
	launched := 0
	for i, e := range chosen {
		if ctx.Err() != nil {
			res.Failed = append(res.Failed, Failed{From: e.ID, Error: "请求已取消"})
			continue
		}
		a := agentOf(e)
		if a != nil {
			if running[a.Run] || providers.RunProcessAlive(a.Run) {
				res.Skipped = append(res.Skipped, Skipped{From: e.ID, Reason: "running"})
				continue
			}
			if key := keys[i]; key != "" {
				if w, dup := winners[key]; dup && w.index != i {
					res.Skipped = append(res.Skipped, Skipped{From: e.ID, Reason: "duplicate", Of: chosen[w.index].ID})
					continue
				}
			}
		}
		if launched > 0 && s.o.Gap > 0 {
			gapTimer := time.NewTimer(s.o.Gap)
			select {
			case <-ctx.Done():
				gapTimer.Stop()
				res.Failed = append(res.Failed, Failed{From: e.ID, Error: "请求已取消"})
				continue
			case <-gapTimer.C:
			}
		}
		launched++
		var (
			info    ptyd.Info
			resumed bool
			err     error
		)
		if a != nil {
			// Under the task launch lock, like a resume from the session
			// library: the session check and the launch are one step.
			err = providers.WithTaskLaunchLock(func() error {
				var err error
				info, resumed, err = s.reopenAgentWithContext(ws, e, a, cols, rows, nil, model.CodexContextUpdate{}, SessionKey{}, false, viewer...)
				return err
			})
		} else {
			info, err = s.reopenShell(ws, e, cols, rows)
		}
		if err != nil {
			res.Failed = append(res.Failed, failedItem(e.ID, err))
			continue
		}
		kind := "shell"
		if a != nil {
			kind = "agent"
			running[a.Run] = true
		}
		res.Restored = append(res.Restored, Restored{From: e.ID, ID: info.ID, Kind: kind, Resumed: resumed})
	}
	return res
}

// SessionKey identifies a native conversation across CLI launches and working directories.
type SessionKey struct {
	Engine, Home, ID string
}

// BoundSession resolves the home from the same observation as the session ID.
func BoundSession(m model.Manifest, b providers.Binding) SessionKey {
	if b.SessionID == "" {
		return SessionKey{}
	}
	return SessionKey{m.Profile.Engine, providers.SessionDir(providers.RunSessionHomeFor(m, b)), b.SessionID}
}

// runCreated is the run's creation time for session deduplication: the
// manifest is authoritative, falling back to the terminal entry only when the
// manifest cannot be read.
func runCreated(run string, fallback time.Time) time.Time {
	if m, err := store.ManifestReadOnly(run); err == nil && !m.Created.IsZero() {
		return m.Created
	}
	return fallback
}

// A session ID is local to an engine and native home. Shells have no
// session and are never deduplicated.
func dedupKey(e ptyd.ManifestEntry, a *agentMeta) string {
	m, err := store.Manifest(a.Run)
	if err != nil {
		return "run\x00" + a.Run
	}
	key := BoundSession(m, resumableBinding(m, providers.BindExplicit(m)))
	if key.ID == "" {
		return "run\x00" + a.Run
	}
	return m.CWD + "\x00" + key.Engine + "\x00" + key.Home + "\x00" + key.ID
}

// resolveDir keeps both the requested and physical paths for a directory
// inside the workspace.
func resolveDir(ws workspace.Workspace, dir string) (workspace.Resolved, error) {
	res, err := ws.Resolve(dir)
	if err != nil {
		return workspace.Resolved{}, err
	}
	if st, err := os.Stat(res.Real); err != nil || !st.IsDir() {
		return workspace.Resolved{}, fmt.Errorf("%s 不是目录", dir)
	}
	return res, nil
}

func dirIn(ws workspace.Workspace, dir string) (string, error) {
	res, err := resolveDir(ws, dir)
	return res.Path, err
}

func checkContext(c string) error {
	if len(c) > 4096 || !utf8.ValidString(c) || strings.ContainsFunc(c, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return errors.New("context 过长或包含控制字符")
	}
	return nil
}

func (s *Service) env() []string {
	if s.o.Env == nil {
		return nil
	}
	return s.o.Env()
}

// reopenShell opens a login shell where the terminal last was. The recorded
// command is not run again.
func (s *Service) reopenShell(ws workspace.Workspace, e ptyd.ManifestEntry, cols, rows int) (ptyd.Info, error) {
	spec, err := s.shellSpec(ws, e, cols, rows)
	if err != nil {
		return ptyd.Info{}, err
	}
	return s.o.PTY().Create(spec)
}

func (s *Service) shellSpec(ws workspace.Workspace, e ptyd.ManifestEntry, cols, rows int) (ptyd.CreateSpec, error) {
	if err := checkContext(e.Context); err != nil {
		return ptyd.CreateSpec{}, err
	}
	cwd, err := dirIn(ws, lastDir(e))
	if err != nil && e.CwdNow != "" {
		cwd, err = dirIn(ws, e.CWD)
	}
	if err != nil {
		return ptyd.CreateSpec{}, fmt.Errorf("原目录不可用：%w", err)
	}
	title := ""
	if e.Pinned {
		title = e.Title
	}
	// A restored shell gets a new creation time. Carrying a superseded
	// launch forward can make that shell take over the current run's card.
	if a := agentOf(ptyd.ManifestEntry{Agent: e.EndedAgent}); a != nil && a.Launch != "" {
		if m, err := store.ManifestReadOnly(a.Run); err == nil && m.LaunchID != "" && m.LaunchID != a.Launch {
			e.EndedAgent = nil
		}
	}
	return ptyd.CreateSpec{
		WS: e.WS, WSName: strings.TrimSpace(ws.Name), CWD: cwd, Env: s.env(),
		Cols: cols, Rows: rows, Title: title, Context: e.Context, EndedAgent: e.EndedAgent, Creator: e.Creator,
	}, nil
}

// session is the run's native session to resume and whether it has a
// record to resume from; "" when there is none.
func session(m model.Manifest) (string, bool) {
	b := resumableBinding(m, providers.BindExplicit(m))
	return b.SessionID, b.SessionID != ""
}

func resumableBinding(m model.Manifest, b providers.Binding) providers.Binding {
	if b.SessionID == "" {
		return providers.Binding{}
	}
	switch m.Profile.Engine {
	case "codex":
		return b
	case "claude":
		b.Transcript = providers.RunTranscriptFor(m, b)
		if st, err := os.Stat(b.Transcript); err == nil && st.Size() > 0 {
			return b
		}
	}
	return providers.Binding{}
}

func sessionDirMatches(m model.Manifest, b providers.Binding, real string) bool {
	physical := filepath.Clean(m.CWD) == real
	if physical && m.Resume {
		// History can explicitly resume in a different physical directory.
		return true
	}
	recorded := providers.SessionLaunchCWD(m.Profile.Engine, b)
	if recorded == "" {
		return physical // a session ID alone cannot verify an alias
	}
	// A native getcwd is historical. Resolving it again could follow a
	// replacement link, making both paths agree on the wrong checkout.
	return recorded == real
}

// Resumable checks the session and its directory before a restart ends the
// old CLI. Reopening checks again at manifest commit.
func Resumable(m model.Manifest) bool {
	b := resumableBinding(m, providers.BindExplicit(m))
	if b.SessionID == "" {
		return false
	}
	real, err := filepath.EvalSymlinks(m.CWD)
	if err != nil || !sessionDirMatches(m, b, real) {
		return false
	}
	st, err := os.Stat(real)
	return err == nil && st.IsDir()
}

// ErrSessionChanged means the native session changed before the launch could
// be committed, so the checked session can no longer be resumed.
var ErrSessionChanged = errors.New("原聊天会话已变化")

// Reopen starts run again in a new terminal of workspace ws, resuming its
// session, with the restore path's checks (directory, CLI, session owned by
// another run) — 「重启」 (FT13-02) after its old terminal is gone. context
// "" is the deepest workspace root of its directory; a non-empty title is
// kept as the terminal's pinned title. A non-nil to starts the run on that
// profile instead and records it in the manifest with the new launch (the
// caller checked that it can continue the session: CheckSwitchProfile).
func (s *Service) Reopen(wsID, run, context, title string, cols, rows int, to *model.Profile) (ptyd.Info, bool, error) {
	return s.reopenWithContext(wsID, run, context, title, cols, rows, to, model.CodexContextUpdate{}, SessionKey{}, false)
}

// ReopenWithContext commits session options under the same restore/manifest
// locks as the launch id, and rolls them back if no process could be started.
func (s *Service) ReopenWithContext(wsID, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, viewer ...bool) (ptyd.Info, bool, error) {
	return s.reopenWithContext(wsID, run, context, title, cols, rows, to, update, SessionKey{}, false, viewer...)
}

// ReopenWithContextSession additionally requires the native session confirmed
// by a Chat model switch to remain current through the manifest commit.
func (s *Service) ReopenWithContextSession(wsID, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, expectedSession SessionKey, viewer ...bool) (ptyd.Info, bool, error) {
	return s.reopenWithContext(wsID, run, context, title, cols, rows, to, update, expectedSession, false, viewer...)
}

// ReopenFreshModel restarts a verified 0-turn fresh run (Codex before its
// first message) with a new launch profile/model. It refuses with
// ErrSessionChanged if a native session already exists or appears before the
// manifest commit.
func (s *Service) ReopenFreshModel(wsID, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, viewer ...bool) (ptyd.Info, bool, error) {
	return s.reopenWithContext(wsID, run, context, title, cols, rows, to, update, SessionKey{}, true, viewer...)
}

func (s *Service) reopenWithContext(wsID, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, expectedSession SessionKey, allowFresh bool, viewer ...bool) (ptyd.Info, bool, error) {
	wsp, err := s.o.WS.Get(wsID)
	if err != nil {
		return ptyd.Info{}, false, err
	}
	m, err := store.Manifest(run)
	if err != nil {
		return ptyd.Info{}, false, fmt.Errorf("读不到这个 Agent 的记录：%w", err)
	}
	if context == "" {
		context, _ = wsp.RootContext(m.CWD)
	}
	s.mu.Lock() // not beside a 「全部续接」 or restore of the same run
	defer s.mu.Unlock()
	if to != nil {
		m.Profile = *to
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: m.Profile.Name, Engine: m.Profile.Engine, Leader: m.Leader})
	e := ptyd.ManifestEntry{ID: "run:" + m.ID, WS: wsID, Context: context, CWD: m.CWD, Agent: meta, Created: m.Created, Title: title, Pinned: title != ""}
	var (
		info    ptyd.Info
		resumed bool
	)
	err = providers.WithTaskLaunchLock(func() error {
		var err error
		info, resumed, err = s.reopenAgentWithContext(wsp, e, agentOf(e), cols, rows, to, update, expectedSession, allowFresh, viewer...)
		return err
	})
	return info, resumed, err
}

// reopenAgent restarts the run in a new terminal, resuming its session. A
// non-nil to is the profile it starts on instead of the manifest's own.
func (s *Service) reopenAgent(ws workspace.Workspace, e ptyd.ManifestEntry, a *agentMeta, cols, rows int, to *model.Profile) (ptyd.Info, bool, error) {
	return s.reopenAgentWithContext(ws, e, a, cols, rows, to, model.CodexContextUpdate{}, SessionKey{}, false)
}

func (s *Service) reopenAgentWithContext(ws workspace.Workspace, e ptyd.ManifestEntry, a *agentMeta, cols, rows int, to *model.Profile, update model.CodexContextUpdate, expectedSession SessionKey, allowFresh bool, viewer ...bool) (ptyd.Info, bool, error) {
	if err := checkContext(e.Context); err != nil {
		return ptyd.Info{}, false, err
	}
	m, err := store.Manifest(a.Run)
	if err != nil {
		return ptyd.Info{}, false, fmt.Errorf("读不到这个 Agent 的记录：%w", err)
	}
	if err := providers.CheckInPlaceResume(m); err != nil {
		return ptyd.Info{}, false, err
	}
	source := m
	if to != nil {
		m.Profile = *to
	}
	if err := update.Apply(&m); err != nil {
		return ptyd.Info{}, false, err
	}
	dir, err := resolveDir(ws, m.CWD)
	if err != nil {
		return ptyd.Info{}, false, fmt.Errorf("原目录不可用：%w", err)
	}
	cwd := dir.Path
	// Alias/function profiles are expanded by the shared launcher's login
	// shell, just as on their first launch; only file profiles need a path.
	cli := m.Profile.Command
	if !m.Profile.Alias {
		cli, err = providers.Executable(m.Profile)
		if err != nil {
			return ptyd.Info{}, false, fmt.Errorf("%s 未安装或不在 PATH 中", m.Profile.Command)
		}
	}
	binding := resumableBinding(source, providers.BindExplicit(source))
	checked := BoundSession(source, binding)
	sid := checked.ID
	if allowFresh {
		if sid != "" || (m.Profile.Engine == "codex" && providers.LiveCodexThread(m) != "") {
			return ptyd.Info{}, false, ErrSessionChanged
		}
	} else {
		if sid == "" && to != nil {
			return ptyd.Info{}, false, fmt.Errorf("原生会话已不可用，没有新建会话；请检查原会话后重试切换")
		}
		if expectedSession.ID != "" && checked != expectedSession {
			return ptyd.Info{}, false, ErrSessionChanged
		}
	}
	if sid != "" {
		if checked.Home == "" {
			return ptyd.Info{}, false, errors.New("无法确定原生会话目录，不能恢复")
		}
		// Another task or a live Agent run (on any ptyd) owns the session: a
		// second CLI on it would interleave both.
		// The run's own CLI still running is handled before: reopen skips it,
		// 「全部续接」 refuses a lost one.
		if err := providers.SessionBusy(checked.Engine, checked.Home, sid); err != nil {
			if errors.Is(err, providers.ErrTaskSessionBusy) {
				msg := providers.SessionBusyMessage(err)
				var holder providers.ExternalSessionError
				if !errors.As(err, &holder) {
					// The outside-CLI wording already offers a fork.
					msg += "；也可以在历史会话里对它用「分叉」"
				}
				if holder.Where == providers.OwnerArgoTerminal {
					if list, lerr := s.o.PTY().List(); lerr == nil {
						return ptyd.Info{}, false, heldIn{msg, ptyd.TerminalOfShell(list, holder.Shell)}
					}
				}
				return ptyd.Info{}, false, errors.New(msg)
			}
			return ptyd.Info{}, false, err
		}
	}
	awaitViewer := len(viewer) > 0 && viewer[0] && m.Profile.Engine == "codex"
	if awaitViewer {
		if err := s.o.PTY().RequireViewer(); err != nil {
			return ptyd.Info{}, false, err
		}
	}
	// A new launch id: hooks of the previous launch are late events. It goes
	// into the manifest as it is now, under the manifest lock: m was read
	// before the checks, and a purge or rename may have rewritten the file.
	launch, previous, previousHome := store.UUID(), "", ""
	var was model.Profile
	var previousContext *model.CodexContext
	var previousInPlace bool
	if err := s.o.WithManifest(m.ID, func() error {
		cur, err := store.Manifest(m.ID)
		if err != nil {
			return err
		}
		if err := providers.CheckInPlaceResume(cur); err != nil {
			return err
		}
		// Workspace roots can overlap. A valid cwd alone does not transfer
		// a run or its replacement launch to a different workspace.
		if (a.Launch != "" && cur.LaunchID != a.Launch) || cur.LaunchID != m.LaunchID ||
			cur.WorkspaceID != m.WorkspaceID || (cur.WorkspaceID != "" && cur.WorkspaceID != e.WS) {
			return errors.New("这个 Agent 已再次启动或移到其他工作区，请刷新后重试")
		}
		// A late hook can create the first binding or select another
		// home's copy after the check for other session owners.
		bound := providers.BindExplicit(cur)
		binding = resumableBinding(cur, bound)
		if BoundSession(cur, binding) != checked || allowFresh && cur.Profile.Engine == "codex" && providers.LiveCodexThread(cur) != "" {
			return ErrSessionChanged
		}
		// A missing Claude transcript clears the resumable binding. Its
		// recorded path still distinguishes it from an unused session ID.
		if sid != "" || cur.Profile.Engine == "claude" && bound.Transcript != "" {
			current, err := resolveDir(ws, cur.CWD)
			if err != nil {
				return fmt.Errorf("原目录不可用：%w", err)
			}
			if current.Real != dir.Real || !sessionDirMatches(cur, binding, current.Real) {
				return fmt.Errorf("%w：无法确认工作目录仍是原目录，请检查目录链接后重试", ErrSessionChanged)
			}
			// A subsequent repoint must not redirect the launch. Keep the
			// user's spelling in the saved manifest and context.
			cwd = current.Real
		}
		previous, was = cur.LaunchID, cur.Profile
		previousHome = cur.NativeHome
		previousContext = cur.CodexContext
		previousInPlace = cur.InPlace
		cur.LaunchID = launch
		cur.InPlace = false
		if sid != "" {
			cur.NativeHome = checked.Home
		}
		if to != nil {
			cur.Profile = *to
		}
		if err := update.Apply(&cur); err != nil {
			return err
		}
		if err := store.Write(m.ID, "manifest.json", cur); err != nil {
			return err
		}
		m = cur
		return nil
	}); err != nil {
		return ptyd.Info{}, false, err
	}
	launchManifest := resumeLaunch(m, sid, cwd)
	if sid != "" {
		launchManifest.NativeHome, launchManifest.Transcript = checked.Home, binding.Transcript
	}
	info, err := s.o.Launch(launchManifest, cli, e.WS, cwd, e.Context, cols, rows, awaitViewer)
	if err != nil {
		// Nothing started: the run keeps its last launch (its end reason and
		// its place in 「全部续接」) and its profile, so the user can retry.
		if werr := s.o.WithManifest(m.ID, func() error {
			cur, rerr := store.Manifest(m.ID)
			if rerr != nil || cur.LaunchID != launch {
				return nil
			}
			cur.LaunchID, cur.Profile = previous, was
			cur.NativeHome = previousHome
			cur.CodexContext = previousContext
			cur.InPlace = previousInPlace
			return store.Write(m.ID, "manifest.json", cur)
		}); werr != nil {
			log.Printf("restore: put back the launch of %s: %v", m.ID, werr)
		}
		return ptyd.Info{}, false, err
	}
	if e.Pinned && e.Title != "" {
		if err := s.o.PTY().Rename(info.ID, e.Title); err != nil {
			log.Printf("restore: keep the title of %s: %v", info.ID, err)
		} else {
			info.Title, info.Pinned = e.Title, true
		}
	}
	return info, sid != "", nil
}

// resumeLaunch is the manifest the shared launch path starts: the run itself
// resumed on native session sid ("" starts the session fresh in place). A fork
// resumes its own session, it is not forked again, and the terminal directory
// is the one Codex's scoped trust must name. A fork that never got a native
// session of its own keeps ForkSourceID so the fresh launch still forks from
// its source instead of losing the parent conversation.
func resumeLaunch(m model.Manifest, sid, cwd string) model.Manifest {
	m.CWD = cwd
	m.Resume = sid != ""
	if sid != "" {
		m.ForkSourceID = ""
		m.RootSessionID = sid
	}
	return m
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, err error) {
	apierr.Write(w, status, err)
}

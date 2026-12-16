package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/events"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

var backgroundEvery = 5 * time.Second

type backgroundAgent struct {
	providers.BackgroundSession
	Context string `json:"context"`
}

type backgroundList struct {
	Profile  string            `json:"profile"`
	Sessions []backgroundAgent `json:"sessions"`
	Error    string            `json:"error,omitempty"`
}

func (s *Server) registerBackground(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/agents/background", s.backgroundAgents)
	mux.HandleFunc("POST /api/agents/background/attach", s.attachBackground)
	// Literal paths: a {action} wildcard would collide with /api/agents/{run}/….
	for _, action := range []string{"logs", "stop", "rm"} {
		mux.HandleFunc("POST /api/agents/background/"+action, func(w http.ResponseWriter, r *http.Request) { s.backgroundAction(w, r, action) })
	}
}

// Select one Claude-family CLI. Wrappers can have different native homes, so
// the UI selects whose jobs to list and uses that same CLI to attach. We never
// probe every wrapper by executing it while showing the sidebar.
func backgroundProfile(name string) (model.Profile, error) {
	list, err := providers.Catalog()
	if err != nil {
		return model.Profile{}, err
	}
	if name != "" {
		p, ok := providers.MatchProfile(name, providers.ProfilesFromCatalog(list))
		if !ok || p.Engine != "claude" || p.Hidden || !slices.ContainsFunc(list, func(info providers.ProfileInfo) bool {
			return info.Name == p.Name && info.Available
		}) {
			return model.Profile{}, invalid("该 CLI 不支持 Claude 后台会话或不可用")
		}
		return p, nil
	}
	var first *model.Profile
	for _, p := range list {
		if p.Engine == "claude" && !p.Hidden && p.Available {
			if providers.IsNativeCommand(p.Profile) {
				return p.Profile, nil
			}
			if first == nil {
				v := p.Profile
				first = &v
			}
		}
	}
	if first != nil {
		return *first, nil
	}
	return model.Profile{}, invalid("未发现可用的 Claude 系 CLI")
}

type resolvedRoot struct {
	path string
	real string
}

func resolveBackgroundCWD(ctx context.Context, cwd string) (string, bool) {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return "", false
	}
	cleaned := filepath.Clean(cwd)
	if err := paths.ValidatePath(cleaned); err != nil {
		return "", false
	}
	real, err := paths.EvalSymlinksContext(ctx, cleaned)
	if err != nil {
		return "", false
	}
	return real, true
}

func resolveWorkspaceRoots(ws workspace.Workspace, cache map[string]string) []resolvedRoot {
	if len(ws.Roots) == 0 {
		return nil
	}
	out := make([]resolvedRoot, 0, len(ws.Roots))
	for _, root := range ws.Roots {
		r, ok := cache[root.Path]
		if !ok {
			var err error
			r, err = filepath.EvalSymlinks(root.Path)
			if err != nil {
				r = ""
			}
			if cache != nil {
				cache[root.Path] = r
			}
		}
		if r == "" {
			continue
		}
		out = append(out, resolvedRoot{path: root.Path, real: r})
	}
	return out
}

func matchBackgroundLocation(realCWD string, roots []resolvedRoot) (string, string, int) {
	if realCWD == "" {
		return "", "", -1
	}
	best, path, key := -1, "", ""
	for _, root := range roots {
		rel, err := filepath.Rel(root.real, realCWD)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || len(root.real) <= best {
			continue
		}
		best, path, key = len(root.real), filepath.Join(root.path, rel), "root:"+root.path
	}
	return path, key, best
}

func projectBackgroundSessions(ws workspace.Workspace, list []providers.BackgroundSession, realCWDs []string, rootCache map[string]string) []backgroundAgent {
	out := []backgroundAgent{}
	if len(list) == 0 {
		return out
	}
	roots := resolveWorkspaceRoots(ws, rootCache)
	if len(roots) == 0 {
		return out
	}
	for i, session := range list {
		path, key, _ := matchBackgroundLocation(realCWDs[i], roots)
		if key == "" {
			continue
		}
		session.CWD = path
		out = append(out, backgroundAgent{BackgroundSession: session, Context: key})
	}
	return out
}

// Resolve before matching: symlinks cannot bring foreign sessions into a
// workspace. Return the deepest root, using its displayed path even when the
// CLI reports a realpath or a different symlink to the same checkout.
func backgroundLocation(ws workspace.Workspace, cwd string) (string, string, int) {
	realCWD, ok := resolveBackgroundCWD(context.Background(), cwd)
	if !ok {
		return "", "", -1
	}
	return matchBackgroundLocation(realCWD, resolveWorkspaceRoots(ws, nil))
}

func (s *Server) loadBackground(ctx context.Context, wsID, profile, cwd string) (backgroundList, model.Profile, error) {
	// A list names the CLI it was asked for, even when that CLI cannot be
	// used: the page tells the lists of two subscriptions apart by it.
	out := backgroundList{Profile: profile, Sessions: []backgroundAgent{}}
	ws, err := s.workspaceOf(wsID)
	if err != nil {
		return out, model.Profile{}, err
	}
	if cwd != "" {
		if cwd, err = s.terminalCWD(wsID, cwd); err != nil {
			return out, model.Profile{}, err
		}
	}
	p, err := backgroundProfile(profile)
	if err != nil {
		return out, p, err
	}
	out.Profile = p.Name
	list, err := providers.ListBackground(ctx, p, cwd)
	if err != nil {
		return out, p, err
	}
	if len(list) == 0 {
		return out, p, nil
	}
	realCWDs := make([]string, len(list))
	for i, session := range list {
		realCWDs[i], _ = resolveBackgroundCWD(ctx, session.CWD)
	}
	out.Sessions = projectBackgroundSessions(ws, list, realCWDs, nil)
	return out, p, nil
}

func (s *Server) backgroundAgents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	out, _, err := s.loadBackground(r.Context(), q.Get("ws"), q.Get("profile"), q.Get("cwd"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// backgroundQueue bounds the lists waiting for one page; a list is only sent
// when it changed.
const backgroundQueue = 16

// backgroundHub fans out one per-profile background poller across all open
// windows watching that profile. Removing the last subscriber cancels the
// poller and deletes it from pollers.
type backgroundHub struct {
	s       *Server
	mu      sync.Mutex
	pollers map[string]*backgroundPoller
}

func newBackgroundHub(s *Server) *backgroundHub {
	return &backgroundHub{s: s, pollers: map[string]*backgroundPoller{}}
}

type backgroundFeedSub struct {
	hub    *backgroundHub
	poller *backgroundPoller
	wsID   string
	sink   events.Sink
	once   sync.Once
	// Owned exclusively by poller.run().
	last      []byte
	delivered bool
}

func (sub *backgroundFeedSub) Close() {
	sub.once.Do(func() {
		sub.hub.unsubscribe(sub)
	})
}

// Inbound: the page sends nothing on this feed.
func (*backgroundFeedSub) Inbound(json.RawMessage) {}

type backgroundPoller struct {
	hub        *backgroundHub
	reqProfile string
	ctx        context.Context
	cancel     context.CancelFunc
	wake       chan struct{}

	// Guarded by hub.mu.
	subs map[*backgroundFeedSub]struct{}
}

func (h *backgroundHub) subscribe(wsID, reqProfile string, sink events.Sink) (*backgroundFeedSub, error) {
	h.mu.Lock()
	p := h.pollers[reqProfile]
	sub := &backgroundFeedSub{hub: h, wsID: wsID, sink: sink}
	if p == nil {
		ctx, cancel := context.WithCancel(h.s.ctx)
		p = &backgroundPoller{
			hub:        h,
			reqProfile: reqProfile,
			ctx:        ctx,
			cancel:     cancel,
			wake:       make(chan struct{}, 1),
			subs:       map[*backgroundFeedSub]struct{}{sub: {}},
		}
		sub.poller = p
		h.pollers[reqProfile] = p
		if !h.s.goBG(p.run) {
			delete(h.pollers, reqProfile)
			cancel()
			h.mu.Unlock()
			return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
		}
		h.mu.Unlock()
		return sub, nil
	}
	sub.poller = p
	p.subs[sub] = struct{}{}
	h.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return sub, nil
}

func (h *backgroundHub) unsubscribe(sub *backgroundFeedSub) {
	h.mu.Lock()
	p := sub.poller
	if p != nil {
		delete(p.subs, sub)
		if len(p.subs) == 0 {
			if h.pollers[p.reqProfile] == p {
				delete(h.pollers, p.reqProfile)
			}
			p.cancel()
		}
	}
	h.mu.Unlock()
}

func (p *backgroundPoller) snapshotSubs() []*backgroundFeedSub {
	p.hub.mu.Lock()
	subs := make([]*backgroundFeedSub, 0, len(p.subs))
	for sub := range p.subs {
		subs = append(subs, sub)
	}
	p.hub.mu.Unlock()
	return subs
}

func hasUndeliveredSubs(subs []*backgroundFeedSub) bool {
	for _, sub := range subs {
		if !sub.delivered {
			return true
		}
	}
	return false
}

func (p *backgroundPoller) deliver(subs []*backgroundFeedSub, onlyUndelivered bool, profName string, list []providers.BackgroundSession, realCWDs []string, pollErr error) {
	if len(subs) == 0 {
		return
	}
	var payloads map[string][]byte
	var rootCache map[string]string
	for _, sub := range subs {
		if onlyUndelivered && sub.delivered {
			continue
		}
		data, ok := payloads[sub.wsID]
		if !ok {
			out := backgroundList{Profile: profName, Sessions: []backgroundAgent{}}
			if pollErr != nil {
				out.Error = pollErr.Error()
			} else if ws, err := p.hub.s.workspaceOf(sub.wsID); err != nil {
				out.Error = err.Error()
			} else {
				if rootCache == nil {
					rootCache = make(map[string]string)
				}
				out.Sessions = projectBackgroundSessions(ws, list, realCWDs, rootCache)
			}
			var err error
			data, err = json.Marshal(out)
			if err != nil {
				continue
			}
			if payloads == nil {
				payloads = make(map[string][]byte)
			}
			payloads[sub.wsID] = data
		}
		if !sub.delivered || !bytes.Equal(data, sub.last) {
			if !sub.sink.Send(data) {
				sub.Close()
				continue
			}
			sub.last = data
			sub.delivered = true
		}
	}
}

func (p *backgroundPoller) run() {
	defer p.cancel()
	tick := time.NewTicker(backgroundEvery)
	defer tick.Stop()

	var (
		hasResult    bool
		lastProfile  string
		lastList     []providers.BackgroundSession
		lastRealCWDs []string
		lastErr      error
	)

	poll := func() bool {
		profName := p.reqProfile
		prof, err := backgroundProfile(p.reqProfile)
		var list []providers.BackgroundSession
		var realCWDs []string
		if err == nil {
			profName = prof.Name
			list, err = providers.ListBackground(p.ctx, prof, "")
		}
		if p.ctx.Err() != nil {
			return false
		}
		if err == nil && len(list) > 0 {
			realCWDs = make([]string, len(list))
			for i, session := range list {
				realCWDs[i], _ = resolveBackgroundCWD(p.ctx, session.CWD)
			}
			if p.ctx.Err() != nil {
				return false
			}
		}
		hasResult = true
		lastProfile = profName
		lastList = list
		lastRealCWDs = realCWDs
		lastErr = err
		return true
	}

	for {
		if !poll() {
			return
		}
		p.deliver(p.snapshotSubs(), false, lastProfile, lastList, lastRealCWDs, lastErr)
	wait:
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-p.wake:
				if !hasResult {
					continue
				}
				subs := p.snapshotSubs()
				if !hasUndeliveredSubs(subs) {
					continue
				}
				if lastErr != nil {
					// Retry after error: re-poll immediately instead of replaying stale error.
					tick.Reset(backgroundEvery)
					break wait
				}
				p.deliver(subs, true, lastProfile, lastList, lastRealCWDs, lastErr)
			case <-tick.C:
				break wait
			}
		}
	}
}

// backgroundFeed is the "background" feed of the window socket. It queries
// only while a page is subscribed, then pushes changes; the web page has no
// polling timer. Each command and its children stop with the subscription.
// The subscribe frame names the CLI: {"profile": "…"}.
type backgroundFeed struct{ s *Server }

func (f backgroundFeed) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	s := f.s
	var p struct {
		Profile string `json:"profile"`
	}
	if err := req.Decode(&p); err != nil {
		return nil, err
	}
	if _, err := s.workspaceOf(req.WS); err != nil {
		return nil, feedError(err)
	}
	return s.bgFeed.subscribe(req.WS, p.Profile, sink)
}

type backgroundSub struct{ cancel context.CancelFunc }

func (b backgroundSub) Close() { b.cancel() }

// Inbound: the page sends nothing on this feed.
func (backgroundSub) Inbound(json.RawMessage) {}

func (s *Server) attachBackground(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WS      string `json:"ws"`
		Profile string `json:"profile"`
		ID      string `json:"id"`
		Cols    int    `json:"cols"`
		Rows    int    `json:"rows"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if !providers.ValidBackgroundID(body.ID) {
		fail(w, invalid("后台会话 id 无效"))
		return
	}
	out, p, err := s.loadBackground(r.Context(), body.WS, body.Profile, "")
	if err != nil {
		fail(w, err)
		return
	}
	i := slices.IndexFunc(out.Sessions, func(a backgroundAgent) bool { return a.ID == body.ID })
	if i < 0 {
		writeError(w, http.StatusNotFound, errors.New("后台会话已结束或不在该工作区内，请刷新列表"))
		return
	}
	session := out.Sessions[i]
	cwd, err := s.terminalCWD(body.WS, session.CWD)
	if err != nil {
		fail(w, err)
		return
	}
	command, err := providers.BackgroundCommand(p, "attach", session.ID)
	if err != nil {
		fail(w, err)
		return
	}
	terms, err := s.PTY.List()
	if err != nil {
		fail(w, err)
		return
	}
	for _, t := range terms {
		if t.Alive && t.WS == body.WS && t.Context == session.Context && slices.Equal(t.Command, command) {
			writeJSON(w, http.StatusOK, s.terminalView(t))
			return
		}
	}
	// attach joins an existing job; launch/session/plugin flags would instead
	// change its semantics. The native background listing remains its observer.
	info, err := s.PTY.Create(ptyd.CreateSpec{WS: body.WS, WSName: s.workspaceName(body.WS), CWD: cwd, Context: session.Context, Command: command, Env: s.terminalEnvFor(cwd), Title: p.Name + " · " + session.ID, Cols: body.Cols, Rows: body.Rows})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.terminalView(info))
}

// Claude Code 2.1.289 runs a --bg job in a 200×50 PTY (ptyCols/ptyRows of its
// job host) until an attached terminal resizes it; `claude logs` prints the
// raw tail of that stream, cursor movement included.
const backgroundCols, backgroundRows = 200, 50

// POST /api/agents/background/{logs,stop,rm}: one management subcommand on a
// job of this workspace, as a fixed argv. A CLI refusal is a 409 carrying the
// CLI's own text; for rm also the --discard-unpushed/--force-remove-worktree
// value it reported, which the page only sends back after the user confirms.
func (s *Server) backgroundAction(w http.ResponseWriter, r *http.Request, action string) {
	var body struct {
		WS          string `json:"ws"`
		Profile     string `json:"profile"`
		ID          string `json:"id"`
		Discard     string `json:"discard"`
		ForceRemove string `json:"forceRemove"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if !providers.ValidBackgroundID(body.ID) {
		fail(w, invalid("后台会话 id 无效"))
		return
	}
	if action != "rm" && (body.Discard != "" || body.ForceRemove != "") {
		fail(w, invalid("只有删除可以带 --discard-unpushed / --force-remove-worktree"))
		return
	}
	// Re-list at execution time: a job that ended, moved or left the
	// workspace since the page drew its row is not acted on.
	out, p, err := s.loadBackground(r.Context(), body.WS, body.Profile, "")
	if err != nil {
		fail(w, err)
		return
	}
	if !slices.ContainsFunc(out.Sessions, func(a backgroundAgent) bool { return a.ID == body.ID }) {
		writeError(w, http.StatusNotFound, errors.New("后台会话已删除或不在该工作区内，请刷新列表"))
		return
	}
	var result struct {
		Text   string `json:"text,omitempty"`
		Output string `json:"output,omitempty"`
	}
	switch action {
	case "logs":
		var data []byte
		if data, err = providers.BackgroundLogs(r.Context(), p, body.ID); err == nil {
			lines := ptyd.RenderScreen(data, backgroundCols, backgroundRows).Lines
			for i := range lines {
				lines[i] = strings.TrimRight(lines[i], " ")
			}
			result.Text = strings.TrimRight(strings.Join(lines, "\n"), "\n")
		}
	case "stop":
		result.Output, err = providers.StopBackground(r.Context(), p, body.ID)
	case "rm":
		result.Output, err = providers.RemoveBackground(r.Context(), p, body.ID, body.Discard, body.ForceRemove)
	}
	var refused *providers.BackgroundRefused
	if errors.As(err, &refused) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": refused.Error(), "output": refused.Output,
			"discard": refused.Discard, "forceRemove": refused.ForceRemove})
		return
	}
	if errors.Is(err, providers.ErrBackgroundValue) {
		err = invalid("%v", err)
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// Host-wide observation of Claude background jobs for /api/attention
// (FT149-02): a job waiting for an answer or failed in any workspace reaches
// the Mac 「等你回答」 panel and notifications, not only the current
// workspace's sidebar. It runs while an unscoped /api/agents/events socket
// (the Mac shell's) is open. Every backgroundStatEvery it fingerprints each
// native home's jobs/ directory without starting a process; `agents --json`
// runs for a home only when that fingerprint changed or backgroundListEvery
// passed, and never for a home without jobs.
var (
	backgroundStatEvery = 2 * time.Second
	backgroundListEvery = 30 * time.Second
)

// backgroundSeen is one job in its workspace, as the attention snapshot needs it.
type backgroundSeen struct {
	Profile   string
	Session   providers.BackgroundSession
	WS        string
	Workspace string
	Context   string
	// At is when loomd first saw the job in its current state; a waiting
	// job's question identity and an error's identity derive from it.
	At time.Time
}

type backgroundWatch struct {
	s    *Server
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
	stop chan struct{}
	rows []backgroundSeen
}

func newBackgroundWatch(s *Server) *backgroundWatch {
	return &backgroundWatch{s: s, subs: map[chan struct{}]struct{}{}}
}

// subscribe returns a channel that receives a value when the observed set
// changes. The first subscriber starts the observer; the last one stops it
// and drops its rows, which would otherwise go stale unobserved.
func (b *backgroundWatch) subscribe() (<-chan struct{}, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan struct{}, 1)
	b.subs[ch] = struct{}{}
	if b.stop == nil {
		stop := make(chan struct{})
		if b.s.goBG(func() { b.loop(stop) }) {
			b.stop = stop
		}
	}
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.subs, ch)
		if len(b.subs) == 0 && b.stop != nil {
			close(b.stop)
			b.stop, b.rows = nil, nil
		}
	}
}

func (b *backgroundWatch) snapshot() []backgroundSeen {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.rows)
}

func (b *backgroundWatch) loop(stop chan struct{}) {
	ctx, cancel := context.WithCancel(b.s.ctx)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	type homeState struct {
		stamp  string
		listed time.Time
		rows   []backgroundSeen
	}
	homes := map[string]*homeState{}
	var prevOrder []string
	tick := time.NewTicker(backgroundStatEvery)
	defer tick.Stop()
	for {
		var order []string
		changed := false
		for _, h := range backgroundHomes() {
			st := homes[h.Path]
			if st == nil {
				st = &homeState{}
				homes[h.Path] = st
			}
			order = append(order, h.Path)
			stamp := providers.BackgroundJobsStamp(h.Path)
			if stamp == "" {
				if len(st.rows) > 0 {
					changed = true
				}
				st.stamp, st.rows = "", nil
				continue
			}
			if stamp == st.stamp && time.Since(st.listed) < backgroundListEvery {
				continue
			}
			// A failed listing keeps this home's last rows: a waiting job
			// must not flicker out and in (and notify again) over one bad
			// read. The stamp is recorded either way, so the next change or
			// backgroundListEvery retries rather than every stat tick.
			st.stamp, st.listed = stamp, time.Now()
			list, err := providers.ListBackground(ctx, h.Profile, "")
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("background watch: %s: %v", h.Path, err)
				continue
			}
			st.rows = b.place(h.Profile.Name, list)
			changed = true
		}
		if !slices.Equal(order, prevOrder) {
			if len(homes) > len(order) {
				keep := make(map[string]struct{}, len(order))
				for _, p := range order {
					keep[p] = struct{}{}
				}
				for p, st := range homes {
					if _, ok := keep[p]; !ok {
						if len(st.rows) > 0 {
							changed = true
						}
						delete(homes, p)
					}
				}
			}
			if !changed && len(prevOrder) > 0 {
				for _, p := range order {
					if len(homes[p].rows) > 0 {
						changed = true
						break
					}
				}
			}
			prevOrder = order
		}
		if changed {
			var rows []backgroundSeen
			seen := map[string]bool{}
			for _, path := range order {
				for _, row := range homes[path].rows {
					if !seen[row.Session.ID] {
						seen[row.Session.ID] = true
						rows = append(rows, row)
					}
				}
			}
			b.publish(stop, rows)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// backgroundHomes lists the homes of the available, visible Claude-family CLIs.
func backgroundHomes() []providers.BackgroundHome {
	list, err := providers.Catalog()
	if err != nil {
		log.Printf("background watch: %v", err)
		return nil
	}
	var profiles []model.Profile
	for _, p := range list {
		if p.Engine == "claude" && !p.Hidden && p.Available {
			profiles = append(profiles, p.Profile)
		}
	}
	return providers.BackgroundHomes(profiles)
}

// place maps each job to the workspace whose root holds its cwd most deeply.
// A job outside every workspace has no place to be opened and is left out.
func (b *backgroundWatch) place(profile string, list []providers.BackgroundSession) []backgroundSeen {
	if len(list) == 0 {
		return nil
	}
	var all []workspace.Workspace
	if b.s.WS != nil {
		all, _ = b.s.WS.List()
	}
	if len(all) == 0 {
		return nil
	}
	realCWDs := make([]string, len(list))
	for i, session := range list {
		realCWDs[i], _ = resolveBackgroundCWD(context.Background(), session.CWD)
	}
	rootCache := make(map[string]string)
	wsRoots := make([][]resolvedRoot, len(all))
	for i, ws := range all {
		wsRoots[i] = resolveWorkspaceRoots(ws, rootCache)
	}
	var out []backgroundSeen
	for i, session := range list {
		if realCWDs[i] == "" {
			continue
		}
		best := backgroundSeen{Profile: profile, Session: session}
		depth := -1
		for j, ws := range all {
			path, key, d := matchBackgroundLocation(realCWDs[i], wsRoots[j])
			if key != "" && d > depth {
				depth, best.WS, best.Workspace, best.Context = d, ws.ID, ws.Name, key
				best.Session.CWD = path
			}
		}
		if depth >= 0 {
			out = append(out, best)
		}
	}
	return out
}

type bgRowKey struct {
	profile string
	id      string
	state   string
}

// publish keeps each job's At while its state is unchanged and signals the
// subscribers when anything they show changed.
func (b *backgroundWatch) publish(stop chan struct{}, rows []backgroundSeen) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stop != stop {
		return // the last subscriber left; this loop is ending
	}
	var prevAt map[bgRowKey]time.Time
	if len(rows) > 0 && len(b.rows) > 0 {
		prevAt = make(map[bgRowKey]time.Time, len(b.rows))
		for _, old := range b.rows {
			prevAt[bgRowKey{old.Profile, old.Session.ID, old.Session.State}] = old.At
		}
	}
	now := time.Now()
	for i := range rows {
		if at, ok := prevAt[bgRowKey{rows[i].Profile, rows[i].Session.ID, rows[i].Session.State}]; ok {
			rows[i].At = at
		} else {
			rows[i].At = now
		}
	}
	if slices.Equal(rows, b.rows) {
		return
	}
	b.rows = rows
	for ch := range b.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

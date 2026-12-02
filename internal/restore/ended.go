package restore

// 「全部续接」 (UD-02): Agents whose launch ended because ptyd restarted
// (runtime.json end_reason ptyd_restart) or is lost on another ptyd (serve's
// end_note.json, server/end_reason.go) are reopened in their own run, the
// same way the restore list reopens them. This also covers a ptyd that left
// no list. So are Agents the system killed (FT47-04): oom, and signal:9,
// which is what an OOM kill without evidence looks like. When the list has
// any, it carries the host's memory now: the page shows it before the click
// (and advises stopping something first when little is left), it does not
// refuse. An Agent the user dismissed in the restore bar is not offered:
//
//	GET  /api/restore/ended?ws=  → {count, agents: [EndedRun], memory?}
//	                               (each with its context/recache when read, FT149-03)
//	POST /api/restore/ended {ws, runs?, cols?, rows?}
//	                             → {restored, skipped, failed, gone?} (From is "run:<id>";
//	                               gone: listed runs no longer offered)
//	POST /api/restore/ended {ws, runs, dismiss: true} → {dismissed, gone}
//
// A killed Agent's exited terminal is still in ptyd: it is closed before its
// run is reopened, so the run has one terminal.
//
// Only the newest run of a native session is offered (a later resume or fork
// of it already continued the conversation), only within EndedWindow, and
// never a run that is running again here. A lost Agent still writes its
// session from the old ptyd: resuming it is refused with a hint to fork.
// Reopened runs leave the restore list; a launch that fails stays offered.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/hostres"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

// EndedWindow is how long an Agent ended by a ptyd restart is offered.
const EndedWindow = 72 * time.Hour

// EndedRun is one offered Agent.
type EndedRun struct {
	Run     string    `json:"run"`
	Title   string    `json:"title,omitempty"`
	Profile string    `json:"profile,omitempty"`
	Engine  string    `json:"engine"`
	Session string    `json:"session,omitempty"`
	Reason  string    `json:"reason"` // ptyd_restart | ptyd_lost | oom | signal:9
	Ended   time.Time `json:"ended"`
	// Context and Recache are what resuming it re-reads (FT149-03): its last
	// context occupancy and the latest resume's re-cache record; omitted
	// while loomd has not read the run yet.
	Context int            `json:"context,omitempty"`
	Recache *model.Recache `json:"recache,omitempty"`
	// TerminalFrom is omitted when the old pane's identity is unknown.
	TerminalFrom string `json:"terminalFrom,omitempty"`
	launch       string // the offered launch, never a later resume
}

// usageWait bounds what one listing waits for the runs' first reads; a run
// still being read is listed without its cost (the read goes on).
const usageWait = 40 * time.Millisecond

type endedView struct {
	Count  int                 `json:"count"`
	Agents []EndedRun          `json:"agents"`
	Memory *hostres.MemoryView `json:"memory,omitempty"`
}

// killedEnd is the end of a CLI the system killed (FT47-04).
var killedEnd = model.EndSignal(9)

// offered reports the end reasons 「全部续接」 offers.
func offered(reason string) bool {
	switch reason {
	case model.EndPTYDRestart, model.EndPTYDLost, model.EndOOM, killedEnd:
		return true
	}
	return false
}

// sessionKey identifies a native conversation across runs; "" for a run
// without one.
func sessionKey(m model.Manifest) string {
	sid := providers.BindExplicit(m).SessionID
	if sid == "" {
		return ""
	}
	return m.Profile.Engine + "\x00" + sid
}

type offeredEnded struct {
	ws         string
	run        EndedRun
	sessionKey string
	created    time.Time
}

// recentEnded remembers recently offered EndedRuns keyed by manifest path so
// different store roots stay isolated and a run whose manifest becomes
// unreadable after being offered stays offered and reports failure on reopen
// (BG491-01), regardless of how its mode, ctime, mtime, or size changed.
var recentEnded = struct {
	sync.Mutex
	byPath map[string]offeredEnded
}{byPath: map[string]offeredEnded{}}

func forgetEnded(run string) {
	dir, err := store.Dir(run)
	if err != nil {
		return
	}
	path := filepath.Join(dir, "manifest.json")
	recentEnded.Lock()
	delete(recentEnded.byPath, path)
	recentEnded.Unlock()
}

// endedRuns lists the workspace's Agents ended by a ptyd restart, newest
// first. live holds the runs with a live terminal.
func endedRuns(ws string, live map[string]bool, now time.Time) ([]EndedRun, error) {
	list, _, err := endedRunsChecked(ws, live, now)
	return list, err
}

func endedRunsChecked(ws string, live map[string]bool, now time.Time) ([]EndedRun, map[string]*store.CorruptError, error) {
	runs, broken, err := store.ListChecked() // newest first
	if err != nil {
		return nil, nil, err
	}
	root, err := store.Root()
	if err != nil {
		return nil, nil, err
	}
	cleanRoot := filepath.Clean(root)
	brokenByPath := make(map[string]*store.CorruptError, len(broken))
	brokenByRun := make(map[string]*store.CorruptError, len(broken))
	for _, c := range broken {
		if c.Path != "" {
			brokenByPath[c.Path] = c
		}
		if c.Run != "" {
			brokenByRun[c.Run] = c
		}
	}
	readableByPath := make(map[string]string, len(runs))
	newestSessionCreated := map[string]time.Time{}
	seen := map[string]bool{}
	var mine []model.Manifest
	var mineKey []string
	for _, m := range runs {
		readableByPath[filepath.Join(cleanRoot, m.ID, "manifest.json")] = m.WorkspaceID
		if m.Profile.Engine != "claude" && m.Profile.Engine != "codex" {
			continue
		}
		key := sessionKey(m)
		newest := key == "" || !seen[key]
		if key != "" {
			seen[key] = true
			if _, ok := newestSessionCreated[key]; !ok {
				newestSessionCreated[key] = m.Created
			}
		}
		if newest && m.WorkspaceID == ws && !live[m.ID] && m.LaunchID != "" {
			mine = append(mine, m)
			mineKey = append(mineKey, key)
		}
	}
	type endedItem struct {
		run     EndedRun
		created time.Time
	}
	var items []endedItem
	offeredReadable := map[string]offeredEnded{}
	if len(mine) > 0 {
		for i, rt := range store.ReadLaunchRuntimes(mine) {
			m := mine[i]
			if rt.LaunchID == "" {
				continue // never launched (or runtime unreadable)
			}
			if at := rt.EndTime(); (!at.IsZero() || rt.EndReason != "") && (!offered(rt.EndReason) || now.Sub(at) > EndedWindow) {
				continue // ended for another reason or past EndedWindow
			}
			note, err := store.ReadEndNote(m)
			if err != nil {
				return nil, nil, err
			}
			reason, ended := rt.End(note)
			if note.Dismissed || !offered(reason) {
				continue
			}
			if now.Sub(ended) > EndedWindow {
				continue
			}
			// A wrapper that wrote its exit is gone; one serve recorded without
			// an exit may still run (it outlived the cause). A lost one runs by
			// definition: it is offered, and resuming it is refused while it
			// still writes its session.
			if reason == model.EndPTYDRestart && rt.Exited == nil && providers.RunProcessAlive(m.ID) {
				continue
			}
			title := m.Title
			if title == "" {
				title = m.Profile.Name
			}
			sid, _ := session(m)
			er := EndedRun{Run: m.ID, launch: rt.LaunchID, Title: title, Profile: m.Profile.Name, Engine: m.Profile.Engine, Session: sid, Reason: reason, Ended: ended}
			items = append(items, endedItem{run: er, created: m.Created})
			path := filepath.Join(cleanRoot, m.ID, "manifest.json")
			offeredReadable[path] = offeredEnded{ws: ws, run: er, sessionKey: mineKey[i], created: m.Created}
		}
	}

	type brokenCandidate struct {
		path string
		item offeredEnded
	}
	var brokenCandidates []brokenCandidate
	recentEnded.Lock()
	for path, prev := range recentEnded.byPath {
		if filepath.Dir(filepath.Dir(path)) != cleanRoot {
			continue
		}
		rws, isReadable := readableByPath[path]
		_, isBroken := brokenByPath[path]
		if !isReadable && !isBroken {
			delete(recentEnded.byPath, path)
			continue
		}
		if isReadable {
			if prev.ws == ws {
				if _, stillOffered := offeredReadable[path]; !stillOffered {
					delete(recentEnded.byPath, path)
				}
			} else if rws != prev.ws {
				delete(recentEnded.byPath, path)
			}
			continue
		}
		if prev.ws != ws {
			continue
		}
		if live[prev.run.Run] || now.Sub(prev.run.Ended) > EndedWindow {
			delete(recentEnded.byPath, path)
			continue
		}
		if prev.sessionKey != "" {
			if newest, ok := newestSessionCreated[prev.sessionKey]; ok && !newest.Before(prev.created) {
				delete(recentEnded.byPath, path)
				continue
			}
		}
		brokenCandidates = append(brokenCandidates, brokenCandidate{path: path, item: prev})
	}
	for path, entry := range offeredReadable {
		recentEnded.byPath[path] = entry
	}
	recentEnded.Unlock()

	var dismissedCandidates []brokenCandidate
	addedBroken := false
	for _, cand := range brokenCandidates {
		if note, err := store.ReadEndNote(model.Manifest{ID: cand.item.run.Run, LaunchID: cand.item.run.launch}); err == nil && note.Dismissed {
			dismissedCandidates = append(dismissedCandidates, cand)
			continue
		}
		items = append(items, endedItem{run: cand.item.run, created: cand.item.created})
		addedBroken = true
	}
	if len(dismissedCandidates) > 0 {
		recentEnded.Lock()
		for _, cand := range dismissedCandidates {
			if cur, ok := recentEnded.byPath[cand.path]; ok && cur.run.launch == cand.item.run.launch {
				delete(recentEnded.byPath, cand.path)
			}
		}
		recentEnded.Unlock()
	}
	if addedBroken {
		sort.SliceStable(items, func(i, j int) bool {
			if !items[i].created.Equal(items[j].created) {
				return items[i].created.After(items[j].created)
			}
			return items[i].run.Run < items[j].run.Run
		})
	}
	out := make([]EndedRun, len(items))
	for i, it := range items {
		out[i] = it.run
	}
	return out, brokenByRun, nil
}

// lostMessage refuses a lost Agent: its CLI still writes the session from
// the old ptyd, and a second one on the same session would interleave them.
const lostMessage = "这个 Agent 还在旧版本的 ptyd 里运行，Argo 接不回来；续接会让两个进程同时写同一个会话。请在历史会话里对它用「分叉」"

// liveRuns are the runs with a live terminal in the current ptyd.
func liveRuns(list []ptyd.Info) map[string]bool {
	live := map[string]bool{}
	for _, info := range list {
		if !info.Alive {
			continue
		}
		if a := agentOf(ptyd.ManifestEntry{Agent: info.Agent}); a != nil {
			live[a.Run] = true
		}
	}
	return live
}

type runLaunchKey struct {
	run, launch string
}

// endedTerminals accepts only an exact run/launch/workspace binding from this
// host's pending manifest or exited PTYs. Native sessions can span runs and a
// run can have several launches; neither identity alone proves an old pane.
// Conflicting terminal ids resolve to "". Released shells' EndedAgent is
// display history, not a restorable Agent.
func endedTerminals(ws string, pending []ptyd.ManifestEntry, current []ptyd.Info) map[runLaunchKey]string {
	ids := map[runLaunchKey]string{}
	add := func(id, entryWS string, raw json.RawMessage) {
		if id == "" || entryWS != ws {
			return
		}
		a := agentOf(ptyd.ManifestEntry{Agent: raw})
		if a == nil || a.Launch == "" {
			return
		}
		key := runLaunchKey{run: a.Run, launch: a.Launch}
		if prev, ok := ids[key]; !ok {
			ids[key] = id
		} else if prev != id {
			ids[key] = ""
		}
	}
	for _, e := range pending {
		add(e.ID, e.WS, e.Agent)
	}
	for _, info := range current {
		if !info.Alive {
			add(info.ID, info.WS, info.Agent)
		}
	}
	return ids
}

func (s *Service) listEnded(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		writeError(w, http.StatusBadRequest, errors.New("请求无效：缺少 ws"))
		return
	}
	current, err := s.o.PTY().List()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	list, err := endedRuns(ws, liveRuns(current), time.Now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("读取 Agent 记录失败：%w", err))
		return
	}
	if len(list) > 0 {
		pending, err := ptyd.Restorable(s.o.Paths)
		if err != nil {
			log.Printf("restore: read old terminal identities for ended agents: %v", err)
		}
		terms := endedTerminals(ws, pending, current)
		for i := range list {
			list[i].TerminalFrom = terms[runLaunchKey{run: list[i].Run, launch: list[i].launch}]
		}
	}
	if s.o.Usage != nil {
		by := time.Now().Add(usageWait)
		for i := range list {
			if u, ok := s.o.Usage(list[i].Run, by); ok {
				list[i].Context, list[i].Recache = u.Context, u.Recache
			}
		}
	}
	v := endedView{Count: len(list), Agents: list}
	for _, x := range list {
		if x.Reason == model.EndOOM || x.Reason == killedEnd {
			v.Memory = hostres.View(s.o.Memory())
			break
		}
	}
	writeJSON(w, http.StatusOK, v)
}

type endedRequest struct {
	AwaitViewer bool     `json:"awaitViewer,omitempty"`
	WS          string   `json:"ws"`
	Runs        []string `json:"runs"`
	Cols        int      `json:"cols"`
	Rows        int      `json:"rows"`
	// Dismiss is the main page bar's 「忽略」 (FT166-02): the restore bar's
	// dismissal, so these Agents are not offered again (D69).
	Dismiss bool `json:"dismiss"`
}

func (s *Service) reopenEnded(w http.ResponseWriter, r *http.Request) {
	var body endedRequest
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
	// 「忽略」 names the Agents the bar showed (BG231-01): one that ended
	// after the bar was drawn is not dismissed unseen.
	if body.Dismiss && len(body.Runs) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("请求无效：忽略需要列出 runs"))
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
	current, err := s.o.PTY().List()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	live := liveRuns(current)
	list, broken, err := endedRunsChecked(body.WS, live, time.Now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("读取 Agent 记录失败：%w", err))
		return
	}
	want := map[string]bool{}
	for _, run := range body.Runs {
		want[run] = true
	}
	if body.Dismiss {
		// BG263-02: a run continued elsewhere or past EndedWindow since the
		// bar was drawn is gone; the rest are still dismissed.
		var runs []EndedRun
		for _, x := range list {
			if want[x.Run] {
				runs = append(runs, x)
				delete(want, x.Run)
			}
		}
		for _, x := range runs {
			if err := dismissRun(x.Run); err != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("记录忽略失败：%w", err))
				return
			}
			if _, ok := broken[x.Run]; ok && x.launch != "" {
				if err := store.UpdateEndNote(x.Run, x.launch, func(n *model.EndNote) { n.Dismissed = true }); err != nil {
					writeError(w, http.StatusInternalServerError, fmt.Errorf("记录忽略失败：%w", err))
					return
				}
			}
			forgetEnded(x.Run)
		}
		writeJSON(w, http.StatusOK, dismissed{Dismissed: len(runs), Gone: gone(want)})
		return
	}
	// The restore list knows the terminal's context; a run without an entry
	// goes to the deepest workspace root containing its directory, as a
	// resume from the session library does.
	contexts := map[string]string{}
	var terms map[runLaunchKey]string
	if len(list) > 0 {
		pending, err := ptyd.Restorable(s.o.Paths)
		if err == nil {
			for _, e := range pending {
				if e.WS != body.WS {
					continue
				}
				if a := agentOf(e); a != nil {
					contexts[a.Run] = e.Context
				}
			}
		} else {
			log.Printf("restore: read old terminal identities for ended agents: %v", err)
		}
		terms = endedTerminals(body.WS, pending, current)
	}
	terminalFrom := map[string]string{}
	var chosen []ptyd.ManifestEntry
	var failed []Failed
	all := len(want) == 0 // decided before the loop below empties want
	for _, x := range list {
		if !all && !want[x.Run] {
			continue
		}
		delete(want, x.Run)
		if x.Reason == model.EndPTYDLost && providers.RunProcessAlive(x.Run) {
			failed = append(failed, Failed{From: "run:" + x.Run, Error: lostMessage})
			continue
		}
		// The listing may have served a cached manifest (its stat unchanged):
		// a record unreadable now fails here and stays offered (BG491-01).
		m, err := store.Manifest(x.Run)
		if err != nil {
			failed = append(failed, Failed{From: "run:" + x.Run, Error: "读不到这个 Agent 的记录：" + err.Error()})
			continue
		}
		context, ok := contexts[x.Run]
		if !ok {
			context, _ = wsp.RootContext(m.CWD)
		}
		terminalFrom[m.ID] = terms[runLaunchKey{run: x.Run, launch: x.launch}]
		meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: x.launch, Profile: m.Profile.Name, Engine: m.Profile.Engine, Leader: m.Leader})
		chosen = append(chosen, ptyd.ManifestEntry{ID: "run:" + m.ID, WS: body.WS, Context: context, CWD: m.CWD, Agent: meta, Created: m.Created})
	}
	// An explicitly picked run whose manifest is unreadable fails here rather
	// than disappearing as gone/404 even without a prior listEnded.
	if len(want) > 0 {
		for _, run := range body.Runs {
			if !want[run] {
				continue
			}
			if c, ok := broken[run]; ok && !live[run] {
				delete(want, run)
				failed = append(failed, Failed{From: "run:" + run, Error: "读不到这个 Agent 的记录：" + c.Error()})
			}
		}
	}
	// A pick that left the offer since the confirm (resumed elsewhere, past
	// the window; FT149-03) is reported as gone and the rest still resume;
	// a request that names no offered Agent at all is refused.
	if len(want) > 0 && len(chosen)+len(failed) == 0 {
		writeError(w, http.StatusNotFound, errors.New("这些 Agent 不在可续接列表里"))
		return
	}
	s.closeExited(chosen)
	res := s.reopen(r.Context(), wsp, chosen, body.Cols, body.Rows, body.AwaitViewer)
	res.Failed = append(failed, res.Failed...)
	if len(want) > 0 {
		res.Gone = gone(want)
	}
	done := map[string]bool{}
	for i, x := range res.Restored {
		run := x.From[len("run:"):]
		done[run] = true
		res.Restored[i].TerminalFrom = terminalFrom[run]
	}
	for _, x := range res.Skipped {
		done[x.From[len("run:"):]] = true
	}
	for run := range done {
		forgetEnded(run)
	}
	if len(done) > 0 {
		// Reopened here, so the restore bar must not offer them again.
		err := ptyd.UpdateRestorable(s.o.Paths, func(list []ptyd.ManifestEntry) []ptyd.ManifestEntry {
			out := list[:0]
			for _, e := range list {
				if e.WS != body.WS {
					out = append(out, e)
					continue
				}
				if a := agentOf(e); a == nil || !done[a.Run] {
					out = append(out, e)
				}
			}
			return out
		})
		if err != nil {
			log.Printf("restore: update the list after reopening ended agents: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// closeExited closes the exited terminals of the runs about to be reopened:
// an Agent the system killed left its terminal in ptyd, and a run listed with
// two terminals (one dead) would be shown, and marked ended, by the dead one.
// A launch that then fails keeps the run offered here.
func (s *Service) closeExited(chosen []ptyd.ManifestEntry) {
	runs := map[string]bool{}
	for _, e := range chosen {
		if a := agentOf(e); a != nil {
			runs[e.WS+"\x00"+a.Run] = true
		}
	}
	if len(runs) == 0 {
		return
	}
	list, err := s.o.PTY().List()
	if err != nil {
		log.Printf("restore: list terminals to close the exited ones: %v", err)
		return
	}
	for _, info := range list {
		if info.Alive {
			continue
		}
		a := agentOf(ptyd.ManifestEntry{Agent: info.Agent})
		if a == nil || !runs[info.WS+"\x00"+a.Run] {
			continue
		}
		if err := s.o.PTY().Kill(info.ID); err != nil {
			log.Printf("restore: close the exited terminal %s of %s: %v", info.ID, a.Run, err)
		}
	}
}

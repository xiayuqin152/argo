package browser

import (
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// invalidCatalog distinguishes invalid contents from filesystem failures.
type invalidCatalog struct{ error }

// Layout is the persisted browser directory. It deliberately contains only the
// server-owned tab catalog; no Chromium install/profile/download path is used.
type Layout struct {
	State string
}

func DefaultLayout() (Layout, error) {
	state, err := paths.StateDir()
	if err != nil {
		return Layout{}, err
	}
	return Layout{State: filepath.Join(state, "browser")}, nil
}

func (l Layout) Prepare() error {
	if l.State == "" {
		return fmt.Errorf("browser state 目录为空")
	}
	return paths.PrivateDir(l.State)
}

type Tab struct {
	ID           string `json:"id"`
	WS           string `json:"ws"`
	Order        int    `json:"order"`
	URL          string `json:"url"`
	Title        string `json:"title"`
	Name         string `json:"name,omitempty"`
	Favicon      string `json:"favicon,omitempty"`
	Loading      bool   `json:"loading"`
	CanGoBack    bool   `json:"canGoBack"`
	CanGoForward bool   `json:"canGoForward"`
	Owner        string `json:"owner"`
	Context      string `json:"context,omitempty"`
	Group        string `json:"group,omitempty"`
	Active       bool   `json:"active"`
	Takeover     bool   `json:"takeover"`
	// GrantedRuns are the Agent runs the user explicitly handed this page to
	// (a web quote or an element pick put into that Agent's composer). They
	// drive it like a page in their own browser tab but never close it.
	// statefile:discard-safe browser-tabs: 旧版本丢弃此字段是安全的：授权消失后新版拒绝 Agent 访问非所属页面，用户重新引用页面即可恢复，不扩大访问权限。
	GrantedRuns []string `json:"grantedRuns,omitempty"`
	// AgentWaiting: an Agent write was refused while the user holds the tab
	// (UD-04). Cleared with takeover.
	AgentWaiting bool   `json:"agentWaiting,omitempty"`
	Created      string `json:"created"`
}

type catalog struct {
	Version  int               `json:"version"`
	Next     uint64            `json:"next"`
	NextRef  uint64            `json:"nextRef"`
	Revision uint64            `json:"revision,omitempty"`
	Tabs     []Tab             `json:"tabs"`
	Current  map[string]string `json:"current"`
	Active   map[string]string `json:"active"`
	Origins  map[string]bool   `json:"origins"`
	Groups   []Group           `json:"groups,omitempty"`
}

func newCatalog() catalog {
	return catalog{Version: 1, Next: 1, Revision: 1, Tabs: []Tab{}, Current: map[string]string{}, Active: map[string]string{}, Origins: map[string]bool{}}
}

// tabsKind is tabs.json (D68).
var tabsKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "browser-tabs", Class: "browser", Label: "浏览器标签记录",
	Root: statefile.StateRoot, Glob: "browser/tabs.json", Current: 1, Legacy: 1,
})

// loadCatalog preserves the existing tabs.json exactly as far as the schema
// allows. An absent file starts a fresh catalog; an invalid existing file is an
// error rather than a silent empty-catalog reset.
func loadCatalog(dir string) (catalog, error) {
	c, _, err := loadCatalogDoc(filepath.Join(dir, "tabs.json"))
	return c, err
}

// loadCatalogDoc reads tabs.json through the state-file framework; the Doc
// says whether the file is read-only or was already set aside.
func loadCatalogDoc(path string) (catalog, statefile.Doc, error) {
	doc, err := tabsKind.Load(path)
	if err != nil || doc.Data == nil {
		return newCatalog(), doc, err
	}
	c, err := decodeCatalog(doc.Data)
	return c, doc, err
}

func decodeCatalog(b []byte) (catalog, error) {
	c := newCatalog()
	if err := json.Unmarshal(b, &c); err != nil {
		return c, &invalidCatalog{fmt.Errorf("browser tabs: %w", err)}
	}
	if c.Version != 1 || c.Next == 0 {
		return c, &invalidCatalog{fmt.Errorf("browser tabs 目录格式无效")}
	}
	if c.Revision == 0 {
		c.Revision = 1
	}
	if c.Tabs == nil {
		c.Tabs = []Tab{}
	}
	if c.Current == nil {
		c.Current = map[string]string{}
	}
	if c.Active == nil {
		c.Active = map[string]string{}
	}
	if c.Origins == nil {
		c.Origins = map[string]bool{}
	}
	// Pre-group catalogs displayed one list per owner. Preserve those pages
	// and current selections as a group when first loading the new schema.
	legacy := map[string]string{}
	legacyStart := len(c.Groups)
	for i := range c.Tabs {
		t := &c.Tabs[i]
		if t.Group != "" {
			continue
		}
		key := t.WS + "/" + t.Owner
		id := legacy[key]
		if id == "" {
			id = "b" + strings.TrimPrefix(t.ID, "t")
			legacy[key] = id
			// Bind the group to the session that opened the page, exactly like
			// open() does, so a pre-group terminal or external CLI keeps
			// driving its own pages after the upgrade. Only a user-owned page
			// stays a user group (empty session).
			session := ""
			switch {
			case strings.HasPrefix(t.Owner, "agent:"):
				session = t.WS + "/run/" + strings.TrimPrefix(t.Owner, "agent:")
			case strings.HasPrefix(t.Owner, "terminal:"):
				session = t.WS + "/terminal/" + strings.TrimPrefix(t.Owner, "terminal:")
			case strings.HasPrefix(t.Owner, "session:"):
				session = t.WS + "/session/" + strings.TrimPrefix(t.Owner, "session:")
			}
			c.Groups = append(c.Groups, Group{ID: id, WS: t.WS, Session: session, Current: t.ID})
		}
		t.Group = id
	}
	byID := make(map[string]Tab, len(c.Tabs))
	for _, t := range c.Tabs {
		byID[t.ID] = t
	}
	for i := range c.Groups {
		g := &c.Groups[i]
		if g.Session == "" || (i < legacyStart && g.Current != "") {
			continue
		}
		if id := c.Current[g.Session]; id != "" {
			if t, ok := byID[id]; ok && t.Group == g.ID && t.WS == g.WS {
				g.Current = id
			}
		}
	}
	max := uint64(0)
	for i := range c.Tabs {
		// A user's takeover is user data (UK-F1, D72): it survives a loomd
		// restart or upgrade until the user hands the tab back. Loading and
		// the waiting Agent's refused write are page/session state.
		c.Tabs[i].AgentWaiting = false
		c.Tabs[i].Loading = false
		if n, ok := parseTabNumber(c.Tabs[i].ID); ok && n > max {
			max = n
		}
	}
	if c.Next <= max {
		return c, &invalidCatalog{fmt.Errorf("browser tabs 的 next 不大于现有最大 id，拒绝修复/复用")}
	}
	if err := validateCatalog(c); err != nil {
		return c, &invalidCatalog{err}
	}
	return c, nil
}

func validateCatalog(c catalog) error {
	ids := map[string]bool{}
	byID := map[string]Tab{}
	for _, t := range c.Tabs {
		if !tabID.MatchString(t.ID) {
			return fmt.Errorf("browser tabs 含非法 id %q", t.ID)
		}
		if ids[t.ID] {
			return fmt.Errorf("browser tabs 含重复 id %q", t.ID)
		}
		if t.WS == "" {
			return fmt.Errorf("browser tabs 的 %s 缺少 workspace", t.ID)
		}
		for _, run := range t.GrantedRuns {
			if !runID.MatchString(run) {
				return fmt.Errorf("browser tabs 的 %s 含非法授权 run %q", t.ID, run)
			}
		}
		ids[t.ID] = true
		byID[t.ID] = t
	}
	for ws, id := range c.Active {
		t, ok := byID[id]
		if !ok || t.WS != ws {
			return fmt.Errorf("browser tabs 的 active %s=%s 与 catalog 不一致", ws, id)
		}
	}
	for key, id := range c.Current {
		t, ok := byID[id]
		if !ok {
			return fmt.Errorf("browser tabs 的 current %s 指向不存在/已删除标签 %s", key, id)
		}
		ws, _, ok := strings.Cut(key, "/")
		if !ok || ws == "" || t.WS != ws {
			return fmt.Errorf("browser tabs 的 current %s 与标签 workspace %s 不一致", key, t.WS)
		}
	}
	groups, sessions := map[string]Group{}, map[string]bool{}
	for _, g := range c.Groups {
		if g.ID == "" || g.WS == "" {
			return fmt.Errorf("browser group 缺少 id/workspace")
		}
		if _, exists := groups[g.ID]; exists {
			return fmt.Errorf("browser group 重复 id %s", g.ID)
		}
		groups[g.ID] = g
		if g.Session != "" {
			if !strings.HasPrefix(g.Session, g.WS+"/") || sessions[g.Session] {
				return fmt.Errorf("browser group session 不一致：%s", g.Session)
			}
			sessions[g.Session] = true
		}
		if g.Current != "" {
			if t, ok := byID[g.Current]; !ok || t.Group != g.ID || t.WS != g.WS {
				return fmt.Errorf("browser group current 不一致：%s", g.ID)
			}
		}
	}
	for _, t := range c.Tabs {
		if t.Group != "" {
			if g, ok := groups[t.Group]; !ok || g.WS != t.WS {
				return fmt.Errorf("browser tab group 不一致：%s", t.ID)
			}
		}
	}
	return nil
}

func parseTabNumber(id string) (uint64, bool) {
	if len(id) < 2 || id[0] != 't' {
		return 0, false
	}
	n, err := strconv.ParseUint(id[1:], 10, 64)
	return n, err == nil && n > 0
}

const stateFlushDelay = 250 * time.Millisecond

// stateFlush tracks an in-flight async tabs.json write running outside h.mu.
// done is closed immediately after WriteRaw returns (before re-acquiring h.mu),
// so synchronous saveLocked can drain it while holding h.mu without deadlock.
type stateFlush struct {
	done chan struct{}
	seq  uint64
	gen  uint64
	raw  []byte
	err  error
}

// finishStateFlushLocked records the outcome of a completed async write.
// Caller holds h.mu and has observed <-f.done.
func (h *Hub) finishStateFlushLocked(f *stateFlush) {
	if h.stateFlushing != f {
		return
	}
	h.stateFlushing = nil
	if f.err == nil && h.stateCommitGen == f.gen {
		h.saved = f.raw
		h.stateCommitGen++
		if f.seq > h.stateSavedSeq {
			h.stateSavedSeq = f.seq
		}
	}
}

func (h *Hub) markStateDirtyLocked() {
	h.stateDirtySeq++
	h.scheduleStateFlushLocked()
}

func (h *Hub) scheduleStateFlushLocked() {
	if h.closed || h.layout.State == "" || h.stateFlushStop != nil || h.stateFlushing != nil {
		return
	}
	after := h.after
	if after == nil {
		after = func(d time.Duration, f func()) func() {
			t := time.AfterFunc(d, f)
			return func() { t.Stop() }
		}
	}
	h.stateFlushStop = after(stateFlushDelay, h.flushState)
}

// flushState persists coalesced non-structural tab state (URL/title) to
// tabs.json outside h.mu. Close calls it synchronously so clean shutdown never
// drops pending tab metadata.
func (h *Hub) flushState() {
	for {
		h.mu.Lock()
		if f := h.stateFlushing; f != nil {
			h.mu.Unlock()
			<-f.done
			h.mu.Lock()
			h.finishStateFlushLocked(f)
			h.mu.Unlock()
			continue
		}
		if h.stateFlushStop != nil {
			h.stateFlushStop()
			h.stateFlushStop = nil
		}
		seq := h.stateDirtySeq
		if seq <= h.stateSavedSeq || h.layout.State == "" {
			h.mu.Unlock()
			return
		}
		for i := range h.state.Tabs {
			t := &h.state.Tabs[i]
			t.Active = h.state.Active[t.WS] == t.ID
		}
		b, err := json.MarshalIndent(h.state, "", "  ")
		if err != nil {
			h.mu.Unlock()
			log.Printf("browser: 编码标签状态失败：%v", err)
			return
		}
		f := &stateFlush{
			done: make(chan struct{}),
			seq:  seq,
			gen:  h.stateCommitGen,
			raw:  b,
		}
		h.stateFlushing = f
		stateDir := h.layout.State
		h.mu.Unlock()

		f.err = tabsKind.WriteRaw(filepath.Join(stateDir, "tabs.json"), f.raw)
		close(f.done)

		h.mu.Lock()
		h.finishStateFlushLocked(f)
		failed := f.err != nil
		moreDirty := h.stateDirtySeq > h.stateSavedSeq
		closed := h.closed
		if !failed && moreDirty && !closed {
			h.scheduleStateFlushLocked()
		}
		h.mu.Unlock()
		if failed {
			log.Printf("browser: 异步保存标签状态失败：%v", f.err)
			return
		}
		if !moreDirty || !closed {
			return
		}
	}
}

// saveLocked persists structural catalog changes to tabs.json synchronously.
// Caller holds h.mu.
func (h *Hub) saveLocked() (err error) {
	if f := h.stateFlushing; f != nil {
		<-f.done
		h.finishStateFlushLocked(f)
	}
	prev := h.saved
	defer func() {
		if err != nil {
			var restored catalog
			if len(prev) == 0 || json.Unmarshal(prev, &restored) != nil {
				restored = newCatalog()
			}
			h.state = restored
			h.stateSavedSeq = h.stateDirtySeq
			if h.stateFlushStop != nil {
				h.stateFlushStop()
				h.stateFlushStop = nil
			}
		}
	}()
	for i := range h.state.Tabs {
		t := &h.state.Tabs[i]
		t.Active = h.state.Active[t.WS] == t.ID
	}
	b, err := json.MarshalIndent(h.state, "", "  ")
	if err != nil {
		return err
	}
	if err = tabsKind.WriteRaw(filepath.Join(h.layout.State, "tabs.json"), b); err != nil {
		return err
	}
	h.saved = b
	h.stateCommitGen++
	h.stateSavedSeq = h.stateDirtySeq
	if h.stateFlushStop != nil {
		h.stateFlushStop()
		h.stateFlushStop = nil
	}
	h.cancelInvalidCallsLocked()
	return nil
}

func (h *Hub) findLocked(id string) *Tab {
	for i := range h.state.Tabs {
		if h.state.Tabs[i].ID == id {
			return &h.state.Tabs[i]
		}
	}
	return nil
}

// Size the snapshot for this workspace alone, avoiding repeated copies of
// large tabs and groups under the hub lock. Only rescan the matching range.
func workspaceRows[T any](rows []T, inWorkspace func(*T) bool) []T {
	first, last, n := len(rows), -1, 0
	for i := range rows {
		if inWorkspace(&rows[i]) {
			first = min(first, i)
			last = i
			n++
		}
	}
	out := make([]T, 0, n)
	for i := first; i <= last; i++ {
		if inWorkspace(&rows[i]) {
			out = append(out, rows[i])
		}
	}
	return out
}

func (h *Hub) tabsForWSLocked(ws string) []Tab {
	out := workspaceRows(h.state.Tabs, func(t *Tab) bool { return t.WS == ws })
	active := h.state.Active[ws]
	for i := range out {
		out[i].Active = out[i].ID == active
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Order < out[j].Order })
	return out
}

func (h *Hub) allocateTabLocked() (string, error) {
	id := fmt.Sprintf("t%d", h.state.Next)
	h.state.Next++
	if err := h.saveLocked(); err != nil {
		return "", err
	}
	return id, nil
}

func (h *Hub) reindexLocked() {
	for i := range h.state.Tabs {
		h.state.Tabs[i].Order = i
	}
}

func (h *Hub) removeTabLocked(id string) bool {
	for i := range h.state.Tabs {
		if h.state.Tabs[i].ID != id {
			continue
		}
		if h.host != nil {
			delete(h.host.seq, id)
			delete(h.host.idle, id)
		}
		ws := h.state.Tabs[i].WS
		group := h.state.Tabs[i].Group
		delete(h.pageSeen, id)
		delete(h.used, id)
		h.state.Tabs = append(h.state.Tabs[:i], h.state.Tabs[i+1:]...)
		h.reindexLocked()
		if h.state.Active[ws] == id {
			delete(h.state.Active, ws)
		}
		for k, v := range h.state.Current {
			if v == id {
				delete(h.state.Current, k)
			}
		}
		if g := h.groupLocked(group); g != nil && g.Current == id {
			g.Current = ""
			for _, t := range h.state.Tabs {
				if t.Group == group {
					g.Current = t.ID
					break
				}
			}
			if g.Session != "" && g.Current != "" {
				h.state.Current[g.Session] = g.Current
			}
		}
		h.state.Revision++
		return true
	}
	return false
}

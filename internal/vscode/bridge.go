package vscode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/events"
	"loom/internal/index"
	"loom/internal/paths"
	"loom/internal/peercred"
	"loom/internal/watch"
)

// Index is the code index the bridge answers symbol requests from;
// *index.Manager satisfies it. Outlines use index.Outline directly.
type Index interface {
	Symbols(ctx context.Context, query string, roots []string, limit int) ([]index.Match, error)
	Definition(ctx context.Context, path string, content []byte, line, column int, roots []string) ([]index.Match, error)
}

type batchIndex interface {
	LookupBatch(ctx context.Context, names []string, roots []string, perNameLimit int) (map[string][]index.Match, error)
}

// Bridge limits.
const (
	maxExtLine       = 32 << 20 // one extension message (definition carries the file)
	maxPageMessage   = 64 << 10 // one page operation; an image goes by POST /api/vscode/image
	maxSelectionText = 64 << 10
	helloTimeout     = 10 * time.Second
	extReplyTimeout  = 15 * time.Second
	indexTimeout     = 10 * time.Second
	symbolLimit      = 100
	pageQueue        = 256
	extConcurrency   = 8
	// lostAfter consecutive unanswered calls make a window lost: saveAll
	// stops waiting for it until the user acts in it again (UD-07). An
	// extension host whose browser tab is gone stays connected (openvscode
	// keeps it for a reconnection grace period) but never finishes a save.
	lostAfter = 2
)

// saveAllTimeout bounds one window's saveAll answer; tests shorten it.
var saveAllTimeout = extReplyTimeout

// terminalIDPattern bounds terminal ids forwarded to the page (the page
// still acts only on a terminal of its own workspace).
var terminalIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// commandPattern bounds the command ids forwarded to the page.
var commandPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,63}$`)

// errNoWindow is the contract's message for a context without a window.
const errNoWindow = "该上下文的 VS Code 还没打开"

// extMsg is any message on the extension socket.
type extMsg struct {
	Appearance    string          `json:"appearance,omitempty"` // editor_status: official theme kind
	Cancel        bool            `json:"cancel,omitempty"`     // cancel that editor_status id
	Image         string          `json:"image,omitempty"`
	Markdown      bool            `json:"markdown,omitempty"`
	ID            json.RawMessage `json:"id,omitempty"`
	Type          string          `json:"type,omitempty"`
	WorkspaceFile string          `json:"workspaceFile,omitempty"`
	Folders       []string        `json:"folders,omitempty"`
	BridgeHash    string          `json:"bridgeHash,omitempty"`
	Path          string          `json:"path,omitempty"`
	StartLine     int             `json:"startLine,omitempty"`
	EndLine       int             `json:"endLine,omitempty"`
	Text          string          `json:"text,omitempty"`
	Language      string          `json:"language,omitempty"`
	Q             string          `json:"q,omitempty"`
	Names         []string        `json:"names,omitempty"`
	Content       string          `json:"content,omitempty"`
	Title         string          `json:"title,omitempty"`
	Line          int             `json:"line,omitempty"`
	Column        int             `json:"column,omitempty"`
	StartChar     int             `json:"startCharacter,omitempty"`
	EndChar       int             `json:"endCharacter,omitempty"`
	SelEndLine    int             `json:"selectionEndLine,omitempty"` // raw 1-based end line (IDE protocol)
	OldContent    string          `json:"oldContent,omitempty"`
	Preview       bool            `json:"preview,omitempty"`
	Method        string          `json:"method,omitempty"` // review or ext request
	Ext           string          `json:"ext,omitempty"`    // ext request id
	Body          json.RawMessage `json:"body,omitempty"`   // review request
	Params        json.RawMessage `json:"params,omitempty"` // ext request
	// review.go: pickAgent / agentText / pickedAgent and the review view.
	RequestID     string          `json:"requestId,omitempty"`
	Purpose       string          `json:"purpose,omitempty"`
	Target        json.RawMessage `json:"target,omitempty"`
	Repo          string          `json:"repo,omitempty"`
	Repos         []string        `json:"repos,omitempty"` // reviewWatch (review_watch.go)
	Kind          string          `json:"kind,omitempty"`
	Mode          string          `json:"mode,omitempty"`
	Base          string          `json:"base,omitempty"`
	Head          string          `json:"head,omitempty"`
	Run           string          `json:"run,omitempty"`
	MR            string          `json:"mr,omitempty"`
	Committed     bool            `json:"committed,omitempty"`
	Filter        string          `json:"filter,omitempty"` // review view: FT71-03 is:untouched
	Note          string          `json:"note,omitempty"`   // review view: the note to reveal once open (FT71-03, FT126-03)
	Result        json.RawMessage `json:"result,omitempty"`
	Error         string          `json:"error,omitempty"`
	PreserveFocus bool            `json:"preserveFocus,omitempty"`
	Version       int             `json:"version,omitempty"`
	Dirty         bool            `json:"dirty,omitempty"`
	HasSelection  bool            `json:"hasSelection,omitempty"`
	Active        bool            `json:"active,omitempty"`
	Unsaved       int             `json:"unsaved,omitempty"`  // saved: file editors still dirty
	Host          string          `json:"host,omitempty"`     // hello: the extension host's own id
	Disk          bool            `json:"disk,omitempty"`     // outline/definition: unchanged file, read it from disk (E-05)
	On            bool            `json:"on,omitempty"`       // conflict: the file is (true) or no longer is in conflict (E-09)
	Terminal      string          `json:"terminal,omitempty"` // showCommand: a terminal id (FT12-01)
	Seq           int             `json:"seq,omitempty"`      // showCommand: its command block
	Agent         bool            `json:"agent,omitempty"`    // openHere: a new Agent rather than a terminal (FT12-03)
	Length        int             `json:"length,omitempty"`   // with disk: the editor's text length in UTF-16 units
}

// pageEvent is a loomd → page message.
type pageEvent struct {
	Type      string       `json:"type"`
	Context   string       `json:"context,omitempty"`
	ID        string       `json:"id,omitempty"`
	Path      string       `json:"path,omitempty"`
	StartLine int          `json:"startLine,omitempty"`
	EndLine   int          `json:"endLine,omitempty"`
	Text      string       `json:"text,omitempty"`
	Language  string       `json:"language,omitempty"`
	Windows   []windowInfo `json:"windows,omitempty"` // only read by tests; sent as windowsEvent
	Error     string       `json:"error,omitempty"`
	// review.go: pickAgent / agentText.
	RequestID    string          `json:"requestId,omitempty"`
	Purpose      string          `json:"purpose,omitempty"`
	Repo         string          `json:"repo,omitempty"`
	RepoAliases  []string        `json:"repoAliases,omitempty"` // pickAgent: other names of Repo (RP-N)
	Target       json.RawMessage `json:"target,omitempty"`
	Version      int             `json:"version,omitempty"`
	Dirty        bool            `json:"dirty,omitempty"`
	HasSelection bool            `json:"hasSelection,omitempty"`
	StartChar    int             `json:"startCharacter,omitempty"`
	EndChar      int             `json:"endCharacter,omitempty"`
	SelEndLine   int             `json:"selectionEndLine,omitempty"`
	Window       string          `json:"window,omitempty"`
	Folders      []string        `json:"folders,omitempty"`
	On           bool            `json:"on,omitempty"`       // conflict (E-09)
	Terminal     string          `json:"terminal,omitempty"` // showCommand (FT12-01)
	Seq          int             `json:"seq,omitempty"`
	Agent        bool            `json:"agent,omitempty"` // openHere (FT12-03)
}

// unsavedEvent is {type:"unsaved", count}: files a save before an Agent got
// the focus could not write (UD-07). Sent on every change and on connect.
type unsavedEvent struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

// serverEvent is {type:"vscodeServer", server}: the running openvscode
// server's identity, on connect and whenever it changes (E-07).
type serverEvent struct {
	Type   string `json:"type"`
	Server string `json:"server"`
}

// windowsEvent is {type:"windows", windows:[…]} (always with the list).
type windowsEvent struct {
	Type    string       `json:"type"`
	Windows []windowInfo `json:"windows"`
}

// windowInfo describes one actual extension connection to the page.
type windowInfo struct {
	Window string `json:"window"`
	// Seq orders connections: a frame reopening a stable scope (E-01) only
	// adopts a connection newer than the `since` its URL reply carried, so
	// an earlier connection of that scope that openvscode keeps alive for
	// its reconnection grace time is never mistaken for the new iframe.
	Seq uint64 `json:"seq"`
	// Host is the extension host's id; a page pins the host it adopted, so
	// after a loomd restart (every connection gets a new seq) it still
	// tells its own iframe from an orphan of the same scope.
	Host          string   `json:"host,omitempty"`
	Context       string   `json:"context"`
	WorkspaceFile string   `json:"workspaceFile"`
	Folders       []string `json:"folders"`
}

// pageMsg is a page → loomd message.
type pageMsg struct {
	Markdown bool   `json:"markdown,omitempty"`
	Terminal string `json:"terminal,omitempty"`

	Type    string   `json:"type"`
	Context string   `json:"context"`
	Window  string   `json:"window,omitempty"`  // exact server-owned connection id
	Folders []string `json:"folders,omitempty"` // expected native folders for that connection
	Path    string   `json:"path"`
	Line    int      `json:"line,omitempty"`
	Column  int      `json:"column,omitempty"`
	Preview bool     `json:"preview,omitempty"`
	// review.go: review / pickedAgent / agentTextResult.
	Repo      string          `json:"repo,omitempty"`
	Kind      string          `json:"kind,omitempty"`
	Mode      string          `json:"mode,omitempty"`
	Base      string          `json:"base,omitempty"`
	Head      string          `json:"head,omitempty"`
	Run       string          `json:"run,omitempty"`
	MR        string          `json:"mr,omitempty"`
	Committed bool            `json:"committed,omitempty"`
	Title     string          `json:"title,omitempty"`
	Filter    string          `json:"filter,omitempty"`
	Note      string          `json:"note,omitempty"`
	RequestID string          `json:"requestId,omitempty"`
	Target    json.RawMessage `json:"target,omitempty"`
	OK        bool            `json:"ok,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// extWindow is one connected loom-bridge (one VS Code window).
type extWindow struct {
	id   string // server-owned connection identity; never supplied by a page
	seq  uint64 // h.windowSeq at registration (id is "window-<seq>")
	conn net.Conn
	wmu  sync.Mutex // serialises writes

	// Guarded by hub.mu.
	hello         bool
	host          string
	workspaceFile string
	folders       []string
	key           string
	active        time.Time
	nextID        int
	pending       map[int]chan extMsg
	misses        int        // consecutive calls that timed out; lostAfter makes the window lost
	unsaved       int        // dirty file editors left by its last saveAll
	reviewSub     *watch.Sub // the review view's refresh subscription (review_watch.go)
}

func (w *extWindow) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err = w.conn.Write(append(b, '\n'))
	return err
}

// pageConn is one page's "bridge" subscription on the window socket.
type pageConn struct {
	ws   string
	sink events.Sink
}

// push queues an event; a page that cannot keep up has its subscription ended
// (the mux tells it to subscribe again for a fresh window list).
func (p *pageConn) push(ev any) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	p.sink.Send(b)
}

// hub connects extension windows and pages.
type hub struct {
	m *Manager

	ln   net.Listener
	lock *os.File
	uid  int
	wg   sync.WaitGroup

	mu        sync.Mutex
	closed    bool
	windows   map[*extWindow]struct{}
	pages     map[*pageConn]struct{}
	windowSeq uint64
	done      chan struct{} // closed by close()
}

// listenBridge serves the extension socket: directory 0700, socket 0600,
// one listener per state directory (flock), same-uid peers only.
func (h *hub) listen(socket string) error {
	if err := paths.PrivateSocketDir(filepath.Dir(socket)); err != nil {
		return err
	}
	lock, err := os.OpenFile(socket+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return errors.New("另一个 Argo 正在提供 VS Code 桥接 socket")
	}
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		lock.Close()
		return err
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		lock.Close()
		return err
	}
	if err := os.Chmod(socket, 0600); err != nil {
		ln.Close()
		lock.Close()
		return err
	}
	h.ln, h.lock, h.uid = ln, lock, os.Getuid()
	h.wg.Add(1)
	go h.accept()
	if h.m.opts.NoteEvents != nil {
		events, stop := h.m.opts.NoteEvents()
		h.wg.Add(1)
		go h.pushNotes(events, stop)
	}
	return nil
}

func (h *hub) accept() {
	defer h.wg.Done()
	for {
		conn, err := h.ln.Accept()
		if err != nil {
			h.mu.Lock()
			closed := h.closed
			h.mu.Unlock()
			if closed {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			log.Printf("vscode bridge: accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		uc, ok := conn.(*net.UnixConn)
		if !ok {
			conn.Close()
			continue
		}
		if err := checkPeer(uc, h.uid); err != nil {
			log.Printf("vscode bridge: refused a client: %v", err)
			conn.Close()
			continue
		}
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.serveExt(uc)
		}()
	}
}

// checkPeer requires the connecting process to be the same user. The
// platform implementation is shared by every local control surface.
func checkPeer(conn *net.UnixConn, uid int) error {
	if err := peercred.Check(conn, uid); err != nil {
		return fmt.Errorf("vscode: %w", err)
	}
	return nil
}

func (h *hub) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.done)
	for w := range h.windows {
		w.conn.Close()
	}
	for p := range h.pages {
		p.sink.End(events.CodeEnded, "VS Code 桥接已停止")
	}
	h.mu.Unlock()
	if h.ln != nil {
		h.ln.Close()
	}
	h.wg.Wait()
	if h.ln != nil {
		os.Remove(h.m.layout.BridgeSocket)
	}
	if h.lock != nil {
		h.lock.Close()
	}
}

// windowKey identifies a window: its workspace file, or its single folder.
func windowKey(workspaceFile string, folders []string) string {
	if workspaceFile != "" {
		return fileKey(workspaceFile)
	}
	if len(folders) == 1 {
		return folderKey(folders[0])
	}
	return ""
}

func (h *hub) serveExt(conn *net.UnixConn) {
	w := &extWindow{conn: conn, pending: map[int]chan extMsg{}}
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64<<10), maxExtLine)
	conn.SetReadDeadline(time.Now().Add(helloTimeout))
	sem := make(chan struct{}, extConcurrency)
	registered := false
	versionChecked := false
	defer func() {
		if registered {
			h.removeWindow(w)
		}
	}()
	for sc.Scan() {
		var msg extMsg
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			return
		}
		if !registered {
			if msg.Type != "hello" {
				return
			}
			conn.SetReadDeadline(time.Time{})
			registered = true
			h.addWindow(w)
		}
		if msg.Type != "" {
			// Anything the window sends on its own comes from the user acting
			// in it, so it is reachable again. Replies do not count: some
			// requests are answered by the extension host alone.
			h.mu.Lock()
			w.misses = 0
			h.mu.Unlock()
		}
		switch msg.Type {
		case "hello":
			h.helloWindow(w, msg.WorkspaceFile, msg.Folders, msg.Host)
			if !versionChecked {
				versionChecked = true
				h.m.upgrade.hello(w, msg.BridgeHash)
			}
		case "send", "selection":
			h.fromWindow(w, msg)
		case "code_context":
			h.codeContext(w, msg)
		case "selection_clear":
			h.selectionCleared(w, msg)
		case "showCommand": // FT12-01: go to the command block an error came from
			if terminalIDPattern.MatchString(msg.Terminal) && msg.Seq > 0 {
				h.toPagesOf(w, pageEvent{Type: "showCommand", Terminal: msg.Terminal, Seq: msg.Seq})
			}
		case "openHere": // FT12-03: a terminal or Agent in this directory (toPagesOf keeps it inside the roots)
			h.toPagesOf(w, pageEvent{Type: "openHere", Path: filepath.Clean(msg.Path), Agent: msg.Agent})
		case "conflict": // E-09: disk changed under unsaved edits (toPagesOf keeps it inside the roots)
			h.toPagesOf(w, pageEvent{Type: "conflict", Path: filepath.Clean(msg.Path), On: msg.On})
		case "saved":
			h.saved(w, msg.Path)
			h.savedUnsaved(w, msg.Unsaved)
		case "command":
			if commandPattern.MatchString(msg.ID2()) {
				h.toPagesOf(w, pageEvent{Type: "command", ID: msg.ID2()})
			}
		case "symbols", "symbolsBatch", "definition", "outline":
			if len(msg.ID) == 0 {
				continue
			}
			sem <- struct{}{}
			h.wg.Add(1)
			go func(msg extMsg) {
				defer h.wg.Done()
				defer func() { <-sem }()
				result, err := h.indexRequest(w, msg)
				reply := map[string]any{"id": msg.ID}
				if err != nil {
					reply["error"] = err.Error()
				} else {
					reply["result"] = result
				}
				w.send(reply)
			}(msg)
		case "review":
			if len(msg.ID) == 0 {
				continue
			}
			sem <- struct{}{}
			h.wg.Add(1)
			go func(msg extMsg) {
				defer h.wg.Done()
				defer func() { <-sem }()
				result, err := h.reviewRequest(w, msg)
				reply := map[string]any{"id": msg.ID}
				if err != nil {
					reply["error"] = err.Error()
				} else {
					reply["result"] = result
				}
				w.send(reply)
			}(msg)
		case "ext":
			if len(msg.ID) == 0 {
				continue
			}
			sem <- struct{}{}
			h.wg.Add(1)
			go func(msg extMsg) {
				defer h.wg.Done()
				defer func() { <-sem }()
				reply := map[string]any{"id": msg.ID}
				if result, err := h.extRequest(w, msg); err != nil {
					reply["error"] = err.Error()
				} else {
					reply["result"] = result
				}
				w.send(reply)
			}(msg)
		case "pickAgent", "agentText":
			h.fromWindowReview(w, msg)
		case "reviewWatch":
			h.reviewWatch(w, msg.Repos)
		case "":
			h.reply(w, msg)
		}
	}
}

// ID2 returns the command id of a {type:"command", id} message, whose id
// is a string rather than a request number.
func (m extMsg) ID2() string {
	var s string
	if json.Unmarshal(m.ID, &s) != nil {
		return ""
	}
	return s
}

func (h *hub) addWindow(w *extWindow) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.windows == nil {
		h.windows = map[*extWindow]struct{}{}
	}
	h.windowSeq++
	w.seq = h.windowSeq
	w.id = fmt.Sprintf("window-%d", h.windowSeq)
	h.windows[w] = struct{}{}
}

func (h *hub) helloWindow(w *extWindow, workspaceFile string, folders []string, host string) {
	if !framePattern.MatchString(host) {
		host = ""
	}
	clean := make([]string, 0, len(folders))
	for _, f := range folders {
		if filepath.IsAbs(f) {
			clean = append(clean, filepath.Clean(f))
		}
	}
	if workspaceFile != "" && filepath.IsAbs(workspaceFile) {
		workspaceFile = filepath.Clean(workspaceFile)
	} else {
		workspaceFile = ""
	}
	h.mu.Lock()
	oldKey := w.key
	w.hello, w.workspaceFile, w.folders, w.host = true, workspaceFile, clean, host
	w.key = windowKey(workspaceFile, clean)
	w.active = time.Now()
	h.mu.Unlock()
	h.pushWindowsFor(oldKey, w.key)
	if workspaceFile != "" && filepath.Dir(workspaceFile) == filepath.Clean(h.m.layout.Workspaces) {
		touchWorkspace(workspaceFile) // a window still open keeps its file (pruneWorkspaces)
	}
	// Start indexing the window's roots now, so Ctrl+T has results
	// by the time it is used (*index.Manager.Ensure never blocks).
	if e, ok := h.m.opts.Index.(interface{ Ensure(root string) error }); ok {
		for _, root := range h.allowedRoots(w) {
			if err := e.Ensure(root); err != nil {
				log.Printf("vscode bridge: index %s: %v", root, err)
			}
		}
	}
}

func (h *hub) removeWindow(w *extWindow) {
	h.mu.Lock()
	delete(h.windows, w)
	key := w.key
	pend := w.pending
	w.pending = map[int]chan extMsg{}
	unsaved := w.unsaved > 0
	h.mu.Unlock()
	h.closeReviewWatch(w)
	for _, ch := range pend {
		close(ch)
	}
	h.pushWindowsFor(key)
	if unsaved {
		h.pushUnsavedFor(key)
	}
}

// pushWindowsFor sends the window list to the pages of every workspace
// bound to one of keys.
func (h *hub) pushWindowsFor(keys ...string) {
	seen := map[string]bool{}
	for _, k := range keys {
		if k == "" {
			continue
		}
		for _, b := range h.m.reg.lookup(k) {
			if !seen[b.WS] {
				seen[b.WS] = true
				h.bindingsChanged(b.WS)
			}
		}
	}
}

// windowsOfLocked lists every actual connection bound to workspace ws. Callers
// identify their own private workspaceFile scope; never collapse two windows
// of the same context into one (same-folder clients must coexist). h.mu is
// held (the registry's lock nests inside it).
func (h *hub) windowsOfLocked(ws string) []windowInfo {
	out := []windowInfo{}
	for w := range h.windows {
		if !w.hello || w.key == "" {
			continue
		}
		for _, b := range h.m.reg.lookup(w.key) {
			if b.WS != ws {
				continue
			}
			folders := w.folders
			if folders == nil {
				folders = []string{}
			}
			out = append(out, windowInfo{Window: w.id, Seq: w.seq, Host: w.host, Context: b.Context, WorkspaceFile: w.workspaceFile, Folders: folders})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Context != out[j].Context {
			return out[i].Context < out[j].Context
		}
		return out[i].Window < out[j].Window
	})
	return out
}

// bindingsChanged pushes the window list of ws to its pages. The list is read
// and queued under h.mu, as Open queues its snapshot: lists reach a page in
// the order they were read, so an older one never lands after a newer one.
func (h *hub) bindingsChanged(ws string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ev := windowsEvent{Type: "windows", Windows: h.windowsOfLocked(ws)}
	for p := range h.pages {
		if p.ws == ws {
			p.push(ev)
		}
	}
}

// toAllPages sends an event to every page of every workspace.
func (h *hub) toAllPages(ev any) {
	h.mu.Lock()
	pages := make([]*pageConn, 0, len(h.pages))
	for p := range h.pages {
		pages = append(pages, p)
	}
	h.mu.Unlock()
	for _, p := range pages {
		p.push(ev)
	}
}

func (h *hub) pagesOf(ws string) []*pageConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*pageConn
	for p := range h.pages {
		if p.ws == ws {
			out = append(out, p)
		}
	}
	return out
}

// toPagesOf delivers an event from window w to the pages of every
// (ws, context) the window is bound to and returns how many it reached.
func (h *hub) toPagesOf(w *extWindow, ev pageEvent) int {
	n, _, _ := h.deliverWindowEvent(w, ev, false)
	return n
}

func (h *hub) deliverWindowEvent(w *extWindow, ev pageEvent, requireWindowFolder bool) (delivered int, inWindow bool, bindings []binding) {
	h.mu.Lock()
	key := w.key
	window, folders := w.id, append([]string(nil), w.folders...)
	if !requireWindowFolder {
		w.active = time.Now()
	}
	h.mu.Unlock()
	if key == "" {
		return 0, false, nil
	}
	bindings = h.m.reg.lookup(key)
	needsPathCheck := ev.Path != "" && (ev.Type == "code_context" || ev.Type == "selection" || ev.Type == "send" || ev.Type == "conflict" || ev.Type == "openHere")
	var (
		realPath  string
		wsRoots   map[string][]Root
		wsRootErr map[string]bool
		evalCache map[string]string
	)
	if needsPathCheck || requireWindowFolder {
		if ev.Path == "" || !filepath.IsAbs(ev.Path) {
			return 0, false, bindings
		}
		var err error
		realPath, err = resolveExisting(filepath.Clean(ev.Path))
		if err != nil {
			return 0, false, bindings
		}
		wsRoots = make(map[string][]Root, len(bindings))
		wsRootErr = make(map[string]bool, len(bindings))
		evalCache = make(map[string]string, len(bindings)*2)
		var allowed map[string]bool
		if requireWindowFolder {
			allowed = make(map[string]bool, len(bindings)*2)
		}
		for _, b := range bindings {
			if _, seen := wsRoots[b.WS]; seen || wsRootErr[b.WS] {
				continue
			}
			roots, err := h.m.opts.Roots(b.WS)
			if err != nil {
				wsRootErr[b.WS] = true
				continue
			}
			wsRoots[b.WS] = roots
			if requireWindowFolder {
				for _, r := range roots {
					allowed[filepath.Clean(r.Path)] = true
				}
			}
		}
		if requireWindowFolder {
			matched := false
			for _, f := range folders {
				if !allowed[f] {
					continue
				}
				if root := resolveRootCached(f, evalCache); root != "" && within(realPath, root) {
					matched = true
					break
				}
			}
			if !matched {
				return 0, false, bindings
			}
			inWindow = true
			h.mu.Lock()
			w.active = time.Now()
			h.mu.Unlock()
		}
	}
	correlate := false
	switch ev.Type {
	case "code_context", "selection", "send", "agentText", "pickAgent", "command", "conflict", "showCommand", "openHere":
		correlate = true
	}
	for _, b := range bindings {
		if needsPathCheck {
			if wsRootErr[b.WS] || !insideResolvedRoots(realPath, wsRoots[b.WS], evalCache) {
				continue
			}
		}
		pages := h.pagesOf(b.WS)
		if len(pages) == 0 {
			continue
		}
		e := ev
		e.Context = b.Context
		// Every event the page correlates with an actual connection carries
		// that connection's server-owned id and folders. Commands are native
		// user actions; agentText/pickAgent answer Ask Agent / Let Agent Change.
		if correlate {
			e.Window, e.Folders = window, folders
		}
		data, err := json.Marshal(e)
		if err != nil {
			continue
		}
		for _, p := range pages {
			p.sink.Send(data)
			delivered++
		}
	}
	return delivered, inWindow, bindings
}

func (h *hub) fromWindow(w *extWindow, msg extMsg) {
	if msg.Text != "" || msg.Type == "selection" {
		if msg.Text == "" || len(msg.Text) > maxSelectionText || msg.StartLine < 1 || msg.EndLine < msg.StartLine {
			return
		}
	}
	if !filepath.IsAbs(msg.Path) {
		return
	}
	ev := pageEvent{Type: msg.Type, Path: filepath.Clean(msg.Path), Language: msg.Language,
		Version: msg.Version, Dirty: msg.Dirty, HasSelection: msg.HasSelection,
		StartChar: msg.StartChar, EndChar: msg.EndChar, SelEndLine: msg.SelEndLine}
	if msg.Text != "" || msg.Type == "selection" {
		ev.StartLine, ev.EndLine, ev.Text = msg.StartLine, msg.EndLine, msg.Text
	}
	_, inWindow, bindings := h.deliverWindowEvent(w, ev, true)
	if !inWindow {
		return
	}
	if msg.Type == "selection" && h.m.opts.OnSelection != nil {
		end := msg.SelEndLine
		if end < msg.EndLine {
			end = msg.EndLine
		}
		workspaces := make([]string, 0, len(bindings))
		for _, b := range bindings {
			workspaces = append(workspaces, b.WS)
		}
		h.m.opts.OnSelection(Selection{
			Workspaces: workspaces, Path: ev.Path,
			StartLine: msg.StartLine, EndLine: end, StartChar: msg.StartChar, EndChar: msg.EndChar,
			Text: msg.Text,
		})
	}
}

// selectionCleared tells the IDE sessions that the window's selection is
// empty again (Claude Code would otherwise keep sending the old one). Pages
// keep their last selection (v1.5 「复制即引用」).
func (h *hub) selectionCleared(w *extWindow, msg extMsg) {
	if h.m.opts.OnSelection == nil || !h.pathInWindow(w, msg.Path) {
		return
	}
	line := msg.Line
	if line < 1 {
		line = 1
	}
	h.m.opts.OnSelection(Selection{
		Workspaces: h.workspacesOf(w), Path: filepath.Clean(msg.Path),
		StartLine: line, EndLine: line, StartChar: msg.Column, EndChar: msg.Column,
	})
}

// workspacesOf lists the workspaces window w is bound to.
func (h *hub) workspacesOf(w *extWindow) []string {
	h.mu.Lock()
	key := w.key
	h.mu.Unlock()
	if key == "" {
		return nil
	}
	var out []string
	for _, b := range h.m.reg.lookup(key) {
		out = append(out, b.WS)
	}
	return out
}

// allowedRoots are the window's folders that are roots of a workspace the
// window is bound to. Index requests only ever see these.
func (h *hub) allowedRoots(w *extWindow) []string {
	h.mu.Lock()
	key, folders := w.key, append([]string(nil), w.folders...)
	h.mu.Unlock()
	if key == "" {
		return nil
	}
	allowed := map[string]bool{}
	for _, b := range h.m.reg.lookup(key) {
		roots, err := h.m.opts.Roots(b.WS)
		if err != nil {
			continue
		}
		for _, r := range roots {
			allowed[filepath.Clean(r.Path)] = true
		}
	}
	var out []string
	for _, f := range folders {
		if allowed[f] {
			out = append(out, f)
		}
	}
	return out
}

// staleDocument answers an outline/definition whose disk copy no longer
// matches the editor: the extension sends the text instead (E-05).
type staleDocument struct {
	Stale bool `json:"stale"`
}

// documentContent is the text an outline/definition request is about: the
// message's content, or, for an unchanged file (E-05), the file itself,
// read only inside the window's own roots and only when its length equals
// the editor's. nil, nil means the editor must send the text instead: the
// disk copy differs, or it is not a file loomd reads for this window.
func (h *hub) documentContent(w *extWindow, msg extMsg) ([]byte, error) {
	if !msg.Disk {
		return []byte(msg.Content), nil
	}
	var roots []Root
	for _, r := range h.allowedRoots(w) {
		roots = append(roots, Root{Path: r})
	}
	if !insideRoots(msg.Path, roots) {
		return nil, nil // not ours to read (a file outside the window's roots): the editor sends its text
	}
	f, err := os.OpenFile(filepath.Clean(msg.Path), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil // gone or unreadable now: let the editor send its text
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > maxExtLine {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, maxExtLine+1))
	if err != nil || len(b) > maxExtLine {
		return nil, nil
	}
	b = bytes.TrimPrefix(b, []byte("\ufeff")) // VS Code does not count a UTF-8 BOM
	if utf16Len(b) != msg.Length {
		return nil, nil
	}
	return b, nil
}

// utf16Len counts b the way the editor measures text: UTF-16 code units,
// one for each byte that is not valid UTF-8.
func utf16Len(b []byte) int {
	n := 0
	for _, r := range string(b) {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func (h *hub) indexRequest(w *extWindow, msg extMsg) (any, error) {
	content, err := h.documentContent(w, msg)
	if err != nil {
		return nil, err
	}
	if content == nil {
		return staleDocument{Stale: true}, nil
	}
	if msg.Type == "outline" {
		if !filepath.IsAbs(msg.Path) {
			return nil, errors.New("缺少绝对路径")
		}
		syms := index.Outline(filepath.Clean(msg.Path), content)
		if syms == nil {
			syms = []index.Symbol{}
		}
		return syms, nil
	}
	if h.m.opts.Index == nil {
		return nil, errors.New("代码索引不可用")
	}
	roots := h.allowedRoots(w)
	if len(roots) == 0 {
		return nil, errors.New("该窗口不属于 Argo 工作区")
	}
	ctx, cancel := context.WithTimeout(context.Background(), indexTimeout)
	defer cancel()
	var res []index.Match
	switch msg.Type {
	case "symbolsBatch":
		names := msg.Names
		if len(names) > 256 {
			names = names[:256]
		}
		if bi, ok := h.m.opts.Index.(batchIndex); ok {
			return bi.LookupBatch(ctx, names, roots, symbolLimit)
		}
		out := make(map[string][]index.Match, len(names))
		for _, n := range names {
			q := strings.TrimSpace(n)
			if q == "" || len(q) > 256 {
				continue
			}
			if _, seen := out[q]; seen {
				continue
			}
			m, serr := h.m.opts.Index.Symbols(ctx, q, roots, symbolLimit)
			if serr != nil {
				return nil, serr
			}
			if m == nil {
				m = []index.Match{}
			}
			out[q] = m
		}
		return out, nil
	case "symbols":
		q := strings.TrimSpace(msg.Q)
		if q == "" || len(q) > 256 {
			return []index.Match{}, nil
		}
		res, err = h.m.opts.Index.Symbols(ctx, q, roots, symbolLimit)
	case "definition":
		if !filepath.IsAbs(msg.Path) || msg.Line < 1 || msg.Column < 1 {
			return nil, errors.New("definition 需要绝对路径和从 1 开始的行列")
		}
		res, err = h.m.opts.Index.Definition(ctx, filepath.Clean(msg.Path), content, msg.Line, msg.Column, roots)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		res = []index.Match{}
	}
	return res, nil
}

// reply routes an answer to a request loomd sent to the window.
func (h *hub) reply(w *extWindow, msg extMsg) {
	var id int
	if json.Unmarshal(msg.ID, &id) != nil {
		return
	}
	h.mu.Lock()
	ch := w.pending[id]
	delete(w.pending, id)
	h.mu.Unlock()
	if ch != nil {
		ch <- msg
		close(ch)
	}
}

// connectionSeq is the sequence of the newest connection so far.
func (h *hub) connectionSeq() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.windowSeq
}

// windowFor returns the most recently active window bound to (ws, context).
func (h *hub) windowFor(ws, context string) *extWindow {
	h.mu.Lock()
	defer h.mu.Unlock()
	var best *extWindow
	for w := range h.windows {
		if !w.hello || w.key == "" {
			continue
		}
		for _, b := range h.m.reg.lookup(w.key) {
			if b.WS == ws && b.Context == context && (best == nil || w.active.After(best.active)) {
				best = w
			}
		}
	}
	return best
}

// call sends a request to a window and waits for its answer.
func (h *hub) call(w *extWindow, msg extMsg) (extMsg, error) {
	return h.callTimeout(w, msg, extReplyTimeout)
}

func (h *hub) callTimeout(w *extWindow, msg extMsg, timeout time.Duration) (extMsg, error) {
	return h.callTimeoutContext(context.Background(), w, msg, timeout)
}

func (h *hub) callTimeoutContext(ctx context.Context, w *extWindow, msg extMsg, timeout time.Duration) (extMsg, error) {
	if err := ctx.Err(); err != nil {
		return extMsg{}, err
	}
	ch := make(chan extMsg, 1)
	h.mu.Lock()
	w.nextID++
	id := w.nextID
	w.pending[id] = ch
	h.mu.Unlock()
	msg.ID = json.RawMessage(fmt.Sprint(id))
	cancelWait := false
	defer func() {
		h.mu.Lock()
		delete(w.pending, id)
		h.mu.Unlock()
		if cancelWait && msg.Type == "editor_status" && msg.Appearance != "" {
			if err := w.send(extMsg{Type: "editor_status", ID: msg.ID, Cancel: true}); err != nil {
				w.conn.Close()
			}
		}
	}()
	if err := w.send(msg); err != nil {
		// The connection is gone, or a timed-out write left half a line on
		// it. Closing ends serveExt, which removes the window everywhere.
		w.conn.Close()
		return extMsg{}, errors.New(errNoWindow)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r, ok := <-ch:
		if !ok {
			return extMsg{}, errors.New(errNoWindow)
		}
		return r, nil
	case <-ctx.Done():
		cancelWait = true
		return extMsg{}, ctx.Err()
	case <-timer.C:
		cancelWait = true
		h.mu.Lock()
		w.misses++
		h.mu.Unlock()
		return extMsg{}, errors.New("VS Code 没有响应")
	}
}

// Open subscribes a page to the windows and events of workspace req.WS
// (events.Source). Its snapshot is the window list the page's own socket used
// to start with; it is queued under h.mu together with the registration, so
// every live event that can see the page comes after it.
func (h *hub) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	ws := req.WS
	if _, status, err := h.m.workspaceRoots(ws); err != nil {
		code := events.CodeInternal
		switch status {
		case http.StatusBadRequest:
			code = events.CodeInvalid
		case http.StatusNotFound:
			code = events.CodeNotFound
		}
		return nil, &events.Error{Code: code, Msg: err.Error()}
	}
	p := &pageConn{ws: ws, sink: sink}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, events.Errorf(events.CodeUnavailable, "VS Code 桥接已停止")
	}
	if h.pages == nil {
		h.pages = map[*pageConn]struct{}{}
	}
	h.pages[p] = struct{}{}
	p.push(windowsEvent{Type: "windows", Windows: h.windowsOfLocked(ws)})
	p.push(unsavedEvent{Type: "unsaved", Count: h.unsavedOfLocked(ws)})
	if id := h.m.knownServer(); id != "" { // srvMu is a leaf lock
		p.push(serverEvent{Type: "vscodeServer", Server: id})
	}
	h.mu.Unlock()
	return pageSub{h: h, p: p}, nil
}

type pageSub struct {
	h *hub
	p *pageConn
}

func (s pageSub) Close() {
	s.h.mu.Lock()
	delete(s.h.pages, s.p)
	s.h.mu.Unlock()
}

// Inbound handles one page → bridge message. Each runs on its own goroutine:
// it may wait for the editor.
func (s pageSub) Inbound(data json.RawMessage) {
	var msg pageMsg
	if err := json.Unmarshal(data, &msg); err != nil {
		s.p.push(pageEvent{Type: "error", Error: "消息不是合法的 JSON"})
		return
	}
	go s.h.fromPage(s.p, msg)
}

func (h *hub) fromPage(p *pageConn, msg pageMsg) {
	fail := func(text string) {
		// Echo the original request's exact connection so a delayed failure
		// from an older frame cannot consume a newer same-context request.
		p.push(pageEvent{Type: "error", Context: msg.Context, Path: msg.Path,
			Window: msg.Window, Folders: append([]string(nil), msg.Folders...), Error: text})
	}
	switch msg.Type {
	case "open", "diff", "reveal", "compareSaved":
	case "changed": // v1.10 loomd ui changed: the repo's uncommitted changes in one view
		msg.Path = msg.Repo
	case "saveAll":
		h.saveAll(p.ws)
		return
	case "reviewExit":
		// Return from the review view to ordinary native editing. The
		// extension owns the tab/editor decision; the page only asks for it.
		// Correlate success/failure with this exact exit request so a delayed
		// answer cannot clear a newer review state on the page.
		reply := func(text string) {
			ev := pageEvent{Type: "reviewExit", Context: msg.Context, RequestID: msg.RequestID}
			if text != "" {
				ev.Error = text
			}
			p.push(ev)
		}
		if !validRequestID(msg.RequestID) {
			reply("reviewExit 消息不合法")
			return
		}
		win, err := h.exactWindow(p.ws, msg.Context, msg.Window, msg.Folders)
		if err != nil {
			reply(err.Error())
			return
		}
		res, err := h.call(win, extMsg{Type: "reviewExit"})
		if err == nil && !h.sameConnection(p.ws, msg.Context, msg.Window, win) {
			err = errors.New("编辑器连接已变化，请重新选择")
		}
		if err != nil {
			reply(err.Error())
			return
		}
		if res.Error != "" {
			reply(res.Error)
			return
		}
		reply("")
		return
	case "review", "pickedAgent", "agentTextResult":
		h.fromPageReview(p, msg, fail)
		return
	default:
		fail("未知消息类型")
		return
	}
	roots, _, err := h.m.workspaceRoots(p.ws)
	if err != nil {
		fail(err.Error())
		return
	}
	path := filepath.Clean(msg.Path)
	if !insideRoots(msg.Path, roots) {
		// A terminal-scoped image (v1.25): open the checked canonical path,
		// so a symlink retargeted after the check cannot redirect VS Code.
		real, err := "", errors.New("not an image")
		if msg.Type == "open" && h.m.opts.ImagePath != nil {
			real, err = h.m.opts.ImagePath(p.ws, msg.Terminal, msg.Path)
		}
		if err != nil {
			fail("路径不在工作区根目录内")
			return
		}
		path = real
	}
	win, err := h.exactWindow(p.ws, msg.Context, msg.Window, msg.Folders)
	if err != nil {
		fail(err.Error())
		return
	}
	req := extMsg{Type: msg.Type, Path: path, Preview: msg.Preview, Markdown: msg.Markdown}
	if msg.Type == "open" && msg.Line > 0 {
		req.Line, req.Column = msg.Line, max(msg.Column, 1)
	}
	res, err := h.call(win, req)
	if err == nil && !h.sameConnection(p.ws, msg.Context, msg.Window, win) {
		err = errors.New("编辑器连接已变化，请重新选择")
	}
	if err != nil {
		fail(err.Error())
		return
	}
	if res.Error != "" {
		fail(res.Error)
	}
}

// saveAll asks every reachable VS Code window bound to workspace ws to save
// its dirty editors (docs/api.md v1.17: before an agent terminal gets the
// focus, so the agent reads what the user sees). The page does not wait.
// Each answer updates the workspace's count of files the save could not
// write, which the page shows on its Agent panes (UD-07). A lost window
// (lostAfter unanswered calls in a row) is skipped and does not count.
func (h *hub) saveAll(ws string) {
	h.mu.Lock()
	var wins []*extWindow
	for w := range h.windows {
		if !w.hello || w.key == "" || w.misses >= lostAfter {
			continue
		}
		for _, b := range h.m.reg.lookup(w.key) {
			if b.WS == ws {
				wins = append(wins, w)
				break
			}
		}
	}
	h.mu.Unlock()
	for _, w := range wins {
		go func(w *extWindow) {
			res, err := h.callTimeout(w, extMsg{Type: "saveAll"}, saveAllTimeout)
			if err != nil || res.Error != "" {
				log.Printf("vscode saveAll %s: %v %s", w.id, err, res.Error)
				if err != nil {
					// A timeout may have made the window lost; its count no
					// longer applies.
					h.pushUnsavedFor(h.keyOf(w))
				}
				return
			}
			var r struct {
				Unsaved int `json:"unsaved"`
			}
			json.Unmarshal(res.Result, &r) // an older loom-bridge answers {ok:true}: 0
			h.mu.Lock()
			w.misses = 0
			w.unsaved = max(r.Unsaved, 0)
			key := w.key
			h.mu.Unlock()
			h.pushUnsavedFor(key)
		}(w)
	}
}

// savedUnsaved lowers a window's failed-save count when the user saves in
// it: the extension reports how many file editors are still dirty. It never
// raises the count; only a save before an Agent focus reports failures.
func (h *hub) savedUnsaved(w *extWindow, n int) {
	h.mu.Lock()
	changed := w.unsaved > 0 && n < w.unsaved
	if changed {
		w.unsaved = max(n, 0)
	}
	key := w.key
	h.mu.Unlock()
	if changed {
		h.pushUnsavedFor(key)
	}
}

func (h *hub) keyOf(w *extWindow) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return w.key
}

// unsavedOfLocked sums the failed-save counts of the reachable windows bound
// to ws. h.mu is held (the registry's lock nests inside it).
func (h *hub) unsavedOfLocked(ws string) int {
	n := 0
	for w := range h.windows {
		if !w.hello || w.key == "" || w.unsaved <= 0 || w.misses >= lostAfter {
			continue
		}
		for _, b := range h.m.reg.lookup(w.key) {
			if b.WS == ws {
				n += w.unsaved
				break
			}
		}
	}
	return n
}

// unsavedChanged pushes the failed-save count of ws to its pages. Count and
// push happen under h.mu, like bindingsChanged: a page's snapshot (Open) and
// two racing changes then reach the page in the order they were counted.
func (h *hub) unsavedChanged(ws string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ev := unsavedEvent{Type: "unsaved", Count: h.unsavedOfLocked(ws)}
	for p := range h.pages {
		if p.ws == ws {
			p.push(ev)
		}
	}
}

// pushUnsavedFor sends the failed-save count to the pages of every
// workspace bound to key.
func (h *hub) pushUnsavedFor(key string) {
	if key == "" {
		return
	}
	seen := map[string]bool{}
	for _, b := range h.m.reg.lookup(key) {
		if seen[b.WS] {
			continue
		}
		seen[b.WS] = true
		h.unsavedChanged(b.WS)
	}
}

func resolveRootCached(path string, evalCache map[string]string) string {
	if path == "" {
		return ""
	}
	clean := filepath.Clean(path)
	if resolved, ok := evalCache[clean]; ok {
		return resolved
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		resolved = ""
	}
	evalCache[clean] = resolved
	return resolved
}

// insideResolvedRoots reports whether already-resolved path real is inside one
// of roots, memoizing EvalSymlinks per cleaned root path in evalCache.
func insideResolvedRoots(real string, roots []Root, evalCache map[string]string) bool {
	for _, r := range roots {
		root := resolveRootCached(r.Path, evalCache)
		if root == "" {
			continue
		}
		if within(real, root) {
			return true
		}
	}
	return false
}

// insideRoots reports whether p, with symlinks resolved, is inside one of
// the roots. A path that does not exist yet (e.g. a deleted file shown in
// a diff) is resolved through its nearest existing parent.
func insideRoots(p string, roots []Root) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	real, err := resolveExisting(filepath.Clean(p))
	if err != nil {
		return false
	}
	for _, r := range roots {
		root, err := filepath.EvalSymlinks(r.Path)
		if err != nil {
			continue
		}
		if within(real, root) {
			return true
		}
	}
	return false
}

// resolveExisting evaluates symlinks of the longest existing prefix of p
// and appends the rest.
func resolveExisting(p string) (string, error) {
	rest := ""
	cur := p
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if _, lerr := os.Lstat(cur); lerr == nil {
			return "", fmt.Errorf("%s 是悬空的符号链接", cur) // its target is unknown
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

package vscode

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"loom/internal/discover"
)

// Root is one root directory of a workspace, as the workspace store knows it.
type Root struct {
	Path     string
	Name     string
	Repo     string
	Kind     string
	Worktree string
}

// RootsFunc returns the roots of workspace ws. It returns an error wrapping
// ErrWorkspaceNotFound for an unknown workspace.
type RootsFunc func(ws string) ([]Root, error)

// ErrWorkspaceNotFound marks an unknown workspace id (HTTP 404).
var ErrWorkspaceNotFound = errors.New("工作区不存在")

// wsIDPattern restricts workspace ids used in file names.
var wsIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// framePattern validates an opaque per-iframe scope token. It only seeds a
// hash below Loom's private workspaces directory; it is never a path.
var framePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const (
	maxContextLen   = 1024
	maxRegistrySize = 2000
)

// binding records that the VS Code window identified by Key (a workspace
// file or a single folder) shows context Context of workspace WS.
type binding struct {
	Key     string    `json:"key"`
	WS      string    `json:"ws"`
	Context string    `json:"context"`
	Used    time.Time `json:"used"`
}

// Window keys.
func fileKey(file string) string     { return "file:" + filepath.Clean(file) }
func folderKey(folder string) string { return "folder:" + filepath.Clean(folder) }

// registry persists bindings in index.json next to the workspace files,
// so the hub can map a window back to (ws, context) after loomd restarts.
type registry struct {
	file string

	mu       sync.Mutex
	bindings []binding
}

func openRegistry(file string) (*registry, error) {
	r := &registry{file: file}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Bindings []binding `json:"bindings"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return r, nil // a corrupt index only loses old mappings; it is rewritten on the next URL
	}
	r.bindings = doc.Bindings
	return r, nil
}

// add records a binding (refreshing its time) and persists the registry.
func (r *registry) add(key, ws, context string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	found := false
	for i := range r.bindings {
		b := &r.bindings[i]
		if b.Key == key && b.WS == ws && b.Context == context {
			b.Used, found = now, true
		}
	}
	if !found {
		r.bindings = append(r.bindings, binding{Key: key, WS: ws, Context: context, Used: now})
	}
	if len(r.bindings) > maxRegistrySize { // drop the least recently used
		oldest := 0
		for i, b := range r.bindings {
			if b.Used.Before(r.bindings[oldest].Used) {
				oldest = i
			}
		}
		r.bindings = append(r.bindings[:oldest], r.bindings[oldest+1:]...)
	}
	b, err := json.MarshalIndent(struct {
		Bindings []binding `json:"bindings"`
	}{r.bindings}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(r.file, b, 0600)
}

// drop removes every binding of the given keys and persists the registry.
func (r *registry) drop(keys map[string]bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := r.bindings[:0]
	for _, b := range r.bindings {
		if !keys[b.Key] {
			kept = append(kept, b)
		}
	}
	r.bindings = kept
	b, err := json.MarshalIndent(struct {
		Bindings []binding `json:"bindings"`
	}{r.bindings}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(r.file, b, 0600)
}

// lookup returns the bindings of a window key.
func (r *registry) lookup(key string) []binding {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []binding
	for _, b := range r.bindings {
		if b.Key == key {
			out = append(out, b)
		}
	}
	return out
}

// workspaceFile is the .code-workspace document.
type workspaceFile struct {
	Folders  []workspaceFolder `json:"folders"`
	Settings map[string]any    `json:"settings"`
}

type workspaceFolder struct {
	Path string `json:"path"`
	Name string `json:"name,omitempty"`
}

// frameWorkspaceFilePath names the private scope of one actual page iframe.
// The server owns the path; the frame token is only a uniqueness seed and is
// validated before it reaches this function.
func (l Layout) frameWorkspaceFilePath(ws, context, frame string) string {
	sum := sha256.Sum256([]byte(context + "\x00" + frame))
	return filepath.Join(l.Workspaces, ws+"-"+hex.EncodeToString(sum[:])[:20]+".code-workspace")
}

// selectRoots resolves the roots= parameter against the workspace roots:
// every listed path must be one of them. Omission selects all, in order.
func selectRoots(all []Root, param []string) ([]Root, error) {
	byPath := make(map[string]Root, len(all))
	paths := make([]string, 0, len(all))
	for _, r := range all {
		byPath[r.Path] = r
		paths = append(paths, r.Path)
	}
	selected, err := discover.ParseRoots(param, paths)
	if err != nil {
		return nil, err
	}
	var out []Root
	for _, p := range selected {
		out = append(out, byPath[p])
	}
	return out, nil
}

// workspaceRoots calls the RootsFunc and maps its errors to HTTP statuses.
func (m *Manager) workspaceRoots(ws string) ([]Root, int, error) {
	if ws == "" {
		return nil, http.StatusBadRequest, errors.New("缺少 ws 参数")
	}
	roots, err := m.opts.Roots(ws)
	if errors.Is(err, ErrWorkspaceNotFound) {
		return nil, http.StatusNotFound, ErrWorkspaceNotFound
	}
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return roots, 0, nil
}

// handleURL serves GET /api/vscode/url?ws=&context=&roots= → {url}.
func (m *Manager) handleURL(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, context := q.Get("ws"), q.Get("context")
	frame := q.Get("frame")
	if frame == "" {
		frame = newFrameToken()
	} else if !framePattern.MatchString(frame) {
		writeError(w, http.StatusBadRequest, "frame 参数不合法")
		return
	}
	all, status, err := m.workspaceRoots(ws)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	roots, err := selectRoots(all, q["roots"])
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if len(roots) == 0 {
		writeError(w, http.StatusBadRequest, "该工作区没有根目录")
		return
	}
	if len(context) > maxContextLen {
		writeError(w, http.StatusBadRequest, "context 过长")
		return
	}
	// Read before the scope exists: the iframe's own connection can only
	// register after this reply, so its seq is greater (E-01).
	since := m.hub.connectionSeq()
	u, scope, folders, err := m.openURL(ws, context, roots, frame)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// ready is health's "vscode" for this layout: the page opens a frame
	// without a second health read (N13).
	writeJSON(w, http.StatusOK, map[string]any{"url": u, "scope": scope, "folders": folders, "ready": m.layout.Ready(), "since": since, "server": m.observeServer()})
}

// newFrameToken issues a server-owned opaque scope seed for a caller that did
// not supply one. The token only feeds a hash under Loom's private workspaces
// directory.
func newFrameToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

// openURL returns the /vscode/ URL showing roots and records the binding.
// Every actual iframe gets its own private .code-workspace scope; a missing
// frame seed is replaced by a new server-issued one, never a shared folder
// alias.
func (m *Manager) openURL(ws, context string, roots []Root, frame string) (string, string, []string, error) {
	if !wsIDPattern.MatchString(ws) {
		return "", "", nil, errors.New("工作区 id 含有不能用于文件名的字符")
	}
	if frame == "" || !framePattern.MatchString(frame) {
		return "", "", nil, errors.New("frame 参数不合法")
	}
	if context == "" {
		if len(roots) == 1 {
			context = "root:" + filepath.Clean(roots[0].Path)
		} else {
			paths := make([]string, len(roots))
			for i, r := range roots {
				paths[i] = r.Path
			}
			context = "roots:" + strings.Join(paths, ",")
		}
	}
	if len(context) > maxContextLen {
		return "", "", nil, errors.New("context 过长")
	}

	// The extension host has no terminal/run identity, so the window's
	// workspace file carries the id it must pass to the control socket
	// (`loomd browser` and the Markdown PDF export both need an explicit
	// workspace from an unbound caller).
	doc := workspaceFile{Settings: workbenchAppearanceSettings()}
	doc.Settings["loom.workspaceId"] = ws
	for _, r := range roots {
		doc.Folders = append(doc.Folders, workspaceFolder{Path: filepath.Clean(r.Path), Name: r.Name})
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", "", nil, err
	}
	file := m.layout.frameWorkspaceFilePath(ws, context, frame)
	if old, err := os.ReadFile(file); err != nil || string(old) != string(b) {
		if err := writeFileAtomic(file, b, 0600); err != nil {
			return "", "", nil, err
		}
	} else {
		touchWorkspace(file) // a reopened tab (E-01): still in use
	}
	if err := m.reg.add(fileKey(file), ws, context); err != nil {
		return "", "", nil, err
	}
	m.hub.bindingsChanged(ws)
	folders := make([]string, len(doc.Folders))
	for i, folder := range doc.Folders {
		folders[i] = folder.Path
	}
	return "/vscode/?workspace=" + url.QueryEscape(file), file, folders, nil
}

// E-01: a logical editor tab reopens the same workspace file, so files are
// no longer one-shot. One that no iframe opened and no extension window
// reported for workspaceKeep is a tab the user closed (or an iframe from
// before E-01) and is removed with its bindings, pruneDelay after loomd
// starts: by then every extension host still running has said hello again,
// which marks its file used. Only Loom's own State/workspaces is touched.
const (
	workspaceKeep = 30 * 24 * time.Hour
	pruneDelay    = 2 * time.Minute
)

// touchWorkspace marks a workspace file used now.
func touchWorkspace(file string) {
	t := time.Now()
	if err := os.Chtimes(file, t, t); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("vscode: %v", err)
	}
}

// pruneWorkspaces removes unused workspace files and their bindings. It
// returns how many files it removed.
func (m *Manager) pruneWorkspaces(now time.Time) int {
	entries, err := os.ReadDir(m.layout.Workspaces)
	if err != nil {
		return 0
	}
	live := map[string]bool{}
	m.hub.mu.Lock()
	for w := range m.hub.windows {
		if w.key != "" {
			live[w.key] = true
		}
	}
	m.hub.mu.Unlock()
	gone := map[string]bool{}
	for _, e := range entries {
		if !e.Type().IsRegular() || filepath.Ext(e.Name()) != ".code-workspace" {
			continue
		}
		file := filepath.Join(m.layout.Workspaces, e.Name())
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) <= workspaceKeep || live[fileKey(file)] {
			continue
		}
		if err := os.Remove(file); err != nil {
			log.Printf("vscode: %v", err)
			continue
		}
		gone[fileKey(file)] = true
	}
	if len(gone) > 0 {
		if err := m.reg.drop(gone); err != nil {
			log.Printf("vscode: %v", err)
		}
	}
	return len(gone)
}

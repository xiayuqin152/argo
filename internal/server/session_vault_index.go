package server

import (
	"path/filepath"
	"sync"
	"sync/atomic"

	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/sessions"
	"loom/internal/statefile"
	"loom/internal/workspace"
)

var vaultTextRev atomic.Uint64

var _ = statefile.OnTextRewritten(func() {
	vaultTextRev.Add(1)
})

func workspacesFileStamp() fileStamp {
	dir, err := paths.ConfigDir()
	if err != nil {
		return fileStamp{}
	}
	return statStamp(filepath.Join(dir, "workspaces.json"))
}

// vaultRootEntry is the workspace root reached at one spelled directory.
type vaultRootEntry struct {
	ws      workspace.Workspace
	context string // "root:<saved root path>"
}

// Both labels are shared by all sessions attributed to a workspace.
type vaultNames struct {
	project, workspace string
}

func (s *Server) vaultNames(ws workspace.Workspace) vaultNames {
	project := s.projectNameForWorkspace(ws)
	return vaultNames{project, workspaceLabel(project, ws.Name)}
}

// Resolve each native cwd once per listing. A later request must see
// symlink changes, even for an otherwise unchanged workspace.
func cachedVaultOwner(resolve func(string) (workspace.Workspace, string)) func(string) (workspace.Workspace, string) {
	owners := make(map[string]vaultRootEntry)
	return func(cwd string) (workspace.Workspace, string) {
		entry, ok := owners[cwd]
		if !ok {
			entry.ws, entry.context = resolve(cwd)
			owners[cwd] = entry
		}
		return entry.ws, entry.context
	}
}

// vaultIndex is the revision-pinned workspace attribution of session cwds.
// Every root is indexed under each of its spellings (the saved path and its
// symlink-resolved form), so an owner lookup walks the cwd's ancestors
// instead of scanning every root of every workspace: O(path depth) map
// lookups rather than O(workspaces × roots) prefix checks per session. A
// workspace Store write (roots, parent/child workspaces, default directory,
// layout) or a linked-roots refresh advances the revision and the index is
// rebuilt wholesale, so an attribution can never survive a root change.
type vaultIndex struct {
	revision  uint64
	linkedRev uint64
	textRev   uint64
	wsStamp   fileStamp
	// roots maps a cleaned root spelling to its entry. When two workspaces
	// register the same path, the first one in Store.List order wins, which
	// matches vaultOwner's first-deepest-match rule.
	roots map[string]vaultRootEntry
	// aliases records the symlink-resolved target of every root that has a
	// saved-vs-canonical spelling pair. A Store write cannot observe a symlink
	// being repointed at runtime, so the fast path re-resolves only these
	// roots (usually zero or one, e.g. /home → /real/home) and rebuilds when
	// any target changed. Roots without an alias need no filesystem calls.
	aliases map[string]string
	names   map[string]vaultNames // by workspace ID
	// workspaces is the workspace filter options, in Store.List order.
	workspaces []vaultOption
	// projects is the real-project filter options, in Store.List order.
	projects []vaultOption
}

// owner returns the deepest workspace whose roots contain cwd, and the
// "root:<saved path>" context. Both are "" for a cwd no workspace owns.
func (ix *vaultIndex) owner(cwd string) (workspace.Workspace, string) {
	ws, ctx, _ := ix.ownerMatchedDir(cwd)
	return ws, ctx
}

func (ix *vaultIndex) ownerMatchedDir(cwd string) (workspace.Workspace, string, string) {
	dir := providers.SessionDir(cwd)
	if dir == "" {
		return workspace.Workspace{}, "", ""
	}
	for {
		if entry, ok := ix.roots[dir]; ok {
			return entry.ws, entry.context, dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return workspace.Workspace{}, "", ""
		}
		dir = parent
	}
}

// aliasesChanged reports that a symlinked root now resolves somewhere else
// (or no longer resolves), which a Store revision cannot observe. A failed
// resolution is treated as a change so the rebuild re-derives the
// nearest-existing-ancestor spelling instead of keeping a stale target.
func (ix *vaultIndex) aliasesChanged() bool {
	for saved, resolved := range ix.aliases {
		current, err := filepath.EvalSymlinks(saved)
		if err != nil || current != resolved {
			return true
		}
	}
	return false
}

// vaultBodyKey identifies one body search independently of the index and
// workspace generations: every request filter and the query.
type vaultBodyKey struct {
	favorites                      string
	favoritesRevision              uint64
	query                          string
	engine, project, ws, who, task string
	hideEmpty, older               string
}

// vaultBodyHit is one cached ripgrep hit: the session identity, resolved
// against the current filtered rows when served, and its matches.
type vaultBodyHit struct {
	source  string
	matches []sessions.SearchMatch
}

// vaultBodyEntry is a body-search result from one snapshot generation and
// workspace revision. The handler only reuses it after a successful scan,
// with no scan pending or running.
type vaultBodyEntry struct {
	gen uint64
	rev uint64
	// A symlink repoint rebuilds attribution without advancing rev. Keep
	// the existing immutable index that supplied this search's allowed rows.
	attribution *vaultIndex
	key         vaultBodyKey
	start       int
	hits        []vaultBodyHit
	total       int
	truncated   bool
}

// vaultDecorator owns the revision-pinned vaultIndex and the body-search
// cache. It is the single place the history Vault decorates sessions through.
type vaultDecorator struct {
	s *Server

	mu     sync.Mutex
	cached *vaultIndex
	body   *vaultBodyEntry
}

// index returns the current attribution index, rebuilding it when the
// workspace Store changed or a symlinked root was repointed at runtime. A
// rebuild also drops a body cache whose allowed session set may have changed.
func (d *vaultDecorator) index() (*vaultIndex, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rev := d.s.WS.Revision()
	linkedRev := d.s.linked.Revision()
	textRev := vaultTextRev.Load()
	wsStamp := workspacesFileStamp()
	if d.cached != nil &&
		d.cached.revision == rev &&
		d.cached.linkedRev == linkedRev &&
		d.cached.textRev == textRev &&
		d.cached.wsStamp == wsStamp &&
		!d.cached.aliasesChanged() {
		return d.cached, nil
	}
	idx, err := d.s.newVaultIndex()
	if err != nil {
		return nil, err
	}
	d.cached = idx
	d.body = nil
	return idx, nil
}

// bodyCache returns a cached body search for key from this attribution and
// snapshot generation, or nil when it must run ripgrep again.
func (d *vaultDecorator) bodyCache(gen uint64, attribution *vaultIndex, key vaultBodyKey, offset, limit int) *vaultBodyEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.body == nil || d.body.gen != gen || d.body.rev != attribution.revision || d.body.attribution != attribution || d.body.key != key {
		return nil
	}
	if offset < d.body.total && (offset < d.body.start || min(d.body.total, offset+limit) > d.body.start+len(d.body.hits)) {
		return nil
	}
	return d.body
}

// storeBodyCache remembers a successful body search, replacing the previous
// one. Concurrent searches can finish out of order; the handler checks scan
// status before reuse and bodyCache checks the snapshot generation.
func (d *vaultDecorator) storeBodyCache(entry *vaultBodyEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.body = entry
}

// newVaultIndex pins the attribution index to the revision read with its
// workspace list, even if the Store changes while the index is built.
func (s *Server) newVaultIndex() (*vaultIndex, error) {
	// Snapshot external-change stamps BEFORE ListReadOnlyWithRevision so a
	// concurrent linked refresh or external workspaces.json rewrite can never
	// pin stale roots to a newer stamp.
	linkedRev := s.linked.Revision()
	textRev := vaultTextRev.Load()
	wsStamp := workspacesFileStamp()
	list, rev, err := s.WS.ListReadOnlyWithRevision()
	if err != nil {
		return nil, err
	}
	idx := &vaultIndex{
		revision:   rev,
		linkedRev:  linkedRev,
		textRev:    textRev,
		wsStamp:    wsStamp,
		roots:      map[string]vaultRootEntry{},
		aliases:    map[string]string{},
		names:      map[string]vaultNames{},
		workspaces: []vaultOption{},
		projects:   []vaultOption{},
	}
	seenProjects := map[string]bool{}
	rootSpellings := map[string][]string{}
	for _, ws := range list {
		names := s.vaultNames(ws)
		idx.names[ws.ID] = names
		idx.workspaces = append(idx.workspaces, vaultOption{ID: ws.ID, Name: names.workspace})
		if ws.ProjectID != "" && !seenProjects[ws.ProjectID] {
			seenProjects[ws.ProjectID] = true
			idx.projects = append(idx.projects, vaultOption{ID: ws.ProjectID, Name: names.project})
		}
		for _, root := range ws.Roots {
			// Workspaces can share a saved root. Resolve it once for the whole
			// index so every occurrence and its alias comparison share a target.
			saved := filepath.Clean(root.Path)
			spellings, seen := rootSpellings[saved]
			if !seen {
				spellings = paths.Spellings(saved)
				rootSpellings[saved] = spellings
			}
			entry := vaultRootEntry{ws: ws, context: "root:" + root.Path}
			for _, spelling := range spellings {
				key := filepath.Clean(spelling)
				if _, exists := idx.roots[key]; !exists {
					idx.roots[key] = entry
				}
			}
			// Only roots saved through a symlink have two spellings; those are
			// the ones a runtime repoint can invalidate. Native CLIs record the
			// resolved (canonical) cwd, so a newly created alias above a
			// canonically-saved root changes no attribution until the root is
			// re-saved through it, which is itself a Store write.
			if len(spellings) == 2 {
				if _, seen := idx.aliases[spellings[0]]; !seen {
					idx.aliases[spellings[0]] = spellings[1]
				}
			}
		}
	}
	return idx, nil
}

// vaultProject derives the filter bucket and display name of an attributed
// row the way vaultRows used to: a real project, a standalone workspace
// bucket, or 「其他」.
func vaultProject(owner workspace.Workspace, projectName string) (project, name string) {
	project, name = owner.ProjectID, projectName
	if project == "" && owner.ID != "" {
		project, name = "ws:"+owner.ID, owner.Name
	}
	if owner.ID == "" {
		project, name = "other", "其他"
	}
	return project, name
}

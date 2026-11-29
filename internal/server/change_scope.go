package server

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"

	"loom/internal/gitx"
)

// Where an Agent's changed file lives (FT84-01). The drawer lists files in
// the run's own checkout first and the rest after, and only offers a HEAD
// diff when HEAD has the file: a report under /tmp or a new file opens as
// itself.
const (
	scopeCheckout = "checkout" // in the run's checkout
	scopeRepo     = "repo"     // in another git work tree
	scopeOutside  = "outside"  // in no git work tree
)

// pathScope is one path's answer. Head is nil when HEAD could not be asked
// (git failed or timed out); the page then keeps the plain diff.
type pathScope struct {
	Scope string `json:"scope"`
	Head  *bool  `json:"head,omitempty"`
}

// headCache keeps what HEAD has per work tree, keyed by the stat-only git
// stamp (HEAD, branch ref, packed-refs, index…): a commit, checkout or reset
// moves one of them and drops the answers.
type headCache struct {
	mu    sync.Mutex
	repos map[string]*headEntry
}

type headEntry struct {
	stamp gitStamp
	has   map[string]bool // repo-relative slash path → in HEAD
}

const (
	maxHeadRepos = 256
	maxHeadPaths = 8192
)

var headObjects = headCache{repos: map[string]*headEntry{}}

// inHead answers for each rel whether HEAD of the work tree at root has it as
// a file. When git fails, ok is false and out contains only prior cache hits.
// A caller may still answer a group whose paths were all cached.
func (c *headCache) inHead(ctx context.Context, root string, rels []string) (map[string]bool, bool) {
	stamp := stampOf(root)
	out := make(map[string]bool, len(rels))
	var ask []string
	c.mu.Lock()
	e := c.repos[root]
	if e != nil && (!stamp.known || e.stamp != stamp) {
		delete(c.repos, root)
		e = nil
	}
	for _, rel := range rels {
		if e != nil {
			if v, hit := e.has[rel]; hit {
				out[rel] = v
				continue
			}
		}
		ask = append(ask, rel)
	}
	c.mu.Unlock()
	if len(ask) == 0 {
		return out, true
	}
	var in bytes.Buffer
	for _, rel := range ask {
		in.WriteString("HEAD:" + rel + "\n")
	}
	raw, err := gitx.Run(ctx, root, in.Bytes(), "cat-file", "--batch-check")
	if err != nil {
		return out, false
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != len(ask) {
		return out, false
	}
	got := make(map[string]bool, len(ask))
	for i, rel := range ask {
		// "<sha> <type> <size>", or "<name> missing" / "ambiguous". A tree is
		// a directory; a gitlink (commit) or a symlink (blob) has a HEAD side.
		f := strings.Fields(lines[i])
		v := len(f) == 3 && (f[1] == "blob" || f[1] == "commit")
		got[rel], out[rel] = v, v
	}
	if !stamp.known || stampOf(root) != stamp {
		return out, true // HEAD moved while asking: answer, don't keep
	}
	if len(got) > maxHeadPaths {
		return out, true // a large response must not grow the shared cache's bound
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e = c.repos[root]; e == nil || e.stamp != stamp || len(e.has)+len(got) > maxHeadPaths {
		if len(c.repos) >= maxHeadRepos {
			clear(c.repos)
		}
		e = &headEntry{stamp: stamp, has: map[string]bool{}}
		c.repos[root] = e
	}
	for rel, v := range got {
		e.has[rel] = v
	}
	return out, true
}

// scopeRequest belongs to one detail response and its caller context. It
// resolves identical paths/directories once and collects HEAD queries across
// cards. Nothing here survives the request; headCache still owns invalidation.
type scopeRequest struct {
	realPaths map[string]string
	roots     map[string]string
	groups    map[string][][]scopeTarget // worktree -> original per-card queries
}

type scopeTarget struct {
	rel string
	out *pathScope
}

func newScopeRequest() *scopeRequest {
	return &scopeRequest{
		realPaths: map[string]string{},
		roots:     map[string]string{},
		groups:    map[string][][]scopeTarget{},
	}
}

func (r *scopeRequest) realPath(path string) string {
	if real, ok := r.realPaths[path]; ok {
		return real
	}
	real := gitx.RealPath(path)
	r.realPaths[path] = real
	return real
}

func (r *scopeRequest) workTree(dir string) string {
	if root, ok := r.roots[dir]; ok {
		return root
	}
	root := gitx.WorkTreeOf(dir)
	r.roots[dir] = root
	return root
}

// paths preserves input positions and checkout-relative scope. resolve fills
// the HEAD pointers after every card has registered its paths.
func (r *scopeRequest) paths(dir string, paths []string) []pathScope {
	out := make([]pathScope, len(paths))
	if len(paths) == 0 {
		return out
	}
	checkout := ""
	if dir != "" {
		checkout = r.workTree(r.realPath(dir))
	}
	byRoot := map[string][]scopeTarget{}
	for i, p := range paths {
		if !filepath.IsAbs(p) {
			continue // a relative path: no scope, the page keeps the diff
		}
		real := r.realPath(p)
		root := r.workTree(filepath.Dir(real))
		if root == "" {
			f := false
			out[i] = pathScope{Scope: scopeOutside, Head: &f}
			continue
		}
		rel, err := filepath.Rel(root, real)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		rel = filepath.ToSlash(rel)
		out[i].Scope = scopeRepo
		if root == checkout {
			out[i].Scope = scopeCheckout
		}
		if strings.ContainsAny(rel, "\n\r") {
			continue // not expressible on cat-file's line protocol: HEAD unknown
		}
		byRoot[root] = append(byRoot[root], scopeTarget{rel, &out[i]})
	}
	for root, group := range byRoot {
		r.groups[root] = append(r.groups[root], group)
	}
	return out
}

func (r *scopeRequest) resolve(ctx context.Context) {
	for root, groups := range r.groups {
		var rels []string
		seen := map[string]bool{}
		for _, group := range groups {
			for _, target := range group {
				if !seen[target.rel] {
					seen[target.rel] = true
					rels = append(rels, target.rel)
				}
			}
		}
		has, ok := headObjects.inHead(ctx, root, rels)
		for _, group := range groups {
			if !ok {
				// Keep the original all-or-unknown failure boundary per card
				// and root, including cards answered entirely from headCache.
				complete := true
				for _, target := range group {
					if _, hit := has[target.rel]; !hit {
						complete = false
						break
					}
				}
				if !complete {
					continue
				}
			}
			for _, target := range group {
				v := has[target.rel]
				target.out.Head = &v
			}
		}
	}
}

// scopePaths answers one standalone group using the same request lifecycle.
func scopePaths(ctx context.Context, dir string, paths []string) []pathScope {
	r := newScopeRequest()
	out := r.paths(dir, paths)
	r.resolve(ctx)
	return out
}

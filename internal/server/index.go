package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"loom/internal/index"
	"loom/internal/paths"
	"loom/internal/workspace"
)

type indexStatusView struct {
	index.Status
	Watched        int    `json:"watched"`
	Limit          int    `json:"limit"`
	Truncated      bool   `json:"truncated"` // watch coverage
	WatchReason    string `json:"watchReason,omitempty"`
	WatchError     string `json:"watchError,omitempty"`
	GitError       string `json:"gitError,omitempty"`
	FilesTruncated bool   `json:"filesTruncated,omitempty"`
}

func (s *Server) indexStatus(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	roots, err := scope(ws, r.URL.Query()["roots"])
	if err != nil {
		fail(w, err)
		return
	}
	status := s.index.Status(roots)
	out := make([]indexStatusView, 0, len(status))
	for _, st := range status {
		watchSt := s.watches.Status(st.Root)
		v := indexStatusView{
			Status:         st,
			Watched:        watchSt.Watched,
			Limit:          watchSt.Limit,
			Truncated:      watchSt.Truncated,
			WatchReason:    watchSt.Reason,
			WatchError:     watchSt.Error,
			GitError:       watchSt.GitError,
			FilesTruncated: st.Truncated,
		}
		if watchSt.Error != "" && v.Error == "" {
			v.Error = watchSt.Error
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

type indexMatches struct {
	Matches   []index.Match    `json:"matches"`
	Building  *indexBuilding   `json:"building,omitempty"`
	Errors    []indexRootError `json:"errors,omitempty"`
	Truncated bool             `json:"truncated,omitempty"`
}

func (s *Server) indexNavigation(query func(*http.Request, url.Values, []string) (indexMatches, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Err() != nil {
			return
		}
		// URL.Query silently drops malformed parameters, potentially widening roots.
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			fail(w, invalid("查询参数无效"))
			return
		}
		ws, err := s.sessionWorkspaceReadOnly(q.Get("ws"))
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		roots, err := scope(ws, q["roots"])
		if err != nil {
			fail(w, err)
			return
		}
		for i := range roots {
			roots[i] = filepath.Clean(roots[i])
		}
		out, err := query(r, q, roots)
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		if out.Matches == nil {
			out.Matches = []index.Match{}
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) indexSymbols(r *http.Request, q url.Values, roots []string) (indexMatches, error) {
	term := strings.TrimSpace(q.Get("q"))
	if term == "" || len(term) > maxIndexQuery {
		return indexMatches{}, invalid("q 需要 1..%d 字节", maxIndexQuery)
	}
	ctx := r.Context()
	if err := s.settleIndex(ctx, roots, true); err != nil {
		return indexMatches{}, err
	}
	const limit = 100
	matches, err := s.index.SymbolsResolved(ctx, term, roots, limit+1, indexedPath(ctx, ""))
	if err != nil {
		return indexMatches{}, err
	}
	return s.indexedMatches(roots, matches, limit), nil
}

func (s *Server) indexDefinition(r *http.Request, q url.Values, roots []string) (indexMatches, error) {
	line, lineErr := strconv.Atoi(q.Get("line"))
	column, columnErr := strconv.Atoi(q.Get("column"))
	if lineErr != nil || columnErr != nil || line < 1 || column < 1 {
		return indexMatches{}, invalid("line 和 column 必须是从 1 开始的整数")
	}
	doc, err := readIndexDocument(r, q.Get("path"), roots)
	if err != nil {
		return indexMatches{}, err
	}
	ctx := r.Context()
	if err := s.settleIndex(ctx, roots, true); err != nil {
		return indexMatches{}, err
	}
	matches, err := s.index.DefinitionResolved(ctx, doc.path, doc.text, line, column, roots, index.MaxDefinitions+1, indexedPath(ctx, doc.real))
	if err != nil {
		return indexMatches{}, err
	}
	return s.indexedMatches(roots, matches, index.MaxDefinitions), nil
}

func (s *Server) indexOutline(r *http.Request, q url.Values, roots []string) (indexMatches, error) {
	doc, err := readIndexDocument(r, q.Get("path"), roots)
	if err != nil {
		return indexMatches{}, err
	}
	lang := index.LangOf(doc.path)
	syms := index.Outline(doc.path, doc.text)
	out := indexMatches{Matches: make([]index.Match, len(syms))}
	for i, sym := range syms {
		out.Matches[i] = index.Match{
			Path: doc.path, Root: doc.root, Lang: lang, Name: sym.Name, Kind: sym.Kind,
			Container: sym.Container, Line: sym.Line, Column: sym.Column,
		}
	}
	return out, nil
}

type indexDocument struct {
	path, root, real string
	text             []byte
}

func readIndexDocument(r *http.Request, path string, roots []string) (indexDocument, error) {
	var doc indexDocument
	if !filepath.IsAbs(path) {
		return doc, invalid("path 必须是绝对路径")
	}
	text, err := readTextDraft(r)
	if err != nil {
		return doc, err
	}
	ctx := r.Context()
	ws := workspace.Workspace{Roots: make([]workspace.Root, len(roots))}
	for i, root := range roots {
		ws.Roots[i].Path = root
	}
	file, err := ws.ResolveContext(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		// A draft may be new. Split without cleaning away a symlink before "..".
		parent, name := filepath.Split(path)
		file, err = ws.ResolveContext(ctx, parent)
		file.Real = filepath.Join(file.Real, name)
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENAMETOOLONG) {
		return doc, invalid("path 无效")
	}
	if err != nil {
		return doc, err
	}
	if st, err := os.Lstat(file.Real); err == nil {
		if !st.Mode().IsRegular() {
			return doc, invalid("path 必须指向普通文件")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return doc, err
	}
	// A parent link can move without changing a root's cached display label.
	// Choose the deepest live root, then the longest alias in the request.
	var depth, prefix int
	for _, root := range roots {
		dir, err := paths.EvalSymlinksContext(ctx, root)
		if canceled := ctx.Err(); canceled != nil {
			return indexDocument{}, canceled
		}
		if err != nil || len(dir) < depth {
			continue
		}
		rel, err := filepath.Rel(dir, file.Real)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		match := 0
		if workspace.Within(file.Path, root) {
			match = len(root)
		}
		if len(dir) > depth || match > prefix {
			doc.root, doc.path = root, filepath.Join(root, rel)
			depth, prefix = len(dir), match
		}
	}
	if doc.root == "" {
		return doc, workspace.ErrForbidden
	}
	doc.real, doc.text = file.Real, []byte(text)
	return doc, nil
}

// A snapshot may predate a deletion, replacement or escaping symlink.
// Validate against the originating root and exclude saved copies of the draft.
func indexedPath(ctx context.Context, draft string) index.ResolvePath {
	return func(root, path string) string {
		ws := workspace.Workspace{Roots: []workspace.Root{{Path: root}}}
		file, err := ws.ResolveContext(ctx, path)
		if err != nil || file.Real == draft {
			return ""
		}
		// The root may be an alias, but the index never walks directory
		// symlinks below it. A replacement can redirect to another file
		// even when both paths are inside the same root.
		if file.Real != path {
			rel, err := filepath.Rel(root, path)
			if err != nil || filepath.Join(file.Root, rel) != file.Real {
				return ""
			}
		}
		if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
			return ""
		}
		return file.Real
	}
}

func (s *Server) indexedMatches(roots []string, matches []index.Match, limit int) indexMatches {
	out := indexMatches{Matches: matches[:min(limit, len(matches))], Truncated: len(matches) > limit}
	out.Building, out.Errors = indexReadiness(s.index.Status(roots))
	return out
}

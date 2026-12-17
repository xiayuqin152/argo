package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"loom/internal/control"
	"loom/internal/index"
)

// index.def / index.symbols (FT161-01): `loomd index def|symbols` give an
// Agent the code index the VS Code bridge already answers from, read-only.
// They only see the roots of the caller's workspace (CallerWorkspace: run,
// task run, terminal or --workspace; only an unbound caller such as a
// standalone shell or a task without a lead run falls back to the one
// workspace whose roots contain its cwd). A root whose first index is not
// built yet is reported as 「索引还在建（N%）」; nothing falls back to grep.

type indexParams struct {
	Name  string   `json:"name,omitempty"`  // index.def
	Kinds []string `json:"kinds,omitempty"` // index.def
	Query string   `json:"query,omitempty"` // index.symbols
	WS    string   `json:"ws,omitempty"`
	Cwd   string   `json:"cwd,omitempty"`
}

type indexReply struct {
	Matches []index.Match `json:"matches"`
	// Total counts the matches before the MaxDefinitions cap (index.def).
	Total    int              `json:"total"`
	Building *indexBuilding   `json:"building,omitempty"`
	Errors   []indexRootError `json:"errors,omitempty"`
}

// indexBuilding: roots without a complete index yet, and how far their
// builds are (done/total files over those roots).
type indexBuilding struct {
	Percent int      `json:"percent"`
	Roots   []string `json:"roots"`
}

type indexRootError struct {
	Root  string `json:"root"`
	Error string `json:"error"`
}

// maxIndexQuery bounds a name or query (the bridge's limit).
const maxIndexQuery = index.MaxQueryBytes

// RegisterIndexControl adds index.def and index.symbols to the control socket.
func (s *Server) RegisterIndexControl(c *control.Server) {
	c.Handle("index.def", func(ctx context.Context, req control.Request) (any, error) {
		return s.indexQuery(ctx, req, true)
	})
	c.Handle("index.symbols", func(ctx context.Context, req control.Request) (any, error) {
		return s.indexQuery(ctx, req, false)
	})
}

func indexUsage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
}

func (s *Server) indexQuery(ctx context.Context, req control.Request, def bool) (any, error) {
	var p indexParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, indexUsage("参数无效：%v", err)
	}
	q := strings.TrimSpace(p.Query)
	if def {
		q = strings.TrimSpace(p.Name)
	}
	if q == "" || len(q) > maxIndexQuery {
		return nil, indexUsage("需要 1..%d 字节的名字或查询", maxIndexQuery)
	}
	var kinds []index.Kind
	for _, k := range p.Kinds {
		kind, ok := index.ParseKind(k)
		if !ok {
			return nil, indexUsage("未知种类 %q；可用：%s", k, strings.Join(index.KindNames(), ", "))
		}
		kinds = append(kinds, kind)
	}
	roots, err := s.indexRoots(ctx, req, p)
	if err != nil {
		return nil, err
	}
	if err := s.settleIndex(ctx, roots, false); err != nil {
		return nil, err
	}
	var out indexReply
	if def {
		out.Matches, out.Total, err = s.index.Lookup(ctx, q, kinds, roots)
	} else {
		out.Matches, err = s.index.Symbols(ctx, q, roots, index.MaxDefinitions)
		out.Total = len(out.Matches)
	}
	if err != nil {
		return nil, err
	}
	if out.Matches == nil {
		out.Matches = []index.Match{}
	}
	out.Building, out.Errors = indexReadiness(s.index.Status(roots))
	return out, nil
}

// indexRoots are the roots of the caller's workspace.
func (s *Server) indexRoots(ctx context.Context, req control.Request, p indexParams) ([]string, error) {
	caller := control.Caller{Run: req.Run, Terminal: req.Terminal, TaskRun: req.TaskRun}
	var ws string
	var err error
	if caller.Run == "" && caller.Terminal == "" && caller.TaskRun == "" && p.WS == "" {
		ws, err = s.workspaceOfDir(p.Cwd)
	} else if ws, err = s.CallerWorkspace(ctx, caller, p.WS); err != nil {
		err = indexUsage("%v", err)
	}
	if err != nil {
		return nil, err
	}
	list, err := s.WorkspaceRoots(ws)
	if err != nil {
		return nil, err
	}
	roots := make([]string, len(list))
	for i, r := range list {
		roots[i] = filepath.Clean(r.Path)
	}
	return roots, nil
}

// workspaceOfDir is the one workspace with a root containing dir.
func (s *Server) workspaceOfDir(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", indexUsage("不在 Agent 或 Argo 终端里运行时需要 --workspace <id>")
	}
	list, err := s.WS.List()
	if err != nil {
		return "", err
	}
	var ids []string
	for _, w := range list {
		if _, err := w.Resolve(dir); err == nil {
			ids = append(ids, w.ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", indexUsage("当前目录不在任何工作区的根目录内；用 --workspace <id> 指定")
	case 1:
		return ids[0], nil
	}
	return "", indexUsage("当前目录属于 %d 个工作区（%s）；用 --workspace <id> 指定", len(ids), strings.Join(ids, "、"))
}

// settleIndex starts every root and gives roots without a complete index a
// short while (Timing.IndexSettle) to load their cache or finish a small
// build. Editor queries also wait for pending saves in already built roots.
func (s *Server) settleIndex(ctx context.Context, roots []string, waitForRefresh bool) error {
	for _, root := range roots {
		if err := s.index.EnsureContext(ctx, root); err != nil {
			return err
		}
	}
	if !waitForRefresh {
		building, _ := indexReadiness(s.index.Status(roots))
		if building == nil {
			return nil
		}
		roots = building.Roots
	}
	wait, cancel := context.WithTimeout(ctx, s.timing.IndexSettle)
	defer cancel()
	if err := s.index.Wait(wait, roots...); err != nil && wait.Err() == nil {
		return err
	}
	return ctx.Err() // only the settle timeout gives the 「还在建」 answer
}

// indexReadiness splits statuses into roots without a complete index (never
// built nor loaded from cache: Updated is zero) and roots whose last build
// failed. A root that is only refreshing answers from its previous index.
func indexReadiness(sts []index.Status) (*indexBuilding, []indexRootError) {
	var b indexBuilding
	var done, total int64
	var errs []indexRootError
	for _, st := range sts {
		if st.State == index.StateError {
			errs = append(errs, indexRootError{Root: st.Root, Error: st.Error})
			continue
		}
		if !st.Updated.IsZero() {
			continue
		}
		b.Roots = append(b.Roots, st.Root)
		done += st.Done
		total += st.Total
	}
	if len(b.Roots) == 0 {
		return nil, errs
	}
	if total > 0 {
		b.Percent = int(min(99, done*100/total))
	}
	return &b, errs
}

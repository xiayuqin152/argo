package review

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"loom/internal/control"
	"loom/internal/workspace"
)

// Control methods used by `loomd review` (cmd/loomd/review.go).
const (
	MethodOpen    = "review.open"
	MethodReply   = "review.reply"
	MethodList    = "review.list"
	MethodComment = "review.comment"
)

// OpenParams is the review.open request. Relative repo paths use the CLI's CWD.
type OpenParams struct {
	CWD   string `json:"cwd"`
	Repo  string `json:"repo,omitempty"`
	MR    string `json:"mr,omitempty"`
	Base  string `json:"base,omitempty"`
	Head  string `json:"head,omitempty"`
	Mode  string `json:"mode,omitempty"`
	Title string `json:"title,omitempty"`
	Fetch bool   `json:"fetch,omitempty"`
}

// OpenResult describes the request delivered to a review listener.
// An MR without a local checkout can have an empty Repo and no Spec.
type OpenResult struct {
	WS        string `json:"ws"`
	Repo      string `json:"repo"`
	Spec      *Spec  `json:"spec,omitempty"`
	MR        string `json:"mr,omitempty"`
	NeedFetch bool   `json:"needFetch,omitempty"`
}

// ReplyParams is review.reply.
type ReplyParams struct {
	ID   string `json:"id"`
	Body string `json:"body"`
}

// ListParams is review.list.
type ListParams struct {
	CWD  string `json:"cwd"`
	Repo string `json:"repo,omitempty"`
	Open bool   `json:"open,omitempty"`
}

// CommentParams is review.comment: an Agent's review comment, always a
// local draft the user decides about.
type CommentParams struct {
	CWD       string `json:"cwd"`
	Repo      string `json:"repo,omitempty"`
	MR        string `json:"mr,omitempty"`
	Path      string `json:"path"`
	Side      string `json:"side,omitempty"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Body      string `json:"body"`
}

func usage(msg string) error { return &control.Error{Msg: msg, Code: control.CodeUsage} }

func asControlFailed(err error) error {
	var ce *control.Error
	if errors.As(err, &ce) {
		return err
	}
	return &control.Error{Msg: err.Error(), Code: control.CodeFailed}
}

func pickBoundWorkspace(allowed []workspace.Workspace, cwd string) workspace.Workspace {
	if len(allowed) == 1 || cwd == "" {
		return allowed[0]
	}
	for _, cand := range allowed {
		if _, err := repoIn(cand, cwd); err == nil {
			return cand
		}
	}
	for _, cand := range allowed {
		if _, err := cand.Resolve(cwd); err == nil {
			return cand
		}
	}
	return allowed[0]
}

// asControl gives client mistakes the usage exit status.
func asControl(err error) error {
	if err == nil {
		return nil
	}
	var ce *control.Error
	if errors.As(err, &ce) {
		return err
	}
	if errors.Is(err, errInvalid) {
		return usage(err.Error())
	}
	if errors.Is(err, ErrNoMR) {
		return &control.Error{Msg: err.Error(), Code: control.CodeFailed}
	}
	return err
}

func params(req control.Request, v any) error {
	if len(req.Params) == 0 {
		return usage("缺少参数")
	}
	if err := json.Unmarshal(req.Params, v); err != nil {
		return usage("参数格式错误：" + err.Error())
	}
	return nil
}

// RegisterControl adds the review methods to loomd serve's control socket.
func (s *Service) RegisterControl(c *control.Server) {
	c.Handle(MethodOpen, func(ctx context.Context, req control.Request) (any, error) {
		var p OpenParams
		if err := params(req, &p); err != nil {
			return nil, err
		}
		res, err := s.ctlOpen(ctx, req, p)
		return res, asControl(err)
	})
	c.Handle(MethodReply, func(ctx context.Context, req control.Request) (any, error) {
		var p ReplyParams
		if err := params(req, &p); err != nil {
			return nil, err
		}
		if !ValidNoteID(p.ID) {
			return nil, usage("讨论串 id 不合法：" + p.ID)
		}
		allowed, bound, err := s.callerWorkspaces(ctx, req)
		if err != nil {
			return nil, asControlFailed(err)
		}
		n, err := s.Notes.Get(p.ID)
		if err != nil {
			return nil, asControl(err)
		}
		var ws workspace.Workspace
		if bound {
			found := false
			for _, cand := range allowed {
				if noteInWS(cand, n) == nil {
					ws, found = cand, true
					break
				}
			}
			if !found {
				return nil, &control.Error{Msg: "讨论串不存在或不在当前工作区内", Code: control.CodeFailed}
			}
		} else {
			list, lerr := s.WS.List()
			if lerr != nil {
				return nil, &control.Error{Msg: lerr.Error(), Code: control.CodeFailed}
			}
			found := false
			for _, cand := range list {
				if noteInWS(cand, n) == nil {
					ws, found = cand, true
					break
				}
			}
			if !found {
				return nil, &control.Error{Msg: "讨论串不存在或不在任何 Argo 工作区内", Code: control.CodeFailed}
			}
		}
		author := AgentAuthor(req.Run)
		if req.Run == "" {
			author = "agent:unknown"
		}
		n, err = s.Notes.Reply(p.ID, author, cliName(req.Run), p.Body)
		if err != nil {
			return nil, asControl(err)
		}
		s.notify(ws.ID, n.Repo, n.ID, "replied")
		if req.Run != "" && s.OnAgentReply != nil {
			s.OnAgentReply(req.Run, n)
		}
		return n, nil
	})
	c.Handle(MethodList, func(ctx context.Context, req control.Request) (any, error) {
		var p ListParams
		if err := params(req, &p); err != nil {
			return nil, err
		}
		list, err := s.ctlList(ctx, req, p)
		return list, asControl(err)
	})
	c.Handle(MethodComment, func(ctx context.Context, req control.Request) (any, error) {
		var p CommentParams
		if err := params(req, &p); err != nil {
			return nil, err
		}
		n, err := s.ctlComment(ctx, req, p)
		return n, asControl(err)
	})
}

func resolveRepoParam(repo, cwd string) (string, error) {
	if repo == "" || filepath.IsAbs(repo) {
		return repo, nil
	}
	if !filepath.IsAbs(cwd) {
		return "", usage("使用相对 --repo 路径时，cwd 必须是绝对路径")
	}
	return filepath.Join(cwd, repo), nil
}

func (s *Service) workspaceContaining(path string) (workspace.Workspace, bool, error) {
	if path == "" {
		return workspace.Workspace{}, false, nil
	}
	list, err := s.WS.List()
	if err != nil {
		return workspace.Workspace{}, false, err
	}
	for _, ws := range list {
		if _, err := ws.Resolve(path); err == nil {
			return ws, true, nil
		}
	}
	return workspace.Workspace{}, false, nil
}

func (s *Service) ctlList(ctx context.Context, req control.Request, p ListParams) ([]Note, error) {
	repo, err := resolveRepoParam(p.Repo, p.CWD)
	if err != nil {
		return nil, err
	}
	path := firstNonEmpty(repo, p.CWD)
	ws, top, err := s.findWorkspaceForRequest(ctx, req, path)
	if err != nil {
		return nil, err
	}
	return s.listNotes(ctx, ws, top, "", p.Open)
}

func (s *Service) ctlOpen(ctx context.Context, req control.Request, p OpenParams) (OpenResult, error) {
	var err error
	if p.Repo, err = resolveRepoParam(p.Repo, p.CWD); err != nil {
		return OpenResult{}, err
	}
	path := firstNonEmpty(p.Repo, p.CWD)
	if p.MR != "" {
		_, ref, err := s.parseMR(p.MR)
		if err != nil {
			return OpenResult{}, err
		}
		allowed, bound, err := s.callerWorkspaces(ctx, req)
		if err != nil {
			return OpenResult{}, asControlFailed(err)
		}
		var ws workspace.Workspace
		repo := ""
		if bound {
			if p.Repo != "" {
				matched := false
				for _, cand := range allowed {
					if top, err := repoIn(cand, p.Repo); err == nil {
						ws, repo, matched = cand, top, true
						break
					}
				}
				if !matched {
					return OpenResult{}, usage("该路径不在 Agent 所属的 Argo 工作区内：" + p.Repo)
				}
			} else {
				ws = pickBoundWorkspace(allowed, p.CWD)
			}
		} else {
			var top string
			ws, top, err = s.findWorkspace("", path)
			if err != nil && p.Repo != "" {
				return OpenResult{}, usage(err.Error())
			}
			if err != nil { // cwd outside every workspace: unbound caller falls back to the first workspace
				list, lerr := s.WS.List()
				if lerr != nil || len(list) == 0 {
					return OpenResult{}, usage(err.Error())
				}
				ws, top = list[0], ""
			}
			if p.Repo != "" {
				repo = top
			}
		}
		mr, err := s.openMR(ctx, ws, ref, repo, p.Fetch)
		if err != nil {
			return OpenResult{}, err
		}
		ev := Event{Type: "open", WS: ws.ID, Repo: mr.Repo, Spec: mr.Spec, Title: firstNonEmpty(p.Title, mr.Info.Title), MR: &mr, From: fromRun(req.Run)}
		if err := s.open(ctx, req, ev); err != nil {
			return OpenResult{}, err
		}
		return OpenResult{WS: ws.ID, Repo: mr.Repo, Spec: mr.Spec, MR: ref.URL, NeedFetch: mr.NeedFetch}, nil
	}
	ws, top, err := s.findWorkspaceForRequest(ctx, req, path)
	if err != nil {
		return OpenResult{}, err
	}
	spec := Spec{Kind: KindWorktree, Base: p.Base, Head: p.Head, Mode: p.Mode}
	switch {
	case p.Head != "":
		spec.Kind = KindRefs
		if spec.Base == "" {
			if spec.Base, err = DefaultBase(ctx, top); err != nil {
				return OpenResult{}, err
			}
		}
	case p.Base != "" || p.Mode != "":
		spec.Kind = KindBranch
	}
	if _, err := s.resolve(ctx, top, spec); err != nil { // refuse bad refs before bothering the client
		return OpenResult{}, err
	}
	ev := Event{Type: "open", WS: ws.ID, Repo: top, Spec: &spec, Title: p.Title, From: fromRun(req.Run)}
	if err := s.open(ctx, req, ev); err != nil {
		return OpenResult{}, err
	}
	return OpenResult{WS: ws.ID, Repo: top, Spec: &spec}, nil
}

func (s *Service) ctlComment(ctx context.Context, req control.Request, p CommentParams) (Note, error) {
	if req.Run == "" {
		return Note{}, usage("review comment 只能在 Argo 启动的 Agent 里使用（缺少 LOOM_RUN_ID）")
	}
	var err error
	if p.Repo, err = resolveRepoParam(p.Repo, p.CWD); err != nil {
		return Note{}, err
	}
	in := NewNote{Path: p.Path, Side: p.Side, StartLine: p.StartLine, EndLine: p.EndLine, Body: p.Body}
	if in.EndLine == 0 {
		in.EndLine = in.StartLine
	}
	var ws workspace.Workspace
	var top string
	if p.MR != "" {
		_, ref, err := s.parseMR(p.MR)
		if err != nil {
			return Note{}, err
		}
		var bound bool
		ws, bound, err = s.runWorkspace(req.Run)
		if err != nil {
			return Note{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		repo := ""
		if bound {
			if p.Repo != "" {
				top, err := repoIn(ws, p.Repo)
				if err != nil {
					return Note{}, usage("该路径不在 Agent 所属的 Argo 工作区内：" + p.Repo)
				}
				repo = top
			}
		} else if p.Repo != "" {
			ws, repo, err = s.findWorkspace("", p.Repo)
			if err != nil {
				return Note{}, usage(err.Error())
			}
		} else {
			ws, _, err = s.findWorkspace("", p.CWD)
			if err != nil {
				var ok bool
				if ws, ok, err = s.workspaceContaining(p.CWD); err != nil {
					return Note{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
				}
				if !ok {
					return Note{}, usage("当前目录不在 Argo 工作区内，请用 --repo 指定 MR 的本地检出")
				}
			}
		}
		mr, err := s.openMR(ctx, ws, ref, repo, false)
		if err != nil {
			return Note{}, err
		}
		if mr.Repo == "" || mr.Spec == nil {
			return Note{}, usage("本地没有这个 MR 的检出或提交（先在界面里「拉取 MR 提交」）")
		}
		top = mr.Repo
		in.MR, in.MRHead = ref.URL, mr.Spec.Head
		in.Ref = mr.Spec.Head
		if in.Side == SideOld {
			c, err := Resolve(ctx, top, *mr.Spec)
			if err != nil {
				return Note{}, err
			}
			in.Ref = c.Base
		}
	} else {
		path := firstNonEmpty(p.Repo, p.CWD)
		ws, top, err = s.findWorkspace(req.Run, path)
		if err != nil {
			return Note{}, usage(err.Error())
		}
		if in.Side == SideOld {
			in.Ref = "HEAD" // old side of the uncommitted changes
		}
	}
	cwd := p.CWD
	if p.MR != "" {
		cwd = top // MR paths are the MR's repository paths
	}
	rel, err := relToRepo(top, cwd, in.Path)
	if err != nil && p.MR == "" && p.Repo != "" && in.Path != "" && !filepath.IsAbs(in.Path) {
		rel, err = relToRepo(top, top, in.Path)
	}
	if err != nil {
		return Note{}, err
	}
	in.Path = rel
	return s.createNote(ctx, ws, top, in, AgentAuthor(req.Run), cliName(req.Run))
}

// relToRepo turns an Agent's path (absolute, or relative to its cwd) into
// a path relative to the repository top level.
func relToRepo(top, cwd, p string) (string, error) {
	if p == "" {
		return "", usage("缺少 --path")
	}
	if !filepath.IsAbs(p) {
		if cwd == "" {
			return "", usage("相对路径需要当前目录")
		}
		p = filepath.Join(cwd, p)
	}
	p = filepath.Clean(p)
	// Resolve the directory part so a symlinked checkout path still matches.
	if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		p = filepath.Join(dir, filepath.Base(p))
	}
	rel, err := filepath.Rel(top, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", usage("文件不在仓库 " + top + " 内：" + p)
	}
	return rel, nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// fromRun names the Agent behind a control call, "" for a plain shell.
func fromRun(run string) string {
	if run == "" {
		return ""
	}
	return AgentAuthor(run)
}

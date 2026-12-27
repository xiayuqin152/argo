package server

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/paths"
	"loom/internal/skills"
)

func builtinSkill() (skills.Package, error) {
	files, err := argocli.SkillFiles()
	if err != nil {
		return skills.Package{}, err
	}
	return skills.FromFiles("argo-cli", "internal/argocli (内嵌)", files)
}

func skillStore() (skills.Store, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return skills.Store{}, err
	}
	return skills.Store{Dir: filepath.Join(dir, "skills")}, nil
}

type skillProfileHome struct {
	Name    string               `json:"name"`
	Home    string               `json:"home"`
	Source  providers.HomeSource `json:"source"`
	Visible bool                 `json:"visible"`
}

// Selection is explicit. No request enumerates other CLIs, profile homes or
// workspace roots. Shared .agents skills are a separate selectable target.
func (s *Server) skillTarget(t skills.Target) (skills.Target, []string, []skillProfileHome, error) {
	if t.Scope == "builtin" {
		return skills.Target{Scope: "builtin", CLI: "all", Root: "internal/argocli"}, []string{}, []skillProfileHome{}, nil
	}
	if t.CLI != "claude" && t.CLI != "codex" && t.CLI != "agents" && t.CLI != "gemini" {
		return t, nil, nil, invalid("请选择 CLI：claude、codex、gemini 或 agents（共享）")
	}
	profiles, err := providers.Profiles()
	if err != nil {
		return t, nil, nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return t, nil, nil, err
	}
	cliHome := filepath.Join(home, "."+t.CLI)
	if t.CLI == "claude" && os.Getenv("CLAUDE_CONFIG_DIR") != "" {
		cliHome = os.Getenv("CLAUDE_CONFIG_DIR")
	}
	if t.CLI == "codex" && os.Getenv("CODEX_HOME") != "" {
		cliHome = os.Getenv("CODEX_HOME")
	}
	compareHome := cliHome
	if t.CLI != "agents" {
		var source providers.HomeSource
		compareHome, source = providers.EffectiveHome(model.Profile{Engine: t.CLI, Command: t.CLI})
		if source == providers.HomeSourceUnknown {
			return t, nil, nil, providers.EffectiveHomeError(model.Profile{Engine: t.CLI, Command: t.CLI})
		}
	}
	if t.Profile != "" {
		var selected *model.Profile
		for i := range profiles {
			if profiles[i].Name == t.Profile {
				selected = &profiles[i]
				break
			}
		}
		if selected == nil || providers.SkillCLI(*selected) != t.CLI {
			return t, nil, nil, invalid("所选 CLI 配置不属于该 CLI")
		}
		var source providers.HomeSource
		compareHome, source = providers.EffectiveHome(*selected)
		if source == providers.HomeSourceUnknown {
			return t, nil, nil, invalid("%s", providers.EffectiveHomeError(*selected))
		}
		if selected.NativeHome != "" {
			cliHome = selected.NativeHome
		}
	}
	used := []string{}
	profileHomes := []skillProfileHome{}
	switch t.Scope {
	case "global":
		t.WS = ""
		t.Root = filepath.Join(cliHome, "skills")
	case "workspace":
		ws, err := s.workspaceOf(t.WS)
		if err != nil {
			return t, nil, nil, err
		}
		found := false
		for _, root := range ws.Roots {
			if root.Path == t.Root {
				found = true
				break
			}
		}
		if !found {
			return t, nil, nil, invalid("请选择该工作区内的一个目录")
		}
		t.Root = filepath.Join(t.Root, "."+t.CLI, "skills")
	default:
		return t, nil, nil, invalid("请选择 builtin、global 或 workspace 范围")
	}
	// The scope determines the selected path. Never accept a caller override
	// of the path retained for redirect checks and review display.
	t.RequestedRoot = ""
	t, err = skills.ResolveTarget(t)
	if err != nil {
		return t, nil, nil, invalid("%s", err)
	}
	for _, p := range profiles {
		cli := providers.SkillCLI(p)
		matchingCLI := cli == t.CLI || t.CLI == "agents" && (cli == "codex" || cli == "gemini")
		if !matchingCLI {
			continue
		}
		native, source := providers.EffectiveHome(p)
		if source == providers.HomeSourceUnknown {
			continue
		}
		visible := t.Scope == "workspace" || t.CLI == "agents" || paths.SameDir(native, compareHome)
		profileHomes = append(profileHomes, skillProfileHome{Name: p.Name, Home: native, Source: source, Visible: visible})
		if visible {
			used = append(used, p.Name)
		}
	}
	sort.Strings(used)
	sort.Slice(profileHomes, func(i, j int) bool { return profileHomes[i].Name < profileHomes[j].Name })
	return t, used, profileHomes, nil
}

func skillQuery(r *http.Request) skills.Target {
	q := r.URL.Query()
	return skills.Target{Scope: q.Get("scope"), CLI: q.Get("cli"), WS: q.Get("ws"), Root: q.Get("root"), Profile: q.Get("profile")}
}

func detectedArgoCLITargets() ([]skills.ArgoCLITarget, []skills.ArgoCLIProblem, error) {
	profiles, err := providers.Profiles()
	if err != nil {
		return nil, nil, err
	}
	targets, problems := skills.ArgoCLITargets(profiles)
	return targets, problems, nil
}

func missingArgoCLITargets() ([]skills.ArgoCLITarget, []skills.ArgoCLIProblem, error) {
	all, problems, err := detectedArgoCLITargets()
	if err != nil {
		return nil, nil, err
	}
	missing := []skills.ArgoCLITarget{}
	for _, target := range all {
		if target.Missing {
			missing = append(missing, target)
		}
	}
	return missing, problems, nil
}

func (s *Server) listMissingArgoCLI(w http.ResponseWriter, r *http.Request) {
	missing, problems, err := missingArgoCLITargets()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"targets": missing, "problems": problems})
}

func (s *Server) previewArgoCLI(w http.ResponseWriter, r *http.Request) {
	if err := decodeStrict(r, 1<<20, &struct{}{}); err != nil {
		fail(w, err)
		return
	}
	missing, problems, err := missingArgoCLITargets()
	if err != nil {
		fail(w, err)
		return
	}
	store, err := skillStore()
	if err != nil {
		fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	reviews := []skills.Review{}
	for _, target := range missing {
		review, err := store.Prepare(ctx, target.Target, "argo-cli", skills.Source{Kind: "builtin"}, builtinSkill, false)
		if err != nil {
			fail(w, err)
			return
		}
		reviews = append(reviews, review)
	}
	writeJSON(w, 200, map[string]any{"reviews": reviews, "problems": problems})
}

func (s *Server) listSkills(w http.ResponseWriter, r *http.Request) {
	t, used, profileHomes, err := s.skillTarget(skillQuery(r))
	if err != nil {
		fail(w, err)
		return
	}
	list := []skills.Package{}
	if t.Scope == "builtin" {
		p, err := builtinSkill()
		if err != nil {
			fail(w, err)
			return
		}
		list = append(list, p)
	} else {
		entries, err := os.ReadDir(t.Root)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			fail(w, err)
			return
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if !e.IsDir() && e.Type()&os.ModeSymlink == 0 {
				continue
			}
			dir := filepath.Join(t.Root, e.Name())
			p := skills.Package{Name: e.Name(), Source: dir, Files: []skills.File{}, Profiles: used}
			if e.Type()&os.ModeSymlink != 0 {
				p.Problem = "链接目录：请显式选择其真实路径作为来源预览"
			} else {
				var inspectErr error
				p, inspectErr = skills.Inspect(dir)
				if inspectErr != nil {
					p = skills.Package{Name: e.Name(), Source: dir, Problem: inspectErr.Error(), Files: []skills.File{}}
				}
				p.Profiles = used
			}
			list = append(list, p)
		}
	}
	writeJSON(w, 200, map[string]any{"target": t, "skills": list, "profiles": used, "profileHomes": profileHomes})
}

func (s *Server) showSkill(w http.ResponseWriter, r *http.Request) {
	t, used, profileHomes, err := s.skillTarget(skillQuery(r))
	if err != nil {
		fail(w, err)
		return
	}
	var p skills.Package
	if t.Scope == "builtin" {
		if r.URL.Query().Get("name") != "argo-cli" {
			fail(w, invalid("未知内置技能"))
			return
		}
		p, err = builtinSkill()
	} else {
		p, err = skills.Current(t, r.URL.Query().Get("name"))
	}
	if err != nil {
		fail(w, invalid("%s", err))
		return
	}
	if p.Version == "" {
		fail(w, fs.ErrNotExist)
		return
	}
	p.Profiles = used
	history := []skills.Record{}
	if t.Scope != "builtin" {
		store, err := skillStore()
		if err != nil {
			fail(w, err)
			return
		}
		history, err = store.History(t, p.Name)
		if err != nil {
			fail(w, err)
			return
		}
	}
	if file := r.URL.Query().Get("content"); file != "" {
		skillJSONContent(w, p, file)
		return
	}
	if file := r.URL.Query().Get("file"); file != "" {
		serveSkillContent(w, r, p, file)
		return
	}
	writeJSON(w, 200, map[string]any{"target": t, "skill": p, "history": history, "profileHomes": profileHomes})
}

func serveSkillContent(w http.ResponseWriter, r *http.Request, p skills.Package, file string) {
	b, err := p.Content(file)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, filepath.Base(file), time.Time{}, strings.NewReader(string(b)))
}

func skillJSONContent(w http.ResponseWriter, p skills.Package, file string) {
	b, err := p.Content(file)
	if err != nil {
		fail(w, err)
		return
	}
	for _, f := range p.Files {
		if f.Path == file && f.Binary {
			writeJSON(w, 200, map[string]any{"path": file, "binary": true, "size": f.Size})
			return
		}
	}
	writeJSON(w, 200, map[string]any{"path": file, "binary": false, "content": string(b)})
}

type skillPreviewRequest struct {
	Target skills.Target `json:"target"`
	Name   string        `json:"name"`
	Source skills.Source `json:"source"`
}

func (s *Server) previewSkill(w http.ResponseWriter, r *http.Request)  { s.prepareSkill(w, r, false) }
func (s *Server) rollbackSkill(w http.ResponseWriter, r *http.Request) { s.prepareSkill(w, r, true) }
func (s *Server) prepareSkill(w http.ResponseWriter, r *http.Request, rollback bool) {
	var req skillPreviewRequest
	if err := decodeStrict(r, 1<<20, &req); err != nil {
		fail(w, err)
		return
	}
	t, _, _, err := s.skillTarget(req.Target)
	if err != nil {
		fail(w, err)
		return
	}
	if t.Scope == "builtin" {
		fail(w, invalid("内置技能只读，请选择安装目标"))
		return
	}
	store, err := skillStore()
	if err != nil {
		fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	review, err := store.Prepare(ctx, t, req.Name, req.Source, builtinSkill, rollback)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, review)
}

func (s *Server) readSkillReview(w http.ResponseWriter, r *http.Request) {
	store, err := skillStore()
	if err != nil {
		fail(w, err)
		return
	}
	review, err := store.ReadReview(r.PathValue("review"))
	if err != nil {
		fail(w, err)
		return
	}
	if file := r.URL.Query().Get("content"); file != "" {
		skillJSONContent(w, review.Package, file)
		return
	}
	if file := r.URL.Query().Get("file"); file != "" {
		serveSkillContent(w, r, review.Package, file)
		return
	}
	writeJSON(w, 200, review)
}

type argoCLIInstallFailure struct {
	Review string `json:"review"`
	Root   string `json:"root"`
	Error  string `json:"error"`
}

func (s *Server) installArgoCLI(store skills.Store, ids []string) (map[string]any, error) {
	all, _, err := detectedArgoCLITargets()
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, target := range all {
		allowed[target.Target.Root] = true
	}
	reviews := make([]skills.Review, len(ids))
	for i, id := range ids {
		review, err := store.ReadReview(id)
		if err != nil {
			return nil, err
		}
		if review.Name != "argo-cli" || review.Action != "install" || review.Source.Kind != "builtin" || review.Target.Scope != "global" || !allowed[review.Target.Root] {
			return nil, invalid("批量安装只接受检测到的 CLI 目录的内置 argo-cli 预览")
		}
		reviews[i] = review
	}
	records := []skills.Record{}
	failures := []argoCLIInstallFailure{}
	for _, review := range reviews {
		record, err := store.Apply(review.ID)
		if err != nil {
			failures = append(failures, argoCLIInstallFailure{Review: review.ID, Root: review.Target.Root, Error: err.Error()})
			continue
		}
		records = append(records, record)
	}
	return map[string]any{"records": records, "failures": failures}, nil
}

func (s *Server) installSkill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Review  string   `json:"review"`
		Reviews []string `json:"reviews,omitempty"`
	}
	if err := decodeStrict(r, 1<<20, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Review != "" && len(req.Reviews) != 0 {
		fail(w, invalid("单次安装与批量安装不能同时提交"))
		return
	}
	store, err := skillStore()
	if err != nil {
		fail(w, err)
		return
	}
	if len(req.Reviews) != 0 {
		result, err := s.installArgoCLI(store, req.Reviews)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, result)
		return
	}
	record, err := store.Apply(req.Review)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, record)
}

type skillUninstallRequest struct {
	Target skills.Target `json:"target"`
	Name   string        `json:"name"`
}

// uninstallSkill deletes one installed skill. It is a destructive operation:
// the CLI transport gate must keep it at the confirmation tier (see
// argocli.JSONRoutes / the agent-capability routing tiers).
func (s *Server) uninstallSkill(w http.ResponseWriter, r *http.Request) {
	var req skillUninstallRequest
	if err := decodeStrict(r, 1<<20, &req); err != nil {
		fail(w, err)
		return
	}
	t, _, _, err := s.skillTarget(req.Target)
	if err != nil {
		fail(w, err)
		return
	}
	if t.Scope == "builtin" {
		fail(w, invalid("内置技能只读，不能卸载"))
		return
	}
	store, err := skillStore()
	if err != nil {
		fail(w, err)
		return
	}
	record, err := store.Uninstall(t, req.Name)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, record)
}

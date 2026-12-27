package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"

	"loom/internal/quickcommands"
)

// `argo-cli recipe` reuses the existing quick-commands store and the
// POST /api/agents launch path: it never injects into a running session.
// Template variables render from workspace context; {selection} and {file}
// have no meaning outside the Argo page, so a recipe using them fails here
// with the missing names instead of starting with a silent blank.
const argoRecipeHelp = `argo-cli recipe list [--workspace ID] [--json]
argo-cli recipe run <id|名称> [--workspace ID] [--cwd 目录] [--context CTX] [--json]

  list   列出可作为配方的 Agent 启动项（含模板变量与作用域）
  run    渲染配方变量后启动一个新 Agent；变量缺失时直接报错，不静默留空
         （{selection}、{file} 只能在 Argo 页面里运行）
`

// recipeUsage keeps flag errors on the recipe command's own usage line.
func recipeUsage(format string, args ...any) error {
	return usageError(fmt.Errorf("%s（argo-cli recipe --help）", fmt.Sprintf(format, args...)))
}

func argoRecipe(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(stdout, argoRecipeHelp)
		return err
	}
	switch args[0] {
	case "list":
		return argoRecipeList(args[1:], stdout, stderr)
	case "run":
		return argoRecipeRun(args[1:], stdin, stdout, stderr)
	default:
		return usageError(fmt.Errorf("未知 recipe 子命令 %s；运行 argo-cli recipe --help", args[0]))
	}
}

// recipeWorkspace resolves the workspace id: an explicit flag wins, else the
// trusted session context (LOOM_RUN_ID/LOOM_TERMINAL_ID) supplies it. When
// required is false, an unbound session returns "", nil.
func recipeWorkspace(flagValue string, required bool) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	var current map[string]any
	if err := argoControl("cli.context", nil, &current); err != nil {
		return "", err
	}
	ws, _ := current["workspace"].(string)
	if ws == "" && required {
		return "", fmt.Errorf("当前未绑定工作区；用 --workspace ID 指定，或先运行 argo-cli workspace list 查看")
	}
	return ws, nil
}

type recipeRoot struct {
	Path string `json:"path"`
	Git  *struct {
		Branch string `json:"branch"`
	} `json:"git"`
}

type recipeWorkspaceView struct {
	ID        string       `json:"id"`
	ProjectID string       `json:"projectId"`
	Name      string       `json:"name"`
	Path      string       `json:"path"`
	Roots     []recipeRoot `json:"roots"`
}

func argoRecipeList(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo-cli recipe list", flag.ContinueOnError)
	f.SetOutput(stderr)
	wsID := f.String("workspace", "", "工作区 ID")
	asJSON := f.Bool("json", false, "JSON")
	pos, err := parseInterleaved(f, args, recipeUsage)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, argoRecipeHelp)
		}
		return err
	}
	if len(pos) != 0 {
		return usageError(fmt.Errorf("用法：argo-cli recipe list [--workspace ID] [--json]"))
	}
	ws, err := recipeWorkspace(*wsID, false)
	if err != nil {
		return err
	}
	global, project, _, err := loadRecipeLists(ws)
	if err != nil {
		return err
	}
	type row struct {
		ID      string   `json:"id"`
		Name    string   `json:"name"`
		Scope   string   `json:"scope"`
		CLI     string   `json:"cli"`
		Prompt  string   `json:"prompt"`
		Vars    []string `json:"vars"`
		HasVars bool     `json:"hasVars"`
	}
	rows := make([]row, 0, len(global)+len(project))
	add := func(scope string, items []quickcommands.Item) {
		for _, it := range items {
			if it.Kind != quickcommands.KindAgent {
				continue
			}
			vars, _ := quickcommands.ExtractVars(it.Prompt)
			rows = append(rows, row{ID: it.ID, Name: it.Name, Scope: scope, CLI: it.CLI, Prompt: it.Prompt, Vars: vars, HasVars: len(vars) > 0})
		}
	}
	add("project", project)
	add("global", global)
	if *asJSON {
		return uiPrintJSON(stdout, rows)
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(stdout, "没有配方。在 Argo 设置页「常用命令」里新建一个「启动 Agent」并在开场 prompt 使用 {branch} 等变量。")
		return err
	}
	for _, r := range rows {
		scope := "全局"
		if r.Scope == "project" {
			scope = "项目"
		}
		vars := ""
		if r.HasVars {
			vars = " 变量: " + strings.Join(r.Vars, ", ")
		}
		fmt.Fprintf(stdout, "%s  %s  [%s · %s]%s\n", r.ID, r.Name, scope, r.CLI, vars)
	}
	return nil
}

// loadRecipeLists reads the global list and, when a workspace is resolvable,
// its Project's list. A missing workspace id (outside a session) returns only
// the global list.
func loadRecipeLists(wsID string) (global, project []quickcommands.Item, ws *recipeWorkspaceView, err error) {
	path := "/api/quick-commands"
	if wsID != "" {
		// There is no single-workspace GET route: workspace show filters the
		// list client side, so recipe does the same.
		raw, e := argoRequest("GET", "/api/workspaces", nil)
		if e != nil {
			return nil, nil, nil, e
		}
		var views []recipeWorkspaceView
		if e := json.Unmarshal(raw, &views); e != nil {
			return nil, nil, nil, e
		}
		for i := range views {
			if views[i].ID == wsID {
				ws = &views[i]
				break
			}
		}
		if ws == nil {
			return nil, nil, nil, fmt.Errorf("找不到工作区 %s", wsID)
		}
		if ws.ProjectID != "" {
			path = "/api/quick-commands?projectId=" + url.QueryEscape(ws.ProjectID)
		}
	}
	raw, err := argoRequest("GET", path, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	var list struct {
		Global  []quickcommands.Item `json:"global"`
		Project []quickcommands.Item `json:"project"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, nil, nil, err
	}
	return list.Global, list.Project, ws, nil
}

func argoRecipeRun(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo-cli recipe run", flag.ContinueOnError)
	f.SetOutput(stderr)
	wsID := f.String("workspace", "", "工作区 ID")
	cwd := f.String("cwd", "", "启动目录（默认工作区目录）")
	contextName := f.String("context", "", "终端上下文（默认 root:<cwd>）")
	asJSON := f.Bool("json", false, "JSON")
	pos, err := parseInterleaved(f, args, recipeUsage)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, argoRecipeHelp)
		}
		return err
	}
	if len(pos) != 1 {
		return usageError(fmt.Errorf("用法：argo-cli recipe run <id|名称> [--workspace ID] [--cwd 目录] [--context CTX] [--json]"))
	}
	picked := pos[0]
	ws, err := recipeWorkspace(*wsID, true)
	if err != nil {
		return err
	}
	global, project, view, err := loadRecipeLists(ws)
	if err != nil {
		return err
	}
	if view == nil {
		return fmt.Errorf("找不到工作区 %s", ws)
	}
	item, err := pickRecipe(picked, global, project)
	if err != nil {
		return err
	}
	dir := *cwd
	if dir == "" {
		dir = view.Path
	}
	values, err := recipeValues(view, dir)
	if err != nil {
		return err
	}
	prompt, missing, err := quickcommands.RenderRecipe(item.Prompt, values)
	if err != nil {
		if quickcommands.IsRecipeMissing(err) {
			return &cliRecipeError{names: missing}
		}
		return err
	}
	ctx := *contextName
	if ctx == "" {
		ctx = "root:" + dir
	}
	body := map[string]any{
		"ws":      view.ID,
		"cwd":     dir,
		"context": ctx,
		"profile": item.CLI,
		"prompt":  prompt,
	}
	res, err := argoRequest("POST", "/api/agents", body)
	if err != nil {
		return err
	}
	if *asJSON {
		return argoPrint(stdout, res)
	}
	var started struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	_ = json.Unmarshal(res, &started)
	fmt.Fprintf(stdout, "已启动 %s（%s），开场 prompt 已按配方渲染\n", started.Title, started.ID)
	return nil
}

// pickRecipe matches one agent item by id first, then by unique name across
// the Project and global lists. A name shared by both is ambiguous.
func pickRecipe(picked string, global, project []quickcommands.Item) (quickcommands.Item, error) {
	var byName []quickcommands.Item
	for _, list := range [][]quickcommands.Item{project, global} {
		for _, it := range list {
			if it.Kind != quickcommands.KindAgent {
				continue
			}
			if it.ID == picked {
				return it, nil
			}
			if it.Name == picked {
				byName = append(byName, it)
			}
		}
	}
	switch len(byName) {
	case 0:
		return quickcommands.Item{}, fmt.Errorf("没有名为 %s 的配方；运行 argo-cli recipe list 查看", picked)
	case 1:
		return byName[0], nil
	default:
		return quickcommands.Item{}, fmt.Errorf("名称 %s 同时匹配全局和项目配方，请改用 id（argo-cli recipe list）", picked)
	}
}

// recipeValues fills the variables a shell session can know. {selection} and
// {file} are deliberately absent: only the Argo page has a terminal selection
// or an editor, so their render fails with the missing names.
func recipeValues(view *recipeWorkspaceView, cwd string) (map[string]string, error) {
	values := map[string]string{quickcommands.VarWorkspace: view.Name}
	root := rootFor(view, cwd)
	if root != nil {
		if root.Git != nil && root.Git.Branch != "" {
			values[quickcommands.VarBranch] = root.Git.Branch
		}
		mr, err := recipeMR(view.ID, root.Path)
		if err != nil {
			return nil, err
		}
		if mr != "" {
			values[quickcommands.VarMR] = mr
		}
	}
	return values, nil
}

// rootFor picks the workspace root containing cwd, else the first root.
func rootFor(view *recipeWorkspaceView, cwd string) *recipeRoot {
	if len(view.Roots) == 0 {
		return nil
	}
	for i := range view.Roots {
		r := &view.Roots[i]
		if r.Path == cwd || strings.HasPrefix(cwd, strings.TrimSuffix(r.Path, "/")+"/") {
			return r
		}
	}
	return &view.Roots[0]
}

// recipeMR reads the root's MR link through the same badge endpoint the page
// uses. A repository without a remote or an open MR returns "" so the
// variable is reported missing rather than fabricated.
func recipeMR(wsID, root string) (string, error) {
	raw, err := argoRequest("GET", "/api/ext/mr/badge?ws="+url.QueryEscape(wsID)+"&root="+url.QueryEscape(root), nil)
	if err != nil {
		// The MR badge extension is optional; when its route is absent the
		// {mr} variable simply has no value instead of breaking every recipe.
		if strings.Contains(err.Error(), "HTTP 404") {
			return "", nil
		}
		return "", err
	}
	var badge struct {
		MR *struct {
			URL string `json:"url"`
		} `json:"mr"`
	}
	if err := json.Unmarshal(raw, &badge); err != nil {
		return "", err
	}
	if badge.MR != nil {
		return badge.MR.URL, nil
	}
	return "", nil
}

type cliRecipeError struct{ names []string }

func (e *cliRecipeError) Error() string {
	parts := make([]string, len(e.names))
	for i, n := range e.names {
		parts[i] = "{" + n + "}"
	}
	return "配方变量缺失：" + strings.Join(parts, "、") + "。{selection}、{file} 只能在 Argo 页面里运行；请在页面从命令面板或 ＋ 菜单启动，或改用不含这些变量的配方。"
}

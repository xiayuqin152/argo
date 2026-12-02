package server

// Quick commands and launch presets (docs/api.md v1.30): the user's reusable
// shell lines, Agent launches and messages for the current Agent (FT6-01),
// stored in Argo's state directory. A command
// is global or belongs to one Project (every Workspace of the Project shares
// it). Execution itself stays in the page: a shell line goes through the
// existing terminal input path, a new terminal through POST /api/terminals,
// and an Agent through POST /api/agents with an optional opening prompt that
// is delivered by the existing first-message path (Deliver, v1.22 #6).

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"loom/internal/quickcommands"
	"loom/internal/workspace"
)

const (
	quickNameMax    = 80
	quickCommandMax = 16 << 10
	quickPromptMax  = 64 << 10
)

func (s *Server) registerQuickCommands(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/quick-commands", s.listQuickCommands)
	mux.HandleFunc("POST /api/quick-commands", s.createQuickCommand)
	mux.HandleFunc("PUT /api/quick-commands/order", s.reorderQuickCommands)
	mux.HandleFunc("POST /api/quick-commands/restore", s.restoreQuickCommand)
	mux.HandleFunc("PUT /api/quick-commands/{id}", s.updateQuickCommand)
	mux.HandleFunc("DELETE /api/quick-commands/{id}", s.deleteQuickCommand)
}

type quickCommandBody struct {
	Scope       string             `json:"scope"`
	ProjectID   string             `json:"projectId"`
	Name        *string            `json:"name"`
	Kind        *string            `json:"kind"`
	Command     *string            `json:"command"`
	AppendEnter *bool              `json:"appendEnter"`
	CLI         *string            `json:"cli"`
	Prompt      *string            `json:"prompt"`
	Text        *string            `json:"text"`
	CWD         *quickcommands.CWD `json:"cwd"`
	Target      *string            `json:"target"`
}

// quickProject validates an explicit scope. "" names the global list; a
// project scope must name an existing Project (404 otherwise).
func (s *Server) quickProject(scope, projectID string) (string, error) {
	scope = strings.TrimSpace(scope)
	projectID = strings.TrimSpace(projectID)
	if scope == "" {
		if projectID == "" {
			return "", nil
		}
		scope = "project"
	}
	switch scope {
	case "global":
		if projectID != "" {
			return "", invalid("全局命令不能指定项目")
		}
		return "", nil
	case "project":
		if projectID == "" {
			return "", invalid("项目命令需要 projectId")
		}
		if _, err := s.WS.GetProject(projectID); err != nil {
			return "", err
		}
		return projectID, nil
	default:
		return "", invalid("scope 只能是 global 或 project")
	}
}

func (s *Server) listQuickCommands(w http.ResponseWriter, r *http.Request) {
	projectID := r.URL.Query().Get("projectId")
	if projectID != "" {
		if _, err := s.WS.GetProject(projectID); err != nil {
			fail(w, err)
			return
		}
	}
	global, project, err := s.quick.List(projectID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Global  []quickcommands.Item `json:"global"`
		Project []quickcommands.Item `json:"project"`
	}{global, project})
}

func applyQuickBody(it *quickcommands.Item, body quickCommandBody) {
	if body.Name != nil {
		it.Name = *body.Name
	}
	if body.Kind != nil {
		it.Kind = *body.Kind
	}
	if body.Command != nil {
		it.Command = *body.Command
	}
	if body.AppendEnter != nil {
		it.AppendEnter = *body.AppendEnter
	}
	if body.CLI != nil {
		it.CLI = *body.CLI
	}
	if body.Prompt != nil {
		it.Prompt = *body.Prompt
	}
	if body.Text != nil {
		it.Text = *body.Text
	}
	if body.CWD != nil {
		it.CWD = *body.CWD
	}
	if body.Target != nil {
		it.Target = *body.Target
	}
}

func (s *Server) createQuickCommand(w http.ResponseWriter, r *http.Request) {
	var body quickCommandBody
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	projectID, err := s.quickProject(body.Scope, body.ProjectID)
	if err != nil {
		fail(w, err)
		return
	}
	it := quickcommands.Item{CWD: quickcommands.CWD{Kind: quickcommands.CWDProject}, AppendEnter: true}
	applyQuickBody(&it, body)
	if err := s.validateQuickCommand(&it, projectID); err != nil {
		fail(w, err)
		return
	}
	created, err := s.quick.Create(projectID, it)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, created)
}

// restoreQuickCommand is the undo of a delete (FT46-05): the page sends the
// deleted command back whole, with its id and its index in the list. It is
// validated like a new one; an id in use again is 409.
func (s *Server) restoreQuickCommand(w http.ResponseWriter, r *http.Request) {
	var body struct {
		quickCommandBody
		ID    string `json:"id"`
		Index int    `json:"index"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	projectID, err := s.quickProject(body.Scope, body.ProjectID)
	if err != nil {
		fail(w, err)
		return
	}
	it := quickcommands.Item{ID: body.ID, CWD: quickcommands.CWD{Kind: quickcommands.CWDProject}, AppendEnter: true}
	applyQuickBody(&it, body.quickCommandBody)
	if err := s.validateQuickCommand(&it, projectID); err != nil {
		fail(w, err)
		return
	}
	restored, err := s.quick.Restore(projectID, body.Index, it)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, restored)
}

func (s *Server) updateQuickCommand(w http.ResponseWriter, r *http.Request) {
	var body quickCommandBody
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	existing, oldProject, err := s.quick.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	// A request without scope/project keeps the item where it is.
	target := oldProject
	if strings.TrimSpace(body.Scope) != "" || strings.TrimSpace(body.ProjectID) != "" {
		if target, err = s.quickProject(body.Scope, body.ProjectID); err != nil {
			fail(w, err)
			return
		}
	}
	if body.Kind != nil && *body.Kind != existing.Kind {
		// Switching kinds must not carry fields the other kind cannot use.
		existing.Command, existing.CLI, existing.Prompt, existing.Text = "", "", "", ""
		existing.AppendEnter = true
		existing.Target = ""
	}
	applyQuickBody(&existing, body)
	if err := s.validateQuickCommand(&existing, target); err != nil {
		fail(w, err)
		return
	}
	updated, err := s.quick.Update(id, target, existing)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) deleteQuickCommand(w http.ResponseWriter, r *http.Request) {
	if _, err := s.quick.Delete(r.PathValue("id")); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) reorderQuickCommands(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope     string   `json:"scope"`
		ProjectID string   `json:"projectId"`
		IDs       []string `json:"ids"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	projectID, err := s.quickProject(body.Scope, body.ProjectID)
	if err != nil {
		fail(w, err)
		return
	}
	if err := s.quick.Reorder(projectID, body.IDs); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// validateQuickCommand normalizes and checks one command in place. A project
// scoped explicit directory must resolve inside that Project's roots; the
// check is the same symlink-aware Resolve used for terminals and files.
func (s *Server) validateQuickCommand(it *quickcommands.Item, projectID string) error {
	return s.validateQuickCommandWithProject(it, projectID, nil)
}

func (s *Server) validateQuickCommandWithProject(it *quickcommands.Item, projectID string, preloaded *workspace.Project) error {
	it.Name = strings.TrimSpace(it.Name)
	if it.Name == "" {
		return invalid("名称不能为空")
	}
	if utf8.RuneCountInString(it.Name) > quickNameMax || strings.ContainsFunc(it.Name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return invalid("名称过长或包含控制字符")
	}
	it.Kind = strings.TrimSpace(it.Kind)
	it.CLI = strings.TrimSpace(it.CLI)
	if it.Target == "" {
		if it.Kind == quickcommands.KindAgent {
			it.Target = quickcommands.TargetNew
		} else {
			it.Target = quickcommands.TargetCurrent
		}
	}

	var project workspace.Project
	if projectID != "" {
		if preloaded != nil {
			project = *preloaded
		} else {
			p, err := s.WS.GetProject(projectID)
			if err != nil {
				return err
			}
			project = p
		}
	}

	switch it.Kind {
	case quickcommands.KindShell:
		it.CLI, it.Prompt, it.Text = "", "", ""
		if it.Target != quickcommands.TargetCurrent && it.Target != quickcommands.TargetNew {
			return invalid("shell 命令的 target 只能是 current 或 new")
		}
		if strings.TrimSpace(it.Command) == "" {
			return invalid("命令内容不能为空")
		}
		if len(it.Command) > quickCommandMax {
			return invalid("命令超过 16 KiB")
		}
		if !utf8.ValidString(it.Command) || strings.ContainsFunc(it.Command, badTextRune) {
			return invalid("命令包含无效或控制字符")
		}
	case quickcommands.KindAgent:
		it.Command, it.AppendEnter, it.Text = "", false, ""
		if it.Target != quickcommands.TargetNew {
			return invalid("Agent 命令总是在新终端启动")
		}
		if it.CLI == "" {
			return invalid("请选择要启动的 Agent CLI")
		}
		p, err := findProfile(it.CLI)
		if err != nil {
			return err
		}
		it.CLI = p.Name
		if len(it.Prompt) > quickPromptMax {
			return invalid("开场 prompt 超过 64 KiB")
		}
		if !utf8.ValidString(it.Prompt) || strings.ContainsFunc(it.Prompt, badTextRune) {
			return invalid("开场 prompt 包含无效或控制字符")
		}
		// A recipe's {var} names are validated when saved so a typo cannot
		// survive until launch; the variables themselves render at launch.
		if _, err := quickcommands.ExtractVars(it.Prompt); err != nil {
			return invalid("%s", err.Error())
		}
	case quickcommands.KindMessage:
		// A message goes to the current Agent through the delivery path; it
		// has no directory and never presses anything but its own Enter.
		it.Command, it.AppendEnter, it.CLI, it.Prompt = "", false, "", ""
		if it.Target != quickcommands.TargetCurrent {
			return invalid("消息总是发给当前 Agent")
		}
		if strings.TrimSpace(it.Text) == "" {
			return invalid("消息内容不能为空")
		}
		if len(it.Text) > quickPromptMax {
			return invalid("消息超过 64 KiB")
		}
		if !utf8.ValidString(it.Text) || strings.ContainsFunc(it.Text, badTextRune) {
			return invalid("消息包含无效或控制字符")
		}
		it.CWD = quickcommands.CWD{Kind: quickcommands.CWDProject}
		return nil
	default:
		return invalid("kind 只能是 shell、agent 或 message")
	}

	return validateQuickCWD(it, projectID, project)
}

// badTextRune rejects every control character a terminal input path cannot
// carry safely, while keeping the line breaks and tabs a command/prompt uses.
func badTextRune(r rune) bool {
	switch r {
	case '\n', '\t':
		return false
	}
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

func validateQuickCWD(it *quickcommands.Item, projectID string, project workspace.Project) error {
	if it.CWD.Kind == "" {
		it.CWD = quickcommands.CWD{Kind: quickcommands.CWDProject}
	}
	switch it.CWD.Kind {
	case quickcommands.CWDProject, quickcommands.CWDCurrent:
		it.CWD.Path = ""
		return nil
	case quickcommands.CWDPath:
		path := strings.TrimSpace(it.CWD.Path)
		if path == "" || !filepath.IsAbs(path) {
			return invalid("具体目录必须是绝对路径")
		}
		path = filepath.Clean(path)
		it.CWD.Path = path
		if projectID != "" {
			// Same boundary as terminal cwd: every symlink resolved and the
			// result inside one of this Project's roots.
			_, err := (workspace.Workspace{Roots: project.Roots}).Resolve(path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return invalid("目录不存在：%s", path)
				}
				return invalid("目录必须属于该项目：%s", path)
			}
		}
		info, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return invalid("目录不存在：%s", path)
			}
			return invalid("无法读取目录：%s", path)
		}
		if !info.IsDir() {
			return invalid("cwd 不是目录：%s", path)
		}
		return nil
	default:
		return invalid("cwd.kind 只能是 project、path 或 current")
	}
}

package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/statefile"
)

// Roles are the lead's division of labour (docs/api.md v1.23): a role names
// the CLI a task runs on, one line on what it is for, and how much the task
// may do on its own. The lead prompt lists them; `loomd task start --role`
// uses them.

// Autonomy levels (defined once in model, shared with the scheduler).
const (
	AutonomyFull      = model.AutonomyFull
	AutonomyWorkspace = model.AutonomyWorkspace
	AutonomyShell     = model.AutonomyShell
	AutonomyReadonly  = model.AutonomyReadonly
)

// autonomyLevels lists the levels from the least to the most capable
// (model.AutonomyLevels); stricterAutonomy walks it backwards.
var autonomyLevels = model.AutonomyLevels

// What a level lets the CLI do (BG78-01). The levels are not a chain:
// workspace has sub-agents but no shell, workspace-shell a shell but no
// sub-agents, so a task may only start or continue tasks whose capabilities
// are a subset of its own. readonly has none of them: AutonomyArgs also
// turns the sub-agents off there, so any task can start a reader.
const (
	capEdit   = 1 << iota // change files in the workdir
	capShell              // run any shell command
	capAgents             // the CLI's own sub-agents (Claude Agent/Task, Codex multi_agent)
	capAll                // no sandbox or tool limits
)

var autonomyCaps = map[string]int{
	AutonomyReadonly:  0,
	AutonomyWorkspace: capEdit | capAgents,
	AutonomyShell:     capEdit | capShell,
	AutonomyFull:      capEdit | capShell | capAgents | capAll,
}

// capNames name the capabilities in error messages.
var capNames = []struct {
	bit  int
	name string
}{{capEdit, "改文件"}, {capShell, "执行 shell 命令"}, {capAgents, "子 Agent"}, {capAll, "不受沙箱和工具限制"}}

// autonomyWithin reports whether level grants nothing limit does not.
func autonomyWithin(level, limit string) bool {
	return ValidAutonomy(level) && ValidAutonomy(limit) && autonomyCaps[level]&^autonomyCaps[limit] == 0
}

// autonomyExtra names what level grants beyond limit.
func autonomyExtra(level, limit string) string {
	var out []string
	for _, c := range capNames {
		if autonomyCaps[level]&^autonomyCaps[limit]&c.bit != 0 {
			out = append(out, c.name)
		}
	}
	return strings.Join(out, "、")
}

// Role is one entry of ~/.config/loom/roles.json.
type Role struct {
	Name     string `json:"name"`
	CLI      string `json:"cli"` // a profile name (GET /api/agents/profiles) or command
	Desc     string `json:"desc"`
	Autonomy string `json:"autonomy"`
	// Check is the role's default Argo check (FT29-01), used when neither
	// the task nor its repository names one.
	Check string `json:"check,omitempty"`
	// Priority is the role's default task priority: "high" or "" (FT109-01).
	Priority string `json:"priority,omitempty"`
}

// DefaultRoles are used while roles.json does not exist. Writing and
// reviewing code run on different CLIs.
func DefaultRoles() []Role {
	return []Role{
		{Name: "coder", CLI: AgentDisplayName("claude"), Autonomy: AutonomyFull, Desc: "实现明确边界内的改动，跑验收命令；获准提交时仅按文件提交"},
		{Name: "executor", CLI: AgentDisplayName("claude"), Autonomy: AutonomyFull, Desc: "跑脚本与批量操作，汇总结果"},
		{Name: "reviewer", CLI: AgentDisplayName("codex"), Autonomy: AutonomyReadonly, Desc: "只读审查 diff，输出按严重度分级的问题表"},
		{Name: "researcher", CLI: AgentDisplayName("claude"), Autonomy: AutonomyReadonly, Desc: "只读调研，读大量代码、日志、文档后总结，大上下文"},
		{Name: "sub-leader", CLI: AgentDisplayName("claude"), Autonomy: AutonomyFull, Desc: "承接子目标，拆解并调度下级子树（--children），独立核验后向上级汇总交付"},
	}
}

// RolesPath is ~/.config/loom/roles.json.
func RolesPath() (string, error) {
	config, err := ConfigPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(config), "roles.json"), nil
}

type rolesFile struct {
	Version int    `json:"version"`
	Roles   []Role `json:"roles"`
}

// rolesKind is roles.json (D68); A2 wrote it without a version. The roles
// grant autonomy, so a table that cannot be used stays in place and is an
// error (the lead is told), never a silent fallback to the defaults.
var rolesKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "roles", Class: "roles", Label: "团队角色表",
	Root: statefile.ConfigRoot, Glob: "roles.json", Current: 1, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}}, InPlace: true,
})

// LoadRoles reads the role table; custom is false when the defaults apply.
func LoadRoles() (roles []Role, custom bool, err error) {
	path, err := RolesPath()
	if err != nil {
		return nil, false, err
	}
	doc, err := rolesKind.Load(path)
	if err != nil {
		return nil, false, err
	}
	if doc.Data == nil {
		return DefaultRoles(), false, nil
	}
	var f rolesFile
	err = json.Unmarshal(doc.Data, &f)
	if err == nil {
		if f.Roles == nil {
			f.Roles = []Role{}
		}
		err = ValidateRoles(f.Roles)
	}
	if err != nil {
		return nil, false, &statefile.UnreadableError{Kind: rolesKind, Path: path, Err: err}
	}
	return f.Roles, true, nil
}

// ValidateRoles checks a role table: unique one-line names usable as a
// command argument, a CLI, a known autonomy level.
func ValidateRoles(roles []Role) error {
	if len(roles) > 32 {
		return errors.New("角色最多 32 个")
	}
	seen := map[string]bool{}
	for _, r := range roles {
		if r.Name == "" || utf8.RuneCountInString(r.Name) > 32 || strings.ContainsAny(r.Name, " \t/\\\"'`$") || model.OneLine(r.Name) != r.Name || strings.HasPrefix(r.Name, "-") {
			return fmt.Errorf("角色名 %q 不合法（1~32 个字符，不含空格、引号、斜杠，不以 - 开头）", r.Name)
		}
		key := strings.ToLower(r.Name)
		if seen[key] {
			return fmt.Errorf("角色名 %q 重复", r.Name)
		}
		seen[key] = true
		if strings.TrimSpace(r.CLI) == "" || model.OneLine(r.CLI) != r.CLI || len(r.CLI) > 100 {
			return fmt.Errorf("角色 %s 需要选一个 CLI", r.Name)
		}
		if model.OneLine(r.Desc) != r.Desc || utf8.RuneCountInString(r.Desc) > 200 {
			return fmt.Errorf("角色 %s 的描述需为一行、最多 200 字", r.Name)
		}
		if !ValidAutonomy(r.Autonomy) {
			return fmt.Errorf("角色 %s 的自主级别 %q 不合法（full、workspace-shell、workspace、readonly）", r.Name, r.Autonomy)
		}
		if model.OneLine(r.Check) != r.Check || utf8.RuneCountInString(r.Check) > 500 {
			return fmt.Errorf("角色 %s 的复核命令需为一行、最多 500 字", r.Name)
		}
		if r.Priority != "" && r.Priority != PriorityHigh {
			return fmt.Errorf("角色 %s 的优先级 %q 不合法（high，或不填表示普通）", r.Name, r.Priority)
		}
	}
	return nil
}

// ValidAutonomy reports whether level is one of the autonomy levels.
func ValidAutonomy(level string) bool { return model.ValidAutonomy(level) }

// SaveRoles validates and atomically writes the role table (0600).
func SaveRoles(roles []Role) error {
	if roles == nil {
		roles = []Role{}
	}
	if err := ValidateRoles(roles); err != nil {
		return err
	}
	path, err := RolesPath()
	if err != nil {
		return err
	}
	return rolesKind.Write(path, rolesFile{Version: rolesKind.Current, Roles: roles})
}

// ResetRoles goes back to the defaults by renaming roles.json to
// roles.json.bak-<local time> beside it (BG106-01: a reset never deletes a
// table). It returns the backup's path, "" when there was no roles.json.
func ResetRoles() (string, error) {
	path, err := RolesPath()
	if err != nil {
		return "", err
	}
	return backupRoleTable(path)
}

func backupRoleTable(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	stem := path + ".bak-" + time.Now().Format("20060102-150405")
	bak := stem
	for n := 2; ; n++ {
		if _, err := os.Lstat(bak); errors.Is(err, fs.ErrNotExist) {
			break
		}
		bak = fmt.Sprintf("%s-%d", stem, n)
	}
	if err := os.Rename(path, bak); err != nil {
		return "", err
	}
	return bak, nil
}

// FindRole looks a role up by name (case-insensitive).
func FindRole(name string) (Role, error) {
	roles, _, err := LoadRoles()
	if err != nil {
		return Role{}, err
	}
	for _, r := range roles {
		if strings.EqualFold(r.Name, name) {
			return r, nil
		}
	}
	names := make([]string, len(roles))
	for i, r := range roles {
		names[i] = r.Name
	}
	return Role{}, fmt.Errorf("没有角色 %q；可用：%s", name, strings.Join(names, ", "))
}

// claudeShellTools are what a workspace-shell Claude-engine task may use
// without approval (the LD scripts' run-worker.py set); claudeNoAgentTools
// are denied so it cannot start sub-agents ("Task" is the older name).
var (
	claudeShellTools   = []string{"Bash", "Read", "Write", "Edit", "Glob", "Grep"}
	claudeNoAgentTools = []string{"Agent", "Task"}
	// codexNoAgentConfig turns off Codex's sub-agent features (`codex
	// features list`: multi_agent, multi_agent_v2). Codex ignores a feature
	// key it does not know, so this is safe on versions without v2.
	codexNoAgentConfig = []string{"-c", "features.multi_agent=false", "-c", "features.multi_agent_v2=false"}
)

// claudeReadonlyTools are the tools a readonly Claude-engine task may use
// without approval. Claude merges allows from project and user settings,
// so readonly also denies native file edits and delegation explicitly.
var claudeReadonlyTools = []string{
	"Read", "Glob", "Grep", "LS", "NotebookRead", "TodoWrite",
	"Bash(git status:*)", "Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)",
	"Bash(git blame:*)", "Bash(git grep:*)", "Bash(git rev-parse:*)", "Bash(git ls-files:*)",
}

// AutonomyArgs are the CLI's permission arguments for an autonomy level.
// Claude Code 2.1 lists acceptEdits, auto, bypassPermissions, manual, dontAsk
// and plan for --permission-mode (no "default"); readonly uses dontAsk, which
// denies whatever the allow list does not cover instead of prompting.
// `codex exec resume` has no --sandbox flag, so a resumed Codex task sets
// sandbox_mode through -c.
func AutonomyArgs(engine, level string, resume bool) ([]string, error) {
	switch engine {
	case "claude":
		switch level {
		case AutonomyFull:
			return []string{"--permission-mode", "bypassPermissions"}, nil
		case AutonomyWorkspace:
			return []string{"--permission-mode", "acceptEdits"}, nil
		case AutonomyShell:
			return []string{"--permission-mode", "acceptEdits", "--allowedTools", strings.Join(claudeShellTools, ","), "--disallowedTools", strings.Join(claudeNoAgentTools, ",")}, nil
		case AutonomyReadonly:
			denied := strings.Join(claudeNoAgentTools, ",") + ",Edit,MultiEdit,Write,NotebookEdit"
			return []string{"--permission-mode", "dontAsk", "--allowedTools", strings.Join(claudeReadonlyTools, ","), "--disallowedTools", denied}, nil
		}
	case "codex":
		switch level {
		case AutonomyFull:
			return []string{"--dangerously-bypass-approvals-and-sandbox"}, nil
		// workspace-write runs commands inside its sandbox without asking
		// (codex-cli 0.163 exec, measured: writes only the workdir, no
		// network). workspace-shell and readonly also lose Codex's sub-agent
		// tools: the multi_agent features, off on the exec and resume path.
		case AutonomyWorkspace, AutonomyShell, AutonomyReadonly:
			mode := "workspace-write"
			if level == AutonomyReadonly {
				mode = "read-only"
			}
			args := []string{"--sandbox", mode}
			if resume {
				args = []string{"-c", "sandbox_mode=" + tomlString(mode)}
			}
			if autonomyCaps[level]&capAgents == 0 {
				args = append(args, codexNoAgentConfig...)
			}
			return args, nil
		}
	default:
		return nil, fmt.Errorf("unsupported engine %q", engine)
	}
	return nil, fmt.Errorf("unknown autonomy %q", level)
}

// rolesSection is the role table for the lead prompt.
func rolesSection() string {
	roles, _, err := LoadRoles()
	if err != nil {
		return "  - 团队角色表读取失败（" + model.OneLine(err.Error()) + "），先用 --cli 指定 CLI 派发。"
	}
	if len(roles) == 0 {
		return "  - 团队角色表是空的，用 --cli 指定 CLI 派发。"
	}
	var b strings.Builder
	b.WriteString("  - 团队角色（用户在 Argo「设置 → 团队角色」维护；按用途描述选人，用 --role <角色> 派发）：")
	for _, r := range roles {
		cli := r.CLI
		if p, err := TaskProfile(r.CLI); err == nil {
			if p.Command != "" && !strings.EqualFold(p.Command, r.CLI) {
				cli += "（" + p.Command + "）"
			}
			if !Available(p) {
				cli += "，未安装"
			} else if err := ValidateWrapperAutonomy(p, "", r.Autonomy, nil); err != nil {
				cli += "，需处理：" + err.Error()
			}
		} else {
			cli += "，需处理：" + err.Error()
		}
		fmt.Fprintf(&b, "\n    - %s → %s，自主级别 %s：%s", r.Name, cli, r.Autonomy, r.Desc)
	}
	return b.String()
}

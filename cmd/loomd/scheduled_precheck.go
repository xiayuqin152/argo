package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/extmgr"
	"loom/internal/schedule"
)

// scheduledPrechecker performs only filesystem reads and explicit status
// subcommands. Saving and manual dispatch call it before changing any schedule
// state; automatic rounds keep their existing ledger semantics.
type scheduledPrechecker struct{ f *features }

func (p scheduledPrechecker) Check(ctx context.Context, item schedule.Item, dir string) []schedule.PrecheckCheck {
	checks := []schedule.PrecheckCheck{checkScheduleDirectory(dir)}
	if item.Mode == schedule.ModeAgent {
		item.Dir = dir // the validator resolved the actual launch directory
		return append(checks, checkScheduleAgent(ctx, item)...)
	}
	return append(checks, p.checkShell(ctx, item.Command)...)
}

func checkScheduleDirectory(dir string) schedule.PrecheckCheck {
	c := schedule.PrecheckCheck{ID: "directory", Label: "工作目录", Status: schedule.PrecheckPassed, Detail: dir,
		Fix: "选择工作区内存在且可读、可进入的目录，或修复权限后重试"}
	info, err := os.Stat(dir)
	if err != nil {
		c.Status, c.Detail = schedule.PrecheckFailed, "目录不可访问："+err.Error()
		return c
	}
	if !info.IsDir() {
		c.Status, c.Detail = schedule.PrecheckFailed, "目标不是目录："+dir
		return c
	}
	if err := unix.Access(dir, unix.R_OK|unix.X_OK); err != nil {
		c.Status, c.Detail = schedule.PrecheckFailed, "目录不可读或不可进入："+err.Error()
		return c
	}
	c.Fix = ""
	return c
}

func checkScheduleAgent(ctx context.Context, item schedule.Item) []schedule.PrecheckCheck {
	cliName := item.CLI
	autonomy := item.Autonomy
	var checks []schedule.PrecheckCheck
	if item.Role != "" {
		role, err := providers.FindRole(item.Role)
		if err != nil {
			return append(checks, schedule.PrecheckCheck{ID: "role", Label: "角色", Status: schedule.PrecheckFailed,
				Detail: err.Error(), Fix: "重新选择仍存在的角色，或先在角色设置里恢复这个角色"})
		}
		// StartTaskSpec gives an explicitly saved CLI priority over the role's.
		if cliName == "" {
			cliName = role.CLI
		}
		if autonomy == "" {
			autonomy = role.Autonomy
		}
		checks = append(checks, schedule.PrecheckCheck{ID: "role", Label: "角色", Status: schedule.PrecheckPassed,
			Detail: fmt.Sprintf("%s → %s", role.Name, role.CLI)})
	}
	profile, err := providers.TaskProfile(cliName)
	if err != nil {
		return append(checks, schedule.PrecheckCheck{ID: "cli", Label: "CLI 配置", Status: schedule.PrecheckFailed,
			Detail: err.Error(), Fix: "重新选择可用 CLI，或恢复安装后重新检测并预检"})
	}
	if err := providers.CheckTaskProfile(profile, item.Dir, autonomy); err != nil {
		return append(checks, schedule.PrecheckCheck{ID: "cli", Label: "CLI 配置", Status: schedule.PrecheckFailed,
			Detail: err.Error(), Fix: "修复这个 CLI 配置的可执行文件、引擎或权限配置后重新预检"})
	}
	checks = append(checks, schedule.PrecheckCheck{ID: "cli", Label: "CLI 配置", Status: schedule.PrecheckPassed,
		Detail: fmt.Sprintf("%s（%s）可执行", profile.Name, profile.Engine)})
	return append(checks, probeAgentLogin(ctx, profile))
}

func (p scheduledPrechecker) checkShell(ctx context.Context, command string) []schedule.PrecheckCheck {
	var checks []schedule.PrecheckCheck
	if p.f != nil {
		c := schedule.PrecheckCheck{ID: "runtime", Label: "执行终端", Status: schedule.PrecheckPassed, Detail: "终端守护进程已就绪"}
		if srv := p.f.srv.Load(); srv == nil || srv.PTY == nil {
			c.Status, c.Detail, c.Fix = schedule.PrecheckFailed, "终端守护进程尚未就绪", "等终端守护进程恢复后重新预检；本次不会创建终端"
		}
		checks = append(checks, c)
	}
	var ext *extmgr.Manager
	if p.f != nil {
		ext = p.f.ext
	}
	if ext == nil {
		ext = activeExtMgr.Load()
	}
	matchedCheck, ok := matchExtensionCredentialCheck(command, ext)
	if !ok {
		return append(checks, schedule.PrecheckCheck{ID: "credentials", Label: "必要凭据", Status: schedule.PrecheckSkipped,
			Detail: "命令没有直接调用已注册扩展 CLI；不猜测其他命令需要哪种凭据"})
	}
	res, found := ext.CheckCredential(ctx, matchedCheck.CLI)
	if !found {
		return append(checks, schedule.PrecheckCheck{ID: "credentials", Label: matchedCheck.Label, Status: schedule.PrecheckSkipped,
			Detail: "扩展未提供凭据检查"})
	}
	if res.MissingCLI {
		return append(checks, schedule.PrecheckCheck{ID: "cli", Label: "Shell CLI", Status: schedule.PrecheckFailed,
			Detail: "命令直接调用 " + matchedCheck.CLI + "，但执行主机上找不到它", Fix: "安装 " + matchedCheck.CLI + " 或修改命令后重新预检"})
	}
	if !res.OK {
		c := schedule.PrecheckCheck{ID: "credentials", Label: matchedCheck.Label, Status: schedule.PrecheckFailed,
			Detail: "只读登录状态未确认：" + res.Error, Fix: matchedCheck.Fix}
		if res.NotLoggedIn {
			c.Detail = matchedCheck.CLI + " 尚未登录"
		}
		return append(checks, c)
	}
	return append(checks, schedule.PrecheckCheck{ID: "credentials", Label: matchedCheck.Label, Status: schedule.PrecheckPassed,
		Detail: "只读登录状态已确认身份"})
}

// matchExtensionCredentialCheck recognizes direct command positions only.
func matchExtensionCredentialCheck(command string, ext *extmgr.Manager) (extmgr.CredentialCheck, bool) {
	if ext == nil {
		return extmgr.CredentialCheck{}, false
	}
	defs := ext.CredentialChecks()
	if len(defs) == 0 {
		return extmgr.CredentialCheck{}, false
	}
	expect := true
	for _, word := range shellCommandWords(command) {
		switch word {
		case "&&", "||", ";", "|", "&", "(", ")":
			expect = true
			continue
		}
		if !expect {
			continue
		}
		if word == "command" || isShellAssignment(word) {
			continue
		}
		base := filepath.Base(word)
		for _, d := range defs {
			if base == d.CLI {
				return d, true
			}
		}
		expect = false
	}
	return extmgr.CredentialCheck{}, false
}

// shellCommandWords is the small lexical subset needed for dependency
// detection: quotes/escapes stay inside a word, while unquoted command
// separators become words. It never evaluates the command.
func shellCommandWords(command string) []string {
	var words []string
	var word strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if word.Len() > 0 {
			words = append(words, word.String())
			word.Reset()
		}
	}
	for _, r := range command {
		if escaped {
			word.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
		case ' ', '\t', '\n', '\r':
			flush()
		case ';', '|', '&', '(', ')':
			flush()
			words = append(words, string(r))
		default:
			word.WriteRune(r)
		}
	}
	flush()
	return words
}

func isShellAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	if !ok || name == "" {
		return false
	}
	for i, r := range name {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

const scheduleLoginProbeTimeout = 8 * time.Second

// probeAgentLogin supports the official CLIs' documented read-only status
// commands. Their account state is not authoritative for API keys or custom
// providers, so every negative credential result is a non-blocking warning.
// Arbitrary wrappers are not given new subcommands: they may have side effects,
// so their credential state is reported as skipped, never guessed.
func probeAgentLogin(ctx context.Context, profile model.Profile) schedule.PrecheckCheck {
	c := schedule.PrecheckCheck{ID: "credentials", Label: "Agent 凭据", Status: schedule.PrecheckSkipped}
	base := filepath.Base(profile.Command)
	var args []string
	var statusCommand, loginCommand string
	switch {
	case !profile.Alias && base == "claude" && profile.Engine == "claude":
		args = []string{"auth", "status"}
		statusCommand, loginCommand = "claude auth status", "claude auth login"
	case !profile.Alias && base == "codex" && profile.Engine == "codex":
		args = []string{"login", "status"}
		statusCommand, loginCommand = "codex login status", "codex login"
	default:
		c.Detail = "这个包装 CLI 或 alias 没有受支持的只读登录状态协议；未触发登录"
		return c
	}
	c.Fix = "在终端执行 " + loginCommand + " 后重新预检；预检不会触发登录"
	exe, err := providers.Executable(profile)
	if err != nil {
		c.Status, c.Detail = schedule.PrecheckFailed, "找不到 CLI 可执行文件："+err.Error()
		return c
	}
	pctx, cancel := context.WithTimeout(ctx, scheduleLoginProbeTimeout)
	defer cancel()
	cmd := providers.CLIProbeCommand(pctx, exe, args...)
	cmd.Env = append(providers.TaskProfileEnvironment(cmd.Env, profile), "NO_COLOR=1", "CI=1", "GIT_TERMINAL_PROMPT=0")
	var out statusProbeOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()
	text := strings.ToLower(strings.TrimSpace(out.String()))
	unsupported := strings.Contains(text, "unknown command") || strings.Contains(text, "unrecognized command") ||
		strings.Contains(text, "unrecognized option") || strings.Contains(text, "unknown option") || strings.Contains(text, "invalid command")
	notLogged := strings.Contains(text, "not logged in") || strings.Contains(text, "not authenticated") ||
		strings.Contains(text, "login required") || strings.Contains(text, "authentication required") ||
		strings.Contains(text, "unauthorized") || strings.Contains(text, `"loggedin":false`) || strings.Contains(text, `"logged_in":false`)
	switch {
	case unsupported:
		c.Fix = ""
		c.Detail = "这个 CLI 版本不支持 " + statusCommand + "；未触发登录"
		return c
	case notLogged:
		c.Status = schedule.PrecheckWarning
		c.Detail = statusCommand + " 报告未登录；如果你使用 API key 或自定义 provider，可以忽略"
		c.Fix = "如果未使用 API key 或自定义 provider，可在终端执行 " + loginCommand + "；预检不会触发登录"
		return c
	case runErr == nil:
		c.Status, c.Detail = schedule.PrecheckPassed, "只读 "+statusCommand+" 已确认登录状态"
		c.Fix = ""
		return c
	case pctx.Err() != nil:
		c.Status, c.Detail = schedule.PrecheckWarning, "只读 "+statusCommand+" 超时；如果你使用 API key 或自定义 provider，可以忽略"
		return c
	default:
		c.Status, c.Detail = schedule.PrecheckWarning, "只读 "+statusCommand+" 失败："+model.OneLine(runErr.Error())+"；如果你使用 API key 或自定义 provider，可以忽略"
		return c
	}
}

const maxStatusProbeOutput = 8 << 10

type statusProbeOutput struct {
	// Embedding bytes.Buffer would let os/exec's io.Copy bypass Write via ReadFrom.
	buf bytes.Buffer
}

func (b *statusProbeOutput) Len() int       { return b.buf.Len() }
func (b *statusProbeOutput) String() string { return b.buf.String() }

func (b *statusProbeOutput) Write(p []byte) (int, error) {
	if room := maxStatusProbeOutput - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// Environment is the cheap Snapshot companion to Check. It stats the same
// directory and executable but never invokes a CLI or reads credentials.
func (p scheduledPrechecker) Environment(item schedule.Item) string {
	parts := []string{scheduleDirectoryKey(item.Dir)}
	if item.Mode == schedule.ModeAgent {
		cliName := item.CLI
		if item.Role != "" {
			if role, err := providers.FindRole(item.Role); err != nil {
				parts = append(parts, "role-error:"+err.Error())
			} else {
				if cliName == "" {
					cliName = role.CLI
				}
				parts = append(parts, "role:"+role.Name+":"+role.CLI+":"+role.Autonomy)
			}
		}
		if profile, ok := providers.LookupProfile(cliName); !ok {
			parts = append(parts, "profile-missing:"+cliName)
		} else {
			parts = append(parts, fmt.Sprintf("profile:%s:%s:%s:%q:%q:%s:%q:%t", profile.Name, profile.Engine, profile.Command, profile.Args, profile.FallbackModels, profile.NativeHome, profile.Models, profile.Alias))
			if !profile.Alias {
				if exe, err := providers.Executable(profile); err != nil {
					parts = append(parts, "executable-error:"+err.Error())
				} else {
					parts = append(parts, scheduleFileKey(exe))
				}
			}
		}
	} else {
		var ext *extmgr.Manager
		if p.f != nil {
			ext = p.f.ext
		}
		if ext == nil {
			ext = activeExtMgr.Load()
		}
		if cc, ok := matchExtensionCredentialCheck(item.Command, ext); ok {
			if p, err := exec.LookPath(cc.CLI); err == nil {
				parts = append(parts, scheduleFileKey(p))
			} else {
				parts = append(parts, "missing:"+cc.CLI)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// scheduleDirectoryKey 只跟踪目录自身，不跟踪目录内容。任务写出文件会改变
// 目录的 size 和 mtime，却没有改变命令的运行目录；替换目录则会改变 inode。
func scheduleDirectoryKey(path string) string {
	if path == "" {
		return "missing"
	}
	info, err := os.Stat(path)
	if err != nil {
		return path + ":" + err.Error()
	}
	if !info.IsDir() {
		return path + ":not-directory"
	}
	access := "accessible"
	if err := unix.Access(path, unix.R_OK|unix.X_OK); err != nil {
		access = "inaccessible:" + err.Error()
	}
	stat := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%s:directory:%s:%d:%d", path, access, stat.Dev, stat.Ino)
}

// scheduleFileKey 保留 size 和 mtime，用于发现可执行文件的原地更新。
// dev 和 inode 还能识别故意保留全部旧元数据的原子替换。
func scheduleFileKey(path string) string {
	if path == "" {
		return "missing"
	}
	info, err := os.Stat(path)
	if err != nil {
		return path + ":" + err.Error()
	}
	stat := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%s:%t:%d:%d:%s:%d:%d", path, info.IsDir(), info.Size(), info.ModTime().UnixNano(), info.Mode(), stat.Dev, stat.Ino)
}

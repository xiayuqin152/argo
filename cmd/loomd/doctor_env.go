package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"loom/internal/fetch"
	"loom/internal/hostenv"
	"loom/internal/install"
	"loom/internal/loginenv"
	"loom/internal/paths"
	"loom/internal/ptyd"
)

// doctorEnv compares ptyd's environment, the base of every new terminal and
// Agent, with a fresh login shell's, the way the session info compares an
// Agent's (FT64-04): missing and different variables (PATH entries, proxies,
// redacted) and what the terminal or agent session that started ptyd left
// in it. login and ptydEnv are injected for tests; nil reads the real ones.
func doctorEnv(ptydEnv func() ([]string, error), login func() ([]string, error)) doctorCheck {
	c := doctorCheck{ID: "environment", Label: "终端环境", Status: "unknown"}
	if ptydEnv == nil {
		ptydEnv = livePtydEnv
	}
	if login == nil {
		login = doctorLogin
	}
	have, err := ptydEnv()
	if err != nil {
		c.Detail = "读不到终端守护进程（ptyd）的环境：" + err.Error()
		return c
	}
	shell, err := login()
	if err != nil {
		c.Detail = "读不到登录 shell 的环境：" + err.Error() + "；Argo 自己的进程（serve）保持启动时的 PATH"
		return c
	}
	d := loginenv.Compare(loginenv.DigestOf(have), loginenv.DigestOf(shell))
	if d.Empty() {
		c.Status, c.Detail = "ok", "终端守护进程（ptyd）的环境与登录 shell 一致；Argo 自己的进程（serve）的 PATH 以登录 shell 的条目在前，rc 改动后后台刷新"
		return c
	}
	c.Status, c.Detail = "warn", "终端守护进程（ptyd）的环境与登录 shell 不同："+d.Summary()+"；Argo 自己的进程（serve）的 PATH 以登录 shell 的条目在前，rc 改动后后台刷新"
	c.Remedy = "新开的终端会重新执行 rc；新 Agent 以登录 shell 的环境为准，启动者留下的变量已清理或覆盖。已经打开的终端和 Agent 要关掉重开；要让 ptyd 本身干净需要重启它（会结束所有终端）"
	return c
}

// livePtydEnv reads the running ptyd's start-up environment (Linux /proc).
func livePtydEnv() ([]string, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("%s 上不支持", runtime.GOOS)
	}
	// Read-only: ptyd.SocketPath would create the state directory.
	dir, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	socket, err := paths.ResolveSocketPath(filepath.Join(dir, ptyd.SocketName))
	if err != nil {
		return nil, err
	}
	pid, err := (&ptyd.Client{Socket: socket}).Ping()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil, err
	}
	var env []string
	for _, e := range bytes.Split(b, []byte{0}) {
		if len(e) > 0 {
			env = append(env, string(e))
		}
	}
	return env, nil
}

// doctorProxyEnv flags loomd's own proxy variables differing from the login
// shell's (FT158-02): 「跟随开发机环境」 uses the shell's, and only falls back
// to loomd's own when the shell's cannot be read, so a difference means the
// two disagree about how this machine reaches the network.
func doctorProxyEnv(process []string, login func() ([]string, error)) doctorCheck {
	c := doctorCheck{ID: "proxy-env", Label: "代理变量", Status: "unknown"}
	shell, err := login()
	if err != nil {
		c.Detail = "读不到登录 shell 的环境：" + err.Error() + "；「跟随远程环境」现在用 Argo 进程自己的变量"
		return c
	}
	only := func(env []string) []string {
		var out []string
		for _, e := range env {
			if k, _, _ := strings.Cut(e, "="); fetch.IsProxyKey(k) {
				out = append(out, e)
			}
		}
		return out
	}
	have, want := loginenv.DigestOf(only(process)), loginenv.DigestOf(only(shell))
	d := loginenv.Compare(have, want)
	extra := []string{}
	for k := range have.Hash {
		if _, ok := want.Hash[k]; !ok {
			extra = append(extra, k)
		}
	}
	slices.Sort(extra)
	if d.Empty() && len(extra) == 0 {
		c.Status, c.Detail = "ok", "Argo 进程与登录 shell 的代理变量一致"
		return c
	}
	parts := []string{}
	if s := d.Summary(); s != "" {
		parts = append(parts, strings.ReplaceAll(s, "Agent：", "Argo 进程："))
	}
	if len(extra) > 0 {
		parts = append(parts, "只有 Argo 进程有："+strings.Join(extra, "、"))
	}
	c.Status, c.Detail = "warn", "Argo 进程与登录 shell 的代理变量不同："+strings.Join(parts, "；")
	c.Remedy = "「跟随远程环境」按登录 shell 的值走；Argo 由 systemd 等拉起时没有 rc 里的变量。要固定用某个代理，在 设置 › 网络 里选「自定义代理」"
	return c
}

// doctorLogin takes a login-shell snapshot for the loomd CLI's doctor.
func doctorLogin() ([]string, error) {
	exe, err := paths.Executable()
	if err != nil {
		return nil, err
	}
	return (&loginenv.Snapshot{Shell: ptyd.LoginShell(), Exe: install.StablePath(exe)}).Get()
}

// doctorLocale (BG246-02): whether terminals, Agents and tasks get a UTF-8
// locale. process is loomd's own environment, utf8 the locale
// providers.UTF8Locale adds when it has none ("" when the machine has none).
func doctorLocale(process []string, utf8 string) doctorCheck {
	c := doctorCheck{ID: "locale", Label: "字符集"}
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		for _, e := range process {
			if v, ok := strings.CutPrefix(e, k+"="); ok && v != "" {
				c.Status, c.Detail = "ok", "终端和 Agent 沿用 Argo 进程的 "+k+"="+v
				return c
			}
		}
	}
	if utf8 != "" {
		c.Status, c.Detail = "ok", "Argo 进程没有 locale 变量，新开的终端、Agent 和任务补 LANG="+utf8
		return c
	}
	c.Status = "warn"
	c.Detail = "Argo 进程没有 locale 变量，这台机器也没有 UTF-8 locale（locale -a 里没有 *.utf8）：终端、Agent 和任务都在 C locale 下运行，中文文件名按字节处理"
	c.Remedy = "装一个 UTF-8 locale：Debian/Ubuntu 用 sudo apt install locales 后 sudo locale-gen en_US.UTF-8；CentOS 7 用 sudo localedef -i en_US -f UTF-8 en_US.UTF-8；之后新开的终端和 Agent 生效"
	return c
}

// doctorTools returns external CLIs contributed by enabled extensions (none when
// no extension is active).
func doctorTools() []string {
	if ext := activeExtMgr.Load(); ext != nil {
		return ext.DoctorTools()
	}
	return nil
}

// doctorToolCLIs (U175) resolves tools and the profiles' commands in path,
// the PATH an Agent gets (source names where it came from).
func doctorToolCLIs(path, source string, tools, profileCommands []string) doctorCheck {
	c := doctorCheck{ID: "tool-clis", Label: "Agent 环境里的常用 CLI"}
	home, _ := os.UserHomeDir()
	short := func(p string) string {
		if home != "" && strings.HasPrefix(p, home+"/") {
			return "~" + strings.TrimPrefix(p, home)
		}
		return p
	}
	var found, missing []string
	names := append(slices.Clone(tools), profileCommands...)
	for i, n := range names {
		if slices.Contains(names[:i], n) {
			continue
		}
		var at string
		if filepath.IsAbs(n) {
			if info, err := os.Stat(n); err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 {
				at = n
			}
		} else {
			at = hostenv.LookPath(n, path)
		}
		if at == "" {
			missing = append(missing, n)
		} else {
			found = append(found, n+"（"+short(at)+"）")
		}
	}
	parts := []string{"PATH 来自" + source}
	if len(found) > 0 {
		parts = append(parts, "找到："+strings.Join(found, "、"))
	}
	if len(missing) == 0 {
		c.Status, c.Detail = "ok", strings.Join(parts, "；")
		return c
	}
	c.Status, c.Detail = "warn", strings.Join(append(parts, "找不到："+strings.Join(missing, "、")), "；")
	c.Remedy = "装进 ~/.local/bin 或 ~/.npm-global/bin（Argo 把这两个目录放进每个终端、Agent 和任务的 PATH），或在 ~/.profile 里把它所在的目录加进 PATH；之后新开的终端和 Agent 生效"
	return c
}

// doctorAgentPath is the PATH an Agent gets: the login shell's (else this
// process's) with the tool directories put in front, as agentEnv does.
func doctorAgentPath(login func() ([]string, error)) (path, source string) {
	path, source = os.Getenv("PATH"), "Argo 进程的环境（没读到登录 shell）"
	if env, err := login(); err == nil {
		for _, e := range env {
			if v, ok := strings.CutPrefix(e, "PATH="); ok {
				path, source = v, "登录 shell"
			}
		}
	}
	return hostenv.ToolPath(path), source
}

// doctorProfileCommandsFromCatalog returns the configured profiles' commands
// (aliases only exist in the login shell and are left out).
func doctorProfileCommandsFromCatalog(cat doctorCatalog) []string {
	if cat.err != nil {
		return nil // the profiles check reports it
	}
	var out []string
	for _, p := range visibleDoctorProfiles(cat.list) {
		if p.Source == "config" && !p.Alias && p.Command != "" {
			out = append(out, p.Command)
		}
	}
	return out
}

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/apierr"
	"loom/internal/clienv"
	"loom/internal/paths"
)

// cliEnvCLIs names each checked CLI for the doctor: its settings file, the
// table of env strings it will not expand, and what runs with that PATH.
var cliEnvCLIs = []struct{ tool, name, file, table, runs, effect string }{
	{clienv.ToolClaude, "Claude Code", "settings.json", "env", "Claude 的 Bash 里", "按字面值设置进程环境"},
	{clienv.ToolCodex, "Codex", "config.toml", "shell_environment_policy.set", "Codex 的命令里", "按字面值设置命令的环境变量"},
}

// doctorCLIEnv reports the env values of the CLIs' settings files that they
// will not expand (see clienv): keys, files and what a replaced PATH loses,
// never a value. Every host checks its own files: this runs in the loomd of
// the host it describes (the Mac reads a remote's through that remote's
// /api/doctor).
func doctorCLIEnv(rep clienv.Report, loginKnown bool) doctorCheck {
	c := doctorCheck{ID: "cli-env", Label: "CLI 设置里的环境变量", Status: "ok"}
	if len(rep.Files) == 0 && len(rep.Unread) == 0 {
		if rep.Checked == 0 {
			c.Detail = "没有找到 Claude Code 的 settings.json 或 Codex 的 config.toml"
		} else {
			c.Detail = "检查了 " + strconv.Itoa(rep.Checked) + " 个 Claude Code、Codex 的设置文件，里面的环境变量没有写成 $变量 或 ~ 的值"
		}
		return c
	}
	c.Status = "warn"
	var detail []string
	fixable := false
	for _, f := range rep.Files {
		fixable = fixable || f.Fixable
	}
	// At most three files are named, in report order; the rest are counted.
	listed := 0
	for _, cli := range cliEnvCLIs {
		var parts []string
		var tools, missing []string
		for _, f := range rep.Files {
			if f.Tool != cli.tool {
				continue
			}
			if f.PATH != nil {
				for _, t := range f.PATH.Tools {
					if !slices.Contains(tools, t) {
						tools = append(tools, t)
					}
				}
				for _, d := range f.PATH.Missing {
					if !slices.Contains(missing, d) {
						missing = append(missing, d)
					}
				}
			}
			if listed < 3 {
				listed++
				scope := "用户设置"
				if f.Scope == "project" {
					scope = "项目设置"
				}
				parts = append(parts, doctorShort(f.Path)+"（"+scope+"）的 "+strings.Join(f.Keys, "、"))
			}
		}
		if len(parts) > 0 {
			detail = append(detail, cli.name+" 不展开 "+cli.table+" 里的 $变量 和 ~，"+cli.effect+"："+strings.Join(parts, "；"))
		}
		if len(tools) > 0 {
			short := make([]string, len(missing))
			for i, d := range missing {
				short[i] = doctorShort(d)
			}
			detail = append(detail, "PATH 被整体替换：登录 shell 的 PATH 里 "+strings.Join(short, "、")+" 不在其中，"+strings.Join(tools, "、")+" 在 "+cli.runs+"找不到")
		}
	}
	if n := len(rep.Files) + rep.Omitted - listed; n > 0 {
		detail = append(detail, "另有 "+strconv.Itoa(n)+" 个文件")
	}
	if !loginKnown && len(rep.Files) > 0 {
		detail = append(detail, "没读到登录 shell 的环境，没有比对 PATH 缺少的工具")
	}
	for _, u := range rep.Unread {
		detail = append(detail, doctorShort(u.Path)+" "+u.Reason)
	}
	c.Detail = strings.Join(detail, "；")
	switch {
	case fixable:
		c.Remedy = "用户设置里的 PATH：设置 › Agent 的「CLI 设置里的环境变量」点「修复预览」，核对后确认才写入，旧文件备份为同目录的 .bak 文件；其他键和项目里的设置请手动改成绝对路径"
	case len(rep.Files) > 0:
		c.Remedy = "把这些环境变量的值改成绝对路径：Claude Code 和 Codex 都不会展开 $变量 和 ~"
	default:
		var fix []string
		for _, u := range rep.Unread {
			switch {
			case u.Tool == clienv.ToolCodex && !slices.Contains(fix, "toml"):
				fix = append(fix, "toml")
			case u.Tool != clienv.ToolCodex && !slices.Contains(fix, "json"):
				fix = append(fix, "json")
			}
		}
		var parts []string
		if slices.Contains(fix, "json") {
			parts = append(parts, "改正 JSON 语法（不能有注释和结尾逗号），Claude Code 才会读取这个文件")
		}
		if slices.Contains(fix, "toml") {
			parts = append(parts, "改正 TOML 语法，Codex 才能启动")
		}
		c.Remedy = strings.Join(parts, "；")
	}
	return c
}

// doctorShort writes a path under the home directory as ~/…
func doctorShort(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(p, home+"/") {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

// cliEnvInput is what clienv reads on this host: the config directory of every
// Claude Code and Codex CLI profile (the default one, and the native_home or
// script-set directory of a wrapper), the roots of the workspaces, the login
// shell's environment and the tools enabled extensions ask for.
func cliEnvInput(serving bool, login func() ([]string, error)) clienv.Input {
	return cliEnvInputWith(login, func() doctorCatalog {
		list, config, err := doctorProfileCatalog(serving)
		return doctorCatalog{list: list, config: config, err: err}
	}, func() []string {
		return doctorWorkspaceRootPaths(nil)
	})
}

func cliEnvInputWith(login func() ([]string, error), loadCatalog func() doctorCatalog, loadRoots func() []string) clienv.Input {
	env, err := login()
	if err != nil {
		env = nil
	}
	in := clienv.Input{Login: env, Tools: doctorTools()}
	add := func(list *[]string, p string) {
		if p = filepath.Clean(p); filepath.IsAbs(p) && !slices.ContainsFunc(*list, func(q string) bool { return paths.SameDir(p, q) }) {
			*list = append(*list, p)
		}
	}
	add(&in.ClaudeHomes, defaultCLIHome(env, "CLAUDE_CONFIG_DIR", ".claude"))
	add(&in.CodexHomes, defaultCLIHome(env, "CODEX_HOME", ".codex"))
	if loadCatalog != nil {
		if cat := loadCatalog(); cat.err == nil {
			for _, p := range cat.list {
				var homes *[]string
				switch p.Engine {
				case "claude":
					homes = &in.ClaudeHomes
				case "codex":
					homes = &in.CodexHomes
				default:
					continue
				}
				if p.NativeHome != "" {
					add(homes, p.NativeHome)
				} else if kind, dir := providers.WrapperUsageHome(p.Profile); kind == providers.WrapperOwnHome {
					add(homes, dir)
				}
			}
		}
	}
	if loadRoots != nil {
		for _, r := range loadRoots() {
			add(&in.ProjectDirs, r)
		}
	}
	return in
}

// defaultCLIHome is the directory the bare claude or codex command reads: what
// a terminal gets, the login shell's value of envKey (CLAUDE_CONFIG_DIR,
// CODEX_HOME), else loomd's own, else ~/<dir>.
func defaultCLIHome(login []string, envKey, dir string) string {
	for _, e := range login {
		if v, ok := strings.CutPrefix(e, envKey+"="); ok && filepath.IsAbs(v) {
			return v
		}
	}
	if v := os.Getenv(envKey); filepath.IsAbs(v) {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, dir)
}

// login is serve's shared login-shell snapshot, else a fresh one.
func (d doctorFeature) login() ([]string, error) {
	if srv := d.f.srv.Load(); srv != nil && srv.LoginEnv != nil {
		return srv.LoginEnv()
	}
	return doctorLogin()
}

// registerCLIEnv mounts the settings page's view of the CLI env check and its
// fix. The two POSTs take only a file path the scan itself reported; the fix
// writes the user's own settings.json or config.toml, so Agents reach it as
// write-global (approved by the user) in internal/argocli/protocol.go.
func registerCLIEnv(mux *http.ServeMux, login func() ([]string, error)) {
	mux.HandleFunc("GET /api/doctor/cli-env", func(w http.ResponseWriter, r *http.Request) {
		writeDoctorJSON(w, http.StatusOK, clienv.Scan(cliEnvInput(true, login)))
	})
	mux.HandleFunc("POST /api/doctor/cli-env/preview", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			File string `json:"file"`
		}
		if !decodeDoctorBody(w, r, &req) {
			return
		}
		plan, err := clienv.PlanFix(cliEnvInput(true, login), req.File)
		if err != nil {
			apierr.Write(w, cliEnvStatus(err), err)
			return
		}
		writeDoctorJSON(w, http.StatusOK, plan)
	})
	mux.HandleFunc("POST /api/doctor/cli-env/fix", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			File     string `json:"file"`
			Revision string `json:"revision"`
		}
		if !decodeDoctorBody(w, r, &req) {
			return
		}
		res, err := clienv.Apply(cliEnvInput(true, login), req.File, req.Revision)
		if err != nil {
			apierr.Write(w, cliEnvStatus(err), err)
			return
		}
		writeDoctorJSON(w, http.StatusOK, res)
	})
}

// cliEnvStatus: a preview that no longer holds is a conflict, a fix that
// cannot be made as asked is a bad request, and a file the system will not let
// us read or write is a server error.
func cliEnvStatus(err error) int {
	var refusal *clienv.Refusal
	switch {
	case errors.Is(err, clienv.ErrStale):
		return http.StatusConflict
	case errors.As(err, &refusal):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func decodeDoctorBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(v); err != nil {
		apierr.Write(w, http.StatusBadRequest, errors.New("请求正文不是合法 JSON："+err.Error()))
		return false
	}
	return true
}

func writeDoctorJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "无法编码："+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(b)
}

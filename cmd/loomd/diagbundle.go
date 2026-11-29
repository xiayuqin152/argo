package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"loom/internal/binname"
	"loom/internal/diag"
	"loom/internal/logrotate"
	"loom/internal/paths"
	"loom/internal/server"
)

// 导出诊断包 (FT27-01): GET /api/diag/bundle?since= packs what the LD asks for
// after 「刚才卡了半分钟」 into one zip — the doctor report, loomd/ptyd/
// supervise log lines inside the window, the supervisor's state and the
// newest 性能诊断 — masked before packing. Read-only, behind the same auth
// guard as every API; loomd never sends it anywhere.

const (
	diagDefaultWindow = 30 * time.Minute
	diagMaxWindow     = 7 * 24 * time.Hour
	diagPerfKeep      = 3 // 性能诊断 files saved inside the window
)

type diagBundleFeature struct{ f *features }

func (d diagBundleFeature) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/diag/bundle", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		since, err := diagSince(r.URL.Query().Get("since"), now)
		if err != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		files := d.collect(r, since, now)
		var buf bytes.Buffer
		if err := diag.Zip(&buf, files, now); err != nil {
			http.Error(w, "诊断包无法打包："+err.Error(), http.StatusInternalServerError)
			return
		}
		host, _ := os.Hostname()
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, diagBundleName(host, now)))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
		w.Write(buf.Bytes())
	})
}

// diagSince reads ?since=: empty is the last 30 minutes, a Go duration ("1h")
// counts back from now, an RFC 3339 time is used as given (the Mac sends one
// instant to every host so their windows line up).
func diagSince(v string, now time.Time) (time.Time, error) {
	if v == "" {
		return now.Add(-diagDefaultWindow), nil
	}
	if d, err := time.ParseDuration(v); err == nil {
		if d <= 0 || d > diagMaxWindow {
			return time.Time{}, fmt.Errorf("since 时长要在 0 到 %s 之间：%s", diagMaxWindow, v)
		}
		return now.Add(-d), nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("since 既不是时长（30m）也不是 RFC 3339 时间：%s", v)
	}
	if t.After(now) || now.Sub(t) > diagMaxWindow {
		return time.Time{}, fmt.Errorf("since 要在过去 %s 以内：%s", diagMaxWindow, v)
	}
	return t, nil
}

// diagBundleName keeps only filename-safe characters of the host name.
func diagBundleName(host string, now time.Time) string {
	safe := strings.Map(func(r rune) rune {
		if r == '-' || r == '.' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, host)
	return "argo-diag-" + strings.Trim(safe, "._") + "-" + now.Format("20060102-150405") + ".zip"
}

// collect builds the bundle's files. A source that cannot be read becomes a
// line in README.txt, never a failed bundle: the rest is still what the LD needs.
func (d diagBundleFeature) collect(r *http.Request, since, now time.Time) []diag.File {
	home, _ := os.UserHomeDir()
	mask := diag.NewMasker(home)
	var files []diag.File
	var notes []string
	add := func(name, what string, body []byte) {
		files = append(files, diag.File{Name: name, Body: []byte(mask.Text(string(body)))})
		notes = append(notes, fmt.Sprintf("  %-24s %s", name, what))
	}
	if b, err := json.MarshalIndent(collectDoctor(r.Context(), d.f), "", "  "); err == nil {
		add("doctor.json", "体检报告（与 argo doctor --json 相同）", b)
	} else {
		notes = append(notes, "  doctor.json              未生成："+err.Error())
	}
	if d.f != nil && d.f.supervise != nil {
		if b, err := json.MarshalIndent(d.f.supervise.View(), "", "  "); err == nil {
			add("supervise.json", "看护状态：重启 / 回滚次数、最近事件", b)
		}
	}
	for _, l := range []struct{ component, name string }{
		{binname.Name, "loomd.log"}, {"ptyd", "ptyd.log"}, {"supervise", "supervise-events.jsonl"},
	} {
		path, o, err := logFile(l.component)
		var win diag.Window
		if err == nil {
			stamp := diag.TextStamp
			if l.component == "supervise" {
				stamp = diag.JSONStamp
			}
			win, err = diag.ReadWindow(logrotate.Files(path, o), since, stamp, diag.MaxLogBytes)
		}
		switch {
		case err != nil:
			notes = append(notes, fmt.Sprintf("  %-24s 读取失败：%s", l.name, mask.Text(err.Error())))
		case win.NoFile:
			notes = append(notes, fmt.Sprintf("  %-24s 没有这个日志", l.name))
		default:
			what := fmt.Sprintf("时间范围内 %d 行", len(win.Lines))
			if win.Dropped > 0 {
				what += fmt.Sprintf("；超过 %d MiB，较早的 %d 行未收入", diag.MaxLogBytes>>20, win.Dropped)
			}
			if win.Cut > 0 {
				what += fmt.Sprintf("；%d 行超过 %d KiB 已截断", win.Cut, diag.MaxLineBytes>>10)
			}
			body := strings.Join(win.Lines, "\n")
			if body != "" {
				body += "\n"
			}
			add(l.name, what, []byte(body))
		}
	}
	for _, p := range diagPerfFiles(since) {
		b, err := os.ReadFile(p)
		if err != nil {
			notes = append(notes, fmt.Sprintf("  %-24s 读取失败：%s", "perf/"+filepath.Base(p), mask.Text(err.Error())))
			continue
		}
		add("perf/"+filepath.Base(p), "性能诊断（命令面板「性能诊断」或卡顿自动保存）", b)
	}
	host, _ := os.Hostname()
	readme := fmt.Sprintf(`Argo 诊断包 · %s
argo %s (%s) · %s
时间范围：%s 至 %s

内容：
  README.txt               本说明
%s

已脱敏：token、cookie、Authorization / Bearer、飞书 secret 与机器人 webhook、
URL 里的密码（user:***@）、curl -u、mysql / sshpass -p、
密码 / API key / 私钥等凭据值替换为 ***；home 目录（含软链接目标）替换为 ~。
未包含：终端输出、Agent 会话正文、凭据文件本身。
这个文件只保存在你选择的位置，Argo 不会自动上传。
`, host, server.Version, server.Commit, runtime.GOOS+"/"+runtime.GOARCH, since.Local().Format(time.RFC3339), now.Local().Format(time.RFC3339),
		strings.Join(notes, "\n"))
	files = append([]diag.File{{Name: "README.txt", Body: []byte(mask.Text(readme))}}, files...)
	return files
}

// diagPerfFiles are the 性能诊断 reports saved inside the window (newest
// diagPerfKeep), or the newest one when none is.
func diagPerfFiles(since time.Time) []string {
	state, err := paths.StateDir()
	if err != nil {
		return nil
	}
	// Not filepath.Glob: the state path may itself contain * ? [.
	dir := filepath.Join(state, "diag")
	entries, _ := os.ReadDir(dir)
	var all, in []string
	for _, e := range entries {
		n := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(n, "perf-") || !strings.HasSuffix(n, ".json") {
			continue
		}
		p := filepath.Join(dir, n)
		all = append(all, p) // ReadDir sorts by name: the timestamp, oldest first
		if info, err := e.Info(); err == nil && !info.ModTime().Before(since) {
			in = append(in, p)
		}
	}
	switch {
	case len(in) > diagPerfKeep:
		return in[len(in)-diagPerfKeep:]
	case len(in) > 0:
		return in
	case len(all) > 0:
		return all[len(all)-1:]
	}
	return nil
}

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// FT155-02: the reports the page stores when it froze (perfdiag.go keeps them
// as <state>/diag/perf-*.json): the Mac shell's 「页面无响应」 incidents
// (kind page-hang), the page's own 30 s busy watch (page-busy) and the
// 性能诊断 command (no kind). Read only; perfdiag.go owns writing and pruning.
const (
	doctorFreezeWindow  = 7 * 24 * time.Hour
	doctorFreezeShown   = 10      // entries in the fold; the rest are counted
	doctorFreezeMaxRead = 4 << 20 // perfdiag.go stores at most a 2 MiB body
)

var doctorFreezeKinds = []struct{ kind, label string }{
	{"page-hang", "页面无响应"}, {"page-busy", "主线程持续忙"}, {"", "手动诊断"},
}

type doctorFreeze struct {
	path, kind, line string
	findings         []string
	at               time.Time
	broken           bool
}

// The page's own words for what it held (window.loomPing, freezewatch.js).
type doctorFreezePage struct {
	WS     string `json:"ws"`
	WSID   string `json:"wsId"`
	Editor *struct {
		Shown  bool `json:"shown"`
		Frames int  `json:"frames"`
	} `json:"editor"`
	BrowserPanes *int `json:"browserPanes"`
	Terminals    *int `json:"terminals"`
}

func (p *doctorFreezePage) describe() string {
	if p == nil {
		return ""
	}
	var bits []string
	if ws := model.Clip(model.OneLine(p.WS+p.WSID), 80); ws != "" {
		bits = append(bits, "工作区 "+ws)
	}
	if e := p.Editor; e != nil {
		switch {
		case e.Shown:
			bits = append(bits, fmt.Sprintf("编辑器显示中（%d 个窗口）", e.Frames))
		case e.Frames > 0:
			bits = append(bits, fmt.Sprintf("编辑器已隐藏（%d 个窗口还在）", e.Frames))
		default:
			bits = append(bits, "没有编辑器")
		}
	}
	if p.BrowserPanes != nil {
		bits = append(bits, fmt.Sprintf("浏览器面板 %d 个", *p.BrowserPanes))
	}
	if p.Terminals != nil {
		bits = append(bits, fmt.Sprintf("终端窗格 %d 个", *p.Terminals))
	}
	return strings.Join(bits, "，")
}

func readDoctorFreeze(path string) (doctorFreeze, error) {
	r := doctorFreeze{path: path}
	f, err := os.Open(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	var file struct {
		SavedAt string `json:"savedAt"`
		Client  struct {
			Kind       string            `json:"kind"`
			StartedAt  string            `json:"startedAt"`
			DurationMs *float64          `json:"durationMs"`
			Recovered  bool              `json:"recovered"`
			BusyPct    *float64          `json:"busyPct"`
			Findings   []string          `json:"findings"`
			Page       *doctorFreezePage `json:"page"`
			AtHang     *doctorFreezePage `json:"pageStateAtHang"`
		} `json:"client"`
	}
	if err := json.NewDecoder(io.LimitReader(f, doctorFreezeMaxRead)).Decode(&file); err != nil {
		return r, err
	}
	c := file.Client
	for _, s := range []string{c.StartedAt, file.SavedAt} {
		if r.at, err = time.Parse(time.RFC3339, s); err == nil {
			break
		}
	}
	if err != nil {
		return r, errors.New("没有时间")
	}
	r.kind = model.Clip(model.OneLine(c.Kind), 40)
	line := []string{doctorFreezeLabel(r.kind)}
	switch {
	case r.kind == "page-hang" && c.Recovered && c.DurationMs != nil:
		line = append(line, fmt.Sprintf("%.1f s 后恢复", *c.DurationMs/1000))
	case r.kind == "page-hang":
		line = append(line, "没有恢复")
	case r.kind == "page-busy" && c.DurationMs != nil && c.BusyPct != nil:
		line = append(line, fmt.Sprintf("%.0f s 里 %.0f%% 被占住", *c.DurationMs/1000, *c.BusyPct))
	}
	page := c.Page
	if r.kind == "page-hang" {
		page = c.AtHang
	}
	if where := page.describe(); where != "" {
		line = append(line, where)
	}
	r.line = strings.Join(line, " · ")
	for _, s := range c.Findings {
		if s = model.Clip(model.OneLine(s), 200); s != "" && len(r.findings) < 4 {
			r.findings = append(r.findings, s)
		}
	}
	return r, nil
}

func doctorFreezeLabel(kind string) string {
	for _, k := range doctorFreezeKinds {
		if k.kind == kind {
			return k.label
		}
	}
	return "其他（" + kind + "）"
}

// doctorFreezes is the 「最近 7 天界面卡顿」 row, or nothing when there is no
// report in that window. Only regular files loomd named perf-*.json count.
func doctorFreezes(dir string, now time.Time) []doctorCheck {
	c := doctorCheck{ID: "freezes", Label: "最近 7 天界面卡顿", Status: "ok"}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		c.Status, c.Detail = "unknown", "读不了 "+dir+"："+err.Error()
		return []doctorCheck{c}
	}
	var list []doctorFreeze
	for _, e := range entries {
		n := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(n, "perf-") || !strings.HasSuffix(n, ".json") {
			continue
		}
		r, err := readDoctorFreeze(filepath.Join(dir, n))
		if err != nil {
			// Dated by its mtime alone, so an old damaged file does not stay listed for ever.
			info, statErr := e.Info()
			if statErr != nil || now.Sub(info.ModTime()) > doctorFreezeWindow {
				continue
			}
			r = doctorFreeze{path: r.path, at: info.ModTime(), broken: true, line: "读不了：" + model.Clip(model.OneLine(err.Error()), 120)}
		}
		if now.Sub(r.at) <= doctorFreezeWindow {
			list = append(list, r)
		}
	}
	if len(list) == 0 {
		return nil
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].at.After(list[j].at) })

	counts := map[string]int{}
	var broken int
	var newest *doctorFreeze
	for i, r := range list {
		if r.broken {
			broken++
			continue
		}
		counts[r.kind]++
		if newest == nil && (r.kind == "page-hang" || r.kind == "page-busy") {
			newest = &list[i]
		}
	}
	var parts []string
	for _, k := range doctorFreezeKinds {
		if n := counts[k.kind]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d 次", k.label, n))
		}
		delete(counts, k.kind)
	}
	other := make([]string, 0, len(counts))
	for k := range counts {
		other = append(other, k)
	}
	sort.Strings(other)
	for _, k := range other {
		parts = append(parts, fmt.Sprintf("%s %d 次", doctorFreezeLabel(k), counts[k]))
	}
	if broken > 0 {
		parts = append(parts, fmt.Sprintf("%d 份读不了", broken))
	}
	c.Detail = strings.Join(parts, "、")
	switch {
	case newest != nil:
		c.Status = "warn"
		c.Detail += "；最近一次 " + newest.at.Local().Format("01-02 15:04:05") + " " + newest.line
		c.Remedy = "把下面几条发给维护 Argo 的人（Mac 体检里展开「最近几条」点「复制」）；每条最后一行是完整报告的文件"
	case len(parts) == 1 && broken > 0:
		c.Status = "unknown"
	}

	var more []string
	for _, r := range list[:min(len(list), doctorFreezeShown)] {
		more = append(more, r.at.Local().Format("01-02 15:04:05")+" "+r.line)
		for _, f := range r.findings {
			more = append(more, "  "+f)
		}
		more = append(more, "  "+r.path)
	}
	if n := len(list) - doctorFreezeShown; n > 0 {
		more = append(more, fmt.Sprintf("另有 %d 份，在 %s", n, dir))
	}
	c.More = strings.Join(more, "\n")
	return []doctorCheck{c}
}

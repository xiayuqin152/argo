package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"loom/internal/configfile"
	"loom/internal/control"
	"loom/internal/statefile"
)

// FT176-01: the team header's 「cli-a 17/30」 opens a small form for the
// admission limits — every tasks.limits key, tasks.limit and tasks.maxLoad —
// and saving it rewrites only those keys of config.json's "tasks" section.
// A D68 snapshot of the state is taken first (reason pre-limits); the write
// itself is configfile's atomic replace. Admission reads the file on every
// decision, so the next one uses the new values; running tasks are not
// touched.

// LimitsEdit is what the form edits. MaxLoad is the load average per CPU
// (0.75 = 75%); 0 is off. MaxCPU and MaxMem are the dispatch limits in the
// same units (0.75 = 75%, the defaults); they are always on, so 0 or >1 is a
// refused value rather than a switch.
type LimitsEdit struct {
	Limit   int            `json:"limit"`
	Limits  map[string]int `json:"limits"`
	MaxLoad float64        `json:"maxLoad"`
	MaxCPU  float64        `json:"maxCPU"`
	MaxMem  float64        `json:"maxMem"`
	// Upstream is the opt-in passive gate; thresholds use the same defaults as
	// the passive burst hint when omitted by an older form.
	Upstream         bool   `json:"upstream"`
	UpstreamErrors   int    `json:"upstreamErrors"`
	UpstreamSessions int    `json:"upstreamSessions"`
	UpstreamHold     string `json:"upstreamHold"`
}

// LimitsSaved is a save's outcome: one line per changed value, and the
// snapshot taken first ("" when nothing changed).
type LimitsSaved struct {
	Changes []string `json:"changes"`
	Backup  string   `json:"backup,omitempty"`
}

// ErrLimitsChanged refuses a save whose form was opened on other values
// than the file holds now (LD or another page changed them meanwhile).
var ErrLimitsChanged = errors.New("名额设置在你打开表单之后被改过，请重新打开再改")

// ReasonPreLimits names the D68 snapshot a save takes first.
const ReasonPreLimits = "pre-limits"

// EditOf is l as the form shows it.
func EditOf(l TaskLimits) LimitsEdit {
	per := make(map[string]int, len(l.Per))
	for k, v := range l.Per {
		per[k] = v
	}
	return LimitsEdit{Limit: l.Total, Limits: per, MaxLoad: l.MaxLoad, MaxCPU: l.MaxCPU, MaxMem: l.MaxMem,
		Upstream: l.Upstream, UpstreamErrors: l.UpstreamErrors, UpstreamSessions: l.UpstreamSessions, UpstreamHold: l.UpstreamHold.String()}
}

func sameEdit(a, b LimitsEdit) bool {
	if a.Limit != b.Limit || a.MaxLoad != b.MaxLoad || a.MaxCPU != b.MaxCPU || a.MaxMem != b.MaxMem || len(a.Limits) != len(b.Limits) ||
		a.Upstream != b.Upstream || a.UpstreamErrors != b.UpstreamErrors || a.UpstreamSessions != b.UpstreamSessions || a.UpstreamHold != b.UpstreamHold {
		return false
	}
	for k, v := range a.Limits {
		if w, ok := b.Limits[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// cleanEdit checks next the way LoadTaskLimits checks the file, with the
// keys trimmed.
func cleanEdit(next LimitsEdit) (LimitsEdit, error) {
	usage := func(f string, a ...any) error {
		return &control.Error{Msg: fmt.Sprintf(f, a...), Code: control.CodeUsage}
	}
	if next.Limit < 1 {
		return next, usage("全局上限必须是正整数")
	}
	if next.MaxLoad < 0 || math.IsNaN(next.MaxLoad) || math.IsInf(next.MaxLoad, 0) {
		return next, usage("负载门槛不能是负数（0 表示不检查负载）")
	}
	for _, f := range []struct {
		name string
		v    float64
	}{{"CPU", next.MaxCPU}, {"内存", next.MaxMem}} {
		if f.v <= 0 || f.v > 1 || math.IsNaN(f.v) || math.IsInf(f.v, 0) {
			return next, usage("%s派活上限必须在 0 到 1 之间（例如 0.75 表示 75%%）", f.name)
		}
	}
	if next.UpstreamErrors == 0 {
		next.UpstreamErrors = DefaultUpstreamErrors
	}
	if next.UpstreamSessions == 0 {
		next.UpstreamSessions = DefaultUpstreamSessions
	}
	if next.UpstreamErrors < 1 || next.UpstreamSessions < 1 {
		return next, usage("上游错误次数和会话数都必须是正整数")
	}
	if next.UpstreamHold == "" {
		next.UpstreamHold = DefaultUpstreamHold.String()
	}
	hold, err := time.ParseDuration(strings.TrimSpace(next.UpstreamHold))
	if err != nil || hold <= 0 {
		return next, usage("上游暂缓时间必须是正时长，例如 10m")
	}
	next.UpstreamHold = hold.String()
	out := LimitsEdit{Limit: next.Limit, MaxLoad: next.MaxLoad, MaxCPU: next.MaxCPU, MaxMem: next.MaxMem, Limits: map[string]int{},
		Upstream: next.Upstream, UpstreamErrors: next.UpstreamErrors, UpstreamSessions: next.UpstreamSessions, UpstreamHold: next.UpstreamHold}
	seen := map[string]string{}
	for k, v := range next.Limits {
		name := strings.TrimSpace(k)
		if name == "" {
			return next, usage("CLI 或引擎的名字不能为空")
		}
		if v < 1 {
			return next, usage("%s 的上限必须是正整数", name)
		}
		if prev, ok := seen[strings.ToLower(name)]; ok {
			return next, usage("%s 与 %s 重复（不区分大小写）", name, prev)
		}
		seen[strings.ToLower(name)] = name
		out.Limits[name] = v
	}
	return out, nil
}

// LoadText is maxLoad as the form and the change lines write it.
func LoadText(v float64) string {
	if v <= 0 {
		return "关"
	}
	return fmt.Sprintf("%g%%", math.Round(v*1000)/10)
}

// limitChanges lists what differs from cur to next, in a fixed order:
// the total, then the keys by name, then the load gate.
func limitChanges(cur, next LimitsEdit) []string {
	out := []string{}
	if cur.Limit != next.Limit {
		out = append(out, fmt.Sprintf("全局上限 %d → %d", cur.Limit, next.Limit))
	}
	keys := map[string]bool{}
	for k := range cur.Limits {
		keys[k] = true
	}
	for k := range next.Limits {
		keys[k] = true
	}
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		was, had := cur.Limits[k]
		now, has := next.Limits[k]
		switch {
		case had && has && was != now:
			out = append(out, fmt.Sprintf("%s %d → %d", k, was, now))
		case !had && has:
			out = append(out, fmt.Sprintf("新增 %s 上限 %d", k, now))
		case had && !has:
			out = append(out, fmt.Sprintf("去掉 %s 上限（原 %d）", k, was))
		}
	}
	if cur.MaxLoad != next.MaxLoad {
		out = append(out, fmt.Sprintf("负载门槛 %s → %s", LoadText(cur.MaxLoad), LoadText(next.MaxLoad)))
	}
	if cur.MaxCPU != next.MaxCPU {
		out = append(out, fmt.Sprintf("CPU 派活上限 %s → %s", LoadText(cur.MaxCPU), LoadText(next.MaxCPU)))
	}
	if cur.MaxMem != next.MaxMem {
		out = append(out, fmt.Sprintf("内存派活上限 %s → %s", LoadText(cur.MaxMem), LoadText(next.MaxMem)))
	}
	if cur.Upstream != next.Upstream {
		out = append(out, fmt.Sprintf("上游暂缓 %t → %t", cur.Upstream, next.Upstream))
	}
	if cur.UpstreamErrors != next.UpstreamErrors || cur.UpstreamSessions != next.UpstreamSessions {
		out = append(out, fmt.Sprintf("上游爆发阈值 %d 次/%d 会话 → %d 次/%d 会话", cur.UpstreamErrors, cur.UpstreamSessions, next.UpstreamErrors, next.UpstreamSessions))
	}
	if cur.UpstreamHold != next.UpstreamHold {
		out = append(out, fmt.Sprintf("上游暂缓时长 %s → %s", cur.UpstreamHold, next.UpstreamHold))
	}
	return out
}

// SetTaskLimits saves next when the file still holds base (else
// ErrLimitsChanged). A key renamed only in case keeps its 「保持满员」 mark;
// removing a key that is kept full is refused. Nothing changed: no write,
// no backup.
func SetTaskLimits(base, next LimitsEdit) (LimitsSaved, error) {
	base, err := cleanEdit(base)
	if err != nil {
		return LimitsSaved{}, err
	}
	next, err = cleanEdit(next)
	if err != nil {
		return LimitsSaved{}, err
	}
	path, err := ConfigPath()
	if err != nil {
		return LimitsSaved{}, err
	}
	var out LimitsSaved
	err = configfile.Update(func(cfg map[string]json.RawMessage) error {
		cur, err := parseTaskLimits(path, cfg["tasks"])
		if err != nil {
			return err
		}
		if !sameEdit(EditOf(cur), base) {
			return ErrLimitsChanged
		}
		sec, err := tasksSection(cfg)
		if err != nil {
			return err
		}
		keep, err := readKeepFull(sec)
		if err != nil {
			return err
		}
		for _, k := range keep.Keys {
			found := false
			for name := range next.Limits {
				found = found || strings.EqualFold(name, k)
			}
			if !found {
				return &control.Error{Msg: fmt.Sprintf("%s 勾了「保持满员」，先在设置里取消，再去掉它的上限", k), Code: control.CodeUsage}
			}
		}
		out.Changes = limitChanges(EditOf(cur), next)
		if len(out.Changes) == 0 {
			return configfile.ErrNoChange
		}
		// BG291-01: the backup is a D68 snapshot, like the hourly and
		// pre-upgrade ones: 「清除内部数据」 scrubs it, the storage list counts
		// it and `loomd state restore config --at <id>` brings it back. An
		// own copy beside config.json was reached by none of them.
		d, err := statefile.DefaultDirs()
		if err != nil {
			return fmt.Errorf("备份 config.json 失败，没有保存：%w", err)
		}
		snap, err := statefile.TakeSnapshot(d, ReasonPreLimits, "", true)
		if err != nil {
			return fmt.Errorf("备份 config.json 失败，没有保存：%w", err)
		}
		out.Backup = snap.ID
		// Only what changed is written; every other key stays as it was.
		set := func(key string, v any) {
			b, _ := json.Marshal(v)
			sec[key] = b
		}
		if cur.Total != next.Limit {
			set("limit", next.Limit)
		}
		if !sameEdit(LimitsEdit{Limits: cur.Per}, LimitsEdit{Limits: next.Limits}) {
			set("limits", next.Limits)
		}
		if cur.MaxLoad != next.MaxLoad {
			if next.MaxLoad == 0 {
				delete(sec, "maxLoad")
			} else {
				set("maxLoad", next.MaxLoad)
			}
		}
		if cur.MaxCPU != next.MaxCPU {
			set("maxCPU", next.MaxCPU)
		}
		if cur.MaxMem != next.MaxMem {
			set("maxMem", next.MaxMem)
		}
		if cur.Upstream != next.Upstream {
			set("upstream", next.Upstream)
		}
		if cur.UpstreamErrors != next.UpstreamErrors {
			set("upstreamErrors", next.UpstreamErrors)
		}
		if cur.UpstreamSessions != next.UpstreamSessions {
			set("upstreamSessions", next.UpstreamSessions)
		}
		if cur.UpstreamHold.String() != next.UpstreamHold {
			set("upstreamHold", next.UpstreamHold)
		}
		b, err := json.Marshal(sec)
		if err != nil {
			return err
		}
		cfg["tasks"] = b
		return nil
	})
	if err != nil {
		return LimitsSaved{}, err
	}
	return out, nil
}

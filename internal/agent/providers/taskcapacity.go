package providers

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/configfile"
	"loom/internal/control"
)

// FT89-01: how full the per-CLI task limits are, for the team header and
// the status bar (「cli-a 17/30 · cli-b 6/6」), and the user's 「保持满员」
// choice. Argo only shows the gap and, when the user clicks, sends the lead
// one fixed sentence; it never dispatches a task itself. The choice lives
// beside the limits:
//
//	{"tasks": {"limits": {"cli-a": 30}, "keepFull": ["cli-a"], "fillText": "…"}}
//
// It is parsed apart from LoadTaskLimits, so a broken keepFull never stops
// admission.

// DefaultFillText is the sentence 「提醒 LD 补满」 sends; {cli}, {running},
// {limit} and {free} are replaced by the page.
const DefaultFillText = "{cli} 运行 {running}/{limit}，空 {free} 个，按任务清单继续派"

const maxFillText = 500 // runes

// KeepFull is the 「保持满员」 setting: limit keys to keep full and the
// reminder sentence.
type KeepFull struct {
	Keys []string `json:"keepFull"`
	Text string   `json:"fillText"`
}

// CapacityRow is one tasks.limits key: the active and queued tasks
// admission counts against it, and the free slots, which the total limit
// bounds too.
type CapacityRow struct {
	Key      string `json:"key"`
	Limit    int    `json:"limit"`
	Running  int    `json:"running"`
	Queued   int    `json:"queued"`
	Free     int    `json:"free"`
	KeepFull bool   `json:"keepFull,omitempty"`
}

type TierCapacityRow struct {
	Key      string `json:"key"`
	Limit    int    `json:"limit,omitempty"`
	Reserved int    `json:"reserved,omitempty"`
	Running  int    `json:"running"`
	Queued   int    `json:"queued"`
	Free     int    `json:"free"`
}

// TaskCapacity is every task's share of the limits, on the whole machine.
type TaskCapacity struct {
	Total        int               `json:"total"`
	Active       int               `json:"active"`
	Waiting      int               `json:"waiting,omitempty"`
	Rows         []CapacityRow     `json:"rows"`  // largest limit first
	TierReserved map[string]int    `json:"tierReserved,omitempty"`
	TierLimits   map[string]int    `json:"tierLimits,omitempty"`
	TierRows     []TierCapacityRow `json:"tierRows,omitempty"`
	Other        int               `json:"other"` // active tasks no per-CLI limit applies to
	// LoadQueued: a task waits for the load (tasks.maxLoad); a new one would
	// wait too, so there is nothing to fill.
	LoadQueued bool   `json:"loadQueued,omitempty"`
	Text       string `json:"fillText"`
	// MaxLoad is tasks.maxLoad, for the limits form (FT176-01); MaxCPU and
	// MaxMem are the dispatch limits the same form edits (FT20-02).
	MaxLoad float64 `json:"maxLoad"`
	MaxCPU  float64 `json:"maxCPU"`
	MaxMem  float64 `json:"maxMem"`
	// Upstream is the opt-in passive gate and its current thresholds.
	Upstream         bool   `json:"upstream"`
	UpstreamErrors   int    `json:"upstreamErrors"`
	UpstreamSessions int    `json:"upstreamSessions"`
	UpstreamHold     string `json:"upstreamHold"`
	// QueuedByReason counts the queued tasks per queue_reason, for the
	// form's live line (cpu, mem, sample, load, limit:…).
	QueuedByReason map[string]int `json:"queuedByReason,omitempty"`
}

// TaskCapacityOf counts tasks against l the way admission does (activeTasks).
func TaskCapacityOf(tasks []TaskMeta, l TaskLimits, keep KeepFull, now time.Time) TaskCapacity {
	out := TaskCapacity{Total: l.Total, Rows: []CapacityRow{}, Text: keep.Text, MaxLoad: l.MaxLoad, MaxCPU: l.MaxCPU, MaxMem: l.MaxMem,
		Upstream: l.Upstream, UpstreamErrors: l.UpstreamErrors, UpstreamSessions: l.UpstreamSessions, UpstreamHold: l.UpstreamHold.String()}
	rows := map[string]*CapacityRow{}
	for k, v := range l.Per {
		rows[k] = &CapacityRow{Key: k, Limit: v}
	}
	if len(l.TierReserved) > 0 {
		out.TierReserved = make(map[string]int, len(l.TierReserved))
		for k, v := range l.TierReserved {
			out.TierReserved[k] = v
		}
	}
	if len(l.TierLimits) > 0 {
		out.TierLimits = make(map[string]int, len(l.TierLimits))
		for k, v := range l.TierLimits {
			out.TierLimits[k] = v
		}
	}
	tierRows := map[string]*TierCapacityRow{}
	tierLimitKeys := make([]string, 0, len(l.TierLimits))
	for k := range l.TierLimits {
		tierLimitKeys = append(tierLimitKeys, k)
	}
	sort.Strings(tierLimitKeys)
	for _, k := range tierLimitKeys {
		ck := canonicalTierKey(k)
		tierRows[ck] = &TierCapacityRow{Key: k, Limit: l.TierLimits[k]}
	}
	tierResKeys := make([]string, 0, len(l.TierReserved))
	for k := range l.TierReserved {
		tierResKeys = append(tierResKeys, k)
	}
	sort.Strings(tierResKeys)
	for _, k := range tierResKeys {
		ck := canonicalTierKey(k)
		if r, ok := tierRows[ck]; ok {
			r.Reserved = l.TierReserved[k]
		} else {
			tierRows[ck] = &TierCapacityRow{Key: k, Reserved: l.TierReserved[k]}
		}
	}
	// A row counts what admission counts for the profiles it applies to
	// (limitHold, BG159-01): an engine key every task of that engine, a CLI
	// key every task of that CLI. A key that names an engine of some task is
	// an engine key here — when it is also a CLI name, the engine count is
	// the larger one, so the row never shows a slot admission would refuse.
	engines := map[string]bool{}
	for _, t := range tasks {
		engines[strings.ToLower(t.Engine)] = true
	}
	in := func(k string, t TaskMeta) bool {
		if engines[strings.ToLower(k)] {
			return strings.EqualFold(k, t.Engine)
		}
		return strings.EqualFold(k, t.CLI)
	}
	activeNonWaiting := make([]TaskMeta, 0, len(tasks))
	for _, t := range tasks {
		if taskActive(t, now) {
			if t.waitingSlot || taskWaitingLeaseAlive(t) {
				out.Waiting++
				continue
			}
			activeNonWaiting = append(activeNonWaiting, t)
			out.Active++
			if _, _, ok := l.LimitFor(t); !ok {
				out.Other++
			}
			for k, r := range rows {
				if in(k, t) {
					r.Running++
				}
			}
			for _, tr := range tierRows {
				if matchesTierKey(tr.Key, t) {
					tr.Running++
				}
			}
			continue
		}
		if t.Status != TaskQueued {
			continue
		}
		if t.QueueReason == QueueLoad {
			out.LoadQueued = true
		}
		if t.QueueReason != "" {
			if out.QueuedByReason == nil {
				out.QueuedByReason = map[string]int{}
			}
			out.QueuedByReason[t.QueueReason]++
		}
		for k, r := range rows {
			if in(k, t) {
				r.Queued++
			}
		}
		for _, tr := range tierRows {
			if matchesTierKey(tr.Key, t) {
				tr.Queued++
			}
		}
	}
	unrankedProbe := TaskMeta{}
	reservedUnfilled := l.neededReservedForOther(activeNonWaiting, unrankedProbe)
	sharedFree := max(0, l.Total-out.Active-reservedUnfilled)
	for _, r := range rows {
		r.Free = max(0, min(r.Limit-r.Running, sharedFree))
		for _, k := range keep.Keys {
			r.KeepFull = r.KeepFull || strings.EqualFold(k, r.Key)
		}
		out.Rows = append(out.Rows, *r)
	}
	sort.Slice(out.Rows, func(i, j int) bool {
		if out.Rows[i].Limit != out.Rows[j].Limit {
			return out.Rows[i].Limit > out.Rows[j].Limit
		}
		return out.Rows[i].Key < out.Rows[j].Key
	})
	if len(tierRows) > 0 {
		tiersTable, _, _ := LoadModelTiers()
		probeForTierKey := func(key string) TaskMeta {
			if ar := tierRankAlias(key); ar > 0 {
				return TaskMeta{TierRank: ar}
			}
			p := TaskMeta{Tier: key, TierRank: initialModelTier(key).Rank}
			if p.TierRank == 0 {
				for _, mt := range tiersTable {
					if strings.EqualFold(mt.ID, key) {
						p.TierRank = mt.Rank
						break
					}
				}
			}
			if p.TierRank == 0 {
				for _, t := range tasks {
					if strings.EqualFold(t.Tier, key) && taskEffectiveRank(t) > 0 {
						p.TierRank = taskEffectiveRank(t)
						break
					}
				}
			}
			return p
		}
		out.TierRows = make([]TierCapacityRow, 0, len(tierRows))
		for _, tr := range tierRows {
			probe := probeForTierKey(tr.Key)
			otherReserved := l.neededReservedForOther(activeNonWaiting, probe)
			avail := max(0, l.Total-out.Active-otherReserved)
			if matchKey, effLim, ok := l.TierLimitFor(probe); ok {
				same := 0
				for _, a := range activeNonWaiting {
					if matchesTierKey(matchKey, a) {
						same++
					}
				}
				avail = max(0, min(effLim-same, avail))
			}
			tr.Free = avail
			out.TierRows = append(out.TierRows, *tr)
		}
		sort.Slice(out.TierRows, func(i, j int) bool {
			return out.TierRows[i].Key < out.TierRows[j].Key
		})
	}
	return out
}

func tasksSection(cfg map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	sec := map[string]json.RawMessage{}
	if raw, ok := cfg["tasks"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &sec); err != nil {
			return nil, fmt.Errorf("config.json 里的 \"tasks\" 格式不对：%v", err)
		}
	}
	return sec, nil
}

func readKeepFull(sec map[string]json.RawMessage) (KeepFull, error) {
	k := KeepFull{Keys: []string{}}
	if raw, ok := sec["keepFull"]; ok {
		if err := json.Unmarshal(raw, &k.Keys); err != nil {
			return KeepFull{}, fmt.Errorf("config.json 里的 tasks.keepFull 必须是 CLI 名字的数组：%v", err)
		}
	}
	if raw, ok := sec["fillText"]; ok {
		if err := json.Unmarshal(raw, &k.Text); err != nil {
			return KeepFull{}, fmt.Errorf("config.json 里的 tasks.fillText 必须是字符串：%v", err)
		}
	}
	if k.Keys == nil {
		k.Keys = []string{}
	}
	if strings.TrimSpace(k.Text) == "" {
		k.Text = DefaultFillText
	}
	return k, nil
}

// LoadKeepFull reads tasks.keepFull and tasks.fillText.
func LoadKeepFull() (KeepFull, error) {
	cfg, _, err := configfile.Read()
	if err != nil {
		return KeepFull{}, err
	}
	sec, err := tasksSection(cfg)
	if err != nil {
		return KeepFull{}, err
	}
	return readKeepFull(sec)
}

// SetKeepFull replaces the 「保持满员」 setting. Every key must be a
// tasks.limits key (stored in its spelling there): keeping a CLI full needs
// a limit. An empty text is the default sentence. Other keys of the file and
// of "tasks" are kept.
func SetKeepFull(keys []string, text string) (KeepFull, error) {
	text = strings.TrimSpace(text)
	if strings.ContainsAny(text, "\r\n") {
		return KeepFull{}, &control.Error{Msg: "提醒的话只能是一行", Code: control.CodeUsage}
	}
	if utf8.RuneCountInString(text) > maxFillText {
		return KeepFull{}, &control.Error{Msg: fmt.Sprintf("提醒的话最多 %d 个字", maxFillText), Code: control.CodeUsage}
	}
	var out KeepFull
	err := configfile.Update(func(cfg map[string]json.RawMessage) error {
		sec, err := tasksSection(cfg)
		if err != nil {
			return err
		}
		var limits map[string]int
		if raw, ok := sec["limits"]; ok {
			if err := json.Unmarshal(raw, &limits); err != nil {
				return fmt.Errorf("config.json 里的 tasks.limits 格式不对：%v", err)
			}
		}
		stored := []string{}
		for _, k := range keys {
			match := ""
			for name := range limits {
				if strings.EqualFold(name, strings.TrimSpace(k)) {
					match = name
				}
			}
			if match == "" {
				return &control.Error{Msg: fmt.Sprintf("%q 没有配置名额（tasks.limits），不能保持满员", k), Code: control.CodeUsage}
			}
			if !containsFold(stored, match) {
				stored = append(stored, match)
			}
		}
		set := func(key string, v any, empty bool) {
			if empty {
				delete(sec, key)
				return
			}
			b, _ := json.Marshal(v)
			sec[key] = b
		}
		set("keepFull", stored, len(stored) == 0)
		set("fillText", text, text == "")
		b, err := json.Marshal(sec)
		if err != nil {
			return err
		}
		cfg["tasks"] = b
		out, err = readKeepFull(sec)
		return err
	})
	return out, err
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}
